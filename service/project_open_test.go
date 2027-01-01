package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/db/migrations"
	"github.com/tfkr-ae/marasi/domain"
)

func newProjectOpenServer(t *testing.T) (*Server, *ProjectLifecycle, string, string) {
	t.Helper()
	lifecycle, _, dir := newTestProjectLifecycle(t)
	current := canonicalProjectPath(t, filepath.Join(dir, "current.marasi"))
	if err := lifecycle.Open(context.Background(), current); err != nil {
		t.Fatalf("opening current project: %v", err)
	}
	server := NewServer(lifecycle.proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycle, func() {}, "dev", "default", current)
	return server, lifecycle, dir, current
}

// waitForProjectPause waits until an Open has paused project work.
func waitForProjectPause(t *testing.T, lifecycle *ProjectLifecycle) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		release, _, err := lifecycle.Admit(ctx)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if release != nil {
			release()
		}
		if time.Now().After(deadline) {
			t.Fatal("open did not pause project work")
		}
	}
}

func projectOpenBody(path string) string {
	return fmt.Sprintf(`{"path":%q}`, path)
}

func TestProjectOpenLiteralPaths(t *testing.T) {
	t.Parallel()

	prefixes := []string{"shared#", "shared%23", "shared% space 雪"}
	if runtime.GOOS != "windows" {
		prefixes = append(prefixes, "shared?")
	}
	for _, prefix := range prefixes {
		t.Run(prefix, func(t *testing.T) {
			dir := t.TempDir()
			servers := make([]*Server, 0, 2)
			for _, name := range []string{"one", "two"} {
				server, lifecycle, _, _ := newProjectOpenServer(t)
				servers = append(servers, server)
				path := canonicalProjectPath(t, filepath.Join(dir, prefix+name+".marasi"))
				response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(path))
				want := fmt.Sprintf("{\"project\":%q}\n", path)
				if response.Code != http.StatusOK || response.Body.String() != want || lifecycle.Path() != path {
					t.Fatalf("opening literal project: want %s; got %d %s, path %q", want, response.Code, response.Body.String(), lifecycle.Path())
				}
				if _, err := os.Stat(path); err != nil {
					t.Errorf("requested literal project %q: %v", path, err)
				}
				created := requestControlAPI(server, http.MethodPost, "/launchpad", fmt.Sprintf(`{"name":%q}`, name))
				if created.Code != http.StatusOK {
					t.Fatalf("creating launchpad: %d %s", created.Code, created.Body.String())
				}
			}
			for i, name := range []string{"one", "two"} {
				response := requestControlAPI(servers[i], http.MethodGet, "/launchpad", "")
				var launchpads struct{ Items []domain.Launchpad }
				if err := json.Unmarshal(response.Body.Bytes(), &launchpads); err != nil {
					t.Fatalf("decoding launchpads: %v; %s", err, response.Body.String())
				}
				if response.Code != http.StatusOK || len(launchpads.Items) != 1 || launchpads.Items[0].Name != name {
					t.Fatalf("independent project data: want %s; got %d %s", name, response.Code, response.Body.String())
				}
			}
			competitor, _, _, _ := newProjectOpenServer(t)
			alias := dir + string(os.PathSeparator) + "." + string(os.PathSeparator) + prefix + "one.marasi"
			response := requestControlAPI(competitor, http.MethodPost, "/project/open", projectOpenBody(alias))
			assertControlAPIError(t, response, http.StatusConflict, "project_already_open")
		})
	}
}

