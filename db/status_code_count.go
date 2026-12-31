package db

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// Pairs per response status code are kept in status_code_count (migration
// 00055), so unfiltered GET /traffic/count/by-field?field=status_code reads a
// handful of rows instead of scanning every pair. status_code -1 counts pairs
// with no status code (NULL or -1 on request).

// statusCodeCountBatchPairs is how many entries of idx_request_status_code_id
// one batch of the status_code_count job reads. Reading only the covering
// index takes about 2 us per row, so 10,000 rows holds the writer for about
// 20 ms and finishes a 100,000-pair project in about 200 ms.
var statusCodeCountBatchPairs = 10_000

var statusCodeCountJob = jobDefinition{
	name:    domain.JobStatusCodeCount,
	version: 1,
	batch: func(repo *Repository, _ int) (int, bool, error) {
		return repo.CountMissingStatusCodes(statusCodeCountBatchPairs)
	},
	discard: resetStatusCodeCounts,
	reopen: func(tx *sqlx.Tx, _ jobRow) error {
		if err := resetStatusCodeCounts(tx); err != nil {
			return err
		}
		// Reset done and total so reopenJob starts a clean full pass over
		// idx_request_status_code_id instead of mixing old cursor progress
		// with pairs an older binary inserted before the saved cursor.
		_, err := tx.Exec(`UPDATE background_job SET done = 0, total = NULL WHERE name = ?`, domain.JobStatusCodeCount)
		return err
	},
	stale:       statusCodeCountStale,
	rebuildable: true,
}

func resetStatusCodeCounts(tx *sqlx.Tx) error {
	if _, err := tx.Exec(`DELETE FROM status_code_count`); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE status_code_count_scan SET started = 0, status_code = NULL, request_id = NULL WHERE id = 1`)
	return err
}

// statusCodeCountStale reports that an older binary added or deleted pairs
// without updating status_code_count. It runs during reconcileJobs after
// foldPairCount, so pairCount is exact and O(1).
func statusCodeCountStale(tx *sqlx.Tx) (bool, error) {
	var stale bool
	err := tx.Get(&stale, `SELECT
		coalesce((SELECT sum(pairs) FROM status_code_count), 0) <> (`+pairCount+`)
		OR EXISTS (
			SELECT 1 FROM background_job j
			WHERE j.name = ?
			  AND (SELECT max(id) FROM request) IS NOT NULL
			  AND (j.high_water IS NULL OR (SELECT max(id) FROM request) > j.high_water)
		)`, domain.JobStatusCodeCount)
	if err != nil {
		return false, fmt.Errorf("checking status code counts: %w", err)
	}
	return stale, nil
}

// canonicalStatusCode maps request.status_code to its status_code_count key.
// Both NULL and -1 represent a pair with no status code and map to -1.
func canonicalStatusCode(code sql.NullInt64) int64 {
	if !code.Valid || code.Int64 == -1 {
		return -1
	}
	return code.Int64
}

// statusCodeScanState is the job completeness and scan cursor in
// idx_request_status_code_id order (status_code ASC, id ASC, NULLs first).
type statusCodeScanState struct {
	Complete   bool           `db:"complete"`
	Started    bool           `db:"started"`
	StatusCode sql.NullInt64  `db:"status_code"`
	RequestID  sql.NullString `db:"request_id"`
}

func loadStatusCodeScan(tx *sqlx.Tx) (statusCodeScanState, error) {
	var state statusCodeScanState
	err := tx.Get(&state, `SELECT j.complete, s.started, s.status_code, s.request_id
		FROM background_job j
		JOIN status_code_count_scan s ON s.id = 1
		WHERE j.name = ?`, domain.JobStatusCodeCount)
	if errors.Is(err, sql.ErrNoRows) {
		return statusCodeScanState{}, nil
	}
	if err != nil {
		return statusCodeScanState{}, fmt.Errorf("reading status_code_count scan state: %w", err)
	}
	return state, nil
}

// contains reports whether a pair with raw (code, id) has already been
// accounted for in status_code_count. When the job is complete every pair is
// accounted for; when it has not started yet none is; mid-backfill every pair
// at or before the cursor in (status_code ASC, id ASC) order is.
func (s statusCodeScanState) contains(code sql.NullInt64, id uuid.UUID) bool {
	if s.Complete {
		return true
	}
	if !s.Started {
		return false
	}
	idStr := id.String()
	if !s.StatusCode.Valid {
		return !code.Valid && idStr <= s.RequestID.String
	}
	if !code.Valid {
		return true
	}
	if code.Int64 != s.StatusCode.Int64 {
		return code.Int64 < s.StatusCode.Int64
	}
	return idStr <= s.RequestID.String
}

func addStatusCodeDelta(tx *sqlx.Tx, code int64, delta int) error {
	if delta == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO status_code_count (status_code, pairs) VALUES (?, ?)
		ON CONFLICT (status_code) DO UPDATE SET pairs = pairs + excluded.pairs`, code, delta)
	if err != nil {
		return fmt.Errorf("updating status_code_count for %d: %w", code, err)
	}
	return nil
}

