package db

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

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

		if err := tx.GetContext(ctx, &result.Count, trafficCountSQL(match), append(match.args, domain.MaxTrafficCount+1)...); err != nil {
			return err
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
	result.Complete, result.AsOf, err = repo.selectGroupedCounts(ctx, match, q.AsOf, &rows, func(match trafficMatch) string {
		return trafficFieldCountSQL(match, key)
	})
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