func TestProjectOpen(t *testing.T) {
	t.Parallel()

	t.Run("should open a target and report it from status", func(t *testing.T) {
		server, _, dir, current := newProjectOpenServer(t)
		target := canonicalProjectPath(t, filepath.Join(dir, "target.marasi"))

		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		want := fmt.Sprintf("{\"project\":%q}\n", target)
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 application/json %s\ngot:\n%d %s %s", want, response.Code, response.Header().Get("Content-Type"), response.Body.String())
		}

		status := requestControlAPI(server, http.MethodGet, "/service/status", "")
		wantStatus := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":%q,\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\",\"project_token\":\""+server.RunID()+".2\",\"open_websockets\":0}\n", target)
		if status.Code != http.StatusOK || status.Body.String() != wantStatus {
			t.Fatalf("\nwanted:\n%s\ngot:\n%d %s", wantStatus, status.Code, status.Body.String())
		}

		same := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(current))
		wantCurrent := fmt.Sprintf("{\"project\":%q}\n", current)
		if same.Code != http.StatusOK || same.Body.String() != wantCurrent {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", wantCurrent, same.Code, same.Body.String())
		}
		noop := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(current))
		if noop.Code != http.StatusOK || noop.Body.String() != wantCurrent {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", wantCurrent, noop.Code, noop.Body.String())
		}
	})

	t.Run("should reject invalid open requests", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		dir := t.TempDir()
		existingParent := filepath.Join(dir, "foo.marasi")
		for _, test := range []struct {
			name string
			body string
		}{
			{name: "malformed JSON", body: "{"},
			{name: "trailing JSON", body: `{"path":"/tmp/foo.marasi"} {}`},
			{name: "null object", body: "null"},
			{name: "empty body", body: ""},
			{name: "unknown field", body: `{"file":"foo"}`},
			{name: "empty name", body: `{"name":""}`},
			{name: "null name", body: `{"name":null}`},
			{name: "name with a separator", body: `{"name":"dir/foo"}`},
			{name: "name with parent reference", body: `{"name":"../foo"}`},
			{name: "name with two suffixes", body: `{"name":"foo.marasi.marasi"}`},
			{name: "missing path", body: "{}"},
			{name: "empty path", body: `{"path":""}`},
			{name: "null path", body: `{"path":null}`},
			{name: "relative path", body: `{"path":"foo.marasi"}`},
			{name: "relative nested path", body: `{"path":"dir/foo.marasi"}`},
			{name: "missing extension", body: fmt.Sprintf(`{"path":%q}`, filepath.Join(dir, "foo"))},
			{name: "missing parent", body: fmt.Sprintf(`{"path":%q}`, filepath.Join(dir, "missing", "foo.marasi"))},
			{name: "extra field", body: fmt.Sprintf(`{"path":%q,"name":"foo"}`, existingParent)},
		} {
			t.Run(test.name, func(t *testing.T) {
				response := requestControlAPI(server, http.MethodPost, "/project/open", test.body)
				assertControlAPIError(t, response, http.StatusBadRequest, "invalid_project_request")
			})
		}
	})

	t.Run("should reject other methods and unknown project routes", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		for _, test := range []struct {
			method string
			path   string
			status int
			allow  string
		}{
			{method: http.MethodGet, path: "/project/open", status: http.StatusMethodNotAllowed, allow: http.MethodPost},
			{method: http.MethodHead, path: "/project/open", status: http.StatusMethodNotAllowed, allow: http.MethodPost},
			{method: http.MethodPut, path: "/project/open", status: http.StatusMethodNotAllowed, allow: http.MethodPost},
		} {
			response := requestControlAPI(server, test.method, test.path, "{}")
			if response.Code != test.status {
				t.Fatalf("\n%s %s wanted:\n%d\ngot:\n%d", test.method, test.path, test.status, response.Code)
			}
			if test.allow != "" && response.Header().Get("Allow") != test.allow {
				t.Fatalf("\n%s %s wanted Allow:\n%s\ngot:\n%s", test.method, test.path, test.allow, response.Header().Get("Allow"))
			}
		}
	})

	t.Run("should map owned busy and cleanup failures", func(t *testing.T) {
		server, lifecycle, dir, current := newProjectOpenServer(t)
		owned := canonicalProjectPath(t, filepath.Join(dir, "owned.marasi"))
		held, err := acquireProjectOwnership(owned)
		if err != nil {
			t.Fatalf("holding target ownership: %v", err)
		}
		defer held()
		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(owned))
		assertControlAPIError(t, response, http.StatusConflict, "project_already_open")
		wantCurrent := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":%q,\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\",\"project_token\":\""+server.RunID()+".1\",\"open_websockets\":0}\n", current)
		status := requestControlAPI(server, http.MethodGet, "/service/status", "")
		if status.Code != http.StatusOK || status.Body.String() != wantCurrent {
			t.Fatalf("\nwanted:\n%s\ngot:\n%d %s", wantCurrent, status.Code, status.Body.String())
		}

		busy := canonicalProjectPath(t, filepath.Join(dir, "busy.marasi"))
		lifecycle.open.resources.Armory = busyArmory{}
		response = requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(busy))
		assertControlAPIError(t, response, http.StatusConflict, "project_busy")
		lifecycle.open.resources.Armory = nil

		target := canonicalProjectPath(t, filepath.Join(dir, "cleanup.marasi"))
		realUnlock := lifecycle.open.unlock
		lifecycle.open.unlock = func() error {
			return errors.Join(realUnlock(), errors.New("release failed"))
		}
		response = requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		assertControlAPIError(t, response, http.StatusInternalServerError, "project_cleanup_failed")
		wantStatus := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":%q,\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\",\"project_token\":\""+server.RunID()+".2\",\"open_websockets\":0}\n", target)
		status = requestControlAPI(server, http.MethodGet, "/service/status", "")
		if status.Code != http.StatusOK || status.Body.String() != wantStatus {
			t.Fatalf("\nwanted:\n%s\ngot:\n%d %s", wantStatus, status.Code, status.Body.String())
		}
	})

	t.Run("should wait for interception that begins during handoff", func(t *testing.T) {
		server, lifecycle, dir, current := newProjectOpenServer(t)
		lifecycle.proxy.SetIntercept(true)
		target := canonicalProjectPath(t, filepath.Join(dir, "during-handoff.marasi"))
		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting in-flight work: %v", err)
		}
		defer release()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		waitPrepared := awaitTargetPrepared(t, lifecycle)
		openResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			request := httptest.NewRequest(http.MethodPost, "/project/open", strings.NewReader(projectOpenBody(target))).WithContext(ctx)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			openResult <- response
		}()
		waitPrepared()
		waitForProjectPause(t, lifecycle)

		responseID, holdDone := startCheckpointHTTPResponseHold(t, lifecycle.proxy)
		waitForCheckpointItems(t, lifecycle.proxy, 1)
		release()
		select {
		case response := <-openResult:
			t.Fatalf("open returned while a Checkpoint item was held: %d %s", response.Code, response.Body.String())
		case <-time.After(300 * time.Millisecond):
		}
		if lifecycle.Path() != current {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", current, lifecycle.Path())
		}

		dropResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			dropResult <- requestControlAPI(server, http.MethodPost, "/checkpoint/"+responseID.String()+"/drop", "{}")
		}()
		select {
		case response := <-dropResult:
			assertControlAPIResponse(t, response, http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		case <-time.After(30 * time.Second):
			t.Fatal("response drop waited for project handoff")
		}
		if err := receiveCheckpointHold(t, holdDone); !errors.Is(err, errHoldDropped) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", errHoldDropped, err)
		}
		select {
		case response := <-openResult:
			assertControlAPIResponse(t, response, http.StatusOK, fmt.Sprintf("{\"project\":%q}\n", target))
		case <-time.After(30 * time.Second):
			t.Fatal("open did not finish once the Checkpoint item was dropped")
		}
	})

	t.Run("should wait for queued intercepts and report them", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		waits := make(chan []ProjectWait, 8)
		lifecycle.waitReportDelay = 0
		lifecycle.waiting = func(_ string, reported []ProjectWait) { waits <- reported }
		release := holdPendingWebSocket(t, lifecycle.proxy)
		target := canonicalProjectPath(t, filepath.Join(dir, "queued.marasi"))
		openResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			openResult <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		}()
		select {
		case reported := <-waits:
			if len(reported) != 1 || reported[0].Kind != "checkpoint" || reported[0].Type != "websocket" {
				t.Fatalf("\nwanted:\nthe held WebSocket message\ngot:\n%+v", reported)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("open did not report the held item")
		}
		select {
		case response := <-openResult:
			t.Fatalf("open returned while a Checkpoint item was held: %d %s", response.Code, response.Body.String())
		default:
		}
		release()
		select {
		case response := <-openResult:
			assertControlAPIResponse(t, response, http.StatusOK, fmt.Sprintf("{\"project\":%q}\n", target))
		case <-time.After(30 * time.Second):
			t.Fatal("open did not finish once the Checkpoint item was dropped")
		}
		if lifecycle.Path() != target {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", target, lifecycle.Path())
		}
	})

	t.Run("should keep the current project when an open is cancelled", func(t *testing.T) {
		server, lifecycle, dir, current := newProjectOpenServer(t)
		target := canonicalProjectPath(t, filepath.Join(dir, "canceled.marasi"))
		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting work: %v", err)
		}
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		request := httptest.NewRequest(http.MethodPost, "/project/open", strings.NewReader(projectOpenBody(target))).WithContext(ctx)
		response := httptest.NewRecorder()
		waitPrepared := awaitTargetPrepared(t, lifecycle)
		done := make(chan struct{})
		go func() {
			server.ServeHTTP(response, request)
			close(done)
		}()
		waitPrepared()
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			release()
			t.Fatal("open did not return after cancel")
		}
		release()
		assertControlAPIError(t, response, http.StatusInternalServerError, "internal_server_error")
		if lifecycle.Path() != current {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", current, lifecycle.Path())
		}
		wantCurrent := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":%q,\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\",\"project_token\":\""+server.RunID()+".1\",\"open_websockets\":0}\n", current)
		status := requestControlAPI(server, http.MethodGet, "/service/status", "")
		if status.Code != http.StatusOK || status.Body.String() != wantCurrent {
			t.Fatalf("\nwanted:\n%s\ngot:\n%d %s", wantCurrent, status.Code, status.Body.String())
		}
	})

	t.Run("should serialize concurrent open requests", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		first := canonicalProjectPath(t, filepath.Join(dir, "first.marasi"))
		second := canonicalProjectPath(t, filepath.Join(dir, "second.marasi"))
		results := make(chan *httptest.ResponseRecorder, 2)
		for _, path := range []string{first, second} {
			go func() {
				request := httptest.NewRequest(http.MethodPost, "/project/open", strings.NewReader(projectOpenBody(path)))
				response := httptest.NewRecorder()
				server.ServeHTTP(response, request)
				results <- response
			}()
		}
		bodies := map[string]bool{}
		for range 2 {
			response := <-results
			if response.Code != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
			}
			bodies[response.Body.String()] = true
		}
		wantFirst := fmt.Sprintf("{\"project\":%q}\n", first)
		wantSecond := fmt.Sprintf("{\"project\":%q}\n", second)
		if !bodies[wantFirst] || !bodies[wantSecond] {
			t.Fatalf("\nwanted:\n%s and %s\ngot:\n%v", wantFirst, wantSecond, bodies)
		}
		if got := lifecycle.Path(); got != first && got != second {
			t.Fatalf("\nwanted:\none concurrent target\ngot:\n%s", got)
		}
	})

	t.Run("should wait to persist until the new project is published", func(t *testing.T) {
		lifecycle, proxy, dir := newTestProjectLifecycle(t)
		current := canonicalProjectPath(t, filepath.Join(dir, "current.marasi"))
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("opening current project: %v", err)
		}
		server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycle, func() {}, "dev", "default", current)
		target := canonicalProjectPath(t, filepath.Join(dir, "target.marasi"))
		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting work: %v", err)
		}
		defer release()
		waitPrepared := awaitTargetPrepared(t, lifecycle)
		openResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			openResult <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		}()
		waitPrepared()
		waitForProjectPause(t, lifecycle)
		createResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			createResult <- requestControlAPI(server, http.MethodPost, "/launchpad", `{"name":"During"}`)
		}()
		select {
		case got := <-createResult:
			release()
			t.Fatalf("\nwanted:\ncreate waiting through handoff\ngot:\n%d %s", got.Code, got.Body.String())
		case <-time.After(50 * time.Millisecond):
		}
		if names := launchpadNamesInProject(t, target); len(names) != 0 {
			release()
			t.Fatalf("\nwanted:\nno launchpad in new project before publication\ngot:\n%v", names)
		}
		launchResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			launchResult <- requestControlAPI(server, http.MethodPost, "/launchpad/01938032-1b17-7243-b035-e6a9f4645904/launch", `{}`)
		}()
		select {
		case got := <-launchResult:
			if got.Code == 0 {
				release()
				t.Fatal("launch returned an empty recorder")
			}
		case <-time.After(30 * time.Second):
			release()
			t.Fatal("launch waited on the project gate")
		}
		listResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			listResult <- requestControlAPI(server, http.MethodGet, "/launchpad", "")
		}()
		select {
		case got := <-listResult:
			release()
			t.Fatalf("\nwanted:\nlist waiting through handoff\ngot:\n%d %s", got.Code, got.Body.String())
		case <-time.After(50 * time.Millisecond):
		}
		status := requestControlAPI(server, http.MethodGet, "/service/status", "")
		wantCurrent := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":%q,\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\",\"project_token\":\""+server.RunID()+".1\",\"open_websockets\":0}\n", current)
		if status.Code != http.StatusOK || status.Body.String() != wantCurrent {
			release()
			t.Fatalf("\nwanted:\n%s\ngot:\n%d %s", wantCurrent, status.Code, status.Body.String())
		}
		release()
		list := <-listResult
		if list.Code != http.StatusOK {
			t.Fatalf("listing launchpads after publication: %d %s", list.Code, list.Body.String())
		}
		openResponse := <-openResult
		if openResponse.Code != http.StatusOK {
			t.Fatalf("opening target: %d %s", openResponse.Code, openResponse.Body.String())
		}
		createResponse := <-createResult
		if createResponse.Code != http.StatusOK || !strings.Contains(createResponse.Body.String(), `"name":"During"`) {
			t.Fatalf("\nwanted:\ncreated During after publication\ngot:\n%d %s", createResponse.Code, createResponse.Body.String())
		}
		if err := lifecycle.Shutdown(); err != nil {
			t.Fatalf("shutting down: %v", err)
		}
		if names := launchpadNamesInProject(t, current); len(names) != 0 {
			t.Fatalf("\nwanted:\nno launchpad in old project\ngot:\n%v", names)
		}
		if names := launchpadNamesInProject(t, target); len(names) != 1 || names[0] != "During" {
			t.Fatalf("\nwanted:\nDuring in new project\ngot:\n%v", names)
		}
	})
}

