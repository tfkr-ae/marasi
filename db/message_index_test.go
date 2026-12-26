package db

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
)

// messageIndexMatches returns the message_ids matching the FTS5 expression
// match against message_index.
func messageIndexMatches(t *testing.T, repo *Repository, match string) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	err := repo.reader.Select(&ids, `SELECT k.message_id FROM message_index
		JOIN message_index_key k ON k.id = message_index.rowid
		WHERE message_index MATCH ?
		ORDER BY k.message_id`, match)
	if err != nil {
		t.Fatalf("querying message_index (%s): %v", match, err)
	}
	return ids
}

func insertPairWithHeaders(t *testing.T, repo *Repository, reqRaw, respRaw []byte, respContentType string) uuid.UUID {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID: id, Scheme: "https", Method: "POST", Host: "api.example.com", Path: "/svc/Call",
		Raw: reqRaw, Metadata: map[string]any{}, RequestedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	if respRaw != nil || respContentType != "" {
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200, ContentType: respContentType,
			Raw: respRaw, Metadata: map[string]any{}, RespondedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("InsertResponse: %v", err)
		}
	}
	return id
}

func insertWSConn(t *testing.T, repo *Repository, pairID uuid.UUID) uuid.UUID {
	t.Helper()
	connID, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connID, RequestID: pairID, State: "open", Transport: "wss",
		Host: "api.example.com", Path: "/ws", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection: %v", err)
	}
	return connID
}

func mustEncodeProto(t *testing.T, text string) []byte {
	t.Helper()
	raw, err := protoscope.Encode(text)
	if err != nil {
		t.Fatalf("protoscope.Encode(%q): %v", text, err)
	}
	return raw
}

