package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// messageKind identifies which message table a row in message_index_key or
// message_index_pending belongs to.
type messageKind string

const (
	// messageKindWebSocket identifies a WebSocket message in message_index_key
	// and message_index_pending.
	messageKindWebSocket messageKind = "websocket"
	// messageKindStream identifies a stream message in message_index_key and
	// message_index_pending.
	messageKindStream messageKind = "stream"
)

// messageKindDescriptor collects the SQL fragments, provenance bit, and indexer
// shared by message_index, traffic_query_messages, and traffic_provenance so
// each message kind is described in one place.
type messageKindDescriptor struct {
	source         matchSource
	existsSQL      string
	joinClause     string
	textCheckFunc  string
	regexCheckFunc string
	checkArgs      string
	prepare        func(q sqlx.Ext, id uuid.UUID) (preparedMessageIndex, error)
}

func (d messageKindDescriptor) textCheckClause() string {
	return "CASE " + d.textCheckFunc + "(" + d.checkArgs + ", '', ?) WHEN 1 THEN 1 WHEN 0 THEN 0" +
		" ELSE EXISTS (SELECT 1 FROM message_index WHERE message_index MATCH ? AND message_index.rowid = k.id) END"
}

func (d messageKindDescriptor) regexCheckClause() string {
	return d.regexCheckFunc + "(" + d.checkArgs + ", '', ?)"
}

var messageKindDescriptors = map[messageKind]messageKindDescriptor{
	messageKindWebSocket: {
		source:         matchSourceWebSocketMessage,
		existsSQL:      webSocketMessageExists,
		joinClause:     " JOIN websocket_messages m ON m.id = k.message_id",
		textCheckFunc:  wsMessageTextCheckFunction,
		regexCheckFunc: wsMessageRegexCheckFunction,
		checkArgs:      "m.payload, m.metadata",
		prepare:        prepareWebSocketMessageIndex,
	},
	messageKindStream: {
		source:         matchSourceStreamMessage,
		existsSQL:      streamMessageExists,
		joinClause:     " JOIN stream_messages m ON m.id = k.message_id JOIN request r ON r.id = k.request_id",
		textCheckFunc:  streamMessageTextCheckFunction,
		regexCheckFunc: streamMessageRegexCheckFunction,
		checkArgs:      "m.payload, m.compressed, m.direction, m.metadata, r.request_raw, r.response_raw, r.content_type",
		prepare:        prepareStreamMessageIndex,
	},
}

func (k messageKind) descriptor() (messageKindDescriptor, bool) {
	d, ok := messageKindDescriptors[k]
	return d, ok
}

// messageIndexColumn names a column of the per-message FTS5 index
// (docs/adr/2026-12-03-message-index-is-a-per-message-fts5-index.md).
type messageIndexColumn string

const (
	messagePayloadColumn  messageIndexColumn = "payload"
	messageMetadataColumn messageIndexColumn = "metadata"
)

// messageIndexRow is the searchable text of one WebSocket message or stream
// message, one field per column of message_index. A nil field indexes nothing.
type messageIndexRow struct {
	rowID    int64
	payload  any
	metadata any
}

// storedWebSocketMessage is the stored fields of a WebSocket message that
// message_index is built from.
type storedWebSocketMessage struct {
	ID           uuid.UUID      `db:"id"`
	ConnectionID uuid.UUID      `db:"connection_id"`
	RequestID    uuid.UUID      `db:"request_id"`
	Payload      []byte         `db:"payload"`
	Metadata     sql.NullString `db:"metadata"`
}

// storedStreamMessage is the stored fields of a stream message and its parent
// pair's head that message_index is built from.
type storedStreamMessage struct {
	ID                  uuid.UUID      `db:"id"`
	RequestID           uuid.UUID      `db:"request_id"`
	Direction           string         `db:"direction"`
	Framing             string         `db:"framing"`
	Payload             []byte         `db:"payload"`
	Compressed          bool           `db:"compressed"`
	Metadata            sql.NullString `db:"metadata"`
	RequestRaw          []byte         `db:"request_raw"`
	ResponseRaw         []byte         `db:"response_raw"`
	ResponseContentType sql.NullString `db:"content_type"`
}

// streamMessageTextInput holds the stored stream message and parent pair head
// fields needed to compute a stream message's indexed payload and metadata.
type streamMessageTextInput struct {
	Payload             []byte
	Compressed          bool
	Direction           string
	Metadata            sql.NullString
	RequestRaw          []byte
	ResponseRaw         []byte
	ResponseContentType string
}

