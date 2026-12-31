package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// blockingLaunchpadRepo intercepts SearchLaunchpadEntriesContext so a test
// can observe when the handler enters the repository and whether the context
// was cancelled when the HTTP client disconnected.
type blockingLaunchpadRepo struct {
	domain.LaunchpadRepository
	entered   chan struct{}
	cancelled chan error
	once      sync.Once
}

func (r *blockingLaunchpadRepo) SearchLaunchpadEntriesContext(ctx context.Context, query string) (map[uuid.UUID][]uuid.UUID, error) {
	r.once.Do(func() { close(r.entered) })
	<-ctx.Done()
	r.cancelled <- ctx.Err()
	return nil, ctx.Err()
}

// observingLaunchpadRepo forwards SearchLaunchpadEntriesContext to a real
// repository while reporting the entry time and final error of the first call.
type observingLaunchpadRepo struct {
	domain.LaunchpadRepository
	entered chan struct{}
	done    chan error
	once    sync.Once
}

func (r *observingLaunchpadRepo) SearchLaunchpadEntriesContext(ctx context.Context, query string) (map[uuid.UUID][]uuid.UUID, error) {
	var observe bool
	r.once.Do(func() {
		observe = true
		close(r.entered)
	})
	matches, err := r.LaunchpadRepository.SearchLaunchpadEntriesContext(ctx, query)
	if observe {
		r.done <- err
	}
	return matches, err
}

func TestLaunchpadSearchClientDisconnectCancelsQuery(t *testing.T) {
	t.Run("should cancel the search context when the HTTP client disconnects", func(t *testing.T) {
		repo := &blockingLaunchpadRepo{
			LaunchpadRepository: &stubLaunchpadRepository{},
			entered:             make(chan struct{}),
			cancelled:           make(chan error, 1),
		}
		control := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		httpServer := httptest.NewServer(control)
		defer httpServer.Close()

		ctx, disconnect := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/launchpad/search?q=status_code+%3D+200", nil)
		if err != nil {
			t.Fatalf("building request: %v", err)
		}
		clientDone := make(chan error, 1)
		go func() {
			resp, err := httpServer.Client().Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			clientDone <- err
		}()

		select {
		case <-repo.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("\nwanted:\nGET /launchpad/search to reach SearchLaunchpadEntriesContext\ngot:\ntimed out")
		}

		disconnect()

		select {
		case err := <-repo.cancelled:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\ncontext.Canceled\ngot:\n%v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("\nwanted:\nsearch context cancelled after client disconnect\ngot:\nstill running")
		}
		<-clientDone
	})

	t.Run("should stop a running SQLite launchpad search when the HTTP client disconnects", func(t *testing.T) {
		database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("opening database: %v", err)
		}
		t.Cleanup(func() { database.Close() })
		repo := db.NewProxyRepo(database)

		// Populate enough linked pairs so a full-scan query runs long enough
		// to be interrupted mid-flight by a client disconnect. Under the race
		// detector SQLite runs about 25x slower, so a tenth of the pairs
		// still gives a reliable cancellation window.
		pairs := 40_000
		if raceEnabled {
			pairs = 4_000
		}
		insertSQL := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ` + fmt.Sprint(pairs) + `)
			INSERT INTO request (id, scheme, method, host, path, request_raw, status_code, content_type, metadata, requested_at)
			SELECT printf('00000000-0000-7000-8000-%012d', i), 'https', 'GET', 'x.com', '/a', 'GET / HTTP/1.1', 200,
				'text/plain', '{}', '2026-01-01' FROM n`
		if _, err := database.Writer().Exec(insertSQL); err != nil {
			t.Fatalf("inserting pairs: %v", err)
		}
		launchpadID, err := repo.CreateLaunchpad("Big", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}
		if _, err := database.Writer().Exec(`INSERT INTO launchpad_request (request_id, launchpad_id, position, name)
			SELECT id, ?, printf('%012d', rowid), path FROM request`, launchpadID); err != nil {
			t.Fatalf("linking pairs: %v", err)
		}

		// Measure a warm full scan so we disconnect well before it can finish.
		slowQuery := `path = "*zzz*" AND host = "*zzz*"`
		var full time.Duration
		for range 2 {
			start := time.Now()
			if _, err := repo.SearchLaunchpadEntries(slowQuery); err != nil {
				t.Fatalf("warming search: %v", err)
			}
			elapsed := time.Since(start)
			if full == 0 || elapsed < full {
				full = elapsed
			}
		}

		observer := &observingLaunchpadRepo{
			LaunchpadRepository: repo,
			entered:             make(chan struct{}),
			done:                make(chan error, 1),
		}
		control := newTestServer(&marasi.Proxy{LaunchpadRepo: observer, TrafficRepo: repo}, func() {})
		httpServer := httptest.NewServer(control)
		defer httpServer.Close()

		ctx, disconnect := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/launchpad/search?q="+url.QueryEscape(slowQuery), nil)
		if err != nil {
			t.Fatalf("building request: %v", err)
		}
		clientDone := make(chan error, 1)
		go func() {
			resp, err := httpServer.Client().Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			clientDone <- err
		}()

		select {
		case <-observer.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("\nwanted:\nGET /launchpad/search to start executing\ngot:\ntimed out")
		}

		// Disconnect after a small fraction of the full query duration so
		// SQLite is interrupted mid-scan rather than running to completion.
		time.Sleep(full / 10)
		disconnect()

		select {
		case err := <-observer.done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\ncontext.Canceled from a search interrupted after %v of %v\ngot:\n%v", full/10, full, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("\nwanted:\nSQLite query to stop promptly after client disconnect\ngot:\ntimed out")
		}
		<-clientDone

		// Confirm the reader pool is healthy for a follow-up request.
		resp, err := httpServer.Client().Get(httpServer.URL + "/launchpad/search?q=" + url.QueryEscape(`status_code = 999`))
		if err != nil {
			t.Fatalf("follow-up search failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "{}\n" {
			t.Fatalf("\nwanted:\n200 {}\ngot:\n%d %s", resp.StatusCode, string(body))
		}
	})
}
