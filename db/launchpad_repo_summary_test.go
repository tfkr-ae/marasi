package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"modernc.org/sqlite"
)

func TestLaunchpadRepo_GetLaunchpadsEntrySummary(t *testing.T) {
	t.Parallel()
	t.Run("should report no entries and no status for an empty launchpad", func(t *testing.T) {
		repo := setupTestDB(t)

		id, err := repo.CreateLaunchpad("Empty", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}

		got, err := repo.GetLaunchpads()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := []*domain.Launchpad{{ID: id, Name: "Empty", EntryCount: 0, LastStatusCode: nil, Hosts: []string{}}}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		if got[0].Hosts == nil {
			t.Fatalf("\nwanted:\nnon-nil empty Hosts slice\ngot:\nnil")
		}
	})

	t.Run("should report no status when the newest entry is in flight", func(t *testing.T) {
		repo := setupTestDB(t)

		id := createTestLaunchpad(t, repo)
		older := testRequest(t, repo, nil)
		insertTestResponseWithStatusCode(t, repo, older, 200)
		newest := testRequest(t, repo, nil)
		linkTestRequests(t, repo, id, older, newest)

		assertLaunchpadSummary(t, launchpadByID(t, repo, id), 2, nil)
	})

	t.Run("should report the newest entry's status, not an older one's", func(t *testing.T) {
		repo := setupTestDB(t)

		id := createTestLaunchpad(t, repo)
		older := testRequest(t, repo, nil)
		newest := testRequest(t, repo, nil)
		// Respond and link out of order so neither write order picks the newest.
		insertTestResponseWithStatusCode(t, repo, newest, 404)
		insertTestResponseWithStatusCode(t, repo, older, 200)
		linkTestRequests(t, repo, id, newest, older)

		assertLaunchpadSummary(t, launchpadByID(t, repo, id), 2, new(404))
	})

	t.Run("should count 500 entries and report the newest entry's status", func(t *testing.T) {
		repo := setupTestDB(t)

		big := createTestLaunchpad(t, repo)
		other := createTestLaunchpad(t, repo)
		_ = createTestLaunchpad(t, repo)
		ids := make([]uuid.UUID, 500)
		for i := range ids {
			ids[i] = testRequest(t, repo, nil)
			insertTestResponseWithStatusCode(t, repo, ids[i], 200)
		}
		newest := testRequest(t, repo, nil)
		insertTestResponseWithStatusCode(t, repo, newest, 503)
		linkTestRequests(t, repo, big, ids[1:]...)
		linkTestRequests(t, repo, big, newest)
		linkTestRequests(t, repo, other, ids[0])

		assertLaunchpadSummary(t, launchpadByID(t, repo, big), 500, new(503))
		assertLaunchpadSummary(t, launchpadByID(t, repo, other), 1, new(200))
	})

	t.Run("should list every launchpad's summary with one SQL statement", func(t *testing.T) {
		repo := setupTestDB(t)

		for i := range 3 {
			id := createTestLaunchpad(t, repo)
			for range i + 1 {
				request := testRequest(t, repo, nil)
				insertTestResponseWithStatusCode(t, repo, request, 200)
				linkTestRequests(t, repo, id, request)
			}
		}

		counted, statements := countingRepo(t, repo)
		got, err := counted.GetLaunchpads()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		counts := []int{}
		for _, launchpad := range got {
			counts = append(counts, launchpad.EntryCount)
		}
		if !reflect.DeepEqual(counts, []int{1, 2, 3}) {
			t.Fatalf("\nwanted:\n[1 2 3]\ngot:\n%v", counts)
		}
		if n := statements.Load(); n != 1 {
			t.Fatalf("\nwanted:\n1 statement\ngot:\n%d", n)
		}
	})

	t.Run("should order distinct lowercased hosts by frequency, newest entry, and name while keeping ports", func(t *testing.T) {
		repo := setupTestDB(t)

		id := createTestLaunchpad(t, repo)
		// beta.example appears twice (older); alpha.example appears twice (newer);
		// localhost:8080 appears three times across schemes and casing;
		// blank hosts are ignored.
		r1 := insertTestRequestWithHost(t, repo, "http", "BETA.example")
		r2 := insertTestRequestWithHost(t, repo, "https", "LocalHost:8080")
		r3 := insertTestRequestWithHost(t, repo, "http", "alpha.example")
		r4 := insertTestRequestWithHost(t, repo, "https", "beta.example")
		r5 := insertTestRequestWithHost(t, repo, "http", "localhost:8080")
		r6 := insertTestRequestWithHost(t, repo, "https", "ALPHA.EXAMPLE")
		r7 := insertTestRequestWithHost(t, repo, "http", "localhost:8080")
		r8 := insertTestRequestWithHost(t, repo, "http", "localhost")
		rEmpty := insertTestRequestWithHost(t, repo, "http", "")
		rBlank := insertTestRequestWithHost(t, repo, "http", "   ")

		// Link out of capture order so entry order does not affect tie-breaking.
		linkTestRequests(t, repo, id, r7, r1, rEmpty, r6, r4, rBlank, r2, r3, r5, r8)

		wantHosts := []string{"localhost:8080", "alpha.example", "beta.example", "localhost"}
		if got := launchpadByID(t, repo, id); !reflect.DeepEqual(got.Hosts, wantHosts) {
			t.Fatalf("GetLaunchpads\nwanted:\n%v\ngot:\n%v", wantHosts, got.Hosts)
		}
		gotOne, err := repo.GetLaunchpad(id)
		if err != nil {
			t.Fatalf("GetLaunchpad: %v", err)
		}
		if !reflect.DeepEqual(gotOne.Hosts, wantHosts) {
			t.Fatalf("GetLaunchpad\nwanted:\n%v\ngot:\n%v", wantHosts, gotOne.Hosts)
		}
	})

	t.Run("should report empty hosts slice when all linked entries have empty hosts", func(t *testing.T) {
		repo := setupTestDB(t)

		id := createTestLaunchpad(t, repo)
		r1 := insertTestRequestWithHost(t, repo, "http", "")
		r2 := insertTestRequestWithHost(t, repo, "https", "  \t ")
		linkTestRequests(t, repo, id, r1, r2)

		gotList := launchpadByID(t, repo, id)
		if gotList.Hosts == nil || len(gotList.Hosts) != 0 {
			t.Fatalf("GetLaunchpads\nwanted:\nnon-nil empty Hosts\ngot:\n%#v", gotList.Hosts)
		}
		gotOne, err := repo.GetLaunchpad(id)
		if err != nil {
			t.Fatalf("GetLaunchpad: %v", err)
		}
		if gotOne.Hosts == nil || len(gotOne.Hosts) != 0 {
			t.Fatalf("GetLaunchpad\nwanted:\nnon-nil empty Hosts\ngot:\n%#v", gotOne.Hosts)
		}
	})

	t.Run("should update hosts summary after link, unlink, move, and delete", func(t *testing.T) {
		repo := setupTestDB(t)

		src := createTestLaunchpad(t, repo)
		dst := createTestLaunchpad(t, repo)

		a1 := insertTestRequestWithHost(t, repo, "https", "a.example")
		a2 := insertTestRequestWithHost(t, repo, "https", "a.example")
		b1 := insertTestRequestWithHost(t, repo, "http", "b.example:8443")

		// Link: a.example (2), b.example:8443 (1).
		linkTestRequests(t, repo, src, a1, a2, b1)
		if got := launchpadByID(t, repo, src).Hosts; !reflect.DeepEqual(got, []string{"a.example", "b.example:8443"}) {
			t.Fatalf("after link\nwanted:\n[a.example b.example:8443]\ngot:\n%v", got)
		}

		// Unlink one a.example: now both have count 1, b1 is newer so b.example:8443 leads.
		if err := repo.UnlinkRequestFromLaunchpad(a2, src); err != nil {
			t.Fatalf("unlinking a2: %v", err)
		}
		if got := launchpadByID(t, repo, src).Hosts; !reflect.DeepEqual(got, []string{"b.example:8443", "a.example"}) {
			t.Fatalf("after unlink\nwanted:\n[b.example:8443 a.example]\ngot:\n%v", got)
		}

		// Move b1 to dst: src has only a.example, dst gains b.example:8443.
		if _, err := repo.MoveLaunchpadEntries(domain.LaunchpadMove{
			SourceID:   src,
			TargetID:   dst,
			RequestIDs: []uuid.UUID{b1},
		}); err != nil {
			t.Fatalf("moving b1: %v", err)
		}
		if got := launchpadByID(t, repo, src).Hosts; !reflect.DeepEqual(got, []string{"a.example"}) {
			t.Fatalf("src after move\nwanted:\n[a.example]\ngot:\n%v", got)
		}
		if got := launchpadByID(t, repo, dst).Hosts; !reflect.DeepEqual(got, []string{"b.example:8443"}) {
			t.Fatalf("dst after move\nwanted:\n[b.example:8443]\ngot:\n%v", got)
		}

		// Delete a1 pair: src becomes empty with non-nil []string{}.
		if _, err := repo.DeleteTraffic(domain.Selection{IDs: []uuid.UUID{a1}}); err != nil {
			t.Fatalf("deleting a1: %v", err)
		}
		gotSrc, err := repo.GetLaunchpad(src)
		if err != nil {
			t.Fatalf("GetLaunchpad(src): %v", err)
		}
		if gotSrc.Hosts == nil || len(gotSrc.Hosts) != 0 {
			t.Fatalf("src after delete\nwanted:\nnon-nil empty Hosts\ngot:\n%#v", gotSrc.Hosts)
		}
	})
}

