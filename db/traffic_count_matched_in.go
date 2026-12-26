package db

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"go.einride.tech/aip/filtering"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

// A traffic count's matched_in groups count, over every matching pair, the
// pairs a page's matched_in would name a source of the group for
// (docs/adr/2026-12-04-traffic-counts-count-matched-in-groups.md). The page
// computes matched_in in Go for its 200 rows; a count cannot read every
// match that way, so each group becomes one SQL condition that holds for a
// pair exactly when the pair's matched_in meets the group, and the count
// reads it the way it reads the query.

// parseMatchedInGroups turns the requested groups into source masks, in
// request order. A group names its sources in any order and may repeat one.
func parseMatchedInGroups(groups [][]string) ([]matchSource, error) {
	if len(groups) > domain.MaxMatchedInGroups {
		return nil, fmt.Errorf("%w: %d groups; ask for at most %d", domain.ErrInvalidMatchedIn, len(groups), domain.MaxMatchedInGroups)
	}
	masks := make([]matchSource, len(groups))
	for i, group := range groups {
		if len(group) == 0 {
			return nil, fmt.Errorf("%w: group %d is empty; name sources from %s", domain.ErrInvalidMatchedIn, i+1, strings.Join(domain.MatchSources, ", "))
		}
		for _, name := range group {
			if name == "" {
				return nil, fmt.Errorf("%w: group %d has an empty source; join sources with single commas", domain.ErrInvalidMatchedIn, i+1)
			}
			bit, ok := matchSourceNamed(name)
			if !ok {
				return nil, fmt.Errorf("%w: unknown source %q; use %s", domain.ErrInvalidMatchedIn, name, strings.Join(domain.MatchSources, ", "))
			}
			masks[i] |= bit
		}
	}
	return masks, nil
}

// matchSourceNamed returns the source bit called name.
func matchSourceNamed(name string) (matchSource, bool) {
	for _, entry := range matchSourceNames {
		if entry.name == name {
			return entry.bit, true
		}
	}
	return 0, false
}

// provCond is an SQL condition on request, or a constant.
type provCond struct {
	sql  string
	args []any
	// always and never mark the constants TRUE and FALSE; sql is empty.
	always, never bool
}

var (
	condAlways = provCond{always: true}
	condNever  = provCond{never: true}
)

// condOr joins conds with OR, folding constants.
func condOr(conds ...provCond) provCond {
	var parts []string
	var args []any
	for _, c := range conds {
		switch {
		case c.always:
			return condAlways
		case c.never:
			continue
		}
		parts = append(parts, "("+c.sql+")")
		args = append(args, c.args...)
	}
	if len(parts) == 0 {
		return condNever
	}
	return provCond{sql: strings.Join(parts, " OR "), args: args}
}

// condAnd joins conds with AND, folding constants.
func condAnd(conds ...provCond) provCond {
	var parts []string
	var args []any
	for _, c := range conds {
		switch {
		case c.never:
			return condNever
		case c.always:
			continue
		}
		parts = append(parts, "("+c.sql+")")
		args = append(args, c.args...)
	}
	if len(parts) == 0 {
		return condAlways
	}
	return provCond{sql: strings.Join(parts, " AND "), args: args}
}

// matchedInTranslator builds, for one group, the condition under which a
// pair that matches the query has a matched_in source in the group. It
// mirrors how queryTranslator records provenance:
//
//   - a leaf under an even number of NOTs contributes its sources when it
//     holds; one under an odd number contributes nothing;
//   - an arg of a negated AND contributes only when the arg does not hold;
//   - an AND or NOT arm of a positive OR contributes only when the whole
//     arm holds;
//   - bare text contributes each source it is found in.
//
// Leaves are translated by queryTranslator itself, so each leaf's SQL is
// the SQL the query uses.
type matchedInTranslator struct {
	t     *queryTranslator
	group matchSource
}

// full translates e as the query does, with no provenance recorded.
func (m *matchedInTranslator) full(e *expr.Expr, negated bool) (provCond, matchSource, error) {
	t := m.t
	var probes matchProvenance
	prevProv, prevNegated := t.prov, t.negated
	t.prov, t.negated, t.topLevel = &probes, negated, false
	start := len(t.args)
	sql, err := t.condition(e)
	t.prov, t.negated = prevProv, prevNegated
	args := slices.Clone(t.args[start:])
	t.args = t.args[:start]
	if err != nil {
		return provCond{}, 0, err
	}
	return provCond{sql: sql, args: args}, probes.sources(), nil
}

