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

// maxQueryLength caps a query in bytes so a pathological query cannot make the
// recursive parser and translator run away.
const maxQueryLength = 8192

// maxQueryDepth caps how deeply a query's conditions nest. AND and OR chains
// nest one level per condition, as does each NOT, and SQLite rejects an
// expression nested more than 1000 levels, so a query within the length cap
// could still fail as a database error instead of an invalid query.
const maxQueryDepth = 200

// minTextTermLength is the shortest text term the trigram index can find.
// Shorter terms would silently match nothing, so they are rejected.
const minTextTermLength = 3

var comparisonOperators = map[string]string{
	filtering.FunctionEquals:        "=",
	filtering.FunctionNotEquals:     "!=",
	filtering.FunctionLessThan:      "<",
	filtering.FunctionLessEquals:    "<=",
	filtering.FunctionGreaterThan:   ">",
	filtering.FunctionGreaterEquals: ">=",
}

// aip160Translator holds the shared AIP-160 parsing, error-position mapping,
// parameter binding, and literal/comparison/metadata/timestamp translation
// embedded by both traffic and scoped message query translators.
type aip160Translator struct {
	raw       string
	lead      int
	positions map[int64]int32
	args      []any
	depth     int
}

// parseAIP160Query parses query as an AIP-160 filter after enforcing
// maxQueryLength. For an empty or whitespace-only query it returns a nil expr
// and nil error; invalid queries return a *domain.QueryError.
func parseAIP160Query(query string) (aip160Translator, *expr.Expr, error) {
	if strings.TrimSpace(query) == "" {
		return aip160Translator{}, nil, nil
	}
	if len(query) > maxQueryLength {
		return aip160Translator{}, nil, &domain.QueryError{
			Message:  fmt.Sprintf("query is longer than %d bytes", maxQueryLength),
			Position: 1,
		}
	}
	t := aip160Translator{
		raw:  query,
		lead: len(query) - len(strings.TrimLeft(query, " \t\r\n\v\f")),
	}
	var parser filtering.Parser
	parser.Init(query)
	parsed, err := parser.Parse()
	if err != nil {
		return aip160Translator{}, nil, t.parseError(err)
	}
	t.positions = parsed.GetSourceInfo().GetPositions()
	return t, parsed.GetExpr(), nil
}

func (t *aip160Translator) bind(values ...any) {
	t.args = append(t.args, values...)
}

// position converts a byte offset in the trimmed query to a 1-based character
// position in the raw query.
func (t *aip160Translator) position(offset int32) int {
	end := t.lead + int(offset)
	if end > len(t.raw) {
		end = len(t.raw)
	}
	return utf8.RuneCountInString(t.raw[:end]) + 1
}

func (t *aip160Translator) errorAt(e *expr.Expr, format string, args ...any) error {
	return &domain.QueryError{
		Message:  fmt.Sprintf(format, args...),
		Position: t.position(t.positions[e.GetId()]),
	}
}

// parseError turns a parser error into a QueryError at the deepest position
// the parser reported.
func (t *aip160Translator) parseError(err error) error {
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
	if start, id, ok := t.unquotedUUID(offset); ok {
		// The parser reads an unquoted UUID as a number or a word followed
		// by a stray token, which says nothing useful.
		return &domain.QueryError{Message: fmt.Sprintf("quote the UUID: %q", id), Position: t.position(start)}
	}
	switch {
	case errors.Is(cause, io.EOF):
		message = "unexpected end of query"
	case cause != nil:
		message = cause.Error()
	case strings.HasPrefix(message, "unexpected "):
		// The library names the token type, such as WS, and can point at
		// the space before the token at fault. Name the token itself.
		message, offset = t.unexpectedToken(offset)
	case strings.HasPrefix(message, "expected "):
		message = "expected " + describeTokenType(strings.TrimPrefix(message, "expected "))
	}
	return &domain.QueryError{Message: message, Position: t.position(offset)}
}

// unquotedUUID reports whether offset in the trimmed query falls in an
// unquoted UUID, and returns the UUID's offset and text.
func (t *aip160Translator) unquotedUUID(offset int32) (int32, string, bool) {
	trimmed := strings.TrimSpace(t.raw)
	if offset < 0 || int(offset) > len(trimmed) {
		return 0, "", false
	}
	inUUID := func(c byte) bool {
		return c == '-' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
	}
	start, end := int(offset), int(offset)
	for start > 0 && inUUID(trimmed[start-1]) {
		start--
	}
	for end < len(trimmed) && inUUID(trimmed[end]) {
		end++
	}
	word := trimmed[start:end]
	if start > 0 && trimmed[start-1] == '"' {
		return 0, "", false
	}
	if len(word) != 36 {
		return 0, "", false
	}
	if _, err := uuid.Parse(word); err != nil {
		return 0, "", false
	}
	return int32(start), word, true
}

