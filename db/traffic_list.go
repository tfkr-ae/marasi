package db

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// trafficSummaryColumns are the columns a traffic list reads into a
// dbRequestResponseSummary, from trafficSummarySource.
const trafficSummaryColumns = `id, scheme, method, host, path, requested_at,
	status, status_code, content_type, length, responded_at,
	upstream_proxy_name, upstream_proxy_address,
			  client_protocol, origin_protocol,
	` + streamedStateColumns + `, grpc_status,
	metadata, ` + hasNoteExpr + `,
	pair_highlight.highlight, pair_number.number, ` + indexCutColumns

// trafficSummarySource is the FROM clause trafficSummaryColumns read.
const trafficSummarySource = ` FROM request` + highlightJoin + numberJoin + indexCutJoin + noteJoin

// trimPage cuts rows, read with one more than limit, to limit. It returns the
// id of the last row kept as the next cursor, or nil when there was no more.
func trimPage[T any](rows []T, limit int, id func(T) uuid.UUID) ([]T, *uuid.UUID) {
	if len(rows) <= limit {
		return rows, nil
	}
	next := id(rows[limit-1])
	return rows[:limit], &next
}

// trafficCursorVersion is the version of the cursor token format.
const trafficCursorVersion = 1

// trafficCursor is the decoded form of an opaque list cursor (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md). It
// names the sort it was made under, the row's sort key and id, and the phase
// of the walk: 0 while walking pairs with a sort value, 1 once the walk has
// reached the pairs with none. Key is null for requested_at, whose key is id,
// and in phase 1. A text key is its bytes, so any stored value survives JSON.
type trafficCursor struct {
	Version int             `json:"v"`
	Sort    string          `json:"s"`
	Key     json.RawMessage `json:"k,omitempty"`
	ID      uuid.UUID       `json:"id"`
	Phase   int             `json:"p"`
	// Responses is the highest pair_response_order seq when the walk's
	// first page was read. Pairs whose response was written later are
	// walked with the pairs that have no value. Nil in a cursor of a sort
	// without that phase, or encoded without a
	// response snapshot.
	Responses *int64 `json:"r,omitempty"`
}

// encode returns the cursor as an opaque token: unpadded URL-safe base64 of
// its JSON.
func (c trafficCursor) encode() string {
	raw, _ := json.Marshal(c) // a struct of plain fields cannot fail to marshal
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeTrafficCursor parses token, checks that it was made under sort, and
// returns it with its key as a value to bind. Any failure wraps
// domain.ErrInvalidCursor.
func decodeTrafficCursor(token string, sort trafficSort) (trafficCursor, any, error) {
	invalid := fmt.Errorf("%w: not a cursor token", domain.ErrInvalidCursor)
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return trafficCursor{}, nil, invalid
	}
	var cursor trafficCursor
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return trafficCursor{}, nil, invalid
	}
	switch {
	case cursor.Version != trafficCursorVersion:
		return trafficCursor{}, nil, fmt.Errorf("%w: unsupported cursor version %d", domain.ErrInvalidCursor, cursor.Version)
	case cursor.Sort != sort.name:
		return trafficCursor{}, nil, fmt.Errorf("%w: the cursor was made under order_by %q, not %q", domain.ErrInvalidCursor, cursor.Sort, sort.name)
	case cursor.ID == uuid.Nil || cursor.Phase < 0 || cursor.Phase > 1 || (cursor.Phase == 1 && !sort.phased()):
		return trafficCursor{}, nil, invalid
	case cursor.Responses != nil && *cursor.Responses < 0:
		return trafficCursor{}, nil, invalid
	}
	hasKey := len(cursor.Key) > 0 && string(cursor.Key) != "null"
	if wantKey := sort.key.expr != "" && cursor.Phase == 0; hasKey != wantKey {
		return trafficCursor{}, nil, invalid
	}
	if !hasKey {
		return cursor, nil, nil
	}
	if sort.key.integer {
		var key int64
		if err := json.Unmarshal(cursor.Key, &key); err != nil {
			return trafficCursor{}, nil, invalid
		}
		return cursor, key, nil
	}
	var key []byte
	if err := json.Unmarshal(cursor.Key, &key); err != nil {
		return trafficCursor{}, nil, invalid
	}
	// Bound as text: SQLite orders every BLOB after every TEXT.
	return cursor, string(key), nil
}

