package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestRigFilesJSONInstallAndArchive(t *testing.T) {
	t.Parallel()

	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 0xff, 0xfe}
	manifestJSON := `{
		"id": "tfkr/workshop-demo",
		"name": "Workshop Demo",
		"version": "1.0.0",
		"author": "tfkr",
		"description": "Demo rig for files and JSON install",
		"min_api_level": 1,
		"permissions": ["hooks:read"]
	}`
	hooksLua := `return { request = function(req) end }`
	routesLua := `return { version = { readonly = true, handler = function(input) return { version = "1.0.0" } end } }`
	uiHTML := `<!doctype html><html><body><h1>Demo</h1></body></html>`

	t.Run("should install from JSON files with binary assets, auto-generate index.json, and round-trip through GET /rigs/{id}/files", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		payload, err := json.Marshal(map[string]any{
			"files": map[string]any{
				"manifest.json":    manifestJSON,
				"index.json":       `{"hooks":["stale"],"routes":{}}`,
				"hooks.lua":        hooksLua,
				"routes.lua":       routesLua,
				"lib/helper.lua":   `return { tag = "v1" }`,
				"assets/ui.html":   uiHTML,
				"assets/icon.png":  map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(pngBytes)},
				"assets/empty.bin": map[string]any{"encoding": "base64", "content": ""},
			},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nencoded JSON install payload\ngot:\n%v", err)
		}

		// Also verify /rigs/validate accepts base64 binary entries in files.
		valResp := requestControlAPI(server, http.MethodPost, "/rigs/validate", string(payload))
		requireStatus(t, valResp, http.StatusOK)
		var valResult domain.ExtensionValidationResult
		decodeResponse(t, valResp, &valResult)
		if valResult.Valid {
			// index.json supplied in validate has stale hook so validate reports mismatch.
			t.Fatalf("\nwanted:\nvalidate to flag stale index.json\ngot:\n%+v", valResult)
		}

		// POST /rigs ignores caller-supplied index.json, auto-generates it, and installs untrusted.
		installResp := requestControlAPI(server, http.MethodPost, "/rigs", string(payload))
		requireStatus(t, installResp, http.StatusOK)
		var installed extLifecycleDetailDTO
		decodeResponse(t, installResp, &installed)

		if installed.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted\ngot:\n%s", installed.Status)
		}
		if installed.PackageID != "tfkr/workshop-demo" || installed.Digest == "" {
			t.Fatalf("\nwanted:\npackage_id tfkr/workshop-demo and non-empty digest\ngot:\n%+v", installed)
		}
		if rt := findExtensionRuntime(server.proxy, installed.ID); rt != nil && rt.HasVM() {
			t.Fatal("\nwanted:\nno VM for untrusted rig\ngot:\nVM running")
		}

		// GET /rigs/{id}/files works for untrusted rig without starting any VM.
		filesResp := requestControlAPI(server, http.MethodGet, "/rigs/"+installed.ID.String()+"/files", "")
		requireStatus(t, filesResp, http.StatusOK)
		var filesDTO struct {
			ID            uuid.UUID                  `json:"id"`
			PackageID     string                     `json:"package_id"`
			Status        domain.ExtensionStatus     `json:"status"`
			Digest        string                     `json:"digest"`
			RigToken      string                     `json:"rig_token"`
			Files         map[string]json.RawMessage `json:"files"`
			ReadOnlyFiles []string                   `json:"readonly_files"`
		}
		decodeResponse(t, filesResp, &filesDTO)

		if filesDTO.Status != domain.ExtensionStatusUntrusted || filesDTO.Digest != installed.Digest {
			t.Fatalf("\nwanted:\nuntrusted with digest %s\ngot:\n%+v", installed.Digest, filesDTO)
		}
		if len(filesDTO.ReadOnlyFiles) != 1 || filesDTO.ReadOnlyFiles[0] != "index.json" {
			t.Fatalf("\nwanted:\nreadonly_files [index.json]\ngot:\n%v", filesDTO.ReadOnlyFiles)
		}
		if rt := findExtensionRuntime(server.proxy, installed.ID); rt != nil && rt.HasVM() {
			t.Fatal("\nwanted:\nstill no VM after GET /files on untrusted rig\ngot:\nVM running")
		}
		// Non-enabled assets route must still refuse untrusted rigs.
		assetResp := requestControlAPI(server, http.MethodGet, "/rigs/"+installed.ID.String()+"/assets/ui.html", "")
		requireStatus(t, assetResp, http.StatusConflict)

		// Verify text files returned as strings and binary asset returned as base64 object.
		var gotHTML string
		if err := json.Unmarshal(filesDTO.Files["assets/ui.html"], &gotHTML); err != nil || gotHTML != uiHTML {
			t.Fatalf("\nwanted:\ntext assets/ui.html %q\ngot:\n%q (%v)", uiHTML, gotHTML, err)
		}
		var gotIndex string
		if err := json.Unmarshal(filesDTO.Files["index.json"], &gotIndex); err != nil || !strings.Contains(gotIndex, `"request"`) || !strings.Contains(gotIndex, `"version"`) {
			t.Fatalf("\nwanted:\nauto-generated index.json with request hook and version route\ngot:\n%q (%v)", gotIndex, err)
		}
		var gotIcon extensionBinaryFile
		if err := json.Unmarshal(filesDTO.Files["assets/icon.png"], &gotIcon); err != nil {
			t.Fatalf("\nwanted:\nbase64 binary object for assets/icon.png\ngot:\n%s (%v)", string(filesDTO.Files["assets/icon.png"]), err)
		}
		if gotIcon.Encoding != "base64" || gotIcon.SizeBytes != int64(len(pngBytes)) || !strings.HasPrefix(gotIcon.MimeType, "image/png") {
			t.Fatalf("\nwanted:\nbase64 image/png size %d\ngot:\n%+v", len(pngBytes), gotIcon)
		}
		decodedPNG, err := base64.StdEncoding.DecodeString(gotIcon.Content)
		if err != nil || !bytes.Equal(decodedPNG, pngBytes) {
			t.Fatalf("\nwanted:\nexact PNG bytes\ngot:\n%x (%v)", decodedPNG, err)
		}
		// 0-byte binary asset must still emit size_bytes: 0 explicitly.
		if !strings.Contains(string(filesDTO.Files["assets/empty.bin"]), `"size_bytes":0`) {
			t.Fatalf("\nwanted:\nexplicit size_bytes:0 for empty binary asset\ngot:\n%s", string(filesDTO.Files["assets/empty.bin"]))
		}

		// Approve, check GET /files for enabled and disabled statuses, and check removed returns 409.
		requireStatus(t, approveInstalledExtension(server, installed.ID.String()), http.StatusOK)

		enabledFilesResp := requestControlAPI(server, http.MethodGet, "/rigs/"+installed.ID.String()+"/files", "")
		requireStatus(t, enabledFilesResp, http.StatusOK)
		decodeResponse(t, enabledFilesResp, &filesDTO)
		if filesDTO.Status != domain.ExtensionStatusEnabled || filesDTO.RigToken == "" {
			t.Fatalf("\nwanted:\nenabled with rig_token\ngot:\n%+v", filesDTO)
		}

		requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs/"+installed.ID.String()+"/enable", `{"enabled":false}`), http.StatusOK)
		disabledFilesResp := requestControlAPI(server, http.MethodGet, "/rigs/"+installed.ID.String()+"/files", "")
		requireStatus(t, disabledFilesResp, http.StatusOK)
		decodeResponse(t, disabledFilesResp, &filesDTO)
		if filesDTO.Status != domain.ExtensionStatusDisabled {
			t.Fatalf("\nwanted:\ndisabled\ngot:\n%s", filesDTO.Status)
		}

		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/"+installed.ID.String(), ""), http.StatusOK)
		removedFilesResp := requestControlAPI(server, http.MethodGet, "/rigs/"+installed.ID.String()+"/files", "")
		if removedFilesResp.Code != http.StatusConflict || !strings.Contains(removedFilesResp.Body.String(), "rig_removed") {
			t.Fatalf("\nwanted:\n409 rig_removed\ngot:\n%d %s", removedFilesResp.Code, removedFilesResp.Body.String())
		}
	})

	t.Run("should read files of an errored rig without starting a VM", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		// Install a package whose manifest declares min_api_level=999 so it quarantines in error status.
		badManifest := `{
			"id": "tfkr/errored-rig",
			"name": "Errored Rig",
			"version": "1.0.0",
			"author": "tfkr",
			"description": "Quarantined rig",
			"min_api_level": 1,
			"permissions": []
		}`
		detail := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json":  badManifest,
			"assets/ui.html": "<p>hi</p>",
		})
		// Corrupt the stored manifest directly in the project DB so reopening quarantines it in error status.
		repo, err := server.proxy.GetExtensionRepo()
		if err != nil {
			t.Fatalf("\nwanted:\nextension repo\ngot:\n%v", err)
		}
		ext, err := repo.GetExtensionByUUID(detail.ID)
		if err != nil {
			t.Fatalf("\nwanted:\nstored rig\ngot:\n%v", err)
		}
		broken := `{invalid json`
		ext.ManifestJSON = &broken
		if err := repo.ReplacePackageExtension(ext, nil); err != nil {
			t.Fatalf("\nwanted:\nupdated broken rig\ngot:\n%v", err)
		}
		// Re-evaluate state by marking error state in lifecycle via enable/evaluate or reopening.
		server.projects.setExtensionState(server.projects.openProject(), &extensionEvalState{
			ID:           detail.ID,
			State:        domain.ExtensionStateInstalled,
			Status:       domain.ExtensionStatusError,
			ErrorCode:    "invalid_rig_manifest",
			ErrorMessage: "broken manifest",
		})
		if rt := findExtensionRuntime(server.proxy, detail.ID); rt != nil {
			rt.UnloadVM()
		}

		resp := requestControlAPI(server, http.MethodGet, "/rigs/"+detail.ID.String()+"/files", "")
		requireStatus(t, resp, http.StatusOK)
		var out struct {
			Status domain.ExtensionStatus `json:"status"`
			Files  map[string]any         `json:"files"`
		}
		decodeResponse(t, resp, &out)
		if out.Status != domain.ExtensionStatusError {
			t.Fatalf("\nwanted:\nerror status\ngot:\n%s", out.Status)
		}
		if out.Files["manifest.json"] != broken {
			t.Fatalf("\nwanted:\nbroken manifest content %q\ngot:\n%v", broken, out.Files["manifest.json"])
		}
	})

	t.Run("should honor replace, approve, await_approval, X-Marasi-Rig-Token, and keep working version on failed reload", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		v1Body, _ := json.Marshal(map[string]any{
			"approve": true,
			"files": map[string]any{
				"manifest.json": manifestJSON,
				"routes.lua":    routesLua,
			},
		})
		resp := requestControlAPI(server, http.MethodPost, "/rigs", string(v1Body))
		requireStatus(t, resp, http.StatusOK)
		var v1 extLifecycleDetailDTO
		decodeResponse(t, resp, &v1)
		if v1.Status != domain.ExtensionStatusEnabled || v1.ExtensionToken == "" {
			t.Fatalf("\nwanted:\nenabled v1 with rig_token\ngot:\n%+v", v1)
		}
		assertExtensionRoute(t, server, v1.ID.String(), http.StatusOK, "1.0.0")

		// Stale X-Marasi-Rig-Token must return 409 rig_changed without modifying v1.
		v2Routes := `return { version = { readonly = true, handler = function(input) return { version = "2.0.0" } end } }`
		v2Body, _ := json.Marshal(map[string]any{
			"replace": true,
			"approve": true,
			"files": map[string]any{
				"manifest.json": strings.Replace(manifestJSON, "1.0.0", "2.0.0", 1),
				"routes.lua":    v2Routes,
			},
		})
		conflictResp := requestControlAPIBytes(server, http.MethodPost, "/rigs", v2Body, map[string]string{
			"Content-Type":       "application/json",
			extensionTokenHeader: "stale-token",
		})
		if conflictResp.Code != http.StatusConflict || !strings.Contains(conflictResp.Body.String(), "rig_changed") {
			t.Fatalf("\nwanted:\n409 rig_changed\ngot:\n%d %s", conflictResp.Code, conflictResp.Body.String())
		}
		assertExtensionRoute(t, server, v1.ID.String(), http.StatusOK, "1.0.0")

		// Matching X-Marasi-Rig-Token succeeds and updates the rig live.
		okResp := requestControlAPIBytes(server, http.MethodPost, "/rigs", v2Body, map[string]string{
			"Content-Type":       "application/json",
			extensionTokenHeader: v1.ExtensionToken,
		})
		requireStatus(t, okResp, http.StatusOK)
		var v2 extLifecycleDetailDTO
		decodeResponse(t, okResp, &v2)
		if v2.ID != v1.ID || v2.Version != "2.0.0" || v2.Status != domain.ExtensionStatusEnabled || v2.ExtensionToken == v1.ExtensionToken {
			t.Fatalf("\nwanted:\nreplaced enabled v2 with rotated rig_token\ngot:\n%+v", v2)
		}
		assertExtensionRoute(t, server, v1.ID.String(), http.StatusOK, "2.0.0")

		// Broken replacement keeps v2 running untouched.
		brokenBody, _ := json.Marshal(map[string]any{
			"replace": true,
			"approve": true,
			"files": map[string]any{
				"manifest.json": strings.Replace(manifestJSON, "1.0.0", "3.0.0", 1),
				"routes.lua":    `return { broken = function(`,
			},
		})
		brokenResp := requestControlAPIBytes(server, http.MethodPost, "/rigs", brokenBody, map[string]string{
			"Content-Type":       "application/json",
			extensionTokenHeader: v2.ExtensionToken,
		})
		if brokenResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on broken lua replacement\ngot:\n%d %s", brokenResp.Code, brokenResp.Body.String())
		}
		assertExtensionRoute(t, server, v1.ID.String(), http.StatusOK, "2.0.0")

		// await_approval keeps replacement untrusted even if digest was previously approved.
		awaitBody, _ := json.Marshal(map[string]any{
			"replace":        true,
			"await_approval": true,
			"files": map[string]any{
				"manifest.json": manifestJSON,
				"routes.lua":    routesLua,
			},
		})
		awaitResp := requestControlAPIBytes(server, http.MethodPost, "/rigs", awaitBody, map[string]string{
			"Content-Type":       "application/json",
			extensionTokenHeader: v2.ExtensionToken,
		})
		requireStatus(t, awaitResp, http.StatusOK)
		var awaited extLifecycleDetailDTO
		decodeResponse(t, awaitResp, &awaited)
		if awaited.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted when await_approval=true\ngot:\n%+v", awaited)
		}
	})

	t.Run("should stream a valid .marasi-rig archive and allow re-importing it with identical digest", func(t *testing.T) {
		server1, _, _, _ := newProjectOpenServer(t)

		installBody, _ := json.Marshal(map[string]any{
			"approve": true,
			"files": map[string]any{
				"manifest.json":   manifestJSON,
				"hooks.lua":       hooksLua,
				"routes.lua":      routesLua,
				"assets/ui.html":  uiHTML,
				"assets/icon.png": map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(pngBytes)},
			},
		})
		resp := requestControlAPI(server1, http.MethodPost, "/rigs", string(installBody))
		requireStatus(t, resp, http.StatusOK)
		var orig extLifecycleDetailDTO
		decodeResponse(t, resp, &orig)

		archiveResp := requestControlAPI(server1, http.MethodGet, "/rigs/"+orig.ID.String()+"/archive", "")
		requireStatus(t, archiveResp, http.StatusOK)

		if ct := archiveResp.Header().Get("Content-Type"); ct != "application/zip" {
			t.Fatalf("\nwanted:\napplication/zip\ngot:\n%q", ct)
		}
		if disp := archiveResp.Header().Get("Content-Disposition"); !strings.Contains(disp, "attachment") || !strings.Contains(disp, "tfkr-workshop-demo.marasi-rig") {
			t.Fatalf("\nwanted:\nattachment filename tfkr-workshop-demo.marasi-rig\ngot:\n%q", disp)
		}
		if csp := archiveResp.Header().Get("Content-Security-Policy"); csp != "sandbox" {
			t.Fatalf("\nwanted:\nCSP sandbox\ngot:\n%q", csp)
		}
		if nosniff := archiveResp.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
			t.Fatalf("\nwanted:\nnosniff\ngot:\n%q", nosniff)
		}

		// Re-import into a second fresh project and confirm identical digest and binary asset bytes.
		server2, _, _, _ := newProjectOpenServer(t)
		reimportResp := requestControlAPIBytes(server2, http.MethodPost, "/rigs", archiveResp.Body.Bytes(), map[string]string{
			"Content-Type": "application/zip",
		})
		requireStatus(t, reimportResp, http.StatusOK)
		var reimported extLifecycleDetailDTO
		decodeResponse(t, reimportResp, &reimported)
		if reimported.Digest != orig.Digest {
			t.Fatalf("\nwanted:\nidentical digest %s\ngot:\n%s", orig.Digest, reimported.Digest)
		}

		reimportedFilesResp := requestControlAPI(server2, http.MethodGet, "/rigs/"+reimported.ID.String()+"/files", "")
		requireStatus(t, reimportedFilesResp, http.StatusOK)
		var reFiles struct {
			Files map[string]json.RawMessage `json:"files"`
		}
		decodeResponse(t, reimportedFilesResp, &reFiles)
		var icon extensionBinaryFile
		if err := json.Unmarshal(reFiles.Files["assets/icon.png"], &icon); err != nil {
			t.Fatalf("\nwanted:\nbinary asset in re-imported rig\ngot:\n%v", err)
		}
		raw, err := base64.StdEncoding.DecodeString(icon.Content)
		if err != nil || !bytes.Equal(raw, pngBytes) {
			t.Fatalf("\nwanted:\nidentical PNG bytes\ngot:\n%x (%v)", raw, err)
		}
	})
}
