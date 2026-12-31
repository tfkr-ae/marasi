package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// asOfTailCap is the most pairs newer than as_of that a queryless count will
// subtract from stored sitemap totals before falling back to the content_type
// covering index.
const asOfTailCap = 1000

// CountTraffic counts the pairs that match q, exactly up to
// domain.MaxTrafficCount. It reads at most one row past the cap, so a
// larger result costs no more than the cap. With q.MatchedIn it also counts
// each group's pairs under the same cap. An invalid query or exclusion
// returns a *domain.QueryError; an invalid group wraps
// domain.ErrInvalidMatchedIn.
func (repo *Repository) CountTraffic(q domain.TrafficCountQuery) (domain.TrafficCount, error) {
	return repo.CountTrafficContext(context.Background(), q)
}

// CountTrafficContext is CountTraffic for a count that stops when ctx ends.
func (repo *Repository) CountTrafficContext(ctx context.Context, q domain.TrafficCountQuery) (domain.TrafficCount, error) {
	sources, err := parseMatchedInGroups(q.MatchedIn)
	if err != nil {
		return domain.TrafficCount{}, err
	}
	match, err := newTrafficMatchAfter(repo.scope(), q.Text, exclusions{q.Exclusion, q.SourceExclusion}, q.After)
	if err != nil {
		return domain.TrafficCount{}, err
	}
	if err := repo.indexReadyFor(match); err != nil {
		return domain.TrafficCount{}, err
	}
	// Groups are counted only when asked for and when a pair can have a
	// matched_in at all.
	var groups []matchedInGroup
	var base trafficMatch
	if len(sources) > 0 && match.provenance != nil {
		if groups, err = translateMatchedInGroups(repo.scope(), q.Text, q.After, sources); err != nil {
			return domain.TrafficCount{}, err
		}
		if base, err = newTrafficMatchAfter(repo.scope(), "", exclusions{q.Exclusion, q.SourceExclusion}, q.After); err != nil {
			return domain.TrafficCount{}, err
		}
	}
	if q.AsOf != nil {
		match.add(`id <= ?`, *q.AsOf)
		base.add(`id <= ?`, *q.AsOf)
	}

	var result domain.TrafficCount
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		complete, err := listCompleteness(tx, match)
		if err != nil {
			return err
		}
		result.Complete = complete

		if !match.hasQuery && q.After == nil && (len(match.excludedTypes) > 0 || len(match.excludedSources) > 0) {
			result.Count, err = countWholeProjectTraffic(ctx, tx, match, q.AsOf)
			if err != nil {
				return err
			}
		} else {
			if err := tx.GetContext(ctx, &result.Count, trafficCountSQL(match), append(match.args, domain.MaxTrafficCount+1)...); err != nil {
				return err
			}
		}
		if result.Count > domain.MaxTrafficCount {
			result.Count, result.Capped = domain.MaxTrafficCount, true
		}
		if groups == nil {
			return nil
		}
		result.MatchedIn, err = countMatchedIn(ctx, tx, match, base, q.MatchedIn, groups, result)
		return err
	})
	if err != nil {
		return domain.TrafficCount{}, fmt.Errorf("counting traffic: %w", err)
	}
	return result, nil
}

// jobComplete reports whether the named background job is complete in tx.
func jobComplete(ctx context.Context, tx *sqlx.Tx, name domain.JobName) (bool, error) {
	var complete bool
	err := tx.GetContext(ctx, &complete, `SELECT complete FROM background_job WHERE name = ?`, name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking the %s job: %w", name, err)
	}
	return complete, nil
}

