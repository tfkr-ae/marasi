package db

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"go.einride.tech/aip/filtering"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

// trafficFieldKind is how a declared traffic field is compared.
type trafficFieldKind int

const (
	// fieldExactText fields compare with = and !=, keep exact case unless
	// foldCase is set, and allow a * wildcard at the start or end of the
	// value.
	fieldExactText trafficFieldKind = iota
	// fieldInteger fields compare with = != < <= > >=, and with :* when
	// hasPresence is set.
	fieldInteger
	// fieldTimestamp fields compare with = != < <= > >= against RFC 3339 values.
	fieldTimestamp
	// fieldMetadata is the root of metadata.<key>, which compares the JSON
	// value at that key with = and !=.
	fieldMetadata
	// fieldIndexedText fields are text parts of a pair in the traffic index.
	// They match a term with : (contains), ignoring case.
	fieldIndexedText
	// fieldLink matches a pair's links to a launchpad, finding or test case:
	// = and != against the target's id, and :* for a link to any target.
	fieldLink
	// fieldSitemap matches a sitemap node's subtree with =, and its
	// complement with !=, by node name (docs/adr/2026-10-14-sitemap-is-stored-by-node-and-content-type.md).
	fieldSitemap
	// fieldHighlight matches a pair's highlight (docs/adr/2026-10-14-highlight-is-a-side-table.md): = and != against
	// a number from 1 to 8, and :* for any highlight.
	fieldHighlight
	// fieldNumber matches a pair's number (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md) with = != < <= > >=.
	fieldNumber
	// fieldID matches a pair's id with = and != against a quoted UUID.
	fieldID
	// fieldStreamed matches a streamed pair (GLOSSARY) with :*.
	fieldStreamed
	// fieldFinding matches pairs linked to findings by UUID (=, !=), presence
	// (:*), text (:"..."), regex, or member fields (finding.severity,
	// finding.cvss_score).
	fieldFinding
	// fieldTestCase matches pairs linked to test cases by UUID (=, !=),
	// presence (:*), text (:"..."), regex, or member fields
	// (test_case.category, test_case.tags).
	fieldTestCase
	// fieldMessageText matches pairs by stored WebSocket messages or stream
	// messages: :* for presence, :"..." and regex(...) over message_index.
	fieldMessageText
	// fieldScope is the in_scope boolean: whether a pair is in scope under
	// the live scope (GLOSSARY Scope status). A bare in_scope is
	// in_scope = true, and = or != compare it with true or false.
	fieldScope
)

// member is true for a pair linked to the target bound to its ?. It is an
// uncorrelated IN rather than a correlated EXISTS, so a sparse link can
// drive the plan instead of being checked on every row.
func (l linkTable) member() string {
	return "request.id IN (SELECT request_id FROM " + l.table + " WHERE " + l.column + " = ?)"
}

// anyMember is true for a pair linked to at least one target.
func (l linkTable) anyMember() string {
	return "request.id IN (SELECT request_id FROM " + l.table + ")"
}

var (
	launchpadLinks = linkTables[domain.LinkLaunchpad]
	findingLinks   = linkTables[domain.LinkFinding]
	testCaseLinks  = linkTables[domain.LinkTestCase]
	websocketLinks = linkTable{table: "websocket_connections", column: "id", noun: "WebSocket connection"}
)

// launchpadMember is true for a pair linked to the launchpad bound to its ?.
// Every launchpad-scoped read uses it, so the launchpad query field and a
// launchpad's entries agree on what membership means.
var launchpadMember = launchpadLinks.member()

// noteExists is true for a pair that has a non-empty note.
const noteExists = "request.id IN (SELECT request_id FROM notes WHERE note IS NOT NULL AND note != '')"

// sitemapSubtree is true for a pair linked to the node named by the first ?
// or to a node below it. Names below a node extend its name with /, so the
// subtree is the name itself and the range [name/, name0), which the unique
// index on name serves.
const sitemapSubtree = "request.id IN (SELECT ps.request_id FROM pair_sitemap ps JOIN sitemap_node n ON n.id = ps.node_id WHERE n.name = ? OR (n.name >= ? AND n.name < ?))"

// highlightIs is true for a pair whose highlight is the number bound to its
// ?. It is a set of ids rather than a correlated EXISTS, so the
// (highlight, request_id) index can drive a sparse highlight's plan.
const highlightIs = "request.id IN (SELECT request_id FROM pair_highlight WHERE highlight = ?)"

// numberIs is true for a pair whose number compares with the value bound to
// its ? under the operator %s. It reads pair_number, so = is a primary-key
// lookup and a range walks the primary key.
const numberIs = "request.id IN (SELECT request_id FROM pair_number WHERE number %s ?)"

// streamedPair is true for a streamed pair: one with a streamed direction
// (db/migrations/00031_streamed_pair_state.sql).
const streamedPair = "(request_framing IS NOT NULL OR response_framing IS NOT NULL)"

// anyHighlight is true for a pair with a highlight.
const anyHighlight = "request.id IN (SELECT request_id FROM pair_highlight)"

// armoryRunPath is the JSON path metadataPath gives metadata.armory_run_id.
const armoryRunPath = `$."armory_run_id"`

// armoryRunKey is a pair's armory_run_id metadata, NULL when it has none or
// its metadata is malformed. The run index and the equality on
// metadata.armory_run_id use this exact expression, so SQLite matches the
// index.
const armoryRunKey = `CASE WHEN json_valid(metadata) THEN json_extract(metadata, '` + armoryRunPath + `') END`

