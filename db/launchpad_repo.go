package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"roci.dev/fracdex"
)

var _ domain.LaunchpadRepository = (*Repository)(nil)

// dbLaunchpad represents a launchpad as stored in the database.
type dbLaunchpad struct {
	ID          uuid.UUID `db:"id"`          // Unique identifier for the launchpad.
	Description string    `db:"description"` // Description of the launchpad.
	Name        string    `db:"name"`        // Name of the launchpad.

	EntryCount      int            `db:"entry_count"`       // Number of linked request/response pairs.
	NewestRequestID sql.NullString `db:"newest_request_id"` // Request id of the newest entry; NULL if none.
	LastStatusCode  sql.NullInt64  `db:"last_status_code"`  // Newest entry's status code; NULL if none.
	HostsJSON       string         `db:"hosts_json"`        // JSON array of distinct lowercased non-empty hosts.
}

// dbLaunchpadEntry is a launchpad entry's summary with its name in the
// launchpad.
type dbLaunchpadEntry struct {
	dbRequestResponseSummary
	Name string `db:"entry_name"`
}

// toDomainLaunchpad converts a dbLaunchpad to a domain.Launchpad.
func toDomainLaunchpad(dbLaunchpad *dbLaunchpad) (*domain.Launchpad, error) {
	hosts := []string{}
	if dbLaunchpad.HostsJSON != "" {
		if err := json.Unmarshal([]byte(dbLaunchpad.HostsJSON), &hosts); err != nil {
			return nil, fmt.Errorf("decoding launchpad %s hosts: %w", dbLaunchpad.ID, err)
		}
		if hosts == nil {
			hosts = []string{}
		}
	}
	launchpad := &domain.Launchpad{
		ID:          dbLaunchpad.ID,
		Description: dbLaunchpad.Description,
		Name:        dbLaunchpad.Name,
		EntryCount:  dbLaunchpad.EntryCount,
		Hosts:       hosts,
	}
	if dbLaunchpad.LastStatusCode.Valid {
		code := int(dbLaunchpad.LastStatusCode.Int64)
		launchpad.LastStatusCode = &code
	}
	return launchpad, nil
}

// launchpadSummarySQL returns a single SQLite aggregate statement that selects
// launchpad summaries with entry_count, last_status_code, and hosts_json.
// The newest entry is the newest by capture, the greatest request id, whatever
// its place in entry order. Because the outer query has exactly one max()
// aggregate and launchpad_hosts has at most one row per launchpad, SQLite takes
// the bare r.status_code from the row that holds MAX(r.id) without multiplying
// rows. A newest entry with no response (status_code -1 or NULL) gives NULL;
// the query does not fall back to an older entry. Distinct non-empty hosts are
// lowercased and ordered by entry count descending, newest entry descending,
// then alphabetically.
func launchpadSummarySQL(single bool) string {
	trimmedHost := `TRIM(r.host, ' ' || CHAR(9, 10, 13))`
	hostFilter := `WHERE ` + trimmedHost + ` != ''`
	outerSuffix := ` GROUP BY l.id ORDER BY l.id ASC`
	if single {
		hostFilter = `WHERE lr.launchpad_id = ?1 AND ` + trimmedHost + ` != ''`
		outerSuffix = ` WHERE l.id = ?1 GROUP BY l.id`
	}
	return `WITH host_counts AS (
		SELECT
			lr.launchpad_id,
			LOWER(` + trimmedHost + `) AS host,
			COUNT(*) AS host_count,
			MAX(r.id) AS newest_request_id
		FROM launchpad_request lr
		JOIN request r ON r.id = lr.request_id
		` + hostFilter + `
		GROUP BY lr.launchpad_id, LOWER(` + trimmedHost + `)
	),
	launchpad_hosts AS (
		SELECT
			launchpad_id,
			json_group_array(host ORDER BY host_count DESC, newest_request_id DESC, host ASC) AS hosts_json
		FROM host_counts
		GROUP BY launchpad_id
	)
	SELECT
		l.id, l.name, l.description,
		COUNT(r.id) AS entry_count,
		MAX(r.id) AS newest_request_id,
		CASE WHEN r.status_code > 0 THEN r.status_code END AS last_status_code,
		COALESCE(lh.hosts_json, '[]') AS hosts_json
	FROM launchpad l
	LEFT JOIN launchpad_request lr ON lr.launchpad_id = l.id
	LEFT JOIN request r ON r.id = lr.request_id
	LEFT JOIN launchpad_hosts lh ON lh.launchpad_id = l.id` + outerSuffix
}

