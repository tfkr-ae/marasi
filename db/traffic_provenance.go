package db

import (
	"context"
	"database/sql"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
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

// httpBodySource maps a bodyIndexColumn to its canonical matchSource bit and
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
}

// hasAny reports whether the query contains any positive provenance probe.
func (p *matchProvenance) hasAny() bool {
	if p == nil {
		return false
	}
	if p.guaranteed != 0 {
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

// needsDynamicEval reports whether any dynamic probe targets a source that is
// not already guaranteed to match every returned row.
func (p *matchProvenance) needsDynamicEval() bool {
	if p == nil {
		return false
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
	for i := range t.provenance.httpProbes {
		t.provenance.httpProbes[i] = append(t.provenance.httpProbes[i], textOrRegexProbe{value: term})
	}
	t.provenance.noteProbes = append(t.provenance.noteProbes, noteProbe{kind: noteProbeText, value: term})
	t.provenance.metadataProbes = append(t.provenance.metadataProbes, metadataProbe{kind: metadataProbeText, value: term})
	t.provenance.findingProbes = append(t.provenance.findingProbes, sqlProvenanceProbe{
		sql:  findingTextWhereSQL,
		args: []any{term, term, term, term},
	})
	t.provenance.testCaseProbes = append(t.provenance.testCaseProbes, sqlProvenanceProbe{
		sql:  testCaseTextWhereSQL,
		args: []any{term, term, term, term, term},
	})
	t.provenance.wsMsgProbes = append(t.provenance.wsMsgProbes, messageProbe{kind: messageProbeText, value: term})
	t.provenance.streamMsgProbes = append(t.provenance.streamMsgProbes, messageProbe{kind: messageProbeText, value: term})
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
		t.provenance.guaranteed |= bit
		return
	}
	t.provenance.httpProbes[idx] = append(t.provenance.httpProbes[idx], textOrRegexProbe{isRegex: isRegex, value: value})
}

func (t *queryTranslator) recordNoteProbe(kind noteProbeKind, value string) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.provenance.guaranteed |= matchSourceNote
		return
	}
	t.provenance.noteProbes = append(t.provenance.noteProbes, noteProbe{kind: kind, value: value})
}

func (t *queryTranslator) recordMetadataProbe(probe metadataProbe) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.provenance.guaranteed |= matchSourceMetadata
		return
	}
	t.provenance.metadataProbes = append(t.provenance.metadataProbes, probe)
}

func (t *queryTranslator) recordFindingProbe(whereSQL string, args []any) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.provenance.guaranteed |= matchSourceFinding
		return
	}
	t.provenance.findingProbes = append(t.provenance.findingProbes, sqlProvenanceProbe{
		sql:  whereSQL,
		args: slices.Clone(args),
	})
}

func (t *queryTranslator) recordTestCaseProbe(whereSQL string, args []any) {
	if t.negated {
		return
	}
	if t.mustMatch {
		t.provenance.guaranteed |= matchSourceTestCase
		return
	}
	t.provenance.testCaseProbes = append(t.provenance.testCaseProbes, sqlProvenanceProbe{
		sql:  whereSQL,
		args: slices.Clone(args),
	})
}

