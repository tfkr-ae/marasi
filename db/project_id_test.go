package db

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
)

const projectIDMigrationVersion = 47

func TestProjectID(t *testing.T) {
	t.Parallel()

	t.Run("should mint a distinct UUIDv7 for every new project including template-seeded and in-memory databases", func(t *testing.T) {
		t.Parallel()
		// Force the emptyDBTemplate seeding path even if this test runs first.
		newDBCreates.Add(1)

		dir := t.TempDir()
		firstPath := filepath.Join(dir, "first.marasi")
		secondPath := filepath.Join(dir, "second.marasi")

		first := openTestProjectFile(t, firstPath)
		defer first.Close()
		second := openTestProjectFile(t, secondPath)
		defer second.Close()
		memOne := openTestProjectFile(t, ":memory:")
		defer memOne.Close()
		memTwo := openTestProjectFile(t, ":memory:")
		defer memTwo.Close()

		ids := make([]uuid.UUID, 0, 4)
		for _, repo := range []*Repository{first, second, memOne, memTwo} {
			id, err := repo.GetProjectID()
			if err != nil {
				t.Fatalf("reading project id: %v", err)
			}
			if id == uuid.Nil || id.Version() != 7 {
				t.Fatalf("\nwanted:\nvalid UUIDv7\ngot:\n%s (version %d)", id, id.Version())
			}
			if slices.Contains(ids, id) {
				t.Fatalf("\nwanted:\ndistinct project IDs for each new database\ngot:\nduplicate %s in %v", id, ids)
			}
			ids = append(ids, id)
		}
	})

	t.Run("should preserve project_id across close and reopen", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "persist.marasi")

		first := openTestProjectFile(t, path)
		want, err := first.GetProjectID()
		if err != nil {
			t.Fatalf("reading project id: %v", err)
		}
		if want == uuid.Nil || want.Version() != 7 {
			t.Fatalf("\nwanted:\nvalid UUIDv7\ngot:\n%s (version %d)", want, want.Version())
		}
		if err := first.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}

		reopened := openTestProjectFile(t, path)
		defer reopened.Close()
		got, err := reopened.GetProjectID()
		if err != nil {
			t.Fatalf("reading reopened project id: %v", err)
		}
		if got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should migrate a pre-Phase-2 project to generate a persistent UUIDv7 once", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "legacy.marasi")

		conn := openProjectAtVersion(t, path, projectIDMigrationVersion-1)
		if err := conn.Close(); err != nil {
			t.Fatalf("closing legacy db: %v", err)
		}

		migrated := openTestProjectFile(t, path)
		want, err := migrated.GetProjectID()
		if err != nil {
			t.Fatalf("reading migrated project id: %v", err)
		}
		if want == uuid.Nil || want.Version() != 7 {
			t.Fatalf("\nwanted:\nvalid UUIDv7\ngot:\n%s (version %d)", want, want.Version())
		}
		if err := migrated.Close(); err != nil {
			t.Fatalf("closing migrated db: %v", err)
		}

		reopened := openTestProjectFile(t, path)
		defer reopened.Close()
		got, err := reopened.GetProjectID()
		if err != nil {
			t.Fatalf("reading reopened project id: %v", err)
		}
		if got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should drop project_id column when rolled back", func(t *testing.T) {
		t.Parallel()
		repo := setupTestDB(t)

		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("migrations fs: %v", err)
		}
		provider, err := newMigrationProvider(repo.writer.DB, migrationsFS)
		if err == nil {
			_, err = provider.DownTo(context.Background(), projectIDMigrationVersion-1)
		}
		if err != nil {
			t.Fatalf("rolling back: %v", err)
		}

		var count int
		if err := repo.reader.Get(&count, `SELECT count(*) FROM pragma_table_info('app') WHERE name = 'project_id'`); err != nil {
			t.Fatalf("reading app columns: %v", err)
		}
		if count != 0 {
			t.Fatalf("\nwanted:\napp.project_id dropped\ngot:\ncolumn present")
		}
	})

	t.Run("should mint a fresh UUIDv7 with ResetProjectID without leaving sidecars", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "copy.marasi")
		repo := openTestProjectFile(t, path)
		original, err := repo.GetProjectID()
		if err != nil {
			t.Fatalf("reading original project id: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}
		snapshot := filepath.Join(dir, "snapshot.marasi")
		if err := SnapshotProject(path, snapshot); err != nil {
			t.Fatalf("snapshotting: %v", err)
		}

		minted, err := ResetProjectID(snapshot)
		if err != nil {
			t.Fatalf("resetting project id: %v", err)
		}
		if minted == uuid.Nil || minted.Version() != 7 || minted == original {
			t.Fatalf("\nwanted:\nfresh UUIDv7 distinct from %s\ngot:\n%s (version %d)", original, minted, minted.Version())
		}
		if names := projectDirNames(t, dir); !slices.Equal(names, []string{"copy.marasi", "snapshot.marasi"}) {
			t.Fatalf("\nwanted:\nno sidecar files left beside snapshot\ngot:\n%v", names)
		}

		opened := openTestProjectFile(t, snapshot)
		defer opened.Close()
		got, err := opened.GetProjectID()
		if err != nil {
			t.Fatalf("reading snapshot project id: %v", err)
		}
		if got != minted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", minted, got)
		}
	})

	t.Run("should treat ResetProjectID on a pre-00047 database as a no-op", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "legacy.marasi")
		conn := openProjectAtVersion(t, path, projectIDMigrationVersion-1)
		if err := conn.Close(); err != nil {
			t.Fatalf("closing legacy db: %v", err)
		}

		minted, err := ResetProjectID(path)
		if err != nil {
			t.Fatalf("resetting legacy project id: %v", err)
		}
		if minted != uuid.Nil {
			t.Fatalf("\nwanted:\nuuid.Nil\ngot:\n%s", minted)
		}
	})
}
