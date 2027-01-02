package db

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"modernc.org/sqlite"
)

// trafficIndexRow is the searchable text of a pair's request and response,
// one field per head and body column of the traffic_index table. A nil field
// indexes nothing.
type trafficIndexRow struct {
	rowID        int64
	requestHead  any
	requestBody  any
	responseHead any
	responseBody any
}

// annotationIndexRow is the searchable text of a pair's note and metadata,
// one field per column of the traffic_annotation_index table. A nil field
// indexes nothing.
type annotationIndexRow struct {
	rowID    int64
	note     any
	metadata any
}

// storedPair is the stored text of a pair that the body index is built from.
type storedPair struct {
	// IndexRowID is the pair's traffic_index_key id, which is the rowid of
	// its rows in both indexes.
	IndexRowID  int64  `db:"index_rowid"`
	RequestRaw  []byte `db:"request_raw"`
	ResponseRaw []byte `db:"response_raw"`
}

// storedAnnotations is the stored note and metadata of a pair that the
// annotation index is built from.
type storedAnnotations struct {
	IndexRowID int64          `db:"index_rowid"`
	Note       sql.NullString `db:"note"`
	// Metadata is the stored metadata JSON.
	Metadata sql.NullString `db:"metadata"`
}

// bodyIndexColumn is a head or body column of the body index,
// traffic_index. Its text method is the one place a column's text is built
// from a raw message, so the index and every check that reruns a search over
// stored text agree on what each column holds.
type bodyIndexColumn string

const (
	requestHeadColumn  bodyIndexColumn = "request_head"
	requestBodyColumn  bodyIndexColumn = "request_body"
	responseHeadColumn bodyIndexColumn = "response_head"
	responseBodyColumn bodyIndexColumn = "response_body"
)

// bodyIndexColumns are the body index columns, in table order.
var bodyIndexColumns = []bodyIndexColumn{requestHeadColumn, requestBodyColumn, responseHeadColumn, responseBodyColumn}

// parseBodyIndexColumn returns the body index column called name.
func parseBodyIndexColumn(name string) (bodyIndexColumn, bool) {
	column := bodyIndexColumn(name)
	return column, slices.Contains(bodyIndexColumns, column)
}

// response reports whether the column holds response text.
func (c bodyIndexColumn) response() bool {
	return c == responseHeadColumn || c == responseBodyColumn
}

// text returns the column's index text for a stored pair, or nil when it
// indexes nothing. Heads are always indexed whole. Bodies are decoded by
// their Content-Encoding, a body is left out when it is binary, and a body's
// text is cut to its first maxIndexedBodyText bytes
// (docs/adr/2026-12-01-indexed-body-text-is-capped.md).
func (c bodyIndexColumn) text(pair storedPair) any {
	text, _ := c.cutText(pair)
	return text
}

// cutText returns the column's index text as text does, and whether a body
// was cut to maxIndexedBodyText to make it.
func (c bodyIndexColumn) cutText(pair storedPair) (any, bool) {
	raw := pair.RequestRaw
	if c.response() {
		raw = pair.ResponseRaw
	}
	head, body := splitHTTPMessage(raw)
	if c == requestHeadColumn || c == responseHeadColumn {
		return indexableHead(head), false
	}
	text, ok := indexableMessageBody(head, body).(string)
	if !ok {
		return nil, false
	}
	return capIndexedText(text)
}

// maxIndexedBodyText caps the text the body index holds for one body. FTS5
// indexed an 11 MB base64 body in about 13 s, about 1.2 s per MB, holding
// the project's single connection throughout; 256 KB indexes in a fraction
// of a second (docs/adr/2026-12-01-indexed-body-text-is-capped.md).
const maxIndexedBodyText = 256 << 10

// capIndexedText returns the first maxIndexedBodyText bytes of text, cut back
// to the start of a rune so the text stays valid UTF-8, and whether it cut.
func capIndexedText(text string) (string, bool) {
	if len(text) <= maxIndexedBodyText {
		return text, false
	}
	end := maxIndexedBodyText
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}

