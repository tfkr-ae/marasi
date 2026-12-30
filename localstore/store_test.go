package localstore_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
	_ "modernc.org/sqlite"
)

func buildPackageZip(t *testing.T, files map[string]string) []byte {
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
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatalf("writing zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestLocalStoreFilePermissionsAndLibraryLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	configDir := t.TempDir()

	store, err := localstore.Open(ctx, configDir)
	if err != nil {
		t.Fatalf("\nwanted:\nopened local store\ngot:\n%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	t.Run("should create marasi.db with 0600 permissions and extensions dir with 0700 permissions", func(t *testing.T) {
		dbInfo, err := os.Stat(filepath.Join(configDir, "marasi.db"))
		if err != nil {
			t.Fatalf("\nwanted:\nmarasi.db on disk\ngot:\n%v", err)
		}
		extInfo, err := os.Stat(filepath.Join(configDir, "rigs"))
		if err != nil {
			t.Fatalf("\nwanted:\nrigs dir on disk\ngot:\n%v", err)
		}
		if runtime.GOOS != "windows" {
			if got := dbInfo.Mode().Perm(); got != 0600 {
				t.Fatalf("\nwanted:\nmarasi.db mode 0600\ngot:\n%04o", got)
			}
			if got := extInfo.Mode().Perm(); got != 0700 {
				t.Fatalf("\nwanted:\nextensions dir mode 0700\ngot:\n%04o", got)
			}
		}
	})

	t.Run("should install replace auto-include and delete library packages with archive garbage collection", func(t *testing.T) {
		zipV1 := buildPackageZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["hooks:read","network"]}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
		})
		pkgV1, replacedV1, err := store.UpsertLibraryPackageForAPILevel(ctx, zipV1, 0)
		if err != nil {
			t.Fatalf("\nwanted:\ninstalled v1\ngot:\n%v", err)
		}
		if replacedV1 {
			t.Fatalf("\nwanted:\nreplaced=false on first add\ngot:\ntrue")
		}
		if pkgV1.PackageID != "tfkr/demo" || pkgV1.Version != "1.0.0" || pkgV1.AutoInclude {
			t.Fatalf("\nwanted:\ntfkr/demo 1.0.0 auto_include=false\ngot:\n%+v", pkgV1)
		}

		archiveV1Path := filepath.Join(configDir, "rigs", pkgV1.Digest+".marasi-rig")
		infoV1, err := os.Stat(archiveV1Path)
		if err != nil {
			t.Fatalf("\nwanted:\narchive file on disk\ngot:\n%v", err)
		}
		if runtime.GOOS != "windows" {
			if got := infoV1.Mode().Perm(); got != 0600 {
				t.Fatalf("\nwanted:\narchive mode 0600\ngot:\n%04o", got)
			}
		}

		// Enable auto_include and confirm it persists across replacement.
		updated, err := store.SetLibraryPackageAutoInclude(ctx, "tfkr/demo", true)
		if err != nil {
			t.Fatalf("\nwanted:\nauto_include enabled\ngot:\n%v", err)
		}
		if !updated.AutoInclude {
			t.Fatalf("\nwanted:\nauto_include=true\ngot:\nfalse")
		}

		autoItems, err := store.ListAutoIncludePackages(ctx)
		if err != nil || len(autoItems) != 1 || autoItems[0].PackageID != "tfkr/demo" {
			t.Fatalf("\nwanted:\n1 auto_include package tfkr/demo\ngot:\n%v (err=%v)", autoItems, err)
		}

		// Replace with v2: old archive must be garbage-collected while auto_include is preserved.
		zipV2 := buildPackageZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/demo","name":"Demo","version":"2.0.0","permissions":["hooks:read","network"]}`,
			"hooks.lua":     `return { request = function(req) return end }`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
		})
		pkgV2, replacedV2, err := store.UpsertLibraryPackageForAPILevel(ctx, zipV2, 0)
		if err != nil {
			t.Fatalf("\nwanted:\ninstalled v2\ngot:\n%v", err)
		}
		if !replacedV2 {
			t.Fatalf("\nwanted:\nreplaced=true on update\ngot:\nfalse")
		}
		if pkgV2.Digest == pkgV1.Digest {
			t.Fatalf("\nwanted:\ndifferent digest for v2\ngot:\nsame digest %s", pkgV2.Digest)
		}
		if !pkgV2.AutoInclude {
			t.Fatalf("\nwanted:\nauto_include preserved across update\ngot:\nfalse")
		}
		if _, err := os.Stat(archiveV1Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nv1 archive garbage-collected\ngot:\nerr=%v", err)
		}
		archiveV2Path := filepath.Join(configDir, "rigs", pkgV2.Digest+".marasi-rig")
		if _, err := os.Stat(archiveV2Path); err != nil {
			t.Fatalf("\nwanted:\nv2 archive on disk\ngot:\n%v", err)
		}

		raw, readPkg, err := store.ReadLibraryArchive(ctx, "tfkr/demo")
		if err != nil || !bytes.Equal(raw, zipV2) || readPkg.Version != "2.0.0" {
			t.Fatalf("\nwanted:\nread v2 archive bytes\ngot:\nlen=%d version=%s err=%v", len(raw), readPkg.Version, err)
		}

		// Delete package: archive must be removed too.
		if err := store.DeleteLibraryPackage(ctx, "tfkr/demo"); err != nil {
			t.Fatalf("\nwanted:\ndeleted package\ngot:\n%v", err)
		}
		if _, err := os.Stat(archiveV2Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nv2 archive garbage-collected after delete\ngot:\nerr=%v", err)
		}
		if _, err := store.GetLibraryPackage(ctx, "tfkr/demo"); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound after delete\ngot:\n%v", err)
		}
	})
}

