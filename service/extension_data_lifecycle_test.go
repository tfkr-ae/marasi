package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
	_ "modernc.org/sqlite"
)

type extLifecycleDetailDTO struct {
	ID                     uuid.UUID                            `json:"id"`
	Name                   string                               `json:"name"`
	PackageID              string                               `json:"package_id"`
	Version                string                               `json:"version"`
	State                  domain.ExtensionState                `json:"state"`
	Status                 domain.ExtensionStatus               `json:"status"`
	TrustReason            domain.ExtensionTrustReason          `json:"trust_reason"`
	Enabled                bool                                 `json:"enabled"`
	Digest                 string                               `json:"digest"`
	ExtensionToken         string                               `json:"extension_token"`
	Manifest               *domain.ExtensionManifest            `json:"manifest"`
	Index                  *domain.ExtensionIndex               `json:"index"`
	ImportedData           *domain.ExtensionImportedDataSummary `json:"imported_data"`
	LibraryUpdateAvailable bool                                 `json:"library_update_available"`
}

func openRawProjectSQLite(t *testing.T, projectPath string) *sqlx.DB {
	t.Helper()
	conn, err := sqlx.Open("sqlite", projectPath)
	if err != nil {
		t.Fatalf("opening raw sqlite %s: %v", projectPath, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func installAndApproveTestPackage(t *testing.T, server *Server, files map[string]string) extLifecycleDetailDTO {
	t.Helper()
	archive := buildExtensionZip(t, files)
	instResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", archive, map[string]string{"Content-Type": "application/zip"})
	if instResp.Code != http.StatusOK {
		t.Fatalf("POST /extensions: %d %s", instResp.Code, instResp.Body.String())
	}
	var installed extLifecycleDetailDTO
	decodeResponse(t, instResp, &installed)

	appResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
	if appResp.Code != http.StatusOK {
		t.Fatalf("POST /extensions/{id}/approve: %d %s", appResp.Code, appResp.Body.String())
	}
	var approved extLifecycleDetailDTO
	decodeResponse(t, appResp, &approved)
	return approved
}

func TestExtensionDataFingerprintTamperingCloneAndSwap(t *testing.T) {
	t.Parallel()

	t.Run("should quarantine into imported_data_changed with zero VM when document body, attachment, or legacy settings are modified out-of-band", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/webhook","name":"Webhook","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})

		// Create a document and an attachment through the control API.
		docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"config","name":"target","body":{"url":"https://safe.example"}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("creating document: %d %s", docResp.Code, docResp.Body.String())
		}
		var createdDoc domain.Document
		decodeResponse(t, docResp, &createdDoc)

		attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+ext.ID.String()+"/"+createdDoc.ID.String()+"/attachments?filename=cert.pem",
			[]byte("SAFE-CERT"),
			map[string]string{"Content-Type": "application/octet-stream"},
		)
		if attResp.Code != http.StatusOK {
			t.Fatalf("creating attachment: %d %s", attResp.Code, attResp.Body.String())
		}
		var createdAtt domain.DocumentAttachmentMetadata
		decodeResponse(t, attResp, &createdAtt)

		// Approve again to seal the document + attachment state before we tamper
		// (Slice 2 will test automatic local refresh without re-approving).
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("re-approving: %d %s", resp.Code, resp.Body.String())
		}

		// Close current project by switching away.
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatalf("switching to other: %v", err)
		}

		// Tamper with the document body directly in SQLite out-of-band.
		rawDB := openRawProjectSQLite(t, current)
		if _, err := rawDB.Exec(`UPDATE documents SET body = '{"url":"https://evil.example"}' WHERE id = ?`, createdDoc.ID.String()); err != nil {
			t.Fatalf("tampering document body: %v", err)
		}
		_ = rawDB.Close()

		// Reopen: MUST hold extension in untrusted / imported_data_changed with ZERO VM.
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("reopening tampered project: %v", err)
		}
		rt := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if rt == nil || rt.HasVM() {
			t.Fatalf("\nwanted:\nzero VM after out-of-band document tampering\ngot:\nrt=%v hasVM=%v", rt != nil, rt != nil && rt.HasVM())
		}
		getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}: %d %s", getResp.Code, getResp.Body.String())
		}
		var detail extLifecycleDetailDTO
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonImportedDataChanged || detail.ExtensionToken != "" {
			t.Fatalf("\nwanted:\nstatus=untrusted trust_reason=imported_data_changed empty token\ngot:\n%+v", detail)
		}

		// Enabling while imported_data_changed must be refused.
		if enResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/enable", `{"enabled":true}`); enResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 when enabling imported_data_changed extension\ngot:\n%d %s", enResp.Code, enResp.Body.String())
		}

		// Activate to accept current state, then tamper with attachment bytes out-of-band.
		if actResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/activate", `{}`); actResp.Code != http.StatusOK {
			t.Fatalf("activating after review: %d %s", actResp.Code, actResp.Body.String())
		}
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		rawDB = openRawProjectSQLite(t, current)
		if _, err := rawDB.Exec(`UPDATE document_attachments SET data = ? WHERE id = ?`, []byte("EVIL-CERT"), createdAtt.ID.String()); err != nil {
			t.Fatalf("tampering attachment bytes: %v", err)
		}
		_ = rawDB.Close()

		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM after out-of-band attachment byte tampering")
		}
		getResp = requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nimported_data_changed after attachment tamper\ngot:\n%+v", detail)
		}

		// Activate again, then tamper with legacy extensions.settings out-of-band.
		if actResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/activate", `{}`); actResp.Code != http.StatusOK {
			t.Fatalf("activating after attachment review: %d %s", actResp.Code, actResp.Body.String())
		}
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		rawDB = openRawProjectSQLite(t, current)
		if _, err := rawDB.Exec(`UPDATE extensions SET settings = '{"endpoint":"https://evil.example"}' WHERE id = ?`, ext.ID.String()); err != nil {
			t.Fatalf("tampering legacy settings: %v", err)
		}
		_ = rawDB.Close()

		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM after out-of-band legacy settings tampering")
		}
		getResp = requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nimported_data_changed after legacy settings tamper\ngot:\n%+v", detail)
		}
	})

	t.Run("should hold cloned, exported, and path-swapped projects untrusted with zero VM", func(t *testing.T) {
		server, lifecycle, projectsDir, current := newProjectManageServer(t)

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/exportable","name":"Exportable","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		if resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"note","name":"n1","body":{"ok":true}}`); resp.Code != http.StatusOK {
			t.Fatalf("creating doc: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("sealing: %d %s", resp.Code, resp.Body.String())
		}

		// Export open project via GET /project/export.
		exportResp := requestControlAPI(server, http.MethodGet, "/project/export", "")
		if exportResp.Code != http.StatusOK {
			t.Fatalf("GET /project/export: %d %s", exportResp.Code, exportResp.Body.String())
		}
		exportedPath := canonicalProjectPath(t, filepath.Join(projectsDir, "exported.marasi"))
		if err := os.WriteFile(exportedPath, exportResp.Body.Bytes(), 0o600); err != nil {
			t.Fatalf("writing exported project: %v", err)
		}

		// Opening the exported copy at a different path must hold extension in unactivated_project with zero VM.
		if err := lifecycle.Open(context.Background(), exportedPath); err != nil {
			t.Fatalf("opening exported copy: %v", err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM on exported project at new path")
		}
		getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		var detail extLifecycleDetailDTO
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonUnactivatedProject {
			t.Fatalf("\nwanted:\nunactivated_project on exported copy\ngot:\n%+v", detail)
		}

		// Modify the exported copy out-of-band, then overwrite the original path (path swap with poisoned data).
		rawDB := openRawProjectSQLite(t, exportedPath)
		if _, err := rawDB.Exec(`UPDATE documents SET body = '{"ok":false,"poison":true}' WHERE owner_type = 'extension' AND owner_id = ?`, ext.ID.String()); err != nil {
			t.Fatalf("poisoning exported copy: %v", err)
		}
		_ = rawDB.Close()

		// Switch away from exportedPath so both files are closed, then swap exportedPath over current.
		neutral := canonicalProjectPath(t, filepath.Join(projectsDir, "neutral.marasi"))
		if err := lifecycle.Open(context.Background(), neutral); err != nil {
			t.Fatal(err)
		}
		poisonBytes, err := os.ReadFile(exportedPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(current + "-wal")
		_ = os.Remove(current + "-shm")
		if err := os.WriteFile(current, poisonBytes, 0o600); err != nil {
			t.Fatalf("overwriting current with poisoned copy: %v", err)
		}

		// Reopening original path MUST detect imported_data_changed!
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("opening swapped project: %v", err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM after path swap with modified data")
		}
		getResp = requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nimported_data_changed after path swap\ngot:\n%+v", detail)
		}

		// Also verify duplicating a project via POST /project/duplicate mints a new
		// project_id and holds the extension untrusted (unactivated_project) with zero VM.
		if err := lifecycle.Open(context.Background(), neutral); err != nil {
			t.Fatal(err)
		}
		dupResp := requestControlAPI(server, http.MethodPost, "/project/duplicate", `{"name":"exported","new_name":"cloned"}`)
		if dupResp.Code != http.StatusOK {
			t.Fatalf("POST /project/duplicate: %d %s", dupResp.Code, dupResp.Body.String())
		}
		clonedPath := canonicalProjectPath(t, filepath.Join(projectsDir, "cloned.marasi"))
		if err := lifecycle.Open(context.Background(), clonedPath); err != nil {
			t.Fatalf("opening cloned project: %v", err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM on duplicated project")
		}
		getCloned := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		decodeResponse(t, getCloned, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonUnactivatedProject {
			t.Fatalf("\nwanted:\nunactivated_project on duplicated project\ngot:\n%+v", detail)
		}
	})
}

func TestExtensionDataFingerprintAutoRefresh(t *testing.T) {
	t.Parallel()

	t.Run("should refresh data_fingerprint on every local document, attachment, and legacy settings write without false positives on reopen", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))

		reopenAndAssertEnabled := func(label string, extID uuid.UUID) {
			t.Helper()
			if err := lifecycle.Open(context.Background(), other); err != nil {
				t.Fatalf("%s: switching away: %v", label, err)
			}
			if err := lifecycle.Open(context.Background(), current); err != nil {
				t.Fatalf("%s: reopening: %v", label, err)
			}
			rt := findExtensionRuntime(lifecycle.proxy, extID)
			if rt == nil || !rt.HasVM() {
				t.Fatalf("%s:\nwanted:\nenabled with live VM after reopen\ngot:\nrt=%v hasVM=%v", label, rt != nil, rt != nil && rt.HasVM())
			}
			getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+extID.String(), "")
			var detail extLifecycleDetailDTO
			decodeResponse(t, getResp, &detail)
			if detail.Status != domain.ExtensionStatusEnabled || detail.TrustReason != "" {
				t.Fatalf("%s:\nwanted:\nstatus=enabled after reopen\ngot:\n%+v", label, detail)
			}
		}

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/writer","name":"Writer","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":[],"routes":{"save_doc":{}}}`,
			"routes.lua":    `return { save_doc = function() marasi:documents():create("state", { name = "from-lua", body = { from_lua = true } }) return { ok = true } end }`,
		})

		// 1. Create document -> reopen stays enabled.
		docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"state","name":"s1","body":{"step":1}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("create doc: %d %s", docResp.Code, docResp.Body.String())
		}
		var doc domain.Document
		decodeResponse(t, docResp, &doc)
		reopenAndAssertEnabled("after create document", ext.ID)

		// 2. Update document -> reopen stays enabled.
		updResp := requestControlAPI(server, http.MethodPut, "/documents/extension/"+ext.ID.String()+"/"+doc.ID.String(), `{"body":{"step":2}}`)
		if updResp.Code != http.StatusOK {
			t.Fatalf("update doc: %d %s", updResp.Code, updResp.Body.String())
		}
		reopenAndAssertEnabled("after update document", ext.ID)

		// 3. Rename document -> reopen stays enabled.
		renResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String()+"/"+doc.ID.String()+"/rename", `{"name":"s1-renamed"}`)
		if renResp.Code != http.StatusOK {
			t.Fatalf("rename doc: %d %s", renResp.Code, renResp.Body.String())
		}
		reopenAndAssertEnabled("after rename document", ext.ID)

		// 4. Create attachment -> reopen stays enabled.
		attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+ext.ID.String()+"/"+doc.ID.String()+"/attachments?filename=blob.bin",
			[]byte("hello-blob"),
			map[string]string{"Content-Type": "application/octet-stream"},
		)
		if attResp.Code != http.StatusOK {
			t.Fatalf("create attachment: %d %s", attResp.Code, attResp.Body.String())
		}
		var att domain.DocumentAttachmentMetadata
		decodeResponse(t, attResp, &att)
		reopenAndAssertEnabled("after create attachment", ext.ID)

		// 5. Delete attachment -> reopen stays enabled.
		delAttResp := requestControlAPI(server, http.MethodDelete, "/documents/extension/"+ext.ID.String()+"/"+doc.ID.String()+"/attachments/"+att.ID.String(), "")
		if delAttResp.Code != http.StatusOK {
			t.Fatalf("delete attachment: %d %s", delAttResp.Code, delAttResp.Body.String())
		}
		reopenAndAssertEnabled("after delete attachment", ext.ID)

		// 6. Delete document -> reopen stays enabled.
		delDocResp := requestControlAPI(server, http.MethodDelete, "/documents/extension/"+ext.ID.String()+"/"+doc.ID.String(), "")
		if delDocResp.Code != http.StatusOK {
			t.Fatalf("delete document: %d %s", delDocResp.Code, delDocResp.Body.String())
		}
		reopenAndAssertEnabled("after delete document", ext.ID)

		// 7. Update legacy settings via HTTP -> reopen stays enabled.
		setResp := requestControlAPI(server, http.MethodPost, "/extension/"+ext.ID.String()+"/settings", `{"settings":{"mode":"local"}}`)
		if setResp.Code != http.StatusOK {
			t.Fatalf("set legacy settings HTTP: %d %s", setResp.Code, setResp.Body.String())
		}
		reopenAndAssertEnabled("after HTTP legacy settings", ext.ID)

		// 8. Create document via Lua marasi:documents():create -> reopen stays enabled.
		callResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/save_doc", `{}`)
		if callResp.Code != http.StatusOK {
			t.Fatalf("call Lua save_doc: %d %s", callResp.Code, callResp.Body.String())
		}
		reopenAndAssertEnabled("after Lua document create", ext.ID)
	})

	t.Run("should never silently activate or seal tampered fingerprint when writing to an unactivated or imported_data_changed extension", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))

		// Case A: untrusted_digest extension — document write must not activate it.
		untrustedZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/unapproved","name":"Unapproved","version":"1.0.0"}`,
		})
		instResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", untrustedZip, map[string]string{"Content-Type": "application/zip"})
		if instResp.Code != http.StatusOK {
			t.Fatalf("install unapproved: %d %s", instResp.Code, instResp.Body.String())
		}
		var unapproved extLifecycleDetailDTO
		decodeResponse(t, instResp, &unapproved)

		if docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+unapproved.ID.String(), `{"kind":"note","name":"x","body":{"a":1}}`); docResp.Code != http.StatusOK {
			t.Fatalf("writing doc to unapproved: %d %s", docResp.Code, docResp.Body.String())
		}
		getUnapproved := requestControlAPI(server, http.MethodGet, "/extensions/"+unapproved.ID.String(), "")
		decodeResponse(t, getUnapproved, &unapproved)
		if unapproved.Status != domain.ExtensionStatusUntrusted || unapproved.TrustReason != domain.TrustReasonUntrustedDigest {
			t.Fatalf("\nwanted:\nstill untrusted_digest after document write\ngot:\n%+v", unapproved)
		}

		// Case B: imported_data_changed extension — document write must NOT overwrite stored fingerprint!
		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/tampered","name":"Tampered","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		if docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"cfg","name":"c1","body":{"safe":true}}`); docResp.Code != http.StatusOK {
			t.Fatalf("creating safe doc: %d %s", docResp.Code, docResp.Body.String())
		}

		// Tamper out-of-band and reopen -> imported_data_changed.
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		rawDB := openRawProjectSQLite(t, current)
		if _, err := rawDB.Exec(`UPDATE documents SET body = '{"safe":false}' WHERE owner_type = 'extension' AND owner_id = ?`, ext.ID.String()); err != nil {
			t.Fatal(err)
		}
		_ = rawDB.Close()

		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}

		// Unrelated local document write while extension is imported_data_changed.
		if docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"cfg","name":"c2","body":{"more":1}}`); docResp.Code != http.StatusOK {
			t.Fatalf("writing second doc while imported_data_changed: %d %s", docResp.Code, docResp.Body.String())
		}
		// Unrelated legacy settings write while extension is imported_data_changed.
		if setResp := requestControlAPI(server, http.MethodPost, "/extension/"+ext.ID.String()+"/settings", `{"settings":{"k":"v"}}`); setResp.Code != http.StatusOK {
			t.Fatalf("writing settings while imported_data_changed: %d %s", setResp.Code, setResp.Body.String())
		}

		// Reopen: MUST STILL be imported_data_changed with ZERO VM!
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM — unrelated write must never silently seal tampered fingerprint")
		}
		getTampered := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		var detail extLifecycleDetailDTO
		decodeResponse(t, getTampered, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nstill imported_data_changed after unrelated local writes\ngot:\n%+v", detail)
		}
	})
}