func TestMessageIndex_TextExtraction(t *testing.T) {
	t.Parallel()

	t.Run("should index WebSocket text and UTF-8 binary frames, skip opaque binary, and skip empty metadata", func(t *testing.T) {
		repo := setupTestDB(t)
		pairID := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, pairID)

		textID, _ := uuid.NewV7()
		utf8BinID, _ := uuid.NewV7()
		nulBinID, _ := uuid.NewV7()
		invalidUTF8ID, _ := uuid.NewV7()

		msgs := []*domain.WebSocketMessage{
			{ID: textID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1, Payload: []byte("subscribe-alpha"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
			{ID: utf8BinID, ConnectionID: connID, Direction: "server", Opcode: 2, FrameCount: 1, IsBinary: true, Payload: []byte(`{"event":"utf8-binary-hit"}`), CreatedAt: time.Now().UTC(), Metadata: map[string]any{"source": "meta-ws-tag"}},
			{ID: nulBinID, ConnectionID: connID, Direction: "server", Opcode: 2, FrameCount: 1, IsBinary: true, Payload: []byte("opaque\x00nul-secret"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
			{ID: invalidUTF8ID, ConnectionID: connID, Direction: "server", Opcode: 2, FrameCount: 1, IsBinary: true, Payload: []byte{0xff, 0xfe, 'b', 'a', 'd', 'u', 't', 'f', '8'}, CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
		}
		for _, m := range msgs {
			if err := repo.InsertMessage(m); err != nil {
				t.Fatalf("InsertMessage: %v", err)
			}
			if err := repo.inTx(func(tx *sqlx.Tx) error { return indexMessage(tx, messageKindWebSocket, m.ID) }); err != nil {
				t.Fatalf("indexMessage(%s): %v", m.ID, err)
			}
		}

		// Text frame indexed in payload.
		if got := messageIndexMatches(t, repo, `payload : "subscribe-alpha"`); len(got) != 1 || got[0] != textID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", textID, got)
		}
		// Binary frame carrying valid UTF-8 indexed in payload AND non-empty metadata indexed in metadata.
		if got := messageIndexMatches(t, repo, `payload : "utf8-binary-hit"`); len(got) != 1 || got[0] != utf8BinID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", utf8BinID, got)
		}
		if got := messageIndexMatches(t, repo, `metadata : "meta-ws-tag"`); len(got) != 1 || got[0] != utf8BinID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", utf8BinID, got)
		}
		// Opaque binary payloads not indexed.
		if got := messageIndexMatches(t, repo, `payload : "nul-secret"`); len(got) != 0 {
			t.Fatalf("\nwanted:\nno hit for NUL binary payload\ngot:\n%v", got)
		}
		if got := messageIndexMatches(t, repo, `payload : "badutf8"`); len(got) != 0 {
			t.Fatalf("\nwanted:\nno hit for invalid UTF-8 payload\ngot:\n%v", got)
		}
		// The index keeps no column text, so check what it is given for {}.
		if text, err := messageMetadataColumn.webSocketText(nil, sql.NullString{String: "{}", Valid: true}); err != nil || text != nil {
			t.Fatalf("\nwanted:\nno indexed text for {} metadata\ngot:\n%v, %v", text, err)
		}
		// Verify all 4 messages are keyed and have docsize rows so backfill won't rescan them.
		var docsizeCount int
		if err := repo.reader.Get(&docsizeCount, `SELECT count(*) FROM message_index_docsize`); err != nil || docsizeCount != 4 {
			t.Fatalf("\nwanted:\n4 docsize rows\ngot:\n%d, %v", docsizeCount, err)
		}
		// Verify message_index_key records kind, request_id, and connection_id.
		var key struct {
			Kind         messageKind `db:"kind"`
			RequestID    string      `db:"request_id"`
			ConnectionID string      `db:"connection_id"`
		}
		if err := repo.reader.Get(&key, `SELECT kind, request_id, connection_id FROM message_index_key WHERE message_id = ?`, textID); err != nil {
			t.Fatalf("reading message_index_key: %v", err)
		}
		if key.Kind != messageKindWebSocket || key.RequestID != pairID.String() || key.ConnectionID != connID.String() {
			t.Fatalf("\nwanted:\nwebsocket %s %s\ngot:\n%+v", pairID, connID, key)
		}
	})

	t.Run("should cap WebSocket payload at 256 KB backed off to a UTF-8 rune boundary", func(t *testing.T) {
		// Place a 3-byte UTF-8 rune ("世") straddling the 256 KB boundary:
		// 262142 ASCII bytes + 3-byte rune (bytes 262142..262144) + tail marker.
		prefix := "before-boundary-" + strings.Repeat("a", maxIndexedBodyText-len("before-boundary-")-2)
		payload := []byte(prefix + "世" + "after-boundary-marker")

		got, ok := webSocketMessageIndexPayload(payload).(string)
		if !ok {
			t.Fatalf("expected string payload")
		}
		if !utf8.ValidString(got) {
			t.Fatalf("capped payload is not valid UTF-8")
		}
		if len(got) > maxIndexedBodyText {
			t.Fatalf("len(got) = %d > %d", len(got), maxIndexedBodyText)
		}
		if len(got) != maxIndexedBodyText-2 {
			t.Fatalf("\nwanted:\ncut backed off before 3-byte rune (%d bytes)\ngot:\n%d bytes", maxIndexedBodyText-2, len(got))
		}
		if !strings.Contains(got, "before-boundary-") || strings.Contains(got, "after-boundary-marker") {
			t.Fatalf("unexpected cut content")
		}

		// Verify through SQLite message_index as well.
		repo := setupTestDB(t)
		pairID := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, pairID)
		msgID, _ := uuid.NewV7()
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: msgID, ConnectionID: connID, Direction: "server", Opcode: 1, FrameCount: 1,
			Payload: payload, CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.inTx(func(tx *sqlx.Tx) error { return indexMessage(tx, messageKindWebSocket, msgID) }); err != nil {
			t.Fatal(err)
		}
		if hits := messageIndexMatches(t, repo, `payload : "before-boundary-"`); len(hits) != 1 || hits[0] != msgID {
			t.Fatalf("\nwanted:\nprefix before 256 KB cap indexed\ngot:\n%v", hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "after-boundary-marker"`); len(hits) != 0 {
			t.Fatalf("\nwanted:\nsuffix past 256 KB cap not indexed\ngot:\n%v", hits)
		}
	})

	t.Run("should decode protobuf stream messages via stream.TextForm without mutating stored payload bytes", func(t *testing.T) {
		repo := setupTestDB(t)
		reqRaw := []byte(":method: POST\r\n:path: /pkg.Users/GetUser\r\ncontent-type: application/grpc\r\n\r\n")
		pairID := insertPairWithHeaders(t, repo, reqRaw, nil, "")

		// Protobuf with a varint field and a string field, plus nested bytes so it's clearly protobuf wire format.
		protoPayload := mustEncodeProto(t, "1:VARINT 42\n2:LEN {\"grpc-proto-needle\"}\n")
		okID, _ := uuid.NewV7()
		decodedGzipID, _ := uuid.NewV7()
		inflateErrID, _ := uuid.NewV7()
		unsupportedEncID, _ := uuid.NewV7()

		msgs := []*domain.StreamMessage{
			{ID: okID, PairID: pairID, Direction: domain.StreamDirectionRequest, Framing: "grpc", Payload: protoPayload, CreatedAt: time.Now().UTC(), Metadata: map[string]any{"trace": "trace-grpc-1"}},
			{ID: decodedGzipID, PairID: pairID, Direction: domain.StreamDirectionResponse, Framing: "grpc", Payload: mustEncodeProto(t, "1:LEN {\"gzip-decoded-hit\"}\n"), Compressed: true, CreatedAt: time.Now().UTC(), Metadata: map[string]any{"encoding": "gzip"}},
			{ID: inflateErrID, PairID: pairID, Direction: domain.StreamDirectionResponse, Framing: "grpc", Payload: []byte("raw-inflate-error-text"), Compressed: true, CreatedAt: time.Now().UTC(), Metadata: map[string]any{"encoding": "gzip", "inflate_error": "unexpected EOF"}},
			{ID: unsupportedEncID, PairID: pairID, Direction: domain.StreamDirectionResponse, Framing: "grpc", Payload: []byte("raw-snappy-text"), Compressed: true, CreatedAt: time.Now().UTC(), Metadata: map[string]any{"encoding": "snappy"}},
		}
		for _, m := range msgs {
			if err := repo.InsertStreamMessage(m); err != nil {
				t.Fatalf("InsertStreamMessage: %v", err)
			}
			if err := repo.inTx(func(tx *sqlx.Tx) error { return indexMessage(tx, messageKindStream, m.ID) }); err != nil {
				t.Fatalf("indexMessage(%s): %v", m.ID, err)
			}
		}

		// Protobuf text form matches string and field syntax.
		if hits := messageIndexMatches(t, repo, `payload : "grpc-proto-needle"`); len(hits) != 1 || hits[0] != okID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", okID, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "1:VARINT 42"`); len(hits) != 1 || hits[0] != okID {
			t.Fatalf("\nwanted:\nprotoscope field syntax indexed [%s]\ngot:\n%v", okID, hits)
		}
		if hits := messageIndexMatches(t, repo, `metadata : "trace-grpc-1"`); len(hits) != 1 || hits[0] != okID {
			t.Fatalf("\nwanted:\nmetadata indexed [%s]\ngot:\n%v", okID, hits)
		}
		// Decoded gzip response (with response not stored yet, falling back to request content-type) matches!
		if hits := messageIndexMatches(t, repo, `payload : "gzip-decoded-hit"`); len(hits) != 1 || hits[0] != decodedGzipID {
			t.Fatalf("\nwanted:\ndecoded compressed message indexed [%s]\ngot:\n%v", decodedGzipID, hits)
		}
		// Inflate error and unsupported encoding payloads are NOT indexed, while their metadata IS indexed.
		if hits := messageIndexMatches(t, repo, `payload : "raw-inflate-error-text"`); len(hits) != 0 {
			t.Fatalf("\nwanted:\nno payload hit for inflate_error message\ngot:\n%v", hits)
		}
		if hits := messageIndexMatches(t, repo, `metadata : "unexpected EOF"`); len(hits) != 1 || hits[0] != inflateErrID {
			t.Fatalf("\nwanted:\nmetadata still indexed for inflate_error message\ngot:\n%v", hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "raw-snappy-text"`); len(hits) != 0 {
			t.Fatalf("\nwanted:\nno payload hit for unsupported encoding\ngot:\n%v", hits)
		}

		// Stored stream_messages.payload bytes must remain byte-for-byte untouched!
		stored, err := repo.GetStreamMessage(okID)
		if err != nil {
			t.Fatalf("GetStreamMessage: %v", err)
		}
		if !bytes.Equal(stored.Payload, protoPayload) {
			t.Fatalf("\nwanted:\nstored payload untouched (%x)\ngot:\n%x", protoPayload, stored.Payload)
		}
	})

	t.Run("should index SSE, NDJSON, and Connect+JSON UTF-8 payloads and cap protobuf and text at 256 KB", func(t *testing.T) {
		repo := setupTestDB(t)

		ssePair := insertPairWithHeaders(t, repo,
			[]byte("GET /events HTTP/1.1\r\nHost: api.example.com\r\n\r\n"),
			[]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n"),
			"text/event-stream",
		)
		connectJSONPair := insertPairWithHeaders(t, repo,
			[]byte("POST /svc/Stream HTTP/1.1\r\nHost: api.example.com\r\nContent-Type: application/connect+json\r\n\r\n"),
			nil, "",
		)
		grpcPair := insertPairWithHeaders(t, repo,
			[]byte("POST /svc/Big HTTP/1.1\r\nHost: api.example.com\r\nContent-Type: application/grpc-web+proto\r\n\r\n"),
			nil, "",
		)

		sseID, _ := uuid.NewV7()
		jsonID, _ := uuid.NewV7()
		bigProtoID, _ := uuid.NewV7()
		bigProto := mustEncodeProto(t, "1:LEN {\"proto-start-"+strings.Repeat("x", maxIndexedBodyText)+"proto-past-cap\"}\n")

		for _, m := range []*domain.StreamMessage{
			{ID: sseID, PairID: ssePair, Direction: domain.StreamDirectionResponse, Framing: "sse", Payload: []byte("data: sse-event-needle\n\n"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
			{ID: jsonID, PairID: connectJSONPair, Direction: domain.StreamDirectionRequest, Framing: "connect", Payload: []byte(`{"user":"connect-json-needle"}`), CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
			{ID: bigProtoID, PairID: grpcPair, Direction: domain.StreamDirectionRequest, Framing: "grpc-web", Payload: bigProto, CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
		} {
			if err := repo.InsertStreamMessage(m); err != nil {
				t.Fatal(err)
			}
			if err := repo.inTx(func(tx *sqlx.Tx) error { return indexMessage(tx, messageKindStream, m.ID) }); err != nil {
				t.Fatal(err)
			}
		}

		if hits := messageIndexMatches(t, repo, `payload : "sse-event-needle"`); len(hits) != 1 || hits[0] != sseID {
			t.Fatalf("\nwanted:\nSSE message indexed [%s]\ngot:\n%v", sseID, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "connect-json-needle"`); len(hits) != 1 || hits[0] != jsonID {
			t.Fatalf("\nwanted:\nConnect+JSON message indexed [%s]\ngot:\n%v", jsonID, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "proto-start-"`); len(hits) != 1 || hits[0] != bigProtoID {
			t.Fatalf("\nwanted:\nprotobuf prefix before cap indexed [%s]\ngot:\n%v", bigProtoID, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "proto-past-cap"`); len(hits) != 0 {
			t.Fatalf("\nwanted:\nprotobuf suffix past 256 KB cap not indexed\ngot:\n%v", hits)
		}
	})
}
