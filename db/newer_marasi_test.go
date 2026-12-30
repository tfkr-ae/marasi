package db

import (
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// markMigratedByNewerMarasi records a migration this build does not have.
func markMigratedByNewerMarasi(t *testing.T, connection *sqlx.DB) {
	t.Helper()
	if _, err := connection.Exec(`INSERT INTO goose_db_version (version_id, is_applied) SELECT MAX(version_id) + 1, 1 FROM goose_db_version`); err != nil {
		t.Fatalf("recording a newer migration: %v", err)
	}
}

// filesIn returns the content of each file in dir by name. It leaves out -shm
// files, which hold only locks and an index any reader may rebuild.
func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), "-shm") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(body)
	}
	return files
}

func TestProjectMigratedByNewerMarasi(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// newer leaves a project a newer Marasi migrated in its own directory.
	newer := func(t *testing.T, finish string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "newer.marasi")
		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("creating project: %v", err)
		}
		markMigratedByNewerMarasi(t, conn.Writer())
		if err := conn.Close(); err != nil {
			t.Fatalf("closing project: %v", err)
		}
		if finish != "" {
			raw, err := sqlx.Connect("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(finish); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	assertRefusedUntouched := func(t *testing.T, path string) {
		t.Helper()
		before := filesIn(t, filepath.Dir(path))
		conn, err := New(path, logger)
		if err == nil {
			conn.Close()
		}
		if !errors.Is(err, domain.ErrNewerMarasi) || !strings.HasPrefix(err.Error(), path+": ") {
			t.Fatalf("\nwanted:\n%s: %v\ngot:\n%v", path, domain.ErrNewerMarasi, err)
		}
		if after := filesIn(t, filepath.Dir(path)); !maps.Equal(before, after) {
			t.Fatal("\nwanted:\nthe project's files unchanged\ngot:\nchanged files")
		}
	}

	t.Run("should refuse a closed project and leave it as it was", func(t *testing.T) {
		assertRefusedUntouched(t, newer(t, ""))
	})

	t.Run("should refuse an exported project without turning on its write-ahead log", func(t *testing.T) {
		assertRefusedUntouched(t, newer(t, "PRAGMA journal_mode = DELETE"))
	})

	t.Run("should refuse a project whose newer migration is still in a leftover -wal", func(t *testing.T) {
		live := filepath.Join(t.TempDir(), "live.marasi")
		conn, err := New(live, logger)
		if err != nil {
			t.Fatalf("creating project: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Writer().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			t.Fatal(err)
		}
		markMigratedByNewerMarasi(t, conn.Writer())
		path := filepath.Join(t.TempDir(), "crashed.marasi")
		for _, suffix := range []string{"", "-wal"} {
			body, err := os.ReadFile(live + suffix)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+suffix, body, 0600); err != nil {
				t.Fatal(err)
			}
		}
		assertRefusedUntouched(t, path)
	})

	t.Run("should refuse to copy it", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "copy.marasi")
		if err := SnapshotProject(newer(t, ""), destination); !errors.Is(err, domain.ErrNewerMarasi) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrNewerMarasi, err)
		}
		if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nno copy\ngot:\n%v", err)
		}
	})
}