func TestLocalStoreTrustActivationsCheckpointAndSecrets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := localstore.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("\nwanted:\nopened local store\ngot:\n%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	t.Run("should manage trusted package digests and granted permissions", func(t *testing.T) {
		digest := sha256Hex("pkg-v1")
		approved, err := store.ApprovePackageDigest(ctx, digest, "tfkr/demo", []domain.ExtensionPermission{
			domain.PermissionNetwork,
			domain.PermissionHooksRead,
			domain.PermissionNetwork, // duplicate should deduplicate and sort
		})
		if err != nil {
			t.Fatalf("\nwanted:\napproved digest\ngot:\n%v", err)
		}
		wantPerms := []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork}
		if !slices.Equal(approved.GrantedPermissions, wantPerms) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantPerms, approved.GrantedPermissions)
		}

		got, err := store.GetTrustedPackage(ctx, digest)
		if err != nil || got.PackageID != "tfkr/demo" || !slices.Equal(got.GrantedPermissions, wantPerms) {
			t.Fatalf("\nwanted:\ntrusted package tfkr/demo\ngot:\n%+v (err=%v)", got, err)
		}

		listed, err := store.ListTrustedPackages(ctx)
		if err != nil || len(listed) != 1 || listed[0].Digest != digest {
			t.Fatalf("\nwanted:\n1 trusted package\ngot:\n%+v (err=%v)", listed, err)
		}

		if err := store.RevokePackageDigest(ctx, digest); err != nil {
			t.Fatalf("\nwanted:\nrevoked digest\ngot:\n%v", err)
		}
		if _, err := store.GetTrustedPackage(ctx, digest); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound after revoke\ngot:\n%v", err)
		}
	})

	t.Run("should manage per-project activations fingerprint updates and rename path migration", func(t *testing.T) {
		digest := sha256Hex("pkg-v1")
		fp1 := sha256Hex("fp-1")
		fp2 := sha256Hex("fp-2")
		oldPath := "/work/old.marasi"
		newPath := "/work/renamed.marasi"
		projectID := "01950000-0000-7000-8000-000000000001"
		installUUID := "01950000-0000-7000-8000-000000000002"

		act, err := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
			CanonicalPath:    oldPath,
			ProjectID:        projectID,
			InstallationUUID: installUUID,
			Digest:           digest,
			DataFingerprint:  fp1,
		})
		if err != nil {
			t.Fatalf("\nwanted:\nupserted activation\ngot:\n%v", err)
		}
		if act.DataFingerprint != fp1 {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", fp1, act.DataFingerprint)
		}

		if err := store.UpdateProjectActivationFingerprint(ctx, oldPath, projectID, installUUID, digest, fp2); err != nil {
			t.Fatalf("\nwanted:\nupdated fingerprint\ngot:\n%v", err)
		}

		if err := store.MigrateProjectActivationPath(ctx, oldPath, newPath, projectID); err != nil {
			t.Fatalf("\nwanted:\nmigrated activation path\ngot:\n%v", err)
		}

		if _, err := store.GetProjectActivation(ctx, oldPath, projectID, installUUID); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound at old path\ngot:\n%v", err)
		}
		got, err := store.GetProjectActivation(ctx, newPath, projectID, installUUID)
		if err != nil || got.DataFingerprint != fp2 || got.Digest != digest {
			t.Fatalf("\nwanted:\nmigrated activation with fp2\ngot:\n%+v (err=%v)", got, err)
		}

		if err := store.DeleteProjectActivation(ctx, newPath, projectID, installUUID); err != nil {
			t.Fatalf("\nwanted:\ndeleted activation\ngot:\n%v", err)
		}
		if _, err := store.GetProjectActivation(ctx, newPath, projectID, installUUID); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound after delete\ngot:\n%v", err)
		}
	})

	t.Run("should keep replaced permissions across a rename and drop them with the activation", func(t *testing.T) {
		oldPath, newPath := "/work/replaced.marasi", "/work/replaced-renamed.marasi"
		projectID := "01950000-0000-7000-8000-000000000011"
		installUUID := "01950000-0000-7000-8000-000000000012"
		read := func(path string) ([]domain.ExtensionPermission, error) {
			return store.GetReplacedPermissions(ctx, path, projectID, installUUID)
		}

		if err := store.ApplyPackageChange(ctx, localstore.PackageChange{CanonicalPath: oldPath, ProjectID: projectID, InstallationUUID: installUUID, Replaced: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := read(oldPath); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound when no version was approved\ngot:\n%v", err)
		}
		if err := store.ApplyPackageChange(ctx, localstore.PackageChange{CanonicalPath: oldPath, ProjectID: projectID, InstallationUUID: installUUID, Replaced: true, ReplacedPermissions: []domain.ExtensionPermission{"network"}}); err != nil {
			t.Fatal(err)
		}
		if err := store.MigrateProjectActivationPath(ctx, oldPath, newPath, projectID); err != nil {
			t.Fatal(err)
		}
		if got, err := read(newPath); err != nil || !slices.Equal(got, []domain.ExtensionPermission{"network"}) {
			t.Fatalf("\nwanted:\n[network] at the new path\ngot:\n%v (err=%v)", got, err)
		}
		if err := store.DeleteProjectActivation(ctx, newPath, projectID, installUUID); err != nil {
			t.Fatal(err)
		}
		if _, err := read(newPath); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound after the activation is deleted\ngot:\n%v", err)
		}
	})

	t.Run("should keep a development mark for its digest until a replacement or removal", func(t *testing.T) {
		change := localstore.PackageChange{
			CanonicalPath:    "/work/dev.marasi",
			ProjectID:        "01950000-0000-7000-8000-000000000031",
			InstallationUUID: "01950000-0000-7000-8000-000000000032",
			Digest:           sha256Hex("dev-v1"),
			DataFingerprint:  sha256Hex("dev-fp"),
			Development:      true,
		}
		apply := func(change localstore.PackageChange) {
			t.Helper()
			if err := store.ApplyPackageChange(ctx, change); err != nil {
				t.Fatal(err)
			}
		}
		assert := func(path, digest string, want bool) {
			t.Helper()
			got, err := store.IsDevelopmentDigest(ctx, path, change.ProjectID, change.InstallationUUID, digest)
			if err != nil || got != want {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v (err=%v)", want, got, err)
			}
		}

		apply(change)
		assert(change.CanonicalPath, change.Digest, true)
		assert(change.CanonicalPath, sha256Hex("dev-other"), false)

		// Approving the same version again is not a replacement.
		approved := change
		approved.Development = false
		apply(approved)
		assert(change.CanonicalPath, change.Digest, true)

		renamed := "/work/dev-renamed.marasi"
		if err := store.MigrateProjectActivationPath(ctx, change.CanonicalPath, renamed, change.ProjectID); err != nil {
			t.Fatal(err)
		}
		assert(change.CanonicalPath, change.Digest, false)
		assert(renamed, change.Digest, true)

		change.CanonicalPath = renamed
		replacement := change
		replacement.Replaced, replacement.Development = true, false
		apply(replacement)
		assert(renamed, change.Digest, false)

		apply(change)
		if err := store.DeleteProjectActivation(ctx, renamed, change.ProjectID, change.InstallationUUID); err != nil {
			t.Fatal(err)
		}
		assert(renamed, change.Digest, false)
	})

	t.Run("should change nothing when part of a package change is refused", func(t *testing.T) {
		change := localstore.PackageChange{
			CanonicalPath:    "/work/atomic.marasi",
			ProjectID:        "01950000-0000-7000-8000-000000000021",
			InstallationUUID: "01950000-0000-7000-8000-000000000022",
			Digest:           sha256Hex("atomic-v1"),
			DataFingerprint:  sha256Hex("atomic-fp"),
			Approval:         &localstore.PackageApproval{PackageID: "tfkr/atomic"},
		}
		if err := store.ApplyPackageChange(ctx, change); err != nil {
			t.Fatal(err)
		}
		next := change
		next.Replaced, next.ReplacedPermissions = true, []domain.ExtensionPermission{"network"}
		next.Digest = sha256Hex("atomic-v2")
		next.Approval = &localstore.PackageApproval{PackageID: "tfkr/atomic", Permissions: []domain.ExtensionPermission{"unknown"}}
		if err := store.ApplyPackageChange(ctx, next); !errors.Is(err, domain.ErrInvalidExtensionManifest) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrInvalidExtensionManifest, err)
		}
		act, err := store.GetProjectActivation(ctx, change.CanonicalPath, change.ProjectID, change.InstallationUUID)
		if err != nil || act.Digest != change.Digest {
			t.Fatalf("\nwanted:\nthe activation of %s\ngot:\n%+v (err=%v)", change.Digest, act, err)
		}
		if got, err := store.GetReplacedPermissions(ctx, change.CanonicalPath, change.ProjectID, change.InstallationUUID); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nno replaced permissions\ngot:\n%v (err=%v)", got, err)
		}
	})

	t.Run("should manage trusted checkpoint scripts", func(t *testing.T) {
		digest := sha256Hex("function interceptRequest() return true end")
		trusted, err := store.IsCheckpointScriptTrusted(ctx, digest)
		if err != nil || trusted {
			t.Fatalf("\nwanted:\nuntrusted initially\ngot:\ntrusted=%v err=%v", trusted, err)
		}

		if _, err := store.TrustCheckpointScript(ctx, digest); err != nil {
			t.Fatalf("\nwanted:\ntrusted checkpoint script\ngot:\n%v", err)
		}
		trusted, err = store.IsCheckpointScriptTrusted(ctx, digest)
		if err != nil || !trusted {
			t.Fatalf("\nwanted:\ntrusted=true\ngot:\ntrusted=%v err=%v", trusted, err)
		}

		list, err := store.ListTrustedCheckpointScripts(ctx)
		if err != nil || len(list) != 1 || list[0].Digest != digest {
			t.Fatalf("\nwanted:\n1 trusted checkpoint script\ngot:\n%+v (err=%v)", list, err)
		}

		if err := store.RevokeCheckpointScript(ctx, digest); err != nil {
			t.Fatalf("\nwanted:\nrevoked checkpoint script\ngot:\n%v", err)
		}
		trusted, err = store.IsCheckpointScriptTrusted(ctx, digest)
		if err != nil || trusted {
			t.Fatalf("\nwanted:\ntrusted=false after revoke\ngot:\ntrusted=%v err=%v", trusted, err)
		}
	})

	t.Run("should manage local extension secrets and return only metadata when listing", func(t *testing.T) {
		meta, err := store.SetExtensionSecret(ctx, "tfkr/demo", "api_key", "super-secret-value")
		if err != nil {
			t.Fatalf("\nwanted:\nset secret\ngot:\n%v", err)
		}
		if meta.Key != "api_key" || meta.UpdatedAt.IsZero() {
			t.Fatalf("\nwanted:\nkey=api_key with updated_at\ngot:\n%+v", meta)
		}

		listed, err := store.ListExtensionSecrets(ctx, "tfkr/demo")
		if err != nil || len(listed) != 1 || listed[0].Key != "api_key" {
			t.Fatalf("\nwanted:\n1 secret metadata entry\ngot:\n%+v (err=%v)", listed, err)
		}

		val, err := store.GetExtensionSecretValue(ctx, "tfkr/demo", "api_key")
		if err != nil || val != "super-secret-value" {
			t.Fatalf("\nwanted:\nsuper-secret-value\ngot:\n%q (err=%v)", val, err)
		}

		if err := store.DeleteExtensionSecret(ctx, "tfkr/demo", "api_key"); err != nil {
			t.Fatalf("\nwanted:\ndeleted secret\ngot:\n%v", err)
		}
		if err := store.DeleteExtensionSecret(ctx, "tfkr/demo", "api_key"); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound on second delete\ngot:\n%v", err)
		}
	})
}