// cursorAt returns the token for a row under sort, in a walk that started
// at responses.
func cursorAt(sort trafficSort, row sortedRow, responses *int64) *string {
	cursor := trafficCursor{Version: trafficCursorVersion, Sort: sort.name, ID: row.ID, Phase: row.phase, Responses: responses}
	if sort.key.expr != "" && row.phase == 0 {
		var key any
		switch value := row.SortKey.(type) {
		case string:
			key = []byte(value)
		default:
			key = value
		}
		cursor.Key, _ = json.Marshal(key)
	}
	token := cursor.encode()
	return &token
}

// excludedTypes returns the condition that column holds a type in exclusion,
// which must be normalised and not empty. Exact types are bound into IN;
// major/* becomes the range [major/, major0), which an index can serve.
func excludedTypes(column string, exclusion []string) (string, []any) {
	var exact []any
	var parts []string
	var args []any
	for _, value := range exclusion {
		if major, ok := strings.CutSuffix(value, "/*"); ok {
			parts = append(parts, `(`+column+` >= ? AND `+column+` < ?)`)
			args = append(args, major+"/", major+"0")
			continue
		}
		exact = append(exact, value)
	}
	if len(exact) > 0 {
		parts = append([]string{column + ` IN (?` + strings.Repeat(`, ?`, len(exact)-1) + `)`}, parts...)
		args = append(exact, args...)
	}
	return strings.Join(parts, ` OR `), args
}

// exclusionCondition returns a SQL condition that hides pairs whose content
// type is in exclusion, which must be normalised. Pairs with a NULL or empty
// content type are kept. It returns "" for an empty exclusion.
func exclusionCondition(exclusion []string) (string, []any) {
	if len(exclusion) == 0 {
		return "", nil
	}
	excluded, args := excludedTypes("content_type", exclusion)
	return `content_type IS NULL OR content_type = '' OR NOT (` + excluded + `)`, args
}

// pairExclusionCondition returns a condition on request that hides the
// pairs whose content type is in exclusion, which must be normalised, as
// exclusionCondition does. It looks each candidate's content type up by
// rowid, so it filters the pairs the rest of the WHERE clause selects
// rather than steering the plan: a read that the query's index covers
// stays on that index, where a plain condition on content_type sent SQLite
// through every row of request. It returns "" for an empty exclusion.
func pairExclusionCondition(exclusion []string) (string, []any) {
	if len(exclusion) == 0 {
		return "", nil
	}
	excluded, args := excludedTypes("excluded.content_type", exclusion)
	return `NOT EXISTS (SELECT 1 FROM request excluded WHERE excluded.rowid = request.rowid AND (` + excluded + `))`, args
}

// trafficMatch is a translated traffic query and exclusion, ready to be
// combined with other conditions in a WHERE clause.
type trafficMatch struct {
	conditions []string
	args       []any
	// hasQuery means the match has a non-empty AIP-160 query predicate.
	hasQuery bool
	// excludedTypes and excludedSources are the normalised exclusions.
	excludedTypes   []string
	excludedSources []domain.TrafficSource
	// sitemap means the match depends on the sitemap job.
	sitemap bool
	// source means the match leaves out a source, so it depends on the
	// traffic_source job.
	source bool
	// text means the match has a text term, so it depends on the search
	// index jobs.
	text bool
	// walked means a text condition on heads or bodies uses the walk plan.
	walked bool
	// provenance holds positive content and cross-source predicates for
	// matched_in, or nil when the query has none.
	provenance *matchProvenance
	// scope is the repository whose live scope in_scope asks.
	scope scopeRef
}

