package db

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const renameExtensionsToRigsMigrationVersion = 51

func TestRenameExtensionsToRigsMigration(t *testing.T) {
	t.Parallel()

	t.Run("should migrate version 50 extensions, files, logs, documents, and scope rules to rigs cleanly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "v50.marasi")
		conn := openProjectAtVersion(t, path, renameExtensionsToRigsMigrationVersion-1)

		now := time.Now().UTC().Truncate(time.Second)
		pkg, err := domain.ParseExtensionArchive(buildTestPackageZip(t, map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/migrated","name":"Migrated Rig","version":"1.0.0","author":"TFKR","description":"Test","permissions":["hooks:read"]}`),
			"index.json":    []byte(`{"hooks":["request"],"routes":{}}`),
			"hooks.lua":     []byte(`return { request = function(req) end }`),
			"assets/a.txt":  []byte(`asset-bytes`),
		}))
		if err != nil {
			t.Fatalf("parsing package: %v", err)
		}

		rigID := uuid.Must(uuid.NewV7())
		stored, files := domain.NewStoredPackageExtension(rigID, pkg, true, now)
		if _, err := conn.Exec(`INSERT INTO extensions (
			id, package_id, name, version, author, description,
			manifest_json, index_json, hooks_lua, routes_lua,
			enabled, state, installed_at, update_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 'installed', ?, ?)`,
			stored.ID, stringPtrNull(stored.PackageID), stored.Name, stored.Version,
			stored.Author, stored.Description, stringPtrNull(stored.ManifestJSON),
			stringPtrNull(stored.IndexJSON), stringPtrNull(stored.HooksLua),
			stringPtrNull(stored.RoutesLua), stored.InstalledAt, stored.UpdatedAt); err != nil {
			t.Fatalf("inserting v50 extension: %v", err)
		}
		for _, f := range files {
			if _, err := conn.Exec(`INSERT INTO extension_files (extension_id, path, kind, content, mime_type, size_bytes) VALUES (?, ?, ?, ?, ?, ?)`,
				rigID, f.Path, string(f.Kind), f.Content, f.MimeType, f.SizeBytes); err != nil {
				t.Fatalf("inserting v50 extension_files: %v", err)
			}
		}
		logID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO logs (id, timestamp, level, message, extension_id) VALUES (?, ?, 'INFO', 'from v50', ?)`,
			logID, now, rigID); err != nil {
			t.Fatalf("inserting v50 log: %v", err)
		}
		docID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
			VALUES (?, 'extension', ?, 'note', 'Saved', '{"ok":true}', 11, 1, 1, ?, ?)`,
			docID.String(), rigID.String(), now, now); err != nil {
			t.Fatalf("inserting v50 document: %v", err)
		}
		attID := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO document_attachments (id, document_id, filename, mime_type, data, size_bytes, created_at)
			VALUES (?, ?, 'bin.dat', 'application/octet-stream', ?, 3, ?)`,
			attID.String(), docID.String(), []byte{1, 2, 3}, now); err != nil {
			t.Fatalf("inserting v50 attachment: %v", err)
		}
		if _, err := conn.Exec(`INSERT INTO scope_rule (action, host, owner, owner_id) VALUES ('include', 'api\\.example\\.com', 'extension', ?)`,
			rigID.String()); err != nil {
			t.Fatalf("inserting v50 scope_rule: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing v50 db: %v", err)
		}

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		migrated, err := New(path, logger)
		if err != nil {
			t.Fatalf("migrating to v51: %v", err)
		}
		repo := NewProxyRepo(migrated)
		t.Cleanup(func() { _ = repo.Close() })

		// Foreign key integrity check must pass.
		fkRows, err := migrated.reader.Queryx(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatalf("foreign_key_check: %v", err)
		}
		if fkRows.Next() {
			_ = fkRows.Close()
			t.Fatal("\nwanted:\nzero foreign key violations\ngot:\nviolation found")
		}
		_ = fkRows.Close()

		// Rig and files migrated cleanly and digest evaluates.
		gotRig, err := repo.GetExtensionByUUID(rigID)
		if err != nil {
			t.Fatalf("getting migrated rig: %v", err)
		}
		eval, err := repo.EvaluateStoredPackage(context.Background(), gotRig)
		if err != nil || eval.Digest != pkg.Digest {
			t.Fatalf("\nwanted:\ndigest %s\ngot:\neval=%+v err=%v", pkg.Digest, eval, err)
		}

		// Proxy log retains rig_id.
		logs, err := repo.GetLogs()
		if err != nil || len(logs) != 1 || logs[0].ExtensionID == nil || *logs[0].ExtensionID != rigID {
			t.Fatalf("\nwanted:\n1 log with rig_id=%s\ngot:\nlogs=%+v err=%v", rigID, logs, err)
		}

		// Document owner_type migrated from 'extension' to 'rig' with attachment intact.
		doc, err := repo.GetDocument(domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: rigID.String()}, docID)
		if err != nil || doc.OwnerType != "rig" {
			t.Fatalf("\nwanted:\ndocument owner_type=rig\ngot:\ndoc=%+v err=%v", doc, err)
		}
		att, err := repo.GetDocumentAttachment(domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: rigID.String()}, docID, attID)
		if err != nil || len(att.Data) != 3 {
			t.Fatalf("\nwanted:\n3-byte attachment\ngot:\natt=%+v err=%v", att, err)
		}

		// Scope rule owner migrated from 'extension' to 'rig'.
		rules, _, err := repo.GetScope()
		if err != nil || len(rules) != 1 || rules[0].Owner != "rig" || rules[0].OwnerID != rigID.String() {
			t.Fatalf("\nwanted:\n1 scope rule with owner=rig owner_id=%s\ngot:\nrules=%+v err=%v", rigID, rules, err)
		}

		// Round-trip down to 50 and back up to 51 cleanly.
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("sub fs: %v", err)
		}
		provider, err := newMigrationProvider(migrated.writer.DB, migrationsFS)
		if err != nil {
			t.Fatalf("migration provider: %v", err)
		}
		if _, err := provider.DownTo(context.Background(), renameExtensionsToRigsMigrationVersion-1); err != nil {
			t.Fatalf("rolling back migration 51: %v", err)
		}
		if _, err := provider.Up(context.Background()); err != nil {
			t.Fatalf("re-applying migration 51: %v", err)
		}
	})
}