func TestProjectOpenInterruptedArmoryRun(t *testing.T) {
	t.Parallel()

	for _, status := range []domain.ArmoryRunStatus{domain.ArmoryRunInProgress, domain.ArmoryRunPaused} {
		t.Run("should cancel a run left "+string(status)+" and refuse start, cancel, pause and resume", func(t *testing.T) {
			server, _, dir, _ := newProjectOpenServer(t)
			target := canonicalProjectPath(t, filepath.Join(dir, "crashed.marasi"))
			runID := interruptedArmoryRunInProject(t, target, status)

			before := time.Now()
			response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
			if response.Code != http.StatusOK {
				t.Fatalf("opening project: %d %s", response.Code, response.Body.String())
			}

			got := requestControlAPI(server, http.MethodGet, "/armory/run/"+runID.String(), "")
			var run struct {
				Status     domain.ArmoryRunStatus `json:"status"`
				FinishedAt *time.Time             `json:"finished_at"`
			}
			if err := json.Unmarshal(got.Body.Bytes(), &run); err != nil {
				t.Fatalf("decoding run: %v; %s", err, got.Body.String())
			}
			if got.Code != http.StatusOK || run.Status != domain.ArmoryRunCancelled || run.FinishedAt == nil || run.FinishedAt.Before(before.Truncate(time.Second)) {
				t.Fatalf("\nwanted:\n200 cancelled, finished after %v\ngot:\n%d %s", before, got.Code, got.Body.String())
			}
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/armory/run/"+runID.String()+"/start", ""), http.StatusConflict, "{\"error\":\"not_a_draft\"}\n")
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/armory/run/"+runID.String()+"/cancel", ""), http.StatusConflict, "{\"error\":\"run_not_active\"}\n")
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/armory/run/"+runID.String()+"/pause", ""), http.StatusConflict, "{\"error\":\"run_not_in_progress\"}\n")
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/armory/run/"+runID.String()+"/resume", ""), http.StatusConflict, "{\"error\":\"run_not_paused\"}\n")
		})
	}
}