// jobs returns the background jobs whose progress changes which pairs m
// matches: the search index jobs when it has a text term, the sitemap job
// when it names the sitemap field, and the traffic_source job when it leaves
// out a source.
func (m trafficMatch) jobs() []domain.JobName {
	var jobs []domain.JobName
	if m.text {
		jobs = append(jobs, domain.SearchIndexJobs...)
	}
	if m.sitemap {
		jobs = append(jobs, domain.JobSitemap)
	}
	if m.source {
		jobs = append(jobs, domain.JobTrafficSource)
	}
	return jobs
}

// listCompleteness reports the completeness of the jobs a traffic list or
// count of the pairs m matches depends on. Lists and counts always report
// the search index jobs, which clients show as index.complete, even when m
// has no text term.
func listCompleteness(q sqlx.Queryer, m trafficMatch) (map[domain.JobName]bool, error) {
	return jobCompleteness(q, append(slices.Clone(domain.SearchIndexJobs), m.jobs()...)...)
}

// exclusions are the pairs a traffic read leaves out beside its query, as the
// client passed them.
type exclusions struct {
	types   []string // content types (domain.NormalizeExclusion)
	sources []string // sources (domain.NormalizeSourceExclusion)
}

// newTrafficMatch translates text and normalises excluded. An invalid query
// or exclusion returns a *domain.QueryError.
func newTrafficMatch(scope scopeRef, text string, excluded exclusions) (trafficMatch, error) {
	return newTrafficMatchAfter(scope, text, excluded, nil)
}

// newTrafficMatchAfter is newTrafficMatch for a read of only the pairs
// with an id above after, which it adds as a condition when set.
func newTrafficMatchAfter(scope scopeRef, text string, excluded exclusions, after *uuid.UUID) (trafficMatch, error) {
	return newPlannedTrafficMatch(scope, text, excluded, after, nil)
}

// newPlannedTrafficMatch is newTrafficMatchAfter for a list read, whose text
// conditions on heads and bodies planner may make walk.
func newPlannedTrafficMatch(scope scopeRef, text string, excluded exclusions, after *uuid.UUID, planner *textPlanner) (trafficMatch, error) {
	translated, err := translateTrafficQuery(scope, text, after, planner)
	if err != nil {
		return trafficMatch{}, err
	}
	types, err := domain.NormalizeExclusion(excluded.types)
	if err != nil {
		return trafficMatch{}, err
	}
	sources, err := domain.NormalizeSourceExclusion(excluded.sources)
	if err != nil {
		return trafficMatch{}, err
	}
	match := trafficMatch{
		hasQuery:        translated.where != "",
		excludedTypes:   types,
		excludedSources: sources,
		scope:           scope,
		sitemap:         translated.sitemap,
		source:          len(sources) > 0,
		text:            translated.text,
		walked:          translated.walked,
		provenance:      translated.provenance,
	}
	if translated.where != "" {
		match.add(translated.where, translated.args...)
	}
	// The source goes first: its lookup reads only pair_source's key, while
	// the content type needs the pair's row.
	if where := pairSourceCondition(sources); where != "" {
		match.add(where)
	}
	if where, args := pairExclusionCondition(types); where != "" {
		match.add(where, args...)
	}
	if after != nil {
		match.add(`id > ?`, *after)
	}
	return match, nil
}

// ValidateTrafficQuery checks a traffic query's text, exclusions and
// order_by without running it. It never touches a database, and it reports
// the same *domain.QueryError that ListTraffic returns for the same text,
// exclusions and order_by.
func ValidateTrafficQuery(text string, exclusion, sourceExclusion []string, orderBy string) error {
	if _, err := parseTrafficOrderBy(orderBy); err != nil {
		return err
	}
	_, err := newTrafficMatch(noScope, text, exclusions{types: exclusion, sources: sourceExclusion})
	return err
}

// add appends a condition, parenthesised, with its arguments.
func (f *trafficMatch) add(condition string, args ...any) {
	f.conditions = append(f.conditions, `(`+condition+`)`)
	f.args = append(f.args, args...)
}

