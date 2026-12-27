package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
	_ "modernc.org/sqlite"
)

func TestPhase2ReviewRegressions(t *testing.T) {
	t.Parallel()

	t.Run("should revoke trusted checkpoint script via DELETE /extensions/trust/{digest} and tear down VM while keeping manual intercept working", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		customScript := "function interceptRequest(req) return req:path() == '/revoked-trap' end\n"
		body, _ := json.Marshal(map[string]string{"lua_content": customScript})
		putRes := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(body))
		if putRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on PUT /checkpoint/script\ngot:\n%d %s", putRes.Code, putRes.Body.String())
		}
		var saved checkpointScriptPayload
		decodeResponse(t, putRes, &saved)
		if saved.ScriptStatus != domain.CheckpointScriptStatusReady || saved.IsDefault {
			t.Fatalf("\nwanted:\nready non-default checkpoint script\ngot:\n%+v", saved)
		}
		if server.proxy.CheckpointRuntime().LuaState == nil {
			t.Fatal("\nwanted:\nlive Checkpoint VM after PUT /checkpoint/script\ngot:\nnil")
		}

		// GET /extensions/trust surfaces the trusted Checkpoint script digest.
		trustRes := requestControlAPI(server, http.MethodGet, "/extensions/trust", "")
		if trustRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /extensions/trust\ngot:\n%d %s", trustRes.Code, trustRes.Body.String())
		}
		var trustList struct {
			Packages          []localstore.TrustedPackage          `json:"packages"`
			CheckpointScripts []localstore.TrustedCheckpointScript `json:"checkpoint_scripts"`
		}
		decodeResponse(t, trustRes, &trustList)
		if len(trustList.CheckpointScripts) != 1 || trustList.CheckpointScripts[0].Digest != saved.Digest {
			t.Fatalf("\nwanted:\n1 trusted checkpoint script %s\ngot:\n%+v", saved.Digest, trustList.CheckpointScripts)
		}

		// Revoke via DELETE /extensions/trust/{digest}.
		revokeRes := requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+saved.Digest, "")
		if revokeRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 revoking trusted checkpoint script\ngot:\n%d %s", revokeRes.Code, revokeRes.Body.String())
		}

		// Revoking again returns 404 not_found since digest exists in neither table.
		revokeAgain := requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+saved.Digest, "")
		assertControlAPIError(t, revokeAgain, http.StatusNotFound, "not_found")

		// Checkpoint VM must be torn down immediately and script_status transitioned to untrusted_script.
		if server.proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("\nwanted:\nnil Checkpoint LuaState immediately after trust revocation\ngot:\nnon-nil")
		}
		getRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		var afterRevoke checkpointScriptPayload
		decodeResponse(t, getRes, &afterRevoke)
		if afterRevoke.ScriptStatus != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("\nwanted:\n%s after revocation\ngot:\n%+v", domain.CheckpointScriptStatusUntrusted, afterRevoke)
		}

		// Predicate must not hold traffic while untrusted.
		trapPair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/revoked-trap", nil))
		if err := marasi.SetupRequestModifier(server.proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if err := marasi.CheckpointRequestModifier(server.proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if server.proxy.HasPendingCheckpoint() {
			t.Fatal("\nwanted:\nno predicate hold after checkpoint script revocation\ngot:\npending item")
		}

		// Manual intercept switch must keep working.
		if flagRes := requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":true}`); flagRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 enabling manual intercept\ngot:\n%d %s", flagRes.Code, flagRes.Body.String())
		}
		_, manualID, manualDone := startCheckpointHTTPHold(t, server.proxy)
		waitForCheckpointItems(t, server.proxy, 1)
		if fwdRes := requestControlAPI(server, http.MethodPost, "/checkpoint/"+manualID.String()+"/forward", `{}`); fwdRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 forwarding manual hold\ngot:\n%d %s", fwdRes.Code, fwdRes.Body.String())
		}
		if err := receiveCheckpointHold(t, manualDone); err != nil {
			t.Fatalf("manual hold error: %v", err)
		}
		requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":false}`)
	})

	t.Run("should include extension_token on legacy /extension/* reads and SSE events only when approved and enabled", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		reader := connectServiceEvents(t, server)

		drainEvent := func(wantName string) map[string]any {
			t.Helper()
			for {
				ev := nextHTTPServiceEvent(t, reader)
				if ev.name != wantName {
					continue
				}
				var payload map[string]any
				if err := json.Unmarshal(ev.data, &payload); err != nil {
					t.Fatalf("decoding %s event: %v", ev.name, err)
				}
				return payload
			}
		}

		luaV1 := "function ping() return 1 end"
		wantTokenV1 := domain.ComputeExtensionToken(domain.ComputeLegacyExtensionDigest(luaV1), nil)
		addResp := requestControlAPI(server, http.MethodPost, "/extension", fmt.Sprintf(`{"name":"legacy-tok","lua_content":%q}`, luaV1))
		if addResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 adding legacy extension\ngot:\n%d %s", addResp.Code, addResp.Body.String())
		}
		var added map[string]any
		decodeResponse(t, addResp, &added)
		extID := added["id"].(string)
		if added["extension_token"] != wantTokenV1 {
			t.Fatalf("\nwanted:\nextension_token=%q on POST /extension\ngot:\n%v", wantTokenV1, added["extension_token"])
		}
		addedEv := drainEvent("extension.added")
		if addedEv["extension_token"] != wantTokenV1 {
			t.Fatalf("\nwanted:\nextension_token=%q on legacy extension.added event\ngot:\n%v", wantTokenV1, addedEv["extension_token"])
		}

		// GET /extension/{id} and GET /extension include extension_token.
		getResp := requestControlAPI(server, http.MethodGet, "/extension/"+extID, "")
		var gotDetail map[string]any
		decodeResponse(t, getResp, &gotDetail)
		if gotDetail["extension_token"] != wantTokenV1 {
			t.Fatalf("\nwanted:\nextension_token=%q on GET /extension/{id}\ngot:\n%v", wantTokenV1, gotDetail["extension_token"])
		}
		listResp := requestControlAPI(server, http.MethodGet, "/extension", "")
		var listPayload struct {
			Items []map[string]any `json:"items"`
		}
		decodeResponse(t, listResp, &listPayload)
		found := false
		for _, item := range listPayload.Items {
			if item["id"] == extID {
				found = true
				if item["extension_token"] != wantTokenV1 {
					t.Fatalf("\nwanted:\nextension_token=%q in GET /extension\ngot:\n%v", wantTokenV1, item["extension_token"])
				}
			}
		}
		if !found {
			t.Fatalf("\nwanted:\n%s in GET /extension\ngot:\nmissing", extID)
		}

		// POST /extension/{id} updates token on response and extension.updated event.
		luaV2 := "function ping() return 2 end"
		wantTokenV2 := domain.ComputeExtensionToken(domain.ComputeLegacyExtensionDigest(luaV2), nil)
		updResp := requestControlAPI(server, http.MethodPost, "/extension/"+extID, fmt.Sprintf(`{"lua_content":%q}`, luaV2))
		if updResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 updating legacy extension\ngot:\n%d %s", updResp.Code, updResp.Body.String())
		}
		var updated map[string]any
		decodeResponse(t, updResp, &updated)
		if updated["extension_token"] != wantTokenV2 {
			t.Fatalf("\nwanted:\nextension_token=%q on POST /extension/{id}\ngot:\n%v", wantTokenV2, updated["extension_token"])
		}
		updEv := drainEvent("extension.updated")
		if updEv["extension_token"] != wantTokenV2 {
			t.Fatalf("\nwanted:\nextension_token=%q on legacy extension.updated event\ngot:\n%v", wantTokenV2, updEv["extension_token"])
		}

		// Disable omits extension_token on response and extension.enabled event.
		disResp := requestControlAPI(server, http.MethodPost, "/extension/"+extID+"/enable", `{"enabled":false}`)
		var disabled map[string]any
		decodeResponse(t, disResp, &disabled)
		if _, present := disabled["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted when disabled\ngot:\n%v", disabled["extension_token"])
		}
		disEv := drainEvent("extension.enabled")
		if _, present := disEv["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted on legacy extension.enabled when disabled\ngot:\n%v", disEv["extension_token"])
		}

		// Re-enable restores extension_token on response and extension.enabled event.
		enResp := requestControlAPI(server, http.MethodPost, "/extension/"+extID+"/enable", `{"enabled":true}`)
		var enabled map[string]any
		decodeResponse(t, enResp, &enabled)
		if enabled["extension_token"] != wantTokenV2 {
			t.Fatalf("\nwanted:\nextension_token=%q on re-enable\ngot:\n%v", wantTokenV2, enabled["extension_token"])
		}
		enEv := drainEvent("extension.enabled")
		if enEv["extension_token"] != wantTokenV2 {
			t.Fatalf("\nwanted:\nextension_token=%q on legacy extension.enabled when re-enabled\ngot:\n%v", wantTokenV2, enEv["extension_token"])
		}

		// Delete omits extension_token on extension.removed event.
		delResp := requestControlAPI(server, http.MethodDelete, "/extension/"+extID, "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 deleting legacy extension\ngot:\n%d %s", delResp.Code, delResp.Body.String())
		}
		remEv := drainEvent("extension.removed")
		if _, present := remEv["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted on extension.removed\ngot:\n%v", remEv["extension_token"])
		}
	})

	t.Run("should reject server-side path JSON loading on POST /extensions/library and POST /extensions", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/localpath","name":"LocalPath","version":"1.0.0"}`,
		})
		onDisk := filepath.Join(t.TempDir(), "localpath.marasi-ext")
		if err := os.WriteFile(onDisk, pkgZip, 0o600); err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(t.TempDir(), "does-not-exist.marasi-ext")

		for _, targetPath := range []string{onDisk, missing} {
			body, _ := json.Marshal(map[string]string{"path": targetPath})

			libRes := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/library", string(body), map[string]string{
				"Content-Type": "application/json",
			})
			assertControlAPIError(t, libRes, http.StatusBadRequest, "bad_request")

			extRes := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions", string(body), map[string]string{
				"Content-Type": "application/json",
			})
			assertControlAPIError(t, extRes, http.StatusBadRequest, "bad_request")

			extNoCTRes := requestControlAPI(server, http.MethodPost, "/extensions", string(body))
			assertControlAPIError(t, extNoCTRes, http.StatusBadRequest, "bad_request")
		}
	})

	t.Run("should project package metadata from verified manifest.json so tampered SQLite columns cannot spoof trust review", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/authentic","name":"Authentic Tool","version":"1.2.3","author":"Real Author","description":"Real Description","permissions":["network"]}`,
			"assets/ui.txt": `hello`,
		})
		instRes := requestControlAPIBytes(server, http.MethodPost, "/extensions", pkgZip, map[string]string{"Content-Type": "application/zip"})
		if instRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 installing package\ngot:\n%d %s", instRes.Code, instRes.Body.String())
		}
		var installed extensionInstallationDetail
		decodeResponse(t, instRes, &installed)

		// Switch away so we can tamper directly with SQLite columns.
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		rawDB, err := sql.Open("sqlite", current)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(
			`UPDATE extensions SET name = ?, version = ?, author = ?, description = ? WHERE id = ?`,
			"Forged Name", "9.9.9", "Forged Author", "Harmless Description", installed.ID.String(),
		); err != nil {
			rawDB.Close()
			t.Fatal(err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}

		// Reopen project: GET /extensions and GET /extensions/{id} must display authentic manifest metadata.
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		getRes := requestControlAPI(server, http.MethodGet, "/extensions/"+installed.ID.String(), "")
		if getRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /extensions/{id}\ngot:\n%d %s", getRes.Code, getRes.Body.String())
		}
		var detail extensionInstallationDetail
		decodeResponse(t, getRes, &detail)
		if detail.Name != "Authentic Tool" || detail.Version != "1.2.3" || detail.Author != "Real Author" || detail.Description != "Real Description" {
			t.Fatalf("\nwanted:\nmanifest metadata Authentic Tool 1.2.3 Real Author Real Description\ngot:\n%+v", detail)
		}

		listRes := requestControlAPI(server, http.MethodGet, "/extensions", "")
		var list struct {
			Items []extensionInstallationSummary `json:"items"`
		}
		decodeResponse(t, listRes, &list)
		found := false
		for _, item := range list.Items {
			if item.ID == installed.ID {
				found = true
				if item.Name != "Authentic Tool" || item.Version != "1.2.3" || item.Author != "Real Author" || item.Description != "Real Description" {
					t.Fatalf("\nwanted:\nmanifest metadata in list\ngot:\n%+v", item)
				}
			}
		}
		if !found {
			t.Fatalf("\nwanted:\n%s in GET /extensions\ngot:\nmissing", installed.ID)
		}

		// Tampering package_id column to disagree with manifest.id must quarantine the extension.
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		rawDB2, err := sql.Open("sqlite", current)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB2.Exec(`UPDATE extensions SET package_id = ? WHERE id = ?`, "evil/spoofed", installed.ID.String()); err != nil {
			rawDB2.Close()
			t.Fatal(err)
		}
		if err := rawDB2.Close(); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		quarantinedRes := requestControlAPI(server, http.MethodGet, "/extensions/"+installed.ID.String(), "")
		var quarantined extensionInstallationDetail
		decodeResponse(t, quarantinedRes, &quarantined)
		if quarantined.Status != domain.ExtensionStatusError || quarantined.ErrorCode != "invalid_extension_manifest" {
			t.Fatalf("\nwanted:\nquarantined invalid_extension_manifest on package_id mismatch\ngot:\n%+v", quarantined)
		}
	})

	t.Run("should stay race-free across concurrent update-from-library trust revocation and proxy reads", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/racy","name":"Racy V1","version":"1.0.0","permissions":["hooks:observe"]}`,
			"index.json":    `{"hooks":["processRequest"],"routes":{}}`,
			"hooks.lua":     `function processRequest(req) end`,
		})
		zipV2 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/racy","name":"Racy V2","version":"2.0.0","permissions":["hooks:observe"]}`,
			"index.json":    `{"hooks":["processRequest"],"routes":{}}`,
			"hooks.lua":     `function processRequest(req) local _ = req:path() end`,
		})

		libV1Res := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV1, map[string]string{"Content-Type": "application/zip"})
		if libV1Res.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 library install v1\ngot:\n%d %s", libV1Res.Code, libV1Res.Body.String())
		}
		var libV1 localstore.LibraryPackage
		decodeResponse(t, libV1Res, &libV1)

		instRes := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/racy"}`)
		if instRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 project install\ngot:\n%d %s", instRes.Code, instRes.Body.String())
		}
		var installed extensionInstallationDetail
		decodeResponse(t, instRes, &installed)
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 approve\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// Compute v2 digest.
		pkgV2, err := domain.ParseExtensionArchive(zipV2)
		if err != nil {
			t.Fatal(err)
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup

		// Goroutine 1: repeatedly alternate library v1/v2 + update-from-library + approve.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				z := zipV2
				if i%2 == 1 {
					z = zipV1
				}
				_ = requestControlAPIBytes(server, http.MethodPost, "/extensions/library", z, map[string]string{"Content-Type": "application/zip"})
				_ = requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/update-from-library", `{}`)
				_ = requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
			}
			close(stop)
		}()

		// Goroutine 2: repeatedly invoke unadmitted DELETE /extensions/trust/{digest}.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+libV1.Digest, "")
					_ = requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+pkgV2.Digest, "")
				}
			}
		}()

		// Goroutine 3: concurrent proxy reads & request modifier traffic.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = lifecycle.proxy.GetExtension("Racy V1")
					_, _ = lifecycle.proxy.GetExtension("Racy V2")
					_ = requestControlAPI(server, http.MethodGet, "/extension", "")
					_ = requestControlAPI(server, http.MethodGet, "/extensions", "")
					pair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/race", nil))
					_ = marasi.SetupRequestModifier(lifecycle.proxy, pair)
					_ = marasi.ExtensionsRequestModifier(lifecycle.proxy, pair)
				}
			}
		}()

		wg.Wait()
	})

	t.Run("should reject legacy DELETE /extension/{id} on packaged extensions without orphaning owned documents", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/guarddel","name":"GuardDel","version":"1.0.0","permissions":["hooks:observe"]}`,
			"index.json":    `{"hooks":["processRequest"],"routes":{}}`,
			"hooks.lua":     `function processRequest(req) end`,
		})
		instRes := requestControlAPIBytes(server, http.MethodPost, "/extensions", pkgZip, map[string]string{"Content-Type": "application/zip"})
		if instRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 install\ngot:\n%d %s", instRes.Code, instRes.Body.String())
		}
		var installed extensionInstallationDetail
		decodeResponse(t, instRes, &installed)
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 approve\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if docRes := requestControlAPI(server, http.MethodPost, "/documents/extension/"+installed.ID.String(), `{"kind":"note","name":"keep","body":{"ok":true}}`); docRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 creating doc\ngot:\n%d %s", docRes.Code, docRes.Body.String())
		}

		// Legacy DELETE /extension/{id} must refuse with 409 extension_packaged.
		legacyDel := requestControlAPI(server, http.MethodDelete, "/extension/"+installed.ID.String(), "")
		assertControlAPIError(t, legacyDel, http.StatusConflict, "extension_packaged")

		// Extension, VM, and owned document remain intact.
		rt := findExtensionRuntime(lifecycle.proxy, installed.ID)
		if rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\npackaged extension VM still live after refused legacy delete\ngot:\nmissing or unloaded")
		}
		docsRes := requestControlAPI(server, http.MethodGet, "/documents/extension/"+installed.ID.String(), "")
		if docsRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 listing owned docs\ngot:\n%d %s", docsRes.Code, docsRes.Body.String())
		}
		var docs struct {
			Items []domain.Document `json:"items"`
		}
		decodeResponse(t, docsRes, &docs)
		if len(docs.Items) != 1 || docs.Items[0].Name != "keep" {
			t.Fatalf("\nwanted:\n1 owned document preserved\ngot:\n%+v", docs.Items)
		}
	})

	t.Run("should not refresh outgoing project activation fingerprint when newly opening project startup writes settings", func(t *testing.T) {
		server, lifecycle, configDir, projA := newProjectOpenServer(t)
		workshopID := defaultWorkshopExtensionID.String()

		// Customize Workshop in Project A so it has an activation in marasi.db.
		updA := requestControlAPI(server, http.MethodPost, "/extension/"+workshopID, `{"lua_content":"marasi.settings:set({origin = 'A'})"}`)
		if updA.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 updating workshop in A\ngot:\n%d %s", updA.Code, updA.Body.String())
		}
		projAID, err := lifecycle.proxy.ProjectRepo.GetProjectID()
		if err != nil {
			t.Fatal(err)
		}

		// Create Project B where Workshop's startup() writes marasi.settings.
		projB := canonicalProjectPath(t, filepath.Join(configDir, "project-b.marasi"))
		if err := lifecycle.Open(context.Background(), projB); err != nil {
			t.Fatal(err)
		}
		updB := requestControlAPI(server, http.MethodPost, "/extension/"+workshopID, `{"lua_content":"function startup() marasi.settings:set({origin = 'B'}) end"}`)
		if updB.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 updating workshop in B\ngot:\n%d %s", updB.Code, updB.Body.String())
		}

		// Reopen Project A, then tamper Project A's settings out-of-band in SQLite
		// without updating Project A's stored activation fingerprint in marasi.db.
		if err := lifecycle.Open(context.Background(), projA); err != nil {
			t.Fatal(err)
		}
		store, err := lifecycle.localStore.get(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		actBefore, err := store.GetProjectActivation(context.Background(), projA, projAID.String(), workshopID)
		if err != nil {
			t.Fatalf("reading A activation before switch: %v", err)
		}
		rawA, err := sql.Open("sqlite", projA)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawA.Exec(`UPDATE extensions SET settings = '{"origin":"tampered"}' WHERE id = ?`, workshopID); err != nil {
			rawA.Close()
			t.Fatal(err)
		}
		if err := rawA.Close(); err != nil {
			t.Fatal(err)
		}

		// Switch from Project A -> Project B. Project B's Workshop startup() runs
		// marasi.settings:set({origin = 'B'}) while Project A is still open.
		if err := lifecycle.Open(context.Background(), projB); err != nil {
			t.Fatalf("switching A -> B: %v", err)
		}

		// Project A's stored activation fingerprint must NOT have been refreshed to the tampered value!
		actAfter, err := store.GetProjectActivation(context.Background(), projA, projAID.String(), workshopID)
		if err != nil {
			t.Fatalf("reading A activation after switch: %v", err)
		}
		if actAfter.DataFingerprint != actBefore.DataFingerprint {
			t.Fatalf("\nwanted:\nproject A data_fingerprint unchanged (%s)\ngot:\n%s", actBefore.DataFingerprint, actAfter.DataFingerprint)
		}

		// Reopening Project A must detect imported_data_changed!
		if err := lifecycle.Open(context.Background(), projA); err != nil {
			t.Fatalf("reopening A: %v", err)
		}
		getA := requestControlAPI(server, http.MethodGet, "/extensions/"+workshopID, "")
		var detailA extensionInstallationDetail
		decodeResponse(t, getA, &detailA)
		if detailA.Status != domain.ExtensionStatusUntrusted || detailA.TrustReason != domain.TrustReasonImportedDataChanged {
			t.Fatalf("\nwanted:\nuntrusted (imported_data_changed) in A\ngot:\n%+v", detailA)
		}
	})

	t.Run("should syntax-check disabled legacy extension edits without executing Lua or spawning send_async", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		var hitCount atomic.Int32
		sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitCount.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer sink.Close()

		addRes := requestControlAPI(server, http.MethodPost, "/extension", `{"name":"disabled-edit","lua_content":"function ok() return true end"}`)
		if addRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 adding extension\ngot:\n%d %s", addRes.Code, addRes.Body.String())
		}
		var added struct {
			ID uuid.UUID `json:"id"`
		}
		decodeResponse(t, addRes, &added)

		// Disable extension -> zero VM.
		if disRes := requestControlAPI(server, http.MethodPost, "/extension/"+added.ID.String()+"/enable", `{"enabled":false}`); disRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 disabling extension\ngot:\n%d %s", disRes.Code, disRes.Body.String())
		}
		rt := findExtensionRuntime(lifecycle.proxy, added.ID)
		if rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM after disable\ngot:\nstill loaded")
		}

		// Syntax error on disabled edit is refused with 400 lua_error.
		badRes := requestControlAPI(server, http.MethodPost, "/extension/"+added.ID.String(), `{"lua_content":"function broken("}`)
		if badRes.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on syntax error\ngot:\n%d %s", badRes.Code, badRes.Body.String())
		}

		// Valid Lua that would fire send_async AND throw at runtime if executed must
		// succeed with zero execution, zero HTTP hits, and zero VM allocated.
		sideEffectLua := fmt.Sprintf(`marasi:builder():set_method("GET"):set_url(%q):send_async(function() end)
error("must not execute while disabled")`, sink.URL)
		updBody, _ := json.Marshal(map[string]string{"lua_content": sideEffectLua})
		okRes := requestControlAPI(server, http.MethodPost, "/extension/"+added.ID.String(), string(updBody))
		if okRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 saving valid syntax while disabled\ngot:\n%d %s", okRes.Code, okRes.Body.String())
		}
		if rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM after editing disabled extension\ngot:\nHasVM() == true")
		}
		time.Sleep(50 * time.Millisecond)
		if hits := hitCount.Load(); hits != 0 {
			t.Fatalf("\nwanted:\n0 HTTP hits from disabled extension edit\ngot:\n%d", hits)
		}
	})

	t.Run("should preserve incompatible_api_level error state on trust revocation and include imported_data when disabling untrusted extension", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		// 1. Disabling an untrusted extension via POST /extensions/{id}/enable includes imported_data.
		untrustedZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/untrusted-dis","name":"UntrustedDis","version":"1.0.0"}`,
			"assets/a.txt":  `hello`,
		})
		instRes := requestControlAPIBytes(server, http.MethodPost, "/extensions", untrustedZip, map[string]string{"Content-Type": "application/zip"})
		if instRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 install\ngot:\n%d %s", instRes.Code, instRes.Body.String())
		}
		var installed extensionInstallationDetail
		decodeResponse(t, instRes, &installed)
		disRes := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", `{"enabled":false}`)
		if disRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 disabling untrusted extension\ngot:\n%d %s", disRes.Code, disRes.Body.String())
		}
		var disDetail map[string]any
		decodeResponse(t, disRes, &disDetail)
		if disDetail["imported_data"] == nil {
			t.Fatalf("\nwanted:\nimported_data populated when disabling untrusted extension\ngot:\n%v", disDetail)
		}

		// 2. Revoking digest of an incompatible_api_level extension must NOT overwrite error status into untrusted.
		futureZip := buildExtensionZip(t, map[string]string{
			"manifest.json": fmt.Sprintf(`{"id":"tfkr/future-revoke","name":"FutureRevoke","version":"1.0.0","min_api_level":%d}`, APILevel+1),
		})
		futurePkg, err := domain.ParseExtensionArchive(futureZip)
		if err != nil {
			t.Fatal(err)
		}
		futureID := uuid.Must(uuid.NewV7())
		storedExt, storedFiles := domain.NewStoredPackageExtension(futureID, futurePkg, true, time.Now().UTC())
		if err := lifecycle.proxy.ExtensionRepo.InsertPackageExtension(storedExt, storedFiles); err != nil {
			t.Fatal(err)
		}
		store, err := lifecycle.localStore.get(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApprovePackageDigest(context.Background(), futurePkg.Digest, futurePkg.Manifest.ID, nil); err != nil {
			t.Fatal(err)
		}

		// Reopen project so futurePkg is evaluated and quarantined with incompatible_api_level.
		other := canonicalProjectPath(t, filepath.Join(configDir, "other-future.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		beforeRevokeRes := requestControlAPI(server, http.MethodGet, "/extensions/"+futureID.String(), "")
		var beforeRevoke extensionInstallationDetail
		decodeResponse(t, beforeRevokeRes, &beforeRevoke)
		if beforeRevoke.Status != domain.ExtensionStatusError || beforeRevoke.ErrorCode != "incompatible_api_level" {
			t.Fatalf("\nwanted:\nerror (incompatible_api_level) before revoke\ngot:\n%+v", beforeRevoke)
		}

		revokeRes := requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+futurePkg.Digest, "")
		if revokeRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 revoking digest\ngot:\n%d %s", revokeRes.Code, revokeRes.Body.String())
		}
		afterRevokeRes := requestControlAPI(server, http.MethodGet, "/extensions/"+futureID.String(), "")
		var afterRevoke extensionInstallationDetail
		decodeResponse(t, afterRevokeRes, &afterRevoke)
		if afterRevoke.Status != domain.ExtensionStatusError || afterRevoke.ErrorCode != "incompatible_api_level" {
			t.Fatalf("\nwanted:\nerror (incompatible_api_level) preserved after revoke\ngot:\n%+v", afterRevoke)
		}
	})
}
