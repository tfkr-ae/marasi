package db

import (
	"context"
	"database/sql"
	"io/fs"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// scannedStatusCodeCounts computes the exact status_code counts by scanning
// request directly: the oracle status_code_count and CountTrafficByField must
// match.
func scannedStatusCodeCounts(t *testing.T, q sqlx.Queryer, asOf *uuid.UUID) []domain.TrafficFieldCount {
	t.Helper()
	query := `SELECT nullif(status_code, -1) AS value, count(*) AS count FROM request`
	var args []any
	if asOf != nil {
		query += ` WHERE id <= ?`
		args = append(args, *asOf)
	}
	query += ` GROUP BY value ORDER BY count DESC, value IS NULL, value ASC`
	var rows []struct {
		Value sql.NullInt64 `db:"value"`
		Count int           `db:"count"`
	}
	if err := sqlx.Select(q, &rows, query, args...); err != nil {
		t.Fatalf("scanning status code counts: %v", err)
	}
	out := make([]domain.TrafficFieldCount, 0, len(rows))
	for _, row := range rows {
		c := domain.TrafficFieldCount{Count: row.Count}
		if row.Value.Valid {
			c.Value = strconv.FormatInt(row.Value.Int64, 10)
		}
		out = append(out, c)
	}
	return out
}

// storedStatusCodeCounts reads status_code_count directly so tests can prove
// the stored table itself matches a full scan, not just the fallback path.
func storedStatusCodeCounts(t *testing.T, q sqlx.Queryer) []domain.TrafficFieldCount {
	t.Helper()
	var rows []struct {
		Value sql.NullInt64 `db:"value"`
		Count int           `db:"count"`
	}
	err := sqlx.Select(q, &rows, `SELECT nullif(status_code, -1) AS value, pairs AS count
		FROM status_code_count
		WHERE pairs > 0
		ORDER BY count DESC, value IS NULL, value ASC`)
	if err != nil {
		t.Fatalf("reading status_code_count: %v", err)
	}
	out := make([]domain.TrafficFieldCount, 0, len(rows))
	for _, row := range rows {
		c := domain.TrafficFieldCount{Count: row.Count}
		if row.Value.Valid {
			c.Value = strconv.FormatInt(row.Value.Int64, 10)
		}
		out = append(out, c)
	}
	return out
}

// assertStatusCodeCountsEqual checks that both CountTrafficByField and (when
// the status_code_count job is complete) the status_code_count table match a
// full scan of request.
func assertStatusCodeCountsEqual(t *testing.T, repo *Repository, label string) {
	t.Helper()
	want := scannedStatusCodeCounts(t, repo.reader, nil)
	got, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Field: "status_code"})
	if err != nil {
		t.Fatalf("%s: CountTrafficByField: %v", label, err)
	}
	if !slices.Equal(fieldCounts(got), want) {
		t.Fatalf("%s: CountTrafficByField\nwanted:\n%+v\ngot:\n%+v", label, want, fieldCounts(got))
	}
	if jobState(t, repo, domain.JobStatusCodeCount).Complete {
		stored := storedStatusCodeCounts(t, repo.reader)
		if !slices.Equal(stored, want) {
			t.Fatalf("%s: stored status_code_count\nwanted:\n%+v\ngot:\n%+v", label, want, stored)
		}
	}
}

func runStatusCodeCountJob(t *testing.T, repo *Repository, batchSize int) int {
	t.Helper()
	total := 0
	for remaining := true; remaining; {
		n, more, err := repo.CountMissingStatusCodes(batchSize)
		if err != nil {
			t.Fatalf("CountMissingStatusCodes: %v", err)
		}
		total += n
		remaining = more
	}
	return total
}

