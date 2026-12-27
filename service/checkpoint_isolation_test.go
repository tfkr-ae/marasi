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
			t.Fatalf("\nwanted:\nAPILevel 1\ngot:\n%d", APILevel)
		}
		server, _, _, _ := newProjectOpenServer(t)

		res := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if res.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /checkpoint/script\ngot:\n%d %s", res.Code, res.Body.String())
		}
		var got checkpointScriptPayload
		decodeResponse(t, res, &got)
		if !got.Enabled || !got.IsDefault || got.ScriptStatus != domain.CheckpointScriptStatusReady || got.ScriptError != "" {
			t.Fatalf("\nwanted:\nenabled default ready checkpoint script with empty error\ngot:\n%+v", got)
		}
		if got.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", domain.DefaultCheckpointScript, got.LuaContent)
		}
		if got.Digest != domain.CheckpointScriptDigest(domain.DefaultCheckpointScript) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.CheckpointScriptDigest(domain.DefaultCheckpointScript), got.Digest)
		}

		// GET /checkpoint also surfaces script_status.
		listRes := requestControlAPI(server, http.MethodGet, "/checkpoint", "")
		if listRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /checkpoint\ngot:\n%d %s", listRes.Code, listRes.Body.String())
		}
		var list struct {
			Enabled      bool                          `json:"enabled"`
			ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
		}
		decodeResponse(t, listRes, &list)
		if !list.Enabled || list.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\nenabled ready GET /checkpoint status\ngot:\n%+v", list)
		}

		// Checkpoint is decoupled from Proxy.LoadedExtensions().
		for _, ext := range server.proxy.LoadedExtensions() {
			if ext.Data.Name == "checkpoint" || ext.Data.ID == domain.LegacyCheckpointExtensionID {
				t.Fatalf("\nwanted:\nno checkpoint entry in Proxy.LoadedExtensions()\ngot:\n%+v", ext.Data)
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
			t.Fatal("\nwanted:\nnil LuaState for untrusted checkpoint script\ngot:\nnon-nil LuaState")
		}
		res := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if res.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /checkpoint/script\ngot:\n%d %s", res.Code, res.Body.String())
		}
		var script checkpointScriptPayload
		decodeResponse(t, res, &script)
		if script.ScriptStatus != domain.CheckpointScriptStatusUntrusted || script.IsDefault || script.LuaContent != foreignScript {
			t.Fatalf("\nwanted:\nuntrusted_script for foreign script\ngot:\n%+v", script)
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
			t.Fatal("\nwanted:\nno held traffic while checkpoint script is untrusted\ngot:\npending checkpoint item")
		}

		// Manual global intercept switch STILL works while untrusted!
		flagRes := requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":true}`)
		if flagRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on POST /checkpoint/intercept\ngot:\n%d %s", flagRes.Code, flagRes.Body.String())
		}
		_, manualID, manualDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		fwdRes := requestControlAPI(server, http.MethodPost, "/checkpoint/"+manualID.String()+"/forward", `{}`)
		if fwdRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 forwarding manual hold\ngot:\n%d %s", fwdRes.Code, fwdRes.Body.String())
		}
		if err := receiveCheckpointHold(t, manualDone); err != nil {
			t.Fatalf("manual hold forward error: %v", err)
		}
		requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":false}`)

		// Approve records digest in marasi.db and activates the isolated predicate VM.
		approveRes := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", `{}`)
		if approveRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on POST /checkpoint/script/approve\ngot:\n%d %s", approveRes.Code, approveRes.Body.String())
		}
		var approved checkpointScriptPayload
		decodeResponse(t, approveRes, &approved)
		if approved.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\n%s after approve\ngot:\n%+v", domain.CheckpointScriptStatusReady, approved)
		}
		if proxy.CheckpointRuntime().LuaState == nil {
			t.Fatal("\nwanted:\nlive predicate VM after approve\ngot:\nnil LuaState")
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
			t.Fatalf("\nwanted:\n200 on POST /checkpoint/script/reset\ngot:\n%d %s", resetRes.Code, resetRes.Body.String())
		}
		var reset checkpointScriptPayload
		decodeResponse(t, resetRes, &reset)
		if !reset.IsDefault || reset.ScriptStatus != domain.CheckpointScriptStatusReady || reset.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("\nwanted:\ndefault ready checkpoint script after reset\ngot:\n%+v", reset)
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
			t.Fatal("\nwanted:\nnil LuaState in script_error\ngot:\nnon-nil LuaState")
		}

		res := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if res.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /checkpoint/script\ngot:\n%d %s", res.Code, res.Body.String())
		}
		var got checkpointScriptPayload
		decodeResponse(t, res, &got)
		if got.ScriptStatus != domain.CheckpointScriptStatusError || got.ScriptError == "" {
			t.Fatalf("\nwanted:\n%s with error message\ngot:\n%+v", domain.CheckpointScriptStatusError, got)
		}

		// GET /checkpoint also surfaces script_status and script_error.
		listRes := requestControlAPI(server, http.MethodGet, "/checkpoint", "")
		var list struct {
			ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
			ScriptError  string                        `json:"script_error"`
		}
		decodeResponse(t, listRes, &list)
		if list.ScriptStatus != domain.CheckpointScriptStatusError || list.ScriptError == "" {
			t.Fatalf("\nwanted:\n%s in GET /checkpoint\ngot:\n%+v", domain.CheckpointScriptStatusError, list)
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
			t.Fatalf("\nwanted:\nERROR proxy log for broken checkpoint script\ngot:\n%+v", logs)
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
			t.Fatalf("\nwanted:\n%s before approve\ngot:\n%s", domain.CheckpointScriptStatusUntrusted, got)
		}
		appRes := requestControlAPI(server2, http.MethodPost, "/checkpoint/script/approve", `{}`)
		if appRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 approving broken script\ngot:\n%d %s", appRes.Code, appRes.Body.String())
		}
		var appPayload checkpointScriptPayload
		decodeResponse(t, appRes, &appPayload)
		if appPayload.ScriptStatus != domain.CheckpointScriptStatusError || appPayload.ScriptError == "" {
			t.Fatalf("\nwanted:\n%s after approving broken script\ngot:\n%+v", domain.CheckpointScriptStatusError, appPayload)
		}
	})

	t.Run("should compile PUT /checkpoint/script transactionally, auto-trust locally, and tear down VM on disable", func(t *testing.T) {
		server, lifecycle, configDir, projectPath := newProjectOpenServer(t)

		goodScript := "function interceptRequest(req) return req:path() == '/v1' end\n"
		body, _ := json.Marshal(map[string]string{"lua_content": goodScript})
		putRes := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(body))
		if putRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on PUT /checkpoint/script\ngot:\n%d %s", putRes.Code, putRes.Body.String())
		}
		var saved checkpointScriptPayload
		decodeResponse(t, putRes, &saved)
		if saved.ScriptStatus != domain.CheckpointScriptStatusReady || saved.LuaContent != goodScript {
			t.Fatalf("\nwanted:\nready checkpoint script %q\ngot:\n%+v", goodScript, saved)
		}

		// Invalid edit fails with 400 lua_error and keeps previous working VM active!
		badBody, _ := json.Marshal(map[string]string{"lua_content": "function interceptRequest("})
		badRes := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(badBody))
		if badRes.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on invalid PUT /checkpoint/script\ngot:\n%d %s", badRes.Code, badRes.Body.String())
		}
		var errEnv struct {
			Error string `json:"error"`
		}
		decodeResponse(t, badRes, &errEnv)
		if errEnv.Error != "lua_error" {
			t.Fatalf("\nwanted:\nlua_error\ngot:\n%q", errEnv.Error)
		}
		// Previous script is still persisted and active.
		checkRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		var afterBad checkpointScriptPayload
		decodeResponse(t, checkRes, &afterBad)
		if afterBad.LuaContent != goodScript || afterBad.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\nprevious working script %q ready\ngot:\n%+v", goodScript, afterBad)
		}

		// Disabling tears down VM; re-enabling restores it.
		disableRes := requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":false}`)
		if disableRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 disabling checkpoint\ngot:\n%d %s", disableRes.Code, disableRes.Body.String())
		}
		if server.proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("\nwanted:\nnil LuaState after disabling checkpoint\ngot:\nnon-nil LuaState")
		}
		enableRes := requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":true}`)
		if enableRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 enabling checkpoint\ngot:\n%d %s", enableRes.Code, enableRes.Body.String())
		}
		if server.proxy.CheckpointRuntime().LuaState == nil {
			t.Fatal("\nwanted:\nlive LuaState after re-enabling ready checkpoint\ngot:\nnil LuaState")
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
			t.Fatalf("\nwanted:\n%s on reopened auto-trusted script\ngot:\n%s", domain.CheckpointScriptStatusReady, got)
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
			t.Fatalf("\nwanted:\n%s for foreign instance\ngot:\n%s", domain.CheckpointScriptStatusUntrusted, got)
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
				t.Fatalf("\nwanted:\n200 for %s %s with valid token\ngot:\n%d %s", tc.method, tc.path, validRes.Code, validRes.Body.String())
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
			t.Fatalf("\nwanted:\n200 on GET /extension\ngot:\n%d %s", listRes.Code, listRes.Body.String())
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
			t.Fatalf("\nwanted:\nlegacy checkpoint shim in GET /extension\ngot:\n%+v", list.Items)
		}

		// GET /extension/{legacy-id} returns detail backed by checkpoint_config.
		getRes := requestControlAPI(server, http.MethodGet, "/extension/"+cpID, "")
		if getRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /extension/%s\ngot:\n%d %s", cpID, getRes.Code, getRes.Body.String())
		}
		var detail extensionDetail
		decodeResponse(t, getRes, &detail)
		if detail.ID != domain.LegacyCheckpointExtensionID || detail.LuaContent != domain.DefaultCheckpointScript || !detail.Enabled {
			t.Fatalf("\nwanted:\nenabled legacy checkpoint detail with default script\ngot:\n%+v", detail)
		}

		// POST /extension/{legacy-id} updates checkpoint_config via isolated VM and publishes extension.updated.
		updatedLua := "function interceptRequest(req) return req:method() == 'DELETE' end\n"
		body, _ := json.Marshal(map[string]string{"lua_content": updatedLua})
		postRes := requestControlAPI(server, http.MethodPost, "/extension/"+cpID, string(body))
		if postRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on POST /extension/%s\ngot:\n%d %s", cpID, postRes.Code, postRes.Body.String())
		}
		ev := <-subscriber.events
		if ev.name != "extension.updated" {
			t.Fatalf("\nwanted:\nextension.updated\ngot:\n%s", ev.name)
		}

		// Verify change is reflected on /checkpoint/script!
		cpRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		var cpPayload checkpointScriptPayload
		decodeResponse(t, cpRes, &cpPayload)
		if cpPayload.LuaContent != updatedLua {
			t.Fatalf("\nwanted:\n%q in checkpoint_config\ngot:\n%q", updatedLua, cpPayload.LuaContent)
		}

		// POST /extension/{legacy-id}/enable updates checkpoint_config.enabled and publishes extension.enabled.
		enableRes := requestControlAPI(server, http.MethodPost, "/extension/"+cpID+"/enable", `{"enabled":false}`)
		if enableRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on POST /extension/%s/enable\ngot:\n%d %s", cpID, enableRes.Code, enableRes.Body.String())
		}
		ev = <-subscriber.events
		if ev.name != "extension.enabled" {
			t.Fatalf("\nwanted:\nextension.enabled\ngot:\n%s", ev.name)
		}
		if server.proxy.CheckpointRuntime().Enabled() || server.proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("\nwanted:\ndisabled CheckpointRuntime with nil LuaState\ngot:\nenabled or non-nil LuaState")
		}

		// DELETE /extension/{legacy-id} refuses as built-in.
		delRes := requestControlAPI(server, http.MethodDelete, "/extension/"+cpID, "")
		assertControlAPIError(t, delRes, http.StatusConflict, "extension_built_in")
	})
}
