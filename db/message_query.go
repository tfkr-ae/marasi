package db

import (
	"errors"
	"fmt"
	"io"
	"regexp/syntax"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"go.einride.tech/aip/filtering"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

// messageFieldKind is how a declared scoped message field is compared.
type messageFieldKind int

const (
	// msgFieldExactText compares with = and !=, exact case unless foldCase is
	// set, with optional leading/trailing * wildcards, and supports regex().
	msgFieldExactText messageFieldKind = iota
	// msgFieldInteger compares with = != < <= > >= against whole numbers, and
	// with :* when hasPresence is set.
	msgFieldInteger
	// msgFieldOpcode compares WebSocket opcodes with whole numbers (= != < <= > >=)
	// or case-insensitive RFC 6455 names (text, binary, close, ping, pong) with = and !=.
	msgFieldOpcode
	// msgFieldBoolean compares with = and != against bare true or false.
	msgFieldBoolean
	// msgFieldTimestamp compares with = != < <= > >= against RFC 3339 timestamps.
	msgFieldTimestamp
	// msgFieldMetadata is the root of metadata:"..." (indexed text) and
	// metadata.<key> (=, !=, :*, regex).
	msgFieldMetadata
	// msgFieldIndexedText matches payload:"..." and regex(payload, "...")
	// through message_index with candidate verification.
	msgFieldIndexedText
)

type messageField struct {
	kind        messageFieldKind
	column      string
	hasPresence bool
	foldCase    bool
}

// messageScope describes one scoped message query domain (websocket_message
// or stream_message) so both scopes share one AIP-160 translator.
type messageScope struct {
	name           string
	kind           string
	table          string
	scopeColumn    string
	metadataColumn string
	regexHint      string
	fields         map[string]messageField
	textCheckFunc  string
	regexCheckFunc string
	// checkJoin optionally returns an extra SQL JOIN clause needed to supply
	// parent pair columns to checkArgs (e.g. joining request r2 for stream
	// messages inside repeated-trigram subqueries).
	checkJoin func(tableAlias, pairAlias string) string
	// checkArgs returns the SQL column expressions passed before (column, term)
	// to textCheckFunc or regexCheckFunc, using tableAlias as the message table
	// alias (e.g. "m" or "m2") and pairAlias as the parent pair alias ("r" or "r2").
	checkArgs func(tableAlias, pairAlias string) string
}

// webSocketOpcodeNames maps lowercase RFC 6455 opcode names to their wire
// integers.
var webSocketOpcodeNames = map[string]int64{
	"text":   1,
	"binary": 2,
	"close":  8,
	"ping":   9,
	"pong":   10,
}

// webSocketMessageScope declares the AIP-160 fields for
// GET /websocket/{connection_id}/message?q=... and
// GET /traffic/query?scope=websocket_message.
var webSocketMessageScope = messageScope{
	name:           "websocket_message",
	kind:           messageKindWebSocket,
	table:          "websocket_messages",
	scopeColumn:    "connection_id",
	metadataColumn: "CAST(m.metadata AS TEXT)",
	regexHint:      "payload, direction, or a metadata key",
	fields: map[string]messageField{
		"payload":     {kind: msgFieldIndexedText, column: string(messagePayloadColumn)},
		"metadata":    {kind: msgFieldMetadata, column: "CAST(m.metadata AS TEXT)"},
		"direction":   {kind: msgFieldExactText, column: "m.direction"},
		"opcode":      {kind: msgFieldOpcode, column: "m.opcode"},
		"frame_count": {kind: msgFieldInteger, column: "m.frame_count"},
		"length":      {kind: msgFieldInteger, column: "coalesce(octet_length(m.payload), 0)"},
		"compressed":  {kind: msgFieldBoolean, column: "m.compressed"},
		"is_binary":   {kind: msgFieldBoolean, column: "m.is_binary"},
		"created_at":  {kind: msgFieldTimestamp, column: sqlEpochSeconds("m.created_at")},
	},
	textCheckFunc:  wsMessageTextCheckFunction,
	regexCheckFunc: wsMessageRegexCheckFunction,
	checkArgs: func(alias, _ string) string {
		return alias + ".payload, " + alias + ".metadata"
	},
}

// streamMessageScope declares the AIP-160 fields for
// GET /stream/{pair_id}/message?q=... and
// GET /traffic/query?scope=stream_message.
var streamMessageScope = messageScope{
	name:           "stream_message",
	kind:           messageKindStream,
	table:          "stream_messages",
	scopeColumn:    "request_id",
	metadataColumn: "CAST(m.metadata AS TEXT)",
	regexHint:      "payload, direction, framing, or a metadata key",
	fields: map[string]messageField{
		"payload":    {kind: msgFieldIndexedText, column: string(messagePayloadColumn)},
		"metadata":   {kind: msgFieldMetadata, column: "CAST(m.metadata AS TEXT)"},
		"direction":  {kind: msgFieldExactText, column: "m.direction"},
		"framing":    {kind: msgFieldExactText, column: "m.framing"},
		"flags":      {kind: msgFieldInteger, column: "m.flags", hasPresence: true},
		"length":     {kind: msgFieldInteger, column: "coalesce(octet_length(m.payload), 0)"},
		"compressed": {kind: msgFieldBoolean, column: "m.compressed"},
		"created_at": {kind: msgFieldTimestamp, column: sqlEpochSeconds("m.created_at")},
	},
	textCheckFunc:  streamMessageTextCheckFunction,
	regexCheckFunc: streamMessageRegexCheckFunction,
	checkJoin: func(tableAlias, pairAlias string) string {
		return "JOIN request " + pairAlias + " ON " + pairAlias + ".id = " + tableAlias + ".request_id"
	},
	checkArgs: func(tableAlias, pairAlias string) string {
		return tableAlias + ".payload, " + tableAlias + ".compressed, " + tableAlias + ".direction, " + tableAlias + ".metadata, " +
			pairAlias + ".request_raw, " + pairAlias + ".response_raw, " + pairAlias + ".content_type"
	},
}

// messageQuery is a translated scoped message query. where is an SQL condition
// over the scope's message table aliased as m, empty when the query has no
// constraint.
type messageQuery struct {
	where string
	args  []any
	// text is true when the query reads message_index, so callers must flush
	// message_index_pending before running it.
	text bool
}

// ValidateWebSocketMessageQuery checks a websocket_message query without
// touching a database. It returns the exact *domain.QueryError that
// QueryMessages returns for the same text.
func ValidateWebSocketMessageQuery(text string) error {
	_, err := translateMessageQuery(webSocketMessageScope, text, uuid.Nil)
	return err
}

// ValidateStreamMessageQuery checks a stream_message query without touching a
// database. It returns the exact *domain.QueryError that QueryStreamMessages
// returns for the same text.
func ValidateStreamMessageQuery(text string) error {
	_, err := translateMessageQuery(streamMessageScope, text, uuid.Nil)
	return err
}

// translateMessageQuery parses query as an AIP-160 filter, checks it against
// scope's declared fields, and translates it to SQL scoped to scopeID. Invalid
// queries return a *domain.QueryError.
func translateMessageQuery(scope messageScope, query string, scopeID uuid.UUID) (messageQuery, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return messageQuery{}, nil
	}
	t := &messageQueryTranslator{
		scope:   scope,
		scopeID: scopeID,
		raw:     query,
		lead:    len(query) - len(strings.TrimLeft(query, " \t\r\n\v\f")),
	}
	if len(query) > maxQueryLength {
		return messageQuery{}, &domain.QueryError{
			Message:  fmt.Sprintf("query is longer than %d bytes", maxQueryLength),
			Position: 1,
		}
	}

	var parser filtering.Parser
	parser.Init(query)
	parsed, err := parser.Parse()
	if err != nil {
		return messageQuery{}, t.parseError(err)
	}
	t.positions = parsed.GetSourceInfo().GetPositions()

	where, err := t.condition(parsed.GetExpr())
	if err != nil {
		return messageQuery{}, err
	}
	return messageQuery{where: where, args: t.args, text: t.text}, nil
}