// countWholeProjectTraffic answers a queryless count with exclusions and no
// after bound. When the sitemap job is complete and as_of either cannot
// exclude any pair or leaves at most asOfTailCap pairs above it, it reads the
// stored sitemap totals (subtracting any small tail above as_of). Otherwise it
// counts through idx_request_content_type_id with a plain content_type
// condition instead of pairExclusionCondition's per-row rowid lookup.
func countWholeProjectTraffic(ctx context.Context, tx *sqlx.Tx, match trafficMatch, asOf *uuid.UUID) (int, error) {
	sitemapReady, err := jobComplete(ctx, tx, domain.JobSitemap)
	if err != nil {
		return 0, err
	}
	if sitemapReady {
		newest, err := newestPairID(ctx, tx)
		if err != nil {
			return 0, err
		}
		if newest == nil {
			return 0, nil
		}
		if asOf == nil || asOf.String() >= newest.String() {
			return sitemapTotalCount(ctx, tx, match.excludedTypes, match.excludedSources)
		}
		var tail int
		if err := tx.GetContext(ctx, &tail, `SELECT count(*) FROM (SELECT 1 FROM request WHERE id > ? LIMIT ?)`, *asOf, asOfTailCap+1); err != nil {
			return 0, err
		}
		if tail <= asOfTailCap {
			total, err := sitemapTotalCount(ctx, tx, match.excludedTypes, match.excludedSources)
			if err != nil {
				return 0, err
			}
			afterCount, err := countMatchingPairsAfter(ctx, tx, match.excludedTypes, match.excludedSources, *asOf)
			if err != nil {
				return 0, err
			}
			return total - afterCount, nil
		}
	}
	indexMatch := querylessIndexMatch(match.excludedTypes, match.excludedSources, asOf)
	var count int
	if err := tx.GetContext(ctx, &count, trafficCountSQL(indexMatch), append(indexMatch.args, domain.MaxTrafficCount+1)...); err != nil {
		return 0, err
	}
	return count, nil
}

// sitemapTotalCount sums the stored origin buckets in sitemap_count, leaving
// out types and sources.
func sitemapTotalCount(ctx context.Context, tx *sqlx.Tx, types []string, sources []domain.TrafficSource) (int, error) {
	kept, keptArgs := exclusionCondition(types)
	where := `parent_id = 0`
	if kept != "" {
		where += ` AND (` + kept + `)`
	}
	var total int
	if err := tx.GetContext(ctx, &total, `SELECT coalesce(sum(pairs), 0) FROM sitemap_count WHERE `+where, keptArgs...); err != nil {
		return 0, err
	}
	if len(sources) == 0 {
		return total, nil
	}
	var excluded int
	if err := tx.GetContext(ctx, &excluded, `SELECT coalesce(sum(pairs), 0) FROM sitemap_source_count WHERE `+where+` AND source IN `+sourceList(sources), keptArgs...); err != nil {
		return 0, err
	}
	return total - excluded, nil
}

// countMatchingPairsAfter counts the pairs with id > after that survive types
// and sources. It uses pairExclusionCondition so SQLite seeks id > ? on the
// primary key index for a small tail.
func countMatchingPairsAfter(ctx context.Context, tx *sqlx.Tx, types []string, sources []domain.TrafficSource, after uuid.UUID) (int, error) {
	var tailMatch trafficMatch
	if where := pairSourceCondition(sources); where != "" {
		tailMatch.add(where)
	}
	if where, args := pairExclusionCondition(types); where != "" {
		tailMatch.add(where, args...)
	}
	tailMatch.add(`id > ?`, after)
	var count int
	if err := tx.GetContext(ctx, &count, `SELECT count(*) FROM request`+tailMatch.where(), tailMatch.args...); err != nil {
		return 0, err
	}
	return count, nil
}

// querylessIndexMatch builds a match for a queryless count that filters
// content_type directly so SQLite reads covering index
// idx_request_content_type_id instead of looking up request by rowid.
func querylessIndexMatch(types []string, sources []domain.TrafficSource, asOf *uuid.UUID) trafficMatch {
	var m trafficMatch
	if where := pairSourceCondition(sources); where != "" {
		m.add(where)
	}
	if where, args := exclusionCondition(types); where != "" {
		m.add(where, args...)
	}
	if asOf != nil {
		m.add(`id <= ?`, *asOf)
	}
	return m
}