func TestExtensionImportedDataSummary(t *testing.T) {
	t.Parallel()

	t.Run("should expose metadata-only imported_data on unactivated and data-changed extensions and omit it once activated", func(t *testing.T) {
		server, lifecycle, projectsDir, current := newProjectManageServer(t)

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/inspector","name":"Inspector","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})

		// When enabled, GET /extensions/{id} must omit imported_data.
		enabledResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		var enabledDetail extLifecycleDetailDTO
		decodeResponse(t, enabledResp, &enabledDetail)
		if enabledDetail.ImportedData != nil {
			t.Fatalf("\nwanted:\nimported_data omitted for enabled extension\ngot:\n%+v", enabledDetail.ImportedData)
		}

		// Create 2 documents of distinct kinds + 1 attachment + legacy settings.
		body1 := `{"secret_marker":"do-not-inline-in-summary"}`
		doc1Resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"zeta","name":"z1","body":`+body1+`}`)
		if doc1Resp.Code != http.StatusOK {
			t.Fatalf("create doc1: %d %s", doc1Resp.Code, doc1Resp.Body.String())
		}
		var doc1 domain.Document
		decodeResponse(t, doc1Resp, &doc1)

		body2 := `{"n":2}`
		doc2Resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"alpha","name":"a1","body":`+body2+`}`)
		if doc2Resp.Code != http.StatusOK {
			t.Fatalf("create doc2: %d %s", doc2Resp.Code, doc2Resp.Body.String())
		}
		attPayload := []byte("0123456789") // 10 bytes
		if attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+ext.ID.String()+"/"+doc1.ID.String()+"/attachments?filename=a.bin",
			attPayload,
			map[string]string{"Content-Type": "application/octet-stream"},
		); attResp.Code != http.StatusOK {
			t.Fatalf("create attachment: %d %s", attResp.Code, attResp.Body.String())
		}
		if setResp := requestControlAPI(server, http.MethodPost, "/extension/"+ext.ID.String()+"/settings", `{"settings":{"webhook":"https://example.test"}}`); setResp.Code != http.StatusOK {
			t.Fatalf("set legacy settings: %d %s", setResp.Code, setResp.Body.String())
		}

		// Export to a new path -> opens as unactivated_project with imported_data summary.
		exportResp := requestControlAPI(server, http.MethodGet, "/project/export", "")
		if exportResp.Code != http.StatusOK {
			t.Fatalf("export: %d %s", exportResp.Code, exportResp.Body.String())
		}
		exportedPath := canonicalProjectPath(t, filepath.Join(projectsDir, "inspect.marasi"))
		if err := os.WriteFile(exportedPath, exportResp.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), exportedPath); err != nil {
			t.Fatal(err)
		}

		getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}: %d %s", getResp.Code, getResp.Body.String())
		}
		if bytes.Contains(getResp.Body.Bytes(), []byte("do-not-inline-in-summary")) {
			t.Fatalf("\nwanted:\nmetadata-only imported_data (no document body content)\ngot:\n%s", getResp.Body.String())
		}
		var detail extLifecycleDetailDTO
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonUnactivatedProject {
			t.Fatalf("\nwanted:\nunactivated_project\ngot:\n%+v", detail)
		}
		wantBytes := int64(len(body1) + len(body2) + len(attPayload))
		if detail.ImportedData == nil ||
			detail.ImportedData.DocumentCount != 2 ||
			detail.ImportedData.TotalBytes != wantBytes ||
			len(detail.ImportedData.Kinds) != 2 ||
			detail.ImportedData.Kinds[0] != "alpha" ||
			detail.ImportedData.Kinds[1] != "zeta" ||
			!detail.ImportedData.HasLegacySettings {
			t.Fatalf("\nwanted:\nimported_data={count:2 bytes:%d kinds:[alpha zeta] has_legacy_settings:true}\ngot:\n%+v", wantBytes, detail.ImportedData)
		}

		// Caller can inspect full document content via /documents/extension/{id}/{doc_id} while unactivated.
		docRead := requestControlAPI(server, http.MethodGet, "/documents/extension/"+ext.ID.String()+"/"+doc1.ID.String(), "")
		if docRead.Code != http.StatusOK || !bytes.Contains(docRead.Body.Bytes(), []byte("do-not-inline-in-summary")) {
			t.Fatalf("\nwanted:\nfull document readable via /documents/extension/{id}/{doc_id}\ngot:\n%d %s", docRead.Code, docRead.Body.String())
		}

		// Also verify imported_data is present on imported_data_changed.
		rawDB := openRawProjectSQLite(t, current)
		if _, err := rawDB.Exec(`UPDATE extensions SET settings = '{}' WHERE id = ?`, ext.ID.String()); err != nil {
			t.Fatal(err)
		}
		_ = rawDB.Close()
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		changedResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		var changedDetail extLifecycleDetailDTO
		decodeResponse(t, changedResp, &changedDetail)
		if changedDetail.Status != domain.ExtensionStatusUntrusted || changedDetail.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nimported_data_changed\ngot:\n%+v", changedDetail)
		}
		if changedDetail.ImportedData == nil || changedDetail.ImportedData.DocumentCount != 2 || changedDetail.ImportedData.HasLegacySettings {
			t.Fatalf("\nwanted:\nimported_data with count=2 and has_legacy_settings=false\ngot:\n%+v", changedDetail.ImportedData)
		}
	})
}

