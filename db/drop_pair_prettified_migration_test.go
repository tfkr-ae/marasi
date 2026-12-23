package db

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
)

const dropPairPrettifiedMigrationVersion = 42

func openProjectAtVersion(t *testing.T, path string, version int64) *sqlx.DB {
	t.Helper()
	raw, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("connecting raw: %v", err)
	}
	migrationsFS, err := fs.Sub(embedMigrations, "migrations")
	if err != nil {
		raw.Close()
		t.Fatalf("migrations fs: %v", err)
	}
	migrateMu.Lock()
	provider, err := goose.NewProvider(goose.DialectSQLite3, raw.DB, migrationsFS)
	if err == nil {
		_, err = provider.UpTo(context.Background(), version)
	}
	migrateMu.Unlock()
	if err != nil {
		raw.Close()
		t.Fatalf("migrating up to %d: %v", version, err)
	}
	return raw
}

func insertRawRequest(t *testing.T, raw *sqlx.DB, metadata string) uuid.UUID {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("generating uuid: %v", err)
	}
	_, err = raw.Exec(
		`INSERT INTO request (id, scheme, method, host, path, request_raw, metadata, requested_at)
		 VALUES (?, 'https', 'GET', 'example.com', '/', 'GET / HTTP/1.1', ?, ?)`,
		id, metadata, time.Now().UTC(),
	)
	if err != nil {
		t.Fatalf("inserting raw request: %v", err)
	}
	return id
}

func TestDropPairPrettifiedMigration(t *testing.T) {
	t.Parallel()

	t.Run("should scrub legacy prettified metadata when prettified_move is incomplete, drop pair_prettified, and delete the job row", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy.marasi")
		raw := openProjectAtVersion(t, path, dropPairPrettifiedMigrationVersion-1)

		legacyID := insertRawRequest(t, raw, `{"source":"old","prettified-request":"pretty req","prettified-response":"pretty res"}`)
		cleanID := insertRawRequest(t, raw, `{"source":"clean"}`)
		invalidID := insertRawRequest(t, raw, `not-json "prettified-request"`)
		if _, err := raw.Exec(`INSERT INTO pair_prettified (request_id, request, response) VALUES (?, 'p1', 'p2')`, cleanID); err != nil {
			raw.Close()
			t.Fatalf("inserting pair_prettified: %v", err)
		}
		if _, err := raw.Exec(`INSERT INTO background_job (name, version, complete, done, total) VALUES ('prettified_move', 1, 0, 0, 3)`); err != nil {
			raw.Close()
			t.Fatalf("inserting prettified_move job: %v", err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing raw: %v", err)
		}

		conn, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer conn.Close()
		repo := NewProxyRepo(conn)

		var tableCount int
		if err := conn.Reader().Get(&tableCount, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'pair_prettified'`); err != nil || tableCount != 0 {
			t.Fatalf("\nwanted:\npair_prettified dropped\ngot:\ncount=%d err=%v", tableCount, err)
		}
		var jobCount int
		if err := conn.Reader().Get(&jobCount, `SELECT count(*) FROM background_job WHERE name = 'prettified_move'`); err != nil || jobCount != 0 {
			t.Fatalf("\nwanted:\nprettified_move deleted from background_job\ngot:\ncount=%d err=%v", jobCount, err)
		}

		gotLegacy, err := repo.GetMetadata(legacyID)
		if err != nil {
			t.Fatalf("GetMetadata(legacyID): %v", err)
		}
		if want := map[string]any{"source": "old"}; !reflect.DeepEqual(gotLegacy, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, gotLegacy)
		}

		gotClean, err := repo.GetMetadata(cleanID)
		if err != nil {
			t.Fatalf("GetMetadata(cleanID): %v", err)
		}
		if want := map[string]any{"source": "clean"}; !reflect.DeepEqual(gotClean, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, gotClean)
		}

		var gotInvalid string
		if err := conn.Reader().Get(&gotInvalid, `SELECT metadata FROM request WHERE id = ?`, invalidID); err != nil {
			t.Fatalf("reading invalid metadata: %v", err)
		}
		if gotInvalid != `not-json "prettified-request"` {
			t.Fatalf("\nwanted:\ninvalid JSON left untouched\ngot:\n%q", gotInvalid)
		}
	})

	t.Run("should skip the scrub when prettified_move is already recorded as complete", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "complete.marasi")
		raw := openProjectAtVersion(t, path, dropPairPrettifiedMigrationVersion-1)

		// Plant a sentinel key while prettified_move is marked complete to
		// verify the migration's gate avoids scanning request.
		sentinelID := insertRawRequest(t, raw, `{"prettified-request":"sentinel"}`)
		if _, err := raw.Exec(`INSERT INTO background_job (name, version, complete, done, total) VALUES ('prettified_move', 1, 1, 1, 1)`); err != nil {
			raw.Close()
			t.Fatalf("inserting complete prettified_move job: %v", err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing raw: %v", err)
		}

		conn, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer conn.Close()
		repo := NewProxyRepo(conn)

		var jobCount int
		if err := conn.Reader().Get(&jobCount, `SELECT count(*) FROM background_job WHERE name = 'prettified_move'`); err != nil || jobCount != 0 {
			t.Fatalf("\nwanted:\nprettified_move deleted from background_job\ngot:\ncount=%d err=%v", jobCount, err)
		}
		got, err := repo.GetMetadata(sentinelID)
		if err != nil {
			t.Fatalf("GetMetadata(sentinelID): %v", err)
		}
		if want := map[string]any{"prettified-request": "sentinel"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\nscrub skipped when prettified_move was complete (%v)\ngot:\n%v", want, got)
		}
	})

	t.Run("should round-trip down and back up cleanly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "roundtrip.marasi")
		conn, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing db: %v", err)
		}

		raw, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatalf("connecting raw: %v", err)
		}
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			raw.Close()
			t.Fatalf("migrations fs: %v", err)
		}
		migrateMu.Lock()
		provider, err := goose.NewProvider(goose.DialectSQLite3, raw.DB, migrationsFS)
		if err == nil {
			_, err = provider.DownTo(context.Background(), dropPairPrettifiedMigrationVersion-1)
		}
		migrateMu.Unlock()
		if err != nil {
			raw.Close()
			t.Fatalf("migrating down: %v", err)
		}

		var tableCount int
		if err := raw.Get(&tableCount, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'pair_prettified'`); err != nil || tableCount != 1 {
			raw.Close()
			t.Fatalf("\nwanted:\npair_prettified restored after down migration\ngot:\ncount=%d err=%v", tableCount, err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing raw: %v", err)
		}

		reopened, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("reopening after down migration: %v", err)
		}
		defer reopened.Close()
		if err := reopened.Reader().Get(&tableCount, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'pair_prettified'`); err != nil || tableCount != 0 {
			t.Fatalf("\nwanted:\npair_prettified dropped after re-applying\ngot:\ncount=%d err=%v", tableCount, err)
		}
	})
}
