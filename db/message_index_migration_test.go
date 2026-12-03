package db

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
)

const messageIndexMigrationVersion = 38

func TestMessageIndexMigration(t *testing.T) {
	t.Parallel()

	t.Run("should register message_index in SearchIndexJobs", func(t *testing.T) {
		if !slices.Contains(domain.SearchIndexJobs, domain.JobMessageIndex) {
			t.Fatalf("\nwanted:\n%s in domain.SearchIndexJobs\ngot:\n%v", domain.JobMessageIndex, domain.SearchIndexJobs)
		}
	})

	t.Run("should create message_index schema and round-trip up and down cleanly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "project.marasi")
		conn, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}

		// Verify tables, indexes, and deletemerge=0 exist after up migration.
		for _, table := range []string{"message_index_key", "message_index", "message_index_pending"} {
			var count int
			if err := conn.Reader().Get(&count, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table); err != nil || count != 1 {
				t.Fatalf("\nwanted:\ntable %s present\ngot:\ncount=%d err=%v", table, count, err)
			}
		}

		// Verify message_index_pending is WITHOUT ROWID (no rowid column).
		var withoutRowID int
		if err := conn.Reader().Get(&withoutRowID, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'message_index_pending' AND sql LIKE '%WITHOUT ROWID%'`); err != nil || withoutRowID != 1 {
			t.Fatalf("\nwanted:\nmessage_index_pending WITHOUT ROWID\ngot:\ncount=%d err=%v", withoutRowID, err)
		}

		// Verify indexes supporting (request_id, kind, id) and (connection_id, id).
		checkIndex := func(wantCols []string) {
			t.Helper()
			var indexNames []string
			if err := conn.Reader().Select(&indexNames, `SELECT name FROM pragma_index_list('message_index_key')`); err != nil {
				t.Fatalf("listing indexes on message_index_key: %v", err)
			}
			for _, name := range indexNames {
				var cols []string
				if err := conn.Reader().Select(&cols, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, name); err != nil {
					t.Fatalf("reading index info %s: %v", name, err)
				}
				if slices.Equal(cols, wantCols) {
					return
				}
			}
			t.Fatalf("\nwanted:\nan index on message_index_key(%v)\ngot:\nindexes %v", wantCols, indexNames)
		}
		checkIndex([]string{"request_id", "kind", "id"})
		checkIndex([]string{"connection_id", "id"})

		var wsIdxCount int
		if err := conn.Reader().Get(&wsIdxCount, `SELECT count(*) FROM sqlite_schema WHERE type = 'index' AND name = 'idx_ws_msgs_connection_id_id'`); err != nil || wsIdxCount != 1 {
			t.Fatalf("\nwanted:\nidx_ws_msgs_connection_id_id present\ngot:\ncount=%d err=%v", wsIdxCount, err)
		}

		var deletemerge string
		if err := conn.Reader().Get(&deletemerge, `SELECT v FROM message_index_config WHERE k = 'deletemerge'`); err != nil || deletemerge != "0" {
			t.Fatalf("\nwanted:\nmessage_index deletemerge 0\ngot:\n%q, %v", deletemerge, err)
		}

		// Seed rows in all three tables plus a background_job row, then migrate down to 37.
		reqID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		msgID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := conn.Writer().Exec(`INSERT INTO request (id, scheme, method, host, path, request_raw, requested_at) VALUES (?, 'https', 'GET', 'example.com', '/ws', 'GET /ws HTTP/1.1', ?)`, reqID, now); err != nil {
			t.Fatalf("seeding request: %v", err)
		}
		if _, err := conn.Writer().Exec(`INSERT INTO message_index_key (kind, message_id, request_id, connection_id) VALUES ('websocket', ?, ?, ?)`, msgID, reqID, connID); err != nil {
			t.Fatalf("seeding message_index_key: %v", err)
		}
		var keyID int64
		if err := conn.Reader().Get(&keyID, `SELECT id FROM message_index_key WHERE message_id = ?`, msgID); err != nil {
			t.Fatalf("reading key id: %v", err)
		}
		if _, err := conn.Writer().Exec(`INSERT INTO message_index (rowid, payload, metadata) VALUES (?, 'hello world', '{"tag":"ws"}')`, keyID); err != nil {
			t.Fatalf("seeding message_index: %v", err)
		}
		if _, err := conn.Writer().Exec(`INSERT INTO message_index_pending (kind, message_id) VALUES ('websocket', ?)`, msgID); err != nil {
			t.Fatalf("seeding message_index_pending: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing db: %v", err)
		}

		// Migrate down one version (to 37) and verify cleanup.
		raw, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatalf("connecting raw: %v", err)
		}
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("migrations fs: %v", err)
		}
		migrateMu.Lock()
		provider, err := goose.NewProvider(goose.DialectSQLite3, raw.DB, migrationsFS)
		if err == nil {
			_, err = provider.DownTo(context.Background(), messageIndexMigrationVersion-1)
		}
		migrateMu.Unlock()
		if err != nil {
			raw.Close()
			t.Fatalf("migrating down to %d: %v", messageIndexMigrationVersion-1, err)
		}

		for _, table := range []string{"message_index_key", "message_index", "message_index_pending"} {
			var count int
			if err := raw.Get(&count, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table); err != nil || count != 0 {
				raw.Close()
				t.Fatalf("\nwanted:\ntable %s dropped after down migration\ngot:\ncount=%d err=%v", table, count, err)
			}
		}
		var wsIdxDown int
		if err := raw.Get(&wsIdxDown, `SELECT count(*) FROM sqlite_schema WHERE type = 'index' AND name = 'idx_ws_msgs_connection_id_id'`); err != nil || wsIdxDown != 0 {
			raw.Close()
			t.Fatalf("\nwanted:\nidx_ws_msgs_connection_id_id dropped after down migration\ngot:\ncount=%d err=%v", wsIdxDown, err)
		}
		var jobCount int
		if err := raw.Get(&jobCount, `SELECT count(*) FROM background_job WHERE name = ?`, domain.JobMessageIndex); err != nil || jobCount != 0 {
			raw.Close()
			t.Fatalf("\nwanted:\nmessage_index background_job row deleted after down migration\ngot:\ncount=%d err=%v", jobCount, err)
		}
		var violations int
		if err := raw.Get(&violations, `SELECT count(*) FROM pragma_foreign_key_check`); err != nil || violations != 0 {
			raw.Close()
			t.Fatalf("\nwanted:\nno foreign key violations after down migration\ngot:\n%d, %v", violations, err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing raw: %v", err)
		}

		// Re-open with db.New to verify migrating back up to 38 succeeds cleanly.
		reopened, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("reopening after down migration: %v", err)
		}
		defer reopened.Close()
		var jobComplete bool
		if err := reopened.Reader().Get(&jobComplete, `SELECT complete FROM background_job WHERE name = ?`, domain.JobMessageIndex); err != nil || !jobComplete {
			t.Fatalf("\nwanted:\nmessage_index job reconciled as complete on project with no messages\ngot:\ncomplete=%v err=%v", jobComplete, err)
		}
	})
}