type messageQueryTranslator struct {
	scope     messageScope
	scopeID   uuid.UUID
	raw       string
	lead      int
	positions map[int64]int32
	args      []any
	depth     int
	text      bool
}

func (t *messageQueryTranslator) bind(values ...any) {
	t.args = append(t.args, values...)
}

func (t *messageQueryTranslator) position(offset int32) int {
	end := t.lead + int(offset)
	if end > len(t.raw) {
		end = len(t.raw)
	}
	return utf8.RuneCountInString(t.raw[:end]) + 1
}

func (t *messageQueryTranslator) errorAt(e *expr.Expr, format string, args ...any) error {
	return &domain.QueryError{
		Message:  fmt.Sprintf(format, args...),
		Position: t.position(t.positions[e.GetId()]),
	}
}

func (t *messageQueryTranslator) parseError(err error) error {
	if message, offset, ok := invalidEscape(strings.TrimSpace(t.raw)); ok {
		return &domain.QueryError{Message: message, Position: t.position(offset)}
	}
	type positioned interface {
		Position() filtering.Position
		Message() string
	}
	var deepest positioned
	var cause error
	for e := err; e != nil; e = errors.Unwrap(e) {
		if p, ok := e.(positioned); ok {
			deepest = p
			cause = nil
			continue
		}
		cause = e
	}
	if deepest == nil {
		return &domain.QueryError{Message: err.Error(), Position: 1}
	}
	message := deepest.Message()
	offset := deepest.Position().Offset
	switch {
	case errors.Is(cause, io.EOF):
		message = "unexpected end of query"
	case cause != nil:
		message = cause.Error()
	case strings.HasPrefix(message, "unexpected "):
		message, offset = t.unexpectedToken(offset)
	case strings.HasPrefix(message, "expected "):
		message = "expected " + describeTokenType(strings.TrimPrefix(message, "expected "))
	}
	return &domain.QueryError{Message: message, Position: t.position(offset)}
}

