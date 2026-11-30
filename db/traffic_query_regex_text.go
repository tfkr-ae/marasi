package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp/syntax"

	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
	"modernc.org/sqlite"
)

// indexedTextRegex translates regex(<field>, "<pattern>") on a head, a body
// or the note. The trigram index finds the candidates: the pairs whose
// index row holds the trigrams every match must contain. A check function
// then settles each candidate by running the pattern over the text its
// index row was built from, so the answer is exactly the pairs whose text
// matches.
//
// A pattern whose trigram query requires nothing would read and decode
// every pair in the project, about 18 s per 100k pairs, so it is refused
// however the rest of the query narrows.
func (t *queryTranslator) indexedTextRegex(lhs, rhs *expr.Expr, name, column, pattern string) (string, error) {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// compiledQueryRegexp already accepted the pattern.
		return "", t.errorAt(rhs, "%s", err)
	}
	trigrams := regexpTrigramQuery(parsed)
	switch trigrams.op {
	case trigramAll:
		return "", t.errorAt(rhs, `a regex on %s needs a literal of at least %d characters, as in regex(%s, "card=\\d{16}")`,
			name, minTextTermLength, name)
	case trigramNone:
		// The pattern matches nothing. It still reads the index.
		t.text = true
		return "0", nil
	}
	// The check runs on the pair the read reaches, not inside the search,
	// so a list that fills its page early checks only the candidates it
	// walks past, newest first, and not every candidate in the project.
	if column == "note" {
		search := t.indexSearch("traffic_annotation_index", "note : ("+trigrams.String()+")")
		t.bind(pattern)
		return "request.id IN (" + search + ") AND " + noteRegexCheckFunction +
			"((SELECT note FROM notes WHERE notes.request_id = request.id), ?)", nil
	}
	search := t.indexSearch("traffic_index", column+" : ("+trigrams.String()+")")
	raw := "request.request_raw"
	if column == "response_head" || column == "response_body" {
		raw = "request.response_raw"
	}
	t.bind(column, pattern)
	return "request.id IN (" + search + ") AND " + pairRegexCheckFunction + "(" + raw + ", ?, ?)", nil
}

// pairRegexCheckFunction is the SQL function that runs a query pattern over
// a pair's head or body index text.
//
// pair_regex_check(raw, column, pattern) returns 1 when the text of column,
// built from the raw request or response as the body index builds it,
// matches pattern, and 0 when it does not or there is no text.
const pairRegexCheckFunction = "pair_regex_check"

// noteRegexCheckFunction is the SQL function that runs a query pattern over
// a pair's note as the annotation index holds it.
//
// note_regex_check(note, pattern) returns 1 when note matches pattern, and
// 0 when it does not or there is no note.
const noteRegexCheckFunction = "note_regex_check"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(pairRegexCheckFunction, 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, _ := args[0].([]byte)
		column, ok := args[1].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", pairRegexCheckFunction, args[1])
		}
		text, err := indexText(raw, column)
		if err != nil {
			return nil, err
		}
		return regexCheck(pairRegexCheckFunction, text, args[2])
	})
	sqlite.MustRegisterDeterministicScalarFunction(noteRegexCheckFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		note, ok := args[0].(string)
		return regexCheck(noteRegexCheckFunction, indexableText(sql.NullString{String: note, Valid: ok}), args[1])
	})
}

// indexText returns the body index text of column, built from the raw
// message as newTrafficIndexRow builds it, or nil when the index holds none.
func indexText(raw []byte, column string) (any, error) {
	head, body := splitHTTPMessage(raw)
	switch column {
	case "request_head", "response_head":
		return indexableHead(head), nil
	case "request_body", "response_body":
		return indexableMessageBody(head, body), nil
	}
	return nil, fmt.Errorf("%s: unknown column %q", pairRegexCheckFunction, column)
}

// regexCheck returns 1 when text, a string or nil, matches the query
// pattern, and 0 otherwise.
func regexCheck(function string, text, pattern any) (driver.Value, error) {
	source, ok := pattern.(string)
	if !ok {
		return nil, fmt.Errorf("%s: pattern is %T, not text", function, pattern)
	}
	re, err := compiledQueryRegexp(source)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", function, err)
	}
	if value, ok := text.(string); ok && re.MatchString(value) {
		return int64(1), nil
	}
	return int64(0), nil
}