type trafficField struct {
	kind trafficFieldKind
	// column is the SQL expression for the field's value, or the index column
	// for fieldIndexedText.
	column string
	// messageKind identifies the message table for fieldMessageText.
	messageKind messageKind
	// links is the link table of a fieldLink.
	links linkTable
	// indexed fields have an index on (column, id), so an equality or range
	// on them can drive a read.
	indexed bool
	// present fields match only pairs that have a value, so != leaves out a
	// pair with none, as every other comparison does.
	present bool
	// hasPresence fields accept :* to match pairs that have a value.
	hasPresence bool
	// foldCase fieldExactText fields ignore ASCII case, for a value such as
	// a method whose case means nothing to the researcher.
	foldCase bool
	// regex fieldInteger fields accept regex(...), which matches the
	// value's decimal text.
	regex bool
}

// trafficFields declares the fields a traffic query can name.
var trafficFields = map[string]trafficField{
	"id":           {kind: fieldID, column: "request.id", indexed: true},
	"host":         {kind: fieldExactText, column: "host", indexed: true},
	"method":       {kind: fieldExactText, column: "method", foldCase: true}, // idx_request_method_nocase_id serves its =
	"scheme":       {kind: fieldExactText, column: "scheme"},
	"path":         {kind: fieldExactText, column: "path"},
	"content_type": {kind: fieldExactText, column: "content_type", indexed: true},
	// The route snapshot's upstream proxy name. "" is direct, and a pair
	// with no snapshot matches neither.
	"upstream_proxy": {kind: fieldExactText, column: "upstream_proxy_name"},
	// The pair's protocol on each leg, "http/1.1" or "h2".
	"client_protocol": {kind: fieldExactText, column: "client_protocol", indexed: true},
	"origin_protocol": {kind: fieldExactText, column: "origin_protocol", indexed: true},
	// A streamed pair's message framing in each direction (grpc,
	// grpc-web, connect, sse or ndjson), NULL for a direction that is not
	// streamed, so = "*" matches a streamed direction and != matches a
	// direction that is not streamed too.
	"request_framing":  {kind: fieldExactText, column: "request_framing"},
	"response_framing": {kind: fieldExactText, column: "response_framing"},
	// The grpc-status of a gRPC pair's response, from its trailers or a
	// trailers-only head (db/migrations/00032_pair_grpc_status.sql). NULL
	// for any other pair, so no comparison matches it.
	"grpc_status": {kind: fieldInteger, column: "grpc_status", present: true},
	// streamed:* is a streamed pair, either direction streamed.
	"streamed": {kind: fieldStreamed},
	// In-flight pairs store -1. Treat that as no status code; status_code:*
	// matches pairs with a response.
	// regex(status_code, …) matches its decimal text, as in "^5\\d\\d$".
	"status_code": {kind: fieldInteger, column: "nullif(status_code, -1)", hasPresence: true, regex: true},
	// The size sort's expression, so the length index serves it. A pair
	// with no response has a NULL length.
	"length":       {kind: fieldInteger, column: lengthKey},
	"requested_at": {kind: fieldTimestamp, column: sqlEpochSeconds("requested_at")},
	"responded_at": {kind: fieldTimestamp, column: sqlEpochSeconds("responded_at")},
	"metadata":     {kind: fieldMetadata, column: "metadata"},
	// Membership is a row in launchpad_request, not the launchpad_id
	// metadata, which pairs linked from captured traffic do not have.
	// finding and test_case read their link tables the same way.
	"launchpad": {kind: fieldLink, links: launchpadLinks},
	"finding":   {kind: fieldFinding, links: findingLinks},
	"test_case": {kind: fieldTestCase, links: testCaseLinks},
	"websocket": {kind: fieldLink, links: websocketLinks},
	"sitemap":   {kind: fieldSitemap, column: "pair_sitemap"},
	"highlight": {kind: fieldHighlight, column: "pair_highlight"},
	"number":    {kind: fieldNumber, column: "pair_number"},
	"in_scope":  {kind: fieldScope},

	"request_head":      {kind: fieldIndexedText, column: "request_head"},
	"request_body":      {kind: fieldIndexedText, column: "request_body"},
	"response_head":     {kind: fieldIndexedText, column: "response_head"},
	"response_body":     {kind: fieldIndexedText, column: "response_body"},
	"note":              {kind: fieldIndexedText, column: "note"},
	"websocket_message": {kind: fieldMessageText, messageKind: messageKindWebSocket},
	"stream_message":    {kind: fieldMessageText, messageKind: messageKindStream},
}

// trafficQuery is a translated query. where is an SQL condition over the
// request table, empty when the query has no constraint.
type trafficQuery struct {
	where string
	args  []any
	// sitemap means the query names the sitemap field, so its answer
	// depends on the sitemap job.
	sitemap bool
	// text means the query has a text term, so its answer depends on the
	// search index jobs.
	text bool
	// walked means a text condition on heads or bodies uses the walk plan.
	walked bool
	// provenance holds positive content and cross-source predicates for
	// matched_in, or nil when the query has none.
	provenance *matchProvenance
}

// translateTrafficQuery parses query as an AIP-160 query, checks it against
// the declared traffic fields, and translates it to SQL. Invalid queries
// return a *domain.QueryError.
//
// after, when set, promises that the caller reads only pairs with an id
// above it. Text terms then search only the traffic index rows that such
// pairs can have, so a common term does not gather every older match first.
//
// planner, when set, chooses the plan of each text condition on heads and
// bodies in a list read. Without it every condition uses the index plan.
//
// scope is the repository whose live scope the in_scope field asks.
func translateTrafficQuery(scope scopeRef, query string, after *uuid.UUID, planner *textPlanner) (trafficQuery, error) {
	core, root, err := parseAIP160Query(query)
	if err != nil || root == nil {
		return trafficQuery{}, err
	}
	root = bareScopeFields(root)
	t := &queryTranslator{
		aip160Translator: core,
		after:            after,
		planner:          planner,
		scope:            scope,
	}
	t.prov = &t.provenance

	t.topLevel = true
	where, err := t.condition(root)
	if err != nil {
		return trafficQuery{}, err
	}
	var provenance *matchProvenance
	if t.provenance.hasAny() {
		p := t.provenance
		provenance = &p
	}
	return trafficQuery{where: where, args: t.args, sitemap: t.sitemap, text: t.text, walked: t.walked, provenance: provenance}, nil
}

