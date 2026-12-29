package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestWorkshopSnippetsCRUD(t *testing.T) {
	t.Parallel()

	t.Run("should manage project and library snippets with identical contract, project token enforcement, and SSE events", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		sub := server.events.subscribe()
		t.Cleanup(func() { server.events.unsubscribe(sub) })

		// Project snippet route must enforce X-Marasi-Project-Token.
		badTokenReq := httptest.NewRequest(http.MethodGet, "/workshop/snippets", nil)
		badTokenReq.Header.Set("X-Marasi-Project-Token", "stale.999")
		badTokenRec := httptest.NewRecorder()
		server.ServeHTTP(badTokenRec, badTokenReq)
		if badTokenRec.Code != http.StatusConflict || !strings.Contains(badTokenRec.Body.String(), "project_changed") {
			t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", badTokenRec.Code, badTokenRec.Body.String())
		}

		// Create project snippet and verify SSE workshop.snippet.created.
		createResp := requestControlAPI(server, http.MethodPost, "/workshop/snippets", `{"name":"List hosts","kind":"script","code":"return { count = 1 }"}`)
		requireStatus(t, createResp, http.StatusOK)
		var projSnippet domain.WorkshopSnippet
		decodeResponse(t, createResp, &projSnippet)
		if projSnippet.ID == uuid.Nil || projSnippet.Name != "List hosts" || projSnippet.Kind != domain.WorkshopSnippetKindScript {
			t.Fatalf("\nwanted:\nvalid project snippet\ngot:\n%+v", projSnippet)
		}
		ev := awaitTrafficEvent(t, sub, "workshop.snippet.created", func(m map[string]any) bool { return m["scope"] == "project" })
		if ev["scope"] != "project" {
			t.Fatalf("\nwanted:\nproject scope event\ngot:\n%+v", ev)
		}

		// Create library snippet and confirm same JSON keys as project snippet.
		libCreate := requestControlAPI(server, http.MethodPost, "/workshop/library/snippets", `{"name":"Reusable hook","kind":"hook","code":"return { request = function(req) end }"}`)
		requireStatus(t, libCreate, http.StatusOK)
		var libSnippet domain.WorkshopSnippet
		decodeResponse(t, libCreate, &libSnippet)
		if libSnippet.ID == uuid.Nil || libSnippet.Kind != domain.WorkshopSnippetKindHook {
			t.Fatalf("\nwanted:\nvalid library hook snippet\ngot:\n%+v", libSnippet)
		}
		_ = awaitTrafficEvent(t, sub, "workshop.snippet.created", func(m map[string]any) bool { return m["scope"] == "library" })

		// List & kind filter on both scopes.
		projListResp := requestControlAPI(server, http.MethodGet, "/workshop/snippets?kind=script", "")
		requireStatus(t, projListResp, http.StatusOK)
		var listDTO workshopSnippetListResponse
		decodeResponse(t, projListResp, &listDTO)
		if len(listDTO.Items) != 1 || listDTO.Items[0].ID != projSnippet.ID {
			t.Fatalf("\nwanted:\n1 script project snippet\ngot:\n%+v", listDTO.Items)
		}

		libListResp := requestControlAPI(server, http.MethodGet, "/workshop/library/snippets?kind=hook", "")
		requireStatus(t, libListResp, http.StatusOK)
		decodeResponse(t, libListResp, &listDTO)
		if len(listDTO.Items) != 1 || listDTO.Items[0].ID != libSnippet.ID {
			t.Fatalf("\nwanted:\n1 hook library snippet\ngot:\n%+v", listDTO.Items)
		}

		// Update project snippet and verify SSE workshop.snippet.updated.
		updResp := requestControlAPI(server, http.MethodPut, "/workshop/snippets/"+projSnippet.ID.String(), `{"name":"List hosts v2","code":"return { count = 2 }"}`)
		requireStatus(t, updResp, http.StatusOK)
		decodeResponse(t, updResp, &projSnippet)
		if projSnippet.Name != "List hosts v2" || projSnippet.Code != "return { count = 2 }" {
			t.Fatalf("\nwanted:\nupdated project snippet\ngot:\n%+v", projSnippet)
		}
		_ = awaitTrafficEvent(t, sub, "workshop.snippet.updated", func(m map[string]any) bool { return m["scope"] == "project" })

		// Update library snippet.
		libUpd := requestControlAPI(server, http.MethodPut, "/workshop/library/snippets/"+libSnippet.ID.String(), `{"name":"Reusable hook v2"}`)
		requireStatus(t, libUpd, http.StatusOK)
		_ = awaitTrafficEvent(t, sub, "workshop.snippet.updated", func(m map[string]any) bool { return m["scope"] == "library" })

		// Delete both and verify workshop.snippet.deleted.
		delProj := requestControlAPI(server, http.MethodDelete, "/workshop/snippets/"+projSnippet.ID.String(), "")
		requireStatus(t, delProj, http.StatusOK)
		_ = awaitTrafficEvent(t, sub, "workshop.snippet.deleted", func(m map[string]any) bool { return m["scope"] == "project" })

		delLib := requestControlAPI(server, http.MethodDelete, "/workshop/library/snippets/"+libSnippet.ID.String(), "")
		requireStatus(t, delLib, http.StatusOK)
		_ = awaitTrafficEvent(t, sub, "workshop.snippet.deleted", func(m map[string]any) bool { return m["scope"] == "library" })

		getMissing := requestControlAPI(server, http.MethodGet, "/workshop/snippets/"+projSnippet.ID.String(), "")
		requireStatus(t, getMissing, http.StatusNotFound)
	})
}