// GetLaunchpads retrieves all launchpads with their entry summaries.
func (repo *Repository) GetLaunchpads() ([]*domain.Launchpad, error) {
	var dbLaunchpads []*dbLaunchpad
	err := repo.reader.Select(&dbLaunchpads, launchpadSummarySQL(false))
	if err != nil {
		return nil, fmt.Errorf("getting launchpads: %w", err)
	}

	domainLaunchpads := make([]*domain.Launchpad, len(dbLaunchpads))
	for i, dbLp := range dbLaunchpads {
		lp, err := toDomainLaunchpad(dbLp)
		if err != nil {
			return nil, err
		}
		domainLaunchpads[i] = lp
	}
	return domainLaunchpads, nil
}

// GetLaunchpad retrieves one launchpad by id with its entry summary.
func (repo *Repository) GetLaunchpad(id uuid.UUID) (*domain.Launchpad, error) {
	var launchpad dbLaunchpad
	if err := repo.reader.Get(&launchpad, launchpadSummarySQL(true), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.ErrLaunchpadNotFound
		}
		return nil, fmt.Errorf("getting launchpad %s: %w", id, err)
	}
	return toDomainLaunchpad(&launchpad)
}

// CreateLaunchpad creates a new launchpad in the database.
func (repo *Repository) CreateLaunchpad(name string, description string) (uuid.UUID, error) {
	launchpadUUID, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, fmt.Errorf("generating uuid: %w", err)
	}

	query := `INSERT INTO launchpad(id, description, name) VALUES (?,?,?)`

	_, err = repo.writer.Exec(query, launchpadUUID, description, name)
	if err != nil {
		return uuid.Nil, fmt.Errorf("creating new launchpad %s: %w", name, err)
	}

	return launchpadUUID, nil
}

// UpdateLaunchpad updates an existing launchpad in the database.
func (repo *Repository) UpdateLaunchpad(launchpadID uuid.UUID, name, description *string) error {
	query := `UPDATE launchpad SET name = COALESCE(?, name), description = COALESCE(?, description) WHERE id = ?`

	result, err := repo.writer.Exec(query, name, description, launchpadID)
	if err != nil {
		return fmt.Errorf("updating launchpad: %w", err)
	}

	return changedRow(result, domain.ErrLaunchpadNotFound)
}

// DeleteLaunchpad removes a launchpad from the database.
// It does not check for pending launches; clients call the Proxy method of
// the same name, which refuses a pending launch's pair (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
func (repo *Repository) DeleteLaunchpad(launchpadID uuid.UUID) error {
	query := `DELETE FROM launchpad WHERE id = ?`

	result, err := repo.writer.Exec(query, launchpadID)
	if err != nil {
		return fmt.Errorf("deleting launchpad %s: %w", launchpadID, err)
	}

	return changedRow(result, fmt.Errorf("no launchpad with id %s", launchpadID))
}

// GetLaunchpadRequests retrieves the requests linked to a launchpad that
// match trafficQuery and are not hidden by exclusion, in the orderBy order
// that ListTraffic uses, or in entry order (docs/adr/2026-10-18-launchpad-entry-order-is-a-fractional-key-on-the-link.md) when orderBy is empty, with the
// completeness of each background job the answer depends on, as ListTraffic
// reports it. Each item's EntryName is its name in this launchpad. The read
// is the launchpad's membership plus the translated traffic query and the
// exclusion. An invalid query, exclusion or orderBy
// returns a *domain.QueryError.
func (repo *Repository) GetLaunchpadRequests(id uuid.UUID, trafficQuery string, exclusion []string, orderBy string) ([]*domain.RequestResponseSummary, map[domain.JobName]bool, error) {
	return repo.GetLaunchpadRequestsContext(context.Background(), id, trafficQuery, exclusion, orderBy)
}