// bodyCut records which of a pair's bodies the body index holds cut to
// maxIndexedBodyText.
type bodyCut struct {
	request, response bool
}

// bodyCutOf returns which of the stored pair's bodies index cut.
func bodyCutOf(pair storedPair) bodyCut {
	_, request := requestBodyColumn.cutText(pair)
	_, response := responseBodyColumn.cutText(pair)
	return bodyCut{request: request, response: response}
}

// rawArguments returns the SQL arguments that pass a check function the raw
// message of table's row that the column is built from, and NULL for the
// other, so the check never reads a message it does not need.
func (c bodyIndexColumn) rawArguments(table string) string {
	if c.response() {
		return "NULL, " + table + ".response_raw"
	}
	return table + ".request_raw, NULL"
}

// newTrafficIndexRow builds the body index row for a stored pair, and
// reports which of its bodies the row holds cut.
func newTrafficIndexRow(pair storedPair) (trafficIndexRow, bodyCut) {
	requestBody, requestCut := requestBodyColumn.cutText(pair)
	responseBody, responseCut := responseBodyColumn.cutText(pair)
	return trafficIndexRow{
		rowID:        pair.IndexRowID,
		requestHead:  requestHeadColumn.text(pair),
		requestBody:  requestBody,
		responseHead: responseHeadColumn.text(pair),
		responseBody: responseBody,
	}, bodyCut{request: requestCut, response: responseCut}
}

// metadataWithoutHasNoteExpr strips any legacy top-level $.has_note key from
// stored request.metadata JSON so stale keys left in older projects never
// enter traffic_annotation_index or metadata text searches.
const metadataWithoutHasNoteExpr = `CASE WHEN instr(r.metadata, '"has_note"') > 0 AND json_valid(r.metadata) THEN json_remove(r.metadata, '$.has_note') ELSE r.metadata END`

// stripHasNoteJSON strips any legacy top-level "has_note" key from a JSON
// metadata document, doing no parsing when the substring is absent.
func stripHasNoteJSON(raw string) string {
	if !strings.Contains(raw, `"has_note"`) {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return raw
	}
	if _, ok := doc["has_note"]; !ok {
		return raw
	}
	delete(doc, "has_note")
	cleaned, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return string(cleaned)
}

// indexableMetadata returns the searchable text of a stored metadata JSON
// document with any legacy top-level "has_note" key removed.
func indexableMetadata(text sql.NullString) any {
	if !text.Valid {
		return nil
	}
	return indexableString(stripHasNoteJSON(text.String))
}

// newAnnotationIndexRow builds the annotation index row for a pair.
func newAnnotationIndexRow(annotations storedAnnotations) annotationIndexRow {
	return annotationIndexRow{
		rowID:    annotations.IndexRowID,
		note:     indexableText(annotations.Note),
		metadata: indexableMetadata(annotations.Metadata),
	}
}

// keyPair gives the pair with id its traffic_index_key id, the rowid of its
// rows in both indexes. The key is assigned once and kept, so a replaced
// index row replaces the pair's own row.
func keyPair(tx sqlx.Execer, id uuid.UUID) error {
	_, err := tx.Exec(`INSERT INTO traffic_index_key (request_id) VALUES (?)
		ON CONFLICT (request_id) DO NOTHING`, id)
	if err != nil {
		return fmt.Errorf("keying pair %s to index: %w", id, err)
	}
	return nil
}

// indexPair writes both index rows for the pair with id, replacing any rows
// it already has. The index queue calls it for captured pairs, and the
// background build for pairs missing from the index.
func indexPair(tx sqlx.Ext, id uuid.UUID) error {
	if err := indexBodies(tx, id); err != nil {
		return err
	}
	return indexAnnotations(tx, id)
}