func TestLocalStoreWALModeAndConcurrentOpen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	configDir := t.TempDir()

	t.Run("should allow concurrent initial opens without migration races and run in WAL mode", func(t *testing.T) {
		const openers = 4
		stores := make([]*localstore.Store, openers)
		errs := make([]error, openers)

		var wg sync.WaitGroup
		for i := 0; i < openers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				stores[idx], errs[idx] = localstore.Open(ctx, configDir)
			}(i)
		}
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("\nwanted:\nconcurrent open %d to succeed\ngot:\n%v", i, err)
			}
			defer func(s *localstore.Store) { _ = s.Close() }(stores[i])
		}

		// Verify WAL journal mode and applied goose migration on disk.
		rawDB, err := sql.Open("sqlite", filepath.Join(configDir, "marasi.db"))
		if err != nil {
			t.Fatalf("opening raw sqlite db: %v", err)
		}
		defer rawDB.Close()

		var journalMode string
		if err := rawDB.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("querying journal_mode: %v", err)
		}
		if journalMode != "wal" {
			t.Fatalf("\nwanted:\njournal_mode=wal\ngot:\n%s", journalMode)
		}

		var appliedCount int
		if err := rawDB.QueryRow("SELECT COUNT(*) FROM goose_db_version WHERE is_applied = 1 AND version_id > 0").Scan(&appliedCount); err != nil {
			t.Fatalf("querying goose_db_version: %v", err)
		}
		if appliedCount < 1 {
			t.Fatalf("\nwanted:\nat least 1 applied local migration\ngot:\n%d", appliedCount)
		}
	})
}