// GetLaunchpadRequestsContext is GetLaunchpadRequests for a read that stops
// when ctx ends.
func (repo *Repository) GetLaunchpadRequestsContext(ctx context.Context, id uuid.UUID, trafficQuery string, exclusion []string, orderBy string) ([]*domain.RequestResponseSummary, map[domain.JobName]bool, error) {
	order := `(SELECT position FROM launchpad_request WHERE request_id = request.id AND launchpad_id = ?)`
	orderArgs := []any{id}
	if strings.TrimSpace(orderBy) != "" {
		orderArgs = nil
		sort, err := parseTrafficOrderBy(orderBy)
		if err != nil {
			return nil, nil, err
		}
		order = sort.order()
	}
	matching, err := newTrafficMatch(repo.scope(), trafficQuery, exclusions{types: exclusion})
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("getting launchpad requests: %w", err)
	}
	if err := repo.indexReadyFor(matching); err != nil {
		return nil, nil, err
	}
	match := trafficMatch{sitemap: matching.sitemap, text: matching.text}
	match.add(launchpadMember, id)
	match.conditions = append(match.conditions, matching.conditions...)
	match.args = append(match.args, matching.args...)
	query := `SELECT ` + trafficSummaryColumns + `,
		(SELECT name FROM launchpad_request WHERE request_id = request.id AND launchpad_id = ?) AS entry_name` +
		trafficSummarySource + match.where() + ` ORDER BY ` + order
	args := slices.Concat([]any{id}, match.args, orderArgs)

	var dbRequests []*dbLaunchpadEntry
	var jobs map[domain.JobName]bool
	var matchedByID map[uuid.UUID][]string
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		read, err := listCompleteness(tx, match)
		if err != nil {
			return err
		}
		jobs = read
		if err := tx.SelectContext(ctx, &dbRequests, query, args...); err != nil {
			return err
		}
		if matching.provenance.hasAny() && len(dbRequests) > 0 {
			pageRows := make([]provenancePageRow, len(dbRequests))
			for i, dbReq := range dbRequests {
				pageRows[i] = provenancePageRow{
					id:       dbReq.ID,
					metadata: dbReq.derivedMetadata(),
				}
			}
			matchedByID, err = computeMatchedIn(ctx, tx, matching.provenance, pageRows, jobs)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("getting launchpad requests: %w", err)
	}

	domainRequests := make([]*domain.RequestResponseSummary, len(dbRequests))
	for i, dbReq := range dbRequests {
		item := toDomainRequestResponseSummary(&dbReq.dbRequestResponseSummary)
		item.EntryName = dbReq.Name
		if matchedByID != nil {
			item.MatchedIn = matchedByID[item.ID]
		}
		domainRequests[i] = item
	}
	return domainRequests, jobs, nil
}

// SearchLaunchpadEntries runs trafficQuery over every launchpad's entries in
// one query and returns the matching pair ids per launchpad id, in each
// launchpad's entry order. Launchpads without a match are absent, and a pair
// linked to several launchpads appears under each. An invalid query returns a
// *domain.QueryError positioned in trafficQuery as typed.
func (repo *Repository) SearchLaunchpadEntries(trafficQuery string) (map[uuid.UUID][]uuid.UUID, error) {
	return repo.SearchLaunchpadEntriesContext(context.Background(), trafficQuery)
}

// SearchLaunchpadEntriesContext is SearchLaunchpadEntries for a read that
// stops when ctx ends.
func (repo *Repository) SearchLaunchpadEntriesContext(ctx context.Context, trafficQuery string) (map[uuid.UUID][]uuid.UUID, error) {
	matching, err := newTrafficMatch(repo.scope(), trafficQuery, exclusions{})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("searching launchpad entries: %w", err)
	}
	if err := repo.indexReadyFor(matching); err != nil {
		return nil, fmt.Errorf("searching launchpad entries: %w", err)
	}

	var query string
	var args []any
	if len(matching.conditions) == 0 {
		query = `SELECT launchpad_id, request_id FROM launchpad_request ORDER BY launchpad_id, position`
	} else {
		match := trafficMatch{sitemap: matching.sitemap, text: matching.text}
		match.add(launchpadLinks.anyMember())
		match.conditions = append(match.conditions, matching.conditions...)
		match.args = append(match.args, matching.args...)
		// Materialize the matching pair ids once so a pair linked to several
		// launchpads is evaluated once, then fan out to every launchpad that
		// holds it in entry order.
		query = `WITH hit(id) AS MATERIALIZED (
			SELECT request.id FROM request` + match.where() + `
		)
		SELECT l.launchpad_id, l.request_id
		FROM launchpad_request l
		JOIN hit ON hit.id = l.request_id
		ORDER BY l.launchpad_id, l.position`
		args = match.args
	}

	var rows []struct {
		LaunchpadID uuid.UUID `db:"launchpad_id"`
		RequestID   uuid.UUID `db:"request_id"`
	}
	if err := repo.reader.SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("searching launchpad entries: %w", err)
	}

	matches := make(map[uuid.UUID][]uuid.UUID)
	for _, row := range rows {
		matches[row.LaunchpadID] = append(matches[row.LaunchpadID], row.RequestID)
	}
	return matches, nil
}

