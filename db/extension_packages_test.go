package db

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const extensionPackagesMigrationVersion = 49

func buildTestPackageZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, name := range keys {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("creating zip entry %s: %v", name, err)
		}
		if _, err := w.Write(files[name]); err != nil {
			t.Fatalf("writing zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip: %v", err)
	}
	return buf.Bytes()
}

func TestExtensionPackagesMigration(t *testing.T) {
	t.Parallel()

	t.Run("should migrate up and down cleanly while preserving existing extensions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "migrate.marasi")
		conn := openProjectAtVersion(t, path, 47)
		if err := conn.Close(); err != nil {
			t.Fatalf("closing pre-00049 db: %v", err)
		}

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		upgraded, err := New(path, logger)
		if err != nil {
			t.Fatalf("upgrading to 00049: %v", err)
		}
		repo := NewProxyRepo(upgraded)
		t.Cleanup(func() { _ = repo.Close() })

		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("listing extensions after 00049: %v", err)
		}
		if len(exts) != 1 || exts[0].Name != "workshop" {
			t.Fatalf("\nwanted:\nseeded workshop extension preserved (checkpoint extracted to checkpoint_config)\ngot:\n%d", len(exts))
		}
		for _, ext := range exts {
			if ext.State != domain.ExtensionStateInstalled {
				t.Fatalf("\nwanted:\nstate=installed for %s\ngot:\n%q", ext.Name, ext.State)
			}
			if ext.IsPackage() {
				t.Fatalf("\nwanted:\nlegacy extension %s not treated as package\ngot:\nIsPackage=true", ext.Name)
			}
		}

		// Verify DownTo(47) works cleanly and Up re-applies cleanly.
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("sub fs: %v", err)
		}
		provider, err := newMigrationProvider(upgraded.writer.DB, migrationsFS)
		if err != nil {
			t.Fatalf("migration provider: %v", err)
		}
		if _, err := provider.DownTo(context.Background(), 47); err != nil {
			t.Fatalf("rolling back migration %d: %v", extensionPackagesMigrationVersion, err)
		}
		var extFilesTable int
		if err := upgraded.writer.Get(&extFilesTable, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='extension_files'`); err != nil || extFilesTable != 0 {
			t.Fatalf("\nwanted:\nextension_files dropped after down migration\ngot:\ncount=%d err=%v", extFilesTable, err)
		}
		if _, err := provider.Up(context.Background()); err != nil {
			t.Fatalf("re-applying migration %d: %v", extensionPackagesMigrationVersion, err)
		}
		if err := upgraded.writer.Get(&extFilesTable, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='extension_files'`); err != nil || extFilesTable != 1 {
			t.Fatalf("\nwanted:\nextension_files restored after up migration\ngot:\ncount=%d err=%v", extFilesTable, err)
		}
	})
}

