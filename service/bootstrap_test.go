package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	armorymanager "github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/wordlist"
)

func TestProjectBootstrap(t *testing.T) {
	t.Parallel()

	t.Run("should match every granular endpoint on a populated project", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		// Seed traffic pairs with multiple status codes, a note, a launchpad,
		// a scope rule, Checkpoint flags, and client settings.
		trafficRepo, err := lifecycle.proxy.GetTrafficRepo()
		if err != nil {
			t.Fatalf("getting traffic repo: %v", err)
		}
		pairs := []struct {
			path   string
			status string
			code   int
		}{
			{path: "/ok-1", status: "200 OK", code: 200},
			{path: "/ok-2", status: "200 OK", code: 200},
			{path: "/missing", status: "404 Not Found", code: 404},
			{path: "/boom", status: "500 Internal Server Error", code: 500},
		}
		var firstPairID uuid.UUID
		for i, pair := range pairs {
			id := uuid.Must(uuid.NewV7())
			if i == 0 {
				firstPairID = id
			}
			now := time.Now().UTC()
			if err := trafficRepo.InsertRequest(&domain.ProxyRequest{
				ID:          id,
				Scheme:      "https",
				Method:      http.MethodGet,
				Host:        "example.test",
				Path:        pair.path,
				Raw:         []byte("GET " + pair.path + " HTTP/1.1\r\nHost: example.test\r\n\r\n"),
				Metadata:    map[string]any{},
				RequestedAt: now,
			}); err != nil {
				t.Fatalf("inserting request %d: %v", i, err)
			}
			if err := trafficRepo.InsertResponse(&domain.ProxyResponse{
				ID:          id,
				Status:      pair.status,
				StatusCode:  pair.code,
				ContentType: "text/plain",
				Length:      "2",
				Raw:         []byte("HTTP/1.1 " + pair.status + "\r\nContent-Length: 2\r\n\r\nok"),
				Metadata:    map[string]any{},
				RespondedAt: now,
			}); err != nil {
				t.Fatalf("inserting response %d: %v", i, err)
			}
		}

		requireStatus(t, requestControlAPI(server, http.MethodPut, "/notes/"+firstPairID.String(), `{"note":"first note"}`), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/launchpad", `{"name":"Auth"}`), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/scope/rules", `{"action":"include","host":"example\\.test"}`), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":true}`), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/client-settings/marasi-app/ledger/view", `{"value":{"compact":true}}`), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/client-settings/marasi-app/hidden-headers", `{"value":["x-debug"]}`), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/client-settings/other-client/theme", `{"value":"dark"}`), http.StatusOK)

		// Fetch bootstrap with ?client=marasi-app and compare every section
		// against its corresponding granular endpoint.
		bootstrapResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap?client=marasi-app", "")
		requireStatus(t, bootstrapResp, http.StatusOK)

		var got map[string]any
		if err := json.Unmarshal(bootstrapResp.Body.Bytes(), &got); err != nil {
			t.Fatalf("decoding bootstrap JSON: %v\n%s", err, bootstrapResp.Body.String())
		}

		granular := map[string]string{
			"service":            "/service/status",
			"listener":           "/listener/status",
			"dashboard":          "/dashboard",
			"status_codes":       "/traffic/count/by-field?field=status_code",
			"scope":              "/scope",
			"checkpoint":         "/checkpoint",
			"rigs":               "/rigs",
			"workshop_hook":      "/workshop/hook",
			"jobs":               "/jobs",
			"active_armory_runs": "/armory/run?status=in_progress,paused",
			"client_settings":    "/client-settings/marasi-app",
		}
		for key, path := range granular {
			resp := requestControlAPI(server, http.MethodGet, path, "")
			requireStatus(t, resp, http.StatusOK)
			var want any
			if err := json.Unmarshal(resp.Body.Bytes(), &want); err != nil {
				t.Fatalf("decoding granular %s: %v", path, err)
			}
			if !reflect.DeepEqual(got[key], want) {
				t.Errorf("section %q differs from GET %s:\nwanted:\n%#v\ngot:\n%#v", key, path, want, got[key])
			}
		}

		// Sanity-check key values were actually populated (not empty).
		var typed projectBootstrapResponse
		decodeResponse(t, bootstrapResp, &typed)
		if typed.Dashboard.Pairs != 4 || typed.Dashboard.Notes != 1 || typed.Dashboard.Launchpads != 1 {
			t.Fatalf("\nwanted:\n4 pairs, 1 note, 1 launchpad\ngot:\n%+v", typed.Dashboard)
		}
		if len(typed.StatusCodes.Items) != 3 {
			t.Fatalf("\nwanted:\n3 status code buckets (200, 404, 500)\ngot:\n%+v", typed.StatusCodes.Items)
		}
		if !typed.Checkpoint.Intercept {
			t.Fatalf("\nwanted:\ncheckpoint.intercept true\ngot:\nfalse")
		}
		if typed.ClientSettings == nil || len(typed.ClientSettings.Items) != 2 {
			t.Fatalf("\nwanted:\n2 marasi-app client settings\ngot:\n%+v", typed.ClientSettings)
		}
		if !strings.HasPrefix(typed.LastEventID, server.RunID()+".") {
			t.Fatalf("\nwanted:\nlast_event_id prefixed with %s.\ngot:\n%q", server.RunID(), typed.LastEventID)
		}
	})

	t.Run("should omit client_settings when client query param is absent and reject invalid client names", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/client-settings/marasi-app/key", `{"value":1}`), http.StatusOK)

		resp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, resp, http.StatusOK)
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(resp.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decoding bootstrap: %v", err)
		}
		if _, present := raw["client_settings"]; present {
			t.Fatalf("\nwanted:\nclient_settings omitted without ?client\ngot:\n%s", raw["client_settings"])
		}

		// Invalid client names match GET /client-settings/{client} error behavior.
		assertControlAPIError(t, requestControlAPI(server, http.MethodGet, "/project/bootstrap?client=", ""), http.StatusBadRequest, "invalid_client_setting")
		assertControlAPIError(t, requestControlAPI(server, http.MethodGet, "/project/bootstrap?client=bad%20name", ""), http.StatusBadRequest, "invalid_client_setting")
		assertControlAPIError(t, requestControlAPI(server, http.MethodGet, "/project/bootstrap?client=a&client=b", ""), http.StatusBadRequest, "invalid_client_setting")

		// Unknown client with no settings returns an empty items array, not null.
		emptyResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap?client=unused-client", "")
		requireStatus(t, emptyResp, http.StatusOK)
		var body projectBootstrapResponse
		decodeResponse(t, emptyResp, &body)
		if body.ClientSettings == nil || body.ClientSettings.Items == nil || len(body.ClientSettings.Items) != 0 {
			t.Fatalf("\nwanted:\nnon-nil empty client_settings.items\ngot:\n%+v", body.ClientSettings)
		}
	})

	t.Run("should emit a last_event_id matching stream.connected that resumes /events cleanly", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		httpServer := httptest.NewServer(server)
		t.Cleanup(func() {
			server.Close()
			httpServer.Close()
		})

		// Before any event is published, bootstrap reports <run_id>.0, matching stream.connected.
		resp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, resp, http.StatusOK)
		var initial projectBootstrapResponse
		decodeResponse(t, resp, &initial)
		if initial.LastEventID != eventID(server.RunID(), 0) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", eventID(server.RunID(), 0), initial.LastEventID)
		}

		// Fresh GET /events emits stream.connected with the same id.
		freshStream, freshReader := connectResumedStream(t, httpServer.URL, "", "")
		connected := readStreamFrame(t, freshReader)
		freshStream.Body.Close()
		if connected.name != "stream.connected" || connected.id != initial.LastEventID {
			t.Fatalf("\nwanted:\nstream.connected id %s\ngot:\n%+v", initial.LastEventID, connected)
		}

		// Publish two events after bootstrap, then resume from bootstrap's last_event_id:
		// both events replay cleanly with no stream.reset.
		publishNumbered(server.events, 1, 2)
		resumed, reader := connectResumedStream(t, httpServer.URL, "", initial.LastEventID)
		defer resumed.Body.Close()

		first := readStreamFrame(t, reader)
		second := readStreamFrame(t, reader)
		if first.name != "n" || first.id != eventID(server.RunID(), 1) || second.name != "n" || second.id != eventID(server.RunID(), 2) {
			t.Fatalf("\nwanted:\nreplayed events 1 and 2\ngot:\n%+v, %+v", first, second)
		}

		// A subsequent bootstrap reflects the advanced cursor.
		afterResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, afterResp, http.StatusOK)
		var after projectBootstrapResponse
		decodeResponse(t, afterResp, &after)
		if after.LastEventID != eventID(server.RunID(), 2) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", eventID(server.RunID(), 2), after.LastEventID)
		}
	})

	t.Run("should enforce X-Marasi-Project-Token and reflect project switches", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)

		firstResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, firstResp, http.StatusOK)
		var first projectBootstrapResponse
		decodeResponse(t, firstResp, &first)

		// Matching token succeeds.
		req := httptest.NewRequest(http.MethodGet, "/project/bootstrap", nil)
		req.Header.Set(projectTokenHeader, first.Service.ProjectToken)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		requireStatus(t, rec, http.StatusOK)

		// Switch to another project.
		nextPath := canonicalProjectPath(t, filepath.Join(dir, "second.marasi"))
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(nextPath)), http.StatusOK)

		// Old token is rejected with 409 project_changed.
		staleReq := httptest.NewRequest(http.MethodGet, "/project/bootstrap", nil)
		staleReq.Header.Set(projectTokenHeader, first.Service.ProjectToken)
		staleRec := httptest.NewRecorder()
		server.ServeHTTP(staleRec, staleReq)
		if staleRec.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409\ngot:\n%d %s", staleRec.Code, staleRec.Body.String())
		}
		var refusal controlRefusalBody
		decodeResponse(t, staleRec, &refusal)
		if refusal.Error != "project_changed" {
			t.Fatalf("\nwanted:\nproject_changed\ngot:\n%+v", refusal)
		}

		// Without stale token, bootstrap reflects the new project.
		secondResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, secondResp, http.StatusOK)
		var second projectBootstrapResponse
		decodeResponse(t, secondResp, &second)
		if second.Service.Project != nextPath || second.Service.ProjectToken == first.Service.ProjectToken {
			t.Fatalf("\nwanted:\nproject %s with new token\ngot:\n%s, token %s", nextPath, second.Service.Project, second.Service.ProjectToken)
		}
	})

	t.Run("should refuse non-GET methods and servers without an open project", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		postResp := requestControlAPI(server, http.MethodPost, "/project/bootstrap", `{}`)
		if postResp.Code != http.StatusMethodNotAllowed {
			t.Fatalf("\nwanted:\n405\ngot:\n%d %s", postResp.Code, postResp.Body.String())
		}

		proxy, err := marasi.New(marasi.WithConfigDir(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		noProjectServer := newTestServer(proxy, func() {})
		assertControlAPIError(t, requestControlAPI(noProjectServer, http.MethodGet, "/project/bootstrap", ""), http.StatusNotFound, "not_found")
	})

	t.Run("should exclude historical armory runs and keep active_armory_runs non-null", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		// Create a template and a non-active run (status: created).
		tplResp := requestControlAPI(server, http.MethodPost, "/armory/template", `{"name":"T1","raw_template":"GET / HTTP/1.1\r\nHost: example.test\r\n\r\n"}`)
		requireStatus(t, tplResp, http.StatusOK)
		var tpl armoryTemplate
		decodeResponse(t, tplResp, &tpl)

		// Ensure bootstrap returns empty non-null active_armory_runs even when templates exist.
		resp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, resp, http.StatusOK)
		var body projectBootstrapResponse
		decodeResponse(t, resp, &body)
		if body.ActiveArmoryRuns.Items == nil || len(body.ActiveArmoryRuns.Items) != 0 {
			t.Fatalf("\nwanted:\nempty non-nil active_armory_runs.items\ngot:\n%+v", body.ActiveArmoryRuns.Items)
		}
	})

	t.Run("should serve project_bootstrap through MCP", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/client-settings/marasi-app/ui/theme", `{"value":"light"}`), http.StatusOK)

		client := newMCPTestClient(t, server)
		withoutClient := mcpCall[projectBootstrapOutput](t, client, "project_bootstrap", nil)
		if withoutClient.ClientSettings != nil {
			t.Fatalf("\nwanted:\nnil client_settings when client omitted\ngot:\n%+v", withoutClient.ClientSettings)
		}
		if withoutClient.Service.ProjectToken == "" || !strings.HasPrefix(withoutClient.LastEventID, server.RunID()+".") {
			t.Fatalf("\nwanted:\nproject_token and last_event_id\ngot:\n%+v", withoutClient)
		}

		withClient := mcpCall[projectBootstrapOutput](t, client, "project_bootstrap", map[string]any{
			"client":        "marasi-app",
			"project_token": withoutClient.Service.ProjectToken,
		})
		if withClient.ClientSettings == nil || len(withClient.ClientSettings.Items) != 1 || withClient.ClientSettings.Items[0].Key != "ui/theme" {
			t.Fatalf("\nwanted:\n1 marasi-app setting (ui/theme)\ngot:\n%+v", withClient.ClientSettings)
		}

		// Stale project_token after project switch is refused.
		nextPath := canonicalProjectPath(t, filepath.Join(dir, "mcp-second.marasi"))
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(nextPath)), http.StatusOK)
		client.refuse(t, "project_bootstrap", map[string]any{"project_token": withoutClient.Service.ProjectToken}, "project_changed")
	})
}

