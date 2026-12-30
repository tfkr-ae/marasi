package localstore_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

func TestOpenRefusesStoreMigratedByNewerMarasi(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	configDir := t.TempDir()
	store, err := localstore.Open(ctx, configDir)
	if err != nil {
		t.Fatalf("creating local store: %v", err)
	}
	path := store.DBPath()
	if err := store.Close(); err != nil {
		t.Fatalf("closing local store: %v", err)
	}
	// An up-to-date store still opens.
	if store, err = localstore.Open(ctx, configDir); err != nil {
		t.Fatalf("reopening local store: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing local store: %v", err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO goose_db_version (version_id, is_applied) SELECT MAX(version_id) + 1, 1 FROM goose_db_version`); err != nil {
		t.Fatalf("recording a newer migration: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	store, err = localstore.Open(ctx, configDir)
	if err == nil {
		store.Close()
	}
	if !errors.Is(err, domain.ErrNewerMarasi) || !strings.HasPrefix(err.Error(), path+": ") {
		t.Fatalf("\nwanted:\n%s: %v\ngot:\n%v", path, domain.ErrNewerMarasi, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("\nwanted:\nthe store unchanged\ngot:\na changed file")
	}
	if _, err := os.Lstat(filepath.Join(configDir, "marasi.db-wal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("\nwanted:\nno -wal file\ngot:\n%v", err)
	}
}