// indexBodies writes the body index row for the pair with id, replacing any
// row it already has.
func indexBodies(tx sqlx.Ext, id uuid.UUID) error {
	if err := keyPair(tx, id); err != nil {
		return err
	}
	var pair storedPair
	err := sqlx.Get(tx, &pair, `SELECT k.id AS index_rowid, r.request_raw, r.response_raw
		FROM request r
		JOIN traffic_index_key k ON k.request_id = r.id
		WHERE r.id = ?`, id)
	if err != nil {
		return fmt.Errorf("reading pair %s to index: %w", id, err)
	}
	row, cut := newTrafficIndexRow(pair)
	if err := writeTrafficIndexRow(tx, row); err != nil {
		return fmt.Errorf("indexing pair %s: %w", id, err)
	}
	if err := writeBodyCut(tx, pair.IndexRowID, cut); err != nil {
		return fmt.Errorf("indexing pair %s: %w", id, err)
	}
	return nil
}

// indexCutJoin attaches each pair's body cut flags to a read of request, as
// index_cut.request_body_cut and index_cut.response_body_cut. Both are NULL
// for a pair not yet keyed in the index. The subquery leaves out the key's
// id, so the reads' bare id stays request's; SQLite flattens it into a
// plain join on the key's request_id index.
const indexCutJoin = ` LEFT JOIN (SELECT request_id, request_body_cut, response_body_cut FROM traffic_index_key) index_cut
	ON index_cut.request_id = request.id`

// indexCutColumns selects the flags indexCutJoin attaches.
const indexCutColumns = `index_cut.request_body_cut, index_cut.response_body_cut`

// dbIndexCut holds the columns indexCutColumns selects. NULL reads as not cut.
type dbIndexCut struct {
	RequestBodyCut  sql.NullBool `db:"request_body_cut"`
	ResponseBodyCut sql.NullBool `db:"response_body_cut"`
}

// indexCut returns the flags as the domain reports them.
func (c dbIndexCut) indexCut() domain.IndexCut {
	return domain.IndexCut{RequestBody: c.RequestBodyCut.Bool, ResponseBody: c.ResponseBodyCut.Bool}
}

// writeBodyCut records on the pair's traffic_index_key row which of its
// bodies the body index holds cut (db/migrations/00036_index_body_cut.sql).
func writeBodyCut(tx sqlx.Execer, indexRowID int64, cut bodyCut) error {
	_, err := tx.Exec(`UPDATE traffic_index_key SET request_body_cut = ?, response_body_cut = ? WHERE id = ?`,
		cut.request, cut.response, indexRowID)
	return err
}

// indexAnnotations writes the annotation index row for the pair with id,
// replacing any row it already has. Call it in the transaction that changed
// the pair's note or metadata. It never writes the body index.
func indexAnnotations(tx sqlx.Ext, id uuid.UUID) error {
	if err := keyPair(tx, id); err != nil {
		return err
	}
	var annotations storedAnnotations
	err := sqlx.Get(tx, &annotations, `SELECT k.id AS index_rowid, n.note, r.metadata
		FROM request r
		JOIN traffic_index_key k ON k.request_id = r.id
		LEFT JOIN notes n ON n.request_id = r.id
		WHERE r.id = ?`, id)
	if err != nil {
		return fmt.Errorf("reading the annotations of pair %s to index: %w", id, err)
	}
	if annotations.Metadata.Valid && annotations.Metadata.String != "" && !json.Valid([]byte(annotations.Metadata.String)) {
		return fmt.Errorf("malformed metadata JSON for pair %s", id)
	}
	if err := writeAnnotationIndexRow(tx, newAnnotationIndexRow(annotations)); err != nil {
		return fmt.Errorf("indexing the annotations of pair %s: %w", id, err)
	}
	return nil
}

