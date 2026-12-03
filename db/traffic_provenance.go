package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

// matchSource is a bitmask of canonical match provenance sources reported in
// RequestResponseSummary.MatchedIn. Bit order matches canonical alphabetical
// order so names() returns a sorted, deduplicated slice without sorting.
type matchSource uint16

const (
	matchSourceFinding matchSource = 1 << iota
	matchSourceMetadata
	matchSourceNote
	matchSourceRequestBody
	matchSourceRequestHead
	matchSourceResponseBody
	matchSourceResponseHead
	matchSourceStreamMessage
	matchSourceTestCase
	matchSourceWebSocketMessage
)

var matchSourceNames = [...]struct {
	bit  matchSource
	name string
}{
	{matchSourceFinding, "finding"},
	{matchSourceMetadata, "metadata"},
	{matchSourceNote, "note"},
	{matchSourceRequestBody, "request_body"},
	{matchSourceRequestHead, "request_head"},
	{matchSourceResponseBody, "response_body"},
	{matchSourceResponseHead, "response_head"},
	{matchSourceStreamMessage, "stream_message"},
	{matchSourceTestCase, "test_case"},
	{matchSourceWebSocketMessage, "websocket_message"},
}

// names returns the canonical sorted source names set in m, or nil when m is 0.
func (m matchSource) names() []string {
	if m == 0 {
		return nil
	}
	out := make([]string, 0, bits.OnesCount16(uint16(m)))
	for _, entry := range matchSourceNames {
		if m&entry.bit != 0 {
			out = append(out, entry.name)
		}
	}
	return out
}

type textOrRegexProbe struct {
	isRegex bool
	value   string // search term when !isRegex, RE2 pattern when isRegex
}

type noteProbeKind uint8

const (
	noteProbePresence noteProbeKind = iota
	noteProbeText
	noteProbeRegex
)

type noteProbe struct {
	kind  noteProbeKind
	value string
}

type metadataProbeKind uint8

const (
	metadataProbeText metadataProbeKind = iota
	metadataProbePresent
	metadataProbeEquals
	metadataProbeRegex
)

type metadataValueKind uint8

const (
	metaValString metadataValueKind = iota
	metaValNumber
	metaValBool
	metaValNull
)

type metadataProbe struct {
	kind    metadataProbeKind
	path    []string
	value   string // term for text, pattern for regex
	eqKind  metadataValueKind
	strVal  string
	numVal  float64
	boolVal bool
}

type sqlProvenanceProbe struct {
	sql  string
	args []any
}

type messageProbeKind uint8

const (
	messageProbePresence messageProbeKind = iota
	messageProbeText
	messageProbeRegex
)

type messageProbe struct {
	kind         messageProbeKind
	value        string // term for text, pattern for regex
	trigramMatch string // FTS5 trigram expression for regex
}

// provenanceConjunct is one conjunct of a gated AND or NOT arm inside a
// positive OR.
type provenanceConjunct struct {
	// sql and args hold the translated SQL condition for this conjunct, used
	// when the conjunct has no positive probes or when a matching pair can
	// satisfy it with a zero provenance mask (e.g. a mixed OR).
	sql  string
	args []any
	// hasText reports whether sql queries an FTS5 index so non-text SQL
	// filters can narrow the page before any text filter runs.
	hasText bool
	// iffProvenance reports that a pair satisfies this conjunct if and only if
	// evaluating provenance yields a non-zero matchSource bitmask.
	iffProvenance bool
	// provenance holds the positive probes of this conjunct, if any.
	provenance matchProvenance
}

// provenanceBranch is a gated arm of a positive OR whose positive probes
// contribute to matched_in only for page pairs that satisfy every conjunct.
type provenanceBranch struct {
	conjuncts []provenanceConjunct
}

// bodyColumnSource maps a bodyIndexColumn to its canonical matchSource bit and
// slice index in matchProvenance.httpProbes.
func bodyColumnSource(col bodyIndexColumn) (matchSource, int) {
	switch col {
	case requestHeadColumn:
		return matchSourceRequestHead, 0
	case requestBodyColumn:
		return matchSourceRequestBody, 1
	case responseHeadColumn:
		return matchSourceResponseHead, 2
	case responseBodyColumn:
		return matchSourceResponseBody, 3
	default:
		return 0, -1
	}
}

var httpProbeColumns = [4]struct {
	col bodyIndexColumn
	bit matchSource
}{
	{requestHeadColumn, matchSourceRequestHead},
	{requestBodyColumn, matchSourceRequestBody},
	{responseHeadColumn, matchSourceResponseHead},
	{responseBodyColumn, matchSourceResponseBody},
}

// matchProvenance collects the positive (non-negated) content and cross-source
// predicates seen while translating a traffic query.
type matchProvenance struct {
	// guaranteed holds sources that every returned pair is guaranteed to match
	// because a positive single-source predicate was ANDed at top level.
	guaranteed matchSource

	// Dynamic probes evaluated per page for sources not already in guaranteed.
	httpProbes      [4][]textOrRegexProbe
	noteProbes      []noteProbe
	metadataProbes  []metadataProbe
	findingProbes   []sqlProvenanceProbe
	testCaseProbes  []sqlProvenanceProbe
	wsMsgProbes     []messageProbe
	streamMsgProbes []messageProbe

	// branches holds gated OR arms (AND or NOT arms with positive probes).
	// Empty for bare-text, top-level AND, and pure-content OR queries.
	branches []provenanceBranch
}

// hasAny reports whether the query contains any positive provenance probe.
func (p *matchProvenance) hasAny() bool {
	if p == nil {
		return false
	}
	if p.guaranteed != 0 || len(p.branches) > 0 {
		return true
	}
	for i := range p.httpProbes {
		if len(p.httpProbes[i]) > 0 {
			return true
		}
	}
	return len(p.noteProbes) > 0 ||
		len(p.metadataProbes) > 0 ||
		len(p.findingProbes) > 0 ||
		len(p.testCaseProbes) > 0 ||
		len(p.wsMsgProbes) > 0 ||
		len(p.streamMsgProbes) > 0
}