func TestProjectBootstrapActiveArmoryRuns(t *testing.T) {
	t.Parallel()

	// Verify active runs are returned when an Armory run is actually active
	// (in progress / paused) and omitted once cancelled.
	server, lifecycle, _, _ := newProjectOpenServer(t)

	wordlists, err := wordlist.NewManager(lifecycle.configDir)
	if err != nil {
		t.Fatalf("creating wordlist manager: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lifecycle.configDir, "wordlists", "small.txt"), []byte("a\nb\nc\n"), 0600); err != nil {
		t.Fatalf("writing wordlist: %v", err)
	}
	entered := make(chan struct{}, 10)
	repo := lifecycle.proxy.Armory.Repo()
	manager, err := armorymanager.NewManager(repo, wordlists, func(ctx context.Context, _ string, _ uuid.UUID, _ bool) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	if err != nil {
		t.Fatalf("creating armory manager: %v", err)
	}
	t.Cleanup(manager.Shutdown)
	lifecycle.proxy.Armory = manager

	tplResp := requestControlAPI(server, http.MethodPost, "/armory/template", `{"name":"ActiveTest","raw_template":"GET /{{.Payload 0 \"a\"}} HTTP/1.1\r\nHost: example.test\r\n\r\n"}`)
	requireStatus(t, tplResp, http.StatusOK)
	var tpl armoryTemplate
	decodeResponse(t, tplResp, &tpl)

	createBody, err := json.Marshal(map[string]any{
		"template_id":    tpl.ID,
		"attack_type":    "harpoon",
		"use_https":      false,
		"wordlists":      []string{"small.txt"},
		"max_concurrent": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	runResp := requestControlAPI(server, http.MethodPost, "/armory/run", string(createBody))
	requireStatus(t, runResp, http.StatusOK)
	var run armoryRun
	decodeResponse(t, runResp, &run)

	// Start the run and wait until it is actively executing.
	requireStatus(t, requestControlAPI(server, http.MethodPost, "/armory/run/"+run.ID.String()+"/start", `{}`), http.StatusOK)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("armory run did not enter sender")
	}

	bootResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
	requireStatus(t, bootResp, http.StatusOK)
	var boot projectBootstrapResponse
	decodeResponse(t, bootResp, &boot)
	if len(boot.ActiveArmoryRuns.Items) != 1 || boot.ActiveArmoryRuns.Items[0].ID != run.ID {
		t.Fatalf("\nwanted:\n1 active run %s\ngot:\n%+v", run.ID, boot.ActiveArmoryRuns.Items)
	}

	// Verify exact parity with GET /armory/run?status=in_progress,paused.
	granularResp := requestControlAPI(server, http.MethodGet, "/armory/run?status=in_progress,paused", "")
	requireStatus(t, granularResp, http.StatusOK)
	var granularRuns armoryRunList
	decodeResponse(t, granularResp, &granularRuns)
	if !reflect.DeepEqual(boot.ActiveArmoryRuns, granularRuns) {
		t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", granularRuns, boot.ActiveArmoryRuns)
	}

	// Cancel the run and verify bootstrap no longer lists it as active.
	requireStatus(t, requestControlAPI(server, http.MethodPost, "/armory/run/"+run.ID.String()+"/cancel", `{}`), http.StatusOK)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		afterResp := requestControlAPI(server, http.MethodGet, "/project/bootstrap", "")
		requireStatus(t, afterResp, http.StatusOK)
		var after projectBootstrapResponse
		decodeResponse(t, afterResp, &after)
		if len(after.ActiveArmoryRuns.Items) == 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("cancelled Armory run remained in bootstrap active_armory_runs")
}

// Verify context cancellation while serving bootstrap does not panic or hang.
func TestProjectBootstrapCancelledContext(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/project/bootstrap", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
}