// reindexAnnotationsBatch rewrites the annotation index rows for every pair
// whose id is in idsJSON (a JSON array of UUID strings) that still exists in
// request. It assigns any missing traffic_index_key rows and replaces the
// batch's traffic_annotation_index rows in set-based statements, never writing
// the body index.
func reindexAnnotationsBatch(tx sqlx.Execer, idsJSON string) error {
	if _, err := tx.Exec(`INSERT INTO traffic_index_key (request_id)
		SELECT r.id
		FROM json_each(?) AS batch
		JOIN request r ON r.id = batch.value
		WHERE NOT EXISTS (SELECT 1 FROM traffic_index_key k WHERE k.request_id = r.id)
		ON CONFLICT (request_id) DO NOTHING`, idsJSON); err != nil {
		return fmt.Errorf("keying pairs to annotation index: %w", err)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO traffic_annotation_index (rowid, note, metadata)
		SELECT k.id,
			`+indexableTextFunction+`(n.note),
			`+indexableTextFunction+`(`+metadataWithoutHasNoteExpr+`)
		FROM json_each(?) AS batch
		JOIN request r ON r.id = batch.value
		JOIN traffic_index_key k ON k.request_id = r.id
		LEFT JOIN notes n ON n.request_id = r.id
		ORDER BY k.id`, idsJSON); err != nil {
		return fmt.Errorf("indexing pair annotations: %w", err)
	}
	return nil
}

const indexableTextFunction = "marasi_indexable_text"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(indexableTextFunction, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case nil:
			return nil, nil
		case string:
			return indexableString(v), nil
		case []byte:
			return indexableHead(v), nil
		default:
			return indexableString(fmt.Sprint(v)), nil
		}
	})
}

// writeTrafficIndexRow replaces the body index row. A plain INSERT over an
// existing rowid would keep the old text matching, so the row is always
// replaced whole. Searches no longer read the body index's note and metadata
// columns (docs/adr/2026-10-14-search-index-splits-annotations-from-bodies.md), so they are written NULL, which also drops the note and
// metadata text a row from an older binary held.
func writeTrafficIndexRow(tx sqlx.Execer, row trafficIndexRow) error {
	_, err := tx.Exec(`INSERT OR REPLACE INTO traffic_index
		(rowid, request_head, request_body, response_head, response_body, note, metadata)
		VALUES (?, ?, ?, ?, ?, NULL, NULL)`,
		row.rowID, row.requestHead, row.requestBody, row.responseHead, row.responseBody)
	return err
}

// writeAnnotationIndexRow replaces the annotation index row, whole for the
// same reason as writeTrafficIndexRow.
func writeAnnotationIndexRow(tx sqlx.Execer, row annotationIndexRow) error {
	_, err := tx.Exec(`INSERT OR REPLACE INTO traffic_annotation_index (rowid, note, metadata) VALUES (?, ?, ?)`,
		row.rowID, row.note, row.metadata)
	return err
}

// splitHTTPMessage splits a raw HTTP message into its head (start line and
// headers) and body at the first blank line. A message without a blank line is
// all head.
func splitHTTPMessage(raw []byte) (head, body []byte) {
	crlf, lf := bytes.Index(raw, []byte("\r\n\r\n")), bytes.Index(raw, []byte("\n\n"))
	switch {
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return raw[:crlf], raw[crlf+4:]
	case lf >= 0:
		return raw[:lf], raw[lf+2:]
	}
	return raw, nil
}

// indexableHead returns a head as valid UTF-8 text without NUL bytes, or nil
// when it is empty.
func indexableHead(head []byte) any {
	if len(head) == 0 {
		return nil
	}
	text := strings.ToValidUTF8(string(head), "�")
	return strings.ReplaceAll(text, "\x00", "�")
}

// indexableBody returns a body as text, or nil when it is empty or binary: it
// contains a NUL byte or is not valid UTF-8.
func indexableBody(body []byte) any {
	if len(body) == 0 || bytes.IndexByte(body, 0) >= 0 || !utf8.Valid(body) {
		return nil
	}
	return string(body)
}

// indexableString returns s as valid UTF-8 text without NUL bytes, or nil when
// it is empty.
func indexableString(s string) any {
	if s == "" {
		return nil
	}
	if strings.IndexByte(s, 0) < 0 && utf8.ValidString(s) {
		return s
	}
	text := strings.ToValidUTF8(s, "\ufffd")
	return strings.ReplaceAll(text, "\x00", "\ufffd")
}

// indexableText returns text as valid UTF-8 without NUL bytes, or nil when it
// is NULL or empty.
func indexableText(text sql.NullString) any {
	if !text.Valid {
		return nil
	}
	return indexableString(text.String)
}