// interruptedArmoryRunInProject stores a run in path as an instance that
// stopped mid-run leaves it: in progress or paused, with no finish time.
func interruptedArmoryRunInProject(t *testing.T, path string, status domain.ArmoryRunStatus) uuid.UUID {
	t.Helper()
	repository := openTestRepository(t, path)
	defer repository.Close()
	template := &domain.ArmoryTemplate{ID: uuid.Must(uuid.NewV7()), Name: "Interrupted", RawTemplate: "GET / HTTP/1.1\r\nHost: marasi.app\r\n\r\n"}
	if err := repository.CreateArmoryTemplate(template); err != nil {
		t.Fatalf("creating armory template: %v", err)
	}
	startedAt := time.Now().Add(-time.Minute)
	run := &domain.ArmoryRun{
		ID:               uuid.Must(uuid.NewV7()),
		TemplateID:       template.ID,
		TemplateSnapshot: template.RawTemplate,
		Wordlists:        []string{},
		Status:           status,
		AttackType:       domain.ArmoryAttackHarpoon,
		MaxConcurrent:    1,
		StartedAt:        &startedAt,
	}
	if err := repository.CreateArmoryRun(run); err != nil {
		t.Fatalf("creating armory run: %v", err)
	}
	return run.ID
}

func launchpadNamesInProject(t *testing.T, path string) []string {
	t.Helper()
	repository := openTestRepository(t, path)
	t.Cleanup(func() { repository.Close() })
	launchpads, err := repository.GetLaunchpads()
	if err != nil {
		t.Fatalf("listing launchpads in %s: %v", path, err)
	}
	names := make([]string, 0, len(launchpads))
	for _, launchpad := range launchpads {
		names = append(names, launchpad.Name)
	}
	return names
}

