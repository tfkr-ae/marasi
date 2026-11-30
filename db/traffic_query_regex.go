package db

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"go.einride.tech/aip/filtering"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

// regexFunction is the query function regex(<field>, "<pattern>"), which
// matches a field against a Go RE2 pattern, unanchored and case-sensitive
// unless the pattern says otherwise.
//
// The pattern is an AIP-160 quoted string, which takes CEL escapes, so a
// backslash in the pattern is written \\, as in regex(path, "^/v\\d+/").
const regexFunction = "regex"

// regex translates regex(<field>, "<pattern>"). Every row is matched by
// regexMatchFunction, which finds the pattern compiled here in the query
// pattern cache.
func (t *queryTranslator) regex(e *expr.Expr, args []*expr.Expr) (string, error) {
	if len(args) != 2 {
		return "", t.errorAt(e, `regex takes a field and a quoted pattern, as in regex(path, "^/api/")`)
	}
	lhs, rhs := args[0], args[1]
	switch lhs.GetExprKind().(type) {
	case *expr.Expr_IdentExpr, *expr.Expr_SelectExpr:
	default:
		return "", t.errorAt(lhs, `regex needs a field name first, as in regex(path, "^/api/")`)
	}
	name, field, path, err := t.field(lhs)
	if err != nil {
		return "", err
	}
	if field.kind != fieldMetadata && len(path) > 0 {
		return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
	}
	// The pattern is checked before the field kind, so a pattern error is
	// reported however the field is later supported.
	constant, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue)
	if !ok {
		return "", t.errorAt(rhs, `regex needs a quoted pattern, as in regex(%s, "^/api/")`, name)
	}
	pattern := constant.StringValue
	if strings.ContainsRune(pattern, '\b') {
		return "", t.errorAt(rhs, `\b in a quoted string is a backspace; write \\b for a word boundary`)
	}
	if _, err := compiledQueryRegexp(pattern); err != nil {
		return "", t.errorAt(rhs, "%s", err)
	}

	switch field.kind {
	case fieldExactText:
		t.bind(pattern)
		return regexMatchFunction + "(" + field.column + ", ?)", nil
	case fieldMetadata:
		// Only a key has a single value to match.
		if len(path) == 0 {
			return "", t.errorAt(lhs, `regex needs a metadata key, as in regex(metadata.extension, "^\\d+$")`)
		}
		jsonPath, err := t.metadataPath(lhs, path)
		if err != nil {
			return "", err
		}
		// Only a JSON string matches. CASE settles the type first, because
		// json_extract gives a number its value and an object its JSON text,
		// either of which a pattern could match.
		t.bind(jsonPath, jsonPath, pattern)
		column := field.column
		return "CASE WHEN json_type(" + column + ", ?) = 'text' THEN " +
			regexMatchFunction + "(json_extract(" + column + ", ?), ?) ELSE 0 END", nil
	case fieldIndexedText:
		return "", t.errorAt(lhs, "regex is not supported on %s yet", name)
	}
	return "", t.errorAt(lhs, "regex is not supported on %s; use it on a text field such as host or path", name)
}

// invalidEscape finds the first quoted string in the trimmed query that the
// parser cannot unescape, and returns a message naming its escape and the
// escape's offset. A regex escape such as \d is not a string escape, and the
// parser reports it only as an unexpected token far from the cause.
func invalidEscape(trimmed string) (string, int32, bool) {
	var lexer filtering.Lexer
	lexer.Init(trimmed)
	for {
		token, err := lexer.Lex()
		if err != nil {
			return "", 0, false
		}
		if token.Type != filtering.TokenTypeString {
			continue
		}
		if _, err := token.Unquote(); err == nil {
			continue
		}
		value := token.Value
		for i := 1; i+1 < len(value)-1; i++ {
			if value[i] != '\\' {
				continue
			}
			c := value[i+1]
			if strings.IndexByte(`abfnrtv\'"`+"`?xXuU0123", c) >= 0 {
				// A string escape, or the start of one; skip its second byte.
				i++
				continue
			}
			_, size := utf8.DecodeRuneInString(value[i+1:])
			escape := value[i : i+1+size]
			return fmt.Sprintf(`invalid escape %s in a quoted string; write \%s for a backslash, as a regex needs`, escape, escape),
				token.Position.Offset + int32(i), true
		}
	}
}
