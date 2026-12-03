package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp/syntax"
	"strings"
	"unicode/utf8"

	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
	"modernc.org/sqlite"
)

const (
	// wsMessageTextCheckFunction checks a repeated-trigram text term against
	// the indexed payload and metadata text of a WebSocket message.
	wsMessageTextCheckFunction = "ws_message_text_check"
	// streamMessageTextCheckFunction checks a repeated-trigram text term
	// against the indexed payload (including protobuf text form) and metadata
	// text of a stream message.
	streamMessageTextCheckFunction = "stream_message_text_check"
	// wsMessageRegexCheckFunction checks a compiled RE2 pattern against the
	// indexed payload and metadata text of a WebSocket message.
	wsMessageRegexCheckFunction = "ws_message_regex_check"
	// streamMessageRegexCheckFunction checks a compiled RE2 pattern against
	// the indexed payload (including protobuf text form) and metadata text of
	// a stream message.
	streamMessageRegexCheckFunction = "stream_message_regex_check"

	// webSocketMessageExists matches pairs whose WebSocket connection has at
	// least one stored WebSocket message.
	webSocketMessageExists = "request.id IN (SELECT c.request_id FROM websocket_connections c WHERE EXISTS (SELECT 1 FROM websocket_messages m WHERE m.connection_id = c.id))"
	// streamMessageExists matches streamed pairs that have at least one stored
	// stream message.
	streamMessageExists = "request.id IN (SELECT request_id FROM stream_messages)"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(wsMessageTextCheckFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		metadata := sqlNullStringArg(args[1])
		column, ok := args[2].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", wsMessageTextCheckFunction, args[2])
		}
		term, ok := args[3].(string)
		if !ok {
			return nil, fmt.Errorf("%s: term is %T, not text", wsMessageTextCheckFunction, args[3])
		}
		match, known, err := wsMessageTextCheck(payload, metadata, column, term)
		return textCheckDriverResult(match, known, err)
	})
	sqlite.MustRegisterDeterministicScalarFunction(streamMessageTextCheckFunction, 9, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		compressed := sqlBoolArg(args[1])
		direction := sqlStringArg(args[2])
		metadata := sqlNullStringArg(args[3])
		requestRaw := rawMessage(args[4])
		responseRaw := rawMessage(args[5])
		responseContentType := sqlStringArg(args[6])
		column, ok := args[7].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", streamMessageTextCheckFunction, args[7])
		}
		term, ok := args[8].(string)
		if !ok {
			return nil, fmt.Errorf("%s: term is %T, not text", streamMessageTextCheckFunction, args[8])
		}
		match, known, err := streamMessageTextCheck(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType, column, term)
		return textCheckDriverResult(match, known, err)
	})
	sqlite.MustRegisterDeterministicScalarFunction(wsMessageRegexCheckFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		metadata := sqlNullStringArg(args[1])
		column, ok := args[2].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", wsMessageRegexCheckFunction, args[2])
		}
		pattern, ok := args[3].(string)
		if !ok {
			return nil, fmt.Errorf("%s: pattern is %T, not text", wsMessageRegexCheckFunction, args[3])
		}
		return wsMessageRegexCheck(payload, metadata, column, pattern)
	})
	sqlite.MustRegisterDeterministicScalarFunction(streamMessageRegexCheckFunction, 9, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		compressed := sqlBoolArg(args[1])
		direction := sqlStringArg(args[2])
		metadata := sqlNullStringArg(args[3])
		requestRaw := rawMessage(args[4])
		responseRaw := rawMessage(args[5])
		responseContentType := sqlStringArg(args[6])
		column, ok := args[7].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", streamMessageRegexCheckFunction, args[7])
		}
		pattern, ok := args[8].(string)
		if !ok {
			return nil, fmt.Errorf("%s: pattern is %T, not text", streamMessageRegexCheckFunction, args[8])
		}
		return streamMessageRegexCheck(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType, column, pattern)
	})
}

func textCheckDriverResult(match, known bool, err error) (driver.Value, error) {
	switch {
	case err != nil:
		return nil, err
	case !known:
		return nil, nil
	case match:
		return int64(1), nil
	default:
		return int64(0), nil
	}
}

func sqlNullStringArg(v driver.Value) sql.NullString {
	switch s := v.(type) {
	case string:
		return sql.NullString{String: s, Valid: true}
	case []byte:
		return sql.NullString{String: string(s), Valid: true}
	default:
		return sql.NullString{}
	}
}

func sqlStringArg(v driver.Value) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return ""
	}
}

func sqlBoolArg(v driver.Value) bool {
	switch b := v.(type) {
	case bool:
		return b
	case int64:
		return b != 0
	default:
		return false
	}
}

func parseMessageIndexColumns(column string) ([]messageIndexColumn, error) {
	switch column {
	case "":
		return []messageIndexColumn{messagePayloadColumn, messageMetadataColumn}, nil
	case string(messagePayloadColumn):
		return []messageIndexColumn{messagePayloadColumn}, nil
	case string(messageMetadataColumn):
		return []messageIndexColumn{messageMetadataColumn}, nil
	default:
		return nil, fmt.Errorf("unknown message index column %q", column)
	}
}