func TestProjectEvents(t *testing.T) {
	t.Parallel()

	t.Run("should stay silent for startup and a same-path no-op", func(t *testing.T) {
		server, _, _, current := newProjectOpenServer(t)
		server.heartbeatInterval = 80 * time.Millisecond
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(current))
		if response.Code != http.StatusOK {
			t.Fatalf("reopening current project: %d %s", response.Code, response.Body.String())
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat after no-op: %v", err)
		}
		blank, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat terminator: %v", err)
		}
		if got := line + blank; got != ": heartbeat\n\n" {
			t.Fatalf("\nwanted:\nno project.opened event\ngot:\n%s", got)
		}
	})

	t.Run("should publish project.opened before new-project traffic", func(t *testing.T) {
		server, lifecycle, dir, current := newProjectOpenServer(t)
		target := canonicalProjectPath(t, filepath.Join(dir, "switched.marasi"))
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting work: %v", err)
		}
		defer release()
		events := make(chan string, 1)
		go func() {
			var frame string
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if strings.HasPrefix(line, "id: ") {
					continue
				}
				frame += line
				if line != "\n" {
					continue
				}
				// Announced before the target is prepared; the next subtest checks them.
				if strings.HasPrefix(frame, "event: project.opening\n") || strings.HasPrefix(frame, "event: project.upgrading\n") || frame == ": heartbeat\n\n" {
					frame = ""
					continue
				}
				events <- frame
				return
			}
		}()
		waitPrepared := awaitTargetPrepared(t, lifecycle)
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		}()
		waitPrepared()
		status := requestControlAPI(server, http.MethodGet, "/service/status", "")
		wantCurrent := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":%q,\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\",\"project_token\":\""+server.RunID()+".1\",\"open_websockets\":0}\n", current)
		if status.Body.String() != wantCurrent {
			release()
			t.Fatalf("\nwanted:\nold project before publication\ngot:\n%s", status.Body.String())
		}
		select {
		case got := <-events:
			release()
			t.Fatalf("\nwanted:\nno event before publication\ngot:\n%s", got)
		case <-time.After(50 * time.Millisecond):
		}
		release()
		wantOpened := fmt.Sprintf("event: project.opened\ndata: {\"project\":%q,\"project_token\":\"%s.2\"}\n\n", target, server.RunID())
		select {
		case got := <-events:
			if got != wantOpened {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantOpened, got)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("project.opened did not arrive after publication")
		}
		response := <-result
		if response.Code != http.StatusOK {
			t.Fatalf("opening target: %d %s", response.Code, response.Body.String())
		}
		if err := server.HandleRequest(domain.ProxyRequest{Path: "/after-open"}); err != nil {
			t.Fatalf("publishing traffic: %v", err)
		}
		if got := readEventFrame(t, reader); !strings.HasPrefix(got, "event: traffic.request\n") || !strings.Contains(got, `"path":"/after-open"`) {
			t.Fatalf("\nwanted:\ntraffic.request after project.opened\ngot:\n%s", got)
		}
	})

	t.Run("should announce a switch, each migration, its waits, then project.opened", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		lifecycle.waitReportDelay = 10 * time.Millisecond
		target := canonicalProjectPath(t, filepath.Join(dir, "upgraded.marasi"))
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting work: %v", err)
		}
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		}()

		wantOpening := fmt.Sprintf("event: project.opening\ndata: {\"project\":%q}\n\n", target)
		if got := readEventFrame(t, reader); got != wantOpening {
			release()
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantOpening, got)
		}
		migrations := projectMigrationNames(t)
		for index, migration := range migrations {
			want := fmt.Sprintf("event: project.upgrading\ndata: {\"project\":%q,\"migration\":%q,\"applied\":%d,\"total\":%d}\n\n", target, migration, index+1, len(migrations))
			if got := readEventFrame(t, reader); got != want {
				release()
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		}
		wantWaiting := fmt.Sprintf("event: project.waiting\ndata: {\"project\":%q,\"waiting_for\":[{\"kind\":\"work\",\"count\":1}]}\n\n", target)
		if got := readEventFrame(t, reader); got != wantWaiting {
			release()
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantWaiting, got)
		}
		release()
		wantOpened := fmt.Sprintf("event: project.opened\ndata: {\"project\":%q,\"project_token\":\"%s.2\"}\n\n", target, server.RunID())
		if got := readEventFrame(t, reader); got != wantOpened {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantOpened, got)
		}
		if response := <-result; response.Code != http.StatusOK {
			t.Fatalf("opening target: %d %s", response.Code, response.Body.String())
		}

		// The previous project is up to date, so switching back upgrades nothing.
		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(filepath.Join(dir, "current.marasi")))
		if response.Code != http.StatusOK {
			t.Fatalf("switching back: %d %s", response.Code, response.Body.String())
		}
		current := canonicalProjectPath(t, filepath.Join(dir, "current.marasi"))
		for _, want := range []string{
			fmt.Sprintf("event: project.opening\ndata: {\"project\":%q}\n\n", current),
			fmt.Sprintf("event: project.opened\ndata: {\"project\":%q,\"project_token\":\"%s.3\"}\n\n", current, server.RunID()),
		} {
			if got := readEventFrame(t, reader); got != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		}
	})

	t.Run("should publish project.opening_failed when a switch fails", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)
		owned := canonicalProjectPath(t, filepath.Join(dir, "owned.marasi"))
		held, err := acquireProjectOwnership(owned)
		if err != nil {
			t.Fatalf("holding target ownership: %v", err)
		}
		defer held()
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(owned))
		assertControlAPIError(t, response, http.StatusConflict, "project_already_open")
		for _, want := range []string{
			fmt.Sprintf("event: project.opening\ndata: {\"project\":%q}\n\n", owned),
			fmt.Sprintf("event: project.opening_failed\ndata: {\"project\":%q,\"error\":%q}\n\n", owned, "project already open: "+owned),
		} {
			if got := readEventFrame(t, reader); got != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		}
	})

	t.Run("should publish project.backing_up before project.upgrading only for existing projects with pending migrations", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)
		target := canonicalProjectPath(t, filepath.Join(dir, "older.marasi"))
		allMigrations := projectMigrationNames(t)
		prevVersion := int64(len(allMigrations) - 1)

		raw, err := sqlx.Connect("sqlite", target+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatalf("creating older project: %v", err)
		}
		provider, err := goose.NewProvider(
			goose.DialectSQLite3,
			raw.DB,
			os.DirFS(filepath.Join("..", "db", "migrations")),
			goose.WithDisableGlobalRegistry(true),
			goose.WithGoMigrations(migrations.GoMigrations()...),
		)
		if err != nil {
			raw.Close()
			t.Fatalf("creating goose provider: %v", err)
		}
		if _, err := provider.UpTo(context.Background(), prevVersion); err != nil {
			raw.Close()
			t.Fatalf("migrating older project to %d: %v", prevVersion, err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing older project: %v", err)
		}

		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		if response.Code != http.StatusOK {
			t.Fatalf("opening older project: %d %s", response.Code, response.Body.String())
		}

		lastMigration := allMigrations[len(allMigrations)-1]
		for _, want := range []string{
			fmt.Sprintf("event: project.opening\ndata: {\"project\":%q}\n\n", target),
			fmt.Sprintf("event: project.backing_up\ndata: {\"project\":%q}\n\n", target),
			fmt.Sprintf("event: project.upgrading\ndata: {\"project\":%q,\"migration\":%q,\"applied\":1,\"total\":1}\n\n", target, lastMigration),
			fmt.Sprintf("event: project.opened\ndata: {\"project\":%q,\"project_token\":\"%s.2\"}\n\n", target, server.RunID()),
		} {
			if got := readEventFrame(t, reader); got != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		}
	})

	t.Run("should not publish project.opening_failed when only the old project's cleanup fails", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		target := canonicalProjectPath(t, filepath.Join(dir, "cleanup.marasi"))
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		realUnlock := lifecycle.open.unlock
		lifecycle.open.unlock = func() error {
			return errors.Join(realUnlock(), errors.New("release failed"))
		}
		response := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		assertControlAPIError(t, response, http.StatusInternalServerError, "project_cleanup_failed")
		// Every event of the open is queued before it returns, so the
		// marker comes after any project.opening_failed.
		server.events.publish("test.marker", struct{}{})
		var got []string
		for {
			frame := readEventFrame(t, reader)
			if frame == "event: test.marker\ndata: {}\n\n" {
				break
			}
			if !strings.HasPrefix(frame, "event: project.upgrading\n") {
				got = append(got, frame)
			}
		}
		want := []string{
			fmt.Sprintf("event: project.opening\ndata: {\"project\":%q}\n\n", target),
			fmt.Sprintf("event: project.opened\ndata: {\"project\":%q,\"project_token\":\"%s.2\"}\n\n", target, server.RunID()),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", strings.Join(want, ""), strings.Join(got, ""))
		}
	})
}

// isProjectOpenProgress reports whether name announces a switch still in
// progress, which tests about other events skip.
func isProjectOpenProgress(name string) bool {
	return name == "project.opening" || name == "project.backing_up" || name == "project.upgrading"
}

// projectMigrationNames lists the migration files db.New applies, in order.
func projectMigrationNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, pattern := range []string{"0*_*.sql", "0*_*.go"} {
		matches, err := filepath.Glob(filepath.Join("..", "db", "migrations", pattern))
		if err != nil {
			t.Fatalf("listing migrations: %v", err)
		}
		for _, match := range matches {
			if !strings.HasSuffix(match, "_test.go") {
				names = append(names, filepath.Base(match))
			}
		}
	}
	slices.Sort(names)
	return names
}
