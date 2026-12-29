package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tfkr-ae/marasi/domain"
)

func TestMCPWorkshopSnippetTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	for _, prefix := range []string{"workshop_snippet", "workshop_library_snippet"} {
		// change adds the token, which every change but a new library snippet takes.
		change := func(fields map[string]any) map[string]any {
			fields["project_token"] = token
			return fields
		}
		create := change
		if prefix == "workshop_library_snippet" {
			create = func(fields map[string]any) map[string]any { return fields }
		}

		t.Run("should create, list, read, update and delete with "+prefix, func(t *testing.T) {
			if list := mcpCall[workshopSnippetListResponse](t, client, prefix+"_list", nil); len(list.Items) != 0 {
				t.Fatalf("\nwanted:\nno snippets\ngot:\n%+v", list.Items)
			}
			script := mcpCall[domain.WorkshopSnippet](t, client, prefix+"_create", create(map[string]any{"name": "Sum", "kind": "script", "code": "return 1 < 2"}))
			hook := mcpCall[domain.WorkshopSnippet](t, client, prefix+"_create", create(map[string]any{"name": "Tag", "kind": "hook", "code": "return {}"}))
			hooks := mcpCall[workshopSnippetListResponse](t, client, prefix+"_list", map[string]any{"kind": "hook"})
			if len(hooks.Items) != 1 || hooks.Items[0].ID != hook.ID {
				t.Fatalf("\nwanted:\nonly %s\ngot:\n%+v", hook.ID, hooks.Items)
			}
			updated := mcpCall[domain.WorkshopSnippet](t, client, prefix+"_update", change(map[string]any{"id": script.ID, "code": "return 3", "name": nil}))
			if updated.Code != "return 3" || updated.Name != "Sum" || updated.Kind != domain.WorkshopSnippetKindScript {
				t.Fatalf("\nwanted:\nSum with new code\ngot:\n%+v", updated)
			}
			if got := mcpCall[domain.WorkshopSnippet](t, client, prefix+"_get", map[string]any{"id": script.ID}); got != updated {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", updated, got)
			}
			deleted := mcpCall[workshopSnippetDeletedResponse](t, client, prefix+"_delete", change(map[string]any{"id": script.ID}))
			if deleted.ID != script.ID {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", script.ID, deleted.ID)
			}
			client.refuse(t, prefix+"_get", map[string]any{"id": script.ID}, "not_found")
			client.refuse(t, prefix+"_update", change(map[string]any{"id": hook.ID}), "invalid_workshop_request")
			client.refuse(t, prefix+"_create", create(map[string]any{"name": " ", "kind": "script", "code": ""}), "invalid_workshop_request")
			client.refuse(t, prefix+"_create", create(map[string]any{"name": "x", "kind": "macro", "code": ""}), "invalid_arguments")
		})
	}

	t.Run("should require the open project's token to change a library snippet, which can detach its Bench hook", func(t *testing.T) {
		hook := mcpCall[domain.WorkshopSnippet](t, client, "workshop_library_snippet_create", map[string]any{"name": "Attached", "kind": "hook", "code": "return { request = function(req) end }"})
		client.call(t, "workshop_hook_attach", map[string]any{"snippet_id": hook.ID, "scope": "library", "project_token": token})
		for name, fields := range map[string]map[string]any{
			"workshop_library_snippet_update": {"id": hook.ID, "kind": "script"},
			"workshop_library_snippet_delete": {"id": hook.ID},
		} {
			client.refuse(t, name, fields, "invalid_arguments")
			fields["project_token"] = "stale.0"
			client.refuse(t, name, fields, "project_changed")
		}
		if got := mcpCall[workshopHookStatusResponse](t, client, "workshop_hook_status", nil); got.Status == domain.WorkshopHookStatusDetached {
			t.Fatalf("\nwanted:\nthe hook still attached\ngot:\n%+v", got)
		}
		stale := map[string]string{projectTokenHeader: "stale.0"}
		route := "/workshop/library/snippets/" + hook.ID.String()
		if got := requestControlAPIWithHeaders(server, http.MethodPut, route, `{"name":"Renamed"}`, stale); got.Code != http.StatusOK {
			t.Fatalf("\nwanted:\nthe route to ignore a client's token\ngot:\n%d %s", got.Code, got.Body)
		}
		if got := requestControlAPIWithHeaders(server, http.MethodDelete, route, "", stale); got.Code != http.StatusOK {
			t.Fatalf("\nwanted:\nthe route to ignore a client's token\ngot:\n%d %s", got.Code, got.Body)
		}
	})

	t.Run("should require the open project's token to change its snippets", func(t *testing.T) {
		for name, fields := range map[string]map[string]any{
			"workshop_snippet_create": {"name": "n", "kind": "script", "code": ""},
			"workshop_snippet_update": {"id": uuid.New(), "name": "n"},
			"workshop_snippet_delete": {"id": uuid.New()},
		} {
			client.refuse(t, name, fields, "invalid_arguments")
			fields["project_token"] = "stale.0"
			client.refuse(t, name, fields, "project_changed")
		}
		client.refuse(t, "workshop_snippet_list", map[string]any{"project_token": "stale.0"}, "project_changed")
	})
}

func TestMCPWorkshopRunTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	run := func(t *testing.T, fields map[string]any) domain.WorkshopRun {
		t.Helper()
		fields["project_token"] = token
		return mcpCall[workshopRunResponse](t, client, "workshop_run", fields).Run
	}

	t.Run("should return any JSON result, the logs and the error of a script", func(t *testing.T) {
		got := run(t, map[string]any{"code": `print("hi"); marasi:log("careful", "WARN"); return { sum = 1 + 2 }`, "snippet_name": "Sum"})
		if got.Status != domain.WorkshopRunStatusOK || got.SnippetName != "Sum" || fmt.Sprint(got.Result) != "map[sum:3]" || len(got.Logs) < 1 || got.Logs[0].Text != "hi" {
			t.Fatalf("\nwanted:\nok with sum 3 and the log hi\ngot:\n%+v", got)
		}
		for _, code := range []string{`return nil`, `return "text"`, `return 1.5`, `return false`} {
			if got := run(t, map[string]any{"code": code}); got.Status != domain.WorkshopRunStatusOK {
				t.Fatalf("\nwanted:\n%s to end ok\ngot:\n%+v", code, got)
			}
		}
		if got := run(t, map[string]any{"code": `error("boom")`}); got.Status != domain.WorkshopRunStatusError || !strings.Contains(got.Error, "boom") {
			t.Fatalf("\nwanted:\nstatus error with boom\ngot:\n%+v", got)
		}
		if got := run(t, map[string]any{"code": `while true do end`, "timeout_ms": 50}); !strings.Contains(got.Error, "timed out") {
			t.Fatalf("\nwanted:\na timeout\ngot:\n%+v", got)
		}
	})

	t.Run("should describe the log of a failed send_async callback", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer origin.Close()
		got := run(t, map[string]any{"code": `
			local builder = marasi:request_builder()
			builder:set_method("GET")
			builder:set_url("` + origin.URL + `")
			builder:send_async(function() error("late") end)`})
		if len(got.Logs) != 1 || !strings.Contains(got.Logs[0].Text, "late") {
			t.Fatalf("\nwanted:\nthe callback's error in the log\ngot:\n%+v", got)
		}
	})

	t.Run("should run a library snippet, and refuse a hook", func(t *testing.T) {
		script := mcpCall[domain.WorkshopSnippet](t, client, "workshop_library_snippet_create", map[string]any{"name": "Lib", "kind": "script", "code": "return 42"})
		if got := run(t, map[string]any{"snippet_id": script.ID, "scope": "library"}); got.Result != float64(42) || got.SnippetID == nil || *got.SnippetID != script.ID {
			t.Fatalf("\nwanted:\n42 from %s\ngot:\n%+v", script.ID, got)
		}
		hook := mcpCall[domain.WorkshopSnippet](t, client, "workshop_library_snippet_create", map[string]any{"name": "Hook", "kind": "hook", "code": "return {}"})
		client.refuse(t, "workshop_run", map[string]any{"snippet_id": hook.ID, "scope": "library", "project_token": token}, "invalid_workshop_request")
		client.refuse(t, "workshop_run", map[string]any{"project_token": token}, "invalid_workshop_request")
	})

	t.Run("should stop a run by the id it was started with", func(t *testing.T) {
		id := uuid.New()
		ended := make(chan domain.WorkshopRunStatus, 1)
		go func() {
			result, err := client.session.CallTool(context.Background(), mcpWorkshopRunParams(id, token))
			if err != nil {
				ended <- domain.WorkshopRunStatus(err.Error())
				return
			}
			var out workshopRunResponse
			encoded, _ := json.Marshal(result.StructuredContent)
			_ = json.Unmarshal(encoded, &out)
			ended <- out.Run.Status
		}()
		waitForWorkshopRun(t, server, id)
		stop := mcpCall[workshopRunStopResponse](t, client, "workshop_run_stop", map[string]any{"id": id, "project_token": token})
		if stop.ID != id || stop.Status != "stopping" {
			t.Fatalf("\nwanted:\n%s stopping\ngot:\n%+v", id, stop)
		}
		if status := <-ended; status != domain.WorkshopRunStatusStopped {
			t.Fatalf("\nwanted:\nstopped\ngot:\n%s", status)
		}
		client.refuse(t, "workshop_run_stop", map[string]any{"id": id, "project_token": token}, "not_found")
	})

	for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
		t.Run("should stop the script when a client of "+version+" cancels the call", func(t *testing.T) {
			service := httptest.NewServer(server)
			defer service.Close()
			id := uuid.New()
			arguments, err := json.Marshal(mcpWorkshopRunParams(id, token).Arguments)
			if err != nil {
				t.Fatal(err)
			}
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			request := rawMCPCall(t, ctx, service.URL+mcpPath, version, "workshop_run", string(arguments))
			done := make(chan struct{})
			go func() {
				defer close(done)
				if response, err := service.Client().Do(request); err == nil {
					_, _ = io.Copy(io.Discard, response.Body)
					response.Body.Close()
				}
			}()
			waitForWorkshopRun(t, server, id)
			leave()
			<-done
			deadline := time.Now().Add(10 * time.Second)
			for {
				for _, item := range mcpCall[workshopRunListResponse](t, client, "workshop_history_runs", nil).Items {
					if item.ID != id {
						continue
					}
					if item.Status != domain.WorkshopRunStatusStopped {
						t.Fatalf("\nwanted:\nstopped\ngot:\n%+v", item)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("\nwanted:\nthe stopped run in the history\ngot:\nnone")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}

	t.Run("should list and clear the run history", func(t *testing.T) {
		run(t, map[string]any{"code": "return 1"})
		last := run(t, map[string]any{"code": "return 2"})
		list := mcpCall[workshopRunListResponse](t, client, "workshop_history_runs", map[string]any{"limit": 1})
		if len(list.Items) != 1 || list.Items[0].ID != last.ID {
			t.Fatalf("\nwanted:\nonly %s\ngot:\n%+v", last.ID, list.Items)
		}
		client.refuse(t, "workshop_history_runs", map[string]any{"limit": 101}, "invalid_workshop_request")
		if cleared := mcpCall[workshopClearedResponse](t, client, "workshop_history_runs_clear", map[string]any{"project_token": token}); cleared.Deleted < 2 {
			t.Fatalf("\nwanted:\nat least 2 deleted\ngot:\n%d", cleared.Deleted)
		}
		if list := mcpCall[workshopRunListResponse](t, client, "workshop_history_runs", nil); len(list.Items) != 0 {
			t.Fatalf("\nwanted:\nno runs\ngot:\n%+v", list.Items)
		}
	})

	t.Run("should require the open project's token to run, stop and clear", func(t *testing.T) {
		for name, fields := range map[string]map[string]any{
			"workshop_run":                {"code": "return 1"},
			"workshop_run_stop":           {"id": uuid.New()},
			"workshop_history_runs_clear": {},
		} {
			client.refuse(t, name, fields, "invalid_arguments")
			fields["project_token"] = "stale.0"
			client.refuse(t, name, fields, "project_changed")
		}
	})
}

func TestMCPWorkshopHookTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, dir, current := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	status := func(t *testing.T) workshopHookStatusResponse {
		t.Helper()
		return mcpCall[workshopHookStatusResponse](t, client, "workshop_hook_status", nil)
	}
	const code = `return { request = function(req) end, response = function(res) end }`

	t.Run("should attach, report, detach and list a hook", func(t *testing.T) {
		if got := status(t); got.Status != domain.WorkshopHookStatusDetached {
			t.Fatalf("\nwanted:\ndetached\ngot:\n%+v", got)
		}
		snippet := mcpCall[domain.WorkshopSnippet](t, client, "workshop_snippet_create", map[string]any{"name": "Tag", "kind": "hook", "code": code, "project_token": token})
		attached := mcpCall[workshopHookStatusResponse](t, client, "workshop_hook_attach", map[string]any{"snippet_id": snippet.ID, "project_token": token})
		if attached.Status != domain.WorkshopHookStatusAttached || attached.SnippetName != "Tag" || len(attached.Hooks) != 2 || attached.Session == nil {
			t.Fatalf("\nwanted:\nTag attached with 2 hooks and a session\ngot:\n%+v", attached)
		}

		// A hook that does not compile leaves the attached one running.
		client.refuse(t, "workshop_hook_attach", map[string]any{"code": "return {", "project_token": token}, "lua_error")
		if got := status(t); got.Session == nil || got.Session.ID != attached.Session.ID {
			t.Fatalf("\nwanted:\nsession %s still attached\ngot:\n%+v", attached.Session.ID, got)
		}

		inline := mcpCall[workshopHookStatusResponse](t, client, "workshop_hook_attach", map[string]any{"code": code, "snippet_name": "draft", "project_token": token})
		if inline.SnippetID != nil || inline.SnippetName != "draft" {
			t.Fatalf("\nwanted:\nthe inline hook draft\ngot:\n%+v", inline)
		}
		detached := mcpCall[workshopHookStatusResponse](t, client, "workshop_hook_detach", map[string]any{"project_token": token})
		if detached.Status != domain.WorkshopHookStatusDetached || detached.Session == nil || detached.Session.DetachedAt == nil {
			t.Fatalf("\nwanted:\nthe closed session\ngot:\n%+v", detached)
		}

		sessions := mcpCall[workshopHookSessionListResponse](t, client, "workshop_history_hooks", map[string]any{"limit": 50})
		if len(sessions.Items) != 2 || sessions.Items[0].ID != inline.Session.ID {
			t.Fatalf("\nwanted:\n2 sessions, %s first\ngot:\n%+v", inline.Session.ID, sessions.Items)
		}
		client.refuse(t, "workshop_history_hooks", map[string]any{"limit": 51}, "invalid_workshop_request")
		if cleared := mcpCall[workshopClearedResponse](t, client, "workshop_history_hooks_clear", map[string]any{"project_token": token}); cleared.Deleted != 2 {
			t.Fatalf("\nwanted:\n2 deleted\ngot:\n%d", cleared.Deleted)
		}
		if sessions := mcpCall[workshopHookSessionListResponse](t, client, "workshop_history_hooks", nil); len(sessions.Items) != 0 {
			t.Fatalf("\nwanted:\nno sessions\ngot:\n%+v", sessions.Items)
		}
	})

	t.Run("should require the open project's token to attach, detach and clear", func(t *testing.T) {
		for name, fields := range map[string]map[string]any{
			"workshop_hook_attach":         {"code": code},
			"workshop_hook_detach":         {},
			"workshop_history_hooks_clear": {},
		} {
			client.refuse(t, name, fields, "invalid_arguments")
			fields["project_token"] = "stale.0"
			client.refuse(t, name, fields, "project_changed")
		}
	})

	t.Run("should report the code of a hook the project came with, which waits for trust", func(t *testing.T) {
		snippet := mcpCall[domain.WorkshopSnippet](t, client, "workshop_snippet_create", map[string]any{"name": "shared", "kind": "hook", "code": code, "project_token": token})
		repo, err := server.proxy.GetWorkshopRepo()
		if err != nil {
			t.Fatal(err)
		}
		// Active without having been attached on this machine, as in a
		// project from someone else.
		if err := repo.SetActiveWorkshopHookSnippet(context.Background(), &snippet.ID); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{filepath.Join(dir, "other.marasi"), current} {
			if err := lifecycle.Open(context.Background(), path); err != nil {
				t.Fatalf("opening %s: %v", path, err)
			}
		}
		if got := status(t); got.Status != domain.WorkshopHookStatusUntrustedPending || got.Code != code || got.Session != nil {
			t.Fatalf("\nwanted:\nuntrusted_pending with its code and no session\ngot:\n%+v", got)
		}
	})
}

// mcpWorkshopRunParams calls workshop_run with a script that outlasts the
// test unless it is stopped.
func mcpWorkshopRunParams(id uuid.UUID, token string) *mcp.CallToolParams {
	return &mcp.CallToolParams{Name: "workshop_run", Arguments: map[string]any{
		"id": id, "code": "while true do end", "timeout_ms": 60000, "project_token": token,
	}}
}

// waitForWorkshopRun waits until the script run id executes.
func waitForWorkshopRun(t *testing.T, server *Server, id uuid.UUID) {
	t.Helper()
	runs := server.projects.openProject().workshopRuns
	deadline := time.Now().Add(10 * time.Second)
	for {
		runs.mu.Lock()
		_, active := runs.active[id]
		runs.mu.Unlock()
		if active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("\nwanted:\nrun %s active\ngot:\nnot started", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