func wsMessageTextCheck(payload []byte, metadata sql.NullString, column, term string) (match, known bool, err error) {
	if !utf8.ValidString(term) {
		return false, false, nil
	}
	columns, err := parseMessageIndexColumns(column)
	if err != nil {
		return false, false, err
	}
	needle, final := foldASCII(term)
	for _, c := range columns {
		raw, err := c.webSocketText(payload, metadata)
		if err != nil {
			continue
		}
		text, _ := raw.(string)
		folded, ascii := foldASCII(text)
		if strings.Contains(folded, needle) {
			return true, true, nil
		}
		final = final && ascii
	}
	return false, final, nil
}

func streamMessageTextCheck(payload []byte, compressed bool, direction string, metadata sql.NullString, requestRaw, responseRaw []byte, responseContentType, column, term string) (match, known bool, err error) {
	if !utf8.ValidString(term) {
		return false, false, nil
	}
	columns, err := parseMessageIndexColumns(column)
	if err != nil {
		return false, false, err
	}
	needle, final := foldASCII(term)
	for _, c := range columns {
		raw, err := c.streamText(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType)
		if err != nil {
			continue
		}
		text, _ := raw.(string)
		folded, ascii := foldASCII(text)
		if strings.Contains(folded, needle) {
			return true, true, nil
		}
		final = final && ascii
	}
	return false, final, nil
}

func wsMessageRegexCheck(payload []byte, metadata sql.NullString, column, pattern string) (driver.Value, error) {
	columns, err := parseMessageIndexColumns(column)
	if err != nil {
		return nil, err
	}
	re, err := cachedQueryPattern(pattern)
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", wsMessageRegexCheckFunction, err)
	}
	for _, c := range columns {
		raw, err := c.webSocketText(payload, metadata)
		if err != nil {
			continue
		}
		if text, ok := raw.(string); ok && re.matchString(text) {
			return int64(1), nil
		}
	}
	return int64(0), nil
}

func streamMessageRegexCheck(payload []byte, compressed bool, direction string, metadata sql.NullString, requestRaw, responseRaw []byte, responseContentType, column, pattern string) (driver.Value, error) {
	columns, err := parseMessageIndexColumns(column)
	if err != nil {
		return nil, err
	}
	re, err := cachedQueryPattern(pattern)
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", streamMessageRegexCheckFunction, err)
	}
	for _, c := range columns {
		raw, err := c.streamText(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType)
		if err != nil {
			continue
		}
		if text, ok := raw.(string); ok && re.matchString(text) {
			return int64(1), nil
		}
	}
	return int64(0), nil
}

// messageTextRegex translates regex(websocket_message, "<pattern>") and
// regex(stream_message, "<pattern>"). Trigrams extracted from pattern select
// candidate messages from message_index, and a scalar check settles each
// candidate with RE2 over the shared message-text helper.
func (t *queryTranslator) messageTextRegex(rhs *expr.Expr, name, kind, pattern string) (string, error) {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return "", t.errorAt(rhs, "%s", err)
	}
	trigrams := regexpTrigramQuery(parsed)
	switch trigrams.op {
	case trigramRequiresNothing:
		return "", t.errorAt(rhs, `a regex on %s needs a literal of at least %d characters, as in regex(%s, "card=\\d{16}")`,
			name, minTextTermLength, name)
	case trigramNone:
		t.text = true
		return "0", nil
	}
	t.text = true
	candidates := trigrams.String()
	switch kind {
	case messageKindWebSocket:
		t.bind(candidates, kind)
		search := "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
			" JOIN websocket_messages m ON m.id = k.message_id" +
			" WHERE message_index MATCH ? AND k.kind = ?" + t.messageAfterBound()
		t.bind(pattern)
		return "request.id IN (" + search + " AND " + wsMessageRegexCheckFunction + "(m.payload, m.metadata, '', ?))", nil
	case messageKindStream:
		t.bind(candidates, kind)
		search := "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
			" JOIN stream_messages m ON m.id = k.message_id" +
			" JOIN request r ON r.id = k.request_id" +
			" WHERE message_index MATCH ? AND k.kind = ?" + t.messageAfterBound()
		t.bind(pattern)
		return "request.id IN (" + search + " AND " + streamMessageRegexCheckFunction + "(m.payload, m.compressed, m.direction, m.metadata, r.request_raw, r.response_raw, r.content_type, '', ?))", nil
	default:
		return "0", nil
	}
}

