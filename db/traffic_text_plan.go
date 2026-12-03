package db

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/jmoiron/sqlx"
)

// A text condition on heads or bodies finds its pairs by one of two plans
// (docs/adr/2026-10-09-queries-use-aip-160.md).
//
// The index plan searches the whole body index for the pairs that hold the
// condition's trigrams, then reads the ledger through that set. It costs
// about the number of candidates, so it serves a rare literal in a few
// milliseconds at any size, and a common one slowly: `@example.com`, in
// about 37% of pairs, gathered 36,903 candidates in about 235 ms at 100k
// pairs, and a page took 793 ms at 1M.
//
// The walk plan takes a window of pairs in the read's order, from where the
// read starts, and runs the same search over only the index keys of those
// pairs. Index keys are given out in capture order, and the background
// build gives them newest first, so the pairs of a window have keys close
// together and the search reads about as many index rows as the window
// holds. Within the window the walk asks exactly what the index plan asks,
// of the same index rows, so both plans return the same pairs, including
// for pairs the index has not reached. When the window ends before the page
// is full, the read continues past it with the index plan.
//
// Only a list read walks. A count, a count by field and a query selection
// read every match, so a window would not stop them early, and they keep
// the index plan.

const (
	// textWalkMinDensity is the share of sampled pairs that must be
	// candidates for a condition to walk. Below it the window that fills a
	// page grows past textWalkCap, and the index plan gathers few enough
	// candidates to be fast: 10% of 1M pairs is 100,000 candidates, about
	// 400 ms, against about 4,000 at 100k pairs.
	textWalkMinDensity = 0.10
	// textWalkCap is the most pairs a window holds. The sample is the
	// newest pairs, and a common literal can cluster in old pairs, or the
	// read can start deep in the ledger where the literal is rare. A window
	// that ends before the page is full costs its pairs, a few milliseconds
	// at the cap, and the read continues with the index plan.
	textWalkCap = 5000
	// textWalkSlack is how many times the pairs a page needs, at the
	// sampled density, a window holds, so that a page whose literal is a
	// little rarer than sampled still fills within it.
	textWalkSlack = 2
	// textPlanSamplePairs is how many of the newest indexed pairs the
	// planner samples to measure a condition's density. Counting a
	// condition's candidates in that range of index keys took about 1.5 ms
	// at 100k pairs, and the range does not grow with the project.
	// fts5vocab was measured and rejected: it counts a trigram's documents
	// by walking the trigram's whole doclist, 5 to 50 ms per common trigram
	// at 100k pairs, ten times that at 1M, and a literal such as
	// @example.com has ten trigrams.
	textPlanSamplePairs = 1000
)

// textPlan is how a list read chooses the plan of a text condition on
// heads or bodies.
type textPlan int

const (
	// textPlanAuto chooses by the condition's density.
	textPlanAuto textPlan = iota
	// textPlanIndex always uses the index plan.
	textPlanIndex
	// textPlanWalk always walks, for tests.
	textPlanWalk
)

// keyWindow is the range of index keys and pair ids a walking condition
// searches, inclusive. traffic_index and traffic_annotation_index bound by
// [from, to] on traffic_index_key.id; message_index bounds by [reqFrom, reqTo]
// on message_index_key.request_id and [msgFrom, msgTo] on message_index_key.id
// (computed over request_id BETWEEN reqFrom AND reqTo) so long-lived
// connections with late messages stay covered while FTS5 runs one range scan
// instead of per-message rowid point probes.
type keyWindow struct {
	from, to       int64
	hasReqRange    bool
	reqFrom, reqTo string
	hasMsgRange    bool
	msgFrom, msgTo int64
}