// LinkRequestToLaunchpad makes the request the launchpad's last entry. It
// returns domain.ErrLaunchpadAlreadyLinked, and leaves the entry in its place,
// if the request is already an entry.
func (repo *Repository) LinkRequestToLaunchpad(requestID uuid.UUID, launchpadID uuid.UUID) error {
	err := repo.inTx(func(tx *sqlx.Tx) error {
		var linked int
		err := tx.Get(&linked, `SELECT count(*) FROM launchpad_request WHERE request_id = ? AND launchpad_id = ?`, requestID, launchpadID)
		if err != nil {
			return err
		}
		if linked > 0 {
			return domain.ErrLaunchpadAlreadyLinked
		}
		keys, err := keysAfterLastEntry(tx, launchpadID, 1)
		if err != nil {
			return err
		}
		return insertEntries(tx, launchpadID, []uuid.UUID{requestID}, keys, nil)
	})
	if errors.Is(err, domain.ErrLaunchpadAlreadyLinked) {
		return err
	}
	if err != nil {
		return fmt.Errorf("linking request with launchpad: %w", err)
	}
	return nil
}

// keysAfterLastEntry returns n ascending entry-order keys (docs/adr/2026-10-18-launchpad-entry-order-is-a-fractional-key-on-the-link.md) that
// place new entries after the launchpad's last entry. It reads the last key
// in tx, so the caller inserts the keys in the same transaction.
func keysAfterLastEntry(tx *sqlx.Tx, launchpadID uuid.UUID, n int) ([]string, error) {
	var last sql.NullString
	err := tx.Get(&last, `SELECT max(position) FROM launchpad_request WHERE launchpad_id = ?`, launchpadID)
	if err != nil {
		return nil, fmt.Errorf("reading the last entry of launchpad %s: %w", launchpadID, err)
	}
	return keysBetween(last.String, "", n)
}

// keysBetween returns n ascending entry-order keys between previous and
// next. An empty previous is before every key, and an empty next is after
// every key.
func keysBetween(previous, next string, n int) ([]string, error) {
	keys, err := fracdex.NKeysBetween(previous, next, uint(n))
	if err != nil {
		return nil, fmt.Errorf("generating entry order keys: %w", err)
	}
	return keys, nil
}

// insertEntries links each of requestIDs to the launchpad with the
// entry-order key of the same index in keys. An entry takes its name from
// names, which moved entries bring with them; one that is not in names is
// named after its pair's path.
func insertEntries(tx *sqlx.Tx, launchpadID uuid.UUID, requestIDs []uuid.UUID, keys []string, names map[uuid.UUID]string) error {
	insert, err := tx.Prepare(`INSERT INTO launchpad_request (request_id, launchpad_id, position, name)
		VALUES (?1, ?2, ?3, coalesce(?4, (SELECT path FROM request WHERE id = ?1), ''))`)
	if err != nil {
		return err
	}
	defer insert.Close()
	for i, id := range requestIDs {
		name, named := names[id]
		if _, err := insert.Exec(id, launchpadID, keys[i], sql.NullString{String: name, Valid: named}); err != nil {
			return err
		}
	}
	return nil
}

// UnlinkRequestFromLaunchpad removes the association between a request and a
// launchpad. It returns domain.ErrLaunchpadNotLinked if there is none.
// It does not check for pending launches; clients call the Proxy method of
// the same name, which refuses a pending launch's pair (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
func (repo *Repository) UnlinkRequestFromLaunchpad(requestID uuid.UUID, launchpadID uuid.UUID) error {
	query := `DELETE FROM launchpad_request WHERE request_id = ? AND launchpad_id = ?`

	result, err := repo.writer.Exec(query, requestID, launchpadID)
	if err != nil {
		return fmt.Errorf("unlinking request %s from launchpad %s: %w", requestID, launchpadID, err)
	}
	return changedRow(result, domain.ErrLaunchpadNotLinked)
}

// RenameLaunchpadEntry sets the name of the pair's entry in one launchpad. It
// returns domain.ErrLaunchpadNotLinked if there is no such entry.
func (repo *Repository) RenameLaunchpadEntry(launchpadID, requestID uuid.UUID, name string) error {
	query := `UPDATE launchpad_request SET name = ? WHERE launchpad_id = ? AND request_id = ?`

	result, err := repo.writer.Exec(query, name, launchpadID, requestID)
	if err != nil {
		return fmt.Errorf("renaming entry %s of launchpad %s: %w", requestID, launchpadID, err)
	}
	return changedRow(result, domain.ErrLaunchpadNotLinked)
}