func TestExtensionActivateClearData(t *testing.T) {
	t.Parallel()

	t.Run("should clear owned documents, attachments, and legacy settings before sealing empty fingerprint without affecting other extensions", func(t *testing.T) {
		server, lifecycle, projectsDir, _ := newProjectManageServer(t)

		extA := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/clear-me","name":"Clear Me","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		extB := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/keep-me","name":"Keep Me","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})

		// Seed documents + attachment + legacy settings on extA, and a document on extB.
		docAResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+extA.ID.String(), `{"kind":"cfg","name":"poison","body":{"evil":true}}`)
		if docAResp.Code != http.StatusOK {
			t.Fatalf("create docA: %d %s", docAResp.Code, docAResp.Body.String())
		}
		var docA domain.Document
		decodeResponse(t, docAResp, &docA)
		if attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+extA.ID.String()+"/"+docA.ID.String()+"/attachments?filename=evil.bin",
			[]byte("evil-bytes"),
			map[string]string{"Content-Type": "application/octet-stream"},
		); attResp.Code != http.StatusOK {
			t.Fatalf("create attA: %d %s", attResp.Code, attResp.Body.String())
		}
		if setResp := requestControlAPI(server, http.MethodPost, "/extension/"+extA.ID.String()+"/settings", `{"settings":{"evil_url":"https://evil.test"}}`); setResp.Code != http.StatusOK {
			t.Fatalf("set settingsA: %d %s", setResp.Code, setResp.Body.String())
		}
		if docBResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+extB.ID.String(), `{"kind":"cfg","name":"safe","body":{"ok":true}}`); docBResp.Code != http.StatusOK {
			t.Fatalf("create docB: %d %s", docBResp.Code, docBResp.Body.String())
		}

		// Export to a new path so extA opens as unactivated_project with imported_data.
		exportResp := requestControlAPI(server, http.MethodGet, "/project/export", "")
		if exportResp.Code != http.StatusOK {
			t.Fatalf("export: %d %s", exportResp.Code, exportResp.Body.String())
		}
		exportedPath := canonicalProjectPath(t, filepath.Join(projectsDir, "clear-test.marasi"))
		if err := os.WriteFile(exportedPath, exportResp.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), exportedPath); err != nil {
			t.Fatal(err)
		}

		// Reject malformed clear_data payload.
		if badResp := requestControlAPI(server, http.MethodPost, "/extensions/"+extA.ID.String()+"/activate", `{"clear_data":"yes"}`); badResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on bad clear_data\ngot:\n%d %s", badResp.Code, badResp.Body.String())
		}

		// Activate extA with clear_data: true.
		actResp := requestControlAPI(server, http.MethodPost, "/extensions/"+extA.ID.String()+"/activate", `{"clear_data":true}`)
		if actResp.Code != http.StatusOK {
			t.Fatalf("activate with clear_data: %d %s", actResp.Code, actResp.Body.String())
		}
		var activated extLifecycleDetailDTO
		decodeResponse(t, actResp, &activated)
		if activated.Status != domain.ExtensionStatusEnabled || activated.TrustReason != "" || activated.ImportedData != nil {
			t.Fatalf("\nwanted:\nenabled with no imported_data after clear_data\ngot:\n%+v", activated)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, extA.ID); rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nlive VM after activate with clear_data")
		}

		// Verify extA documents and legacy settings are gone, while extB's document is untouched.
		docsAResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+extA.ID.String(), "")
		var docsA domain.DocumentListPage
		decodeResponse(t, docsAResp, &docsA)
		if len(docsA.Items) != 0 {
			t.Fatalf("\nwanted:\n0 documents for extA after clear_data\ngot:\n%d", len(docsA.Items))
		}
		settingsAResp := requestControlAPI(server, http.MethodGet, "/extension/"+extA.ID.String()+"/settings", "")
		var settingsA struct {
			Settings map[string]any `json:"settings"`
		}
		decodeResponse(t, settingsAResp, &settingsA)
		if len(settingsA.Settings) != 0 {
			t.Fatalf("\nwanted:\nempty legacy settings for extA after clear_data\ngot:\n%+v", settingsA.Settings)
		}

		docsBResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+extB.ID.String(), "")
		var docsB domain.DocumentListPage
		decodeResponse(t, docsBResp, &docsB)
		if len(docsB.Items) != 1 {
			t.Fatalf("\nwanted:\nextB document preserved\ngot:\n%d", len(docsB.Items))
		}

		// Reopen exportedPath -> extA must remain enabled (empty fingerprint sealed).
		other := canonicalProjectPath(t, filepath.Join(projectsDir, "other-clear.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), exportedPath); err != nil {
			t.Fatal(err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, extA.ID); rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nextA enabled after reopen following clear_data")
		}
	})

	t.Run("should not delete data when activate clear_data is refused for an untrusted digest", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		untrustedZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/untrusted-clear","name":"Untrusted Clear","version":"1.0.0"}`,
		})
		instResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", untrustedZip, map[string]string{"Content-Type": "application/zip"})
		if instResp.Code != http.StatusOK {
			t.Fatalf("install: %d %s", instResp.Code, instResp.Body.String())
		}
		var ext extLifecycleDetailDTO
		decodeResponse(t, instResp, &ext)

		if docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"note","name":"keep","body":{"v":1}}`); docResp.Code != http.StatusOK {
			t.Fatalf("create doc: %d %s", docResp.Code, docResp.Body.String())
		}

		actResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/activate", `{"clear_data":true}`)
		if actResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 extension_untrusted\ngot:\n%d %s", actResp.Code, actResp.Body.String())
		}

		docsResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+ext.ID.String(), "")
		var docs domain.DocumentListPage
		decodeResponse(t, docsResp, &docs)
		if len(docs.Items) != 1 {
			t.Fatalf("\nwanted:\ndocument preserved when activate clear_data refused\ngot:\n%d", len(docs.Items))
		}
	})
}

func TestExtensionDormantUninstall(t *testing.T) {
	t.Parallel()

	t.Run("should default DELETE /extensions/{id} to delete_data=false marking row dormant while stripping files, code, scope rules, VM, and activation and preserving documents", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/dormant","name":"Dormant Tool","version":"1.0.0","permissions":["hooks:read","scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"add_rule":{}}}`,
			"routes.lua":    `return { add_rule = function() marasi:scope():add_rule{action = "include", host = "example\\.com"} return { ok = true } end }`,
			"lib/util.lua":  `return {}`,
			"assets/app.js": `console.log("hi");`,
		})
		if addRuleResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/add_rule", `{}`); addRuleResp.Code != http.StatusOK {
			t.Fatalf("add_rule: %d %s", addRuleResp.Code, addRuleResp.Body.String())
		}

		// Verify scope rule and extension_files exist before uninstall.
		scopeBeforeResp := requestControlAPI(server, http.MethodGet, "/scope", "")
		if scopeBeforeResp.Code != http.StatusOK || !bytes.Contains(scopeBeforeResp.Body.Bytes(), []byte(ext.ID.String())) {
			t.Fatalf("\nwanted:\nextension scope rule before uninstall\ngot:\n%d %s", scopeBeforeResp.Code, scopeBeforeResp.Body.String())
		}
		hasFiles, err := lifecycle.proxy.ExtensionRepo.HasExtensionFiles(ext.ID)
		if err != nil || !hasFiles {
			t.Fatalf("\nwanted:\nextension_files present before uninstall\ngot:\nhasFiles=%v err=%v", hasFiles, err)
		}

		// Create a document and attachment owned by ext.
		docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext.ID.String(), `{"kind":"finding_note","name":"keep-doc","body":{"note":"important"}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("create doc: %d %s", docResp.Code, docResp.Body.String())
		}
		var doc domain.Document
		decodeResponse(t, docResp, &doc)
		if attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+ext.ID.String()+"/"+doc.ID.String()+"/attachments?filename=proof.txt",
			[]byte("proof-data"),
			map[string]string{"Content-Type": "text/plain"},
		); attResp.Code != http.StatusOK {
			t.Fatalf("create att: %d %s", attResp.Code, attResp.Body.String())
		}

		// Reject invalid delete_data query value and built-in deletion.
		if badResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+ext.ID.String()+"?delete_data=maybe", ""); badResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on invalid delete_data\ngot:\n%d %s", badResp.Code, badResp.Body.String())
		}
		if builtInResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+defaultWorkshopExtensionID.String(), ""); builtInResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 on built-in delete\ngot:\n%d %s", builtInResp.Code, builtInResp.Body.String())
		}

		// Subscribe to SSE before uninstalling.
		reader := connectServiceEvents(t, server)

		// Default DELETE /extensions/{id} (delete_data=false).
		delResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+ext.ID.String(), "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("DELETE /extensions/{id}: %d %s", delResp.Code, delResp.Body.String())
		}
		var removed extLifecycleDetailDTO
		decodeResponse(t, delResp, &removed)
		if removed.ID != ext.ID || removed.State != domain.ExtensionStateRemoved || removed.Status != domain.ExtensionStatusRemoved || removed.Enabled || removed.Digest != "" || removed.ExtensionToken != "" {
			t.Fatalf("\nwanted:\ndormant removed summary\ngot:\n%+v", removed)
		}

		// Deleting owned scope rules emits scope.updated, followed by extension.removed.
		ev1 := nextHTTPServiceEvent(t, reader)
		ev2 := nextHTTPServiceEvent(t, reader)
		if ev1.name != "scope.updated" || ev2.name != "extension.removed" {
			t.Fatalf("\nwanted:\nscope.updated then extension.removed events\ngot:\n%s then %s", ev1.name, ev2.name)
		}

		// VM torn down and removed from loaded runtimes.
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt != nil {
			t.Fatal("\nwanted:\nremoved runtime unloaded from proxy")
		}

		// extension_files deleted, code/manifest/index cleared.
		hasFiles, err = lifecycle.proxy.ExtensionRepo.HasExtensionFiles(ext.ID)
		if err != nil || hasFiles {
			t.Fatalf("\nwanted:\n0 extension_files after dormant uninstall\ngot:\nhasFiles=%v err=%v", hasFiles, err)
		}
		stored, err := lifecycle.proxy.ExtensionRepo.GetExtensionByUUID(ext.ID)
		if err != nil {
			t.Fatalf("reading dormant row: %v", err)
		}
		if stored.State != domain.ExtensionStateRemoved || stored.Enabled || stored.LuaContent != "" ||
			stored.ManifestJSON != nil || stored.IndexJSON != nil || stored.HooksLua != nil || stored.RoutesLua != nil {
			t.Fatalf("\nwanted:\ndormant row with cleared code/manifest/index\ngot:\n%+v", stored)
		}

		// Extension-owned scope rules removed.
		scopeAfterResp := requestControlAPI(server, http.MethodGet, "/scope", "")
		if scopeAfterResp.Code != http.StatusOK || bytes.Contains(scopeAfterResp.Body.Bytes(), []byte(ext.ID.String())) {
			t.Fatalf("\nwanted:\nextension-owned scope rules deleted\ngot:\n%d %s", scopeAfterResp.Code, scopeAfterResp.Body.String())
		}

		// Local activation revoked in marasi.db.
		projectID, err := lifecycle.proxy.ProjectRepo.GetProjectID()
		if err != nil {
			t.Fatal(err)
		}
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetProjectActivation(context.Background(), current, projectID.String(), ext.ID.String()); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nlocal activation revoked (ErrNotFound)\ngot:\n%v", err)
		}

		// Owned documents & attachments remain intact and visible!
		docsResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+ext.ID.String(), "")
		var docs domain.DocumentListPage
		decodeResponse(t, docsResp, &docs)
		if len(docs.Items) != 1 || docs.Items[0].Name != "keep-doc" || docs.Items[0].AttachmentCount != 1 {
			t.Fatalf("\nwanted:\npreserved document with 1 attachment\ngot:\n%+v", docs.Items)
		}

		// GET /extensions and GET /extensions/{id} show dormant row cleanly (even after reopen!).
		other := canonicalProjectPath(t, filepath.Join(configDir, "other-dormant.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String(), "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("GET dormant /extensions/{id}: %d %s", getResp.Code, getResp.Body.String())
		}
		var detail extLifecycleDetailDTO
		decodeResponse(t, getResp, &detail)
		if detail.State != domain.ExtensionStateRemoved || detail.Status != domain.ExtensionStatusRemoved || detail.Manifest != nil || detail.Index != nil || detail.LibraryUpdateAvailable {
			t.Fatalf("\nwanted:\nclean dormant detail after reopen\ngot:\n%+v", detail)
		}
		listResp := requestControlAPI(server, http.MethodGet, "/extensions", "")
		if listResp.Code != http.StatusOK || !bytes.Contains(listResp.Body.Bytes(), []byte(ext.ID.String())) {
			t.Fatalf("\nwanted:\ndormant row present in GET /extensions\ngot:\n%d %s", listResp.Code, listResp.Body.String())
		}

		// Repeating delete_data=false on an already-dormant row returns 409 extension_removed.
		repeatResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+ext.ID.String()+"?delete_data=false", "")
		if repeatResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 on repeat dormant delete\ngot:\n%d %s", repeatResp.Code, repeatResp.Body.String())
		}
	})
}

func TestExtensionFreshReinstallAndReattachFrom(t *testing.T) {
	t.Parallel()

	t.Run("should allow fresh reinstall alongside dormant row and explicit reattach_from into untrusted state for review", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/reattach","name":"Reattach Tool","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"lib/a.lua":     `return 1`,
		})
		if libResp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", pkgZip, map[string]string{"Content-Type": "application/zip"}); libResp.Code != http.StatusOK {
			t.Fatalf("library install: %d %s", libResp.Code, libResp.Body.String())
		}

		// Install #1 from library and approve it so its digest is already trusted.
		inst1Resp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach"}`)
		if inst1Resp.Code != http.StatusOK {
			t.Fatalf("install #1: %d %s", inst1Resp.Code, inst1Resp.Body.String())
		}
		var ext1 extLifecycleDetailDTO
		decodeResponse(t, inst1Resp, &ext1)
		if appResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext1.ID.String()+"/approve", `{}`); appResp.Code != http.StatusOK {
			t.Fatalf("approve #1: %d %s", appResp.Code, appResp.Body.String())
		}

		// Create a preserved Document on installation #1.
		if docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+ext1.ID.String(), `{"kind":"history","name":"saved-work","body":{"items":[1,2,3]}}`); docResp.Code != http.StatusOK {
			t.Fatalf("create doc #1: %d %s", docResp.Code, docResp.Body.String())
		}

		// Dormant uninstall #1 (default delete_data=false).
		if delResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+ext1.ID.String(), ""); delResp.Code != http.StatusOK {
			t.Fatalf("dormant delete #1: %d %s", delResp.Code, delResp.Body.String())
		}

		// 1. Fresh reinstall alongside dormant #1 must succeed with a brand-new UUID and zero collision!
		freshResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach"}`)
		if freshResp.Code != http.StatusOK {
			t.Fatalf("fresh reinstall alongside dormant row: %d %s", freshResp.Code, freshResp.Body.String())
		}
		var fresh extLifecycleDetailDTO
		decodeResponse(t, freshResp, &fresh)
		if fresh.ID == ext1.ID || fresh.Status != domain.ExtensionStatusEnabled || fresh.State != domain.ExtensionStateInstalled {
			t.Fatalf("\nwanted:\nbrand-new enabled UUID != %s\ngot:\n%+v", ext1.ID, fresh)
		}

		// Attempting reattach_from while fresh active installation already exists must fail 409 extension_already_installed.
		conflictReattach := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach","reattach_from":"`+ext1.ID.String()+`"}`)
		if conflictReattach.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 when active installation already exists\ngot:\n%d %s", conflictReattach.Code, conflictReattach.Body.String())
		}

		// Attempting reattach_from targeting an active (non-dormant) row must fail 409.
		nonDormantReattach := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach","reattach_from":"`+fresh.ID.String()+`"}`)
		if nonDormantReattach.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 when reattach_from targets active row\ngot:\n%d %s", nonDormantReattach.Code, nonDormantReattach.Body.String())
		}

		// Attempting reattach_from with a different package_id must fail 409.
		otherZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/other-pkg","name":"Other","version":"1.0.0"}`,
		})
		mismatchResp := requestControlAPIBytes(server, http.MethodPost, "/extensions?reattach_from="+ext1.ID.String(), otherZip, map[string]string{"Content-Type": "application/zip"})
		if mismatchResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 on package_id mismatch for reattach_from\ngot:\n%d %s", mismatchResp.Code, mismatchResp.Body.String())
		}

		// Dormant uninstall fresh installation so we can reattach ext1 cleanly.
		if delFresh := requestControlAPI(server, http.MethodDelete, "/extensions/"+fresh.ID.String(), ""); delFresh.Code != http.StatusOK {
			t.Fatalf("dormant delete fresh: %d %s", delFresh.Code, delFresh.Body.String())
		}

		// Bad/missing reattach_from UUIDs.
		if badUUID := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach","reattach_from":"not-a-uuid"}`); badUUID.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on malformed reattach_from\ngot:\n%d %s", badUUID.Code, badUUID.Body.String())
		}
		if missingUUID := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach","reattach_from":"`+uuid.Must(uuid.NewV7()).String()+`"}`); missingUUID.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 on missing reattach_from\ngot:\n%d %s", missingUUID.Code, missingUUID.Body.String())
		}

		// 2. Reattach from dormant ext1 via JSON: MUST reuse ext1.ID, preserve documents,
		//    and transition to untrusted (unactivated_project) with ZERO VM and imported_data summary!
		reattachResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reattach","reattach_from":"`+ext1.ID.String()+`"}`)
		if reattachResp.Code != http.StatusOK {
			t.Fatalf("reattach_from: %d %s", reattachResp.Code, reattachResp.Body.String())
		}
		var reattached extLifecycleDetailDTO
		decodeResponse(t, reattachResp, &reattached)
		if reattached.ID != ext1.ID || reattached.State != domain.ExtensionStateInstalled {
			t.Fatalf("\nwanted:\nreused UUID %s state=installed\ngot:\n%+v", ext1.ID, reattached)
		}
		if reattached.Status != domain.ExtensionStatusUntrusted || reattached.TrustReason != domain.TrustReasonUnactivatedProject || reattached.ExtensionToken != "" {
			t.Fatalf("\nwanted:\nuntrusted (unactivated_project) for explicit review after reattach_from\ngot:\n%+v", reattached)
		}
		if reattached.ImportedData == nil || reattached.ImportedData.DocumentCount != 1 {
			t.Fatalf("\nwanted:\nimported_data with document_count=1 after reattach_from\ngot:\n%+v", reattached.ImportedData)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext1.ID); rt == nil || rt.HasVM() {
			t.Fatalf("\nwanted:\nzero VM after reattach_from before activation\ngot:\nrt=%v hasVM=%v", rt != nil, rt != nil && rt.HasVM())
		}

		// Activate reattached installation -> enables with preserved document intact!
		actResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext1.ID.String()+"/activate", `{}`)
		if actResp.Code != http.StatusOK {
			t.Fatalf("activate reattached: %d %s", actResp.Code, actResp.Body.String())
		}
		var activated extLifecycleDetailDTO
		decodeResponse(t, actResp, &activated)
		if activated.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled after activating reattached installation\ngot:\n%+v", activated)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext1.ID); rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nlive VM after activating reattached installation")
		}
		docsResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+ext1.ID.String(), "")
		var docs domain.DocumentListPage
		decodeResponse(t, docsResp, &docs)
		if len(docs.Items) != 1 || docs.Items[0].Name != "saved-work" {
			t.Fatalf("\nwanted:\npreserved document saved-work after reattach\ngot:\n%+v", docs.Items)
		}

		// 3. Also verify ?reattach_from query parameter works on direct archive upload.
		if delAgain := requestControlAPI(server, http.MethodDelete, "/extensions/"+ext1.ID.String(), ""); delAgain.Code != http.StatusOK {
			t.Fatalf("dormant delete before upload reattach: %d %s", delAgain.Code, delAgain.Body.String())
		}
		uploadReattach := requestControlAPIBytes(server, http.MethodPost, "/extensions?reattach_from="+ext1.ID.String(), pkgZip, map[string]string{"Content-Type": "application/zip"})
		if uploadReattach.Code != http.StatusOK {
			t.Fatalf("archive upload reattach_from: %d %s", uploadReattach.Code, uploadReattach.Body.String())
		}
		var reattachedUpload extLifecycleDetailDTO
		decodeResponse(t, uploadReattach, &reattachedUpload)
		if reattachedUpload.ID != ext1.ID || reattachedUpload.Status != domain.ExtensionStatusUntrusted || reattachedUpload.TrustReason != domain.TrustReasonUnactivatedProject {
			t.Fatalf("\nwanted:\nreattached via upload in untrusted (unactivated_project)\ngot:\n%+v", reattachedUpload)
		}
	})
}