type queryTranslator struct {
	aip160Translator
	// scope is the repository whose live scope in_scope asks.
	scope   scopeRef
	sitemap bool
	text    bool
	// topLevel is set while translating the root, or a condition the root
	// ANDs with others.
	topLevel bool
	// after is the id every pair the caller reads is above, if any.
	after *uuid.UUID
	// planner, when set, chooses the plan of each text condition on heads
	// or bodies; without it every condition uses the index plan.
	planner *textPlanner
	// inUnion is set while translating the branches of a UNION, which each
	// drive their own read and so must use an index.
	inUnion bool
	// walked is set when a condition uses the walk plan.
	walked bool
	// windowed is set while translating the index searches of a condition
	// that walks, which search only the planner's window of index keys.
	windowed bool
	// negated is set while translating an odd number of enclosing NOTs.
	negated bool
	// mustMatch is set while translating a positive top-level AND leaf.
	mustMatch bool
	// provenance collects positive content and cross-source predicates for the
	// root query.
	provenance matchProvenance
	// prov points to the matchProvenance collecting probes in the current
	// scope (&t.provenance at root, or a child provenance inside a gated OR arm).
	prov *matchProvenance
}

// walks reports whether the text condition on heads or bodies whose body
// index candidates match the FTS5 expression match uses the walk plan.
func (t *queryTranslator) walks(match string) bool {
	if t.planner == nil || t.inUnion || t.after != nil || !t.planner.walk(match) {
		return false
	}
	t.walked = true
	return true
}

// windowBound returns the condition, with a leading AND, that limits a
// search of table to the planner's window of index keys while a walking
// condition is translated, or "". Both indexes are keyed on
// traffic_index_key, so one window bounds either.
func (t *queryTranslator) windowBound(table string) string {
	if !t.windowed || t.planner.window == nil {
		return ""
	}
	t.bind(t.planner.window.from, t.planner.window.to)
	return " AND " + table + ".rowid BETWEEN ? AND ?"
}