// MoveLaunchpadEntries moves entries in one transaction, as
// domain.LaunchpadRepository describes. The moved links are deleted from the
// source and inserted into the target, names included, with new keys between
// the keys of the target's entry before BeforeID and BeforeID, or after its
// last entry. It
// does not check for pending launches; Proxy.MoveLaunchpadEntries does
// (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
func (repo *Repository) MoveLaunchpadEntries(move domain.LaunchpadMove) ([]uuid.UUID, error) {
	var moved []uuid.UUID
	err := repo.inTx(func(tx *sqlx.Tx) error {
		query, args, err := sqlx.In(`SELECT count(*) FROM launchpad WHERE id IN (?)`, []uuid.UUID{move.SourceID, move.TargetID})
		if err != nil {
			return err
		}
		var exists int
		if err := tx.Get(&exists, tx.Rebind(query), args...); err != nil {
			return err
		}
		if want := len(slices.Compact([]uuid.UUID{move.SourceID, move.TargetID})); exists != want {
			return domain.ErrLaunchpadNotFound
		}
		requested := slices.Clone(move.RequestIDs)
		slices.SortFunc(requested, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		requested = slices.Compact(requested)
		if len(requested) == 0 {
			return nil
		}
		query, args, err = sqlx.In(`SELECT request_id, name FROM launchpad_request WHERE launchpad_id = ? AND request_id IN (?) ORDER BY position`, move.SourceID, requested)
		if err != nil {
			return err
		}
		var links []struct {
			RequestID uuid.UUID `db:"request_id"`
			Name      string    `db:"name"`
		}
		if err := tx.Select(&links, tx.Rebind(query), args...); err != nil {
			return err
		}
		names := make(map[uuid.UUID]string, len(links))
		for _, link := range links {
			moved = append(moved, link.RequestID)
			names[link.RequestID] = link.Name
		}
		if len(moved) != len(requested) {
			return domain.ErrLaunchpadNotLinked
		}
		if move.TargetID != move.SourceID {
			query, args, err = sqlx.In(`SELECT count(*) FROM launchpad_request WHERE launchpad_id = ? AND request_id IN (?)`, move.TargetID, moved)
			if err != nil {
				return err
			}
			var held int
			if err := tx.Get(&held, tx.Rebind(query), args...); err != nil {
				return err
			}
			if held > 0 {
				return domain.ErrLaunchpadAlreadyLinked
			}
		}
		query, args, err = sqlx.In(`DELETE FROM launchpad_request WHERE launchpad_id = ? AND request_id IN (?)`, move.SourceID, moved)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(tx.Rebind(query), args...); err != nil {
			return err
		}
		// The moved links are gone now, so keysForPlacement also refuses a
		// BeforeID that is itself moved: it is no longer an entry of the
		// target. A moved BeforeID that the target also holds was refused
		// above as already linked.
		keys, err := keysForPlacement(tx, move.TargetID, move.BeforeID, len(moved))
		if err != nil {
			return err
		}
		return insertEntries(tx, move.TargetID, moved, keys, names)
	})
	if err != nil {
		return nil, fmt.Errorf("moving launchpad entries: %w", err)
	}
	return moved, nil
}

// keysForPlacement returns n ascending entry-order keys (docs/adr/2026-10-18-launchpad-entry-order-is-a-fractional-key-on-the-link.md) that place
// new entries just before the launchpad's entry beforeID, or after its last
// entry when beforeID is uuid.Nil. It returns domain.ErrInvalidPlacement if
// beforeID is not an entry, so a caller that deletes the moved links first
// gets it for a beforeID that is itself moved. The caller inserts the keys in tx.
func keysForPlacement(tx *sqlx.Tx, launchpadID, beforeID uuid.UUID, n int) ([]string, error) {
	if beforeID == uuid.Nil {
		return keysAfterLastEntry(tx, launchpadID, n)
	}
	var before string
	err := tx.Get(&before, `SELECT position FROM launchpad_request WHERE launchpad_id = ? AND request_id = ?`, launchpadID, beforeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrInvalidPlacement
	}
	if err != nil {
		return nil, fmt.Errorf("reading the entry to place before: %w", err)
	}
	var previous sql.NullString
	err = tx.Get(&previous, `SELECT max(position) FROM launchpad_request WHERE launchpad_id = ? AND position < ?`, launchpadID, before)
	if err != nil {
		return nil, fmt.Errorf("reading the entry before %s: %w", beforeID, err)
	}
	return keysBetween(previous.String, before, n)
}