func (t *messageQueryTranslator) unexpectedToken(offset int32) (string, int32) {
	trimmed := strings.TrimSpace(t.raw)
	var lexer filtering.Lexer
	lexer.Init(trimmed[offset:])
	next := func() (filtering.Token, bool) {
		for {
			token, err := lexer.Lex()
			if err != nil {
				return filtering.Token{}, false
			}
			if token.Type != filtering.TokenTypeWhitespace {
				return token, true
			}
		}
	}
	token, ok := next()
	if !ok {
		return "unexpected end of query", int32(len(trimmed))
	}
	offset += token.Position.Offset
	switch token.Type {
	case filtering.TokenTypeAnd, filtering.TokenTypeOr, filtering.TokenTypeNot:
		if _, more := next(); !more {
			return fmt.Sprintf("expected a condition after %s", token.Value), offset
		}
	case filtering.TokenTypeNumber, filtering.TokenTypeHexNumber:
		return fmt.Sprintf("%s is not a valid number", token.Value), offset
	}
	return fmt.Sprintf("unexpected %q", token.Value), offset
}

func (t *messageQueryTranslator) condition(e *expr.Expr) (string, error) {
	t.depth++
	defer func() { t.depth-- }()
	if t.depth > maxQueryDepth {
		return "", t.errorAt(e, "query nests more than %d conditions; use fewer conditions or less nesting", maxQueryDepth)
	}
	call := e.GetCallExpr()
	if call == nil {
		// Bare text searches payload and metadata via message_index.
		return t.textMatch(e, "")
	}
	args := call.GetArgs()
	switch call.GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd:
		return t.junction("AND", args)
	case filtering.FunctionOr:
		return t.junction("OR", args)
	case filtering.FunctionNot:
		inner, err := t.condition(args[0])
		if err != nil {
			return "", err
		}
		return "NOT coalesce((" + inner + "), 0)", nil
	case filtering.FunctionHas:
		return t.has(e, args[0], args[1])
	case regexFunction:
		return t.regex(e, args)
	}
	if op, ok := comparisonOperators[call.GetFunction()]; ok {
		return t.comparison(e, op, args[0], args[1])
	}
	return "", t.errorAt(e, "unknown function %q", call.GetFunction())
}