func TestWorkshopScriptRunsAndHistory(t *testing.T) {
	t.Parallel()

	t.Run("should execute Lua script with full project and network access, capture logs and JSON result, and emit workshop.run.completed", func(t *testing.T) {
		server, _, proxyAddr, sub := startHooksPipelineHarness(t, false)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"hello":"from-origin"}`)
		}))
		t.Cleanup(origin.Close)

		// Verify network access works through proxy.Client as well as logbook/project APIs.
		_ = proxyAddr
		script := `
			print("starting script")
			marasi:log("via marasi log", "WARN")
			local tc = marasi:logbook():create_test_case({
				title = "Workshop TC",
				category = "Testing",
				description = "Created from Bench script"
			})
			local builder = marasi:request_builder()
			builder:set_method("GET")
			builder:set_url("` + origin.URL + `/probe")
			local resp = builder:send()
			return {
				test_case_id = tc.id,
				status = resp:status_code(),
				body = resp:body(),
				upper = marasi.strings:upper("bench")
			}
		`
		body, _ := json.Marshal(map[string]any{"code": script, "snippet_name": "Probe Origin"})
		resp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(body))
		requireStatus(t, resp, http.StatusOK)

		var out workshopRunResponse
		decodeResponse(t, resp, &out)
		if out.Run.Status != domain.WorkshopRunStatusOK {
			t.Fatalf("\nwanted:\nstatus ok\ngot:\n%+v", out.Run)
		}
		if out.Run.SnippetName != "Probe Origin" || out.Run.Scope != domain.WorkshopScopeProject {
			t.Fatalf("\nwanted:\nsnippet_name Probe Origin scope project\ngot:\n%+v", out.Run)
		}
		resMap, ok := out.Run.Result.(map[string]any)
		if !ok || resMap["upper"] != "BENCH" || resMap["status"] != float64(200) || resMap["test_case_id"] == "" {
			t.Fatalf("\nwanted:\nresult with upper=BENCH, status=200, test_case_id\ngot:\n%#v", out.Run.Result)
		}
		if len(out.Run.Logs) < 2 {
			t.Fatalf("\nwanted:\nat least 2 captured logs (print + marasi:log)\ngot:\n%+v", out.Run.Logs)
		}
		_ = awaitTrafficEvent(t, sub, "workshop.run.completed", func(m map[string]any) bool {
			r, _ := m["run"].(map[string]any)
			return r != nil && r["id"] == out.Run.ID.String()
		})
	})

	t.Run("should cancel a running script via POST /workshop/run/{id}/stop and persist stopped status", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		runID := uuid.Must(uuid.NewV7())
		payload, _ := json.Marshal(map[string]any{
			"id":   runID.String(),
			"code": `marasi.utils:sleep(10000); return { done = true }`,
		})

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- requestControlAPI(server, http.MethodPost, "/workshop/run", string(payload))
		}()

		// Wait until the run is registered and stop it concurrently.
		deadline := time.Now().Add(5 * time.Second)
		stopped := false
		for time.Now().Before(deadline) {
			stopResp := requestControlAPI(server, http.MethodPost, "/workshop/run/"+runID.String()+"/stop", `{}`)
			if stopResp.Code == http.StatusOK {
				stopped = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !stopped {
			t.Fatal("\nwanted:\n200 OK from POST /workshop/run/{id}/stop\ngot:\nnever became active")
		}

		runResp := <-done
		requireStatus(t, runResp, http.StatusOK)
		var out workshopRunResponse
		decodeResponse(t, runResp, &out)
		if out.Run.Status != domain.WorkshopRunStatusStopped {
			t.Fatalf("\nwanted:\nstatus stopped\ngot:\n%+v", out.Run)
		}
	})

	t.Run("should time out long-running scripts and persist error status", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		payload, _ := json.Marshal(map[string]any{
			"code":       `while true do end`,
			"timeout_ms": 150,
		})
		resp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(payload))
		requireStatus(t, resp, http.StatusOK)

		var out workshopRunResponse
		decodeResponse(t, resp, &out)
		if out.Run.Status != domain.WorkshopRunStatusError || !strings.Contains(out.Run.Error, "timed out") {
			t.Fatalf("\nwanted:\nerror status with timeout message\ngot:\n%+v", out.Run)
		}
	})

	t.Run("should run saved project and library snippets, prune history to 100 runs, and clear history", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		libResp := requestControlAPI(server, http.MethodPost, "/workshop/library/snippets", `{"name":"Lib Calc","kind":"script","code":"return 40 + 2"}`)
		requireStatus(t, libResp, http.StatusOK)
		var libSnippet domain.WorkshopSnippet
		decodeResponse(t, libResp, &libSnippet)

		runLibPayload, _ := json.Marshal(map[string]any{
			"snippet_id": libSnippet.ID.String(),
			"scope":      "library",
		})
		runResp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(runLibPayload))
		requireStatus(t, runResp, http.StatusOK)
		var out workshopRunResponse
		decodeResponse(t, runResp, &out)
		if out.Run.Status != domain.WorkshopRunStatusOK || out.Run.Result != float64(42) || out.Run.Scope != domain.WorkshopScopeLibrary {
			t.Fatalf("\nwanted:\nlibrary snippet result 42\ngot:\n%+v", out.Run)
		}

		// Insert 102 total runs (via repo + HTTP) to verify 100-row pruning quickly.
		repo, err := server.proxy.GetWorkshopRepo()
		if err != nil {
			t.Fatalf("\nwanted:\nworkshop repo\ngot:\n%v", err)
		}
		base := time.Now().UTC().Add(-time.Hour)
		for i := range 101 {
			if err := repo.InsertWorkshopRun(context.Background(), &domain.WorkshopRun{
				ID:           uuid.Must(uuid.NewV7()),
				SnippetName:  "batch",
				Scope:        domain.WorkshopScopeProject,
				CodeSnapshot: "return 1",
				Status:       domain.WorkshopRunStatusOK,
				Result:       i,
				Logs:         []domain.WorkshopLogEntry{},
				StartedAt:    base.Add(time.Duration(i) * time.Second),
			}, domain.MaxWorkshopRunHistory); err != nil {
				t.Fatalf("\nwanted:\ninserted run %d\ngot:\n%v", i, err)
			}
		}

		runsResp := requestControlAPI(server, http.MethodGet, "/workshop/runs", "")
		requireStatus(t, runsResp, http.StatusOK)
		var list workshopRunListResponse
		decodeResponse(t, runsResp, &list)
		if len(list.Items) != domain.MaxWorkshopRunHistory {
			t.Fatalf("\nwanted:\n%d runs after pruning\ngot:\n%d", domain.MaxWorkshopRunHistory, len(list.Items))
		}

		clearResp := requestControlAPI(server, http.MethodDelete, "/workshop/runs", "")
		requireStatus(t, clearResp, http.StatusOK)
		var cleared workshopClearedResponse
		decodeResponse(t, clearResp, &cleared)
		if cleared.Deleted != domain.MaxWorkshopRunHistory {
			t.Fatalf("\nwanted:\n%d deleted\ngot:\n%d", domain.MaxWorkshopRunHistory, cleared.Deleted)
		}

		emptyResp := requestControlAPI(server, http.MethodGet, "/workshop/runs", "")
		requireStatus(t, emptyResp, http.StatusOK)
		decodeResponse(t, emptyResp, &list)
		if len(list.Items) != 0 {
			t.Fatalf("\nwanted:\n0 runs after clear\ngot:\n%d", len(list.Items))
		}
	})

	t.Run("should run send_async callbacks to completion, reject hook snippets in run, and return 409 on duplicate run id", func(t *testing.T) {
		server, _, _, _ := startHooksPipelineHarness(t, false)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "async-pong")
		}))
		t.Cleanup(origin.Close)

		runID := uuid.Must(uuid.NewV7())
		script := `
			local builder = marasi:request_builder()
			builder:set_method("GET")
			builder:set_url("` + origin.URL + `/async")
			builder:send_async(function(resp, err)
				if err then
					print("async-err: " .. tostring(err))
				else
					print("async-ok: " .. resp:body())
				end
			end)
			return { queued = true }
		`
		body, _ := json.Marshal(map[string]any{"id": runID.String(), "code": script})
		resp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(body))
		requireStatus(t, resp, http.StatusOK)
		var out workshopRunResponse
		decodeResponse(t, resp, &out)
		if out.Run.Status != domain.WorkshopRunStatusOK {
			t.Fatalf("\nwanted:\nstatus ok\ngot:\n%+v", out.Run)
		}
		sawAsyncLog := false
		for _, entry := range out.Run.Logs {
			if strings.Contains(entry.Text, "async-ok: async-pong") {
				sawAsyncLog = true
			}
		}
		if !sawAsyncLog {
			t.Fatalf("\nwanted:\nsend_async callback log 'async-ok: async-pong'\ngot:\n%+v", out.Run.Logs)
		}

		// Reusing the same run ID must return 409 workshop_run_exists.
		dupResp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(body))
		if dupResp.Code != http.StatusConflict || !strings.Contains(dupResp.Body.String(), "workshop_run_exists") {
			t.Fatalf("\nwanted:\n409 workshop_run_exists\ngot:\n%d %s", dupResp.Code, dupResp.Body.String())
		}

		// Running a hook snippet ID (even with inline code) must return 400 invalid_workshop_request.
		hookCreate := requestControlAPI(server, http.MethodPost, "/workshop/snippets", `{"name":"H","kind":"hook","code":"return {}"}`)
		requireStatus(t, hookCreate, http.StatusOK)
		var hookSnip domain.WorkshopSnippet
		decodeResponse(t, hookCreate, &hookSnip)
		badRun, _ := json.Marshal(map[string]any{"snippet_id": hookSnip.ID.String(), "code": "return 1"})
		badResp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(badRun))
		if badResp.Code != http.StatusBadRequest || !strings.Contains(badResp.Body.String(), "invalid_workshop_request") {
			t.Fatalf("\nwanted:\n400 invalid_workshop_request for hook snippet\ngot:\n%d %s", badResp.Code, badResp.Body.String())
		}
	})
}