func TestLaunchpadRepo_GetLaunchpadEntrySummary(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	id := createTestLaunchpad(t, repo)
	request := testRequest(t, repo, nil)
	insertTestResponseWithStatusCode(t, repo, request, 302)
	linkTestRequests(t, repo, id, request)

	got, err := repo.GetLaunchpad(id)
	if err != nil {
		t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
	}
	assertLaunchpadSummary(t, got, 1, new(302))
}

func createTestLaunchpad(t *testing.T, repo *Repository) uuid.UUID {
	t.Helper()
	id, err := repo.CreateLaunchpad("Launchpad", "")
	if err != nil {
		t.Fatalf("creating launchpad: %v", err)
	}
	return id
}

func insertTestRequestWithHost(t *testing.T, repo *Repository, scheme, host string) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	req := &domain.ProxyRequest{
		ID:          id,
		Scheme:      scheme,
		Method:      "GET",
		Host:        host,
		Path:        "/",
		Raw:         []byte("GET / HTTP/1.1\r\nHost: " + host + "\r\n\r\n"),
		Metadata:    map[string]any{},
		RequestedAt: time.Now(),
	}
	if err := repo.InsertRequest(req); err != nil {
		t.Fatalf("inserting request with host %q: %v", host, err)
	}
	return id
}