// condition translates a boolean expression.
func (t *queryTranslator) condition(e *expr.Expr) (string, error) {
	t.depth++
	defer func() { t.depth-- }()
	if t.depth > maxQueryDepth {
		return "", t.errorAt(e, "query nests more than %d conditions; use fewer conditions or less nesting", maxQueryDepth)
	}
	// Only the root and the conditions it ANDs together are top level.
	topLevel := t.topLevel
	t.topLevel = false
	prevMust := t.mustMatch
	t.mustMatch = topLevel && !t.negated
	defer func() { t.mustMatch = prevMust }()
	call := e.GetCallExpr()
	if call == nil {
		// Bare text searches every indexed text part.
		return t.textMatch(e, "")
	}
	args := call.GetArgs()
	switch call.GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd:
		if t.negated {
			return t.negatedAND(args)
		}
		return t.junction("AND", args, topLevel)
	case filtering.FunctionOr:
		if branches := orBranches(e); topLevel && t.allIndexDriven(branches) {
			return t.union(branches)
		}
		if !t.negated {
			return t.orJunction(args)
		}
		return t.junction("OR", args, false)
	case filtering.FunctionNot:
		prevNegated := t.negated
		t.negated = !t.negated
		inner, err := t.condition(args[0])
		t.negated = prevNegated
		if err != nil {
			return "", err
		}
		// A NULL comparison counts as no match, so NOT of it is a match.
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

// junction joins args with op. The args of a top-level AND are top level
// too.
func (t *queryTranslator) junction(op string, args []*expr.Expr, topLevel bool) (string, error) {
	parts := make([]string, len(args))
	for i, arg := range args {
		t.topLevel = topLevel
		part, err := t.condition(arg)
		if err != nil {
			return "", err
		}
		parts[i] = "(" + part + ")"
	}
	return strings.Join(parts, " "+op+" "), nil
}

// negatedAND translates an AND under an odd number of NOTs. NOT (a AND b) is
// (NOT a) OR (NOT b), so each arg's probes are gated on the arg not holding,
// as the arms of a positive OR are.
func (t *queryTranslator) negatedAND(args []*expr.Expr) (string, error) {
	parts := make([]string, len(args))
	for i, arg := range args {
		if !needsNegatedGate(arg) {
			part, err := t.condition(arg)
			if err != nil {
				return "", err
			}
			parts[i] = "(" + part + ")"
			continue
		}
		prevProv, prevText := t.prov, t.text
		argStart := len(t.args)
		var childProv matchProvenance
		t.prov, t.text = &childProv, false
		part, err := t.condition(arg)
		childText := t.text
		t.prov, t.text = prevProv, prevText || childText
		if err != nil {
			return "", err
		}
		parts[i] = "(" + part + ")"
		if childProv.hasAny() {
			t.prov.branches = append(t.prov.branches, provenanceBranch{
				conjuncts: []provenanceConjunct{{
					sql:        "NOT coalesce((" + part + "), 0)",
					args:       slices.Clone(t.args[argStart:]),
					hasText:    childText,
					provenance: childProv,
				}},
			})
		}
	}
	return strings.Join(parts, " AND "), nil
}

// needsNegatedGate reports whether the probes of arg, an arg of a negated
// AND, can hold while arg does too, so they must be gated on arg not holding.
// A leaf records none there, and NOT leaf records only the leaf's own.
func needsNegatedGate(arg *expr.Expr) bool {
	if !isJunction(arg) {
		return false
	}
	call := arg.GetCallExpr()
	return call.GetFunction() != filtering.FunctionNot || isJunction(call.GetArgs()[0])
}

// orJunction translates a positive OR, gating any AND or NOT arm that carries
// positive provenance probes so probes from an unmatched arm never leak into
// matched_in.
func (t *queryTranslator) orJunction(args []*expr.Expr) (string, error) {
	parts := make([]string, len(args))
	for i, arg := range args {
		part, err := t.translateORArm(arg)
		if err != nil {
			return "", err
		}
		parts[i] = "(" + part + ")"
	}
	return strings.Join(parts, " OR "), nil
}

// union translates a top-level OR whose branches can each be read through
// an index as a UNION of the branches, so each branch drives its own read
// instead of every pair being checked against the whole OR.
func (t *queryTranslator) union(branches []*expr.Expr) (string, error) {
	parts := make([]string, len(branches))
	inUnion := t.inUnion
	t.inUnion = true
	defer func() { t.inUnion = inUnion }()
	for i, branch := range branches {
		part, err := t.translateORArm(branch)
		if err != nil {
			return "", err
		}
		parts[i] = "SELECT request.id FROM request WHERE " + part
	}
	return "request.id IN (" + strings.Join(parts, " UNION ") + ")", nil
}

// translateORArm translates one arm of a positive OR. Single positive leaves
// record directly onto t.prov (zero extra gating overhead), whereas AND and
// NOT arms with positive probes are recorded as a gated provenanceBranch so
// their probes apply only to page pairs that satisfy the whole arm.
func (t *queryTranslator) translateORArm(arm *expr.Expr) (string, error) {
	call := arm.GetCallExpr()
	if call == nil {
		return t.condition(arm)
	}
	switch call.GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd:
		conjuncts, err := t.collectANDConjuncts(arm, t.depth)
		if err != nil {
			return "", err
		}
		t.depth++
		defer func() { t.depth-- }()
		parts := make([]string, len(conjuncts))
		branchConjuncts := make([]provenanceConjunct, 0, len(conjuncts))
		hasProv := false
		for i, c := range conjuncts {
			prevProv := t.prov
			prevText := t.text
			argStart := len(t.args)
			var childProv matchProvenance
			t.prov = &childProv
			t.text = false
			part, err := t.condition(c)
			childText := t.text
			t.text = prevText || childText
			t.prov = prevProv
			if err != nil {
				return "", err
			}
			parts[i] = "(" + part + ")"
			if childProv.hasAny() {
				hasProv = true
			}
			branchConjuncts = append(branchConjuncts, provenanceConjunct{
				sql:           part,
				args:          slices.Clone(t.args[argStart:]),
				hasText:       childText,
				iffProvenance: childProv.hasAny() && t.isProvenanceIFF(c),
				provenance:    childProv,
			})
		}
		if hasProv {
			t.prov.branches = append(t.prov.branches, provenanceBranch{conjuncts: branchConjuncts})
		}
		return strings.Join(parts, " AND "), nil

	case filtering.FunctionNot:
		prevProv := t.prov
		prevText := t.text
		argStart := len(t.args)
		var childProv matchProvenance
		t.prov = &childProv
		t.text = false
		part, err := t.condition(arm)
		childText := t.text
		t.text = prevText || childText
		t.prov = prevProv
		if err != nil {
			return "", err
		}
		if childProv.hasAny() {
			t.prov.branches = append(t.prov.branches, provenanceBranch{
				conjuncts: []provenanceConjunct{{
					sql:           part,
					args:          slices.Clone(t.args[argStart:]),
					hasText:       childText,
					iffProvenance: t.isProvenanceIFF(arm),
					provenance:    childProv,
				}},
			})
		}
		return part, nil

	default:
		return t.condition(arm)
	}
}

