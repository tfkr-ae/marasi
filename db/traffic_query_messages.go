package db

import (
	"regexp/syntax"
	"strings"
	"unicode/utf8"

	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

const (
	// webSocketMessageExists matches pairs whose WebSocket connection has at
	// least one stored WebSocket message.
	webSocketMessageExists = "request.id IN (SELECT c.request_id FROM websocket_connections c WHERE EXISTS (SELECT 1 FROM websocket_messages m WHERE m.connection_id = c.id))"
	// streamMessageExists matches streamed pairs that have at least one stored
	// stream message.
	streamMessageExists = "request.id IN (SELECT request_id FROM stream_messages)"
)

// messageTextRegex translates regex(websocket_message, "<pattern>") and
// regex(stream_message, "<pattern>"). Trigrams extracted from pattern select
// candidate messages from message_index, and a scalar check settles each
// candidate with RE2 over the shared message-text helper.
func (t *queryTranslator) messageTextRegex(rhs *expr.Expr, name string, kind messageKind, pattern string) (string, error) {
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
	t.recordMessageProbe(kind, messageProbe{kind: messageProbeRegex, value: pattern, trigramMatch: candidates})
	desc, ok := kind.descriptor()
	if !ok {
		return "0", nil
	}
	t.bind(candidates, kind)
	search := "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
		desc.joinClause +
		" WHERE message_index MATCH ? AND k.kind = ?" + t.messageAfterBound()
	t.bind(pattern)
	return "request.id IN (" + search + " AND " + desc.regexCheckClause() + ")", nil
}

// messageHas translates websocket_message:... and stream_message:... .
// Unquoted :* checks whether the pair has any stored message of that kind;
// any other value searches message_index for that kind.
func (t *queryTranslator) messageHas(lhs, rhs *expr.Expr, name string, kind messageKind, path []string) (string, error) {
	if len(path) > 0 {
		return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
	}
	if t.sourceToken(rhs) == "*" {
		t.recordMessageProbe(kind, messageProbe{kind: messageProbePresence})
		if desc, ok := kind.descriptor(); ok {
			return desc.existsSQL, nil
		}
	}
	term, ok := t.textTerm(rhs)
	if !ok {
		return "", t.errorAt(rhs, "expected text to search for, for example \"token\"")
	}
	if utf8.RuneCountInString(term) < minTextTermLength {
		return "", t.errorAt(rhs, "text term %q is shorter than %d characters; search for a longer term", term, minTextTermLength)
	}
	t.recordMessageProbe(kind, messageProbe{kind: messageProbeText, value: term})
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
func (t *queryTranslator) messageSearch(kind messageKind, term, phrase string) string {
	t.text = true
	windowed := t.windowed && t.planner.window != nil
	if windowed && (!t.planner.window.hasReqRange || !t.planner.window.hasMsgRange) {
		return "SELECT request_id FROM message_index_key WHERE 0"
	}
	if !repeatsTrigram(term) {
		if windowed {
			t.bind(phrase, t.planner.window.msgFrom, t.planner.window.msgTo, t.planner.window.reqFrom, t.planner.window.reqTo)
			sql := "SELECT k.request_id FROM message_index CROSS JOIN message_index_key k ON k.id = message_index.rowid" +
				" WHERE message_index MATCH ? AND message_index.rowid BETWEEN ? AND ? AND k.request_id BETWEEN ? AND ?"
			if kind != "" {
				t.bind(kind)
				sql += " AND k.kind = ?"
			}
			return sql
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
	desc, ok := kind.descriptor()
	if !ok {
		return "SELECT request_id FROM message_index_key WHERE 0"
	}
	candidates := "(" + strings.Join(uniqueTrigramPhrases(termTrigrams(term)), " AND ") + ")"
	var search string
	if windowed {
		t.bind(candidates, t.planner.window.msgFrom, t.planner.window.msgTo, t.planner.window.reqFrom, t.planner.window.reqTo, kind)
		search = "SELECT k.request_id FROM message_index CROSS JOIN message_index_key k ON k.id = message_index.rowid" +
			desc.joinClause +
			" WHERE message_index MATCH ? AND message_index.rowid BETWEEN ? AND ? AND k.request_id BETWEEN ? AND ? AND k.kind = ?"
	} else {
		t.bind(candidates, kind)
		search = "SELECT k.request_id FROM message_index JOIN message_index_key k ON k.id = message_index.rowid" +
			desc.joinClause +
			" WHERE message_index MATCH ? AND k.kind = ?" + t.messageAfterBound()
	}
	t.bind(term, phrase)
	return search + " AND " + desc.textCheckClause()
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
