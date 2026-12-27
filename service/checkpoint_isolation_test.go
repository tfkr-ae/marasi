package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

type checkpointScriptPayload struct {
	LuaContent   string                        `json:"lua_content"`
	Enabled      bool                          `json:"enabled"`
	ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
	ScriptError  string                        `json:"script_error"`
	Digest       string                        `json:"digest"`
	IsDefault    bool                          `json:"is_default"`
	UpdatedAt    string                        `json:"updated_at"`
}

func TestCheckpointIsolationControlRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should open a default project with ready Checkpoint script, APILevel 1, and no checkpoint extension row", func(t *testing.T) {
		if APILevel != 1 {
			t.Fatalf("wanted APILevel 1, got %d", APILevel)
		}
		server, _, _, _ := newProjectOpenServer(t)

		res := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if res.Code != http.StatusOK {
			t.Fatalf("GET /checkpoint/script: wanted 200, got %d %s", res.Code, res.Body.String())
		}
		var got checkpointScriptPayload
		decodeResponse(t, res, &got)
		if !got.Enabled || !got.IsDefault || got.ScriptStatus != domain.CheckpointScriptStatusReady || got.ScriptError != "" {
			t.Fatalf("unexpected default checkpoint script response: %+v", got)
		}
		if got.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("wanted default script, got %q", got.LuaContent)
		}
		if got.Digest != domain.CheckpointScriptDigest(domain.DefaultCheckpointScript) {
			t.Fatalf("wanted digest %s, got %s", domain.CheckpointScriptDigest(domain.DefaultCheckpointScript), got.Digest)
		}

		// GET /checkpoint also surfaces script_status.
		listRes := requestControlAPI(server, http.MethodGet, "/checkpoint", "")
		if listRes.Code != http.StatusOK {
			t.Fatalf("GET /checkpoint: wanted 200, got %d %s", listRes.Code, listRes.Body.String())
		}
		var list struct {
			Enabled      bool                          `json:"enabled"`
			ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
		}
		decodeResponse(t, listRes, &list)
		if !list.Enabled || list.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("unexpected GET /checkpoint status: %+v", list)
		}

		// Checkpoint is decoupled from Proxy.LoadedExtensions().
		for _, ext := range server.proxy.LoadedExtensions() {
			if ext.Data.Name == "checkpoint" || ext.Data.ID == domain.LegacyCheckpointExtensionID {
				t.Fatalf("checkpoint must not be in Proxy.LoadedExtensions(): %+v", ext.Data)
			}
		}
	})

	t.Run("should quarantine foreign untrusted Checkpoint script, keep manual switches working, and approve or reset", func(t *testing.T) {
		foreignScript := "function interceptRequest(req) return req:path() == '/trap' end\n"
		projectPath := filepath.Join(t.TempDir(), "shared.marasi")
		repo := openTestRepository(t, projectPath)
		if _, err := repo.UpdateCheckpointLuaContent(foreignScript); err != nil {
			repo.Close()
			t.Fatalf("seeding foreign checkpoint script: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("closing seeded project: %v", err)
		}

		lifecycle, proxy, _ := newTestProjectLifecycle(t)
		if err := lifecycle.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("opening project with foreign checkpoint script: %v", err)
		}
		server := NewServer(proxy, nil, lifecycle, func() {}, "test", "inst", projectPath)
		t.Cleanup(server.Close)

		// Untrusted script starts quarantined with zero VM allocated.
		if proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("untrusted checkpoint script must not allocate a Lua VM")
		}
		res := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if res.Code != http.StatusOK {
			t.Fatalf("GET /checkpoint/script: wanted 200, got %d %s", res.Code, res.Body.String())
		}
		var script checkpointScriptPayload
		decodeResponse(t, res, &script)
		if script.ScriptStatus != domain.CheckpointScriptStatusUntrusted || script.IsDefault || script.LuaContent != foreignScript {
			t.Fatalf("wanted untrusted_script for foreign script, got %+v", script)
		}

		// Predicate evaluates false while untrusted.
		trapPair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/trap", nil))
		if err := marasi.SetupRequestModifier(proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if err := marasi.CheckpointRequestModifier(proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if proxy.HasPendingCheckpoint() {
			t.Fatal("untrusted script predicate must not hold traffic")
		}

		// Manual global intercept switch STILL works while untrusted!
		flagRes := requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":true}`)
		if flagRes.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/intercept: %d %s", flagRes.Code, flagRes.Body.String())
		}
		_, manualID, manualDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		fwdRes := requestControlAPI(server, http.MethodPost, "/checkpoint/"+manualID.String()+"/forward", `{}`)
		if fwdRes.Code != http.StatusOK {
			t.Fatalf("forwarding manual hold: %d %s", fwdRes.Code, fwdRes.Body.String())
		}
		if err := receiveCheckpointHold(t, manualDone); err != nil {
			t.Fatalf("manual hold forward error: %v", err)
		}
		requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":false}`)

		// Approve records digest in marasi.db and activates the isolated predicate VM.
		approveRes := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", `{}`)
		if approveRes.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/script/approve: wanted 200, got %d %s", approveRes.Code, approveRes.Body.String())
		}
		var approved checkpointScriptPayload
		decodeResponse(t, approveRes, &approved)
		if approved.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("wanted ready after approve, got %+v", approved)
		}
		if proxy.CheckpointRuntime().LuaState == nil {
			t.Fatal("expected live predicate VM after approve")
		}

		// Approved predicate now holds /trap!
		heldPair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/trap", nil))
		if err := marasi.SetupRequestModifier(proxy, heldPair); err != nil {
			t.Fatal(err)
		}
		holdDone := make(chan error, 1)
		go func() {
			holdDone <- marasi.CheckpointRequestModifier(proxy, heldPair)
		}()
		waitForCheckpointItems(t, proxy, 1)
		requestControlAPI(server, http.MethodPost, "/checkpoint/"+heldPair.ID.String()+"/forward", `{}`)
		if err := receiveCheckpointHold(t, holdDone); err != nil {
			t.Fatalf("approved hold error: %v", err)
		}

		// Reset restores shipped default script and ready status.
		resetRes := requestControlAPI(server, http.MethodPost, "/checkpoint/script/reset", `{}`)
		if resetRes.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/script/reset: wanted 200, got %d %s", resetRes.Code, resetRes.Body.String())
		}
		var reset checkpointScriptPayload
		decodeResponse(t, resetRes, &reset)
		if !reset.IsDefault || reset.ScriptStatus != domain.CheckpointScriptStatusReady || reset.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("unexpected reset response: %+v", reset)
		}
	})

	t.Run("should quarantine broken trusted Checkpoint script into script_error without blocking project open", func(t *testing.T) {
		brokenScript := "function interceptRequest(req\n"
		configDir := t.TempDir()
		store, err := localstore.Open(context.Background(), configDir)
		if err != nil {
			t.Fatalf("opening local store: %v", err)
		}
		if _, err := store.TrustCheckpointScript(context.Background(), domain.CheckpointScriptDigest(brokenScript)); err != nil {
			store.Close()
			t.Fatalf("trusting broken script digest: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("closing local store: %v", err)
		}

		projectPath := filepath.Join(t.TempDir(), "broken.marasi")
		repo := openTestRepository(t, projectPath)
		if _, err := repo.UpdateCheckpointLuaContent(brokenScript); err != nil {
			repo.Close()
			t.Fatal(err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}

		lifecycle, proxy, _ := newTestProjectLifecycleIn(t, configDir)
		if err := lifecycle.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("opening project with broken trusted checkpoint script must not fail: %v", err)
		}
		server := NewServer(proxy, nil, lifecycle, func() {}, "test", "inst", projectPath)
		t.Cleanup(server.Close)

		if proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("script_error must hold zero Lua VM")
		}

		res := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if res.Code != http.StatusOK {
			t.Fatalf("GET /checkpoint/script: %d %s", res.Code, res.Body.String())
		}
		var got checkpointScriptPayload
		decodeResponse(t, res, &got)
		if got.ScriptStatus != domain.CheckpointScriptStatusError || got.ScriptError == "" {
			t.Fatalf("wanted script_error with message, got %+v", got)
		}

		// GET /checkpoint also surfaces script_status and script_error.
		listRes := requestControlAPI(server, http.MethodGet, "/checkpoint", "")
		var list struct {
			ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
			ScriptError  string                        `json:"script_error"`
		}
		decodeResponse(t, listRes, &list)
		if list.ScriptStatus != domain.CheckpointScriptStatusError || list.ScriptError == "" {
			t.Fatalf("wanted script_error in GET /checkpoint, got %+v", list)
		}

		// Proxy ERROR log was recorded.
		logs, err := proxy.LogRepo.GetLogs()
		if err != nil {
			t.Fatal(err)
		}
		foundErrLog := false
		for _, entry := range logs {
			if entry.Level == "ERROR" && strings.Contains(entry.Message, "Checkpoint") {
				foundErrLog = true
			}
		}
		if !foundErrLog {
			t.Fatalf("expected ERROR proxy log for broken checkpoint script, got %+v", logs)
		}

		// Approving an untrusted broken script transitions to script_error with 200 and logs ERROR.
		brokenForeign := "function interceptRequest(x\n"
		if _, err := proxy.CheckpointRepo.UpdateCheckpointLuaContent(brokenForeign); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Shutdown(); err != nil {
			t.Fatal(err)
		}
		lc2, proxy2, _ := newTestProjectLifecycleIn(t, configDir)
		if err := lc2.Open(context.Background(), projectPath); err != nil {
			t.Fatal(err)
		}
		server2 := NewServer(proxy2, nil, lc2, func() {}, "test", "inst", projectPath)
		t.Cleanup(server2.Close)
		if got := proxy2.CheckpointRuntime().ScriptStatus(); got != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("wanted untrusted_script before approve, got %s", got)
		}
		appRes := requestControlAPI(server2, http.MethodPost, "/checkpoint/script/approve", `{}`)
		if appRes.Code != http.StatusOK {
			t.Fatalf("approve broken script: wanted 200, got %d %s", appRes.Code, appRes.Body.String())
		}
		var appPayload checkpointScriptPayload
		decodeResponse(t, appRes, &appPayload)
		if appPayload.ScriptStatus != domain.CheckpointScriptStatusError || appPayload.ScriptError == "" {
			t.Fatalf("wanted script_error after approving broken script, got %+v", appPayload)
		}
	})

	t.Run("should compile PUT /checkpoint/script transactionally, auto-trust locally, and tear down VM on disable", func(t *testing.T) {
		server, lifecycle, configDir, projectPath := newProjectOpenServer(t)

		goodScript := "function interceptRequest(req) return req:path() == '/v1' end\n"
		body, _ := json.Marshal(map[string]string{"lua_content": goodScript})
		putRes := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(body))
		if putRes.Code != http.StatusOK {
			t.Fatalf("PUT /checkpoint/script: wanted 200, got %d %s", putRes.Code, putRes.Body.String())
		}
		var saved checkpointScriptPayload
		decodeResponse(t, putRes, &saved)
		if saved.ScriptStatus != domain.CheckpointScriptStatusReady || saved.LuaContent != goodScript {
			t.Fatalf("unexpected PUT response: %+v", saved)
		}

		// Invalid edit fails with 400 lua_error and keeps previous working VM active!
		badBody, _ := json.Marshal(map[string]string{"lua_content": "function interceptRequest("})
		badRes := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(badBody))
		if badRes.Code != http.StatusBadRequest {
			t.Fatalf("invalid PUT /checkpoint/script: wanted 400, got %d %s", badRes.Code, badRes.Body.String())
		}
		var errEnv struct {
			Error string `json:"error"`
		}
		decodeResponse(t, badRes, &errEnv)
		if errEnv.Error != "lua_error" {
			t.Fatalf("wanted lua_error, got %q", errEnv.Error)
		}
		// Previous script is still persisted and active.
		checkRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		var afterBad checkpointScriptPayload
		decodeResponse(t, checkRes, &afterBad)
		if afterBad.LuaContent != goodScript || afterBad.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("previous working script was disturbed: %+v", afterBad)
		}

		// Disabling tears down VM; re-enabling restores it.
		disableRes := requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":false}`)
		if disableRes.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/enable false: %d %s", disableRes.Code, disableRes.Body.String())
		}
		if server.proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("disabling Checkpoint must tear down Lua VM immediately")
		}
		enableRes := requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":true}`)
		if enableRes.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/enable true: %d %s", enableRes.Code, enableRes.Body.String())
		}
		if server.proxy.CheckpointRuntime().LuaState == nil {
			t.Fatal("re-enabling ready Checkpoint must recreate Lua VM")
		}

		// Close and reopen in the SAME configDir: auto-trusted script loads ready!
		if err := lifecycle.Shutdown(); err != nil {
			t.Fatalf("shutting down lifecycle: %v", err)
		}
		reopenLC, reopenProxy, _ := newTestProjectLifecycleIn(t, configDir)
		if err := reopenLC.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("reopening project in same configDir: %v", err)
		}
		if got := reopenProxy.CheckpointRuntime().ScriptStatus(); got != domain.CheckpointScriptStatusReady {
			t.Fatalf("reopened auto-trusted script: wanted ready, got %s", got)
		}
		if err := reopenLC.Shutdown(); err != nil {
			t.Fatal(err)
		}

		// Open the SAME project file in a FRESH configDir: foreign script is untrusted!
		foreignLC, foreignProxy, _ := newTestProjectLifecycle(t)
		if err := foreignLC.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("opening project in fresh configDir: %v", err)
		}
		if got := foreignProxy.CheckpointRuntime().ScriptStatus(); got != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("foreign instance opening shared project: wanted untrusted_script, got %s", got)
		}
	})

	t.Run("should enforce X-Marasi-Project-Token on admitted Checkpoint config routes", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		stale := map[string]string{projectTokenHeader: server.RunID() + ".999"}
		valid := map[string]string{projectTokenHeader: formatProjectToken(server.RunID(), lifecycle.Generation())}

		routes := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/checkpoint/script", ""},
			{http.MethodPut, "/checkpoint/script", `{"lua_content":"function interceptRequest(r) return false end"}`},
			{http.MethodPost, "/checkpoint/enable", `{"enabled":true}`},
			{http.MethodPost, "/checkpoint/script/approve", `{}`},
			{http.MethodPost, "/checkpoint/script/reset", `{}`},
		}
		for _, tc := range routes {
			staleRes := requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, stale)
			assertProjectChanged(t, staleRes)

			validRes := requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, valid)
			if validRes.Code != http.StatusOK {
				t.Fatalf("%s %s with valid token: wanted 200, got %d %s", tc.method, tc.path, validRes.Code, validRes.Body.String())
			}
		}
	})

	t.Run("should preserve temporary APILevel 1 legacy UUID shim backed by checkpoint_config and isolated VM", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		cpID := domain.LegacyCheckpointExtensionID.String()

		// GET /extension includes checkpoint via shim.
		listRes := requestControlAPI(server, http.MethodGet, "/extension", "")
		if listRes.Code != http.StatusOK {
			t.Fatalf("GET /extension: %d %s", listRes.Code, listRes.Body.String())
		}
		var list extensionList
		decodeResponse(t, listRes, &list)
		found := false
		for _, item := range list.Items {
			if item.ID == domain.LegacyCheckpointExtensionID && item.Name == "checkpoint" && item.SourceURL == builtInExtensionSource {
				found = true
			}
		}
		if !found {
			t.Fatalf("GET /extension missing legacy checkpoint shim: %+v", list.Items)
		}

		// GET /extension/{legacy-id} returns detail backed by checkpoint_config.
		getRes := requestControlAPI(server, http.MethodGet, "/extension/"+cpID, "")
		if getRes.Code != http.StatusOK {
			t.Fatalf("GET /extension/%s: %d %s", cpID, getRes.Code, getRes.Body.String())
		}
		var detail extensionDetail
		decodeResponse(t, getRes, &detail)
		if detail.ID != domain.LegacyCheckpointExtensionID || detail.LuaContent != domain.DefaultCheckpointScript || !detail.Enabled {
			t.Fatalf("unexpected legacy checkpoint detail: %+v", detail)
		}

		// POST /extension/{legacy-id} updates checkpoint_config via isolated VM and publishes extension.updated.
		updatedLua := "function interceptRequest(req) return req:method() == 'DELETE' end\n"
		body, _ := json.Marshal(map[string]string{"lua_content": updatedLua})
		postRes := requestControlAPI(server, http.MethodPost, "/extension/"+cpID, string(body))
		if postRes.Code != http.StatusOK {
			t.Fatalf("POST /extension/%s: %d %s", cpID, postRes.Code, postRes.Body.String())
		}
		ev := <-subscriber.events
		if ev.name != "extension.updated" {
			t.Fatalf("wanted extension.updated event, got %s", ev.name)
		}

		// Verify change is reflected on /checkpoint/script!
		cpRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		var cpPayload checkpointScriptPayload
		decodeResponse(t, cpRes, &cpPayload)
		if cpPayload.LuaContent != updatedLua {
			t.Fatalf("legacy POST did not persist to checkpoint_config: got %q", cpPayload.LuaContent)
		}

		// POST /extension/{legacy-id}/enable updates checkpoint_config.enabled and publishes extension.enabled.
		enableRes := requestControlAPI(server, http.MethodPost, "/extension/"+cpID+"/enable", `{"enabled":false}`)
		if enableRes.Code != http.StatusOK {
			t.Fatalf("POST /extension/%s/enable: %d %s", cpID, enableRes.Code, enableRes.Body.String())
		}
		ev = <-subscriber.events
		if ev.name != "extension.enabled" {
			t.Fatalf("wanted extension.enabled event, got %s", ev.name)
		}
		if server.proxy.CheckpointRuntime().Enabled() || server.proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("legacy disable must disable CheckpointRuntime and tear down VM")
		}

		// DELETE /extension/{legacy-id} refuses as built-in.
		delRes := requestControlAPI(server, http.MethodDelete, "/extension/"+cpID, "")
		assertControlAPIError(t, delRes, http.StatusConflict, "extension_built_in")
	})
}