func (t *queryTranslator) collectANDConjuncts(e *expr.Expr, depth int) ([]*expr.Expr, error) {
	call := e.GetCallExpr()
	if call == nil || (call.GetFunction() != filtering.FunctionAnd && call.GetFunction() != filtering.FunctionFuzzyAnd) {
		return []*expr.Expr{e}, nil
	}
	depth++
	if depth > maxQueryDepth {
		return nil, t.errorAt(e, "query nests more than %d conditions; use fewer conditions or less nesting", maxQueryDepth)
	}
	var out []*expr.Expr
	for _, arg := range call.GetArgs() {
		sub, err := t.collectANDConjuncts(arg, depth)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	return out, nil
}

// isProvenanceIFF reports whether a pair satisfies positive expression e if
// and only if evaluating e's matchProvenance produces a non-zero matchSource.
func (t *queryTranslator) isProvenanceIFF(e *expr.Expr) bool {
	call := e.GetCallExpr()
	if call == nil {
		return true
	}
	args := call.GetArgs()
	switch fn := call.GetFunction(); fn {
	case filtering.FunctionOr:
		for _, arg := range args {
			if !t.isProvenanceIFF(arg) {
				return false
			}
		}
		return len(args) > 0
	case filtering.FunctionNot:
		if len(args) != 1 {
			return false
		}
		inner := args[0].GetCallExpr()
		if inner != nil && inner.GetFunction() == filtering.FunctionNot && len(inner.GetArgs()) == 1 {
			return t.isProvenanceIFF(inner.GetArgs()[0])
		}
		return false
	case filtering.FunctionHas, regexFunction:
		if len(args) != 2 {
			return false
		}
		name, _, err := t.fieldName(args[0])
		if err != nil {
			return false
		}
		switch trafficFields[name].kind {
		case fieldIndexedText, fieldMetadata, fieldFinding, fieldTestCase, fieldMessageText:
			return true
		}
		return false
	default:
		op, ok := comparisonOperators[fn]
		if !ok || op == "!=" || len(args) != 2 {
			return false
		}
		name, _, err := t.fieldName(args[0])
		if err != nil {
			return false
		}
		switch trafficFields[name].kind {
		case fieldMetadata, fieldFinding, fieldTestCase:
			return true
		}
		return false
	}
}

// orBranches returns the branches of an OR, with nested ORs flattened.
func orBranches(e *expr.Expr) []*expr.Expr {
	call := e.GetCallExpr()
	if call.GetFunction() != filtering.FunctionOr {
		return []*expr.Expr{e}
	}
	var branches []*expr.Expr
	for _, arg := range call.GetArgs() {
		branches = append(branches, orBranches(arg)...)
	}
	return branches
}

func (t *queryTranslator) allIndexDriven(branches []*expr.Expr) bool {
	for _, branch := range branches {
		if !t.indexDriven(branch) {
			return false
		}
	}
	return true
}

// indexDriven reports whether an index can find the pairs that match e
// without checking every pair: a text term or a regex on indexed text, a link, note or highlight, a number, a requested_at
// lower bound, an equality on an indexed field or on metadata.armory_run_id,
// or an AND with one of these.
// An invalid e reports false; translating it reports the error.
func (t *queryTranslator) indexDriven(e *expr.Expr) bool {
	call := e.GetCallExpr()
	if call == nil {
		return true // bare text
	}
	args := call.GetArgs()
	switch function := call.GetFunction(); function {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd:
		return slices.ContainsFunc(args, t.indexDriven)
	case filtering.FunctionOr:
		return t.allIndexDriven(orBranches(e))
	case filtering.FunctionHas:
		name, path, err := t.fieldName(args[0])
		if err != nil {
			return false
		}
		kind := trafficFields[name].kind
		if kind == fieldFinding {
			return len(path) == 0
		}
		if kind == fieldTestCase {
			return len(path) == 0 || (len(path) == 1 && path[0] == "tags")
		}
		if kind == fieldMessageText {
			return len(path) == 0
		}
		return kind == fieldIndexedText || kind == fieldMetadata || kind == fieldLink || kind == fieldHighlight
	case regexFunction:
		// A regex on indexed text reads its candidates from the index; a
		// regex on finding or test_case reads their small tables via an IN set.
		if len(args) != 2 {
			return false
		}
		name, path, err := t.fieldName(args[0])
		if err != nil {
			return false
		}
		switch trafficFields[name].kind {
		case fieldIndexedText, fieldMessageText:
			return len(path) == 0
		case fieldFinding:
			return len(path) == 0 || (len(path) == 1 && path[0] == "severity")
		case fieldTestCase:
			return len(path) == 0 || (len(path) == 1 && (path[0] == "category" || path[0] == "tags"))
		default:
			return false
		}
	default:
		op, ok := comparisonOperators[function]
		if !ok || len(args) != 2 {
			return false
		}
		name, path, err := t.fieldName(args[0])
		if err != nil {
			return false
		}
		field := trafficFields[name]
		switch {
		case field.kind == fieldMetadata:
			jsonPath, err := t.metadataPath(args[0], path)
			if err != nil {
				return false
			}
			if len(path) == 1 && path[0] == "has_note" && op == "=" {
				return true
			}
			_, run := armoryRunText(jsonPath, args[1])
			return run && op == "="
		case field.kind == fieldFinding:
			if len(path) == 0 || (len(path) == 1 && path[0] == "severity") {
				return op == "="
			}
			if len(path) == 1 && path[0] == "cvss_score" {
				return op != "!="
			}
			return false
		case field.kind == fieldTestCase:
			if len(path) == 0 || (len(path) == 1 && path[0] == "category") {
				return op == "="
			}
			return false
		case field.kind == fieldLink, field.kind == fieldSitemap, field.kind == fieldHighlight, field.kind == fieldID:
			return op == "="
		case field.kind == fieldNumber:
			return op != "!="
		case name == "requested_at":
			return op == "=" || op == ">" || op == ">="
		case !field.indexed:
			return false
		case field.kind == fieldExactText:
			value, ok := literalText(args[1])
			return ok && op == "=" && !strings.Contains(value, "*")
		default:
			return op != "!="
		}
	}
}

// has translates field:value, which searches one indexed text part or checks
// presence with :*.
func (t *queryTranslator) has(e, lhs, rhs *expr.Expr) (string, error) {
	name, field, path, err := t.field(lhs)
	if err != nil {
		return "", err
	}
	switch field.kind {
	case fieldInteger:
		if !field.hasPresence {
			break
		}
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		// The parser reads status_code:* as the string "*".
		if rhs.GetConstExpr().GetStringValue() != "*" {
			return "", t.errorAt(e, "operator : on %s takes only *, as in %s:*; use = or another comparison", name, name)
		}
		return field.column + " IS NOT NULL", nil
	case fieldIndexedText:
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		// An unquoted note:* means the pair has a note. Any other value,
		// including a quoted "*", stays a text search.
		if name == "note" && t.sourceToken(rhs) == "*" {
			t.recordNoteProbe(noteProbePresence, "")
			return noteExists, nil
		}
		return t.textMatch(rhs, field.column)
	case fieldMessageText:
		return t.messageHas(lhs, rhs, name, field.messageKind, path)
	case fieldExactText:
		return "", t.errorAt(e, "operator : is not supported on %s; use = or !=, with * at the start or end", name)
	case fieldMetadata:
		if len(path) > 0 {
			// The parser reads metadata.<key>:* as the string "*".
			if rhs.GetConstExpr().GetStringValue() != "*" {
				return "", t.errorAt(e, "operator : on a metadata key takes only *, as in metadata.%s:*; use = or != to compare its value", strings.Join(path, "."))
			}
			jsonPath, err := t.metadataPath(lhs, path)
			if err != nil {
				return "", err
			}
			// json_type is NULL only when the key is absent; a JSON null
			// value has the type 'null'.
			t.recordMetadataProbe(metadataProbe{kind: metadataProbePresent, path: slices.Clone(path)})
			if path[0] == "has_note" {
				if len(path) > 1 {
					return "0", nil
				}
				return noteExists, nil
			}
			t.bind(jsonPath)
			return "json_type(" + field.column + ", ?) IS NOT NULL", nil
		}
		// metadata:"text" searches the whole indexed metadata.
		return t.textMatch(rhs, field.column)
	case fieldFinding:
		return t.findingHas(e, lhs, rhs, path)
	case fieldTestCase:
		return t.testCaseHas(e, lhs, rhs, path)
	case fieldLink:
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		// The parser reads launchpad:* as the string "*".
		if rhs.GetConstExpr().GetStringValue() != "*" {
			noun := field.links.noun
			return "", t.errorAt(e, "operator : on %s takes only *, as in %s:*; use %s = \"<%s id>\" for one %s", name, name, name, noun, noun)
		}
		return field.links.anyMember(), nil
	case fieldHighlight:
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		if rhs.GetConstExpr().GetStringValue() != "*" {
			return "", t.errorAt(e, "operator : on highlight takes only *, as in highlight:*; use highlight = 3 for one highlight")
		}
		return anyHighlight, nil
	case fieldID:
		return "", t.errorAt(e, "operator : is not supported on id; use = or !=, for example id = \"01937f5d-351a-7e68-936d-61a7a25661a3\"")
	case fieldStreamed:
		if len(path) > 0 {
			return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
		}
		if rhs.GetConstExpr().GetStringValue() != "*" {
			return "", t.errorAt(e, "operator : on streamed takes only *, as in streamed:*; use request_framing or response_framing = \"grpc\" for one framing")
		}
		return streamedPair, nil
	}
	return "", t.errorAt(e, "operator : is not supported on %s; use = or another comparison", name)
}

// textMatch matches pairs whose indexed text contains the term e, in one index
// column or, when column is empty, in any of them.
func (t *queryTranslator) textMatch(e *expr.Expr, column string) (string, error) {
	term, ok := t.textTerm(e)
	if !ok {
		return "", t.errorAt(e, "expected text to search for, for example \"token\"")
	}
	if utf8.RuneCountInString(term) < minTextTermLength {
		return "", t.errorAt(e, "text term %q is shorter than %d characters; search for a longer term", term, minTextTermLength)
	}
	// Quoting makes the term one literal phrase, so FTS5 syntax characters
	// such as - and : in it are plain text.
	phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	var search string
	switch column {
	case "":
		t.recordBareText(term)
		// The body index decides the plan, and a walk bounds the
		// annotation index search to the same window. Findings and test
		// cases are small tables scanned directly through their link tables
		// under both plans.
		t.windowed = t.walks(bodyCandidates(bodyColumns, term, phrase))
		// One IN over the union, not an OR of several INs, so SQLite builds
		// a single match set and still drives the page from it.
		search = t.bodySearch(bodyColumns, "", term, phrase) +
			" UNION " + t.indexSearch("traffic_annotation_index", phrase) +
			" UNION " + t.messageSearch("", term, phrase) +
			" UNION " + t.findingTextSearch(term) +
			" UNION " + t.testCaseTextSearch(term)
		t.windowed = false
	case "note", "metadata":
		if column == "note" {
			t.recordNoteProbe(noteProbeText, term)
		} else {
			t.recordMetadataProbe(metadataProbe{kind: metadataProbeText, value: term})
		}
		search = t.indexSearch("traffic_annotation_index", column+" : "+phrase)
	default:
		if col, ok := parseBodyIndexColumn(column); ok {
			t.recordHTTPProbe(col, false, term)
		}
		t.windowed = t.walks(bodyCandidates(column, term, phrase))
		search = t.bodySearch(column, column, term, phrase)
		t.windowed = false
	}
	return "request.id IN (" + search + ")", nil
}

// bodySearch selects the ids of pairs whose body index text in the columns
// of filter contains term, which phrase quotes. column is the one body index
// column filter names, or "" for all four.
//
// FTS5 matches a phrase by walking the positions of each of its trigrams in
// every candidate row, once per trigram in the phrase. Distinct trigrams
// share no positions, so that walk costs about one pass over the text. A term
// that repeats a trigram, such as a run of one character, walks the same
// positions once per repeat, which over padded or repetitive bodies took
// 39 seconds across 90,000 pairs. Such a term finds its candidates by its
// distinct trigrams instead, which needs no positions, and
// pair_text_check settles each candidate by searching its text.
func (t *queryTranslator) bodySearch(filter, column, term, phrase string) string {
	if !repeatsTrigram(term) {
		return t.indexSearch("traffic_index", filter+" : "+phrase)
	}
	t.text = true
	t.bind(bodyCandidates(filter, term, phrase))
	search := "SELECT k.request_id FROM traffic_index JOIN traffic_index_key k ON k.id = traffic_index.rowid" +
		" JOIN request r ON r.id = k.request_id WHERE traffic_index MATCH ?" + t.afterBound("traffic_index") + t.windowBound("traffic_index")
	raws := "r.request_raw, r.response_raw"
	if bodyColumn, ok := parseBodyIndexColumn(column); ok {
		raws = bodyColumn.rawArguments("r")
	}
	// When the check cannot tell, FTS5 matches the phrase against this
	// pair's row alone.
	t.bind(column, term, filter+" : "+phrase)
	return search + " AND CASE " + pairTextCheckFunction + "(" + raws + ", ?, ?) WHEN 1 THEN 1 WHEN 0 THEN 0" +
		" ELSE EXISTS (SELECT 1 FROM traffic_index WHERE traffic_index MATCH ? AND traffic_index.rowid = k.id) END"
}

// bodyColumns is the column filter on every body index match. Body index rows
// written before the annotation index still hold note and metadata text, which
// must never match (docs/adr/2026-10-14-search-index-splits-annotations-from-bodies.md).
const bodyColumns = "{request_head request_body response_head response_body}"

// indexSearch selects the ids of pairs whose row in the FTS5 table, the body
// index traffic_index or the annotation index traffic_annotation_index,
// matches the FTS5 expression match. Both are keyed on traffic_index_key.
func (t *queryTranslator) indexSearch(table, match string) string {
	t.text = true
	t.bind(match)
	return "SELECT k.request_id FROM " + table + " JOIN traffic_index_key k ON k.id = " + table + ".rowid WHERE " + table + " MATCH ?" +
		t.afterBound(table) + t.windowBound(table)
}

// afterBound returns the condition, with a leading AND, that limits a search
// of table to the index rows pairs above after can have, or "" without after.
func (t *queryTranslator) afterBound(table string) string {
	if t.after == nil {
		return ""
	}
	// Every pair above after has an index key at or above the smallest key
	// of those pairs, so the search can start there. When none of them is
	// indexed yet, the bound is NULL and the term matches none of them,
	// as it would without the bound.
	t.bind(*t.after)
	return " AND " + table + ".rowid >= (SELECT min(id) FROM traffic_index_key WHERE request_id > ?)"
}

func (t *queryTranslator) comparison(e *expr.Expr, op string, lhs, rhs *expr.Expr) (string, error) {
	name, field, path, err := t.field(lhs)
	if err != nil {
		return "", err
	}
	if field.kind != fieldMetadata && field.kind != fieldFinding && field.kind != fieldTestCase && len(path) > 0 {
		return "", t.errorAt(lhs, "field %q has no member %q", name, path[0])
	}

	switch field.kind {
	case fieldIndexedText, fieldMessageText:
		return "", t.errorAt(e, "operator %s is not supported on %s; use :, for example %s:\"text\"", op, name, name)

	case fieldExactText:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on %s; use = or !=", op, name)
		}
		value, ok := literalText(rhs)
		if !ok {
			return "", t.errorAt(rhs, "%s needs a text value, for example %s = \"value\"", name, name)
		}
		return negate(op, t.matchExactText(field.column, field.foldCase, value)), nil

	case fieldInteger:
		value := rhs.GetConstExpr()
		if value == nil {
			return "", t.errorAt(rhs, "%s needs a whole number", name)
		}
		if _, ok := value.GetConstantKind().(*expr.Constant_Int64Value); !ok {
			return "", t.errorAt(rhs, "%s needs a whole number", name)
		}
		cond := t.compare(field.column, op, value.GetInt64Value())
		if field.present && op == "!=" {
			cond = "(" + field.column + " IS NOT NULL AND " + cond + ")"
		}
		return cond, nil

	case fieldTimestamp:
		value, err := t.timestamp(rhs, name)
		if err != nil {
			return "", err
		}
		cond := t.compare(field.column, op, float64(value.UnixNano())/1e9)
		if name == "requested_at" && (op == ">" || op == ">=" || op == "=") {
			// The condition implies the id bound, so adding it changes no
			// result, but lets the id index drive the read.
			t.bind(idFloor(value.Add(-requestedAtIDSlack)))
			cond = "(" + cond + ") AND id >= ?"
		}
		return cond, nil

	case fieldFinding:
		return t.findingComparison(e, op, lhs, rhs, path)

	case fieldTestCase:
		return t.testCaseComparison(e, op, lhs, rhs, path)

	case fieldLink:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on %s; use =, !=, or %s:*", op, name, name)
		}
		id, err := t.linkTargetID(rhs, name, field.links.noun)
		if err != nil {
			return "", err
		}
		t.bind(id)
		return negate(op, field.links.member()), nil

	case fieldID:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on id; use = or !=", op)
		}
		id, err := t.linkTargetID(rhs, name, "pair")
		if err != nil {
			return "", err
		}
		t.bind(id)
		return negate(op, field.column+" = ?"), nil

	case fieldSitemap:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on sitemap; use = or !=", op)
		}
		node, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue)
		if !ok {
			return "", t.errorAt(rhs, "sitemap needs a quoted node name, for example sitemap = \"https://api.example.com/users\"")
		}
		t.sitemap = true
		t.bind(node.StringValue, node.StringValue+"/", node.StringValue+"0")
		return negate(op, sitemapSubtree), nil

	case fieldHighlight:
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on highlight; use =, !=, or highlight:*", op)
		}
		value, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_Int64Value)
		if !ok || value.Int64Value < domain.MinHighlight || value.Int64Value > domain.MaxHighlight {
			return "", t.errorAt(rhs, "highlight needs a whole number from %d to %d", domain.MinHighlight, domain.MaxHighlight)
		}
		t.bind(value.Int64Value)
		return negate(op, highlightIs), nil

	case fieldNumber:
		value, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_Int64Value)
		if !ok {
			return "", t.errorAt(rhs, "number needs a whole number, for example number = 10")
		}
		t.bind(value.Int64Value)
		if op == "!=" {
			return negate(op, fmt.Sprintf(numberIs, "=")), nil
		}
		return fmt.Sprintf(numberIs, op), nil

	case fieldStreamed:
		return "", t.errorAt(e, "operator %s is not supported on streamed; use streamed:* or NOT streamed:*", op)

	case fieldScope:
		value := rhs.GetIdentExpr().GetName()
		if (op != "=" && op != "!=") || (value != "true" && value != "false") {
			return "", t.errorAt(e, "in_scope is true or false; use in_scope, NOT in_scope, or in_scope = false")
		}
		if value == "false" {
			op = map[string]string{"=": "!=", "!=": "="}[op]
		}
		t.bind(int64(t.scope))
		return negate(op, scopeStatusCondition), nil

	case fieldMetadata:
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
		if path[0] == "has_note" {
			return t.hasNoteMetadataComparison(op, path, rhs)
		}
		if run, ok := armoryRunText(jsonPath, rhs); ok {
			// The same match as metadataEquals for a string, through the
			// run index.
			if op == "=" {
				t.recordMetadataProbe(metadataProbe{
					kind:   metadataProbeEquals,
					path:   slices.Clone(path),
					eqKind: metaValString,
					strVal: run,
				})
			}
			t.bind(run)
			return negate(op, "("+armoryRunKey+" = ? AND json_type(metadata, '"+armoryRunPath+"') = 'text')"), nil
		}
		cond, err := t.metadataEquals(field.column, false, rhs, jsonPath)
		if err != nil {
			return "", err
		}
		if op == "=" {
			if probe, ok := metadataEqualsProbe(path, rhs); ok {
				t.recordMetadataProbe(probe)
			}
		}
		return negate(op, cond), nil
	}
	return "", t.errorAt(lhs, "unknown field %q", name)
}