func (m storedStreamMessage) textInput() streamMessageTextInput {
	return streamMessageTextInput{
		Payload:             m.Payload,
		Compressed:          m.Compressed,
		Direction:           m.Direction,
		Metadata:            m.Metadata,
		RequestRaw:          m.RequestRaw,
		ResponseRaw:         m.ResponseRaw,
		ResponseContentType: m.ResponseContentType.String,
	}
}

// webSocketMessageIndexPayload returns the indexed payload text of a WebSocket
// message, or nil when it is empty or binary. It uses the same UTF-8 and
// NUL-byte check as HTTP bodies (so UTF-8 text carried in a binary frame stays
// searchable while opaque binary blobs are skipped) and caps the text at
// maxIndexedBodyText backed off to a UTF-8 rune boundary.
func webSocketMessageIndexPayload(payload []byte) any {
	text, ok := indexableBody(payload).(string)
	if !ok {
		return nil
	}
	capped, _ := capIndexedText(text)
	return capped
}

// streamMessageIndexPayload returns the indexed payload text of a stream
// message, or nil when it has no indexable text. Undecodable compressed
// payloads index nil; protobuf framings decode via stream.TextSubject.Text;
// UTF-8 text framings index valid UTF-8 without NUL bytes. All indexed payload
// text is capped at maxIndexedBodyText backed off to a UTF-8 rune boundary.
func streamMessageIndexPayload(contentType string, payload []byte, compressed bool, metadata map[string]any) any {
	if len(payload) == 0 || !stream.PayloadDecoded(compressed, metadata) {
		return nil
	}
	if text, ok := (stream.TextSubject{ContentType: contentType}).Text(payload); ok {
		if text == "" || strings.IndexByte(text, 0) >= 0 || !utf8.ValidString(text) {
			return nil
		}
		capped, _ := capIndexedText(text)
		return capped
	}
	text, ok := indexableBody(payload).(string)
	if !ok {
		return nil
	}
	capped, _ := capIndexedText(text)
	return capped
}

// parseMessageMetadata parses a message's stored JSON metadata and returns the
// indexed metadata column value (nil when empty or an empty JSON object) along
// with the decoded map. Malformed JSON returns an error so corrupt rows are
// caught rather than silently indexed as raw garbage.
func parseMessageMetadata(raw sql.NullString) (any, map[string]any, error) {
	if !raw.Valid {
		return nil, nil, nil
	}
	trimmed := strings.TrimSpace(raw.String)
	if trimmed == "" || trimmed == "{}" {
		return nil, nil, nil
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return nil, nil, err
	}
	if len(meta) == 0 {
		return nil, meta, nil
	}
	return indexableHead([]byte(trimmed)), meta, nil
}

// webSocketText returns the indexed text of column c for a stored WebSocket
// message, shared by the indexer, candidate checks, and matched_in.
func (c messageIndexColumn) webSocketText(payload []byte, metadataRaw sql.NullString) (any, error) {
	switch c {
	case messagePayloadColumn:
		return webSocketMessageIndexPayload(payload), nil
	case messageMetadataColumn:
		text, _, err := parseMessageMetadata(metadataRaw)
		return text, err
	default:
		return nil, fmt.Errorf("unknown message index column %q", c)
	}
}

// streamText returns the indexed text of column c for a stored stream message,
// shared by the indexer, candidate checks, and matched_in.
func (c messageIndexColumn) streamText(in streamMessageTextInput) (any, error) {
	metaText, meta, err := parseMessageMetadata(in.Metadata)
	if err != nil {
		return nil, err
	}
	switch c {
	case messagePayloadColumn:
		contentType := stream.HeadContentType(in.RequestRaw, in.ResponseRaw, in.ResponseContentType, in.Direction == domain.StreamDirectionResponse)
		return streamMessageIndexPayload(contentType, in.Payload, in.Compressed, meta), nil
	case messageMetadataColumn:
		return metaText, nil
	default:
		return nil, fmt.Errorf("unknown message index column %q", c)
	}
}

// keyMessage gives the message its message_index_key id, the rowid of its row
// in message_index. The key is assigned once and kept, so replacing an index
// row replaces the message's own row.
func keyMessage(tx sqlx.Ext, kind messageKind, messageID, requestID uuid.UUID, connectionID *uuid.UUID) (int64, error) {
	var connArg any
	if connectionID != nil {
		connArg = *connectionID
	}
	_, err := tx.Exec(`INSERT INTO message_index_key (kind, message_id, request_id, connection_id)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (message_id) DO NOTHING`, kind, messageID, requestID, connArg)
	if err != nil {
		return 0, fmt.Errorf("keying %s message %s to index: %w", kind, messageID, err)
	}
	var keyID int64
	if err := sqlx.Get(tx, &keyID, `SELECT id FROM message_index_key WHERE message_id = ?`, messageID); err != nil {
		return 0, fmt.Errorf("reading key for %s message %s: %w", kind, messageID, err)
	}
	return keyID, nil
}

