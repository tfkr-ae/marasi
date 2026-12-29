package db

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/db/migrations"
	"github.com/tfkr-ae/marasi/domain"
)

const workshopMigrationVersion = 52

func TestWorkshopMigrationUpAndDown(t *testing.T) {
	t.Parallel()

	t.Run("should migrate workshop tables up and down cleanly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "workshop-mig.marasi")
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("\nwanted:\nopened project db\ngot:\n%v", err)
		}
		defer conn.Close()

		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("\nwanted:\nmigrations fs\ngot:\n%v", err)
		}
		provider, err := goose.NewProvider(
			goose.DialectSQLite3,
			conn.writer.DB,
			migrationsFS,
			goose.WithDisableGlobalRegistry(true),
			goose.WithGoMigrations(migrations.GoMigrations()...),
		)
		if err != nil {
			t.Fatalf("\nwanted:\ngoose provider\ngot:\n%v", err)
		}

		for _, table := range []string{"workshop_snippets", "workshop_runs", "workshop_hook_sessions"} {
			var name string
			if err := conn.reader.Get(&name, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table); err != nil {
				t.Fatalf("\nwanted:\ntable %s after up\ngot:\n%v", table, err)
			}
		}

		if _, err := provider.DownTo(context.Background(), workshopMigrationVersion-1); err != nil {
			t.Fatalf("\nwanted:\ndown migration to v%d\ngot:\n%v", workshopMigrationVersion-1, err)
		}
		for _, table := range []string{"workshop_snippets", "workshop_runs", "workshop_hook_sessions"} {
			var count int
			if err := conn.reader.Get(&count, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table); err != nil {
				t.Fatalf("\nwanted:\ntable check\ngot:\n%v", err)
			}
			if count != 0 {
				t.Fatalf("\nwanted:\ntable %s dropped on down\ngot:\nstill exists", table)
			}
		}

		if _, err := provider.UpTo(context.Background(), workshopMigrationVersion); err != nil {
			t.Fatalf("\nwanted:\nre-up migration to v%d\ngot:\n%v", workshopMigrationVersion, err)
		}
	})
}