// sources returns the sources p has a probe for. It is meant for the
// probes of one leaf, which records no branches and guarantees nothing.
func (p *matchProvenance) sources() matchSource {
	var m matchSource
	for i, info := range httpProbeColumns {
		if len(p.httpProbes[i]) > 0 {
			m |= info.bit
		}
	}
	for _, s := range []struct {
		probes int
		bit    matchSource
	}{
		{len(p.noteProbes), matchSourceNote},
		{len(p.metadataProbes), matchSourceMetadata},
		{len(p.findingProbes), matchSourceFinding},
		{len(p.testCaseProbes), matchSourceTestCase},
		{len(p.wsMsgProbes), matchSourceWebSocketMessage},
		{len(p.streamMsgProbes), matchSourceStreamMessage},
	} {
		if s.probes > 0 {
			m |= s.bit
		}
	}
	return m | p.guaranteed
}

// isJunction reports whether e is an AND, OR or NOT, which the walk
// descends into; anything else is a leaf.
func isJunction(e *expr.Expr) bool {
	switch e.GetCallExpr().GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd, filtering.FunctionOr, filtering.FunctionNot:
		return true
	}
	return false
}

// leaf is the contribution of a leaf: the leaf's own condition when one of
// its sources is in the group, each source's search for bare text, or
// never. whole reports that the condition is exactly the leaf's.
func (m *matchedInTranslator) leaf(e *expr.Expr, negated bool) (cond provCond, whole bool, err error) {
	if negated {
		return condNever, false, nil
	}
	if e.GetCallExpr() == nil {
		return m.bareText(e)
	}
	sql, sources, err := m.full(e, false)
	if err != nil || sources&m.group == 0 {
		return condNever, false, err
	}
	return sql, true, nil
}

// bareText is the contribution of a bare text term: a search of the
// group's sources alone.
func (m *matchedInTranslator) bareText(e *expr.Expr) (provCond, bool, error) {
	if m.group == allMatchSources {
		sql, _, err := m.full(e, false)
		return sql, true, err
	}
	t := m.t
	term, _ := t.textTerm(e)
	phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	start := len(t.args)
	var searches []string

	var columns []string
	for _, info := range httpProbeColumns {
		if m.group&info.bit != 0 {
			columns = append(columns, string(info.col))
		}
	}
	switch {
	case len(columns) == 1:
		searches = append(searches, t.bodySearch(columns[0], columns[0], term, phrase))
	case len(columns) > 1 && !repeatsTrigram(term):
		// The column is used only for a term that repeats a trigram.
		searches = append(searches, t.bodySearch("{"+strings.Join(columns, " ")+"}", "", term, phrase))
	default:
		// A term that repeats a trigram is checked against the text of the
		// column it searches, so each column is searched alone.
		for _, column := range columns {
			searches = append(searches, t.bodySearch(column, column, term, phrase))
		}
	}

	var annotations []string
	if m.group&matchSourceNote != 0 {
		annotations = append(annotations, "note")
	}
	if m.group&matchSourceMetadata != 0 {
		annotations = append(annotations, "metadata")
	}
	switch len(annotations) {
	case 1:
		searches = append(searches, t.indexSearch("traffic_annotation_index", annotations[0]+" : "+phrase))
	case 2:
		searches = append(searches, t.indexSearch("traffic_annotation_index", phrase))
	}

	switch ws, stream := m.group&matchSourceWebSocketMessage != 0, m.group&matchSourceStreamMessage != 0; {
	case ws && stream:
		searches = append(searches, t.messageSearch("", term, phrase))
	case ws:
		searches = append(searches, t.messageSearch(messageKindWebSocket, term, phrase))
	case stream:
		searches = append(searches, t.messageSearch(messageKindStream, term, phrase))
	}
	if m.group&matchSourceFinding != 0 {
		searches = append(searches, t.findingTextSearch(term))
	}
	if m.group&matchSourceTestCase != 0 {
		searches = append(searches, t.testCaseTextSearch(term))
	}

	args := slices.Clone(t.args[start:])
	t.args = t.args[:start]
	// One IN over the union, as the query's own bare text does.
	return provCond{sql: "request.id IN (" + strings.Join(searches, " UNION ") + ")", args: args}, false, nil
}