// needsDynamicEval reports whether any dynamic probe or gated branch targets a
// source that is not already guaranteed to match every returned row.
func (p *matchProvenance) needsDynamicEval() bool {
	if p == nil {
		return false
	}
	if len(p.branches) > 0 {
		return true
	}
	for i, info := range httpProbeColumns {
		if len(p.httpProbes[i]) > 0 && p.guaranteed&info.bit == 0 {
			return true
		}
	}
	if len(p.noteProbes) > 0 && p.guaranteed&matchSourceNote == 0 {
		return true
	}
	if len(p.metadataProbes) > 0 && p.guaranteed&matchSourceMetadata == 0 {
		return true
	}
	if len(p.findingProbes) > 0 && p.guaranteed&matchSourceFinding == 0 {
		return true
	}
	if len(p.testCaseProbes) > 0 && p.guaranteed&matchSourceTestCase == 0 {
		return true
	}
	if len(p.wsMsgProbes) > 0 && p.guaranteed&matchSourceWebSocketMessage == 0 {
		return true
	}
	if len(p.streamMsgProbes) > 0 && p.guaranteed&matchSourceStreamMessage == 0 {
		return true
	}
	return false
}

// recordBareText records a positive bare-text term across all 10 sources.
func (t *queryTranslator) recordBareText(term string) {
	if t.negated {
		return
	}
	p := t.prov
	for i := range p.httpProbes {
		p.httpProbes[i] = append(p.httpProbes[i], textOrRegexProbe{value: term})
	}
	p.noteProbes = append(p.noteProbes, noteProbe{kind: noteProbeText, value: term})
	p.metadataProbes = append(p.metadataProbes, metadataProbe{kind: metadataProbeText, value: term})
	p.findingProbes = append(p.findingProbes, sqlProvenanceProbe{
		sql:  findingTextWhereSQL,
		args: []any{term, term, term, term},
	})
	p.testCaseProbes = append(p.testCaseProbes, sqlProvenanceProbe{
		sql:  testCaseTextWhereSQL,
		args: []any{term, term, term, term, term},
	})
	p.wsMsgProbes = append(p.wsMsgProbes, messageProbe{kind: messageProbeText, value: term})
	p.streamMsgProbes = append(p.streamMsgProbes, messageProbe{kind: messageProbeText, value: term})
}

func (t *queryTranslator) recordHTTPProbe(col bodyIndexColumn, isRegex bool, value string) {
	if t.negated {
		return
	}
	bit, idx := bodyColumnSource(col)
	if idx < 0 {
		return
	}
	if t.mustMatch {
		t.prov.guaranteed |= bit
		return
	}
	t.prov.httpProbes[idx] = append(t.prov.httpProbes[idx], textOrRegexProbe{isRegex: isRegex, value: value})
}

func (t *queryTranslator) recordNoteProbe(kind noteProbeKind, value string) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.prov.guaranteed |= matchSourceNote
		return
	}
	t.prov.noteProbes = append(t.prov.noteProbes, noteProbe{kind: kind, value: value})
}

func (t *queryTranslator) recordMetadataProbe(probe metadataProbe) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.prov.guaranteed |= matchSourceMetadata
		return
	}
	t.prov.metadataProbes = append(t.prov.metadataProbes, probe)
}

func (t *queryTranslator) recordFindingProbe(whereSQL string, args []any) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.prov.guaranteed |= matchSourceFinding
		return
	}
	t.prov.findingProbes = append(t.prov.findingProbes, sqlProvenanceProbe{
		sql:  whereSQL,
		args: slices.Clone(args),
	})
}

func (t *queryTranslator) recordTestCaseProbe(whereSQL string, args []any) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.prov.guaranteed |= matchSourceTestCase
		return
	}
	t.prov.testCaseProbes = append(t.prov.testCaseProbes, sqlProvenanceProbe{
		sql:  whereSQL,
		args: slices.Clone(args),
	})
}

func (t *queryTranslator) recordMessageProbe(kind messageKind, probe messageProbe) {
	if t.negated {
		return
	}
	desc, ok := kind.descriptor()
	if !ok {
		return
	}
	if t.mustMatch {
		t.prov.guaranteed |= desc.source
		return
	}
	switch kind {
	case messageKindWebSocket:
		t.prov.wsMsgProbes = append(t.prov.wsMsgProbes, probe)
	case messageKindStream:
		t.prov.streamMsgProbes = append(t.prov.streamMsgProbes, probe)
	}
}

// metadataEqualsProbe builds a metadataProbe for a positive metadata.<key> = rhs
// comparison, mirroring metadataEquals.
func metadataEqualsProbe(path []string, rhs *expr.Expr) (metadataProbe, bool) {
	probe := metadataProbe{kind: metadataProbeEquals, path: slices.Clone(path)}
	switch kind := rhs.GetExprKind().(type) {
	case *expr.Expr_ConstExpr:
		switch constant := kind.ConstExpr.GetConstantKind().(type) {
		case *expr.Constant_StringValue:
			probe.eqKind, probe.strVal = metaValString, constant.StringValue
			return probe, true
		case *expr.Constant_Int64Value:
			probe.eqKind, probe.numVal = metaValNumber, float64(constant.Int64Value)
			return probe, true
		case *expr.Constant_DoubleValue:
			probe.eqKind, probe.numVal = metaValNumber, constant.DoubleValue
			return probe, true
		}
	case *expr.Expr_IdentExpr:
		switch name := kind.IdentExpr.GetName(); name {
		case "true":
			probe.eqKind, probe.boolVal = metaValBool, true
			return probe, true
		case "false":
			probe.eqKind, probe.boolVal = metaValBool, false
			return probe, true
		case "null":
			probe.eqKind = metaValNull
			return probe, true
		default:
			probe.eqKind, probe.strVal = metaValString, name
			return probe, true
		}
	}
	return metadataProbe{}, false
}

