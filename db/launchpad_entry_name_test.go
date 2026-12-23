package db

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
)

// entryNames reads the launchpad's entry names by pair id.
func entryNames(t *testing.T, repo *Repository, launchpadID uuid.UUID) map[uuid.UUID]string {
	t.Helper()
	entries, _, err := repo.GetLaunchpadRequests(launchpadID, "", nil, "")
	if err != nil {
		t.Fatalf("GetLaunchpadRequests() error = %v", err)
	}
	names := make(map[uuid.UUID]string, len(entries))
	for _, entry := range entries {
		names[entry.ID] = entry.EntryName
	}
	return names
}

func assertEntryNames(t *testing.T, got, want map[uuid.UUID]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
	}
}

func setEntryName(t *testing.T, repo *Repository, launchpadID, requestID uuid.UUID, name string) {
	t.Helper()
	if _, err := repo.writer.Exec(`UPDATE launchpad_request SET name = ? WHERE launchpad_id = ? AND request_id = ?`, name, launchpadID, requestID); err != nil {
		t.Fatalf("naming entry %s: %v", requestID, err)
	}
}

func TestLaunchpadEntryName(t *testing.T) {
	t.Parallel()
	request := func(t *testing.T, repo *Repository, path string) uuid.UUID {
		t.Helper()
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertRequest(&domain.ProxyRequest{ID: id, Scheme: "https", Method: "GET", Host: "example.com", Path: path, Raw: []byte("GET / HTTP/1.1\r\n\r\n"), RequestedAt: time.Now()}); err != nil {
			t.Fatalf("inserting request: %v", err)
		}
		return id
	}

	t.Run("should start as the path with its query however the pair is linked", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		pad, _ := movePad(t, repo, 0)
		linked := request(t, repo, "/login?next=/home")
		bulk := request(t, repo, "/api/users?page=2")
		if err := repo.LinkRequestToLaunchpad(linked, pad); err != nil {
			t.Fatalf("LinkRequestToLaunchpad() error = %v", err)
		}
		if _, err := repo.LinkTraffic(domain.Selection{IDs: []uuid.UUID{bulk}}, domain.LinkTarget{Kind: domain.LinkLaunchpad, ID: pad}); err != nil {
			t.Fatalf("LinkTraffic() error = %v", err)
		}

		assertEntryNames(t, entryNames(t, repo, pad), map[uuid.UUID]string{linked: "/login?next=/home", bulk: "/api/users?page=2"})
	})

	t.Run("should belong to the entry in one launchpad", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		first, _ := movePad(t, repo, 0)
		second, _ := movePad(t, repo, 0)
		pair := request(t, repo, "/shared")
		for _, pad := range []uuid.UUID{first, second} {
			if err := repo.LinkRequestToLaunchpad(pair, pad); err != nil {
				t.Fatalf("LinkRequestToLaunchpad() error = %v", err)
			}
		}
		setEntryName(t, repo, first, pair, "Named")

		assertEntryNames(t, entryNames(t, repo, first), map[uuid.UUID]string{pair: "Named"})
		assertEntryNames(t, entryNames(t, repo, second), map[uuid.UUID]string{pair: "/shared"})
	})

	t.Run("should stay with an entry that moves, empty or not", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		source, e := movePad(t, repo, 2)
		target, _ := movePad(t, repo, 0)
		setEntryName(t, repo, source, e[0], "Named")
		setEntryName(t, repo, source, e[1], "")
		want := map[uuid.UUID]string{e[0]: "Named", e[1]: ""}

		for _, to := range []uuid.UUID{source, target} {
			if _, err := repo.MoveLaunchpadEntries(domain.LaunchpadMove{SourceID: source, TargetID: to, RequestIDs: e}); err != nil {
				t.Fatalf("MoveLaunchpadEntries() error = %v", err)
			}
			assertEntryNames(t, entryNames(t, repo, to), want)
		}
	})
}

// entryNameMigrationVersion is the migration that names launchpad entries.
const entryNameMigrationVersion = 43

func TestLaunchpadEntryNameMigration(t *testing.T) {
	t.Parallel()
	t.Run("should name existing entries after their path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "project.db")
		conn, err := sqlx.Connect("sqlite", path)
		if err != nil {
			t.Fatalf("connecting: %v", err)
		}
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("migrations fs: %v", err)
		}
		migrateMu.Lock()
		provider, err := goose.NewProvider(goose.DialectSQLite3, conn.DB, migrationsFS)
		if err == nil {
			_, err = provider.UpTo(context.Background(), entryNameMigrationVersion-1)
		}
		migrateMu.Unlock()
		if err != nil {
			t.Fatalf("migrating to %d: %v", entryNameMigrationVersion-1, err)
		}
		pad, pair := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		for _, insert := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO request(id, scheme, method, host, path, request_raw, requested_at) VALUES(?, 'https', 'GET', 'example.com', '/old?a=1', '', ?)`, []any{pair, time.Now()}},
			{`INSERT INTO launchpad(id, name, description) VALUES(?, 'lp', '')`, []any{pad}},
			{`INSERT INTO launchpad_request(request_id, launchpad_id, position) VALUES(?, ?, 'a0')`, []any{pair, pad}},
		} {
			if _, err := conn.Exec(insert.query, insert.args...); err != nil {
				t.Fatalf("%s: %v", insert.query, err)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}

		dbConn, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("db.New() failed: %v", err)
		}
		repo := NewProxyRepo(dbConn)
		t.Cleanup(func() { repo.Close() })

		assertEntryNames(t, entryNames(t, repo, pad), map[uuid.UUID]string{pair: "/old?a=1"})
	})
}