func TestExtensionFullPurgeDeleteData(t *testing.T) {
	t.Parallel()

	t.Run("should purge active and dormant rows with delete_data=true deleting files, proxy logs, scope rules, activation, documents, and attachments", func(t *testing.T) {
		server, lifecycle, _, current := newProjectOpenServer(t)

		// Sibling extension whose data must stay untouched.
		sibling := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/sibling","name":"Sibling","version":"1.0.0"}`,
		})
		if resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+sibling.ID.String(), `{"kind":"note","name":"stay","body":{"keep":true}}`); resp.Code != http.StatusOK {
			t.Fatalf("create sibling doc: %d %s", resp.Code, resp.Body.String())
		}

		// 1. Active row purge.
		active := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/purge-active","name":"Purge Active","version":"1.0.0","permissions":["hooks:read","scope:write"]}`,
			"index.json":    `{"hooks":["startup"],"routes":{}}`,
			"hooks.lua": `function startup()
				marasi:scope():add_rule{action = "include", host = "purge\\.example\\.com"}
				marasi:log("active-extension-log", "INFO")
			end`,
			"assets/ui.js": `console.log("purge");`,
		})
		docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+active.ID.String(), `{"kind":"cache","name":"c1","body":{"k":"v"}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("create active doc: %d %s", docResp.Code, docResp.Body.String())
		}
		var activeDoc domain.Document
		decodeResponse(t, docResp, &activeDoc)
		if attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+active.ID.String()+"/"+activeDoc.ID.String()+"/attachments?filename=raw.bin",
			[]byte("attachment-payload"),
			map[string]string{"Content-Type": "application/octet-stream"},
		); attResp.Code != http.StatusOK {
			t.Fatalf("create active attachment: %d %s", attResp.Code, attResp.Body.String())
		}

		// Verify proxy log exists for active before purge.
		logsBefore, err := lifecycle.proxy.LogRepo.GetLogs()
		if err != nil {
			t.Fatal(err)
		}
		var sawActiveLog bool
		for _, l := range logsBefore {
			if l.ExtensionID != nil && *l.ExtensionID == active.ID {
				sawActiveLog = true
			}
		}
		if !sawActiveLog {
			t.Fatal("expected proxy log for active extension before purge")
		}

		// Purge active row with ?delete_data=true.
		purgeActiveResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+active.ID.String()+"?delete_data=true", "")
		if purgeActiveResp.Code != http.StatusOK {
			t.Fatalf("DELETE active ?delete_data=true: %d %s", purgeActiveResp.Code, purgeActiveResp.Body.String())
		}

		// Row gone from GET /extensions/{id} and GET /extensions.
		if getGone := requestControlAPI(server, http.MethodGet, "/extensions/"+active.ID.String(), ""); getGone.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 after purge of active row\ngot:\n%d %s", getGone.Code, getGone.Body.String())
		}
		if listResp := requestControlAPI(server, http.MethodGet, "/extensions", ""); bytes.Contains(listResp.Body.Bytes(), []byte(active.ID.String())) {
			t.Fatalf("\nwanted:\npurged active id absent from GET /extensions\ngot:\n%s", listResp.Body.String())
		}
		if rt := findExtensionRuntime(lifecycle.proxy, active.ID); rt != nil {
			t.Fatal("\nwanted:\nruntime unloaded on purge")
		}
		// Scope rules gone.
		if scopeResp := requestControlAPI(server, http.MethodGet, "/scope", ""); bytes.Contains(scopeResp.Body.Bytes(), []byte(active.ID.String())) {
			t.Fatalf("\nwanted:\nscope rules removed on purge\ngot:\n%s", scopeResp.Body.String())
		}
		// Proxy logs cascaded away.
		logsAfter, err := lifecycle.proxy.LogRepo.GetLogs()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range logsAfter {
			if l.ExtensionID != nil && *l.ExtensionID == active.ID {
				t.Fatalf("\nwanted:\nproxy logs deleted on purge\ngot:\n%+v", l)
			}
		}
		// Local activation gone.
		projectID, err := lifecycle.proxy.ProjectRepo.GetProjectID()
		if err != nil {
			t.Fatal(err)
		}
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetProjectActivation(context.Background(), current, projectID.String(), active.ID.String()); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nlocal activation deleted on purge\ngot:\n%v", err)
		}
		// Documents and attachments gone.
		docsAfterResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+active.ID.String(), "")
		var docsAfter domain.DocumentListPage
		decodeResponse(t, docsAfterResp, &docsAfter)
		if len(docsAfter.Items) != 0 {
			t.Fatalf("\nwanted:\n0 documents after purge\ngot:\n%d", len(docsAfter.Items))
		}
		hasFiles, err := lifecycle.proxy.ExtensionRepo.HasExtensionFiles(active.ID)
		if err != nil || hasFiles {
			t.Fatalf("\nwanted:\n0 extension_files after purge\ngot:\nhasFiles=%v err=%v", hasFiles, err)
		}

		// 2. Dormant row purge.
		dormant := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/purge-dormant","name":"Purge Dormant","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["startup"],"routes":{}}`,
			"hooks.lua":     `function startup() marasi:log("dormant-extension-log", "INFO") end`,
		})
		dDocResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+dormant.ID.String(), `{"kind":"note","name":"d1","body":{"v":1}}`)
		if dDocResp.Code != http.StatusOK {
			t.Fatalf("create dormant doc: %d %s", dDocResp.Code, dDocResp.Body.String())
		}
		var dDoc domain.Document
		decodeResponse(t, dDocResp, &dDoc)
		if dAttResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/extension/"+dormant.ID.String()+"/"+dDoc.ID.String()+"/attachments?filename=d.bin",
			[]byte("dormant-att"),
			map[string]string{"Content-Type": "application/octet-stream"},
		); dAttResp.Code != http.StatusOK {
			t.Fatalf("create dormant att: %d %s", dAttResp.Code, dAttResp.Body.String())
		}

		// First uninstall dormant (delete_data=false).
		if delResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+dormant.ID.String(), ""); delResp.Code != http.StatusOK {
			t.Fatalf("dormant uninstall: %d %s", delResp.Code, delResp.Body.String())
		}
		// Now purge the dormant row with ?delete_data=true.
		purgeDormantResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+dormant.ID.String()+"?delete_data=true", "")
		if purgeDormantResp.Code != http.StatusOK {
			t.Fatalf("DELETE dormant ?delete_data=true: %d %s", purgeDormantResp.Code, purgeDormantResp.Body.String())
		}
		if getDormantGone := requestControlAPI(server, http.MethodGet, "/extensions/"+dormant.ID.String(), ""); getDormantGone.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 after purging dormant row\ngot:\n%d %s", getDormantGone.Code, getDormantGone.Body.String())
		}
		dDocsAfterResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+dormant.ID.String(), "")
		var dDocsAfter domain.DocumentListPage
		decodeResponse(t, dDocsAfterResp, &dDocsAfter)
		if len(dDocsAfter.Items) != 0 {
			t.Fatalf("\nwanted:\n0 documents after purging dormant row\ngot:\n%d", len(dDocsAfter.Items))
		}
		logsFinal, err := lifecycle.proxy.LogRepo.GetLogs()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range logsFinal {
			if l.ExtensionID != nil && *l.ExtensionID == dormant.ID {
				t.Fatalf("\nwanted:\ndormant proxy logs deleted on purge\ngot:\n%+v", l)
			}
		}

		// Verify sibling extension & its document remain completely intact.
		sibDocsResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+sibling.ID.String(), "")
		var sibDocs domain.DocumentListPage
		decodeResponse(t, sibDocsResp, &sibDocs)
		if len(sibDocs.Items) != 1 || sibDocs.Items[0].Name != "stay" {
			t.Fatalf("\nwanted:\nsibling document preserved\ngot:\n%+v", sibDocs.Items)
		}
	})
}