// where returns " WHERE ..." for the match's conditions, or "" if it has none.
func (f trafficMatch) where() string {
	if len(f.conditions) == 0 {
		return ""
	}
	return ` WHERE ` + strings.Join(f.conditions, ` AND `)
}

// sortedRow is a listed pair with its sort key and the phase of the walk it
// was read in.
type sortedRow struct {
	dbRequestResponseSummary
	SortKey any `db:"sort_key"`
	phase   int
}

// newestPairID returns the id of the newest pair, the bound a read without
// as_of uses (docs/adr/2026-10-14-query-selections-stop-at-as-of.md), or nil
// when there is no pair.
func newestPairID(ctx context.Context, tx *sqlx.Tx) (*uuid.UUID, error) {
	var newest uuid.UUID
	err := tx.GetContext(ctx, &newest, `SELECT id FROM request ORDER BY id DESC LIMIT 1`)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &newest, nil
}

// ListTraffic returns one page of the pairs that match q, in display order
// under q.OrderBy. The page is bounded by q.AsOf, or by the newest pair id at
// read time when it is nil. An invalid query, exclusion or sort returns a
// *domain.QueryError; a malformed cursor, or one made under another sort,
// wraps domain.ErrInvalidCursor.
func (repo *Repository) ListTraffic(q domain.TrafficQuery) (domain.TrafficPage, error) {
	return repo.ListTrafficContext(context.Background(), q)
}

// ListTrafficContext is ListTraffic for a read that stops when ctx ends.
func (repo *Repository) ListTrafficContext(ctx context.Context, q domain.TrafficQuery) (domain.TrafficPage, error) {
	if q.Limit < 1 {
		return domain.TrafficPage{}, fmt.Errorf("listing traffic: limit %d is not positive", q.Limit)
	}
	sort, err := parseTrafficOrderBy(q.OrderBy)
	if err != nil {
		return domain.TrafficPage{}, err
	}
	match, err := newTrafficMatch(repo.scope(), q.Text, exclusions{q.Exclusion, q.SourceExclusion})
	if err != nil {
		return domain.TrafficPage{}, err
	}
	if err := repo.indexReadyFor(match); err != nil {
		return domain.TrafficPage{}, err
	}
	planner, err := repo.textPlanner(ctx, q, match)
	if err != nil {
		return domain.TrafficPage{}, err
	}
	var cursor *trafficCursor
	var cursorKey any
	if q.Cursor != "" {
		decoded, key, err := decodeTrafficCursor(q.Cursor, sort)
		if err != nil {
			return domain.TrafficPage{}, err
		}
		cursor, cursorKey = &decoded, key
	}
	backward := q.Direction == domain.Backward
	var responses *int64
	if cursor != nil {
		responses = cursor.Responses
	}

	var page domain.TrafficPage
	var rows []sortedRow
	var hasMore bool
	var matchedByID map[uuid.UUID][]string
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		complete, err := listCompleteness(tx, match)
		if err != nil {
			return err
		}
		page.Complete = complete

		page.AsOf = q.AsOf
		if page.AsOf == nil {
			newest, err := newestPairID(ctx, tx)
			if err != nil || newest == nil {
				return err
			}
			page.AsOf = newest
		}
		match.add(`id <= ?`, *page.AsOf)
		if cursor == nil && sort.phased() {
			var seq int64
			if err := tx.GetContext(ctx, &seq, `SELECT coalesce(max(seq), 0) FROM pair_response_order`); err != nil {
				return err
			}
			responses = &seq
		}
		for _, segment := range sortSegments(sort, backward, cursor, cursorKey, responses) {
			need := q.Limit + 1 - len(rows)
			var segmentRows []sortedRow
			var err error
			if planner != nil {
				segmentRows, err = walkSegment(ctx, tx, q, sort, backward, segment, match, planner, *page.AsOf, responses, need)
			} else {
				segmentRows, err = readSegment(ctx, tx, sort, segment, match, need)
			}
			if err != nil {
				return err
			}
			rows = append(rows, segmentRows...)
			if len(rows) > q.Limit {
				break
			}
		}
		hasMore = len(rows) > q.Limit
		if hasMore {
			rows = rows[:q.Limit]
		}
		if match.provenance.hasAny() && len(rows) > 0 {
			pageRows := make([]provenancePageRow, len(rows))
			for i := range rows {
				pageRows[i] = provenancePageRow{
					id:       rows[i].ID,
					metadata: rows[i].derivedMetadata(),
				}
			}
			matchedByID, err = computeMatchedIn(ctx, tx, match.provenance, pageRows, page.Complete)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return domain.TrafficPage{}, fmt.Errorf("listing traffic: %w", err)
	}

	if backward {
		slices.Reverse(rows)
	}
	page.Items = make([]*domain.RequestResponseSummary, len(rows))
	for i := range rows {
		item := toDomainRequestResponseSummary(&rows[i].dbRequestResponseSummary)
		if matchedByID != nil {
			item.MatchedIn = matchedByID[item.ID]
		}
		page.Items[i] = item
	}

	// Cursors point at the edge rows. The side the read came from has rows
	// exactly when a cursor was given; the side it walked toward has rows
	// exactly when the read found more than a page.
	var first, last *string
	if len(rows) > 0 {
		first = cursorAt(sort, rows[0], responses)
		last = cursorAt(sort, rows[len(rows)-1], responses)
	} else if cursor != nil {
		first, last = &q.Cursor, &q.Cursor
	}
	switch {
	case backward:
		page.NextCursor = ifSet(cursor != nil, last)
		page.PrevCursor = ifSet(hasMore, first)
	default:
		page.NextCursor = ifSet(hasMore, last)
		page.PrevCursor = ifSet(cursor != nil, first)
	}
	return page, nil
}