// hasNoteMetadataComparison translates comparisons on metadata.has_note (or
// nested paths beneath it) against the notes table rather than request.metadata,
// because has_note is derived on read as integer 1 when a non-empty note exists
// and absent otherwise.
func (t *queryTranslator) hasNoteMetadataComparison(op string, path []string, rhs *expr.Expr) (string, error) {
	probe, ok := metadataEqualsProbe(path, rhs)
	if !ok {
		return "", t.errorAt(rhs, "metadata keys compare with a string, number, true, false, or null")
	}
	if op == "=" {
		t.recordMetadataProbe(probe)
	}
	if len(path) == 1 && probe.eqKind == metaValNumber && probe.numVal == 1 {
		return negate(op, noteExists), nil
	}
	return negate(op, "0"), nil
}

// field returns the declared traffic field a field reference names, with its
// root name and any .member path.
func (t *queryTranslator) field(e *expr.Expr) (string, trafficField, []string, error) {
	name, path, err := t.fieldName(e)
	if err != nil {
		return "", trafficField{}, nil, err
	}
	field, ok := trafficFields[name]
	if !ok {
		return "", trafficField{}, nil, t.errorAt(e, "unknown field %q", strings.Join(append([]string{name}, path...), "."))
	}
	return name, field, path, nil
}

