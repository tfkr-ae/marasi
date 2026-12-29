package localstore

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
)

const workshopLocalMigrationVersion = 5

func TestWorkshopLocalStoreMigrationAndOperations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("should migrate workshop localstore tables up and down cleanly", func(t *testing.T) {
		store, err := Open(ctx, t.TempDir())
		if err != nil {
			t.Fatalf("\nwanted:\nopened local store\ngot:\n%v", err)
		}
		defer store.Close()

		migrationsFS, err := fs.Sub(embedLocalMigrations, "migrations")
		if err != nil {
			t.Fatalf("\nwanted:\nlocal migrations fs\ngot:\n%v", err)
		}
		provider, err := goose.NewProvider(
			goose.DialectSQLite3,
			store.writer.DB,
			migrationsFS,
			goose.WithDisableGlobalRegistry(true),
		)
		if err != nil {
			t.Fatalf("\nwanted:\ngoose provider\ngot:\n%v", err)
		}

		for _, table := range []string{"workshop_library_snippets", "workshop_hook_trust"} {
			var name string
			if err := store.reader.Get(&name, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table); err != nil {
				t.Fatalf("\nwanted:\ntable %s\ngot:\n%v", table, err)
			}
		}

		if _, err := provider.DownTo(ctx, workshopLocalMigrationVersion-1); err != nil {
			t.Fatalf("\nwanted:\ndown migration\ngot:\n%v", err)
		}
		for _, table := range []string{"workshop_library_snippets", "workshop_hook_trust"} {
			var count int
			if err := store.reader.Get(&count, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table); err != nil {
				t.Fatalf("\nwanted:\ntable check\ngot:\n%v", err)
			}
			if count != 0 {
				t.Fatalf("\nwanted:\ntable %s dropped\ngot:\nstill exists", table)
			}
		}

		if _, err := provider.UpTo(ctx, workshopLocalMigrationVersion); err != nil {
			t.Fatalf("\nwanted:\nre-up migration\ngot:\n%v", err)
		}
	})

	t.Run("should manage library snippets, project hook trust, library hook links, and path migration", func(t *testing.T) {
		store, err := Open(ctx, t.TempDir())
		if err != nil {
			t.Fatalf("\nwanted:\nopened local store\ngot:\n%v", err)
		}
		defer store.Close()

		now := time.Now().UTC().Truncate(time.Millisecond)
		libHook := &domain.WorkshopSnippet{
			ID:        uuid.Must(uuid.NewV7()),
			Name:      "Global Tag Hook",
			Kind:      domain.WorkshopSnippetKindHook,
			Code:      "return { request = function(req) end }",
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := store.CreateWorkshopLibrarySnippet(ctx, libHook); err != nil {
			t.Fatalf("\nwanted:\ncreated library snippet\ngot:\n%v", err)
		}

		got, err := store.GetWorkshopLibrarySnippet(ctx, libHook.ID)
		if err != nil || got.Name != libHook.Name {
			t.Fatalf("\nwanted:\n%s\ngot:\n%+v (%v)", libHook.Name, got, err)
		}

		digest := domain.WorkshopHookCodeDigest("return { request = function(req) end }")
		projSnippetID := uuid.Must(uuid.NewV7()).String()
		projID := uuid.Must(uuid.NewV7()).String()
		oldPath := "/tmp/project-a.marasi"
		newPath := "/tmp/project-b.marasi"

		if err := store.TrustProjectWorkshopHook(ctx, oldPath, projID, projSnippetID, digest); err != nil {
			t.Fatalf("\nwanted:\ntrusted project hook\ngot:\n%v", err)
		}
		trusted, err := store.IsProjectWorkshopHookTrusted(ctx, oldPath, projID, projSnippetID, digest)
		if err != nil || !trusted {
			t.Fatalf("\nwanted:\ntrusted=true\ngot:\n%v (%v)", trusted, err)
		}
		// Wrong digest or path must not match.
		otherDigest := domain.WorkshopHookCodeDigest("return { request = function(req) req:drop() end }")
		if ok, err := store.IsProjectWorkshopHookTrusted(ctx, oldPath, projID, projSnippetID, otherDigest); err != nil || ok {
			t.Fatalf("\nwanted:\ntrusted=false for changed digest\ngot:\n%v (%v)", ok, err)
		}

		// Library active hook link.
		if err := store.SetActiveLibraryWorkshopHook(ctx, oldPath, projID, libHook.ID); err != nil {
			t.Fatalf("\nwanted:\nset library hook link\ngot:\n%v", err)
		}
		activeLib, ok, err := store.GetActiveLibraryWorkshopHook(ctx, oldPath, projID)
		if err != nil || !ok || activeLib != libHook.ID {
			t.Fatalf("\nwanted:\nactive lib hook %s\ngot:\n%s ok=%v (%v)", libHook.ID, activeLib, ok, err)
		}

		// Rename migration moves both trust and library link to newPath.
		if err := store.MigrateProjectActivationPath(ctx, oldPath, newPath, projID); err != nil {
			t.Fatalf("\nwanted:\nmigrated paths\ngot:\n%v", err)
		}
		if ok, err := store.IsProjectWorkshopHookTrusted(ctx, newPath, projID, projSnippetID, digest); err != nil || !ok {
			t.Fatalf("\nwanted:\ntrusted at newPath\ngot:\n%v (%v)", ok, err)
		}
		if gotLib, ok, err := store.GetActiveLibraryWorkshopHook(ctx, newPath, projID); err != nil || !ok || gotLib != libHook.ID {
			t.Fatalf("\nwanted:\nactive lib hook at newPath\ngot:\n%s ok=%v (%v)", gotLib, ok, err)
		}

		// Deleting library snippet removes its active link too.
		if err := store.DeleteWorkshopLibrarySnippet(ctx, libHook.ID); err != nil {
			t.Fatalf("\nwanted:\ndeleted library snippet\ngot:\n%v", err)
		}
		if _, err := store.GetWorkshopLibrarySnippet(ctx, libHook.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound\ngot:\n%v", err)
		}
		if _, ok, err := store.GetActiveLibraryWorkshopHook(ctx, newPath, projID); err != nil || ok {
			t.Fatalf("\nwanted:\nlibrary link cleared on delete\ngot:\nok=%v (%v)", ok, err)
		}
	})
}