// readSegment reads up to limit rows of one segment of a sorted walk that
// match.
func readSegment(ctx context.Context, tx *sqlx.Tx, sort trafficSort, segment sortSegment, match trafficMatch, limit int) ([]sortedRow, error) {
	segmentMatch := trafficMatch{
		conditions: slices.Clone(match.conditions),
		args:       slices.Clone(match.args),
	}
	for _, condition := range segment.conditions {
		segmentMatch.add(condition.sql, condition.args...)
	}
	query := `SELECT ` + trafficSummaryColumns + `, ` + sort.column() + ` AS sort_key` + trafficSummarySource +
		segmentMatch.where() + ` ORDER BY ` + segment.order + ` LIMIT ?`
	var rows []sortedRow
	if err := tx.SelectContext(ctx, &rows, query, append(segmentMatch.args, limit)...); err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].phase = segment.phase
	}
	return rows, nil
}

// textPlanner returns the planner of a list read with a text condition on
// heads or bodies that walks, or nil when none walks. match is the read
// under the index plan.
func (repo *Repository) textPlanner(ctx context.Context, q domain.TrafficQuery, match trafficMatch) (*textPlanner, error) {
	if !match.text || repo.textPlan == textPlanIndex {
		return nil, nil
	}
	cap := textWalkCap
	if repo.walkCap > 0 {
		cap = repo.walkCap
	}
	planner := &textPlanner{ctx: ctx, q: repo.reader, force: repo.textPlan, limit: q.Limit + 1, cap: cap}
	walk, err := newPlannedTrafficMatch(match.scope, q.Text, exclusions{q.Exclusion, q.SourceExclusion}, nil, planner)
	if err != nil {
		return nil, err
	}
	if planner.err != nil {
		return nil, fmt.Errorf("listing traffic: choosing a text plan: %w", planner.err)
	}
	if !walk.walked {
		return nil, nil
	}
	return planner, nil
}