// unexpectedToken describes the first token at or after offset in the trimmed
// query, skipping spaces, and returns its offset.
func (t *aip160Translator) unexpectedToken(offset int32) (string, int32) {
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

// describeTokenType names a token type the library expected in words, or
// returns what unchanged when it is not a token type.
func describeTokenType(what string) string {
	switch filtering.TokenType(what) {
	case filtering.TokenTypeWhitespace:
		return "a space"
	case filtering.TokenTypeText:
		return "a word"
	case filtering.TokenTypeString:
		return "a quoted string"
	case filtering.TokenTypeNumber, filtering.TokenTypeHexNumber:
		return "a number"
	}
	if strings.ContainsAny(what, " ") {
		return what
	}
	return fmt.Sprintf("%q", what)
}

// fieldName returns the root field name and any .member path of a field
// reference.
func (t *aip160Translator) fieldName(e *expr.Expr) (string, []string, error) {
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

// literalText returns the text of a quoted string or an unquoted word such as
// GET, /api/v1, or a.example.com.
func literalText(e *expr.Expr) (string, bool) {
	switch kind := e.GetExprKind().(type) {
	case *expr.Expr_ConstExpr:
		if s, ok := kind.ConstExpr.GetConstantKind().(*expr.Constant_StringValue); ok {
			return s.StringValue, true
		}
	case *expr.Expr_IdentExpr:
		return kind.IdentExpr.GetName(), true
	case *expr.Expr_SelectExpr:
		operand, ok := literalText(kind.SelectExpr.GetOperand())
		if !ok {
			return "", false
		}
		return operand + "." + kind.SelectExpr.GetField(), true
	}
	return "", false
}

// negate wraps cond in NOT for !=. A NULL comparison counts as no match, so
// NOT of it is a match.
func negate(op, cond string) string {
	if op == "!=" {
		return "NOT coalesce((" + cond + "), 0)"
	}
	return cond
}

// compare treats != as NOT =, so a row without a value matches != like it
// matches NOT.
func (t *aip160Translator) compare(column, op string, value any) string {
	t.bind(value)
	if op == "!=" {
		return negate(op, column+" = ?")
	}
	return column + " " + op + " ?"
}

// matchExactText matches column against value with exact case, or ignoring
// ASCII case when foldCase is true. A * at the start or end of value matches
// any run of characters there. It never uses LIKE, which ignores case and
// treats % and _ as wildcards.
func (t *aip160Translator) matchExactText(column string, foldCase bool, value string) string {
	// NOCASE folds ASCII only, which suits tokens such as methods, and lets
	// an equality read an index declared with the same collation.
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
			// instr has no collation; upper folds ASCII, as NOCASE does.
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

// textTerm returns the text of a quoted string, an unquoted word, or a number
// as written in the query.
func (t *aip160Translator) textTerm(e *expr.Expr) (string, bool) {
	if text, ok := literalText(e); ok {
		return text, true
	}
	switch e.GetConstExpr().GetConstantKind().(type) {
	case *expr.Constant_Int64Value, *expr.Constant_DoubleValue, *expr.Constant_Uint64Value:
		return t.sourceToken(e), true
	}
	return "", false
}

// sourceToken returns the query text of e from its position up to the next
// space or parenthesis.
func (t *aip160Translator) sourceToken(e *expr.Expr) string {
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

func (t *aip160Translator) timestamp(e *expr.Expr, name string) (time.Time, error) {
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

func (t *aip160Translator) metadataPath(lhs *expr.Expr, keys []string) (string, error) {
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

// metadataEquals compares the JSON value at path in column with rhs. A string
// matches only a JSON string, a number only a JSON number, and true, false,
// and null only the JSON literal. When guardJSONValid is true, the expression
// checks json_valid(column) first so malformed JSON rows evaluate to 0.
func (t *aip160Translator) metadataEquals(column string, guardJSONValid bool, rhs *expr.Expr, path string) (string, error) {
	wrap := func(expr string) string {
		if guardJSONValid {
			return "CASE WHEN json_valid(" + column + ") THEN " + expr + " ELSE 0 END"
		}
		return expr
	}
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
			return wrap("json_type(" + column + ", ?) = '" + name + "'"), nil
		default:
			// An unquoted word is a string.
			jsonTypes, value = "('text')", name
		}
	}
	if value == nil {
		return "", t.errorAt(rhs, "metadata keys compare with a string, number, true, false, or null")
	}
	t.bind(path, path, value)
	return wrap("(json_type(" + column + ", ?) IN " + jsonTypes + " AND json_extract(" + column + ", ?) = ?)"), nil
}

// validateRegexPattern checks that rhs is a quoted string holding a valid RE2
// pattern with no raw \b backspace escape, and warms the compiled pattern cache.
func (t *aip160Translator) validateRegexPattern(rhs *expr.Expr, example string) (string, error) {
	constant, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue)
	if !ok {
		return "", t.errorAt(rhs, `regex needs a quoted pattern, as in regex(%s)`, example)
	}
	pattern := constant.StringValue
	if strings.ContainsRune(pattern, '\b') {
		return "", t.errorAt(rhs, `\b in a quoted string is a backspace; write \\b for a word boundary`)
	}
	if _, err := cachedQueryPattern(pattern); err != nil {
		return "", t.errorAt(rhs, "%s", err)
	}
	return pattern, nil
}

// regexTrigrams returns the trigrams every match of pattern, which
// validateRegexPattern accepted, must contain. It refuses a pattern that
// requires none, since that would read every row of the index.
func (t *aip160Translator) regexTrigrams(rhs *expr.Expr, name, pattern string) (*trigramQuery, error) {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, t.errorAt(rhs, "%s", err)
	}
	trigrams := regexpTrigramQuery(parsed)
	if trigrams.op == trigramRequiresNothing {
		return nil, t.errorAt(rhs, `a regex on %s needs a literal of at least %d characters, as in regex(%s, "card=\\d{16}")`,
			name, minTextTermLength, name)
	}
	return trigrams, nil
}

// bodyCandidates returns the FTS5 expression whose matches in the index
// columns of filter are the candidates for term, which phrase quotes.
func bodyCandidates(filter, term, phrase string) string {
	if repeatsTrigram(term) {
		return filter + " : (" + strings.Join(uniqueTrigramPhrases(termTrigrams(term)), " AND ") + ")"
	}
	return filter + " : " + phrase
}

// repeatsTrigram reports whether term has a trigram more than once, ignoring
// case as the index does. Go's case folding is close to FTS5's but not the
// same, so it only decides how candidate search runs, never what matches.
func repeatsTrigram(term string) bool {
	trigrams := termTrigrams(strings.ToLower(term))
	return len(uniqueTrigramPhrases(trigrams)) < len(trigrams)
}

// termTrigrams returns the trigrams the index's tokenizer makes of term, in
// order and as written.
func termTrigrams(term string) []string {
	runes := []rune(term)
	trigrams := make([]string, 0, max(len(runes)-2, 0))
	for i := 0; i+3 <= len(runes); i++ {
		trigrams = append(trigrams, string(runes[i:i+3]))
	}
	return trigrams
}

// uniqueTrigramPhrases returns each different trigram once, in first
// appearance order, quoted as an FTS5 phrase. Trigrams that differ only in
// case stay apart, so FTS5 folds each one itself.
func uniqueTrigramPhrases(trigrams []string) []string {
	seen := make(map[string]bool, len(trigrams))
	var phrases []string
	for _, trigram := range trigrams {
		if seen[trigram] {
			continue
		}
		seen[trigram] = true
		phrases = append(phrases, `"`+strings.ReplaceAll(trigram, `"`, `""`)+`"`)
	}
	return phrases
}

// sqlEpochSeconds converts a timestamp column to Unix seconds. The SQLite
// driver stores time.Time as Go's time.String() text, for example
// "2024-01-02 03:04:05.123 +0400 +04", which SQLite date functions do not
// read. The expression reads the date, fraction, and offset parts itself.
// NULL columns stay NULL.
func sqlEpochSeconds(column string) string {
	x := column
	zone := "19+instr(substr(" + x + ",20),' ')"
	return "(unixepoch(substr(" + x + ",1,19))" +
		" + coalesce(CASE WHEN substr(" + x + ",20,1)='.' THEN CAST('0'||substr(" + x + ",20,instr(substr(" + x + ",20),' ')-1) AS REAL) END,0)" +
		" - (CASE substr(" + x + "," + zone + "+1,1) WHEN '-' THEN -1 ELSE 1 END)" +
		" * (CAST(substr(" + x + "," + zone + "+2,2) AS INTEGER)*3600" +
		" + CAST(substr(" + x + "," + zone + "+4,2) AS INTEGER)*60))"
}