// provenancePageRow is the minimal page-row view needed to compute matched_in.
type provenancePageRow struct {
	id       uuid.UUID
	metadata map[string]any
}

// computeMatchedIn computes canonical matched_in provenance for the pairs in
// rows inside tx. It returns nil when p has no positive probes or rows is empty.
func computeMatchedIn(ctx context.Context, tx *sqlx.Tx, p *matchProvenance, rows []provenancePageRow, complete map[domain.JobName]bool) (map[uuid.UUID][]string, error) {
	if !p.hasAny() || len(rows) == 0 {
		return nil, nil
	}
	// Fast path: every positive probe targets a guaranteed top-level AND source.
	if !p.needsDynamicEval() {
		guaranteed := p.guaranteed.names()
		result := make(map[uuid.UUID][]string, len(rows))
		for _, row := range rows {
			result[row.id] = slices.Clone(guaranteed)
		}
		return result, nil
	}

	masks := make(map[uuid.UUID]matchSource, len(rows))
	if err := evalProvenance(ctx, tx, p, rows, complete, masks); err != nil {
		return nil, err
	}

	result := make(map[uuid.UUID][]string, len(rows))
	for _, row := range rows {
		if names := masks[row.id].names(); len(names) > 0 {
			result[row.id] = names
		}
	}
	return result, nil
}

// evalProvenance evaluates p's guaranteed sources, dynamic probes, and gated OR
// branches over rows, ORing each matched source bit into masks.
func evalProvenance(ctx context.Context, tx *sqlx.Tx, p *matchProvenance, rows []provenancePageRow, complete map[domain.JobName]bool, masks map[uuid.UUID]matchSource) error {
	if len(rows) == 0 {
		return nil
	}
	if p.guaranteed != 0 {
		for _, row := range rows {
			masks[row.id] |= p.guaranteed
		}
	}

	// Evaluate metadata.<key> probes directly against already-loaded summary
	// metadata (zero database queries).
	if p.guaranteed&matchSourceMetadata == 0 && len(p.metadataProbes) > 0 {
		evalMetadataKeyProbes(p.metadataProbes, rows, masks)
	}

	// Evaluate HTTP head/body, note, and raw metadata text probes, preferring
	// range-bounded FTS5 column lookups when the page is indexed and either
	// contiguous or rare so multi-megabyte request_raw/response_raw blobs are
	// not read from disk just to compute matched_in.
	if err := evalHTTPNoteMetadataProbes(ctx, tx, p, rows, complete, masks); err != nil {
		return err
	}

	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}

	if p.guaranteed&matchSourceFinding == 0 && len(p.findingProbes) > 0 {
		if err := evalSQLSourceProbes(ctx, tx,
			`SELECT DISTINCT fr.request_id FROM finding_requests fr JOIN findings f ON f.id = fr.finding_id WHERE fr.request_id IN (?)`,
			p.findingProbes, ids, matchSourceFinding, masks); err != nil {
			return fmt.Errorf("evaluating finding provenance: %w", err)
		}
	}

	if p.guaranteed&matchSourceTestCase == 0 && len(p.testCaseProbes) > 0 {
		if err := evalSQLSourceProbes(ctx, tx,
			`SELECT DISTINCT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE tcr.request_id IN (?)`,
			p.testCaseProbes, ids, matchSourceTestCase, masks); err != nil {
			return fmt.Errorf("evaluating test_case provenance: %w", err)
		}
	}

	if err := evalMessageProbes(ctx, tx, p, ids, masks); err != nil {
		return err
	}

	for i := range p.branches {
		if err := evalProvenanceBranch(ctx, tx, &p.branches[i], rows, complete, masks); err != nil {
			return err
		}
	}
	return nil
}

// evalProvenanceBranch evaluates a gated OR arm (an AND or NOT arm with
// positive probes). Only page pairs that satisfy every conjunct in the branch
// receive the branch's matched_in bits.
func evalProvenanceBranch(ctx context.Context, tx *sqlx.Tx, branch *provenanceBranch, rows []provenancePageRow, complete map[domain.JobName]bool, masks map[uuid.UUID]matchSource) error {
	active := rows
	branchMasks := make(map[uuid.UUID]matchSource, len(rows))

	// First narrow active with all cheap non-FTS SQL conjuncts so pairs ruled
	// out by structured filters (e.g. host = "other.com") incur zero content
	// probe work.
	var nonTextClauses []string
	var nonTextArgs []any
	var textFilterClauses []string
	var textFilterArgs []any
	for i := range branch.conjuncts {
		c := &branch.conjuncts[i]
		if c.provenance.hasAny() && c.iffProvenance {
			continue
		}
		if c.hasText {
			textFilterClauses = append(textFilterClauses, "("+c.sql+")")
			textFilterArgs = append(textFilterArgs, c.args...)
		} else {
			nonTextClauses = append(nonTextClauses, "("+c.sql+")")
			nonTextArgs = append(nonTextArgs, c.args...)
		}
	}

	if len(nonTextClauses) > 0 {
		var err error
		active, err = filterPageRowsBySQL(ctx, tx, active, nonTextClauses, nonTextArgs)
		if err != nil {
			return fmt.Errorf("filtering provenance branch: %w", err)
		}
		if len(active) == 0 {
			return nil
		}
	}

	// Next evaluate each content conjunct whose truth is equivalent to a
	// non-zero provenance mask, narrowing active as each conjunct runs.
	for i := range branch.conjuncts {
		c := &branch.conjuncts[i]
		if !c.provenance.hasAny() || !c.iffProvenance {
			continue
		}
		subMasks := make(map[uuid.UUID]matchSource, len(active))
		if err := evalProvenance(ctx, tx, &c.provenance, active, complete, subMasks); err != nil {
			return err
		}
		survivors := make([]provenancePageRow, 0, len(active))
		for _, row := range active {
			if m := subMasks[row.id]; m != 0 {
				survivors = append(survivors, row)
				branchMasks[row.id] |= m
			}
		}
		active = survivors
		if len(active) == 0 {
			return nil
		}
	}

	// Evaluate any remaining FTS-bearing SQL filters (negated FTS or mixed
	// structured+FTS OR conjuncts) on the already-narrowed active rows.
	if len(textFilterClauses) > 0 {
		var err error
		active, err = filterPageRowsBySQL(ctx, tx, active, textFilterClauses, textFilterArgs)
		if err != nil {
			return fmt.Errorf("filtering provenance branch: %w", err)
		}
		if len(active) == 0 {
			return nil
		}
	}

	// Collect provenance bits from any mixed (non-iffProvenance) conjuncts
	// whose SQL truth was verified above.
	for i := range branch.conjuncts {
		c := &branch.conjuncts[i]
		if !c.provenance.hasAny() || c.iffProvenance {
			continue
		}
		if err := evalProvenance(ctx, tx, &c.provenance, active, complete, branchMasks); err != nil {
			return err
		}
	}

	for _, row := range active {
		masks[row.id] |= branchMasks[row.id]
	}
	return nil
}

