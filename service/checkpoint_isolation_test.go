package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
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
		legacyCPID := uuid.MustParse("01937d13-9632-75b1-9e73-c5129b06fa8c")
		for _, ext := range server.proxy.LoadedExtensions() {
			if ext.Data.Name == "checkpoint" || ext.Data.ID == legacyCPID {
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
		approveRes := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, script.Digest))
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
		appRes := requestControlAPI(server2, http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, domain.CheckpointScriptDigest(brokenForeign)))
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

		const tokenScript = "function interceptRequest(r) return false end"
		routes := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/checkpoint/script", ""},
			{http.MethodPut, "/checkpoint/script", fmt.Sprintf(`{"lua_content":%q}`, tokenScript)},
			{http.MethodPost, "/checkpoint/enable", `{"enabled":true}`},
			{http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, domain.CheckpointScriptDigest(tokenScript))},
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

	t.Run("should return 404 on removed legacy Checkpoint UUID shim while /checkpoint/script stays operational", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		const cpID = "01937d13-9632-75b1-9e73-c5129b06fa8c"

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/extension", ""},
			{http.MethodGet, "/extension/" + cpID, ""},
			{http.MethodPost, "/extension/" + cpID, `{"lua_content":"function interceptRequest() return false end"}`},
			{http.MethodPost, "/extension/" + cpID + "/enable", `{"enabled":false}`},
			{http.MethodDelete, "/extension/" + cpID, ""},
		} {
			resp := requestControlAPI(server, tc.method, tc.path, tc.body)
			if resp.Code != http.StatusNotFound {
				t.Fatalf("%s %s:\nwanted:\n404\ngot:\n%d %s", tc.method, tc.path, resp.Code, resp.Body.String())
			}
		}

		// /checkpoint/script remains operational.
		cpRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if cpRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on GET /checkpoint/script\ngot:\n%d %s", cpRes.Code, cpRes.Body.String())
		}
	})

	t.Run("should refuse POST /checkpoint/script/approve with 409 checkpoint_script_changed when script changed since review, trusting and running neither", func(t *testing.T) {
		reviewedScript := "function interceptRequest(req) return req:path() == '/v1' end\n"
		swappedScript := "function interceptRequest(req) return req:path() == '/v2' end\n"

		projectPath := filepath.Join(t.TempDir(), "reviewed.marasi")
		repo := openTestRepository(t, projectPath)
		if _, err := repo.UpdateCheckpointLuaContent(reviewedScript); err != nil {
			repo.Close()
			t.Fatalf("seeding reviewed checkpoint script: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("closing seeded project: %v", err)
		}

		lifecycle, proxy, _ := newTestProjectLifecycle(t)
		if err := lifecycle.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("opening project: %v", err)
		}
		server := NewServer(proxy, nil, lifecycle, func() {}, "test", "inst", projectPath)
		t.Cleanup(server.Close)

		// Researcher reads the script that will be reviewed.
		readRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		if readRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 reading script\ngot:\n%d %s", readRes.Code, readRes.Body.String())
		}
		var reviewed checkpointScriptPayload
		decodeResponse(t, readRes, &reviewed)
		if reviewed.ScriptStatus != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%+v", domain.CheckpointScriptStatusUntrusted, reviewed)
		}

		// While the researcher is reviewing, the script changes to an untrusted v2.
		putBody, _ := json.Marshal(map[string]string{"lua_content": swappedScript})
		putRes := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(putBody))
		if putRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 updating script\ngot:\n%d %s", putRes.Code, putRes.Body.String())
		}
		var swapped checkpointScriptPayload
		decodeResponse(t, putRes, &swapped)
		revokeRes := requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+swapped.Digest, "")
		if revokeRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 revoking swapped script trust\ngot:\n%d %s", revokeRes.Code, revokeRes.Body.String())
		}

		// Subscribe now so we verify a refused approval publishes no event.
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		// Researcher approves with the older reviewed digest -> 409 checkpoint_script_changed.
		staleRes := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, reviewed.Digest))
		if staleRes.Code != http.StatusConflict || !strings.Contains(staleRes.Body.String(), `"checkpoint_script_changed"`) {
			t.Fatalf("\nwanted:\n409 checkpoint_script_changed\ngot:\n%d %s", staleRes.Code, staleRes.Body.String())
		}
		assertNoEvent(t, subscriber)

		// Neither script is trusted in marasi.db.
		trustRes := requestControlAPI(server, http.MethodGet, "/rigs/trust", "")
		if trustRes.Code != http.StatusOK || !strings.Contains(trustRes.Body.String(), `"checkpoint_scripts":[]`) {
			t.Fatalf("\nwanted:\nno trusted checkpoint scripts\ngot:\n%d %s", trustRes.Code, trustRes.Body.String())
		}

		// The new script stays untrusted with zero VM and does not intercept traffic.
		if proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("\nwanted:\nnil LuaState after refused approval\ngot:\nnon-nil LuaState")
		}
		afterRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
		var after checkpointScriptPayload
		decodeResponse(t, afterRes, &after)
		if after.LuaContent != swappedScript || after.ScriptStatus != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("\nwanted:\nswapped script still untrusted\ngot:\n%+v", after)
		}
		trapPair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/v2", nil))
		if err := marasi.SetupRequestModifier(proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if err := marasi.CheckpointRequestModifier(proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if proxy.HasPendingCheckpoint() {
			t.Fatal("\nwanted:\nnew script not running after refused approval\ngot:\npending checkpoint item")
		}

		// Approving with the current script's digest succeeds, trusts it, publishes
		// checkpoint.script.updated, and runs the script.
		okRes := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, swapped.Digest))
		if okRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 approving current script digest\ngot:\n%d %s", okRes.Code, okRes.Body.String())
		}
		var approved checkpointScriptPayload
		decodeResponse(t, okRes, &approved)
		if approved.ScriptStatus != domain.CheckpointScriptStatusReady || approved.Digest != swapped.Digest {
			t.Fatalf("\nwanted:\nready swapped script\ngot:\n%+v", approved)
		}
		select {
		case evt := <-subscriber.events:
			if evt.name != "checkpoint.script.updated" {
				t.Fatalf("\nwanted:\ncheckpoint.script.updated event\ngot:\n%s %s", evt.name, string(evt.data))
			}
			var evtPayload checkpointScriptPayload
			if err := json.Unmarshal(evt.data, &evtPayload); err != nil {
				t.Fatalf("decoding event payload: %v", err)
			}
			if evtPayload.Digest != swapped.Digest || evtPayload.ScriptStatus != domain.CheckpointScriptStatusReady {
				t.Fatalf("\nwanted:\nready swapped script in event\ngot:\n%+v", evtPayload)
			}
		default:
			t.Fatal("\nwanted:\ncheckpoint.script.updated event after approval\ngot:\nnone")
		}

		heldPair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/v2", nil))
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
			t.Fatalf("approved script hold error: %v", err)
		}
	})

	t.Run("should reject missing or invalid digest on POST /checkpoint/script/approve without approving", func(t *testing.T) {
		foreignScript := "function interceptRequest(req) return req:path() == '/bad' end\n"
		projectPath := filepath.Join(t.TempDir(), "nodigest.marasi")
		repo := openTestRepository(t, projectPath)
		if _, err := repo.UpdateCheckpointLuaContent(foreignScript); err != nil {
			repo.Close()
			t.Fatal(err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}

		lifecycle, proxy, _ := newTestProjectLifecycle(t)
		if err := lifecycle.Open(context.Background(), projectPath); err != nil {
			t.Fatal(err)
		}
		server := NewServer(proxy, nil, lifecycle, func() {}, "test", "inst", projectPath)
		t.Cleanup(server.Close)

		validDigest := domain.CheckpointScriptDigest(foreignScript)
		for _, body := range []string{
			"",
			"{}",
			`{"digest":""}`,
			`{"digest":"not-a-digest"}`,
			`{"digest":"` + strings.ToUpper(validDigest) + `"}`,
			`{"digest":"` + validDigest + `","extra":true}`,
		} {
			res := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", body)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), `"invalid_checkpoint_request"`) {
				t.Fatalf("body %q:\nwanted:\n400 invalid_checkpoint_request\ngot:\n%d %s", body, res.Code, res.Body.String())
			}
		}

		if got := proxy.CheckpointRuntime().ScriptStatus(); got != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.CheckpointScriptStatusUntrusted, got)
		}
		trustRes := requestControlAPI(server, http.MethodGet, "/rigs/trust", "")
		if trustRes.Code != http.StatusOK || !strings.Contains(trustRes.Body.String(), `"checkpoint_scripts":[]`) {
			t.Fatalf("\nwanted:\nno trusted checkpoint scripts\ngot:\n%d %s", trustRes.Code, trustRes.Body.String())
		}
	})

	t.Run("should publish checkpoint.script.updated on script update, enable, revoke, approve, and reset", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		readEvent := func(wantStatus domain.CheckpointScriptStatus, wantEnabled bool, wantDigest string) {
			t.Helper()
			select {
			case evt := <-subscriber.events:
				if evt.name != "checkpoint.script.updated" {
					t.Fatalf("\nwanted:\ncheckpoint.script.updated\ngot:\n%s %s", evt.name, string(evt.data))
				}
				var payload checkpointScriptPayload
				if err := json.Unmarshal(evt.data, &payload); err != nil {
					t.Fatalf("decoding event: %v", err)
				}
				if payload.ScriptStatus != wantStatus || payload.Enabled != wantEnabled || payload.Digest != wantDigest {
					t.Fatalf("\nwanted:\nstatus=%s enabled=%v digest=%s\ngot:\n%+v", wantStatus, wantEnabled, wantDigest, payload)
				}
			default:
				t.Fatalf("\nwanted:\ncheckpoint.script.updated event\ngot:\nnone")
			}
		}

		custom := "function interceptRequest(req) return req:path() == '/evt' end\n"
		customDigest := domain.CheckpointScriptDigest(custom)
		putBody, _ := json.Marshal(map[string]string{"lua_content": custom})
		if res := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(putBody)); res.Code != http.StatusOK {
			t.Fatalf("PUT /checkpoint/script: %d %s", res.Code, res.Body.String())
		}
		readEvent(domain.CheckpointScriptStatusReady, true, customDigest)

		if res := requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":false}`); res.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/enable: %d %s", res.Code, res.Body.String())
		}
		readEvent(domain.CheckpointScriptStatusReady, false, customDigest)

		if res := requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+customDigest, ""); res.Code != http.StatusOK {
			t.Fatalf("DELETE /rigs/trust/{digest}: %d %s", res.Code, res.Body.String())
		}
		readEvent(domain.CheckpointScriptStatusUntrusted, false, customDigest)

		if res := requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, customDigest)); res.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/script/approve: %d %s", res.Code, res.Body.String())
		}
		readEvent(domain.CheckpointScriptStatusReady, false, customDigest)

		if res := requestControlAPI(server, http.MethodPost, "/checkpoint/script/reset", `{}`); res.Code != http.StatusOK {
			t.Fatalf("POST /checkpoint/script/reset: %d %s", res.Code, res.Body.String())
		}
		readEvent(domain.CheckpointScriptStatusReady, false, domain.CheckpointScriptDigest(domain.DefaultCheckpointScript))
	})

	t.Run("should keep approve and concurrent script replacement atomic", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		for i := range 20 {
			reviewedScript := fmt.Sprintf("function interceptRequest(req) return req:path() == '/r%d' end\n", i)
			replacementScript := fmt.Sprintf("function interceptRequest(req) return req:path() == '/n%d' end\n", i)
			reviewedDigest := domain.CheckpointScriptDigest(reviewedScript)
			replacementDigest := domain.CheckpointScriptDigest(replacementScript)

			body, _ := json.Marshal(map[string]string{"lua_content": reviewedScript})
			if res := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(body)); res.Code != http.StatusOK {
				t.Fatalf("seeding script %d: %d %s", i, res.Code, res.Body.String())
			}
			if res := requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+reviewedDigest, ""); res.Code != http.StatusOK {
				t.Fatalf("revoking script %d: %d %s", i, res.Code, res.Body.String())
			}

			replaceBody, _ := json.Marshal(map[string]string{"lua_content": replacementScript})
			var approveRes *httptest.ResponseRecorder
			var wg sync.WaitGroup
			wg.Go(func() {
				approveRes = requestControlAPI(server, http.MethodPost, "/checkpoint/script/approve", fmt.Sprintf(`{"digest":%q}`, reviewedDigest))
			})
			wg.Go(func() {
				res := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(replaceBody))
				if res.Code != http.StatusOK {
					t.Errorf("concurrent PUT %d: %d %s", i, res.Code, res.Body.String())
				}
			})
			wg.Wait()

			if approveRes.Code != http.StatusOK && approveRes.Code != http.StatusConflict {
				t.Fatalf("iteration %d:\nwanted:\n200 or 409\ngot:\n%d %s", i, approveRes.Code, approveRes.Body.String())
			}
			// Final active script must always be the replacement script (never the older reviewed one).
			gotRes := requestControlAPI(server, http.MethodGet, "/checkpoint/script", "")
			var final checkpointScriptPayload
			decodeResponse(t, gotRes, &final)
			if final.Digest != replacementDigest || final.ScriptStatus != domain.CheckpointScriptStatusReady {
				t.Fatalf("iteration %d:\nwanted:\nready replacement script\ngot:\n%+v", i, final)
			}
			// If approve lost the race (409), reviewedDigest must NOT have been trusted.
			if approveRes.Code == http.StatusConflict {
				trustRes := requestControlAPI(server, http.MethodGet, "/rigs/trust", "")
				if strings.Contains(trustRes.Body.String(), reviewedDigest) {
					t.Fatalf("iteration %d: refused digest %s was unexpectedly trusted: %s", i, reviewedDigest, trustRes.Body.String())
				}
			}
		}
	})
}
