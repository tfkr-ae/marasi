package db

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
)

// armoryPausedMigrationVersion is the migration that lets a run be paused.
const armoryPausedMigrationVersion = 37

func TestArmoryPausedMigration(t *testing.T) {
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
		_, err = provider.UpTo(context.Background(), armoryPausedMigrationVersion-1)
	}
	migrateMu.Unlock()
	if err != nil {
		t.Fatalf("migrating to %d: %v", armoryPausedMigrationVersion-1, err)
	}
	const templateID, runID, attemptID = "0193802f-f0e7-73d9-a764-06d21e367809", "01938032-1b17-7243-b035-e6a9f4645904", "01938032-1b17-7243-b035-e6a9f4645905"
	for _, statement := range []string{
		`INSERT INTO armory_template (id, name, raw_template, request_framing) VALUES ('` + templateID + `', 'Login', 'GET / HTTP/1.1', 'grpc')`,
		`INSERT INTO armory_run (id, template_id, template_snapshot, use_https, wordlists, status, attack_type, max_concurrent, created_at, started_at, finished_at, template_framing)
			VALUES ('` + runID + `', '` + templateID + `', 'GET / HTTP/1.1', TRUE, '["words.txt"]', 'complete', 'harpoon', 3, '2026-09-17 10:30:00', '2026-09-17 10:31:00', '2026-09-17 10:32:00', 'grpc')`,
		`INSERT INTO armory_failed_attempt (id, run_id, payloads, error, created_at) VALUES ('` + attemptID + `', '` + runID + `', '[]', 'bad', '2026-09-17 10:31:30')`,
	} {
		if _, err := conn.Exec(statement); err != nil {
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

	run, err := repo.GetArmoryRun(uuid.MustParse(runID))
	if err != nil {
		t.Fatalf("getting migrated run: %v", err)
	}
	if run.Status != domain.ArmoryRunCompleted || run.TemplateFraming != "grpc" || run.MaxConcurrent != 3 || !run.UseHTTPS || run.FinishedAt == nil || run.Progress.FailedAttempts != 1 {
		t.Fatalf("\nwanted:\nthe complete run with its failed attempt kept\ngot:\n%+v", run)
	}

	run.Status = domain.ArmoryRunPaused
	if err := repo.UpdateArmoryRun(run); err != nil {
		t.Fatalf("\nwanted:\npaused stored\ngot:\n%v", err)
	}

	var violations int
	if err := dbConn.Reader().Get(&violations, `SELECT COUNT(*) FROM pragma_foreign_key_check`); err != nil {
		t.Fatalf("checking foreign keys: %v", err)
	}
	var foreignKeys int
	if err := dbConn.Writer().Get(&foreignKeys, `PRAGMA foreign_keys`); err != nil {
		t.Fatalf("reading foreign_keys: %v", err)
	}
	if violations != 0 || foreignKeys != 1 {
		t.Fatalf("\nwanted:\nno violations, foreign keys on\ngot:\n%d violations, foreign_keys=%d", violations, foreignKeys)
	}
	if err := repo.DeleteArmoryRun(run.ID); err != nil {
		t.Fatalf("deleting run: %v", err)
	}
	var attempts int
	if err := dbConn.Reader().Get(&attempts, `SELECT COUNT(*) FROM armory_failed_attempt`); err != nil {
		t.Fatalf("counting failed attempts: %v", err)
	}
	if attempts != 0 {
		t.Fatalf("\nwanted:\nthe failed attempt deleted with its run\ngot:\n%d left", attempts)
	}
}