// filterPageRowsBySQL returns the subset of rows satisfying all SQL clauses.
func filterPageRowsBySQL(ctx context.Context, tx *sqlx.Tx, rows []provenancePageRow, clauses []string, clauseArgs []any) ([]provenancePageRow, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}
	inArgs := make([]any, 0, 1+len(clauseArgs))
	inArgs = append(inArgs, ids)
	inArgs = append(inArgs, clauseArgs...)
	sqlStr := "SELECT request.id FROM request WHERE request.id IN (?) AND " + strings.Join(clauses, " AND ")
	query, args, err := sqlx.In(sqlStr, inArgs...)
	if err != nil {
		return nil, err
	}
	var matched []uuid.UUID
	if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, nil
	}
	keep := make(map[uuid.UUID]struct{}, len(matched))
	for _, id := range matched {
		keep[id] = struct{}{}
	}
	out := make([]provenancePageRow, 0, len(matched))
	for _, row := range rows {
		if _, ok := keep[row.id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// textContainsFold reports whether haystack contains needle ignoring case.
// Uses the zero-allocation ASCII fast path whenever both strings are ASCII.
func textContainsFold(haystack, needle string) bool {
	if haystack == "" {
		return false
	}
	foldedHay, asciiHay := foldASCII(haystack)
	foldedNeedle, asciiNeedle := foldASCII(needle)
	if strings.Contains(foldedHay, foldedNeedle) {
		return true
	}
	if asciiHay && asciiNeedle {
		return false
	}
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

func matchTextOrRegexProbes(text string, probes []textOrRegexProbe) bool {
	if text == "" {
		return false
	}
	for _, probe := range probes {
		if probe.isRegex {
			re, err := cachedQueryPattern(probe.value)
			if err == nil && re.matchString(text) {
				return true
			}
			continue
		}
		if textContainsFold(text, probe.value) {
			return true
		}
	}
	return false
}

func matchNoteProbes(hasNote bool, noteText string, probes []noteProbe) bool {
	if !hasNote {
		return false
	}
	for _, probe := range probes {
		switch probe.kind {
		case noteProbePresence:
			return true
		case noteProbeText:
			if textContainsFold(noteText, probe.value) {
				return true
			}
		case noteProbeRegex:
			if noteText == "" {
				continue
			}
			re, err := cachedQueryPattern(probe.value)
			if err == nil && re.matchString(noteText) {
				return true
			}
		}
	}
	return false
}

func lookupMetadataPath(meta map[string]any, path []string) (any, bool) {
	var cur any = meta
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok || m == nil {
			return nil, false
		}
		val, exists := m[key]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func evalMetadataKeyProbes(probes []metadataProbe, rows []provenancePageRow, masks map[uuid.UUID]matchSource) {
	for _, row := range rows {
		if masks[row.id]&matchSourceMetadata != 0 {
			continue
		}
		for _, probe := range probes {
			if probe.kind == metadataProbeText {
				continue
			}
			val, exists := lookupMetadataPath(row.metadata, probe.path)
			if !exists {
				continue
			}
			matched := false
			switch probe.kind {
			case metadataProbePresent:
				matched = true
			case metadataProbeEquals:
				switch probe.eqKind {
				case metaValString:
					s, ok := val.(string)
					matched = ok && s == probe.strVal
				case metaValNumber:
					f, ok := val.(float64)
					matched = ok && f == probe.numVal
				case metaValBool:
					b, ok := val.(bool)
					matched = ok && b == probe.boolVal
				case metaValNull:
					matched = val == nil
				}
			case metadataProbeRegex:
				if s, ok := val.(string); ok {
					re, err := cachedQueryPattern(probe.value)
					matched = err == nil && re.matchString(s)
				}
			}
			if matched {
				masks[row.id] |= matchSourceMetadata
				break
			}
		}
	}
}

func hasMetadataTextProbe(probes []metadataProbe) bool {
	for _, probe := range probes {
		if probe.kind == metadataProbeText {
			return true
		}
	}
	return false
}

func matchMetadataTextProbes(text string, probes []metadataProbe) bool {
	if text == "" {
		return false
	}
	for _, probe := range probes {
		if probe.kind == metadataProbeText && textContainsFold(text, probe.value) {
			return true
		}
	}
	return false
}

// simpleHTTPPhrases returns the FTS5 quoted phrases for probes when every probe
// is a non-regex, non-repeating term of at least minTextTermLength runes.
func simpleHTTPPhrases(probes []textOrRegexProbe) ([]string, bool) {
	if len(probes) == 0 {
		return nil, false
	}
	phrases := make([]string, 0, len(probes))
	for _, probe := range probes {
		if probe.isRegex || utf8.RuneCountInString(probe.value) < minTextTermLength || repeatsTrigram(probe.value) {
			return nil, false
		}
		phrases = append(phrases, `"`+strings.ReplaceAll(probe.value, `"`, `""`)+`"`)
	}
	return phrases, true
}

func simpleMetadataTextPhrases(probes []metadataProbe) ([]string, bool) {
	var phrases []string
	for _, probe := range probes {
		if probe.kind != metadataProbeText {
			continue
		}
		if utf8.RuneCountInString(probe.value) < minTextTermLength || repeatsTrigram(probe.value) {
			return nil, false
		}
		phrases = append(phrases, `"`+strings.ReplaceAll(probe.value, `"`, `""`)+`"`)
	}
	return phrases, len(phrases) > 0
}

// provenanceKeySpanMaxWidth is the maximum traffic_index_key.id span for which
// a range-bounded FTS5 scan is always fast regardless of term frequency.
const provenanceKeySpanMaxWidth = 5000

// provenanceRareSampleMax is the highest candidate count in the newest
// textPlanSamplePairs (1,000) pairs for which an index-wide FTS5 scan over a
// scattered page is still considered rare (<= 0.5% density).
const provenanceRareSampleMax = 5

// ftsProbeIsRare reports whether match matches at most provenanceRareSampleMax
// of the newest textPlanSamplePairs rows in table.
func ftsProbeIsRare(ctx context.Context, tx *sqlx.Tx, table, match string) (bool, error) {
	var sampleFrom int64
	err := tx.GetContext(ctx, &sampleFrom, `SELECT id FROM traffic_index_key ORDER BY id DESC LIMIT 1 OFFSET ?`, textPlanSamplePairs-1)
	if errors.Is(err, sql.ErrNoRows) {
		// Fewer than textPlanSamplePairs rows in the whole project: any FTS5
		// scan is tiny.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var candidates int64
	if err := tx.GetContext(ctx, &candidates, `SELECT count(*) FROM `+table+` WHERE `+table+` MATCH ? AND rowid >= ?`, match, sampleFrom); err != nil {
		return false, err
	}
	return candidates <= provenanceRareSampleMax, nil
}

func evalHTTPNoteMetadataProbes(ctx context.Context, tx *sqlx.Tx, p *matchProvenance, rows []provenancePageRow, complete map[domain.JobName]bool, masks map[uuid.UUID]matchSource) error {
	needReqHead := len(p.httpProbes[0]) > 0 && p.guaranteed&matchSourceRequestHead == 0
	needReqBody := len(p.httpProbes[1]) > 0 && p.guaranteed&matchSourceRequestBody == 0
	needRespHead := len(p.httpProbes[2]) > 0 && p.guaranteed&matchSourceResponseHead == 0
	needRespBody := len(p.httpProbes[3]) > 0 && p.guaranteed&matchSourceResponseBody == 0
	needNote := len(p.noteProbes) > 0 && p.guaranteed&matchSourceNote == 0
	needMetaText := hasMetadataTextProbe(p.metadataProbes) && p.guaranteed&matchSourceMetadata == 0

	if !needReqHead && !needReqBody && !needRespHead && !needRespBody && !needNote && !needMetaText {
		return nil
	}

	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}

	// Fast FTS5 column-direct path: when traffic_index / traffic_annotation_index
	// is complete and every page row is indexed, resolve simple non-repeating
	// text probes via one range-bounded FTS5 query per active column instead of
	// reading up to 200 multi-megabyte request_raw/response_raw blobs from disk.
	wantAnyHTTP := needReqHead || needReqBody || needRespHead || needRespBody
	if (wantAnyHTTP && complete[domain.JobTrafficIndex]) || (needMetaText && complete[domain.JobAnnotationIndex]) {
		spanQuery, spanArgs, err := sqlx.In(`SELECT min(k.id) AS min_id, max(k.id) AS max_id,
			count(td.id) AS traffic_cnt, count(ad.id) AS annot_cnt
			FROM traffic_index_key k
			LEFT JOIN traffic_index_docsize td ON td.id = k.id
			LEFT JOIN traffic_annotation_index_docsize ad ON ad.id = k.id
			WHERE k.request_id IN (?)`, ids)
		if err != nil {
			return fmt.Errorf("building traffic_index_key provenance span query: %w", err)
		}
		var span struct {
			MinID      sql.NullInt64 `db:"min_id"`
			MaxID      sql.NullInt64 `db:"max_id"`
			TrafficCnt int           `db:"traffic_cnt"`
			AnnotCnt   int           `db:"annot_cnt"`
		}
		if err := tx.GetContext(ctx, &span, tx.Rebind(spanQuery), spanArgs...); err != nil {
			return fmt.Errorf("reading traffic_index_key span for provenance: %w", err)
		}

		contiguous := span.MinID.Valid && span.MaxID.Int64-span.MinID.Int64 <= provenanceKeySpanMaxWidth

		if wantAnyHTTP && complete[domain.JobTrafficIndex] && span.MinID.Valid && span.TrafficCnt == len(rows) {
			needFlags := [4]*bool{&needReqHead, &needReqBody, &needRespHead, &needRespBody}
			var colPhrases [4][]string
			allSimple := true
			var combined []string
			for i, flag := range needFlags {
				if !*flag {
					continue
				}
				phrases, ok := simpleHTTPPhrases(p.httpProbes[i])
				if !ok {
					allSimple = false
					break
				}
				colPhrases[i] = phrases
				combined = append(combined, phrases...)
			}
			canUseHTTPFTS := allSimple && len(combined) > 0
			if canUseHTTPFTS && !contiguous {
				rare, err := ftsProbeIsRare(ctx, tx, "traffic_index", bodyColumns+" : ("+strings.Join(combined, " OR ")+")")
				if err != nil {
					return fmt.Errorf("sampling traffic_index for provenance: %w", err)
				}
				canUseHTTPFTS = rare
			}
			if canUseHTTPFTS {
				for i, info := range httpProbeColumns {
					if !*needFlags[i] {
						continue
					}
					matchExpr := string(info.col) + " : (" + strings.Join(colPhrases[i], " OR ") + ")"
					query, args, err := sqlx.In(`SELECT k.request_id
						FROM traffic_index
						CROSS JOIN traffic_index_key k ON k.id = traffic_index.rowid
						WHERE traffic_index MATCH ?
						  AND traffic_index.rowid BETWEEN ? AND ?
						  AND k.request_id IN (?)`, matchExpr, span.MinID.Int64, span.MaxID.Int64, ids)
					if err != nil {
						return fmt.Errorf("building %s provenance query: %w", info.col, err)
					}
					var matched []uuid.UUID
					if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
						return fmt.Errorf("evaluating %s provenance: %w", info.col, err)
					}
					for _, id := range matched {
						masks[id] |= info.bit
					}
					*needFlags[i] = false
				}
			}
		}

		if needMetaText && complete[domain.JobAnnotationIndex] && span.MinID.Valid && span.AnnotCnt == len(rows) {
			if phrases, ok := simpleMetadataTextPhrases(p.metadataProbes); ok {
				matchExpr := "metadata : (" + strings.Join(phrases, " OR ") + ")"
				canUseAnnotFTS := contiguous
				if !canUseAnnotFTS {
					rare, err := ftsProbeIsRare(ctx, tx, "traffic_annotation_index", matchExpr)
					if err != nil {
						return fmt.Errorf("sampling traffic_annotation_index for provenance: %w", err)
					}
					canUseAnnotFTS = rare
				}
				if canUseAnnotFTS {
					query, args, err := sqlx.In(`SELECT k.request_id
						FROM traffic_annotation_index
						CROSS JOIN traffic_index_key k ON k.id = traffic_annotation_index.rowid
						WHERE traffic_annotation_index MATCH ?
						  AND traffic_annotation_index.rowid BETWEEN ? AND ?
						  AND k.request_id IN (?)`, matchExpr, span.MinID.Int64, span.MaxID.Int64, ids)
					if err != nil {
						return fmt.Errorf("building metadata provenance query: %w", err)
					}
					var matched []uuid.UUID
					if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
						return fmt.Errorf("evaluating metadata provenance: %w", err)
					}
					for _, id := range matched {
						masks[id] |= matchSourceMetadata
					}
					needMetaText = false
				}
			}
		}
	}

	needReqRaw := needReqHead || needReqBody
	needRespRaw := needRespHead || needRespBody
	if !needReqRaw && !needRespRaw && !needNote && !needMetaText {
		return nil
	}

	// Fast sub-path: only note probes are active (no request_raw/response_raw/metadata text).
	if needNote && !needReqRaw && !needRespRaw && !needMetaText {
		query, args, err := sqlx.In(`SELECT request_id, note FROM notes WHERE request_id IN (?)`, ids)
		if err != nil {
			return fmt.Errorf("building note provenance query: %w", err)
		}
		var notes []struct {
			RequestID uuid.UUID      `db:"request_id"`
			Note      sql.NullString `db:"note"`
		}
		if err := tx.SelectContext(ctx, &notes, tx.Rebind(query), args...); err != nil {
			return fmt.Errorf("reading notes for provenance: %w", err)
		}
		for _, n := range notes {
			text, _ := indexableText(n.Note).(string)
			if matchNoteProbes(true, text, p.noteProbes) {
				masks[n.RequestID] |= matchSourceNote
			}
		}
		return nil
	}

	// One batched read from request (plus optional LEFT JOIN notes) fetching
	// only the columns active probes actually require.
	reqRawExpr := "NULL AS request_raw"
	if needReqRaw {
		reqRawExpr = "r.request_raw"
	}
	respRawExpr := "NULL AS response_raw"
	if needRespRaw {
		respRawExpr = "r.response_raw"
	}
	metaExpr := "NULL AS metadata"
	if needMetaText {
		metaExpr = `CASE WHEN json_valid(r.metadata) THEN json_remove(r.metadata, '$."prettified-request"', '$."prettified-response"') ELSE r.metadata END AS metadata`
	}
	noteJoin := ""
	noteExpr := "NULL AS note, 0 AS has_note"
	if needNote {
		noteJoin = " LEFT JOIN notes n ON n.request_id = r.id"
		noteExpr = "n.note, (n.request_id IS NOT NULL) AS has_note"
	}

	sqlStr := "SELECT r.id, " + reqRawExpr + ", " + respRawExpr + ", " + metaExpr + ", " + noteExpr +
		" FROM request r" + noteJoin + " WHERE r.id IN (?)"
	query, args, err := sqlx.In(sqlStr, ids)
	if err != nil {
		return fmt.Errorf("building page provenance query: %w", err)
	}
	var fetched []struct {
		ID          uuid.UUID      `db:"id"`
		RequestRaw  []byte         `db:"request_raw"`
		ResponseRaw []byte         `db:"response_raw"`
		Metadata    sql.NullString `db:"metadata"`
		Note        sql.NullString `db:"note"`
		HasNote     bool           `db:"has_note"`
	}
	if err := tx.SelectContext(ctx, &fetched, tx.Rebind(query), args...); err != nil {
		return fmt.Errorf("reading page rows for provenance: %w", err)
	}

	for _, row := range fetched {
		pair := storedPair{RequestRaw: row.RequestRaw, ResponseRaw: row.ResponseRaw}
		if needReqHead {
			if text, ok := requestHeadColumn.text(pair).(string); ok && matchTextOrRegexProbes(text, p.httpProbes[0]) {
				masks[row.ID] |= matchSourceRequestHead
			}
		}
		if needReqBody {
			if text, ok := requestBodyColumn.text(pair).(string); ok && matchTextOrRegexProbes(text, p.httpProbes[1]) {
				masks[row.ID] |= matchSourceRequestBody
			}
		}
		if needRespHead {
			if text, ok := responseHeadColumn.text(pair).(string); ok && matchTextOrRegexProbes(text, p.httpProbes[2]) {
				masks[row.ID] |= matchSourceResponseHead
			}
		}
		if needRespBody {
			if text, ok := responseBodyColumn.text(pair).(string); ok && matchTextOrRegexProbes(text, p.httpProbes[3]) {
				masks[row.ID] |= matchSourceResponseBody
			}
		}
		if needNote && row.HasNote {
			text, _ := indexableText(row.Note).(string)
			if matchNoteProbes(true, text, p.noteProbes) {
				masks[row.ID] |= matchSourceNote
			}
		}
		if needMetaText && masks[row.ID]&matchSourceMetadata == 0 {
			if text, ok := indexableText(row.Metadata).(string); ok && matchMetadataTextProbes(text, p.metadataProbes) {
				masks[row.ID] |= matchSourceMetadata
			}
		}
	}
	return nil
}

// evalSQLSourceProbes evaluates one source's SQL probes (finding or test_case)
// over the page's ids in one batched query and sets bit on every matching pair.
func evalSQLSourceProbes(ctx context.Context, tx *sqlx.Tx, baseSelect string, probes []sqlProvenanceProbe, ids []uuid.UUID, bit matchSource, masks map[uuid.UUID]matchSource) error {
	clauses := make([]string, len(probes))
	rawArgs := make([]any, 0, 1+len(probes)*2)
	rawArgs = append(rawArgs, ids)
	for i, probe := range probes {
		clauses[i] = "(" + probe.sql + ")"
		rawArgs = append(rawArgs, probe.args...)
	}
	sqlStr := baseSelect + " AND (" + strings.Join(clauses, " OR ") + ")"
	query, args, err := sqlx.In(sqlStr, rawArgs...)
	if err != nil {
		return err
	}
	var matched []uuid.UUID
	if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
		return err
	}
	for _, id := range matched {
		masks[id] |= bit
	}
	return nil
}

func evalMessageProbes(ctx context.Context, tx *sqlx.Tx, p *matchProvenance, ids []uuid.UUID, masks map[uuid.UUID]matchSource) error {
	wantWS := p.guaranteed&matchSourceWebSocketMessage == 0 && len(p.wsMsgProbes) > 0
	wantStream := p.guaranteed&matchSourceStreamMessage == 0 && len(p.streamMsgProbes) > 0
	if !wantWS && !wantStream {
		return nil
	}

	if wantWS && hasMessagePresenceProbe(p.wsMsgProbes) {
		query, args, err := sqlx.In(`SELECT DISTINCT c.request_id FROM websocket_connections c WHERE c.request_id IN (?) AND EXISTS (SELECT 1 FROM websocket_messages m WHERE m.connection_id = c.id)`, ids)
		if err != nil {
			return fmt.Errorf("building websocket_message presence provenance query: %w", err)
		}
		var matched []uuid.UUID
		if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
			return fmt.Errorf("evaluating websocket_message presence provenance: %w", err)
		}
		for _, id := range matched {
			masks[id] |= matchSourceWebSocketMessage
		}
	}

	if wantStream && hasMessagePresenceProbe(p.streamMsgProbes) {
		query, args, err := sqlx.In(`SELECT DISTINCT m.request_id FROM stream_messages m WHERE m.request_id IN (?)`, ids)
		if err != nil {
			return fmt.Errorf("building stream_message presence provenance query: %w", err)
		}
		var matched []uuid.UUID
		if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
			return fmt.Errorf("evaluating stream_message presence provenance: %w", err)
		}
		for _, id := range matched {
			masks[id] |= matchSourceStreamMessage
		}
	}

	wsNeedsContent := wantWS && hasMessageContentProbe(p.wsMsgProbes)
	streamNeedsContent := wantStream && hasMessageContentProbe(p.streamMsgProbes)
	if !wsNeedsContent && !streamNeedsContent {
		return nil
	}

	// Fast covering-index pre-check on idx_message_index_key_request_kind_id:
	// skip FTS5 work entirely for kinds that have no indexed messages on this
	// page, and capture each pair's [min(id), max(id)] span so FTS5 range-scans
	// message_index instead of issuing per-message rowid = k.id point probes.
	keyQuery, keyArgs, err := sqlx.In(`SELECT request_id, kind, min(id) AS min_id, max(id) AS max_id
		FROM message_index_key
		WHERE request_id IN (?)
		GROUP BY request_id, kind`, ids)
	if err != nil {
		return fmt.Errorf("building message_index_key provenance pre-check: %w", err)
	}
	var indexed []struct {
		RequestID uuid.UUID   `db:"request_id"`
		Kind      messageKind `db:"kind"`
		MinID     int64       `db:"min_id"`
		MaxID     int64       `db:"max_id"`
	}
	if err := tx.SelectContext(ctx, &indexed, tx.Rebind(keyQuery), keyArgs...); err != nil {
		return fmt.Errorf("pre-checking message_index_key for provenance: %w", err)
	}
	if len(indexed) == 0 {
		return nil
	}

	var wsCandidates, streamCandidates []messageKeySpan
	for _, row := range indexed {
		span := messageKeySpan{requestID: row.RequestID, minID: row.MinID, maxID: row.MaxID}
		switch row.Kind {
		case messageKindWebSocket:
			if wsNeedsContent && masks[row.RequestID]&matchSourceWebSocketMessage == 0 {
				wsCandidates = append(wsCandidates, span)
			}
		case messageKindStream:
			if streamNeedsContent && masks[row.RequestID]&matchSourceStreamMessage == 0 {
				streamCandidates = append(streamCandidates, span)
			}
		}
	}

	if len(wsCandidates) > 0 {
		if err := evalKindMessageContentProbes(ctx, tx, messageKindWebSocket, p.wsMsgProbes, wsCandidates, masks); err != nil {
			return err
		}
	}
	if len(streamCandidates) > 0 {
		if err := evalKindMessageContentProbes(ctx, tx, messageKindStream, p.streamMsgProbes, streamCandidates, masks); err != nil {
			return err
		}
	}
	return nil
}

