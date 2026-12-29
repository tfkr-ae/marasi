package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
	"github.com/tfkr-ae/marasi/wordlist"
)

func TestWorkshopBenchHookLifecycleAndTrust(t *testing.T) {
	t.Parallel()

	t.Run("should attach, replace, mutate live proxied requests/responses, emit live-only workshop.hook.log, and detach", func(t *testing.T) {
		server, _, proxyAddr, sub := startHooksPipelineHarness(t, false)
		client := proxyHTTPClient(t, proxyAddr, nil, false)

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Seen-Hook", r.Header.Get("X-Bench-Injected"))
			_, _ = io.WriteString(w, "origin-body")
		}))
		t.Cleanup(origin.Close)

		// Initially detached.
		statusResp := requestControlAPI(server, http.MethodGet, "/workshop/hook", "")
		requireStatus(t, statusResp, http.StatusOK)
		var status workshopHookStatusResponse
		decodeResponse(t, statusResp, &status)
		if status.Status != domain.WorkshopHookStatusDetached {
			t.Fatalf("\nwanted:\ndetached\ngot:\n%+v", status)
		}

		// Create project hook snippet and attach it.
		hookCodeV1 := `
			return {
				request = function(req)
					print("bench request " .. req:path())
					req:headers():set("X-Bench-Injected", "v1")
				end,
				response = function(res)
					res:headers():set("X-Bench-Response", "tagged")
				end
			}
		`
		createBody, _ := json.Marshal(map[string]any{"name": "Tag Traffic", "kind": "hook", "code": hookCodeV1})
		createResp := requestControlAPI(server, http.MethodPost, "/workshop/snippets", string(createBody))
		requireStatus(t, createResp, http.StatusOK)
		var hookSnippet domain.WorkshopSnippet
		decodeResponse(t, createResp, &hookSnippet)

		attachBody, _ := json.Marshal(map[string]any{"snippet_id": hookSnippet.ID.String(), "scope": "project"})
		attachResp := requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(attachBody))
		requireStatus(t, attachResp, http.StatusOK)
		decodeResponse(t, attachResp, &status)
		if status.Status != domain.WorkshopHookStatusAttached || status.Session == nil || status.SnippetID == nil || *status.SnippetID != hookSnippet.ID {
			t.Fatalf("\nwanted:\nattached status with session\ngot:\n%+v", status)
		}
		sessionID := status.Session.ID

		// Proxied request must see the Bench hook mutation on both legs and emit live-only workshop.hook.log (seq == 0).
		res, err := client.Get(origin.URL + "/bench-test")
		if err != nil {
			t.Fatalf("\nwanted:\nproxied response\ngot:\n%v", err)
		}
		_, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()

		if got := res.Header.Get("X-Seen-Hook"); got != "v1" {
			t.Fatalf("\nwanted:\nX-Seen-Hook v1\ngot:\n%q", got)
		}
		if got := res.Header.Get("X-Bench-Response"); got != "tagged" {
			t.Fatalf("\nwanted:\nX-Bench-Response tagged\ngot:\n%q", got)
		}

		// Verify live-only workshop.hook.log SSE event has seq == 0 (never enters replay buffer).
		deadline := time.After(5 * time.Second)
		sawHookLog := false
		for !sawHookLog {
			select {
			case ev := <-sub.events:
				if ev.name != "workshop.hook.log" {
					continue
				}
				if ev.seq != 0 {
					t.Fatalf("\nwanted:\nlive-only seq=0 on workshop.hook.log\ngot:\nseq=%d", ev.seq)
				}
				if strings.Contains(string(ev.data), "bench request /bench-test") {
					sawHookLog = true
				}
			case <-deadline:
				t.Fatal("\nwanted:\nworkshop.hook.log SSE event\ngot:\ntimed out")
			}
		}

		// Cross-client GET /workshop/hook and GET /workshop/hook/sessions both report live hits and logs.
		statusResp = requestControlAPI(server, http.MethodGet, "/workshop/hook", "")
		requireStatus(t, statusResp, http.StatusOK)
		decodeResponse(t, statusResp, &status)
		if status.Session == nil || status.Session.Hits < 2 || len(status.Session.Logs) == 0 {
			t.Fatalf("\nwanted:\n>=2 hits (request + response) and logs\ngot:\n%+v", status.Session)
		}

		// Broken replacement attach must fail and leave v1 running untouched.
		brokenAttach, _ := json.Marshal(map[string]any{"code": `return { request = function(`})
		brokenResp := requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(brokenAttach))
		if brokenResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 on broken hook attach\ngot:\n%d %s", brokenResp.Code, brokenResp.Body.String())
		}

		// Replace with v2 inline hook.
		v2Attach, _ := json.Marshal(map[string]any{
			"code":         `return { request = function(req) req:headers():set("X-Bench-Injected", "v2") end }`,
			"snippet_name": "Inline v2",
		})
		v2Resp := requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(v2Attach))
		requireStatus(t, v2Resp, http.StatusOK)

		res2, err := client.Get(origin.URL + "/bench-v2")
		if err != nil {
			t.Fatalf("\nwanted:\nproxied v2 response\ngot:\n%v", err)
		}
		_, _ = io.ReadAll(res2.Body)
		_ = res2.Body.Close()
		if got := res2.Header.Get("X-Seen-Hook"); got != "v2" {
			t.Fatalf("\nwanted:\nX-Seen-Hook v2\ngot:\n%q", got)
		}

		// Detach stops mutating traffic and closes the session with detached_at.
		detachResp := requestControlAPI(server, http.MethodPost, "/workshop/hook/detach", `{}`)
		requireStatus(t, detachResp, http.StatusOK)
		decodeResponse(t, detachResp, &status)
		if status.Status != domain.WorkshopHookStatusDetached || status.Session == nil || status.Session.DetachedAt == nil {
			t.Fatalf("\nwanted:\ndetached status with closed session\ngot:\n%+v", status)
		}

		res3, err := client.Get(origin.URL + "/bench-after-detach")
		if err != nil {
			t.Fatalf("\nwanted:\nproxied post-detach response\ngot:\n%v", err)
		}
		_, _ = io.ReadAll(res3.Body)
		_ = res3.Body.Close()
		if got := res3.Header.Get("X-Seen-Hook"); got != "" {
			t.Fatalf("\nwanted:\nno injected header after detach\ngot:\n%q", got)
		}

		// Hook history lists both closed sessions, with v1's hits & logs persisted.
		sessionsResp := requestControlAPI(server, http.MethodGet, "/workshop/hook/sessions", "")
		requireStatus(t, sessionsResp, http.StatusOK)
		var sessList workshopHookSessionListResponse
		decodeResponse(t, sessionsResp, &sessList)
		if len(sessList.Items) != 2 {
			t.Fatalf("\nwanted:\n2 closed hook sessions\ngot:\n%d", len(sessList.Items))
		}
		var foundV1 *domain.WorkshopHookSession
		for i := range sessList.Items {
			if sessList.Items[i].ID == sessionID {
				foundV1 = &sessList.Items[i]
			}
		}
		if foundV1 == nil || foundV1.DetachedAt == nil || foundV1.Hits < 2 || len(foundV1.Logs) == 0 {
			t.Fatalf("\nwanted:\npersisted v1 session with detached_at, hits>=2, logs\ngot:\n%+v", foundV1)
		}
	})

	t.Run("should fail closed by dropping requests when a Bench hook exceeds its Hooks VM timeout", func(t *testing.T) {
		server, lifecycle, proxyAddr, _ := startHooksPipelineHarness(t, false)
		lifecycle.workshopHooksBudget = 100 * time.Millisecond
		client := proxyHTTPClient(t, proxyAddr, nil, false)

		originHit := false
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originHit = true
			_, _ = io.WriteString(w, "reached-origin")
		}))
		t.Cleanup(origin.Close)

		attachBody, _ := json.Marshal(map[string]any{
			"code": `return { request = function(req) while true do end end }`,
		})
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(attachBody)), http.StatusOK)

		res, err := client.Get(origin.URL + "/timeout-drop")
		if err != nil {
			t.Fatalf("\nwanted:\nempty 200 dropped response\ngot:\n%v", err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if originHit || len(body) != 0 {
			t.Fatalf("\nwanted:\nrequest dropped (origin not reached, empty body)\ngot:\noriginHit=%v body=%q", originHit, string(body))
		}

		// Session must record the error count.
		statusResp := requestControlAPI(server, http.MethodGet, "/workshop/hook", "")
		requireStatus(t, statusResp, http.StatusOK)
		var status workshopHookStatusResponse
		decodeResponse(t, statusResp, &status)
		if status.Session == nil || status.Session.Errors == 0 {
			t.Fatalf("\nwanted:\nsession errors >= 1\ngot:\n%+v", status.Session)
		}
	})

	t.Run("should auto-reattach trusted project and library hooks on reopen and quarantine untrusted shared/cloned hooks with zero execution", func(t *testing.T) {
		server, lifecycle, proxyAddr, sub := startHooksPipelineHarness(t, false)
		projectA := lifecycle.Path()
		projectB := filepath.Join(filepath.Dir(projectA), "other-project.marasi")
		client := proxyHTTPClient(t, proxyAddr, nil, false)

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Seen-Hook", r.Header.Get("X-Reattach"))
			_, _ = io.WriteString(w, "ok")
		}))
		t.Cleanup(origin.Close)

		// 1. Attach a project hook on projectA, switch to projectB, then reopen projectA -> auto-reattaches!
		projHookCode := `return { request = function(req) req:headers():set("X-Reattach", "project-hook") end }`
		createBody, _ := json.Marshal(map[string]any{"name": "Trusted Project Hook", "kind": "hook", "code": projHookCode})
		createResp := requestControlAPI(server, http.MethodPost, "/workshop/snippets", string(createBody))
		requireStatus(t, createResp, http.StatusOK)
		var projHook domain.WorkshopSnippet
		decodeResponse(t, createResp, &projHook)

		attachBody, _ := json.Marshal(map[string]any{"snippet_id": projHook.ID.String(), "scope": "project"})
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(attachBody)), http.StatusOK)

		if err := lifecycle.Open(context.Background(), projectB); err != nil {
			t.Fatalf("\nwanted:\nopen projectB\ngot:\n%v", err)
		}
		// projectB has no active hook.
		var status workshopHookStatusResponse
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/workshop/hook", ""), &status)
		if status.Status != domain.WorkshopHookStatusDetached {
			t.Fatalf("\nwanted:\ndetached on projectB\ngot:\n%+v", status)
		}

		// Reopen projectA on the SAME trusted machine -> auto-reattaches!
		if err := lifecycle.Open(context.Background(), projectA); err != nil {
			t.Fatalf("\nwanted:\nreopen projectA\ngot:\n%v", err)
		}
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/workshop/hook", ""), &status)
		if status.Status != domain.WorkshopHookStatusAttached || status.SnippetID == nil || *status.SnippetID != projHook.ID {
			t.Fatalf("\nwanted:\nauto-reattached project hook\ngot:\n%+v", status)
		}
		res, err := client.Get(origin.URL + "/reopened-project")
		if err != nil {
			t.Fatalf("\nwanted:\nproxied response\ngot:\n%v", err)
		}
		_, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.Header.Get("X-Seen-Hook") != "project-hook" {
			t.Fatalf("\nwanted:\nX-Seen-Hook project-hook after trusted reopen\ngot:\n%q", res.Header.Get("X-Seen-Hook"))
		}

		// 2. Copy projectA to a new path (simulating shared/cloned .marasi file) and open on a fresh server/machine.
		// First switch to projectB so projectA's lock and WAL are cleanly closed.
		if err := lifecycle.Open(context.Background(), projectB); err != nil {
			t.Fatalf("\nwanted:\nswitch to projectB\ngot:\n%v", err)
		}
		sharedPath := filepath.Join(t.TempDir(), "shared-foreign.marasi")
		rawProject, err := os.ReadFile(projectA)
		if err != nil {
			t.Fatalf("\nwanted:\nread projectA bytes\ngot:\n%v", err)
		}
		if err := os.WriteFile(sharedPath, rawProject, 0600); err != nil {
			t.Fatalf("\nwanted:\nwrite shared project copy\ngot:\n%v", err)
		}

		// Open sharedPath on the same instance (different canonical_path) AND check zero execution + workshop.hook.pending.
		if err := lifecycle.Open(context.Background(), sharedPath); err != nil {
			t.Fatalf("\nwanted:\nopen sharedPath\ngot:\n%v", err)
		}
		_ = awaitTrafficEvent(t, sub, "workshop.hook.pending", func(m map[string]any) bool {
			return m["status"] == string(domain.WorkshopHookStatusUntrustedPending)
		})
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/workshop/hook", ""), &status)
		if status.Status != domain.WorkshopHookStatusUntrustedPending || status.Code != projHookCode {
			t.Fatalf("\nwanted:\nuntrusted_pending with pending code for review\ngot:\n%+v", status)
		}
		if server.proxy.WorkshopHookRuntime() != nil {
			t.Fatal("\nwanted:\nnil WorkshopHookRuntime (zero Lua execution) for untrusted_pending\ngot:\nnon-nil runtime")
		}
		resUntrusted, err := client.Get(origin.URL + "/untrusted-check")
		if err != nil {
			t.Fatalf("\nwanted:\nproxied response\ngot:\n%v", err)
		}
		_, _ = io.ReadAll(resUntrusted.Body)
		_ = resUntrusted.Body.Close()
		if resUntrusted.Header.Get("X-Seen-Hook") != "" {
			t.Fatalf("\nwanted:\nzero hook execution on untrusted project\ngot:\nX-Seen-Hook=%q", resUntrusted.Header.Get("X-Seen-Hook"))
		}

		// 3. Library hook auto-reattach via machine-local marasi.db link (never written into .marasi).
		libCode := `return { request = function(req) req:headers():set("X-Reattach", "library-hook") end }`
		libBody, _ := json.Marshal(map[string]any{"name": "Local Lib Hook", "kind": "hook", "code": libCode})
		libResp := requestControlAPI(server, http.MethodPost, "/workshop/library/snippets", string(libBody))
		requireStatus(t, libResp, http.StatusOK)
		var libHook domain.WorkshopSnippet
		decodeResponse(t, libResp, &libHook)

		libAttach, _ := json.Marshal(map[string]any{"snippet_id": libHook.ID.String(), "scope": "library"})
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(libAttach)), http.StatusOK)

		// Verify project DB has NO active_hook marker written into .marasi.
		repo, err := server.proxy.GetWorkshopRepo()
		if err != nil {
			t.Fatalf("\nwanted:\nworkshop repo\ngot:\n%v", err)
		}
		activeInProjectDB, err := repo.GetActiveWorkshopHookSnippet(context.Background())
		if err != nil || activeInProjectDB != nil {
			t.Fatalf("\nwanted:\nno active_hook in .marasi for library hook\ngot:\n%+v (%v)", activeInProjectDB, err)
		}

		// Switch away and reopen sharedPath -> library hook auto-reattaches!
		if err := lifecycle.Open(context.Background(), projectB); err != nil {
			t.Fatalf("\nwanted:\nswitch to projectB\ngot:\n%v", err)
		}
		if err := lifecycle.Open(context.Background(), sharedPath); err != nil {
			t.Fatalf("\nwanted:\nreopen sharedPath\ngot:\n%v", err)
		}
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/workshop/hook", ""), &status)
		if status.Status != domain.WorkshopHookStatusAttached || status.Scope != domain.WorkshopScopeLibrary || status.SnippetID == nil || *status.SnippetID != libHook.ID {
			t.Fatalf("\nwanted:\nauto-reattached library hook\ngot:\n%+v", status)
		}
		resLib, err := client.Get(origin.URL + "/reopened-library")
		if err != nil {
			t.Fatalf("\nwanted:\nproxied response\ngot:\n%v", err)
		}
		_, _ = io.ReadAll(resLib.Body)
		_ = resLib.Body.Close()
		if resLib.Header.Get("X-Seen-Hook") != "library-hook" {
			t.Fatalf("\nwanted:\nX-Seen-Hook library-hook after reopen\ngot:\n%q", resLib.Header.Get("X-Seen-Hook"))
		}

		// Confirm a brand-new server/machine (different configDir) opening sharedPath sees detached (not the other machine's library hook).
		if err := lifecycle.Open(context.Background(), projectB); err != nil {
			t.Fatalf("\nwanted:\nswitch away from sharedPath\ngot:\n%v", err)
		}
		foreignConfigDir := t.TempDir()
		foreignProxy, err := marasi.New(marasi.WithConfigDir(foreignConfigDir))
		if err != nil {
			t.Fatalf("\nwanted:\nforeign proxy\ngot:\n%v", err)
		}
		foreignWordlists, err := wordlist.NewManager(foreignConfigDir)
		if err != nil {
			t.Fatalf("\nwanted:\nforeign wordlists\ngot:\n%v", err)
		}
		foreignLifecycle := NewProjectLifecycle(foreignProxy, foreignConfigDir, foreignWordlists, nil)
		t.Cleanup(func() {
			_ = foreignLifecycle.Shutdown()
			foreignProxy.Close()
		})
		if err := foreignLifecycle.Open(context.Background(), sharedPath); err != nil {
			t.Fatalf("\nwanted:\nforeign open sharedPath\ngot:\n%v", err)
		}
		foreignServer := NewServer(foreignProxy, nil, foreignLifecycle, func() {}, "test", "foreign", sharedPath)
		t.Cleanup(foreignServer.Close)
		decodeResponse(t, requestControlAPI(foreignServer, http.MethodGet, "/workshop/hook", ""), &status)
		if status.Status != domain.WorkshopHookStatusDetached {
			t.Fatalf("\nwanted:\ndetached on foreign machine (library link never persisted in .marasi)\ngot:\n%+v", status)
		}
	})

	t.Run("should prune hook session history to 50 newest sessions and support clearing", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		repo, err := server.proxy.GetWorkshopRepo()
		if err != nil {
			t.Fatalf("\nwanted:\nworkshop repo\ngot:\n%v", err)
		}
		base := time.Now().UTC().Add(-time.Hour)
		for i := range 55 {
			tEnd := base.Add(time.Duration(i)*time.Second + 500*time.Millisecond)
			if err := repo.InsertWorkshopHookSession(context.Background(), &domain.WorkshopHookSession{
				ID:          uuid.Must(uuid.NewV7()),
				SnippetName: "hook",
				Scope:       domain.WorkshopScopeProject,
				AttachedAt:  base.Add(time.Duration(i) * time.Second),
				DetachedAt:  &tEnd,
				Hits:        int64(i),
				Logs:        []domain.WorkshopLogEntry{},
			}, domain.MaxWorkshopHookSessions); err != nil {
				t.Fatalf("\nwanted:\ninserted session %d\ngot:\n%v", i, err)
			}
		}

		resp := requestControlAPI(server, http.MethodGet, "/workshop/hook/sessions", "")
		requireStatus(t, resp, http.StatusOK)
		var list workshopHookSessionListResponse
		decodeResponse(t, resp, &list)
		if len(list.Items) != domain.MaxWorkshopHookSessions {
			t.Fatalf("\nwanted:\n%d sessions after pruning\ngot:\n%d", domain.MaxWorkshopHookSessions, len(list.Items))
		}

		clearResp := requestControlAPI(server, http.MethodDelete, "/workshop/hook/sessions", "")
		requireStatus(t, clearResp, http.StatusOK)
		var cleared workshopClearedResponse
		decodeResponse(t, clearResp, &cleared)
		if cleared.Deleted != domain.MaxWorkshopHookSessions {
			t.Fatalf("\nwanted:\n%d cleared\ngot:\n%d", domain.MaxWorkshopHookSessions, cleared.Deleted)
		}
	})

	t.Run("should run ws_message and stream_message Bench hooks", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		attachBody, _ := json.Marshal(map[string]any{
			"code": `
				return {
					ws_message = function(msg)
						msg:set_payload("ws-edited:" .. msg:payload())
					end,
					stream_message = function(msg)
						msg:set_payload("stream-edited:" .. msg:payload())
					end
				}
			`,
		})
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(attachBody)), http.StatusOK)

		hookRT := server.proxy.WorkshopHookRuntime()
		if hookRT == nil || !hookRT.HasVM() {
			t.Fatal("\nwanted:\nattached Bench hook runtime\ngot:\nnil")
		}

		wsMsg := &marasiws.Message{
			ID:        uuid.Must(uuid.NewV7()),
			Direction: marasiws.DirectionFromClient,
			Opcode:    marasiws.OpText,
			Payload:   []byte("hello"),
		}
		if err := hookRT.CallWebSocketMessageHandlerContext(context.Background(), wsMsg); err != nil {
			t.Fatalf("\nwanted:\nws_message hook ok\ngot:\n%v", err)
		}
		if string(wsMsg.Payload) != "ws-edited:hello" {
			t.Fatalf("\nwanted:\nws-edited:hello\ngot:\n%q", string(wsMsg.Payload))
		}

		streamMsg := &stream.LiveMessage{
			ID:        uuid.Must(uuid.NewV7()),
			Direction: "response",
			Framing:   stream.FramingSSE,
			Payload:   []byte("data: hi\n\n"),
		}
		if err := hookRT.CallStreamMessageHandlerContext(context.Background(), streamMsg); err != nil {
			t.Fatalf("\nwanted:\nstream_message hook ok\ngot:\n%v", err)
		}
		if string(streamMsg.Payload) != "stream-edited:data: hi\n\n" {
			t.Fatalf("\nwanted:\nstream-edited:data: hi\\n\\n\ngot:\n%q", string(streamMsg.Payload))
		}

		var status workshopHookStatusResponse
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/workshop/hook", ""), &status)
		if status.Session == nil || status.Session.Hits != 2 || status.Session.Errors != 0 {
			t.Fatalf("\nwanted:\n2 hits and 0 errors\ngot:\n%+v", status.Session)
		}
	})
}
