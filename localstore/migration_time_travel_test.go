package localstore

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
)

func openLocalStoreAtVersion(t *testing.T, configDir string, version int64) *sqlx.DB {
	t.Helper()
	dbPath := filepath.Join(configDir, localDBFilename)
	raw, err := sqlx.Connect("sqlite", dbPath+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("connecting raw localstore: %v", err)
	}
	migrationsFS, err := fs.Sub(embedLocalMigrations, "migrations")
	if err != nil {
		raw.Close()
		t.Fatalf("loading localstore migrations: %v", err)
	}
	provider, err := goose.NewProvider(
		goose.DialectSQLite3,
		raw.DB,
		migrationsFS,
		goose.WithDisableGlobalRegistry(true),
	)
	if err == nil {
		_, err = provider.UpTo(context.Background(), version)
	}
	if err != nil {
		raw.Close()
		t.Fatalf("migrating localstore up to %d: %v", version, err)
	}
	return raw
}

func assertHealthyLocalStore(t *testing.T, store *Store, configDir string) {
	t.Helper()

	var integrity string
	if err := store.reader.Get(&integrity, `PRAGMA integrity_check`); err != nil || integrity != "ok" {
		t.Fatalf("\nwanted:\nintegrity_check ok\ngot:\n%q err=%v", integrity, err)
	}
	var fkViolations int
	if err := store.reader.Get(&fkViolations, `SELECT COUNT(*) FROM pragma_foreign_key_check`); err != nil || fkViolations != 0 {
		t.Fatalf("\nwanted:\n0 foreign key violations\ngot:\n%d err=%v", fkViolations, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(store.DBPath())
		if err != nil {
			t.Fatalf("stat marasi.db: %v", err)
		}
		if info.Mode().Perm() != localDBFileMode {
			t.Fatalf("\nwanted:\n%04o permissions on marasi.db\ngot:\n%04o", localDBFileMode, info.Mode().Perm())
		}
	}
	leftovers, err := filepath.Glob(filepath.Join(configDir, ".marasi-upgrade-*"))
	if err != nil {
		t.Fatalf("globbing upgrade dirs: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("\nwanted:\nno leftover upgrade backup dirs\ngot:\n%v", leftovers)
	}
}

func TestLocalStoreMigrationTimeTravel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("should upgrade an empty v1 local store to HEAD", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		raw := openLocalStoreAtVersion(t, dir, 1)
		if err := raw.Close(); err != nil {
			t.Fatalf("closing v1 localstore: %v", err)
		}

		store, err := Open(ctx, dir)
		if err != nil {
			t.Fatalf("upgrading empty v1 localstore: %v", err)
		}
		defer store.Close()
		assertHealthyLocalStore(t, store, dir)
	})

	t.Run("should upgrade a worst-case v1 local store across the rigs rename to HEAD preserving data", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		raw := openLocalStoreAtVersion(t, dir, 1)

		const (
			pkgID        = "northwind/aleksandra-wiśniewska-kowalczyk-rig"
			digest       = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			weirdPath    = "/Users/Seán O'Brien/projects/Q3 Board Deck — FINAL [approved]/王秀英/نور الهدى.marasi"
			secretKey    = "API_TOKEN_👩🏽‍💻"
			secretValue  = "-----BEGIN KEY-----\nline1 &amp; '; DROP TABLE rig_secrets;--\nline2\n-----END KEY-----"
			checkpointDg = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		)
		if _, err := raw.Exec(
			`INSERT INTO extension_library (package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at)
			 VALUES (?, '1.2.3-rc.1', ?, '{"id":"`+pkgID+`","name":"Đặng Thị Ngọc Hân"}', '{"hooks":["request"]}', 1, '1970-01-01T00:00:00Z', '2025-12-31T23:30:00-08:00')`,
			pkgID, digest,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 extension_library: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO trusted_packages (digest, package_id, granted_permissions, approved_at)
			 VALUES (?, ?, '["hooks:read","secrets:read"]', '2025-12-31T23:30:00-08:00')`,
			digest, pkgID,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 trusted_packages: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO project_activations (canonical_path, project_id, installation_uuid, digest, data_fingerprint, activated_at)
			 VALUES (?, '01937d13-9632-72aa-83b9-c10ea1abbdd6', '01937d13-9632-72aa-83b9-c10ea1abbdd7', ?, 'fp-🦊', '2025-12-31T23:30:00-08:00')`,
			weirdPath, digest,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 project_activations: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO trusted_checkpoint_scripts (digest, approved_at) VALUES (?, '2025-12-31T23:30:00-08:00')`,
			checkpointDg,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 trusted_checkpoint_scripts: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO extension_secrets (package_id, secret_key, secret_value, updated_at) VALUES (?, ?, ?, '2025-12-31T23:30:00-08:00')`,
			pkgID, secretKey, secretValue,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 extension_secrets: %v", err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing v1 worst localstore: %v", err)
		}

		store, err := Open(ctx, dir)
		if err != nil {
			t.Fatalf("upgrading worst-case v1 localstore: %v", err)
		}
		defer store.Close()
		assertHealthyLocalStore(t, store, dir)

		// Verify renamed rig_library and rig_secrets retained worst-case values verbatim.
		var gotDigest string
		if err := store.reader.Get(&gotDigest, `SELECT digest FROM rig_library WHERE package_id = ?`, pkgID); err != nil || gotDigest != digest {
			t.Fatalf("\nwanted:\nrig_library digest %s\ngot:\n%q err=%v", digest, gotDigest, err)
		}
		var gotSecret string
		if err := store.reader.Get(&gotSecret, `SELECT secret_value FROM rig_secrets WHERE package_id = ? AND secret_key = ?`, pkgID, secretKey); err != nil || gotSecret != secretValue {
			t.Fatalf("\nwanted:\nsecret %q\ngot:\n%q err=%v", secretValue, gotSecret, err)
		}
		var gotPath string
		if err := store.reader.Get(&gotPath, `SELECT canonical_path FROM project_activations WHERE digest = ?`, digest); err != nil || gotPath != weirdPath {
			t.Fatalf("\nwanted:\ncanonical_path %q\ngot:\n%q err=%v", weirdPath, gotPath, err)
		}
	})

	t.Run("should restore pre-upgrade marasi.db with 0600 permissions when a later migration fails", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		latest, err := latestLocalMigration()
		if err != nil {
			t.Fatalf("latestLocalMigration: %v", err)
		}

		store, err := Open(ctx, dir)
		if err != nil {
			t.Fatalf("initial Open: %v", err)
		}
		if _, err := store.writer.Exec(
			`INSERT INTO rig_secrets (package_id, secret_key, secret_value, updated_at) VALUES ('tfkr/test', 'TOKEN', 'original-secret', '2026-01-01T00:00:00Z')`,
		); err != nil {
			store.Close()
			t.Fatalf("inserting secret: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("closing initial store: %v", err)
		}

		sentinel := errors.New("simulated localstore failure")
		_, err = openWithExtraMigrations(ctx, dir,
			goose.NewGoMigration(latest+1, &goose.GoFunc{
				RunTx: func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE rig_secrets SET secret_value = 'corrupted' WHERE package_id = 'tfkr/test'`)
					return err
				},
			}, nil),
			goose.NewGoMigration(latest+2, &goose.GoFunc{
				RunTx: func(ctx context.Context, tx *sql.Tx) error {
					return sentinel
				},
			}, nil),
		)
		if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "restored to pre-upgrade state") {
			t.Fatalf("\nwanted:\nerror wrapping sentinel and noting restore\ngot:\n%v", err)
		}

		reopened, err := Open(ctx, dir)
		if err != nil {
			t.Fatalf("reopening restored localstore: %v", err)
		}
		defer reopened.Close()
		assertHealthyLocalStore(t, reopened, dir)

		var got string
		if err := reopened.reader.Get(&got, `SELECT secret_value FROM rig_secrets WHERE package_id = 'tfkr/test' AND secret_key = 'TOKEN'`); err != nil || got != "original-secret" {
			t.Fatalf("\nwanted:\noriginal-secret\ngot:\n%q err=%v", got, err)
		}
	})
}