func (t *messageQueryTranslator) junction(op string, args []*expr.Expr) (string, error) {
	parts := make([]string, len(args))
	for i, arg := range args {
		part, err := t.condition(arg)
		if err != nil {
			return "", err
		}
		parts[i] = "(" + part + ")"
	}
	return strings.Join(parts, " "+op+" "), nil
}

func (t *messageQueryTranslator) field(e *expr.Expr) (string, messageField, []string, error) {
	name, path, err := t.fieldName(e)
	if err != nil {
		return "", messageField{}, nil, err
	}
	field, ok := t.scope.fields[name]
	if !ok {
		return "", messageField{}, nil, t.errorAt(e, "unknown field %q", strings.Join(append([]string{name}, path...), "."))
	}
	return name, field, path, nil
}

func (t *messageQueryTranslator) fieldName(e *expr.Expr) (string, []string, error) {
	var path []string
	for {
		switch kind := e.GetExprKind().(type) {
		case *expr.Expr_IdentExpr:
			return kind.IdentExpr.GetName(), path, nil
		case *expr.Expr_SelectExpr:
			path = append([]string{kind.SelectExpr.GetField()}, path...)
			e = kind.SelectExpr.GetOperand()
		default:
			return "", nil, t.errorAt(e, "expected a field name before the comparison")
		}
	}
}

func (t *messageQueryTranslator) has(e, lhs, rhs *expr.Expr) (string, error) {
	name, field, path, err := t.field(lhs)
	if err != nil {
		return "", err
	}
	switch field.kind {
	case msgFieldInteger:
		if !field.hasPresence {
			break
		}
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		if rhs.GetConstExpr().GetStringValue() != "*" {
			return "", t.errorAt(e, "operator : on %s takes only *, as in %s:*; use = or another comparison", name, name)
		}
		return field.column + " IS NOT NULL", nil

	case msgFieldIndexedText:
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		return t.textMatch(rhs, field.column)

	case msgFieldExactText:
		return "", t.errorAt(e, "operator : is not supported on %s; use = or !=, with * at the start or end", name)

	case msgFieldMetadata:
		if len(path) > 0 {
			if rhs.GetConstExpr().GetStringValue() != "*" {
				return "", t.errorAt(e, "operator : on a metadata key takes only *, as in metadata.%s:*; use = or != to compare its value", strings.Join(path, "."))
			}
			jsonPath, err := t.metadataPath(lhs, path)
			if err != nil {
				return "", err
			}
			t.bind(jsonPath)
			return "CASE WHEN json_valid(" + field.column + ") THEN json_type(" + field.column + ", ?) IS NOT NULL ELSE 0 END", nil
		}
		return t.textMatch(rhs, string(messageMetadataColumn))
	}
	return "", t.errorAt(e, "operator : is not supported on %s; use = or another comparison", name)
}

func (t *messageQueryTranslator) textMatch(e *expr.Expr, column string) (string, error) {
	term, ok := t.textTerm(e)
	if !ok {
		return "", t.errorAt(e, "expected text to search for, for example \"token\"")
	}
	if utf8.RuneCountInString(term) < minTextTermLength {
		return "", t.errorAt(e, "text term %q is shorter than %d characters; search for a longer term", term, minTextTermLength)
	}
	t.text = true
	phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	filter := "{payload metadata}"
	if column != "" {
		filter = column
	}
	if !repeatsTrigram(term) {
		t.bind(t.scopeID, t.scope.kind, filter+" : "+phrase)
		return "m.id IN (SELECT k.message_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
			" WHERE k." + t.scope.scopeColumn + " = ? AND k.kind = ? AND message_index MATCH ?)", nil
	}
	candidates := bodyCandidates(filter, term, phrase)
	t.bind(t.scopeID, t.scope.kind, candidates, column, term, filter+" : "+phrase)
	join := ""
	if t.scope.checkJoin != nil {
		join = " " + t.scope.checkJoin("m2", "r2")
	}
	return "m.id IN (SELECT k.message_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
		" JOIN " + t.scope.table + " m2 ON m2.id = k.message_id" + join +
		" WHERE k." + t.scope.scopeColumn + " = ? AND k.kind = ? AND message_index MATCH ?" +
		" AND CASE " + t.scope.textCheckFunc + "(" + t.scope.checkArgs("m2", "r2") + ", ?, ?) WHEN 1 THEN 1 WHEN 0 THEN 0" +
		" ELSE EXISTS (SELECT 1 FROM message_index WHERE message_index MATCH ? AND message_index.rowid = k.id) END)", nil
}