// walkSegment reads up to limit rows of one segment of a sorted walk under
// the walk plan. The window is the segment's first pairs in walk order,
// matching or not, as many as the planner asks. Within it, the read's
// walking conditions search only the index keys of the window's pairs. The
// rest of the segment, past the window, is read under the index plan,
// index.
func walkSegment(ctx context.Context, tx *sqlx.Tx, q domain.TrafficQuery, sort trafficSort, backward bool, segment sortSegment,
	index trafficMatch, planner *textPlanner, asOf uuid.UUID, responses *int64, limit int) ([]sortedRow, error) {
	pairs := planner.windowPairs()
	bounds := trafficMatch{}
	for _, condition := range segment.conditions {
		bounds.add(condition.sql, condition.args...)
	}
	bounds.add(`id <= ?`, asOf)
	window := `SELECT request.id AS id, ` + sort.column() + ` AS sort_key` + trafficSummarySource +
		bounds.where() + ` ORDER BY ` + segment.order
	var keys struct {
		From    sql.NullInt64  `db:"key_from"`
		To      sql.NullInt64  `db:"key_to"`
		ReqFrom sql.NullString `db:"req_from"`
		ReqTo   sql.NullString `db:"req_to"`
	}
	err := tx.GetContext(ctx, &keys, `SELECT min(k.id) AS key_from, max(k.id) AS key_to, min(w.id) AS req_from, max(w.id) AS req_to FROM (`+window+` LIMIT ?) w
		LEFT JOIN traffic_index_key k ON k.request_id = w.id`, append(slices.Clone(bounds.args), pairs)...)
	if err != nil {
		return nil, err
	}
	// A window none of whose pairs traffic_index has reached searches nothing
	// in traffic_index or traffic_annotation_index, while message_index still
	// bounds by the window's pair request_id range.
	win := &keyWindow{from: 1, to: 0}
	if keys.From.Valid {
		win.from, win.to = keys.From.Int64, keys.To.Int64
	}
	if keys.ReqFrom.Valid {
		win.hasReqRange = true
		win.reqFrom, win.reqTo = keys.ReqFrom.String, keys.ReqTo.String
		var msgKeys struct {
			From sql.NullInt64 `db:"msg_from"`
			To   sql.NullInt64 `db:"msg_to"`
		}
		if err := tx.GetContext(ctx, &msgKeys,
			`SELECT min(id) AS msg_from, max(id) AS msg_to FROM message_index_key WHERE request_id BETWEEN ? AND ?`,
			win.reqFrom, win.reqTo); err != nil {
			return nil, err
		}
		if msgKeys.From.Valid {
			win.hasMsgRange = true
			win.msgFrom, win.msgTo = msgKeys.From.Int64, msgKeys.To.Int64
		}
	}
	planner.window = win
	walk, err := newPlannedTrafficMatch(index.scope, q.Text, exclusions{q.Exclusion, q.SourceExclusion}, nil, planner)
	if err != nil {
		return nil, err
	}
	if planner.err != nil {
		return nil, planner.err
	}
	walk.add(`id <= ?`, asOf)

	var boundary []struct {
		ID      uuid.UUID `db:"id"`
		SortKey any       `db:"sort_key"`
	}
	if err := tx.SelectContext(ctx, &boundary, window+` LIMIT 1 OFFSET ?`, append(bounds.args, pairs-1)...); err != nil {
		return nil, err
	}
	if len(boundary) == 0 {
		// The whole segment is within the window.
		return readSegment(ctx, tx, sort, segment, walk, limit)
	}
	edge := boundary[0]
	within := segment
	within.conditions = append(slices.Clone(segment.conditions), walkWindow(sort, backward, segment.phase, edge.SortKey, edge.ID))
	rows, err := readSegment(ctx, tx, sort, within, walk, limit)
	if err != nil || len(rows) >= limit {
		return rows, err
	}
	past := sortSegments(sort, backward, &trafficCursor{ID: edge.ID, Phase: segment.phase}, edge.SortKey, responses)[0]
	more, err := readSegment(ctx, tx, sort, past, index, limit-len(rows))
	if err != nil {
		return nil, err
	}
	return append(rows, more...), nil
}

