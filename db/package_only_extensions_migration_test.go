package db

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const packageOnlyExtensionsMigrationVersion = 50

func TestPackageOnlyExtensionsMigration(t *testing.T) {
	t.Parallel()

	t.Run("should migrate pre-Phase-3 project cleanly dropping legacy rows and columns while preserving packaged and dormant rows with owned documents", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pre-phase3.marasi")
		conn := openProjectAtVersion(t, path, packageOnlyExtensionsMigrationVersion-1)

		now := time.Now().UTC().Truncate(time.Second)

		// 1. Seeded workshop exists at version 49; add legacy settings and a proxy log row.
		workshopUUID := uuid.MustParse("01937d13-9632-7f84-add5-14ec2c2c7f43")
		if _, err := conn.Exec(`UPDATE extensions SET settings = '{"legacy_workshop":true}' WHERE id = ?`, workshopUUID); err != nil {
			t.Fatalf("updating workshop settings: %v", err)
		}
		if _, err := conn.Exec(`INSERT INTO logs (id, timestamp, level, message, extension_id) VALUES (?, ?, 'INFO', 'workshop log', ?)`,
			uuid.Must(uuid.NewV7()), now, workshopUUID); err != nil {
			t.Fatalf("inserting workshop log: %v", err)
		}

		// 2. Legacy user single-file extension (package_id IS NULL) with settings and log.
		legacyID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO extensions (
			id, name, source_url, author, lua_content, update_at, enabled, description, settings, state, installed_at
		) VALUES (?, 'legacy-script', 'https://example.test/legacy.lua', 'Author', 'function processRequest(r) end', ?, 1, 'Legacy', '{"k":"v"}', 'installed', ?)`,
			legacyID, now, now); err != nil {
			t.Fatalf("inserting legacy extension: %v", err)
		}
		if _, err := conn.Exec(`INSERT INTO logs (id, timestamp, level, message, extension_id) VALUES (?, ?, 'INFO', 'legacy log', ?)`,
			uuid.Must(uuid.NewV7()), now, legacyID); err != nil {
			t.Fatalf("inserting legacy log: %v", err)
		}

		// 3. Active packaged extension with extension_files, legacy settings blob, log, owned Document, and attachment.
		activePkg, err := domain.ParseExtensionArchive(buildTestPackageZip(t, map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/active-ext","name":"Active Ext","version":"1.2.3","author":"TFKR","description":"Active packaged ext","permissions":["hooks:read"]}`),
			"index.json":    []byte(`{"hooks":["request"],"routes":{}}`),
			"hooks.lua":     []byte(`return { request = function(req) end }`),
			"lib/util.lua":  []byte(`return { ok = true }`),
			"assets/hi.txt": []byte(`hello asset`),
		}))
		if err != nil {
			t.Fatalf("parsing active package: %v", err)
		}
		activeID := uuid.Must(uuid.NewV7())
		activeExt, activeFiles := domain.NewStoredPackageExtension(activeID, activePkg, true, now)
		if _, err := conn.Exec(`INSERT INTO extensions (
			id, name, source_url, author, lua_content, update_at, enabled, description, settings,
			package_id, version, manifest_json, index_json, hooks_lua, routes_lua, state, installed_at
		) VALUES (?, ?, '', ?, '', ?, 1, ?, '{"old_blob":"should_not_affect_fingerprint"}', ?, ?, ?, ?, ?, ?, 'installed', ?)`,
			activeExt.ID, activeExt.Name, activeExt.Author, activeExt.UpdatedAt, activeExt.Description,
			stringPtrNull(activeExt.PackageID), activeExt.Version,
			stringPtrNull(activeExt.ManifestJSON), stringPtrNull(activeExt.IndexJSON),
			stringPtrNull(activeExt.HooksLua), stringPtrNull(activeExt.RoutesLua), activeExt.InstalledAt); err != nil {
			t.Fatalf("inserting active packaged extension: %v", err)
		}
		for _, f := range activeFiles {
			if _, err := conn.Exec(`INSERT INTO extension_files (extension_id, path, kind, content, mime_type, size_bytes) VALUES (?, ?, ?, ?, ?, ?)`,
				activeID, f.Path, string(f.Kind), f.Content, f.MimeType, f.SizeBytes); err != nil {
				t.Fatalf("inserting active extension file %s: %v", f.Path, err)
			}
		}
		activeLogID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO logs (id, timestamp, level, message, extension_id) VALUES (?, ?, 'INFO', 'active pkg log', ?)`,
			activeLogID, now, activeID); err != nil {
			t.Fatalf("inserting active pkg log: %v", err)
		}
		activeDocID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
			VALUES (?, 'extension', ?, 'note', 'Active Doc', '{"a":1}', 7, 1, 1, ?, ?)`,
			activeDocID.String(), activeID.String(), now, now); err != nil {
			t.Fatalf("inserting active doc: %v", err)
		}
		activeAttID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO document_attachments (id, document_id, filename, mime_type, data, size_bytes, created_at)
			VALUES (?, ?, 'proof.bin', 'application/octet-stream', ?, 4, ?)`,
			activeAttID.String(), activeDocID.String(), []byte{1, 2, 3, 4}, now); err != nil {
			t.Fatalf("inserting active attachment: %v", err)
		}

		// 4. Dormant removed packaged extension with owned Document and attachment.
		dormantID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO extensions (
			id, name, source_url, author, lua_content, update_at, enabled, description, settings,
			package_id, version, manifest_json, index_json, hooks_lua, routes_lua, state, installed_at
		) VALUES (?, 'Dormant Ext', '', 'TFKR', '', ?, 0, 'Dormant', '{"legacy":1}', 'tfkr/dormant-ext', '1.0.0', NULL, NULL, NULL, NULL, 'removed', ?)`,
			dormantID, now, now); err != nil {
			t.Fatalf("inserting dormant extension: %v", err)
		}
		dormantDocID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
			VALUES (?, 'extension', ?, 'finding_draft', 'Saved Draft', '{"saved":true}', 14, 2, 1, ?, ?)`,
			dormantDocID.String(), dormantID.String(), now, now); err != nil {
			t.Fatalf("inserting dormant doc: %v", err)
		}
		dormantAttID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO document_attachments (id, document_id, filename, mime_type, data, size_bytes, created_at)
			VALUES (?, ?, 'evidence.txt', 'text/plain', ?, 8, ?)`,
			dormantAttID.String(), dormantDocID.String(), []byte("evidence"), now); err != nil {
			t.Fatalf("inserting dormant attachment: %v", err)
		}

		if err := conn.Close(); err != nil {
			t.Fatalf("closing pre-migration db: %v", err)
		}

		// Open via db.New to run migration 00050.
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		migrated, err := New(path, logger)
		if err != nil {
			t.Fatalf("opening project to migrate: %v", err)
		}
		repo := NewProxyRepo(migrated)
		t.Cleanup(func() { _ = repo.Close() })

		// Verify columns dropped: no lua_content, source_url, or settings.
		var cols []struct {
			Name string `db:"name"`
		}
		if err := migrated.reader.Select(&cols, `SELECT name FROM pragma_table_info('extensions')`); err != nil {
			t.Fatalf("reading extensions columns: %v", err)
		}
		colNames := make([]string, len(cols))
		for i, c := range cols {
			colNames[i] = c.Name
		}
		for _, dropped := range []string{"lua_content", "source_url", "settings"} {
			if slices.Contains(colNames, dropped) {
				t.Errorf("\nwanted:\ncolumn %q dropped from extensions\ngot:\ncolumns %v", dropped, colNames)
			}
		}

		// Verify idx_extensions_active_legacy_name is gone and idx_extensions_active_package_id exists.
		var legacyIdxCount, pkgIdxCount int
		if err := migrated.reader.Get(&legacyIdxCount, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_extensions_active_legacy_name'`); err != nil {
			t.Fatalf("checking legacy index: %v", err)
		}
		if legacyIdxCount != 0 {
			t.Fatalf("\nwanted:\nidx_extensions_active_legacy_name dropped\ngot:\ncount=%d", legacyIdxCount)
		}
		if err := migrated.reader.Get(&pkgIdxCount, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_extensions_active_package_id'`); err != nil {
			t.Fatalf("checking package index: %v", err)
		}
		if pkgIdxCount != 1 {
			t.Fatalf("\nwanted:\nidx_extensions_active_package_id present\ngot:\ncount=%d", pkgIdxCount)
		}

		// Verify PRAGMA foreign_key_check is clean.
		rows, err := migrated.reader.Queryx(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatalf("running foreign_key_check: %v", err)
		}
		if rows.Next() {
			_ = rows.Close()
			t.Fatal("\nwanted:\nzero foreign key violations\ngot:\nforeign key violation present")
		}
		_ = rows.Close()

		// Verify only the active packaged row and dormant packaged row remain.
		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("listing migrated extensions: %v", err)
		}
		if len(exts) != 2 {
			t.Fatalf("\nwanted:\n2 extensions (active packaged + dormant removed)\ngot:\n%d (%+v)", len(exts), exts)
		}

		gotActive, err := repo.GetExtensionByUUID(activeID)
		if err != nil {
			t.Fatalf("getting active extension: %v", err)
		}
		if gotActive.PackageID == nil || *gotActive.PackageID != "tfkr/active-ext" || gotActive.State != domain.ExtensionStateInstalled {
			t.Fatalf("\nwanted:\nactive packaged row intact\ngot:\n%+v", gotActive)
		}
		eval, err := repo.EvaluateStoredPackage(context.Background(), gotActive)
		if err != nil || eval.Digest != activePkg.Digest {
			t.Fatalf("\nwanted:\nmatching active package digest %s\ngot:\neval=%+v err=%v", activePkg.Digest, eval, err)
		}
		// Active package log row survives.
		var activeLogCount int
		if err := migrated.reader.Get(&activeLogCount, `SELECT COUNT(*) FROM logs WHERE id = ?`, activeLogID); err != nil || activeLogCount != 1 {
			t.Fatalf("\nwanted:\nactive extension log preserved\ngot:\ncount=%d err=%v", activeLogCount, err)
		}

		// Dormant removed row survives with id, package_id, name, state='removed'.
		gotDormant, err := repo.GetExtensionByUUID(dormantID)
		if err != nil {
			t.Fatalf("getting dormant extension: %v", err)
		}
		if gotDormant.PackageID == nil || *gotDormant.PackageID != "tfkr/dormant-ext" || gotDormant.Name != "Dormant Ext" || gotDormant.State != domain.ExtensionStateRemoved {
			t.Fatalf("\nwanted:\ndormant removed row intact\ngot:\n%+v", gotDormant)
		}

		// Owned documents and attachments survive for both active and dormant extensions.
		for label, extID := range map[string]uuid.UUID{"active": activeID, "dormant": dormantID} {
			summary, err := repo.GetExtensionImportedDataSummary(context.Background(), extID)
			if err != nil {
				t.Fatalf("summary for %s: %v", label, err)
			}
			if summary.DocumentCount != 1 {
				t.Fatalf("%s: wanted 1 document preserved, got %+v", label, summary)
			}
		}
		att, err := repo.GetDocumentAttachment(domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: dormantID.String()}, dormantDocID, dormantAttID)
		if err != nil || string(att.Data) != "evidence" {
			t.Fatalf("\nwanted:\ndormant attachment intact\ngot:\natt=%+v err=%v", att, err)
		}

		// Fingerprint must cover Documents + attachments ONLY (no legacy settings).
		fpWithDocs, err := repo.ComputeExtensionDataFingerprint(context.Background(), activeID)
		if err != nil {
			t.Fatalf("computing fingerprint: %v", err)
		}
		if fpWithDocs == domain.EmptyExtensionDataFingerprint() {
			t.Fatal("\nwanted:\nnon-empty fingerprint while documents exist\ngot:\nempty fingerprint")
		}
		if err := repo.ClearExtensionData(activeID); err != nil {
			t.Fatalf("clearing extension data: %v", err)
		}
		fpAfterClear, err := repo.ComputeExtensionDataFingerprint(context.Background(), activeID)
		if err != nil {
			t.Fatalf("computing cleared fingerprint: %v", err)
		}
		if fpAfterClear != domain.EmptyExtensionDataFingerprint() {
			t.Fatalf("\nwanted:\nempty fingerprint %s after clearing documents\ngot:\n%s", domain.EmptyExtensionDataFingerprint(), fpAfterClear)
		}
	})

	t.Run("should seed zero workshop or legacy extension rows on a fresh project", func(t *testing.T) {
		repo := setupTestDB(t)
		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("listing fresh project extensions: %v", err)
		}
		if len(exts) != 0 {
			t.Fatalf("\nwanted:\n0 seeded extensions in a fresh project\ngot:\n%d (%+v)", len(exts), exts)
		}
	})
}