func (t *messageQueryTranslator) regex(e *expr.Expr, args []*expr.Expr) (string, error) {
	if len(args) != 2 {
		return "", t.errorAt(e, `regex takes a field and a quoted pattern, as in regex(payload, "token=\\w+")`)
	}
	lhs, rhs := args[0], args[1]
	switch lhs.GetExprKind().(type) {
	case *expr.Expr_IdentExpr, *expr.Expr_SelectExpr:
	default:
		return "", t.errorAt(lhs, `regex needs a field name first, as in regex(payload, "token=\\w+")`)
	}
	name, field, path, err := t.field(lhs)
	if err != nil {
		return "", err
	}
	if field.kind != msgFieldMetadata && len(path) > 0 {
		return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
	}
	constant, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue)
	if !ok {
		example := name + `, "pattern"`
		if field.kind == msgFieldMetadata {
			example = `metadata.extension, "^\\d+$"`
			if len(path) > 0 {
				example = metadataFieldText(path) + `, "^\\d+$"`
			}
		}
		return "", t.errorAt(rhs, `regex needs a quoted pattern, as in regex(%s)`, example)
	}
	pattern := constant.StringValue
	if strings.ContainsRune(pattern, '\b') {
		return "", t.errorAt(rhs, `\b in a quoted string is a backspace; write \\b for a word boundary`)
	}
	if _, err := compiledQueryRegexp(pattern); err != nil {
		return "", t.errorAt(rhs, "%s", err)
	}

	switch field.kind {
	case msgFieldExactText:
		t.bind(pattern)
		return regexMatchFunction + "(NULLIF(" + field.column + ", ''), ?)", nil

	case msgFieldMetadata:
		if len(path) == 0 {
			return "", t.errorAt(lhs, `regex needs a metadata key, as in regex(metadata.extension, "^\\d+$")`)
		}
		jsonPath, err := t.metadataPath(lhs, path)
		if err != nil {
			return "", err
		}
		t.bind(jsonPath, jsonPath, pattern)
		return "CASE WHEN json_valid(" + field.column + ") AND json_type(" + field.column + ", ?) = 'text' THEN " +
			regexMatchFunction + "(json_extract(" + field.column + ", ?), ?) ELSE 0 END", nil

	case msgFieldIndexedText:
		return t.indexedTextRegex(rhs, name, field.column, pattern)
	}
	return "", t.errorAt(lhs, "regex is not supported on %s; use it on %s", name, t.scope.regexHint)
}

func (t *messageQueryTranslator) indexedTextRegex(rhs *expr.Expr, name, column, pattern string) (string, error) {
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
	candidates := column + " : (" + trigrams.String() + ")"
	t.bind(t.scopeID, t.scope.kind, candidates, column, pattern)
	return "m.id IN (SELECT k.message_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
		" WHERE k." + t.scope.scopeColumn + " = ? AND k.kind = ? AND message_index MATCH ?)" +
		" AND " + t.scope.regexCheckFunc + "(" + t.scope.checkArgs("m", "r") + ", ?, ?)", nil
}