func (t *queryTranslator) recordMessageProbe(kind string, probe messageProbe) {
	if t.negated {
		return
	}
	switch kind {
	case messageKindWebSocket:
		if t.mustMatch {
			t.provenance.guaranteed |= matchSourceWebSocketMessage
			return
		}
		t.provenance.wsMsgProbes = append(t.provenance.wsMsgProbes, probe)
	case messageKindStream:
		if t.mustMatch {
			t.provenance.guaranteed |= matchSourceStreamMessage
			return
		}
		t.provenance.streamMsgProbes = append(t.provenance.streamMsgProbes, probe)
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
func computeMatchedIn(ctx context.Context, tx *sqlx.Tx, p *matchProvenance, rows []provenancePageRow) (map[uuid.UUID][]string, error) {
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
	for _, row := range rows {
		masks[row.id] = p.guaranteed
	}

	// Evaluate metadata.<key> probes directly against already-loaded summary
	// metadata (zero database queries).
	if p.guaranteed&matchSourceMetadata == 0 && len(p.metadataProbes) > 0 {
		evalMetadataKeyProbes(p.metadataProbes, rows, masks)
	}

	// Evaluate HTTP head/body, note, and raw metadata text probes in one
	// batched page query, reading only the columns active probes need.
	if err := evalHTTPNoteMetadataProbes(ctx, tx, p, rows, masks); err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}

	if p.guaranteed&matchSourceFinding == 0 && len(p.findingProbes) > 0 {
		if err := evalSQLSourceProbes(ctx, tx,
			`SELECT DISTINCT fr.request_id FROM finding_requests fr JOIN findings f ON f.id = fr.finding_id WHERE fr.request_id IN (?)`,
			p.findingProbes, ids, matchSourceFinding, masks); err != nil {
			return nil, fmt.Errorf("evaluating finding provenance: %w", err)
		}
	}

	if p.guaranteed&matchSourceTestCase == 0 && len(p.testCaseProbes) > 0 {
		if err := evalSQLSourceProbes(ctx, tx,
			`SELECT DISTINCT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE tcr.request_id IN (?)`,
			p.testCaseProbes, ids, matchSourceTestCase, masks); err != nil {
			return nil, fmt.Errorf("evaluating test_case provenance: %w", err)
		}
	}

	if err := evalMessageProbes(ctx, tx, p, ids, masks); err != nil {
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

func evalHTTPNoteMetadataProbes(ctx context.Context, tx *sqlx.Tx, p *matchProvenance, rows []provenancePageRow, masks map[uuid.UUID]matchSource) error {
	needReqHead := len(p.httpProbes[0]) > 0 && p.guaranteed&matchSourceRequestHead == 0
	needReqBody := len(p.httpProbes[1]) > 0 && p.guaranteed&matchSourceRequestBody == 0
	needRespHead := len(p.httpProbes[2]) > 0 && p.guaranteed&matchSourceResponseHead == 0
	needRespBody := len(p.httpProbes[3]) > 0 && p.guaranteed&matchSourceResponseBody == 0
	needReqRaw := needReqHead || needReqBody
	needRespRaw := needRespHead || needRespBody
	needNote := len(p.noteProbes) > 0 && p.guaranteed&matchSourceNote == 0
	needMetaText := hasMetadataTextProbe(p.metadataProbes) && p.guaranteed&matchSourceMetadata == 0

	if !needReqRaw && !needRespRaw && !needNote && !needMetaText {
		return nil
	}

	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.id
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
	// skip FTS5 work entirely for kinds that have no indexed messages on this page.
	keyQuery, keyArgs, err := sqlx.In(`SELECT DISTINCT request_id, kind FROM message_index_key WHERE request_id IN (?)`, ids)
	if err != nil {
		return fmt.Errorf("building message_index_key provenance pre-check: %w", err)
	}
	var indexed []struct {
		RequestID uuid.UUID `db:"request_id"`
		Kind      string    `db:"kind"`
	}
	if err := tx.SelectContext(ctx, &indexed, tx.Rebind(keyQuery), keyArgs...); err != nil {
		return fmt.Errorf("pre-checking message_index_key for provenance: %w", err)
	}
	if len(indexed) == 0 {
		return nil
	}

	var wsCandidates, streamCandidates []uuid.UUID
	for _, row := range indexed {
		switch row.Kind {
		case messageKindWebSocket:
			if wsNeedsContent && masks[row.RequestID]&matchSourceWebSocketMessage == 0 {
				wsCandidates = append(wsCandidates, row.RequestID)
			}
		case messageKindStream:
			if streamNeedsContent && masks[row.RequestID]&matchSourceStreamMessage == 0 {
				streamCandidates = append(streamCandidates, row.RequestID)
			}
		}
	}

	if len(wsCandidates) > 0 {
		if err := evalKindMessageContentProbes(ctx, tx, messageKindWebSocket, matchSourceWebSocketMessage, p.wsMsgProbes, wsCandidates, masks); err != nil {
			return err
		}
	}
	if len(streamCandidates) > 0 {
		if err := evalKindMessageContentProbes(ctx, tx, messageKindStream, matchSourceStreamMessage, p.streamMsgProbes, streamCandidates, masks); err != nil {
			return err
		}
	}
	return nil
}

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

func unmatchedIDs(candidates []uuid.UUID, bit matchSource, masks map[uuid.UUID]matchSource) []uuid.UUID {
	var rem []uuid.UUID
	for _, id := range candidates {
		if masks[id]&bit == 0 {
			rem = append(rem, id)
		}
	}
	return rem
}

func evalKindMessageContentProbes(ctx context.Context, tx *sqlx.Tx, kind string, bit matchSource, probes []messageProbe, candidates []uuid.UUID, masks map[uuid.UUID]matchSource) error {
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
		rem := unmatchedIDs(candidates, bit, masks)
		if len(rem) > 0 {
			matchExpr := strings.Join(simplePhrases, " OR ")
			query, args, err := sqlx.In(`SELECT DISTINCT k.request_id
				FROM message_index_key k
				CROSS JOIN message_index ON message_index.rowid = k.id
				WHERE k.request_id IN (?) AND k.kind = ? AND message_index MATCH ?`, rem, kind, matchExpr)
			if err != nil {
				return fmt.Errorf("building %s message provenance query: %w", kind, err)
			}
			var matched []uuid.UUID
			if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
				return fmt.Errorf("evaluating %s message provenance: %w", kind, err)
			}
			for _, id := range matched {
				masks[id] |= bit
			}
		}
	}

	for _, term := range repeatTerms {
		rem := unmatchedIDs(candidates, bit, masks)
		if len(rem) == 0 {
			return nil
		}
		phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
		ftsCandidates := "(" + strings.Join(uniqueTrigramPhrases(termTrigrams(term)), " AND ") + ")"
		var sqlStr string
		switch kind {
		case messageKindWebSocket:
			sqlStr = `SELECT DISTINCT k.request_id
				FROM message_index_key k
				CROSS JOIN message_index ON message_index.rowid = k.id
				JOIN websocket_messages m ON m.id = k.message_id
				WHERE k.request_id IN (?) AND k.kind = ? AND message_index MATCH ?
				  AND CASE ` + wsMessageTextCheckFunction + `(m.payload, m.metadata, '', ?)
				      WHEN 1 THEN 1 WHEN 0 THEN 0
				      ELSE EXISTS (SELECT 1 FROM message_index WHERE message_index MATCH ? AND message_index.rowid = k.id) END`
		case messageKindStream:
			sqlStr = `SELECT DISTINCT k.request_id
				FROM message_index_key k
				CROSS JOIN message_index ON message_index.rowid = k.id
				JOIN stream_messages m ON m.id = k.message_id
				JOIN request r ON r.id = k.request_id
				WHERE k.request_id IN (?) AND k.kind = ? AND message_index MATCH ?
				  AND CASE ` + streamMessageTextCheckFunction + `(m.payload, m.compressed, m.direction, m.metadata, r.request_raw, r.response_raw, r.content_type, '', ?)
				      WHEN 1 THEN 1 WHEN 0 THEN 0
				      ELSE EXISTS (SELECT 1 FROM message_index WHERE message_index MATCH ? AND message_index.rowid = k.id) END`
		}
		query, args, err := sqlx.In(sqlStr, rem, kind, ftsCandidates, term, phrase)
		if err != nil {
			return fmt.Errorf("building repeated-trigram %s message provenance query: %w", kind, err)
		}
		var matched []uuid.UUID
		if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
			return fmt.Errorf("evaluating repeated-trigram %s message provenance: %w", kind, err)
		}
		for _, id := range matched {
			masks[id] |= bit
		}
	}

	for _, probe := range regexProbes {
		rem := unmatchedIDs(candidates, bit, masks)
		if len(rem) == 0 {
			return nil
		}
		var sqlStr string
		switch kind {
		case messageKindWebSocket:
			sqlStr = `SELECT DISTINCT k.request_id
				FROM message_index_key k
				CROSS JOIN message_index ON message_index.rowid = k.id
				JOIN websocket_messages m ON m.id = k.message_id
				WHERE k.request_id IN (?) AND k.kind = ? AND message_index MATCH ?
				  AND ` + wsMessageRegexCheckFunction + `(m.payload, m.metadata, '', ?)`
		case messageKindStream:
			sqlStr = `SELECT DISTINCT k.request_id
				FROM message_index_key k
				CROSS JOIN message_index ON message_index.rowid = k.id
				JOIN stream_messages m ON m.id = k.message_id
				JOIN request r ON r.id = k.request_id
				WHERE k.request_id IN (?) AND k.kind = ? AND message_index MATCH ?
				  AND ` + streamMessageRegexCheckFunction + `(m.payload, m.compressed, m.direction, m.metadata, r.request_raw, r.response_raw, r.content_type, '', ?)`
		}
		query, args, err := sqlx.In(sqlStr, rem, kind, probe.trigramMatch, probe.value)
		if err != nil {
			return fmt.Errorf("building regex %s message provenance query: %w", kind, err)
		}
		var matched []uuid.UUID
		if err := tx.SelectContext(ctx, &matched, tx.Rebind(query), args...); err != nil {
			return fmt.Errorf("evaluating regex %s message provenance: %w", kind, err)
		}
		for _, id := range matched {
			masks[id] |= bit
		}
	}

	return nil
}
