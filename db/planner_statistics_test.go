package db

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// queryPlan returns the EXPLAIN QUERY PLAN details of query on the reader
// pool, one per line.
func queryPlan(t *testing.T, repo *Repository, query string, args ...any) string {
	t.Helper()
	return queryPlanOn(t, repo.reader, query, args...)
}

// queryPlanOn returns the EXPLAIN QUERY PLAN details of query on conn, one per line.
func queryPlanOn(t *testing.T, conn *sqlx.DB, query string, args ...any) string {
	t.Helper()
	rows, err := conn.Queryx(`EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, "\n")
}

// A project opened small and grown in one session must not keep the
// statistics it was opened with (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md). Opened with one host and many
// status codes, then grown on many hosts and one status code, a sorted page
// filtered to one sparse host and that status code must read the host
// index. With the statistics from the open it reads every pair with the
// status code. Capture only marks the refresh due, since it would hold the
// database writer; the writer runs it when it goes idle.
func TestRepository_ReoptimizesAsTheProjectGrows(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		t.Skip("one goroutine inserting 3000 pairs to check query plan; the race detector only slows it")
	}
	path := filepath.Join(t.TempDir(), "grow.marasi")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	open := func() *Repository {
		conn, err := New(path, logger)
		if err != nil {
			t.Fatal(err)
		}
		return NewProxyRepo(conn)
	}

	repo := open()
	for i := 0; i < 50; i++ {
		insertTrafficResponse(t, repo, insertTraffic(t, repo, "GET", "common.example", "/"), 200+i)
	}
	repo.Close()
	repo = open()
	t.Cleanup(func() { repo.Close() })

	for i := 0; i < 3*optimizeEveryPairs; i++ {
		id := insertTraffic(t, repo, "GET", fmt.Sprintf("h%d.example", i%500), "/")
		insertTrafficResponse(t, repo, id, 200)
	}

	page := `SELECT id` + trafficSummarySource +
		` WHERE host = ? AND status_code = ? ORDER BY method ASC, id ASC LIMIT 51`
	if plan := queryPlan(t, repo, page, "h7.example", 200); strings.Contains(plan, "idx_request_host_id") {
		t.Fatalf("before the refresh, a sorted page filtered to a sparse host reads\n%s\nwant the statistics from the open, so capture did not refresh them", plan)
	}

	repo.RefreshStatisticsIfDue()

	if plan := queryPlan(t, repo, page, "h7.example", 200); !strings.Contains(plan, "idx_request_host_id") {
		t.Errorf("a sorted page filtered to a sparse host reads\n%s\nwant it to use idx_request_host_id", plan)
	}
}

// Every FTS5 segment merge deletes a rowid range from the index's _data
// table. With statistics measured while a project is new, which record a
// nearly empty table, the planner runs that delete as a full scan and
// capture slows as the index grows.
func TestRepository_SearchIndexMergesReadByRowid(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "new.marasi")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	open := func() *Repository {
		conn, err := New(path, logger)
		if err != nil {
			t.Fatal(err)
		}
		return NewProxyRepo(conn)
	}

	repo := open()
	for i := 0; i < 20; i++ {
		insertTrafficResponse(t, repo, insertTraffic(t, repo, "GET", "small.example", fmt.Sprintf("/%d", i)), 200)
	}
	if _, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `"no-such-text"`}); err != nil {
		t.Fatal(err)
	}
	repo.Close()
	// Opening analyses the tables that changed size; a refresh during
	// capture analyses them again.
	repo = open()
	t.Cleanup(func() { repo.Close() })
	if err := optimize(repo.writer, `PRAGMA optimize = 0x10002`); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"traffic_index_data", "traffic_annotation_index_data", "message_index_data"} {
		plan := queryPlanOn(t, repo.writer, `DELETE FROM `+table+` WHERE id >= ? AND id <= ?`, 1, 2)
		if !strings.Contains(plan, "SEARCH") {
			t.Errorf("a merge's delete from %s reads\n%s\nwant a rowid search", table, plan)
		}
	}
}