func (t *messageQueryTranslator) comparison(e *expr.Expr, op string, lhs, rhs *expr.Expr) (string, error) {
	name, field, path, err := t.field(lhs)
	if err != nil {
		return "", err
	}
	if field.kind != msgFieldMetadata && len(path) > 0 {
		return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
	}

	switch field.kind {
	case msgFieldIndexedText:
		return "", t.errorAt(e, "operator %s is not supported on %s; use :, for example %s:\"text\"", op, name, name)

	case msgFieldExactText:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on %s; use = or !=", op, name)
		}
		value, ok := literalText(rhs)
		if !ok {
			return "", t.errorAt(rhs, "%s needs a text value, for example %s = \"value\"", name, name)
		}
		return negate(op, t.matchExactText(field, value)), nil

	case msgFieldInteger:
		value := rhs.GetConstExpr()
		if value == nil {
			return "", t.errorAt(rhs, "%s needs a whole number", name)
		}
		if _, ok := value.GetConstantKind().(*expr.Constant_Int64Value); !ok {
			return "", t.errorAt(rhs, "%s needs a whole number", name)
		}
		return t.compare(field.column, op, value.GetInt64Value()), nil

	case msgFieldOpcode:
		return t.opcodeComparison(e, op, field, rhs)

	case msgFieldBoolean:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on %s; use = or !=", op, name)
		}
		val, ok := parseBoolLiteral(rhs)
		if !ok {
			return "", t.errorAt(rhs, "%s needs true or false, for example %s = true", name, name)
		}
		cond := field.column + " = 0"
		if val {
			cond = field.column + " != 0"
		}
		return negate(op, cond), nil

	case msgFieldTimestamp:
		value, err := t.timestamp(rhs, name)
		if err != nil {
			return "", err
		}
		return t.compare(field.column, op, float64(value.UnixNano())/1e9), nil

	case msgFieldMetadata:
		if len(path) == 0 {
			return "", t.errorAt(lhs, "compare a metadata key, for example metadata.extension = \"value\"")
		}
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on metadata keys; use = or !=", op)
		}
		jsonPath, err := t.metadataPath(lhs, path)
		if err != nil {
			return "", err
		}
		cond, err := t.metadataEquals(field.column, rhs, jsonPath)
		if err != nil {
			return "", err
		}
		return negate(op, cond), nil
	}
	return "", t.errorAt(lhs, "unknown field %q", name)
}

func (t *messageQueryTranslator) opcodeComparison(e *expr.Expr, op string, field messageField, rhs *expr.Expr) (string, error) {
	if constant := rhs.GetConstExpr(); constant != nil {
		if intVal, ok := constant.GetConstantKind().(*expr.Constant_Int64Value); ok {
			return t.compare(field.column, op, intVal.Int64Value), nil
		}
	}
	if name, ok := literalText(rhs); ok {
		code, valid := webSocketOpcodeNames[strings.ToLower(name)]
		if !valid {
			return "", t.errorAt(rhs, "unknown opcode %q; use a whole number or one of text, binary, close, ping, pong", name)
		}
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported with opcode name %q; use = or !=, or compare opcode with a whole number", op, name)
		}
		return t.compare(field.column, op, code), nil
	}
	return "", t.errorAt(rhs, "opcode needs a whole number or one of text, binary, close, ping, pong")
}

