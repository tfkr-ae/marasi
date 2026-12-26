package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

func TestReadWriteSplit_ReadsDoNotWaitForHeldWriteTransaction(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	var ids []uuid.UUID
	for i := range 20 {
		id := captureRequest(t, repo, fmt.Sprintf("host%d.example", i%4), fmt.Sprintf("GET /item/%d HTTP/1.1\r\nHost: host%d.example\r\n\r\n", i, i%4))
		captureResponse(t, repo, id, fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nsearchable-body-%d", i))
		ids = append(ids, id)
	}
	indexCapturedTraffic(t, repo)

	// Hold a real write transaction on the writer until every concurrent read
	// finishes, proving SQLite's read pool does not queue behind the writer.
	// A safety timer prevents a broken split from hanging until the test timeout.
	tx, err := repo.writer.Beginx()
	if err != nil {
		t.Fatalf("beginning write transaction: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO waypoint (hostname, override) VALUES ('held.example:443', '127.0.0.1:8443')`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("acquiring write lock: %v", err)
	}

	releaseWrite := make(chan struct{})
	writeStarted := time.Now()
	writeDone := make(chan error, 1)
	go func() {
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-releaseWrite:
		case <-timer.C:
		}
		writeDone <- tx.Commit()
	}()

	// Run list, count, pair, and text-search reads concurrently across multiple
	// goroutines (opening additional reader connections while the write lock is
	// held) and verify every read returns while the write lock is still held.
	var wg sync.WaitGroup
	errs := make(chan error, 8)

	wg.Go(func() {
		page, err := repo.ListTraffic(domain.TrafficQuery{Limit: 10})
		if err != nil {
			errs <- fmt.Errorf("listing traffic: %w", err)
			return
		}
		if len(page.Items) != 10 {
			errs <- fmt.Errorf("ListTraffic returned %d items, want 10", len(page.Items))
		}
	})
	wg.Go(func() {
		count, err := repo.CountTraffic(domain.TrafficCountQuery{})
		if err != nil {
			errs <- fmt.Errorf("counting traffic: %w", err)
			return
		}
		if count.Count != len(ids) {
			errs <- fmt.Errorf("CountTraffic = %d, want %d", count.Count, len(ids))
		}
	})
	wg.Go(func() {
		row, err := repo.GetRequestResponseRow(ids[0])
		if err != nil {
			errs <- fmt.Errorf("getting pair row: %w", err)
			return
		}
		if row.Request.ID != ids[0] {
			errs <- fmt.Errorf("GetRequestResponseRow ID = %s, want %s", row.Request.ID, ids[0])
		}
	})
	wg.Go(func() {
		page, err := repo.ListTraffic(domain.TrafficQuery{Text: `"searchable-body"`, Limit: 10})
		if err != nil {
			errs <- fmt.Errorf("listing traffic with text query: %w", err)
			return
		}
		if len(page.Items) != 10 {
			errs <- fmt.Errorf("text ListTraffic returned %d items, want 10", len(page.Items))
		}
	})
	wg.Go(func() {
		counts, err := repo.DashboardCounts()
		if err != nil {
			errs <- fmt.Errorf("reading dashboard counts: %w", err)
			return
		}
		if counts.Pairs != len(ids) {
			errs <- fmt.Errorf("DashboardCounts.Pairs = %d, want %d", counts.Pairs, len(ids))
		}
	})

	wg.Wait()
	close(errs)
	for err := range errs {
		close(releaseWrite)
		<-writeDone
		t.Fatal(err)
	}
	// Verify the write transaction is still open when the reads finish.
	select {
	case err := <-writeDone:
		t.Fatalf("write transaction timed out before reads completed (elapsed %v, err %v)", time.Since(writeStarted), err)
	default:
	}
	close(releaseWrite)

	if err := <-writeDone; err != nil {
		t.Fatalf("committing held write transaction: %v", err)
	}

	// After the write commits, readers see the newly written waypoint.
	waypoints, err := repo.GetWaypoints()
	if err != nil {
		t.Fatalf("GetWaypoints after commit: %v", err)
	}
	if len(waypoints) != 1 || waypoints[0].Hostname != "held.example:443" {
		t.Fatalf("\nwanted:\nheld.example:443\ngot:\n%v", waypoints)
	}
}

func TestReadWriteSplit_ConcurrentWritesSerializeWithoutBusy(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	if err := repo.CreateWaypoint("shared.example:443", "127.0.0.1:8000"); err != nil {
		t.Fatalf("creating waypoint: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var readerWG sync.WaitGroup
	readErrs := make(chan error, 4)
	for range 4 {
		readerWG.Go(func() {
			for ctx.Err() == nil {
				if _, err := repo.ListTraffic(domain.TrafficQuery{Limit: 10}); err != nil {
					readErrs <- err
					return
				}
				if _, err := repo.CountTraffic(domain.TrafficCountQuery{}); err != nil {
					readErrs <- err
					return
				}
			}
		})
	}

	const writers = 6
	const opsPerWriter = 15
	var writerWG sync.WaitGroup
	writeErrs := make(chan error, writers*opsPerWriter)

	for w := range writers {
		writerWG.Go(func() {
			for i := range opsPerWriter {
				switch (w + i) % 3 {
				case 0:
					// Pure write transaction (capture pair).
					id, err := uuid.NewV7()
					if err != nil {
						writeErrs <- err
						return
					}
					req := &domain.ProxyRequest{
						ID:          id,
						Scheme:      "https",
						Method:      "GET",
						Host:        "concurrent.example",
						Path:        fmt.Sprintf("/%d/%d", w, i),
						Raw:         []byte("GET / HTTP/1.1\r\nHost: concurrent.example\r\n\r\n"),
						Metadata:    map[string]any{},
						RequestedAt: time.Now(),
					}
					if err := repo.InsertRequest(req); err != nil {
						writeErrs <- fmt.Errorf("inserting request: %w", err)
						return
					}
				case 1:
					// Read-then-write transaction via UpdateWaypoint.
					override := fmt.Sprintf("127.0.0.1:%d", 9000+w*100+i)
					if _, err := repo.UpdateWaypoint("shared.example:443", override); err != nil {
						writeErrs <- fmt.Errorf("updating waypoint: %w", err)
						return
					}
				case 2:
					// Explicit read-then-write transaction in inTx, which would fail
					// immediately with SQLITE_BUSY under deferred transactions on a
					// multi-connection pool.
					err := repo.inTx(func(tx *sqlx.Tx) error {
						var count int
						if err := tx.Get(&count, `SELECT count(*) FROM waypoint`); err != nil {
							return err
						}
						_, err := tx.Exec(`INSERT INTO waypoint (hostname, override) VALUES (?, ?) ON CONFLICT(hostname) DO UPDATE SET override = excluded.override`,
							fmt.Sprintf("w%d.example:443", w), fmt.Sprintf("127.0.0.1:%d", 10000+count+i))
						return err
					})
					if err != nil {
						writeErrs <- fmt.Errorf("read-then-write inTx: %w", err)
						return
					}
				}
			}
		})
	}

	writerWG.Wait()
	cancel()
	readerWG.Wait()
	close(writeErrs)
	close(readErrs)

	for err := range writeErrs {
		t.Fatalf("concurrent write failed: %v", err)
	}
	for err := range readErrs {
		t.Fatalf("concurrent read failed: %v", err)
	}
}

func TestReadWriteSplit_WriteOnReaderFails(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	t.Run("should fail a direct write on the reader pool", func(t *testing.T) {
		_, err := repo.reader.Exec(`INSERT INTO waypoint (hostname, override) VALUES ('readonly.example:443', '127.0.0.1:1')`)
		if err == nil {
			t.Fatalf("\nwanted:\nan error when writing on the reader pool\ngot:\nnil")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
			t.Fatalf("\nwanted:\na readonly error\ngot:\n%v", err)
		}
	})

	t.Run("should fail a write inside a read transaction on the reader pool", func(t *testing.T) {
		err := repo.inReadTx(func(tx *sqlx.Tx) error {
			_, err := tx.Exec(`INSERT INTO waypoint (hostname, override) VALUES ('readonly-tx.example:443', '127.0.0.1:1')`)
			return err
		})
		if err == nil {
			t.Fatalf("\nwanted:\nan error when writing inside inReadTx\ngot:\nnil")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
			t.Fatalf("\nwanted:\na readonly error\ngot:\n%v", err)
		}
	})
}

func TestReadWriteSplit_ReaderPicksUpRefreshedStatistics(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stats.marasi")
	repo := openTestProjectFile(t, path)
	for i := range 50 {
		insertTrafficResponse(t, repo, insertTraffic(t, repo, "GET", "common.example", "/"), 200+i)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo = openTestProjectFile(t, path)
	t.Cleanup(func() { repo.Close() })

	// Warm all readerMaxOpenConns connections in the reader pool so every
	// connection caches the pre-refresh statistics.
	page := `SELECT id` + trafficSummarySource +
		` WHERE host = ? AND status_code = ? ORDER BY method ASC, id ASC LIMIT 51`
	var warmWG sync.WaitGroup
	ready := make(chan struct{}, readerMaxOpenConns)
	release := make(chan struct{})
	warmErrs := make([]error, readerMaxOpenConns)
	for i := range readerMaxOpenConns {
		warmWG.Go(func() {
			warmErrs[i] = repo.inReadTx(func(tx *sqlx.Tx) error {
				var dummy int
				if err := tx.Get(&dummy, `SELECT count(*) FROM request`); err != nil {
					return err
				}
				ready <- struct{}{}
				<-release
				return nil
			})
			if warmErrs[i] != nil { // It never signalled.
				ready <- struct{}{}
			}
		})
	}
	for range readerMaxOpenConns {
		<-ready
	}
	close(release)
	warmWG.Wait()
	if err := errors.Join(warmErrs...); err != nil {
		t.Fatalf("warming the reader pool: %v", err)
	}

	if plan := queryPlan(t, repo, page, "h7.example", 200); strings.Contains(plan, "idx_request_host_id") {
		t.Fatalf("before refresh, reader plan was\n%s\nwant stale statistics from open", plan)
	}

	if _, err := repo.writer.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000)
		INSERT INTO request (id, scheme, method, host, path, request_raw, status_code, content_type, metadata, requested_at)
		SELECT printf('00000000-0000-7000-8000-%012d', i), 'https', 'GET', 'h' || (i % 500) || '.example', '/',
			'GET / HTTP/1.1', 200, 'text/plain', '{}', '2026-01-01' FROM n`); err != nil {
		t.Fatal(err)
	}
	repo.statisticsDue.Store(true)
	repo.RefreshStatisticsIfDue()

	// Check every reader connection concurrently to ensure all of them see
	// the refreshed planner statistics.
	var checkWG sync.WaitGroup
	checkReady := make(chan struct{}, readerMaxOpenConns)
	checkRelease := make(chan struct{})
	plans := make([]string, readerMaxOpenConns)
	planErrs := make([]error, readerMaxOpenConns)
	for i := range readerMaxOpenConns {
		checkWG.Go(func() {
			planErrs[i] = repo.inReadTx(func(tx *sqlx.Tx) error {
				rows, err := tx.Queryx(`EXPLAIN QUERY PLAN `+page, "h7.example", 200)
				if err != nil {
					return err
				}
				defer rows.Close()
				var details []string
				for rows.Next() {
					var id, parent, notUsed int
					var detail string
					if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
						return err
					}
					details = append(details, detail)
				}
				if err := rows.Err(); err != nil {
					return err
				}
				plans[i] = strings.Join(details, "\n")
				checkReady <- struct{}{}
				<-checkRelease
				return nil
			})
			if planErrs[i] != nil {
				checkReady <- struct{}{}
			}
		})
	}
	for range readerMaxOpenConns {
		<-checkReady
	}
	close(checkRelease)
	checkWG.Wait()

	for i := range readerMaxOpenConns {
		if planErrs[i] != nil {
			t.Fatalf("reader %d EXPLAIN QUERY PLAN failed: %v", i, planErrs[i])
		}
		if !strings.Contains(plans[i], "idx_request_host_id") {
			t.Errorf("reader %d plan after refresh is\n%s\nwant idx_request_host_id", i, plans[i])
		}
	}

	// Direct edits to sqlite_stat1 (as pinSearchIndexStatistics makes) do not
	// bump SQLite's schema cookie; recycling idle reader connections reloads
	// them on the next query.
	if _, err := repo.writer.Exec(`UPDATE sqlite_stat1 SET stat = '3000 3000 1' WHERE tbl = 'request' AND idx = 'idx_request_host_id'`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.writer.Exec(`UPDATE sqlite_stat1 SET stat = '3000 1 1' WHERE tbl = 'request' AND idx = 'idx_request_status_code_id'`); err != nil {
		t.Fatal(err)
	}
	repo.reloadReaderStatistics()
	if plan := queryPlan(t, repo, page, "h7.example", 200); !strings.Contains(plan, "idx_request_status_code_id") {
		t.Errorf("reader plan after direct sqlite_stat1 update is\n%s\nwant idx_request_status_code_id", plan)
	}
}

func TestReadWriteSplit_CloseWaitsForReaderAndClosesBothPools(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "close.marasi")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn, err := New(path, logger)
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	repo := NewProxyRepo(conn)
	insertTrafficResponse(t, repo, insertTraffic(t, repo, "GET", "close.example", "/"), 200)

	// Hold an active read transaction on the reader pool.
	inRead := make(chan struct{})
	releaseRead := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		readDone <- repo.inReadTx(func(tx *sqlx.Tx) error {
			var count int
			if err := tx.Get(&count, `SELECT count(*) FROM request`); err != nil {
				return err
			}
			close(inRead)
			<-releaseRead
			return nil
		})
	}()
	<-inRead

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- repo.Close()
	}()

	// Close must wait for the in-flight reader transaction to finish.
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned while a reader transaction was still active: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(releaseRead)
	if err := <-readDone; err != nil {
		t.Fatalf("active reader transaction failed: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Both pools must be closed with zero open connections.
	if got := conn.Reader().Stats().OpenConnections; got != 0 {
		t.Fatalf("reader OpenConnections after Close = %d, want 0", got)
	}
	if got := conn.Writer().Stats().OpenConnections; got != 0 {
		t.Fatalf("writer OpenConnections after Close = %d, want 0", got)
	}
	if err := conn.Reader().Ping(); err == nil {
		t.Fatalf("expected reader Ping to fail after Close")
	}
	if err := conn.Writer().Ping(); err == nil {
		t.Fatalf("expected writer Ping to fail after Close")
	}
	// Closing reader before writer lets SQLite checkpoint and remove the WAL file.
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected WAL file to be removed on clean close, stat err = %v", err)
	}

	// Double-check sql.ErrConnDone or similar is not leaking open handles on reopen.
	reopened, err := New(path, logger)
	if err != nil {
		t.Fatalf("reopening database after close: %v", err)
	}
	defer reopened.Close()
	var count int
	if err := reopened.Reader().Get(&count, `SELECT count(*) FROM request`); err != nil || count != 1 {
		t.Fatalf("reopened pair count = %d, %v; want 1, nil", count, err)
	}
}