// linkTargetID returns the id of the launchpad, finding or test case (noun)
// that a quoted string names for the field name.
func (t *queryTranslator) linkTargetID(e *expr.Expr, name, noun string) (uuid.UUID, error) {
	value, ok := e.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue)
	if !ok {
		return uuid.Nil, t.errorAt(e, "%s needs a quoted %s id, for example %s = \"01937f5d-351a-7e68-936d-61a7a25661a3\"", name, noun, name)
	}
	id, err := uuid.Parse(value.StringValue)
	if err != nil {
		return uuid.Nil, t.errorAt(e, "%q is not a %s id; use a %s UUID", value.StringValue, noun, noun)
	}
	return id, nil
}

// armoryRunText returns the string a comparison of the metadata key at path
// with rhs looks for, when path is armory_run_id and metadataEquals would
// compare it as a string.
func armoryRunText(path string, rhs *expr.Expr) (string, bool) {
	if path != armoryRunPath {
		return "", false
	}
	if constant, ok := rhs.GetConstExpr().GetConstantKind().(*expr.Constant_StringValue); ok {
		return constant.StringValue, true
	}
	switch name := rhs.GetIdentExpr().GetName(); name {
	case "", "true", "false", "null":
		return "", false
	default:
		return name, true
	}
}

// requestedAtIDSlack is how much older than its requested_at a pair's id may
// be. A pair's UUIDv7 id is minted when the proxy receives the request,
// just after requested_at is read, except for a launch: its id is minted
// when the launch is registered, shortly before the request reaches the
// proxy. A lower bound on requested_at therefore implies a lower bound on id
// this much earlier.
//
// Only lower bounds are derived. An id can be much newer than requested_at,
// for example after the clock steps back (UUIDv7 ids stay monotonic) or for
// pairs written with an older requested_at, so an upper bound on
// requested_at implies no upper bound on id.
const requestedAtIDSlack = time.Hour