// messageKeySpan is the inclusive [minID, maxID] message_index_key.id span of
// one pair's indexed messages of a given kind.
type messageKeySpan struct {
	requestID uuid.UUID
	minID     int64
	maxID     int64
}

// provenancePerPairLimit is the candidate threshold below which message
// provenance issues one range-bounded LIMIT 1 probe per message-bearing pair
// (stopping at the first matching message) rather than one batched range scan
// over all candidate pairs on the page.
const provenancePerPairLimit = 8

func hasMessagePresenceProbe(probes []messageProbe) bool {
	for _, probe := range probes {
		if probe.kind == messageProbePresence {
			return true
		}
	}
	return false
}

func hasMessageContentProbe(probes []messageProbe) bool {
	for _, probe := range probes {
		if probe.kind != messageProbePresence {
			return true
		}
	}
	return false
}

func unmatchedSpans(candidates []messageKeySpan, bit matchSource, masks map[uuid.UUID]matchSource) []messageKeySpan {
	var rem []messageKeySpan
	for _, span := range candidates {
		if masks[span.requestID]&bit == 0 {
			rem = append(rem, span)
		}
	}
	return rem
}

func spanBounds(spans []messageKeySpan) (ids []uuid.UUID, minID, maxID int64) {
	ids = make([]uuid.UUID, len(spans))
	minID, maxID = spans[0].minID, spans[0].maxID
	for i, s := range spans {
		ids[i] = s.requestID
		if s.minID < minID {
			minID = s.minID
		}
		if s.maxID > maxID {
			maxID = s.maxID
		}
	}
	return ids, minID, maxID
}