// writeMessageIndexRow replaces the message_index row whole.
func writeMessageIndexRow(tx sqlx.Execer, row messageIndexRow) error {
	_, err := tx.Exec(`INSERT OR REPLACE INTO message_index (rowid, payload, metadata) VALUES (?, ?, ?)`,
		row.rowID, row.payload, row.metadata)
	return err
}

// preparedMessageIndex holds the decoded index payload and metadata of one
// message so decoding (including protobuf text form) can run on the reader pool
// before taking the SQLite writer lock.
type preparedMessageIndex struct {
	kind               messageKind
	messageID          uuid.UUID
	requestID          uuid.UUID
	connectionID       *uuid.UUID
	payload            any
	metadata           any
	needsResponseCheck bool
}

// prepareMessageIndex reads and decodes one WebSocket or stream message for
// message_index without writing to the database.
func prepareMessageIndex(q sqlx.Ext, kind messageKind, id uuid.UUID) (preparedMessageIndex, error) {
	desc, ok := kind.descriptor()
	if !ok {
		return preparedMessageIndex{}, fmt.Errorf("unknown message kind %q", kind)
	}
	return desc.prepare(q, id)
}

// writePreparedMessageIndex keys and writes one prepared message_index row.
func writePreparedMessageIndex(tx sqlx.Ext, p preparedMessageIndex) error {
	keyID, err := keyMessage(tx, p.kind, p.messageID, p.requestID, p.connectionID)
	if err != nil {
		return err
	}
	row := messageIndexRow{
		rowID:    keyID,
		payload:  p.payload,
		metadata: p.metadata,
	}
	if err := writeMessageIndexRow(tx, row); err != nil {
		return fmt.Errorf("indexing %s message %s: %w", p.kind, p.messageID, err)
	}
	return nil
}

// indexMessage writes the message_index row for one WebSocket or stream
// message, replacing any row it already has.
func indexMessage(tx sqlx.Ext, kind messageKind, id uuid.UUID) error {
	p, err := prepareMessageIndex(tx, kind, id)
	if err != nil {
		return err
	}
	return writePreparedMessageIndex(tx, p)
}

func prepareWebSocketMessageIndex(q sqlx.Ext, id uuid.UUID) (preparedMessageIndex, error) {
	var msg storedWebSocketMessage
	err := sqlx.Get(q, &msg, `SELECT m.id, m.connection_id, c.request_id, m.payload, m.metadata
		FROM websocket_messages m
		JOIN websocket_connections c ON c.id = m.connection_id
		WHERE m.id = ?`, id)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading websocket message %s to index: %w", id, err)
	}
	metadata, err := messageMetadataColumn.webSocketText(msg.Payload, msg.Metadata)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading metadata of websocket message %s: %w", id, err)
	}
	payload, err := messagePayloadColumn.webSocketText(msg.Payload, msg.Metadata)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading payload of websocket message %s: %w", id, err)
	}
	connID := msg.ConnectionID
	return preparedMessageIndex{
		kind:         messageKindWebSocket,
		messageID:    msg.ID,
		requestID:    msg.RequestID,
		connectionID: &connID,
		payload:      payload,
		metadata:     metadata,
	}, nil
}

func prepareStreamMessageIndex(q sqlx.Ext, id uuid.UUID) (preparedMessageIndex, error) {
	var msg storedStreamMessage
	err := sqlx.Get(q, &msg, `SELECT m.id, m.request_id, m.direction, m.framing, m.payload, m.compressed, m.metadata,
			r.request_raw, r.response_raw, r.content_type
		FROM stream_messages m
		JOIN request r ON r.id = m.request_id
		WHERE m.id = ?`, id)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading stream message %s to index: %w", id, err)
	}
	in := msg.textInput()
	metadata, err := messageMetadataColumn.streamText(in)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading metadata of stream message %s: %w", id, err)
	}
	payload, err := messagePayloadColumn.streamText(in)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading payload of stream message %s: %w", id, err)
	}
	needsResponseCheck := msg.Direction == domain.StreamDirectionResponse && len(msg.ResponseRaw) == 0 && msg.ResponseContentType.String == ""
	return preparedMessageIndex{
		kind:               messageKindStream,
		messageID:          msg.ID,
		requestID:          msg.RequestID,
		payload:            payload,
		metadata:           metadata,
		needsResponseCheck: needsResponseCheck,
	}, nil
}