// idFloor returns the smallest pair id, in the id column's text form, that a
// UUIDv7 minted at or after at can have.
func idFloor(at time.Time) string {
	var id uuid.UUID
	ms := max(at.UnixMilli(), 0)
	for i := range 6 {
		id[i] = byte(ms >> (8 * (5 - i)))
	}
	return id.String()
}

// bareScopeFields rewrites each bare in_scope that stands as a condition,
// alone or under AND, OR and NOT, as in_scope = true, so every walk of the
// query sees a comparison rather than bare text.
func bareScopeFields(e *expr.Expr) *expr.Expr {
	if e.GetIdentExpr().GetName() == "in_scope" {
		return &expr.Expr{Id: e.GetId(), ExprKind: &expr.Expr_CallExpr{CallExpr: &expr.Expr_Call{
			Function: filtering.FunctionEquals,
			Args: []*expr.Expr{
				e,
				{Id: e.GetId(), ExprKind: &expr.Expr_IdentExpr{IdentExpr: &expr.Expr_Ident{Name: "true"}}},
			},
		}}}
	}
	call := e.GetCallExpr()
	switch call.GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd, filtering.FunctionOr, filtering.FunctionNot:
	default:
		return e
	}
	args := make([]*expr.Expr, len(call.GetArgs()))
	for i, arg := range call.GetArgs() {
		args[i] = bareScopeFields(arg)
	}
	return &expr.Expr{Id: e.GetId(), ExprKind: &expr.Expr_CallExpr{CallExpr: &expr.Expr_Call{Function: call.GetFunction(), Args: args}}}
}
