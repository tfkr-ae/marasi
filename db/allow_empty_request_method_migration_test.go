package db

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
)

const allowEmptyMethodMigrationVersion = 44

func TestAllowEmptyRequestMethodMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "project.db")
	conn, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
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
		_, err = provider.UpTo(context.Background(), allowEmptyMethodMigrationVersion-1)
	}
	migrateMu.Unlock()
	if err != nil {
		t.Fatalf("migrating to %d: %v", allowEmptyMethodMigrationVersion-1, err)
	}

	const existingID, launchpadID = "0193802f-f0e7-73d9-a764-06d21e367809", "01938032-1b17-7243-b035-e6a9f4645904"
	for _, stmt := range []string{
		`INSERT INTO launchpad (id, name, description) VALUES ('` + launchpadID + `', 'raw', '')`,
		`INSERT INTO request (id, scheme, method, host, path, request_raw, requested_at, metadata, length, client_protocol, origin_protocol)
			VALUES ('` + existingID + `', 'https', 'GET', 'example.com', '/before', X'474554', '2026-09-17 10:30:00', '{}', NULL, 'http/1.1', 'http/1.1')`,
		`INSERT INTO pair_number (request_id, number) VALUES ('` + existingID + `', 1)`,
		`INSERT INTO launchpad_request (request_id, launchpad_id, position, name) VALUES ('` + existingID + `', '` + launchpadID + `', 1, '/before')`,
		`INSERT INTO notes (request_id, note) VALUES ('` + existingID + `', 'keep me')`,
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("seeding: %v", err)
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

	existing, err := repo.GetRequestResponseRow(uuid.MustParse(existingID))
	if err != nil {
		t.Fatalf("reading migrated pair: %v", err)
	}
	if existing.Request.Method != "GET" || existing.Note != "keep me" {
		t.Fatalf("migrated pair\nwanted:\nGET + note\ngot:\n%q note=%q", existing.Request.Method, existing.Note)
	}

	rawID := uuid.Must(uuid.NewV7())
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID:             rawID,
		Scheme:         "http",
		Method:         "",
		Host:           "127.0.0.1:9000",
		Path:           "",
		Raw:            domain.RawField([]byte{0x00, 0x01, 0x02}),
		Metadata:       map[string]any{"raw": true},
		RequestedAt:    time.Now(),
		ClientProtocol: domain.ProtocolHTTP1,
		OriginProtocol: domain.ProtocolHTTP1,
	}); err != nil {
		t.Fatalf("inserting empty-method raw request: %v", err)
	}
	got, err := repo.GetRequestResponseRow(rawID)
	if err != nil {
		t.Fatalf("reading empty-method raw request: %v", err)
	}
	if got.Request.Method != "" || got.Request.Path != "" || got.Request.Host != "127.0.0.1:9000" {
		t.Fatalf("empty-method pair\nwanted:\nmethod='' path='' host='127.0.0.1:9000'\ngot:\nmethod=%q path=%q host=%q",
			got.Request.Method, got.Request.Path, got.Request.Host)
	}

	var violations, foreignKeys, legacyAlter int
	if err := dbConn.Reader().Get(&violations, `SELECT COUNT(*) FROM pragma_foreign_key_check`); err != nil {
		t.Fatalf("checking foreign keys: %v", err)
	}
	if err := dbConn.Writer().Get(&foreignKeys, `PRAGMA foreign_keys`); err != nil {
		t.Fatalf("reading foreign_keys: %v", err)
	}
	if err := dbConn.Writer().Get(&legacyAlter, `PRAGMA legacy_alter_table`); err != nil {
		t.Fatalf("reading legacy_alter_table: %v", err)
	}
	if violations != 0 || foreignKeys != 1 || legacyAlter != 0 {
		t.Fatalf("\nwanted:\nviolations=0 foreign_keys=1 legacy_alter_table=0\ngot:\nviolations=%d foreign_keys=%d legacy_alter_table=%d",
			violations, foreignKeys, legacyAlter)
	}
}