// countInsertedRequestStatus counts a newly inserted request row (whose raw
// status_code defaults to -1) when its position is already covered by
// status_code_count.
func countInsertedRequestStatus(tx *sqlx.Tx, id uuid.UUID) error {
	scan, err := loadStatusCodeScan(tx)
	if err != nil {
		return err
	}
	if !scan.contains(sql.NullInt64{Int64: -1, Valid: true}, id) {
		return nil
	}
	return addStatusCodeDelta(tx, -1, 1)
}

// updateStatusCodeCount updates status_code_count when InsertResponse changes
// a pair's raw status_code from before to after.
func updateStatusCodeCount(tx *sqlx.Tx, id uuid.UUID, before, after sql.NullInt64) error {
	scan, err := loadStatusCodeScan(tx)
	if err != nil {
		return err
	}
	beforeIn := scan.contains(before, id)
	afterIn := scan.contains(after, id)
	beforeKey := canonicalStatusCode(before)
	afterKey := canonicalStatusCode(after)
	if beforeIn && afterIn && beforeKey == afterKey {
		return nil
	}
	if beforeIn {
		if err := addStatusCodeDelta(tx, beforeKey, -1); err != nil {
			return err
		}
	}
	if afterIn {
		if err := addStatusCodeDelta(tx, afterKey, 1); err != nil {
			return err
		}
	}
	return nil
}

