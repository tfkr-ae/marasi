package service

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func TestExtensionLogsDuringLuaExecution(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	ext := installAndApproveTestPackage(t, server, map[string]string{
		"manifest.json": `{"id":"tfkr/log-burst","name":"log-burst","version":"1.0.0"}`,
		"index.json":    `{"hooks":[],"routes":{"burst":{}}}`,
		"routes.lua":    `return { burst = function() for i = 1, 2000 do print(i) end return { ok = true } end }`,
	})
	runtime := findExtensionRuntime(lifecycle.proxy, ext.ID)
	if runtime == nil {
		t.Fatal("log-burst runtime missing")
	}

	path := "/extensions/" + ext.ID.String() + "/logs"
	started := make(chan struct{})
	finish := make(chan struct{})
	printed := make(chan struct{})
	runtime.OnLog = func(entry extensions.ExtensionLog) error {
		if entry.Text == "1" {
			// OnLog runs inside Lua execution: snapshots must not re-lock the VM
			// or expose its live backing array to callback consumers.
			snapshot := runtime.LogSnapshot()
			snapshot[0].Text = "changed snapshot"
			close(started)
		}
		if entry.Text == "2000" {
			close(printed)
			<-finish
		}
		return nil
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	defer func() {
		close(finish)
		if resp := <-done; resp.Code != http.StatusOK {
			t.Errorf("Lua route burst: %d %s", resp.Code, resp.Body.String())
		}
	}()
	go func() {
		done <- requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/burst", `{}`)
	}()
	<-started

	type extensionLogList struct {
		Items []extensions.ExtensionLog `json:"items"`
	}
	readLogs := func() extensionLogList {
		t.Helper()
		responses := make(chan *httptest.ResponseRecorder, 1)
		go func() { responses <- requestControlAPI(server, http.MethodGet, path, "") }()
		select {
		case response := <-responses:
			if response.Code != http.StatusOK {
				t.Fatalf("logs status: %d %s", response.Code, response.Body.String())
			}
			var logs extensionLogList
			if err := json.Unmarshal(response.Body.Bytes(), &logs); err != nil {
				t.Fatal(err)
			}
			return logs
		case <-time.After(30 * time.Second):
			t.Fatal("logs API waited for Lua execution to finish")
			return extensionLogList{}
		}
	}
	for i := 0; i < 100; i++ {
		logs := readLogs()
		if len(logs.Items) == 0 || len(logs.Items) > extensions.MaxExtensionLogEntries {
			t.Fatalf("unexpected log window length %d", len(logs.Items))
		}
		var start int
		if _, err := fmt.Sscanf(logs.Items[0].Text, "%d", &start); err != nil {
			t.Fatalf("log 0 mutated or non-numeric: %+v", logs.Items[0])
		}
		for j, entry := range logs.Items {
			if entry.Text != fmt.Sprint(start+j) || entry.Time.IsZero() {
				t.Fatalf("log %d: %+v (expected %d)", j, entry, start+j)
			}
		}
	}
	<-printed
	logs := readLogs()
	if len(logs.Items) != extensions.MaxExtensionLogEntries || logs.Items[0].Text != "1501" || logs.Items[len(logs.Items)-1].Text != "2000" {
		t.Fatalf("expected 500-entry ring buffer 1501..2000, got len=%d first=%v last=%v", len(logs.Items), logs.Items[0], logs.Items[len(logs.Items)-1])
	}
}

func TestExtensionMetadataDuringControlUpdates(t *testing.T) {
	t.Parallel()

	t.Run("metadata remains available while Lua is held", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/holder","name":"holder","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"hold":{}}}`,
			"routes.lua":    `return { hold = function() print("holding") return { ok = true } end }`,
		})
		runtime := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if runtime == nil {
			t.Fatal("holder runtime missing")
		}
		path := "/extensions/" + ext.ID.String()
		entered, release := make(chan struct{}), make(chan struct{})
		runtime.OnLog = func(entry extensions.ExtensionLog) error {
			if entry.Text == "holding" {
				close(entered)
				<-release
			}
			return nil
		}
		var requests sync.WaitGroup
		var releaseOnce sync.Once
		releaseLua := func() { releaseOnce.Do(func() { close(release) }) }
		defer func() { releaseLua(); requests.Wait() }()
		start := func(method, endpoint, body string) <-chan *httptest.ResponseRecorder {
			responses := make(chan *httptest.ResponseRecorder, 1)
			requests.Add(1)
			go func() {
				defer requests.Done()
				responses <- requestControlAPI(server, method, endpoint, body)
			}()
			return responses
		}
		await := func(responses <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
			t.Helper()
			select {
			case response := <-responses:
				if response.Code != http.StatusOK {
					t.Fatalf("HTTP status: %d %s", response.Code, response.Body.String())
				}
				return response
			case <-time.After(30 * time.Second):
				t.Fatal("metadata HTTP operation waited for held Lua execution")
				return nil
			}
		}
		call := start(http.MethodPost, path+"/fn/hold", `{}`)
		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			t.Fatal("Lua did not reach its print barrier")
		}
		await(start(http.MethodGet, path, ""))
		await(start(http.MethodGet, "/extensions", ""))
		response := await(start(http.MethodPost, path+"/enable", `{"enabled":true}`))
		var summary extensionInstallationDetail
		if err := json.Unmarshal(response.Body.Bytes(), &summary); err != nil || !summary.Enabled {
			t.Fatalf("enable did not publish true while Lua was held: %s, %v", response.Body.String(), err)
		}
		response = await(start(http.MethodGet, path, ""))
		var detail extensionInstallationDetail
		if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil || !detail.Enabled {
			t.Fatalf("metadata did not reflect enable while Lua was held: %s, %v", response.Body.String(), err)
		}
		select {
		case response := <-call:
			t.Fatalf("Lua returned before barrier release: %d %s", response.Code, response.Body.String())
		default:
		}
		releaseLua()
		await(call)
	})
}

func TestExtensionExecutionOwnsProject(t *testing.T) {
	t.Parallel()

	for _, hook := range []string{"request", "response", "request HTTPS", "response HTTPS"} {
		t.Run("should keep traffic "+hook+" hook on its project through a nested proxy admit", func(t *testing.T) {
			hookName := strings.Fields(hook)[0]
			assertExtensionLuaOwnsProject(t, strings.HasSuffix(hook, "HTTPS"), func(holdURL, nestURL string) map[string]string {
				return map[string]string{
					"manifest.json": `{"id":"tfkr/own-hook","name":"own-hook","version":"1.0.0","permissions":["hooks:read","network"]}`,
					"index.json":    fmt.Sprintf(`{"hooks":[%q],"routes":{}}`, hookName),
					"hooks.lua": fmt.Sprintf(`return {
  %s = function(item)
    marasi:request_builder():set_method("GET"):set_url(%q):send_async(function(res, err)
      if not res then error(err) end
      marasi:request_builder():set_method("GET"):set_url(%q):send_async(function(res2, err2)
        if not res2 then error(err2) end
      end)
    end)
  end
}`, hookName, holdURL, nestURL),
				}
			}, false, func(server *Server, id uuid.UUID) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, "http://origin/outer", nil)
				runtime := findExtensionRuntime(server.proxy, id)
				var err error
				if hookName == "request" {
					err = runtime.CallRequestHandler(&extensions.Request{Request: req})
				} else {
					err = runtime.CallResponseHandler(&http.Response{Request: req})
				}
				response := httptest.NewRecorder()
				if err != nil {
					response.WriteHeader(http.StatusBadRequest)
					response.WriteString(err.Error())
				} else {
					response.WriteHeader(http.StatusOK)
				}
				return response
			})
		})
	}

	for _, httpsNested := range []bool{false, true} {
		t.Run(fmt.Sprintf("should keep a route call on its project through a nested proxy admit https=%t", httpsNested), func(t *testing.T) {
			assertExtensionLuaOwnsProject(t, httpsNested, func(holdURL, nestURL string) map[string]string {
				return map[string]string{
					"manifest.json": `{"id":"tfkr/own-route","name":"own-route","version":"1.0.0","permissions":["network"]}`,
					"index.json":    `{"hooks":[],"routes":{"poke":{}}}`,
					"routes.lua": fmt.Sprintf(`return {
  poke = function()
    local res, err = marasi:request_builder():set_method("GET"):set_url(%q):send()
    if not res then error(err) end
    res, err = marasi:request_builder():set_method("GET"):set_url(%q):send()
    if not res then error(err) end
    marasi:documents():create("state", { name = "done", body = { phase = "saved" } })
    return { ok = true }
  end
}`, holdURL, nestURL),
				}
			}, true, func(server *Server, id uuid.UUID) *httptest.ResponseRecorder {
				return requestControlAPI(server, http.MethodPost, "/extensions/"+id.String()+"/fn/poke", `{}`)
			})
		})
	}

	t.Run("should keep an async callback on its project through a nested proxy admit", func(t *testing.T) {
		assertExtensionLuaOwnsProject(t, false, func(holdURL, nestURL string) map[string]string {
			return map[string]string{
				"manifest.json": `{"id":"tfkr/own-async","name":"own-async","version":"1.0.0","permissions":["network"]}`,
				"index.json":    `{"hooks":[],"routes":{"poke":{}}}`,
				"routes.lua": fmt.Sprintf(`return {
  poke = function()
    marasi:request_builder():set_method("GET"):set_url(%q):send_async(function(res, err)
      if not res then error(err) end
      res, err = marasi:request_builder():set_method("GET"):set_url(%q):send()
      if not res then error(err) end
      marasi:documents():create("state", { name = "done", body = { phase = "saved" } })
    end)
    return { ok = true }
  end
}`, holdURL, nestURL),
			}
		}, true, func(server *Server, id uuid.UUID) *httptest.ResponseRecorder {
			return requestControlAPI(server, http.MethodPost, "/extensions/"+id.String()+"/fn/poke", `{}`)
		})
	})
}

// assertExtensionLuaOwnsProject runs packaged extension Lua that blocks, then
// admits like a nested proxy request, and optionally writes an extension
// document. A concurrent project switch must wait until that Lua finishes, and
// the nested admit must not deadlock the switch.
func assertExtensionLuaOwnsProject(t *testing.T, httpsNested bool, buildFiles func(holdURL, nestURL string) map[string]string, expectDoc bool, start func(*Server, uuid.UUID) *httptest.ResponseRecorder) {
	t.Helper()
	server, lifecycle, dir, current := newProjectOpenServer(t)
	if err := lifecycle.proxy.WithOptions(marasi.WithBasePipeline()); err != nil {
		t.Fatalf("installing proxy pipeline: %v", err)
	}
	if httpsNested {
		if err := lifecycle.proxy.WithOptions(marasi.WithTLS()); err != nil {
			t.Fatalf("configuring proxy TLS: %v", err)
		}
		// Terminate client TLS at the proxy; the test origin speaks plain HTTP.
		lifecycle.proxy.AddRequestPairModifier(func(_ *marasi.Proxy, pair *marasi.Pair) error {
			pair.Request.URL.Scheme = "http"
			return nil
		})
	}
	listener := NewListenerLifecycle(lifecycle.proxy, io.Discard)
	listener.BindProject(lifecycle)
	t.Cleanup(func() {
		if err := listener.Shutdown(); err != nil {
			t.Errorf("shutting down listener: %v", err)
		}
	})
	if _, err := listener.Start(context.Background(), listenerSettings("127.0.0.1", 0)); err != nil {
		t.Fatalf("starting proxy listener: %v", err)
	}
	proxyTransport := lifecycle.proxy.Client.Transport
	target := canonicalProjectPath(t, filepath.Join(dir, "during-lua.marasi"))
	hold := &extensionLuaHold{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		nested:  make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseHold := func() { releaseOnce.Do(func() { close(hold.release) }) }
	t.Cleanup(releaseHold)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hold":
			close(hold.entered)
			<-hold.release
		case "/nest":
			close(hold.nested)
		default:
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(origin.Close)
	nestURL := origin.URL + "/nest"
	if httpsNested {
		nestURL = strings.Replace(nestURL, "http://", "https://", 1)
	}

	direct := &http.Transport{}
	t.Cleanup(direct.CloseIdleConnections)
	lifecycle.proxy.Client.Transport = direct
	admittedWhileBlocked := false
	var admittedMu sync.Mutex
	if err := lifecycle.proxy.WithOptions(marasi.WithWorkAdmission(func(ctx context.Context, internal bool) (func(), uint64, error) {
		release, generation, err := lifecycle.gate.admit(ctx, internal)
		if err != nil {
			return nil, 0, err
		}
		lifecycle.gate.mu.Lock()
		blocked := lifecycle.gate.blocked
		lifecycle.gate.mu.Unlock()
		if blocked {
			admittedMu.Lock()
			admittedWhileBlocked = true
			admittedMu.Unlock()
		}
		return release, generation, nil
	})); err != nil {
		t.Fatalf("wrapping work admission: %v", err)
	}

	ext := installAndApproveTestPackage(t, server, buildFiles(origin.URL+"/hold", nestURL))
	id := ext.ID

	ownedDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		ownedDone <- start(server, id)
	}()
	var owned *httptest.ResponseRecorder
	select {
	case <-hold.entered:
	case response := <-ownedDone:
		owned = response
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\nlua to reach its proxy send\ngot:\n%d %s", response.Code, response.Body.String())
		}
		select {
		case <-hold.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for async lua to send")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for extension lua to send")
	}

	// Open prepares the target before it pauses work, so the deadline
	// starts once the target is prepared (see awaitTargetPrepared).
	waitPrepared := awaitTargetPrepared(t, lifecycle)
	openDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/project/open", strings.NewReader(projectOpenBody(target)))
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		openDone <- response
	}()
	waitPrepared()
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case response := <-openDone:
			releaseHold()
			t.Fatalf("\nwanted:\nswitch to wait while extension lua runs\ngot:\n%d %s", response.Code, response.Body.String())
		default:
		}
		lifecycle.gate.mu.Lock()
		blocked := lifecycle.gate.blocked
		lifecycle.gate.mu.Unlock()
		if blocked && lifecycle.Path() == current {
			break
		}
		if time.Now().After(deadline) {
			releaseHold()
			t.Fatal("switch did not stop for in-flight extension lua")
		}
		time.Sleep(time.Millisecond)
	}

	lifecycle.proxy.Client.Transport = proxyTransport
	releaseHold()

	deadline = time.Now().Add(5 * time.Second)
	var opened *httptest.ResponseRecorder
	nestedSeen := false
	for !nestedSeen || owned == nil || opened == nil {
		var nested <-chan struct{}
		if !nestedSeen {
			nested = hold.nested
		}
		select {
		case <-nested:
			nestedSeen = true
		case response := <-openDone:
			opened = response
		case response := <-ownedDone:
			owned = response
		case <-time.After(time.Until(deadline)):
			t.Fatal("nested proxy admit deadlocked the project switch")
		}
	}
	admittedMu.Lock()
	blockedAdmit := admittedWhileBlocked
	admittedMu.Unlock()
	if !blockedAdmit {
		t.Fatal("\nwanted:\nnested proxy admit while the switch was blocked\ngot:\nadmit after the gate reopened")
	}
	if owned.Code != http.StatusOK {
		t.Fatalf("\nwanted:\n200 after extension work\ngot:\n%d %s", owned.Code, owned.Body.String())
	}
	if opened.Code != http.StatusOK {
		t.Fatalf("\nwanted:\nswitch after extension lua\ngot:\n%d %s", opened.Code, opened.Body.String())
	}
	if lifecycle.Path() != target {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", target, lifecycle.Path())
	}

	if expectDoc {
		original := openTestRepository(t, current)
		defer original.Close()
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: id.String()}
		page, err := original.ListDocuments(owner, domain.DocumentListQuery{Limit: 10})
		if err != nil {
			t.Fatalf("reading documents from original project: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].Name != "done" {
			t.Fatalf("\nwanted:\ndocument written on the original project\ngot:\n%+v", page.Items)
		}
		doc, err := original.GetDocument(owner, page.Items[0].ID)
		if err != nil {
			t.Fatalf("reading document body from original project: %v", err)
		}
		if !strings.Contains(string(doc.Body), `"phase":"saved"`) {
			t.Fatalf("\nwanted:\ndocument body containing phase=saved\ngot:\n%s", string(doc.Body))
		}
	}
}

type extensionLuaHold struct {
	entered chan struct{}
	release chan struct{}
	nested  chan struct{}
}

// openExtensionEventServer opens a project wired the way cmd/marasi wires a
// service instance: extensions get the listener lifecycle's ExtensionEvents.
// It returns the server, the proxy, and a reader on /events.
func openExtensionEventServer(t *testing.T) (*Server, *marasi.Proxy, *bufio.Reader) {
	t.Helper()
	var listener *listenerLifecycle
	lifecycle, proxy, dir := newTestProjectLifecycle(t, func(runtime *extensions.Runtime) error {
		return listener.ExtensionEvents(runtime)
	})
	listener = NewListenerLifecycle(proxy, io.Discard)
	t.Cleanup(func() { _ = listener.Shutdown() })
	listener.BindProject(lifecycle)
	project := canonicalProjectPath(t, filepath.Join(dir, "extension-events.marasi"))
	if err := lifecycle.Open(t.Context(), project); err != nil {
		t.Fatalf("opening project: %v", err)
	}
	server := NewServer(proxy, listener, lifecycle, func() {}, "test-version", "test-instance", project)
	reader := connectServiceEvents(t, server)
	return server, proxy, reader
}

func TestScopeUpdatedEvent(t *testing.T) {
	t.Parallel()

	t.Run("should publish the whole scope after each write", func(t *testing.T) {
		server, _, reader := openExtensionEventServer(t)
		writes := []struct{ method, path, body, want string }{
			{http.MethodPost, "/scope/rules", `{"action":"include","host":"example\\.com","note":"target"}`,
				`{"enabled":true,"default":"in","rules":[{"id":1,"action":"include","scheme":"","host":"example\\.com","port":"","path":"","enabled":true,"note":"target","owner":"project"}]}`},
			{http.MethodPost, "/scope/rules/1", `{"enabled":false}`,
				`{"enabled":true,"default":"in","rules":[{"id":1,"action":"include","scheme":"","host":"example\\.com","port":"","path":"","enabled":false,"note":"target","owner":"project"}]}`},
			{http.MethodPost, "/scope/default", `{"default":"out"}`,
				`{"enabled":true,"default":"out","rules":[{"id":1,"action":"include","scheme":"","host":"example\\.com","port":"","path":"","enabled":false,"note":"target","owner":"project"}]}`},
			{http.MethodPost, "/scope/enabled", `{"enabled":false}`,
				`{"enabled":false,"default":"out","rules":[{"id":1,"action":"include","scheme":"","host":"example\\.com","port":"","path":"","enabled":false,"note":"target","owner":"project"}]}`},
			{http.MethodDelete, "/scope/rules/1", "",
				`{"enabled":false,"default":"out","rules":[]}`},
		}
		for _, write := range writes {
			if response := requestControlAPI(server, write.method, write.path, write.body); response.Code != http.StatusOK {
				t.Fatalf("%s %s\nwanted:\n200\ngot:\n%d %s", write.method, write.path, response.Code, response.Body.String())
			}
			got := nextHTTPServiceEvent(t, reader)
			if got.name != "scope.updated" || string(got.data) != write.want {
				t.Fatalf("%s %s\nwanted:\nscope.updated %s\ngot:\n%s %s", write.method, write.path, write.want, got.name, got.data)
			}
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/scope", ""), http.StatusOK, write.want+"\n")
		}
	})

	t.Run("should publish nothing for a refused write", func(t *testing.T) {
		server, _, reader := openExtensionEventServer(t)
		ext := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/marker","name":"marker","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"mark":{}}}`,
			"routes.lua":    `return { mark = function() marasi:emit("marker", true) return { ok = true } end }`,
		})
		for _, wantName := range []string{"extension.added", "extension.updated"} {
			if ev := nextHTTPServiceEvent(t, reader); ev.name != wantName {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantName, ev.name)
			}
		}

		if response := requestControlAPI(server, http.MethodPost, "/scope/rules", `{"action":"include","host":"("}`); response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", response.Code, response.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/mark", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("calling marker route: %d %s", resp.Code, resp.Body.String())
		}
		if got := nextHTTPServiceEvent(t, reader); got.name != "extension.event" {
			t.Fatalf("\nwanted:\nextension.event\ngot:\n%s %s", got.name, got.data)
		}
	})
}