func TestStatusCodeCount_MaintainedAcrossLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("should match a full scan across captures, response edits, bulk deletes and reopen", func(t *testing.T) {
		_, repo := fileProject(t)
		defer func() {
			if repo != nil {
				repo.Close()
			}
		}()

		if !jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count complete on a new project")
		}
		assertStatusCodeCountsEqual(t, repo, "empty project")

		// Captures: in-flight (-1), normal status codes, and status_code 0 (NULL).
		a := insertTraffic(t, repo, "GET", "example.com", "/a")
		b := insertTraffic(t, repo, "GET", "example.com", "/b")
		c := insertTraffic(t, repo, "GET", "example.com", "/c")
		d := insertTraffic(t, repo, "GET", "example.com", "/d")
		e := insertTraffic(t, repo, "GET", "example.com", "/e")
		assertStatusCodeCountsEqual(t, repo, "after in-flight inserts")

		insertTrafficResponse(t, repo, a, 200)
		insertTrafficResponse(t, repo, b, 200)
		insertTrafficResponse(t, repo, c, 404)
		insertTrafficResponse(t, repo, d, 500)
		// Leave e in-flight (-1).
		assertStatusCodeCountsEqual(t, repo, "after initial responses")

		// Edits: change status code, clear to NULL (StatusCode: 0), no-op same status,
		// and restore from NULL to a code.
		insertTrafficResponse(t, repo, b, 404)
		assertStatusCodeCountsEqual(t, repo, "after 200 -> 404 edit")
		insertTrafficResponse(t, repo, c, 0)
		assertStatusCodeCountsEqual(t, repo, "after 404 -> NULL edit")
		insertTrafficResponse(t, repo, c, 0)
		assertStatusCodeCountsEqual(t, repo, "after NULL -> NULL no-op")
		insertTrafficResponse(t, repo, c, 201)
		assertStatusCodeCountsEqual(t, repo, "after NULL -> 201 edit")
		insertTrafficResponse(t, repo, a, 200)
		assertStatusCodeCountsEqual(t, repo, "after 200 -> 200 no-op")

		// as_of bounds: older as_of must not leak newer pairs; newest/future as_of uses stored counts.
		for name, asOf := range map[string]uuid.UUID{
			"older as_of":  c,
			"newest as_of": e,
			"future as_of": uuid.Must(uuid.NewV7()),
		} {
			want := scannedStatusCodeCounts(t, repo.reader, &asOf)
			got, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Field: "status_code", AsOf: &asOf})
			if err != nil {
				t.Fatalf("%s: CountTrafficByField: %v", name, err)
			}
			if !slices.Equal(fieldCounts(got), want) {
				t.Fatalf("%s:\nwanted:\n%+v\ngot:\n%+v", name, want, fieldCounts(got))
			}
			if got.AsOf == nil || *got.AsOf != asOf {
				t.Fatalf("%s: as_of = %v, want %s", name, got.AsOf, asOf)
			}
		}

		// Bulk delete by IDs and by query.
		if _, err := repo.DeleteTraffic(idSelection(b, e)); err != nil {
			t.Fatalf("DeleteTraffic by id: %v", err)
		}
		assertStatusCodeCountsEqual(t, repo, "after delete by id")

		if _, err := repo.DeleteTraffic(domain.Selection{Query: &domain.SelectionQuery{Text: `status_code >= 500`, AsOf: e}}); err != nil {
			t.Fatalf("DeleteTraffic by query: %v", err)
		}
		assertStatusCodeCountsEqual(t, repo, "after delete by query")

		// Close and reopen: job stays complete and counts match.
		repo = reopenProject(t, repo)
		if !jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count complete after clean reopen")
		}
		assertStatusCodeCountsEqual(t, repo, "after reopen")

		// Delete everything remaining.
		if _, err := repo.DeleteTraffic(idSelection(a, c)); err != nil {
			t.Fatalf("DeleteTraffic remaining: %v", err)
		}
		assertStatusCodeCountsEqual(t, repo, "after deleting all pairs")
	})
}