// textPlanner decides, for each text condition on heads or bodies, whether
// a list read walks it. It samples the newest indexed pairs once, and
// counts each condition's candidates among them.
type textPlanner struct {
	ctx   context.Context
	q     sqlx.QueryerContext
	force textPlan
	// limit is the rows the read asks of each segment at most.
	limit int
	// cap is the most pairs a window holds.
	cap int
	// window, when set, is the index keys a walking condition searches.
	window *keyWindow

	sampled bool
	// sampleFrom is the lowest index key in the sample, and samplePairs
	// the keys from it up.
	sampleFrom  int64
	samplePairs int64
	// densities holds the sampled density of each condition's candidates,
	// by FTS5 expression.
	densities map[string]float64
	// sparsest is the lowest density of a walking condition.
	sparsest float64
	err      error
}

// walk reports whether the condition whose body index candidates are the
// rows matching match walks.
func (p *textPlanner) walk(match string) bool {
	switch p.force {
	case textPlanIndex:
		return false
	case textPlanWalk:
		return true
	}
	density, err := p.density(match)
	if err != nil {
		p.err = err
		return false
	}
	// The window that fills the page must fit in the cap.
	if density < textWalkMinDensity || p.pairsFor(density) > p.cap {
		return false
	}
	if p.sparsest == 0 || density < p.sparsest {
		p.sparsest = density
	}
	return true
}

// pairsFor is how many pairs a window holds for a condition of density.
func (p *textPlanner) pairsFor(density float64) int {
	return int(math.Ceil(textWalkSlack * float64(p.limit) / density))
}

// windowPairs is how many pairs a window holds for the walking conditions.
func (p *textPlanner) windowPairs() int {
	if p.sparsest == 0 {
		return p.cap
	}
	return min(max(p.pairsFor(p.sparsest), p.limit), p.cap)
}

// density returns the share of the sampled pairs whose body index rows
// match match.
func (p *textPlanner) density(match string) (float64, error) {
	if density, ok := p.densities[match]; ok {
		return density, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	if !p.sampled {
		p.sampled = true
		if err := p.sample(); err != nil {
			return 0, err
		}
	}
	var density float64
	if p.samplePairs > 0 {
		var candidates int64
		err := sqlx.GetContext(p.ctx, p.q, &candidates,
			`SELECT count(*) FROM traffic_index WHERE traffic_index MATCH ? AND rowid >= ?`, match, p.sampleFrom)
		if err != nil {
			return 0, err
		}
		density = float64(candidates) / float64(p.samplePairs)
	}
	if p.densities == nil {
		p.densities = map[string]float64{}
	}
	p.densities[match] = density
	return density, nil
}

// sample finds the newest textPlanSamplePairs index keys.
func (p *textPlanner) sample() error {
	err := sqlx.GetContext(p.ctx, p.q, &p.sampleFrom,
		`SELECT id FROM traffic_index_key ORDER BY id DESC LIMIT 1 OFFSET ?`, textPlanSamplePairs-1)
	if err == nil {
		p.samplePairs = textPlanSamplePairs
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A project with fewer pairs samples them all.
	var from sql.NullInt64
	if err := sqlx.GetContext(p.ctx, p.q, &from, `SELECT min(id) FROM traffic_index_key`); err != nil {
		return err
	}
	p.sampleFrom = from.Int64
	return sqlx.GetContext(p.ctx, p.q, &p.samplePairs, `SELECT count(*) FROM traffic_index_key`)
}

// walkWindow returns the condition that keeps a segment's read to the
// pairs at or before boundary, in walk order. key is boundary's sort key.
func walkWindow(sort trafficSort, backward bool, phase int, key any, boundary any) sqlCondition {
	op, strict := "<=", "<"
	if sort.desc != backward {
		op, strict = ">=", ">"
	}
	switch {
	case phase == 1 || sort.key.expr == "":
		return sqlCondition{`id ` + op + ` ?`, []any{boundary}}
	case sort.key.unique:
		return sqlCondition{sort.key.expr + ` ` + op + ` ?`, []any{key}}
	case sort.key.expression:
		return sqlCondition{
			sort.key.expr + ` ` + op + ` ? AND (` + sort.key.expr + ` ` + strict + ` ? OR id ` + op + ` ?)`,
			[]any{key, key, boundary},
		}
	default:
		return sqlCondition{`(` + sort.key.expr + `, id) ` + op + ` (?, ?)`, []any{key, boundary}}
	}
}