func parseBoolLiteral(e *expr.Expr) (bool, bool) {
	switch kind := e.GetExprKind().(type) {
	case *expr.Expr_ConstExpr:
		if b, ok := kind.ConstExpr.GetConstantKind().(*expr.Constant_BoolValue); ok {
			return b.BoolValue, true
		}
	case *expr.Expr_IdentExpr:
		switch kind.IdentExpr.GetName() {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

func (t *messageQueryTranslator) compare(column, op string, value any) string {
	t.bind(value)
	if op == "!=" {
		return negate(op, column+" = ?")
	}
	return column + " " + op + " ?"
}

func (t *messageQueryTranslator) matchExactText(field messageField, value string) string {
	column, foldCase := field.column, field.foldCase
	collate := ""
	if foldCase {
		collate = " COLLATE NOCASE"
	}
	core := value
	leadingWildcard := strings.HasPrefix(core, "*")
	if leadingWildcard {
		core = core[1:]
	}
	trailingWildcard := strings.HasSuffix(core, "*")
	if trailingWildcard {
		core = core[:len(core)-1]
	}
	switch {
	case (leadingWildcard || trailingWildcard) && core == "":
		return column + " IS NOT NULL"
	case leadingWildcard && trailingWildcard:
		t.bind(core)
		if foldCase {
			return "instr(upper(" + column + "), upper(?)) > 0"
		}
		return "instr(" + column + ", ?) > 0"
	case trailingWildcard:
		t.bind(core, core)
		return "substr(" + column + ", 1, length(?)) = ?" + collate
	case leadingWildcard:
		t.bind(core, core)
		return "substr(" + column + ", -length(?)) = ?" + collate
	default:
		t.bind(core)
		return column + " = ?" + collate
	}
}

func (t *messageQueryTranslator) textTerm(e *expr.Expr) (string, bool) {
	if text, ok := literalText(e); ok {
		return text, true
	}
	switch e.GetConstExpr().GetConstantKind().(type) {
	case *expr.Constant_Int64Value, *expr.Constant_DoubleValue, *expr.Constant_Uint64Value:
		return t.sourceToken(e), true
	}
	return "", false
}

func (t *messageQueryTranslator) sourceToken(e *expr.Expr) string {
	start := t.lead + int(t.positions[e.GetId()])
	if start > len(t.raw) {
		return ""
	}
	token := t.raw[start:]
	if end := strings.IndexAny(token, " \t\r\n\v\f()"); end >= 0 {
		token = token[:end]
	}
	return token
}

func (t *messageQueryTranslator) timestamp(e *expr.Expr, name string) (time.Time, error) {
	value := e
	if call := e.GetCallExpr(); call != nil && call.GetFunction() == filtering.FunctionTimestamp && len(call.GetArgs()) == 1 {
		value = call.GetArgs()[0]
	}
	text := value.GetConstExpr().GetStringValue()
	if _, ok := value.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue); !ok {
		return time.Time{}, t.errorAt(e, "%s needs an RFC 3339 timestamp, for example %s > \"2024-01-02T15:04:05Z\"", name, name)
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, t.errorAt(value, "%q is not an RFC 3339 timestamp, for example \"2024-01-02T15:04:05Z\"", text)
	}
	return parsed, nil
}

func (t *messageQueryTranslator) metadataPath(lhs *expr.Expr, keys []string) (string, error) {
	var b strings.Builder
	b.WriteString("$")
	for _, key := range keys {
		if strings.ContainsAny(key, `"\`) {
			return "", t.errorAt(lhs, "metadata key %q cannot contain a quote or backslash", key)
		}
		b.WriteString(`."`)
		b.WriteString(key)
		b.WriteString(`"`)
	}
	return b.String(), nil
}

func (t *messageQueryTranslator) metadataEquals(column string, rhs *expr.Expr, path string) (string, error) {
	var jsonTypes string
	var value any
	switch kind := rhs.GetExprKind().(type) {
	case *expr.Expr_ConstExpr:
		switch constant := kind.ConstExpr.GetConstantKind().(type) {
		case *expr.Constant_StringValue:
			jsonTypes, value = "('text')", constant.StringValue
		case *expr.Constant_Int64Value:
			jsonTypes, value = "('integer', 'real')", constant.Int64Value
		case *expr.Constant_DoubleValue:
			jsonTypes, value = "('integer', 'real')", constant.DoubleValue
		}
	case *expr.Expr_IdentExpr:
		switch name := kind.IdentExpr.GetName(); name {
		case "true", "false", "null":
			t.bind(path)
			return "CASE WHEN json_valid(" + column + ") THEN json_type(" + column + ", ?) = '" + name + "' ELSE 0 END", nil
		default:
			jsonTypes, value = "('text')", name
		}
	}
	if value == nil {
		return "", t.errorAt(rhs, "metadata keys compare with a string, number, true, false, or null")
	}
	t.bind(path, path, value)
	return "CASE WHEN json_valid(" + column + ") THEN (json_type(" + column + ", ?) IN " + jsonTypes + " AND json_extract(" + column + ", ?) = ?) ELSE 0 END", nil
}