// trafficCountSQL counts the pairs match selects, up to the bound in its
// last argument, which follows match's arguments.
func trafficCountSQL(match trafficMatch) string {
	return `SELECT count(*) FROM (SELECT 1 FROM request` + match.where() + ` LIMIT ?)`
}

// countFields are the expressions CountTrafficByField counts by, the ones a
// traffic query compares for the same field. A pair with no value has NULL.
var countFields = map[string]string{
	"grpc_status": trafficFields["grpc_status"].column,
	"length":      trafficFields["length"].column,
	"status_code": trafficFields["status_code"].column,
}

// CountTrafficByField counts the pairs that match q by the value of
// q.Field, exactly. Pairs with no value are counted under "". A field it
// cannot count by wraps domain.ErrInvalidCountField; an invalid query or
// exclusion returns a *domain.QueryError.
func (repo *Repository) CountTrafficByField(q domain.TrafficFieldCountQuery) (domain.TrafficFieldCounts, error) {
	return repo.CountTrafficByFieldContext(context.Background(), q)
}

// CountTrafficByFieldContext is CountTrafficByField for a count that stops
// when ctx ends.
func (repo *Repository) CountTrafficByFieldContext(ctx context.Context, q domain.TrafficFieldCountQuery) (domain.TrafficFieldCounts, error) {
	key, ok := countFields[q.Field]
	if !ok {
		return domain.TrafficFieldCounts{}, fmt.Errorf("%w: %q; count by one of %s", domain.ErrInvalidCountField, q.Field, strings.Join(domain.CountFields, ", "))
	}
	match, err := newTrafficMatch(repo.scope(), q.Text, exclusions{q.Exclusion, q.SourceExclusion})
	if err != nil {
		return domain.TrafficFieldCounts{}, err
	}
	if err := repo.indexReadyFor(match); err != nil {
		return domain.TrafficFieldCounts{}, err
	}

	var rows []struct {
		Value sql.NullInt64 `db:"value"`
		Count int           `db:"count"`
	}
	result := domain.TrafficFieldCounts{Counts: []*domain.TrafficFieldCount{}}
	if q.Field == "status_code" && !match.hasQuery && len(match.excludedTypes) == 0 && len(match.excludedSources) == 0 {
		result.Complete, result.AsOf, err = repo.selectUnfilteredStatusCodeCounts(ctx, match, q.AsOf, &rows)
	} else {
		result.Complete, result.AsOf, err = repo.selectGroupedCounts(ctx, match, q.AsOf, &rows, func(match trafficMatch) string {
			return trafficFieldCountSQL(match, key)
		})
	}
	if err != nil {
		return domain.TrafficFieldCounts{}, fmt.Errorf("counting traffic by %s: %w", q.Field, err)
	}
	for _, row := range rows {
		count := &domain.TrafficFieldCount{Count: row.Count}
		if row.Value.Valid {
			count.Value = strconv.FormatInt(row.Value.Int64, 10)
		}
		result.Counts = append(result.Counts, count)
	}
	return result, nil
}

// selectUnfilteredStatusCodeCounts answers an unfiltered status_code count
// from status_code_count when the job is complete and asOf cannot exclude any
// pair, falling back to trafficFieldCountSQL otherwise.
func (repo *Repository) selectUnfilteredStatusCodeCounts(ctx context.Context, match trafficMatch, asOf *uuid.UUID, rows any) (map[domain.JobName]bool, *uuid.UUID, error) {
	var complete map[domain.JobName]bool
	err := repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		var err error
		if complete, err = listCompleteness(tx, match); err != nil {
			return err
		}
		newest, err := newestPairID(ctx, tx)
		if err != nil {
			return err
		}
		if asOf == nil {
			if newest == nil {
				return nil
			}
			asOf = newest
		} else if newest == nil {
			return nil
		}
		if asOf.String() >= newest.String() {
			ready, err := jobComplete(ctx, tx, domain.JobStatusCodeCount)
			if err != nil {
				return err
			}
			if ready {
				return tx.SelectContext(ctx, rows, `SELECT nullif(status_code, -1) AS value, pairs AS count
					FROM status_code_count
					WHERE pairs > 0
					ORDER BY count DESC, value IS NULL, value ASC`)
			}
		}
		match.add(`id <= ?`, *asOf)
		return tx.SelectContext(ctx, rows, trafficFieldCountSQL(match, countFields["status_code"]), match.args...)
	})
	return complete, asOf, err
}