// messageHas translates websocket_message:... and stream_message:... .
// Unquoted :* checks whether the pair has any stored message of that kind;
// any other value searches message_index for that kind.
func (t *queryTranslator) messageHas(lhs, rhs *expr.Expr, name, kind string, path []string) (string, error) {
	if len(path) > 0 {
		return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
	}
	if t.sourceToken(rhs) == "*" {
		switch kind {
		case messageKindWebSocket:
			return webSocketMessageExists, nil
		case messageKindStream:
			return streamMessageExists, nil
		}
	}
	term, ok := t.textTerm(rhs)
	if !ok {
		return "", t.errorAt(rhs, "expected text to search for, for example \"token\"")
	}
	if utf8.RuneCountInString(term) < minTextTermLength {
		return "", t.errorAt(rhs, "text term %q is shorter than %d characters; search for a longer term", term, minTextTermLength)
	}
	phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	return "request.id IN (" + t.messageSearch(kind, term, phrase) + ")", nil
}

// messageSearch selects the request_ids of pairs that have an indexed message
// of kind (or either kind when kind is "") whose payload or metadata contains
// term (quoted for FTS5 in phrase).
//
// Inside a walk window (t.windowed), message_index is bounded by the window's
// pair request_id range via idx_message_index_key_request_kind_id — never by
// message_index_key.id — so long-lived WebSocket connections or streamed pairs
// whose messages arrived long after capture are never missed.
func (t *queryTranslator) messageSearch(kind, term, phrase string) string {
	t.text = true
	windowed := t.windowed && t.planner.window != nil
	if windowed && !t.planner.window.hasReqRange {
		return "SELECT request_id FROM message_index_key WHERE 0"
	}
	if !repeatsTrigram(term) {
		if windowed {
			t.bind(t.planner.window.reqFrom, t.planner.window.reqTo)
			sql := "SELECT k.request_id FROM message_index_key k CROSS JOIN message_index ON message_index.rowid = k.id WHERE k.request_id BETWEEN ? AND ?"
			if kind != "" {
				t.bind(kind)
				sql += " AND k.kind = ?"
			}
			t.bind(phrase)
			return sql + " AND message_index MATCH ?"
		}
		t.bind(phrase)
		sql := "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid WHERE message_index MATCH ?"
		if kind != "" {
			t.bind(kind)
			sql += " AND k.kind = ?"
		}
		return sql + t.messageAfterBound()
	}
	if kind == "" {
		return t.messageSearch(messageKindWebSocket, term, phrase) + " UNION " + t.messageSearch(messageKindStream, term, phrase)
	}
	candidates := "(" + strings.Join(uniqueTrigramPhrases(termTrigrams(term)), " AND ") + ")"
	switch kind {
	case messageKindWebSocket:
		var search string
		if windowed {
			t.bind(t.planner.window.reqFrom, t.planner.window.reqTo, kind, candidates)
			search = "SELECT k.request_id FROM message_index_key k CROSS JOIN message_index ON message_index.rowid = k.id" +
				" JOIN websocket_messages m ON m.id = k.message_id" +
				" WHERE k.request_id BETWEEN ? AND ? AND k.kind = ? AND message_index MATCH ?"
		} else {
			t.bind(candidates, kind)
			search = "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
				" JOIN websocket_messages m ON m.id = k.message_id" +
				" WHERE message_index MATCH ? AND k.kind = ?" + t.messageAfterBound()
		}
		t.bind(term, phrase)
		return search + " AND CASE " + wsMessageTextCheckFunction + "(m.payload, m.metadata, '', ?) WHEN 1 THEN 1 WHEN 0 THEN 0" +
			" ELSE EXISTS (SELECT 1 FROM message_index WHERE message_index MATCH ? AND message_index.rowid = k.id) END"
	case messageKindStream:
		var search string
		if windowed {
			t.bind(t.planner.window.reqFrom, t.planner.window.reqTo, kind, candidates)
			search = "SELECT k.request_id FROM message_index_key k CROSS JOIN message_index ON message_index.rowid = k.id" +
				" JOIN stream_messages m ON m.id = k.message_id" +
				" JOIN request r ON r.id = k.request_id" +
				" WHERE k.request_id BETWEEN ? AND ? AND k.kind = ? AND message_index MATCH ?"
		} else {
			t.bind(candidates, kind)
			search = "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
				" JOIN stream_messages m ON m.id = k.message_id" +
				" JOIN request r ON r.id = k.request_id" +
				" WHERE message_index MATCH ? AND k.kind = ?" + t.messageAfterBound()
		}
		t.bind(term, phrase)
		return search + " AND CASE " + streamMessageTextCheckFunction + "(m.payload, m.compressed, m.direction, m.metadata, r.request_raw, r.response_raw, r.content_type, '', ?) WHEN 1 THEN 1 WHEN 0 THEN 0" +
			" ELSE EXISTS (SELECT 1 FROM message_index WHERE message_index MATCH ? AND message_index.rowid = k.id) END"
	default:
		return "SELECT request_id FROM message_index_key WHERE 0"
	}
}

// messageAfterBound returns the condition, with a leading AND, that limits a
// search of message_index to rowids that pairs above after can have, or ""
// without after.
func (t *queryTranslator) messageAfterBound() string {
	if t.after == nil {
		return ""
	}
	t.bind(*t.after)
	return " AND message_index.rowid >= (SELECT min(id) FROM message_index_key WHERE request_id > ?)"
}