func TestStatusCodeCount_BackfillAndConcurrency(t *testing.T) {
	t.Parallel()

	t.Run("should backfill an older project in batches without blocking open, staying exact across concurrent writes and reopen", func(t *testing.T) {
		path, repo := fileProject(t)
		defer func() {
			if repo != nil {
				repo.Close()
			}
		}()

		// Seed a variety of status codes including NULL, -1, 200, 302, 404, 500.
		var ids []uuid.UUID
		for _, code := range []int{-1, 0, -1, 0, 200, 200, 302, 404, 500, 500} {
			id := insertTraffic(t, repo, "GET", "example.com", "/seed")
			ids = append(ids, id)
			if code != -1 {
				insertTrafficResponse(t, repo, id, code)
			}
		}

		// Roll back migration 00055 to simulate an older project created before status_code_count.
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("migrations fs: %v", err)
		}
		provider, err := newMigrationProvider(repo.writer.DB, migrationsFS)
		if err == nil {
			_, err = provider.DownTo(context.Background(), 54)
		}
		if err != nil {
			t.Fatalf("rolling back to version 54: %v", err)
		}
		if _, err := repo.writer.Exec(`DELETE FROM background_job WHERE name = ?`, domain.JobStatusCodeCount); err != nil {
			t.Fatalf("clearing job row: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}
		repo = nil

		// Opening the older project must leave the job incomplete (no synchronous backfill).
		repo = openTestProjectFile(t, path)
		if jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count incomplete immediately after upgrading an older project")
		}
		if stored := storedStatusCodeCounts(t, repo.reader); len(stored) != 0 {
			t.Fatalf("expected empty status_code_count before backfill runs, got %+v", stored)
		}
		// Unfiltered CountTrafficByField still answers accurately via fallback while incomplete.
		assertStatusCodeCountsEqual(t, repo, "before first backfill batch")

		// Run 1 small batch (2 rows): scans the two NULL rows (ids[1], ids[3]).
		processed, remaining, err := repo.CountMissingStatusCodes(2)
		if err != nil || processed != 2 || !remaining {
			t.Fatalf("batch 1: processed=%d remaining=%v err=%v", processed, remaining, err)
		}

		// Interleave concurrent mutations while cursor sits in NULLs / before -1:
		// 1. Edit an already-scanned NULL pair (ids[1]) -> 503 (in -> out).
		insertTrafficResponse(t, repo, ids[1], 503)
		// 2. Edit an unscanned 404 pair (ids[7]) -> NULL (out -> in? Wait: ids[7] > ids[3], so NULL is out of (NULL, ids[3])).
		insertTrafficResponse(t, repo, ids[7], 0)
		// 3. Edit an unscanned 500 pair (ids[8]) -> 201 (out -> out).
		insertTrafficResponse(t, repo, ids[8], 201)
		// 4. Delete an already-scanned NULL pair (ids[3]) and an unscanned 302 pair (ids[6]).
		if _, err := repo.DeleteTraffic(idSelection(ids[3], ids[6])); err != nil {
			t.Fatalf("DeleteTraffic mid-backfill: %v", err)
		}
		// 5. Capture a brand new in-flight pair and a completed 200 pair.
		liveInFlight := insertTraffic(t, repo, "GET", "example.com", "/live1")
		live200 := insertTraffic(t, repo, "GET", "example.com", "/live2")
		insertTrafficResponse(t, repo, live200, 200)

		// Run another small batch (cursor now moves past -1 into 200s).
		processed, remaining, err = repo.CountMissingStatusCodes(3)
		if err != nil || processed != 3 || !remaining {
			t.Fatalf("batch 2: processed=%d remaining=%v err=%v", processed, remaining, err)
		}

		// Now cursor is past NULL and -1! Perform edits that move INTO the scanned region:
		// - Move unscanned live200 (200) -> 0 (NULL, which is before cursor -> out -> in!).
		insertTrafficResponse(t, repo, live200, 0)
		// - Move already-scanned liveInFlight (-1) -> 200 (in -> out or in -> in).
		insertTrafficResponse(t, repo, liveInFlight, 200)
		// - Delete an already-scanned -1 pair (ids[0]) and an unscanned 500 pair (ids[9]).
		if _, err := repo.DeleteTraffic(idSelection(ids[0], ids[9])); err != nil {
			t.Fatalf("DeleteTraffic batch 2: %v", err)
		}

		// Close and reopen mid-backfill to verify cursor persistence.
		repo = reopenProject(t, repo)
		if jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count still incomplete after mid-backfill reopen")
		}

		// Finish remaining batches.
		runStatusCodeCountJob(t, repo, 2)
		if !jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count complete after finishing batches")
		}
		assertStatusCodeCountsEqual(t, repo, "after backfill completion")
	})

	t.Run("should repair stored counts on reopen after an older binary adds or deletes pairs, and support rebuild", func(t *testing.T) {
		path, repo := fileProject(t)
		defer func() {
			if repo != nil {
				repo.Close()
			}
		}()

		deleted := insertTraffic(t, repo, "GET", "example.com", "/del")
		insertTrafficResponse(t, repo, deleted, 200)
		kept := insertTraffic(t, repo, "GET", "example.com", "/kept")
		insertTrafficResponse(t, repo, kept, 404)
		assertStatusCodeCountsEqual(t, repo, "initial")
		if err := repo.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}
		repo = nil

		// Older binary deletes one pair and adds one pair (same total count, newer high-water).
		conn, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatalf("connecting raw: %v", err)
		}
		if _, err := conn.Exec(`DELETE FROM request WHERE id = ?`, deleted); err != nil {
			t.Fatalf("raw delete: %v", err)
		}
		added := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO request (id, scheme, method, host, path, request_raw, status_code, requested_at)
			VALUES (?, 'https', 'GET', 'example.com', '/old', '', 502, ?)`, added, time.Now()); err != nil {
			t.Fatalf("raw insert: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing raw: %v", err)
		}

		repo = openTestProjectFile(t, path)
		if jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count reset on reopen after older binary mutations")
		}
		assertStatusCodeCountsEqual(t, repo, "before repair backfill")
		runStatusCodeCountJob(t, repo, 10)
		if !jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected status_code_count complete after repair")
		}
		assertStatusCodeCountsEqual(t, repo, "after repair backfill")

		// Explicit rebuild.
		if err := repo.RebuildJob(domain.JobStatusCodeCount); err != nil {
			t.Fatalf("RebuildJob: %v", err)
		}
		if jobState(t, repo, domain.JobStatusCodeCount).Complete {
			t.Fatalf("expected incomplete after RebuildJob")
		}
		assertStatusCodeCountsEqual(t, repo, "during rebuild")
		runStatusCodeCountJob(t, repo, 10)
		assertStatusCodeCountsEqual(t, repo, "after rebuild")
	})
}