// runMessageProvenanceQuery evaluates one message_index provenance query over
// the unmatched candidate spans, using per-pair LIMIT 1 probes when few pairs
// carry messages (stopping at the first hit on high-volume connections) and
// one batched range-bounded IN query otherwise.
func runMessageProvenanceQuery(
	ctx context.Context,
	tx *sqlx.Tx,
	kind messageKind,
	bit matchSource,
	label string,
	joinClause string,
	extraWhere string,
	matchExpr string,
	extraArgs []any,
	candidates []messageKeySpan,
	masks map[uuid.UUID]matchSource,
) error {
	rem := unmatchedSpans(candidates, bit, masks)
	if len(rem) == 0 {
		return nil
	}
	andExtra := ""
	if extraWhere != "" {
		andExtra = " AND " + extraWhere
	}
	if len(rem) <= provenancePerPairLimit {
		singleSQL := `SELECT 1
			FROM message_index
			CROSS JOIN message_index_key k ON k.id = message_index.rowid` + joinClause + `
			WHERE message_index MATCH ?
			  AND message_index.rowid BETWEEN ? AND ?
			  AND k.request_id = ? AND k.kind = ?` + andExtra + `
			LIMIT 1`
		args := make([]any, 0, 5+len(extraArgs))
		for _, span := range rem {
			args = append(args[:0], matchExpr, span.minID, span.maxID, span.requestID, kind)
			args = append(args, extraArgs...)
			var hit int
			err := tx.GetContext(ctx, &hit, singleSQL, args...)
			if err == nil {
				masks[span.requestID] |= bit
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("evaluating %s: %w", label, err)
			}
		}
		return nil
	}

	remIDs, minID, maxID := spanBounds(rem)
	sqlStr := `SELECT DISTINCT k.request_id
		FROM message_index
		CROSS JOIN message_index_key k ON k.id = message_index.rowid` + joinClause + `
		WHERE message_index MATCH ?
		  AND message_index.rowid BETWEEN ? AND ?
		  AND k.request_id IN (?) AND k.kind = ?` + andExtra
	inArgs := make([]any, 0, 5+len(extraArgs))
	inArgs = append(inArgs, matchExpr, minID, maxID, remIDs, kind)
	inArgs = append(inArgs, extraArgs...)
	query, args, err := sqlx.In(sqlStr, inArgs...)
	if err != nil {
		return fmt.Errorf("building %s query: %w", label, err)
	}
	var matched []uuid.UUID
	if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
		return fmt.Errorf("evaluating %s: %w", label, err)
	}
	for _, id := range matched {
		masks[id] |= bit
	}
	return nil
}

