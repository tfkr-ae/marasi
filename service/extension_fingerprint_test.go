package service

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestExtensionDataFingerprintUpgradeAndTamperSync(t *testing.T) {
	t.Parallel()

	t.Run("should seamlessly upgrade a legacy v1 data_fingerprint in marasi.db to v2 on project open without false imported_data_changed", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/v1-upgrade","name":"V1 Upgrade","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})

		docResp := requestControlAPI(server, http.MethodPost, "/documents/rig/"+ext.ID.String(), `{"kind":"state","name":"cfg","body":{"mode":"legacy"}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("creating doc: %d %s", docResp.Code, docResp.Body.String())
		}
		var doc domain.Document
		decodeResponse(t, docResp, &doc)

		attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/rig/"+ext.ID.String()+"/"+doc.ID.String()+"/attachments?filename=blob.bin",
			[]byte("legacy-attachment-bytes"),
			map[string]string{"Content-Type": "application/octet-stream"},
		)
		if attResp.Code != http.StatusOK {
			t.Fatalf("creating att: %d %s", attResp.Code, attResp.Body.String())
		}

		ctx := context.Background()
		v2FP, v1FP, stale, err := lifecycle.verifyExtensionDataFingerprint(ctx, lifecycle.openProject().resources.Repository, ext.ID)
		if err != nil || stale || v1FP == v2FP {
			t.Fatalf("unexpected verify result: v2=%s v1=%s stale=%v err=%v", v2FP, v1FP, stale, err)
		}

		// Simulate a pre-upgrade marasi.db storing the legacy v1 data_fingerprint.
		projectID, err := lifecycle.proxy.ProjectRepo.GetProjectID()
		if err != nil {
			t.Fatalf("getting project id: %v", err)
		}
		store, err := lifecycle.LocalStore(ctx)
		if err != nil {
			t.Fatalf("opening local store: %v", err)
		}
		if err := store.UpdateProjectActivationFingerprint(ctx, current, projectID.String(), ext.ID.String(), ext.Digest, v1FP); err != nil {
			t.Fatalf("writing legacy v1 fingerprint: %v", err)
		}

		// Reopen project: must stay enabled with a live VM and upgrade marasi.db to v2.
		if err := lifecycle.Open(ctx, other); err != nil {
			t.Fatalf("switching away: %v", err)
		}
		if err := lifecycle.Open(ctx, current); err != nil {
			t.Fatalf("reopening with legacy v1 fingerprint: %v", err)
		}
		rt := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if rt == nil || !rt.HasVM() {
			t.Fatalf("\nwanted:\nlive VM after reopening legacy v1 fingerprint\ngot:\nrt=%v hasVM=%v", rt != nil, rt != nil && rt.HasVM())
		}
		getResp := requestControlAPI(server, http.MethodGet, "/rigs/"+ext.ID.String(), "")
		var detail extLifecycleDetailDTO
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusEnabled || detail.TrustReason != "" {
			t.Fatalf("\nwanted:\nstatus=enabled after v1 upgrade\ngot:\n%+v", detail)
		}

		act, err := store.GetProjectActivation(ctx, current, projectID.String(), ext.ID.String())
		if err != nil {
			t.Fatalf("reading upgraded activation: %v", err)
		}
		if act.DataFingerprint != v2FP {
			t.Fatalf("\nwanted:\nupgraded data_fingerprint=%s\ngot:\n%s", v2FP, act.DataFingerprint)
		}

		// A subsequent local document write and reopen stays enabled.
		updResp := requestControlAPI(server, http.MethodPut, "/documents/rig/"+ext.ID.String()+"/"+doc.ID.String(), `{"body":{"mode":"upgraded"}}`)
		if updResp.Code != http.StatusOK {
			t.Fatalf("updating doc after upgrade: %d %s", updResp.Code, updResp.Body.String())
		}
		if err := lifecycle.Open(ctx, other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(ctx, current); err != nil {
			t.Fatal(err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nlive VM after update and reopen following v1 upgrade")
		}
	})

	t.Run("should repair stale cached hashes on approval after out-of-band tamper so subsequent local writes stay valid on reopen", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))
		ctx := context.Background()

		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/tamper-approve","name":"Tamper Approve","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"bump":{}}}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"routes.lua":    `return { bump = function() marasi:documents():create("note", { name = "lua-after-approve", body = { ok = true } }) return { ok = true } end }`,
		})

		docResp := requestControlAPI(server, http.MethodPost, "/documents/rig/"+ext.ID.String(), `{"kind":"cfg","name":"target","body":{"v":1}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("creating doc: %d %s", docResp.Code, docResp.Body.String())
		}
		var doc domain.Document
		decodeResponse(t, docResp, &doc)

		attResp := requestControlAPIBytes(server, http.MethodPost,
			"/documents/rig/"+ext.ID.String()+"/"+doc.ID.String()+"/attachments?filename=cert.pem",
			[]byte("SAFE-CERT"),
			map[string]string{"Content-Type": "application/octet-stream"},
		)
		if attResp.Code != http.StatusOK {
			t.Fatalf("creating att: %d %s", attResp.Code, attResp.Body.String())
		}
		var att domain.DocumentAttachmentMetadata
		decodeResponse(t, attResp, &att)

		// Tamper with BOTH body and attachment data out-of-band while leaving body_sha256 and data_sha256 stale.
		if err := lifecycle.Open(ctx, other); err != nil {
			t.Fatal(err)
		}
		rawDB := openRawProjectSQLite(t, current)
		if _, err := rawDB.Exec(`UPDATE documents SET body = '{"v":99}' WHERE id = ?`, doc.ID.String()); err != nil {
			t.Fatalf("tampering body: %v", err)
		}
		if _, err := rawDB.Exec(`UPDATE document_attachments SET data = ? WHERE id = ?`, []byte("NEW-CERT"), att.ID.String()); err != nil {
			t.Fatalf("tampering attachment: %v", err)
		}
		_ = rawDB.Close()

		// Reopen: MUST quarantine as imported_data_changed despite stale cached hashes.
		if err := lifecycle.Open(ctx, current); err != nil {
			t.Fatal(err)
		}
		getResp := requestControlAPI(server, http.MethodGet, "/rigs/"+ext.ID.String(), "")
		var detail extLifecycleDetailDTO
		decodeResponse(t, getResp, &detail)
		if detail.Status != domain.ExtensionStatusUntrusted || detail.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nimported_data_changed\ngot:\n%+v", detail)
		}

		// User explicitly approves -> repairs stale cached hashes and seals v2 fingerprint.
		requireStatus(t, approveInstalledExtension(server, ext.ID.String()), http.StatusOK)

		// Subsequent Lua write uses fast indexed path; reopen must stay enabled!
		callResp := requestControlAPI(server, http.MethodPost, "/rigs/"+ext.ID.String()+"/fn/bump", `{}`)
		if callResp.Code != http.StatusOK {
			t.Fatalf("Lua bump after approve: %d %s", callResp.Code, callResp.Body.String())
		}
		if err := lifecycle.Open(ctx, other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(ctx, current); err != nil {
			t.Fatal(err)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, ext.ID); rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nlive VM after approve + Lua write + reopen")
		}
		getAfter := requestControlAPI(server, http.MethodGet, "/rigs/"+ext.ID.String(), "")
		var afterDetail extLifecycleDetailDTO
		decodeResponse(t, getAfter, &afterDetail)
		if afterDetail.Status != domain.ExtensionStatusEnabled || afterDetail.TrustReason != "" {
			t.Fatalf("\nwanted:\nstatus=enabled after approve + Lua write + reopen\ngot:\n%+v", afterDetail)
		}
	})
}