func TestInstallLibraryPackageRollbackGC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	configDir := t.TempDir()
	store, err := localstore.Open(ctx, configDir)
	if err != nil {
		t.Fatalf("opening local store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	zipBytes := buildPackageZip(t, map[string]string{
		"manifest.json": `{"id":"tfkr/rollback-gc","name":"RollbackGC","version":"1.0.0"}`,
		"assets/a.txt":  `payload`,
	})
	pkg, err := domain.ParseExtensionArchive(zipBytes)
	if err != nil {
		t.Fatalf("parsing test archive: %v", err)
	}
	archivePath, err := store.ArchivePath(pkg.Digest)
	if err != nil {
		t.Fatalf("computing archive path: %v", err)
	}

	rawDB, err := sql.Open("sqlite", filepath.Join(configDir, "marasi.db"))
	if err != nil {
		t.Fatalf("opening raw sqlite db: %v", err)
	}
	defer rawDB.Close()

	// Induce an INSERT failure inside the SQLite transaction after os.Rename.
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_library_insert BEFORE INSERT ON rig_library BEGIN SELECT RAISE(ABORT, 'simulated failure'); END;`); err != nil {
		t.Fatalf("creating trigger: %v", err)
	}
	if _, err := store.InstallLibraryPackage(ctx, zipBytes); err == nil {
		t.Fatal("\nwanted:\nerror when rig_library insert fails\ngot:\nnil")
	}
	if _, err := os.Stat(archivePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("\nwanted:\nunreferenced archive garbage-collected after rollback\ngot:\nerr=%v", err)
	}

	// Drop the insert trigger, install normally, then verify a failed update
	// referencing the same digest does NOT delete the committed archive.
	if _, err := rawDB.Exec(`DROP TRIGGER fail_library_insert`); err != nil {
		t.Fatalf("dropping trigger: %v", err)
	}
	if _, err := store.InstallLibraryPackage(ctx, zipBytes); err != nil {
		t.Fatalf("installing library package: %v", err)
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("\nwanted:\ncommitted archive on disk\ngot:\n%v", err)
	}

	if _, err := rawDB.Exec(`CREATE TRIGGER fail_library_update BEFORE UPDATE ON rig_library BEGIN SELECT RAISE(ABORT, 'simulated update failure'); END;`); err != nil {
		t.Fatalf("creating update trigger: %v", err)
	}
	if _, err := store.InstallLibraryPackage(ctx, zipBytes); err == nil {
		t.Fatal("\nwanted:\nerror when rig_library update fails\ngot:\nnil")
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("\nwanted:\nreferenced archive preserved after failed update rollback\ngot:\n%v", err)
	}
}