// allMatchSources is every source bit.
const allMatchSources = matchSourceFinding | matchSourceMetadata | matchSourceNote |
	matchSourceRequestBody | matchSourceRequestHead | matchSourceResponseBody |
	matchSourceResponseHead | matchSourceStreamMessage | matchSourceTestCase |
	matchSourceWebSocketMessage

// contribution is the condition under which e, under negated, adds a
// source in the group to a pair's matched_in. Outside a gated arm, a leaf's
// contribution already requires the leaf to hold; it does not require e as
// a whole to hold.
func (m *matchedInTranslator) contribution(e *expr.Expr, negated bool) (provCond, error) {
	if !isJunction(e) {
		cond, _, err := m.leaf(e, negated)
		return cond, err
	}
	call := e.GetCallExpr()
	args := call.GetArgs()
	switch call.GetFunction() {
	case filtering.FunctionNot:
		return m.contribution(args[0], !negated)
	case filtering.FunctionOr:
		if negated {
			return m.anyContribution(args, true)
		}
		// A positive OR gates its AND and NOT arms, as translateORArm does,
		// and reads a nested OR as its own OR.
		conds := make([]provCond, len(args))
		for i, arm := range args {
			cond, err := m.arm(arm)
			if err != nil {
				return provCond{}, err
			}
			conds[i] = cond
		}
		return condOr(conds...), nil
	default:
		if negated {
			return m.negatedAND(args)
		}
		// AND outside an OR arm: each conjunct contributes alone.
		return m.anyContribution(args, false)
	}
}

// negatedAND is the contribution of an AND under an odd number of NOTs, gated
// as queryTranslator.negatedAND gates it.
func (m *matchedInTranslator) negatedAND(args []*expr.Expr) (provCond, error) {
	conds := make([]provCond, len(args))
	for i, arg := range args {
		cond, err := m.contribution(arg, true)
		if err != nil {
			return provCond{}, err
		}
		if needsNegatedGate(arg) && !cond.never {
			whole, _, err := m.full(arg, true)
			if err != nil {
				return provCond{}, err
			}
			whole.sql = "NOT coalesce((" + whole.sql + "), 0)"
			cond = condAnd(whole, cond)
		}
		conds[i] = cond
	}
	return condOr(conds...), nil
}

// anyContribution ORs the contributions of es.
func (m *matchedInTranslator) anyContribution(es []*expr.Expr, negated bool) (provCond, error) {
	conds := make([]provCond, len(es))
	for i, e := range es {
		cond, err := m.contribution(e, negated)
		if err != nil {
			return provCond{}, err
		}
		conds[i] = cond
	}
	return condOr(conds...), nil
}

// arm is the contribution of one arm of a positive OR. An AND or NOT arm
// contributes only when the whole arm holds.
func (m *matchedInTranslator) arm(arm *expr.Expr) (provCond, error) {
	switch arm.GetCallExpr().GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd, filtering.FunctionNot:
		cond, err := m.contribution(arm, false)
		if err != nil || cond.never {
			return cond, err
		}
		whole, _, err := m.full(arm, false)
		if err != nil {
			return provCond{}, err
		}
		return condAnd(whole, cond), nil
	}
	return m.contribution(arm, false)
}