// trafficFieldCountSQL counts the pairs match selects by the value of key,
// most common first, with no value last among equal counts.
func trafficFieldCountSQL(match trafficMatch, key string) string {
	return `SELECT ` + key + ` AS value, count(*) AS count FROM request` + match.where() +
		` GROUP BY value ORDER BY count DESC, value IS NULL, value ASC`
}

// selectGroupedCounts runs the grouped count query builds for match, bounded
// by asOf, into rows, in one read transaction. Without asOf it bounds the
// count by the newest pair and returns that bound, so passing it back counts
// the same pairs; with no pair it returns a nil bound and reads nothing.
func (repo *Repository) selectGroupedCounts(ctx context.Context, match trafficMatch, asOf *uuid.UUID, rows any, query func(trafficMatch) string) (map[domain.JobName]bool, *uuid.UUID, error) {
	var complete map[domain.JobName]bool
	err := repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		var err error
		if complete, err = listCompleteness(tx, match); err != nil {
			return err
		}
		if asOf == nil {
			if asOf, err = newestPairID(ctx, tx); err != nil || asOf == nil {
				return err
			}
		}
		match.add(`id <= ?`, *asOf)
		return tx.SelectContext(ctx, rows, query(match), match.args...)
	})
	return complete, asOf, err
}

// pathWithoutQuery is the stored path up to its first "?", the path
// stream.RequestPath gives a protobuf schema lookup for the same pair.
const pathWithoutQuery = `CASE WHEN instr(path, '?') > 0 THEN substr(path, 1, instr(path, '?') - 1) ELSE path END`

// CountTrafficByPath counts the pairs that match q by origin and by path
// without its query, exactly. An invalid query or exclusion returns a
// *domain.QueryError.
func (repo *Repository) CountTrafficByPath(q domain.TrafficPathCountQuery) (domain.TrafficPathCounts, error) {
	return repo.CountTrafficByPathContext(context.Background(), q)
}

// CountTrafficByPathContext is CountTrafficByPath for a count that stops
// when ctx ends.
func (repo *Repository) CountTrafficByPathContext(ctx context.Context, q domain.TrafficPathCountQuery) (domain.TrafficPathCounts, error) {
	match, err := newTrafficMatch(repo.scope(), q.Text, exclusions{q.Exclusion, q.SourceExclusion})
	if err != nil {
		return domain.TrafficPathCounts{}, err
	}
	if err := repo.indexReadyFor(match); err != nil {
		return domain.TrafficPathCounts{}, err
	}

	var rows []struct {
		Origin string `db:"origin"`
		Path   string `db:"method_path"`
		Count  int    `db:"count"`
	}
	result := domain.TrafficPathCounts{Counts: []*domain.TrafficPathCount{}}
	result.Complete, result.AsOf, err = repo.selectGroupedCounts(ctx, match, q.AsOf, &rows, trafficPathCountSQL)
	if err != nil {
		return domain.TrafficPathCounts{}, fmt.Errorf("counting traffic by path: %w", err)
	}
	for _, row := range rows {
		result.Counts = append(result.Counts, &domain.TrafficPathCount{Origin: row.Origin, Path: row.Path, Count: row.Count})
	}
	return result, nil
}

// trafficPathCountSQL counts the pairs match selects by origin and by path
// without its query, most common first.
func trafficPathCountSQL(match trafficMatch) string {
	return `SELECT scheme || '://' || host AS origin, ` + pathWithoutQuery + ` AS method_path, count(*) AS count FROM request` + match.where() +
		` GROUP BY origin, method_path ORDER BY count DESC, origin ASC, method_path ASC`
}