func TestExtensionPackageStorageAndDigest(t *testing.T) {
	t.Parallel()

	newRepo := func(t *testing.T) *Repository {
		t.Helper()
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		conn, err := New(filepath.Join(t.TempDir(), "packages.marasi"), logger)
		if err != nil {
			t.Fatalf("opening db: %v", err)
		}
		repo := NewProxyRepo(conn)
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}

	t.Run("should store package files separately recompute matching canonical digest and cascade on delete", func(t *testing.T) {
		repo := newRepo(t)
		archiveFiles := map[string][]byte{
			"manifest.json":    []byte(`{"id":"tfkr/scanner","name":"Scanner","version":"1.2.0","description":"Scan things","author":"TFKR","permissions":["hooks:observe","traffic:read"]}`),
			"index.json":       []byte(`{"hooks":["processRequest"],"routes":{}}`),
			"hooks.lua":        []byte(`function processRequest(req) end`),
			"routes.lua":       []byte(``), // empty but present — must affect digest!
			"lib/util.lua":     []byte(`return { ok = true }`),
			"assets/ui/app.js": []byte(`console.log("hi");`),
		}
		zipBytes := buildTestPackageZip(t, archiveFiles)
		pkg, err := domain.ParseExtensionArchive(zipBytes)
		if err != nil {
			t.Fatalf("parsing archive: %v", err)
		}

		installID := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Second)
		ext, files := domain.NewStoredPackageExtension(installID, pkg, true, now)
		if err := repo.InsertPackageExtension(ext, files); err != nil {
			t.Fatalf("inserting package extension: %v", err)
		}

		// Duplicate active package_id must be refused.
		dupID := uuid.Must(uuid.NewV7())
		dupExt, dupFiles := domain.NewStoredPackageExtension(dupID, pkg, true, now)
		if err := repo.InsertPackageExtension(dupExt, dupFiles); !errors.Is(err, domain.ErrExtensionPackageInstalled) {
			t.Fatalf("\nwanted:\nErrExtensionPackageInstalled\ngot:\n%v", err)
		}

		// Recompute digest from DB rows and verify exact match with archive digest.
		stored, err := repo.GetExtensionByUUID(installID)
		if err != nil {
			t.Fatalf("reading stored package: %v", err)
		}
		if stored.PackageID == nil || *stored.PackageID != "tfkr/scanner" || stored.Version != "1.2.0" {
			t.Fatalf("\nwanted:\ntfkr/scanner 1.2.0\ngot:\n%+v", stored)
		}
		if stored.RoutesLua == nil || *stored.RoutesLua != "" {
			t.Fatalf("\nwanted:\nempty non-nil RoutesLua preserved\ngot:\n%v", stored.RoutesLua)
		}

		eval, err := repo.EvaluateStoredPackage(context.Background(), stored)
		if err != nil {
			t.Fatalf("evaluating stored package: %v", err)
		}
		if eval.Digest != pkg.Digest {
			t.Fatalf("\nwanted:\ndigest %s\ngot:\n%s", pkg.Digest, eval.Digest)
		}
		if eval.Manifest.ID != "tfkr/scanner" || eval.Index == nil || len(eval.Index.Hooks) != 1 {
			t.Fatalf("\nwanted:\nvalidated manifest and index\ngot:\n%+v", eval)
		}

		storedFiles, err := repo.GetExtensionFiles(installID)
		if err != nil {
			t.Fatalf("getting extension files: %v", err)
		}
		if len(storedFiles) != 2 {
			t.Fatalf("\nwanted:\n2 extension_files rows (lib + asset)\ngot:\n%d", len(storedFiles))
		}

		// Deleting the extension row must cascade extension_files.
		if err := repo.DeleteExtensionByUUID(installID); err != nil {
			t.Fatalf("deleting extension: %v", err)
		}
		afterFiles, err := repo.GetExtensionFiles(installID)
		if err != nil {
			t.Fatalf("getting files after delete: %v", err)
		}
		if len(afterFiles) != 0 {
			t.Fatalf("\nwanted:\n0 extension_files after cascade delete\ngot:\n%d", len(afterFiles))
		}
	})

	t.Run("should allow fresh install alongside dormant removed row for same package_id", func(t *testing.T) {
		repo := newRepo(t)
		zipBytes := buildTestPackageZip(t, map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/dormant","name":"Dormant","version":"1.0.0"}`),
		})
		pkg, err := domain.ParseExtensionArchive(zipBytes)
		if err != nil {
			t.Fatalf("parsing archive: %v", err)
		}

		firstID := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Second)
		firstExt, firstFiles := domain.NewStoredPackageExtension(firstID, pkg, true, now)
		if err := repo.InsertPackageExtension(firstExt, firstFiles); err != nil {
			t.Fatalf("inserting first: %v", err)
		}

		// Mark first row dormant directly to verify partial unique index behavior.
		if _, err := repo.writer.Exec(`UPDATE extensions SET state = 'removed' WHERE id = ?`, firstID); err != nil {
			t.Fatalf("marking dormant: %v", err)
		}

		secondID := uuid.Must(uuid.NewV7())
		secondExt, secondFiles := domain.NewStoredPackageExtension(secondID, pkg, true, now)
		if err := repo.InsertPackageExtension(secondExt, secondFiles); err != nil {
			t.Fatalf("\nwanted:\nfresh install to coexist with dormant row\ngot:\n%v", err)
		}
	})

	t.Run("should replace package snapshot atomically while preserving id and documents", func(t *testing.T) {
		repo := newRepo(t)
		v1, err := domain.ParseExtensionArchive(buildTestPackageZip(t, map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/updatable","name":"Updatable","version":"1.0.0"}`),
			"assets/a.txt":  []byte("old"),
		}))
		if err != nil {
			t.Fatal(err)
		}
		v2, err := domain.ParseExtensionArchive(buildTestPackageZip(t, map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/updatable","name":"Updatable v2","version":"2.0.0","permissions":["traffic:read"]}`),
			"assets/b.txt":  []byte("new"),
		}))
		if err != nil {
			t.Fatal(err)
		}

		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Second)
		extV1, filesV1 := domain.NewStoredPackageExtension(id, v1, true, now)
		if err := repo.InsertPackageExtension(extV1, filesV1); err != nil {
			t.Fatal(err)
		}

		extV2, filesV2 := domain.NewStoredPackageExtension(id, v2, true, now.Add(time.Second))
		if err := repo.ReplacePackageExtension(extV2, filesV2); err != nil {
			t.Fatalf("replacing package: %v", err)
		}

		stored, err := repo.GetExtensionByUUID(id)
		if err != nil {
			t.Fatal(err)
		}
		eval, err := repo.EvaluateStoredPackage(context.Background(), stored)
		if err != nil {
			t.Fatalf("evaluating v2: %v", err)
		}
		if eval.Digest != v2.Digest || stored.Version != "2.0.0" {
			t.Fatalf("\nwanted:\nv2 digest %s version 2.0.0\ngot:\n%s %s", v2.Digest, eval.Digest, stored.Version)
		}
		files, err := repo.GetExtensionFiles(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 1 || files[0].Path != "assets/b.txt" {
			t.Fatalf("\nwanted:\nonly assets/b.txt\ngot:\n%+v", files)
		}
	})

	t.Run("should detect tampered package files or mismatched metadata when evaluating", func(t *testing.T) {
		repo := newRepo(t)
		pkg, err := domain.ParseExtensionArchive(buildTestPackageZip(t, map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/tamper","name":"Tamper","version":"1.0.0"}`),
			"assets/x.txt":  []byte("hello"),
		}))
		if err != nil {
			t.Fatal(err)
		}
		id := uuid.Must(uuid.NewV7())
		ext, files := domain.NewStoredPackageExtension(id, pkg, true, time.Now().UTC())
		if err := repo.InsertPackageExtension(ext, files); err != nil {
			t.Fatal(err)
		}

		// Tamper with size_bytes so it mismatches content length.
		if _, err := repo.writer.Exec(`UPDATE extension_files SET size_bytes = 999 WHERE extension_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		stored, err := repo.GetExtensionByUUID(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.EvaluateStoredPackage(context.Background(), stored); !errors.Is(err, domain.ErrInvalidExtensionArchive) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionArchive on size_bytes tamper\ngot:\n%v", err)
		}
	})

	t.Run("should read project_id read-only without creating a WAL file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "readonly-id.marasi")
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		conn, err := New(path, logger)
		if err != nil {
			t.Fatal(err)
		}
		repo := NewProxyRepo(conn)
		wantID, err := repo.GetProjectID()
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}

		gotID, err := ReadProjectID(path)
		if err != nil {
			t.Fatalf("ReadProjectID: %v", err)
		}
		if gotID != wantID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantID, gotID)
		}
		if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nno -wal created by ReadProjectID\ngot:\n%v", err)
		}
	})
}