func TestWorkshopRepository(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "workshop-repo.marasi")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn, err := New(path, logger)
	if err != nil {
		t.Fatalf("\nwanted:\nopened project db\ngot:\n%v", err)
	}
	repo := NewProxyRepo(conn)
	t.Cleanup(func() { _ = repo.Close() })

	t.Run("should create, update, list, mark single active hook, and delete project snippets", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		s1 := &domain.WorkshopSnippet{
			ID:        uuid.Must(uuid.NewV7()),
			Name:      "Script One",
			Kind:      domain.WorkshopSnippetKindScript,
			Code:      "return { ok = true }",
			CreatedAt: now,
			UpdatedAt: now,
		}
		s2 := &domain.WorkshopSnippet{
			ID:        uuid.Must(uuid.NewV7()),
			Name:      "Hook A",
			Kind:      domain.WorkshopSnippetKindHook,
			Code:      "return { request = function(req) end }",
			CreatedAt: now.Add(time.Second),
			UpdatedAt: now.Add(time.Second),
		}
		s3 := &domain.WorkshopSnippet{
			ID:        uuid.Must(uuid.NewV7()),
			Name:      "Hook B",
			Kind:      domain.WorkshopSnippetKindHook,
			Code:      "return { response = function(res) end }",
			CreatedAt: now.Add(2 * time.Second),
			UpdatedAt: now.Add(2 * time.Second),
		}
		for _, s := range []*domain.WorkshopSnippet{s1, s2, s3} {
			if err := repo.CreateWorkshopSnippet(ctx, s); err != nil {
				t.Fatalf("\nwanted:\ncreated snippet %s\ngot:\n%v", s.Name, err)
			}
		}

		// Set s2 as active hook, then switch to s3 — only s3 stays active.
		if err := repo.SetActiveWorkshopHookSnippet(ctx, &s2.ID); err != nil {
			t.Fatalf("\nwanted:\nactive hook s2\ngot:\n%v", err)
		}
		active, err := repo.GetActiveWorkshopHookSnippet(ctx)
		if err != nil || active == nil || active.ID != s2.ID {
			t.Fatalf("\nwanted:\nactive hook %s\ngot:\n%+v (%v)", s2.ID, active, err)
		}
		if err := repo.SetActiveWorkshopHookSnippet(ctx, &s3.ID); err != nil {
			t.Fatalf("\nwanted:\nactive hook s3\ngot:\n%v", err)
		}
		active, err = repo.GetActiveWorkshopHookSnippet(ctx)
		if err != nil || active == nil || active.ID != s3.ID {
			t.Fatalf("\nwanted:\nactive hook %s\ngot:\n%+v (%v)", s3.ID, active, err)
		}
		if err := repo.SetActiveWorkshopHookSnippet(ctx, nil); err != nil {
			t.Fatalf("\nwanted:\ncleared active hook\ngot:\n%v", err)
		}
		active, err = repo.GetActiveWorkshopHookSnippet(ctx)
		if err != nil || active != nil {
			t.Fatalf("\nwanted:\nno active hook\ngot:\n%+v (%v)", active, err)
		}

		s1.Name = "Script One Updated"
		s1.UpdatedAt = now.Add(5 * time.Second)
		if err := repo.UpdateWorkshopSnippet(ctx, s1); err != nil {
			t.Fatalf("\nwanted:\nupdated snippet\ngot:\n%v", err)
		}
		items, err := repo.ListWorkshopSnippets(ctx)
		if err != nil || len(items) != 3 || items[0].ID != s1.ID {
			t.Fatalf("\nwanted:\n3 snippets newest-updated first (%s)\ngot:\n%+v (%v)", s1.ID, items, err)
		}

		if err := repo.DeleteWorkshopSnippet(ctx, s1.ID); err != nil {
			t.Fatalf("\nwanted:\ndeleted snippet\ngot:\n%v", err)
		}
		if _, err := repo.GetWorkshopSnippet(ctx, s1.ID); !errors.Is(err, domain.ErrWorkshopSnippetNotFound) {
			t.Fatalf("\nwanted:\nErrWorkshopSnippetNotFound\ngot:\n%v", err)
		}
	})

	t.Run("should prune workshop_runs to 100 newest rows and workshop_hook_sessions to 50 newest rows", func(t *testing.T) {
		base := time.Now().UTC().Truncate(time.Millisecond)
		var newestRunID uuid.UUID
		for i := range 105 {
			id := uuid.Must(uuid.NewV7())
			newestRunID = id
			run := &domain.WorkshopRun{
				ID:           id,
				SnippetName:  "run",
				Scope:        domain.WorkshopScopeProject,
				CodeSnapshot: "return 1",
				Status:       domain.WorkshopRunStatusOK,
				DurationMS:   int64(i),
				Result:       i,
				Logs:         []domain.WorkshopLogEntry{},
				StartedAt:    base.Add(time.Duration(i) * time.Millisecond),
			}
			if err := repo.InsertWorkshopRun(ctx, run, domain.MaxWorkshopRunHistory); err != nil {
				t.Fatalf("\nwanted:\ninserted run %d\ngot:\n%v", i, err)
			}
		}
		runs, err := repo.ListWorkshopRuns(ctx, 200)
		if err != nil {
			t.Fatalf("\nwanted:\nruns list\ngot:\n%v", err)
		}
		if len(runs) != domain.MaxWorkshopRunHistory {
			t.Fatalf("\nwanted:\n%d runs after pruning\ngot:\n%d", domain.MaxWorkshopRunHistory, len(runs))
		}
		if runs[0].ID != newestRunID {
			t.Fatalf("\nwanted:\nnewest run %s first\ngot:\n%s", newestRunID, runs[0].ID)
		}

		var newestSessionID uuid.UUID
		for i := range 55 {
			id := uuid.Must(uuid.NewV7())
			newestSessionID = id
			sess := &domain.WorkshopHookSession{
				ID:          id,
				SnippetName: "hook",
				Scope:       domain.WorkshopScopeProject,
				AttachedAt:  base.Add(time.Duration(i) * time.Millisecond),
				Hits:        int64(i),
				Logs:        []domain.WorkshopLogEntry{},
			}
			if err := repo.InsertWorkshopHookSession(ctx, sess, domain.MaxWorkshopHookSessions); err != nil {
				t.Fatalf("\nwanted:\ninserted session %d\ngot:\n%v", i, err)
			}
		}
		sessions, err := repo.ListWorkshopHookSessions(ctx, 100)
		if err != nil {
			t.Fatalf("\nwanted:\nsessions list\ngot:\n%v", err)
		}
		if len(sessions) != domain.MaxWorkshopHookSessions {
			t.Fatalf("\nwanted:\n%d sessions after pruning\ngot:\n%d", domain.MaxWorkshopHookSessions, len(sessions))
		}
		if sessions[0].ID != newestSessionID {
			t.Fatalf("\nwanted:\nnewest session %s first\ngot:\n%s", newestSessionID, sessions[0].ID)
		}
	})
}