// groupCondition is the condition a pair that matches the query must also
// meet to count for the group: a pair matches the query and that condition
// exactly when it matches and its matched_in meets the group. When the
// condition implies the query, query is false and the count need not
// repeat the query; same reports that every matching pair counts.
func (m *matchedInTranslator) groupCondition(root *expr.Expr) (cond provCond, query, same bool, err error) {
	if !isJunction(root) {
		// A lone leaf's contribution requires the leaf.
		cond, whole, err := m.leaf(root, false)
		return cond, false, whole, err
	}
	call := root.GetCallExpr()
	switch call.GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd:
		// Every conjunct holds for a matching pair. When only one
		// conjunct can contribute, the others stay as conditions and that
		// one's contribution replaces it, so a common bare term is not
		// searched twice.
		conjuncts := andConjuncts(root)
		conds := make([]provCond, len(conjuncts))
		contributor := -1
		contributors := 0
		for i, c := range conjuncts {
			if !isJunction(c) {
				cond, whole, err := m.leaf(c, false)
				if err != nil {
					return provCond{}, false, false, err
				}
				if whole {
					// A top-level leaf with a source in the group
					// contributes to every matching pair.
					return condAlways, false, true, nil
				}
				conds[i] = cond
			} else {
				cond, err := m.contribution(c, false)
				if err != nil {
					return provCond{}, false, false, err
				}
				conds[i] = cond
			}
			if !conds[i].never {
				contributor = i
				contributors++
			}
		}
		switch {
		case contributors == 0:
			return condNever, false, false, nil
		case contributors == 1 && !isJunction(conjuncts[contributor]):
			parts := []provCond{conds[contributor]}
			for i, c := range conjuncts {
				if i == contributor {
					continue
				}
				whole, _, err := m.full(c, false)
				if err != nil {
					return provCond{}, false, false, err
				}
				parts = append(parts, whole)
			}
			return condAnd(parts...), false, false, nil
		default:
			return condOr(conds...), true, false, nil
		}
	case filtering.FunctionOr:
		// Each arm's contribution requires the arm, so it implies the OR.
		cond, err := m.contribution(root, false)
		return cond, false, false, err
	default: // NOT
		cond, err := m.contribution(root, false)
		return cond, true, false, err
	}
}

// andConjuncts flattens nested ANDs into their conjuncts.
func andConjuncts(e *expr.Expr) []*expr.Expr {
	switch e.GetCallExpr().GetFunction() {
	case filtering.FunctionAnd, filtering.FunctionFuzzyAnd:
		var out []*expr.Expr
		for _, arg := range e.GetCallExpr().GetArgs() {
			out = append(out, andConjuncts(arg)...)
		}
		return out
	}
	return []*expr.Expr{e}
}

// matchedInGroup is one group's count condition.
type matchedInGroup struct {
	cond provCond
	// query reports that the count must also apply the query.
	query bool
	// same reports that the group counts every matching pair.
	same bool
}

// translateMatchedInGroups builds the count condition of each group for
// query. after is as in translateTrafficQuery.
func translateMatchedInGroups(scope scopeRef, query string, after *uuid.UUID, groups []matchSource) ([]matchedInGroup, error) {
	core, root, err := parseAIP160Query(query)
	if err != nil || root == nil {
		return nil, err
	}
	root = bareScopeFields(root)
	out := make([]matchedInGroup, len(groups))
	for i, group := range groups {
		t := &queryTranslator{aip160Translator: core, after: after, scope: scope}
		t.prov = &t.provenance
		m := &matchedInTranslator{t: t, group: group}
		cond, withQuery, same, err := m.groupCondition(root)
		if err != nil {
			return nil, err
		}
		out[i] = matchedInGroup{cond: cond, query: withQuery, same: same}
	}
	return out, nil
}

// countMatchedIn counts each group's pairs inside tx. match is the count's
// match; base is the same match without the query, for a group whose
// condition implies it. total is the count of match, which a group that
// counts every matching pair reuses.
func countMatchedIn(ctx context.Context, tx *sqlx.Tx, match, base trafficMatch, names [][]string, groups []matchedInGroup, total domain.TrafficCount) ([]domain.TrafficMatchedInCount, error) {
	out := make([]domain.TrafficMatchedInCount, len(groups))
	for i, group := range groups {
		out[i].Sources = sortedSourceNames(names[i])
		switch {
		case group.same:
			out[i].Count, out[i].Capped = total.Count, total.Capped
			continue
		case group.cond.never:
			continue
		}
		counted := base
		if group.query {
			counted = match
		}
		counted.conditions = slices.Clone(counted.conditions)
		counted.args = slices.Clone(counted.args)
		if !group.cond.always {
			counted.add(group.cond.sql, group.cond.args...)
		}
		var count int
		if err := tx.GetContext(ctx, &count, trafficCountSQL(counted), append(counted.args, domain.MaxTrafficCount+1)...); err != nil {
			return nil, fmt.Errorf("counting matched_in %s: %w", strings.Join(out[i].Sources, ","), err)
		}
		if count > domain.MaxTrafficCount {
			count, out[i].Capped = domain.MaxTrafficCount, true
		}
		out[i].Count = count
	}
	return out, nil
}

// sortedSourceNames returns names deduplicated in MatchSources order.
func sortedSourceNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, source := range domain.MatchSources {
		if slices.Contains(names, source) {
			out = append(out, source)
		}
	}
	return out
}
