package migrationbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

func openTestSQLite(t *testing.T, path string) *sqlx.DB {
	t.Helper()
	db, err := sqlx.Connect("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("connecting sqlite %s: %v", path, err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func TestBackupCreateRestoreAndRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("should snapshot WAL data, restore exact pre-upgrade state, and remove temp dir", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "sample.marasi")
		db := openTestSQLite(t, dbPath)
		if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL); INSERT INTO items (id, name) VALUES (1, 'before');`); err != nil {
			db.Close()
			t.Fatalf("seeding db: %v", err)
		}

		// Backup captures uncheckpointed WAL writes.
		b, err := Create(ctx, db, dbPath, 0600)
		if err != nil {
			db.Close()
			t.Fatalf("Create: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(b.Path())
			if err != nil {
				db.Close()
				t.Fatalf("stat backup: %v", err)
			}
			if info.Mode().Perm() != 0600 {
				db.Close()
				t.Fatalf("\nwanted:\n0600 backup\ngot:\n%04o", info.Mode().Perm())
			}
		}

		// Simulate a partially applied migration mutating the DB.
		if _, err := db.Exec(`UPDATE items SET name = 'mutated' WHERE id = 1; INSERT INTO items (id, name) VALUES (2, 'partial');`); err != nil {
			db.Close()
			t.Fatalf("mutating db: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("closing db: %v", err)
		}

		sentinel := errors.New("migration 00099 failed")
		wrapped := RestoreOnFailure(sentinel, b)
		if !errors.Is(wrapped, sentinel) || !strings.Contains(wrapped.Error(), "restored to pre-upgrade state") {
			t.Fatalf("\nwanted:\nwrapped sentinel mentioning restore\ngot:\n%v", wrapped)
		}

		// Reopen and verify exact pre-upgrade state.
		reopened := openTestSQLite(t, dbPath)
		defer reopened.Close()
		var names []string
		if err := reopened.Select(&names, `SELECT name FROM items ORDER BY id`); err != nil {
			t.Fatalf("reading restored items: %v", err)
		}
		if len(names) != 1 || names[0] != "before" {
			t.Fatalf("\nwanted:\n[before]\ngot:\n%v", names)
		}

		// Ephemeral temp directory must be cleaned up.
		matches, _ := filepath.Glob(filepath.Join(dir, ".marasi-upgrade-*"))
		if len(matches) != 0 {
			t.Fatalf("\nwanted:\nno leftover upgrade dirs\ngot:\n%v", matches)
		}
	})

	t.Run("should follow symlinks without replacing the symlink itself", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require privileges on Windows")
		}
		targetDir := t.TempDir()
		linkDir := t.TempDir()
		realPath := filepath.Join(targetDir, "real.marasi")
		linkPath := filepath.Join(linkDir, "link.marasi")

		db := openTestSQLite(t, realPath)
		if _, err := db.Exec(`CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT); INSERT INTO kv VALUES ('a', 'v1');`); err != nil {
			db.Close()
			t.Fatalf("seeding: %v", err)
		}
		if err := os.Symlink(realPath, linkPath); err != nil {
			db.Close()
			t.Fatalf("symlink: %v", err)
		}

		b, err := Create(ctx, db, linkPath, 0)
		if err != nil {
			db.Close()
			t.Fatalf("Create through symlink: %v", err)
		}
		if _, err := db.Exec(`UPDATE kv SET v = 'v2' WHERE k = 'a'`); err != nil {
			db.Close()
			t.Fatalf("mutating: %v", err)
		}
		_ = db.Close()

		if err := b.Restore(); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("\nwanted:\nsymlink preserved\ngot:\ninfo=%v err=%v", info, err)
		}
		reopened := openTestSQLite(t, linkPath)
		defer reopened.Close()
		var got string
		if err := reopened.Get(&got, `SELECT v FROM kv WHERE k = 'a'`); err != nil || got != "v1" {
			t.Fatalf("\nwanted:\nv1\ngot:\n%q err=%v", got, err)
		}
	})

	t.Run("should report ExistsWithData accurately for missing, empty, and populated files", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing.marasi")
		ok, err := ExistsWithData(missing)
		if err != nil || ok {
			t.Fatalf("\nwanted:\nfalse, nil\ngot:\n%v, %v", ok, err)
		}

		empty := filepath.Join(dir, "empty.marasi")
		if err := os.WriteFile(empty, nil, 0600); err != nil {
			t.Fatalf("creating empty file: %v", err)
		}
		ok, err = ExistsWithData(empty)
		if err != nil || ok {
			t.Fatalf("\nwanted:\nfalse, nil for 0-byte file\ngot:\n%v, %v", ok, err)
		}

		populated := filepath.Join(dir, "populated.marasi")
		if err := os.WriteFile(populated, []byte("sqlite"), 0600); err != nil {
			t.Fatalf("writing populated file: %v", err)
		}
		ok, err = ExistsWithData(populated)
		if err != nil || !ok {
			t.Fatalf("\nwanted:\ntrue, nil\ngot:\n%v, %v", ok, err)
		}
	})
}

func TestCheckForeignKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fk.marasi")
	db := openTestSQLite(t, dbPath)
	defer db.Close()

	if _, err := db.Exec(`
		CREATE TABLE parent (id TEXT PRIMARY KEY);
		CREATE TABLE child (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent(id));
		INSERT INTO parent (id) VALUES ('p1');
		INSERT INTO child (id, parent_id) VALUES ('c1', 'p1');
	`); err != nil {
		t.Fatalf("seeding valid fk tables: %v", err)
	}
	if err := CheckForeignKeys(ctx, db); err != nil {
		t.Fatalf("expected clean fk check, got: %v", err)
	}

	if _, err := db.Exec(`PRAGMA foreign_keys = OFF; INSERT INTO child (id, parent_id) VALUES ('c2', 'missing'); PRAGMA foreign_keys = ON;`); err != nil {
		t.Fatalf("inserting orphan: %v", err)
	}
	err := CheckForeignKeys(ctx, db)
	if err == nil || !strings.Contains(err.Error(), "child") || !strings.Contains(err.Error(), "parent") {
		t.Fatalf("\nwanted:\nforeign key violation naming child->parent\ngot:\n%v", err)
	}
}