func evalKindMessageContentProbes(ctx context.Context, tx *sqlx.Tx, kind messageKind, probes []messageProbe, candidates []messageKeySpan, masks map[uuid.UUID]matchSource) error {
	desc, ok := kind.descriptor()
	if !ok {
		return nil
	}
	// Batch all non-repeating text probes into a single FTS5 OR match expression.
	var simplePhrases []string
	var repeatTerms []string
	var regexProbes []messageProbe
	for _, probe := range probes {
		switch probe.kind {
		case messageProbeText:
			if repeatsTrigram(probe.value) {
				repeatTerms = append(repeatTerms, probe.value)
			} else {
				simplePhrases = append(simplePhrases, `"`+strings.ReplaceAll(probe.value, `"`, `""`)+`"`)
			}
		case messageProbeRegex:
			regexProbes = append(regexProbes, probe)
		}
	}

	if len(simplePhrases) > 0 {
		matchExpr := strings.Join(simplePhrases, " OR ")
		if err := runMessageProvenanceQuery(
			ctx, tx, kind, desc.source,
			fmt.Sprintf("%s message provenance", kind),
			"", "", matchExpr, nil, candidates, masks,
		); err != nil {
			return err
		}
	}

	for _, term := range repeatTerms {
		phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
		ftsCandidates := "(" + strings.Join(uniqueTrigramPhrases(termTrigrams(term)), " AND ") + ")"
		if err := runMessageProvenanceQuery(
			ctx, tx, kind, desc.source,
			fmt.Sprintf("repeated-trigram %s message provenance", kind),
			desc.joinClause, desc.textCheckClause(), ftsCandidates, []any{term, phrase}, candidates, masks,
		); err != nil {
			return err
		}
	}

	for _, probe := range regexProbes {
		if err := runMessageProvenanceQuery(
			ctx, tx, kind, desc.source,
			fmt.Sprintf("regex %s message provenance", kind),
			desc.joinClause, desc.regexCheckClause(), probe.trigramMatch, []any{probe.value}, candidates, masks,
		); err != nil {
			return err
		}
	}

	return nil
}