// uncountDeletedStatusCodes subtracts the pairs in temp.deleting that are
// accounted for in status_code_count. Call it in the delete transaction before
// deleting the request rows.
func uncountDeletedStatusCodes(tx *sqlx.Tx) error {
	scan, err := loadStatusCodeScan(tx)
	if err != nil {
		return err
	}
	if !scan.Complete && !scan.Started {
		return nil
	}
	var where string
	var args []any
	if !scan.Complete {
		if !scan.StatusCode.Valid {
			where = ` WHERE r.status_code IS NULL AND r.id <= ?`
			args = []any{scan.RequestID.String}
		} else {
			where = ` WHERE r.status_code IS NULL OR r.status_code < ? OR (r.status_code = ? AND r.id <= ?)`
			args = []any{scan.StatusCode.Int64, scan.StatusCode.Int64, scan.RequestID.String}
		}
	}
	query := `WITH deleted(status_code, pairs) AS (
			SELECT coalesce(r.status_code, -1), count(*)
			FROM temp.deleting d
			JOIN request r ON r.id = d.id` + where + `
			GROUP BY coalesce(r.status_code, -1)
		)
		UPDATE status_code_count SET pairs = status_code_count.pairs - deleted.pairs
		FROM deleted
		WHERE status_code_count.status_code = deleted.status_code`
	if _, err := tx.Exec(query, args...); err != nil {
		return fmt.Errorf("taking deleted pairs off status_code_count: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM status_code_count WHERE pairs <= 0`); err != nil {
		return fmt.Errorf("cleaning zero status_code_count rows: %w", err)
	}
	return nil
}

// CountMissingStatusCodes runs one batch of the status_code_count background
// job: it reads up to maxPairs entries from idx_request_status_code_id after
// the saved cursor, adds their counts to status_code_count, and saves the new
// cursor in one transaction.
func (repo *Repository) CountMissingStatusCodes(maxPairs int) (int, bool, error) {
	repo.jobMu.Lock()
	defer repo.jobMu.Unlock()

	type indexRow struct {
		StatusCode sql.NullInt64 `db:"status_code"`
		ID         string        `db:"id"`
	}

	var processed int
	var remaining bool
	err := repo.inTx(func(tx *sqlx.Tx) error {
		job, err := loadJob(tx, domain.JobStatusCodeCount)
		if err != nil {
			return fmt.Errorf("reading the status_code_count job: %w", err)
		}
		if job.Complete {
			return nil
		}
		var cursor struct {
			Started    bool           `db:"started"`
			StatusCode sql.NullInt64  `db:"status_code"`
			RequestID  sql.NullString `db:"request_id"`
		}
		if err := tx.Get(&cursor, `SELECT started, status_code, request_id FROM status_code_count_scan WHERE id = 1`); err != nil {
			return fmt.Errorf("reading status_code_count cursor: %w", err)
		}

		var rows []indexRow
		need := maxPairs + 1
		switch {
		case !cursor.Started:
			err = tx.Select(&rows, `SELECT status_code, id FROM request ORDER BY status_code ASC, id ASC LIMIT ?`, need)
		case !cursor.StatusCode.Valid:
			err = tx.Select(&rows, `SELECT status_code, id FROM request WHERE status_code IS NULL AND id > ? ORDER BY id ASC LIMIT ?`, cursor.RequestID.String, need)
			if err == nil && len(rows) < need {
				var more []indexRow
				err = tx.Select(&more, `SELECT status_code, id FROM request WHERE status_code IS NOT NULL ORDER BY status_code ASC, id ASC LIMIT ?`, need-len(rows))
				rows = append(rows, more...)
			}
		default:
			err = tx.Select(&rows, `SELECT status_code, id FROM request WHERE (status_code, id) > (?, ?) ORDER BY status_code ASC, id ASC LIMIT ?`,
				cursor.StatusCode.Int64, cursor.RequestID.String, need)
		}
		if err != nil {
			return fmt.Errorf("scanning status codes: %w", err)
		}

		remaining = len(rows) > maxPairs
		if remaining {
			rows = rows[:maxPairs]
		}
		deltas := map[int64]int{}
		for _, row := range rows {
			deltas[canonicalStatusCode(row.StatusCode)]++
		}
		keys := slices.Sorted(maps.Keys(deltas))
		for _, code := range keys {
			if err := addStatusCodeDelta(tx, code, deltas[code]); err != nil {
				return err
			}
		}

		if remaining {
			last := rows[len(rows)-1]
			if _, err := tx.Exec(`UPDATE status_code_count_scan SET started = 1, status_code = ?, request_id = ? WHERE id = 1`,
				last.StatusCode, last.ID); err != nil {
				return fmt.Errorf("saving status_code_count cursor: %w", err)
			}
		} else {
			if _, err := tx.Exec(`UPDATE status_code_count_scan SET started = 0, status_code = NULL, request_id = NULL WHERE id = 1`); err != nil {
				return fmt.Errorf("clearing status_code_count cursor: %w", err)
			}
		}

		processed = len(rows)
		return advanceJob(tx, domain.JobStatusCodeCount, processed, remaining)
	})
	if err != nil {
		return 0, false, fmt.Errorf("counting status codes: %w", err)
	}
	return processed, remaining, nil
}
