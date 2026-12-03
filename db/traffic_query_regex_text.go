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
	case trigramRequiresNothing:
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
	bodyColumn, ok := parseBodyIndexColumn(column)
	if !ok {
		t.recordNoteProbe(noteProbeRegex, pattern)
		// The note, the one indexed text field outside the body index.
		search := t.indexSearch("traffic_annotation_index", column+" : ("+trigrams.String()+")")
		t.bind(pattern)
		return "request.id IN (" + search + ") AND " + noteRegexCheckFunction +
			"((SELECT note FROM notes WHERE notes.request_id = request.id), ?)", nil
	}
	t.recordHTTPProbe(bodyColumn, true, pattern)
	candidates := column + " : (" + trigrams.String() + ")"
	t.windowed = t.walks(candidates)
	search := t.indexSearch("traffic_index", candidates)
	t.windowed = false
	t.bind(column, pattern)
	return "request.id IN (" + search + ") AND " + pairRegexCheckFunction +
		"(" + bodyColumn.rawArguments("request") + ", ?, ?)", nil
}

// pairRegexCheckFunction is the SQL function that runs a query pattern over
// a pair's head or body index text.
//
// pair_regex_check(request_raw, response_raw, column, pattern) returns 1
// when the text of column, built from the raw request and response as the
// body index builds it, matches pattern, and 0 when it does not or there is
// no text.
const pairRegexCheckFunction = "pair_regex_check"

// noteRegexCheckFunction is the SQL function that runs a query pattern over
// a pair's note as the annotation index holds it.
//
// note_regex_check(note, pattern) returns 1 when note matches pattern, and
// 0 when it does not or there is no note.
const noteRegexCheckFunction = "note_regex_check"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(pairRegexCheckFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		requestRaw, responseRaw := rawMessage(args[0]), rawMessage(args[1])
		name, _ := args[2].(string)
		column, ok := parseBodyIndexColumn(name)
		if !ok {
			return nil, fmt.Errorf("checking %s: unknown column %v", pairRegexCheckFunction, args[2])
		}
		text := column.text(storedPair{RequestRaw: requestRaw, ResponseRaw: responseRaw})
		return queryRegexpMatch(pairRegexCheckFunction, text, args[3])
	})
	sqlite.MustRegisterDeterministicScalarFunction(noteRegexCheckFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		note, ok := args[0].(string)
		return queryRegexpMatch(noteRegexCheckFunction, indexableText(sql.NullString{String: note, Valid: ok}), args[1])
	})
}