// sqlCondition is one SQL condition with its arguments.
type sqlCondition struct {
	sql  string
	args []any
}

// sortSegment is one index range of a sorted walk: the pairs of one phase,
// past the cursor when it is in that phase, in walk order.
type sortSegment struct {
	phase      int
	conditions []sqlCondition
	order      string
}

// sortSegments returns the reads that walk sort from cursor, in walk order.
// Display order is the pairs with a value by (key, id) in the sort's
// direction, then the pairs with none by id in the same direction. A
// backward walk reads the inverse order. Keyset conditions use row values so
// SQLite walks the (key, id) index.
//
// When responses is set, a pair whose response was written after it counts
// as having no value, so a pair that gets its response during the walk stays
// in the part it was in when the walk started. A backward walk reads the
// pairs with no value first; without this, such a pair would be read again
// with the valued pairs (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md).
func sortSegments(sort trafficSort, backward bool, cursor *trafficCursor, cursorKey any, responses *int64) []sortSegment {
	walkDesc := sort.desc != backward
	op, dir := ">", "ASC"
	if walkDesc {
		op, dir = "<", "DESC"
	}
	valued := sortSegment{phase: 0, order: `id ` + dir}
	switch {
	case sort.key.unique:
		valued.order = sort.key.expr + ` ` + dir
	case sort.key.expr != "":
		valued.order = sort.key.expr + ` ` + dir + `, id ` + dir
	}
	if sort.key.hasValue != "" {
		valued.conditions = append(valued.conditions, sqlCondition{sql: sort.key.hasValue})
	}
	unvalued := sortSegment{phase: 1, order: `id ` + dir,
		conditions: []sqlCondition{{sql: sort.key.noValue}}}
	if responses != nil && sort.phased() {
		const later = `SELECT request_id FROM pair_response_order WHERE seq > ?`
		valued.conditions = append(valued.conditions, sqlCondition{`id NOT IN (` + later + `)`, []any{*responses}})
		unvalued.conditions[0] = sqlCondition{`(` + sort.key.noValue + ` OR id IN (` + later + `))`, []any{*responses}}
	}

	if cursor != nil {
		switch {
		case cursor.Phase == 1:
			unvalued.conditions = append(unvalued.conditions, sqlCondition{`id ` + op + ` ?`, []any{cursor.ID}})
		case sort.key.expr == "":
			valued.conditions = append(valued.conditions, sqlCondition{`id ` + op + ` ?`, []any{cursor.ID}})
		case sort.key.unique:
			valued.conditions = append(valued.conditions, sqlCondition{sort.key.expr + ` ` + op + ` ?`, []any{cursorKey}})
		case sort.key.expression:
			// SQLite cannot seek an expression index with a row value, so
			// the key bounds the range and the id breaks ties within it.
			valued.conditions = append(valued.conditions, sqlCondition{
				sort.key.expr + ` ` + op + `= ? AND (` + sort.key.expr + ` ` + op + ` ? OR id ` + op + ` ?)`,
				[]any{cursorKey, cursorKey, cursor.ID},
			})
		default:
			valued.conditions = append(valued.conditions,
				sqlCondition{`(` + sort.key.expr + `, id) ` + op + ` (?, ?)`, []any{cursorKey, cursor.ID}})
		}
	}

	var segments []sortSegment
	phase := -1
	if cursor != nil {
		phase = cursor.Phase
	}
	switch {
	case !sort.phased():
		segments = []sortSegment{valued}
	case backward && phase == 0:
		segments = []sortSegment{valued}
	case backward:
		segments = []sortSegment{unvalued, valued}
	case phase == 1:
		segments = []sortSegment{unvalued}
	default:
		segments = []sortSegment{valued, unvalued}
	}
	return segments
}

// ifSet returns token when ok, otherwise nil.
func ifSet(ok bool, token *string) *string {
	if ok {
		return token
	}
	return nil
}