func insertTestResponseWithStatusCode(t *testing.T, repo *Repository, reqID uuid.UUID, statusCode int) {
	t.Helper()
	resp := &domain.ProxyResponse{
		ID:          reqID,
		Status:      fmt.Sprintf("%d X", statusCode),
		StatusCode:  statusCode,
		Raw:         fmt.Appendf(nil, "HTTP/1.1 %d X\r\n\r\n", statusCode),
		Metadata:    map[string]any{},
		RespondedAt: time.Now(),
	}
	if err := repo.InsertResponse(resp); err != nil {
		t.Fatalf("inserting response: %v", err)
	}
}

func linkTestRequests(t *testing.T, repo *Repository, launchpadID uuid.UUID, requestIDs ...uuid.UUID) {
	t.Helper()
	for _, requestID := range requestIDs {
		if err := repo.LinkRequestToLaunchpad(requestID, launchpadID); err != nil {
			t.Fatalf("linking request: %v", err)
		}
	}
}

func launchpadByID(t *testing.T, repo *Repository, id uuid.UUID) *domain.Launchpad {
	t.Helper()
	launchpads, err := repo.GetLaunchpads()
	if err != nil {
		t.Fatalf("getting launchpads: %v", err)
	}
	for _, launchpad := range launchpads {
		if launchpad.ID == id {
			return launchpad
		}
	}
	t.Fatalf("launchpad %s not listed", id)
	return nil
}

func assertLaunchpadSummary(t *testing.T, got *domain.Launchpad, wantCount int, wantStatus *int) {
	t.Helper()
	if got.EntryCount != wantCount || !reflect.DeepEqual(got.LastStatusCode, wantStatus) {
		t.Fatalf("\nwanted:\n%d entries, %s status\ngot:\n%d entries, %s status", wantCount, statusText(wantStatus), got.EntryCount, statusText(got.LastStatusCode))
	}
}

func statusText(code *int) string {
	if code == nil {
		return "no"
	}
	return fmt.Sprintf("%d", *code)
}

// countingRepo opens a second connection to repo's database file through a
// connector that counts every statement sent to SQLite.
func countingRepo(t *testing.T, repo *Repository) (*Repository, *atomic.Int64) {
	t.Helper()
	var file string
	if err := repo.reader.Get(&file, `SELECT file FROM pragma_database_list WHERE name = 'main'`); err != nil {
		t.Fatalf("reading database path: %v", err)
	}
	// Nothing left queued for the index, so the counting repository
	// schedules no flush of its own.
	indexCapturedTraffic(t, repo)
	statements := new(atomic.Int64)
	conn := sqlx.NewDb(sql.OpenDB(countingConnector{dsn: file, statements: statements}), "sqlite")
	t.Cleanup(func() { conn.Close() })
	counted := NewProxyRepo(&DB{writer: conn, reader: conn})
	// Count only the statements of the calls under test.
	statements.Store(0)
	return counted, statements
}

type countingConnector struct {
	dsn        string
	statements *atomic.Int64
}

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return countingConn{Conn: conn, statements: c.statements}, nil
}

func (c countingConnector) Driver() driver.Driver { return &sqlite.Driver{} }

type countingConn struct {
	driver.Conn
	statements *atomic.Int64
}

func (c countingConn) Prepare(query string) (driver.Stmt, error) {
	c.statements.Add(1)
	return c.Conn.Prepare(query)
}

func (c countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.statements.Add(1)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.statements.Add(1)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}
