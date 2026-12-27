package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

func TestProjectTokenExposure(t *testing.T) {
	t.Parallel()

	t.Run("should return open-project generation from Admit and expose project_token in status and project.opened", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)

		// Initial open has generation 1.
		release1, gen1, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting initial project: %v", err)
		}
		release1()
		if gen1 != 1 {
			t.Fatalf("\nwanted:\ngeneration 1 on initial open\ngot:\n%d", gen1)
		}

		wantToken1 := fmt.Sprintf("%s.1", server.RunID())
		statusResp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		if statusResp.Code != http.StatusOK {
			t.Fatalf("GET /service/status: %d %s", statusResp.Code, statusResp.Body.String())
		}
		var status struct {
			API          int    `json:"api"`
			RunID        string `json:"run_id"`
			ProjectToken string `json:"project_token"`
		}
		decodeResponse(t, statusResp, &status)
		if status.API != 1 {
			t.Fatalf("\nwanted:\napi 1\ngot:\n%d", status.API)
		}
		if status.ProjectToken != wantToken1 {
			t.Fatalf("\nwanted:\nproject_token %q\ngot:\n%q", wantToken1, status.ProjectToken)
		}

		// Subscribe to SSE before switching projects.
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		nextProject := canonicalProjectPath(t, filepath.Join(dir, "next.marasi"))
		openResp := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(nextProject))
		if openResp.Code != http.StatusOK {
			t.Fatalf("POST /project/open: %d %s", openResp.Code, openResp.Body.String())
		}

		wantToken2 := fmt.Sprintf("%s.2", server.RunID())
		var openedPayload struct {
			Project      string `json:"project"`
			ProjectToken string `json:"project_token"`
		}
		for {
			frame := readEventFrame(t, reader)
			if !strings.HasPrefix(frame, "event: project.opened\n") {
				continue
			}
			_, data, found := strings.Cut(frame, "\ndata: ")
			if !found {
				t.Fatalf("malformed project.opened frame: %q", frame)
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &openedPayload); err != nil {
				t.Fatalf("decoding project.opened data %q: %v", data, err)
			}
			break
		}
		if openedPayload.Project != nextProject || openedPayload.ProjectToken != wantToken2 {
			t.Fatalf("\nwanted:\nproject=%q project_token=%q\ngot:\n%+v", nextProject, wantToken2, openedPayload)
		}

		release2, gen2, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting switched project: %v", err)
		}
		release2()
		if gen2 != 2 {
			t.Fatalf("\nwanted:\ngeneration 2 after switch\ngot:\n%d", gen2)
		}

		statusResp2 := requestControlAPI(server, http.MethodGet, "/service/status", "")
		decodeResponse(t, statusResp2, &status)
		if status.ProjectToken != wantToken2 {
			t.Fatalf("\nwanted:\nproject_token %q after switch\ngot:\n%q", wantToken2, status.ProjectToken)
		}

		// Switching back increments generation monotonically to 3.
		currentProject := canonicalProjectPath(t, filepath.Join(dir, "current.marasi"))
		if resp := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(currentProject)); resp.Code != http.StatusOK {
			t.Fatalf("switching back: %d %s", resp.Code, resp.Body.String())
		}
		wantToken3 := fmt.Sprintf("%s.3", server.RunID())
		statusResp3 := requestControlAPI(server, http.MethodGet, "/service/status", "")
		decodeResponse(t, statusResp3, &status)
		if status.ProjectToken != wantToken3 {
			t.Fatalf("\nwanted:\nproject_token %q after second switch\ngot:\n%q", wantToken3, status.ProjectToken)
		}
	})

	t.Run("should reflect a different run_id in project_token for another service instance run", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		server.runID = "different-run-id"

		statusResp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		var status struct {
			RunID        string `json:"run_id"`
			ProjectToken string `json:"project_token"`
		}
		decodeResponse(t, statusResp, &status)
		if status.RunID != "different-run-id" || status.ProjectToken != "different-run-id.1" {
			t.Fatalf("\nwanted:\nrun_id=different-run-id project_token=different-run-id.1\ngot:\n%+v", status)
		}
	})
}

func TestControlAddressCORSAllowsTokenHeaders(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	_, _, address := startTestControlAddress(t, server)

	req, err := http.NewRequest(http.MethodOptions, "http://"+address+"/traffic", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "X-Marasi-Project-Token, X-Marasi-Extension-Token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("\nwanted:\n204\ngot:\n%d", res.StatusCode)
	}
	const want = "Authorization, Content-Type, If-Match, X-Marasi-Project-Token, X-Marasi-Extension-Token"
	if got := res.Header.Get("Access-Control-Allow-Headers"); got != want {
		t.Fatalf("\nwanted:\nAccess-Control-Allow-Headers: %s\ngot:\n%q", want, got)
	}
}

func assertProjectChanged(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusConflict {
		t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", response.Code, response.Body.String())
	}
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	decodeResponse(t, response, &payload)
	if payload.Error != "project_changed" {
		t.Fatalf("\nwanted:\nerror project_changed\ngot:\n%+v", payload)
	}
}

func TestProjectTokenAdmittedRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should allow omitted or matching tokens and reject stale or malformed tokens across admitted routes", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)
		token1 := fmt.Sprintf("%s.1", server.RunID())

		// Omitting X-Marasi-Project-Token continues to work unchanged.
		omitted := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"note","name":"Omitted","body":{"v":1}}`)
		if omitted.Code != http.StatusOK {
			t.Fatalf("create document without token: %d %s", omitted.Code, omitted.Body.String())
		}

		// Matching token succeeds on admitted routes (documents, launchpad, manual-admit extension, jobs rebuild).
		matchingDoc := requestControlAPIWithHeaders(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"note","name":"Matched","body":{"v":2}}`, map[string]string{"X-Marasi-Project-Token": token1})
		if matchingDoc.Code != http.StatusOK {
			t.Fatalf("create document with matching token: %d %s", matchingDoc.Code, matchingDoc.Body.String())
		}
		matchingExt := requestControlAPIWithHeaders(server, http.MethodPost, "/extension", `{"name":"tokext","lua_content":"-- ok"}`, map[string]string{"X-Marasi-Project-Token": token1})
		if matchingExt.Code != http.StatusOK {
			t.Fatalf("add extension with matching token: %d %s", matchingExt.Code, matchingExt.Body.String())
		}
		var extDetail struct {
			ID uuid.UUID `json:"id"`
		}
		decodeResponse(t, matchingExt, &extDetail)

		// Malformed tokens are rejected with 409 project_changed before executing work.
		for _, bad := range []string{
			"",
			"   ",
			"not-a-token",
			server.RunID(),
			server.RunID() + ".",
			server.RunID() + ".abc",
			"other-run.1",
			server.RunID() + ".99",
		} {
			res := requestControlAPIWithHeaders(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"note","name":"ShouldNotCreate","body":{}}`, map[string]string{"X-Marasi-Project-Token": bad})
			assertProjectChanged(t, res)
		}

		// Switch to a second project so token1 becomes stale (generation 2).
		nextProject := canonicalProjectPath(t, filepath.Join(dir, "second.marasi"))
		if resp := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(nextProject)); resp.Code != http.StatusOK {
			t.Fatalf("opening second project: %d %s", resp.Code, resp.Body.String())
		}
		stale := map[string]string{"X-Marasi-Project-Token": token1}

		// Admitted routes + manual-admit routes all reject stale token1 with 409 project_changed.
		for _, tc := range []struct {
			name   string
			method string
			path   string
			body   string
		}{
			{"traffic list", http.MethodGet, "/traffic", ""},
			{"document create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"note","name":"Stale","body":{}}`},
			{"document list", http.MethodGet, "/documents/client/marasi-app", ""},
			{"launchpad create", http.MethodPost, "/launchpad", `{"name":"StalePad"}`},
			{"upstream proxy selection", http.MethodPut, "/upstream-proxy-selection", `{"name":""}`},
			{"project export", http.MethodGet, "/project/export", ""},
			{"manual-admit extension add", http.MethodPost, "/extension", `{"name":"staleext","lua_content":"-- nope"}`},
			{"manual-admit extension update", http.MethodPost, "/extension/" + extDetail.ID.String(), `{"lua_content":"-- nope"}`},
			{"manual-admit extension call", http.MethodPost, "/extension/" + extDetail.ID.String() + "/call", `{"function":"foo"}`},
			{"manual-admit extension delete", http.MethodDelete, "/extension/" + extDetail.ID.String(), ""},
			{"manual-admit websocket inject", http.MethodPost, "/websocket/" + uuid.NewString() + "/inject", `{"direction":"client_to_server","opcode":1,"payload":""}`},
			{"manual-admit stream inject", http.MethodPost, "/stream/" + uuid.NewString() + "/inject", `{"direction":"request","payload":""}`},
			{"jobs rebuild", http.MethodPost, "/jobs/sitemap/rebuild", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, stale)
				assertProjectChanged(t, res)
			})
		}

		// Verify none of the rejected writes mutated the second project.
		docs := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		if docs.Code != http.StatusOK || !strings.Contains(docs.Body.String(), `"items":[]`) {
			t.Fatalf("\nwanted:\nno documents in second project\ngot:\n%d %s", docs.Code, docs.Body.String())
		}
		pads := requestControlAPI(server, http.MethodGet, "/launchpad", "")
		if pads.Code != http.StatusOK || !strings.Contains(pads.Body.String(), `"items":[]`) {
			t.Fatalf("\nwanted:\nno launchpads in second project\ngot:\n%d %s", pads.Code, pads.Body.String())
		}
	})

	t.Run("should reject a request carrying the old token after waiting through a concurrent project switch", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		token1 := fmt.Sprintf("%s.1", server.RunID())
		target := canonicalProjectPath(t, filepath.Join(dir, "raced.marasi"))

		// Hold an existing admission so the switch pauses at handoff.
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

		// Issue a write carrying token1 while the switch is in progress.
		// It must wait on admission, then fail post-admission with 409 project_changed.
		writeResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			writeResult <- requestControlAPIWithHeaders(
				server,
				http.MethodPost,
				"/documents/client/marasi-app",
				`{"kind":"note","name":"Raced","body":{"raced":true}}`,
				map[string]string{"X-Marasi-Project-Token": token1},
			)
		}()
		select {
		case got := <-writeResult:
			release()
			t.Fatalf("\nwanted:\nwrite waiting on admission until switch finishes\ngot:\n%d %s", got.Code, got.Body.String())
		case <-time.After(50 * time.Millisecond):
		}

		// Let the switch complete (publishing generation 2).
		release()
		if openResp := <-openResult; openResp.Code != http.StatusOK {
			t.Fatalf("opening target: %d %s", openResp.Code, openResp.Body.String())
		}
		res := <-writeResult
		assertProjectChanged(t, res)

		// The raced write must not have landed in the new project.
		docs := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		if docs.Code != http.StatusOK || !strings.Contains(docs.Body.String(), `"items":[]`) {
			t.Fatalf("\nwanted:\nno raced documents in target project\ngot:\n%d %s", docs.Code, docs.Body.String())
		}
	})
}

func TestProjectTokenLaunchRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should allow matching token and reject stale or malformed tokens before dialing origin", func(t *testing.T) {
		var originHits atomic.Int32
		received := make(chan string, 4)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originHits.Add(1)
			received <- r.URL.Path
			w.WriteHeader(http.StatusOK)
		}))
		defer origin.Close()

		server, lifecycle, dir, _ := newProjectOpenServer(t)
		proxy := lifecycle.proxy
		if err := proxy.WithOptions(
			marasi.WithLaunchStartedHandler(server.HandleLaunchStarted),
			marasi.WithLaunchFinishedHandler(server.HandleLaunchFinished),
			marasi.WithBasePipeline(),
		); err != nil {
			t.Fatalf("installing pipeline: %v", err)
		}
		serveProjectProxy(t, proxy)

		launchpadID, err := proxy.LaunchpadRepo.CreateLaunchpad("TokPad", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}
		token1 := fmt.Sprintf("%s.1", server.RunID())

		// Matching token launches and reaches origin.
		okResp := requestControlAPIWithHeaders(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", launchBody(origin, "/allowed"), map[string]string{"X-Marasi-Project-Token": token1})
		if okResp.Code != http.StatusOK {
			t.Fatalf("launch with matching token: %d %s", okResp.Code, okResp.Body.String())
		}
		select {
		case path := <-received:
			if path != "/allowed" {
				t.Fatalf("wanted /allowed, got %q", path)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for allowed launch at origin")
		}

		// Malformed token is rejected before dialing.
		badResp := requestControlAPIWithHeaders(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", launchBody(origin, "/malformed"), map[string]string{"X-Marasi-Project-Token": "bad-token"})
		assertProjectChanged(t, badResp)

		// Raw launch with stale token is rejected before dialing.
		host, portStr, _ := net.SplitHostPort(origin.Listener.Addr().String())
		port, _ := strconv.Atoi(portStr)
		rawPayload := base64.StdEncoding.EncodeToString([]byte("GET /raw-stale HTTP/1.1\r\nHost: " + origin.Listener.Addr().String() + "\r\n\r\n"))
		rawBody := fmt.Sprintf(`{"mode":"raw","raw":%q,"target":{"host":%q,"port":%d,"tls":false}}`, rawPayload, host, port)

		// Switch project so token1 becomes stale (generation 2).
		nextProject := canonicalProjectPath(t, filepath.Join(dir, "launch-next.marasi"))
		if resp := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(nextProject)); resp.Code != http.StatusOK {
			t.Fatalf("opening next project: %d %s", resp.Code, resp.Body.String())
		}
		stale := map[string]string{"X-Marasi-Project-Token": token1}
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", launchBody(origin, "/stale-normal"), stale))
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", rawBody, stale))
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, "/launch", "", stale))
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, "/launch/"+uuid.NewString()+"/cancel", "", stale))
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, "/launch/connection", fmt.Sprintf(`{"host":%q,"port":%d,"tls":false}`, host, port), stale))

		time.Sleep(100 * time.Millisecond)
		if hits := originHits.Load(); hits != 1 {
			t.Fatalf("\nwanted:\n1 origin hit (only the allowed launch)\ngot:\n%d", hits)
		}
	})

	t.Run("should reject a launch carrying the old token after waiting through a concurrent project switch without dialing", func(t *testing.T) {
		var originHits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer origin.Close()

		server, lifecycle, dir, _ := newProjectOpenServer(t)
		proxy := lifecycle.proxy
		if err := proxy.WithOptions(marasi.WithBasePipeline()); err != nil {
			t.Fatalf("installing pipeline: %v", err)
		}
		serveProjectProxy(t, proxy)

		launchpadID, err := proxy.LaunchpadRepo.CreateLaunchpad("RacePad", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}
		token1 := fmt.Sprintf("%s.1", server.RunID())
		target := canonicalProjectPath(t, filepath.Join(dir, "launch-raced.marasi"))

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

		launchResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			launchResult <- requestControlAPIWithHeaders(
				server,
				http.MethodPost,
				"/launchpad/"+launchpadID.String()+"/launch",
				launchBody(origin, "/raced"),
				map[string]string{"X-Marasi-Project-Token": token1},
			)
		}()
		select {
		case got := <-launchResult:
			release()
			t.Fatalf("\nwanted:\nlaunch waiting on admission until switch completes\ngot:\n%d %s", got.Code, got.Body.String())
		case <-time.After(50 * time.Millisecond):
		}

		release()
		if openResp := <-openResult; openResp.Code != http.StatusOK {
			t.Fatalf("opening target: %d %s", openResp.Code, openResp.Body.String())
		}
		assertProjectChanged(t, <-launchResult)

		time.Sleep(100 * time.Millisecond)
		if hits := originHits.Load(); hits != 0 {
			t.Fatalf("\nwanted:\n0 origin hits for raced stale launch\ngot:\n%d", hits)
		}
	})
}

func TestProjectTokenCheckpointSettlementRoutes(t *testing.T) {
	t.Parallel()

	installCheckpoint := func(t *testing.T, proxy *marasi.Proxy) {
		t.Helper()
		if err := proxy.WithOptions(marasi.WithExtension(&domain.Extension{
			Name:    "checkpoint",
			ID:      uuid.MustParse("01937d13-9632-75b1-9e73-c5129b06fa8c"),
			Enabled: true,
			LuaContent: `
				function interceptRequest(request)
					return false
				end
				function interceptResponse(response)
					return false
				end
			`,
		})); err != nil {
			t.Fatalf("loading checkpoint: %v", err)
		}
		proxy.SetIntercept(true)
	}

	t.Run("should validate X-Marasi-Project-Token non-blockingly during a pending project switch without deadlocking", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		installCheckpoint(t, lifecycle.proxy)
		token1 := fmt.Sprintf("%s.1", server.RunID())
		stale := map[string]string{"X-Marasi-Project-Token": fmt.Sprintf("%s.99", server.RunID())}
		malformed := map[string]string{"X-Marasi-Project-Token": "malformed"}
		valid := map[string]string{"X-Marasi-Project-Token": token1}

		responseID, holdDone := startCheckpointHTTPResponseHold(t, lifecycle.proxy)
		waitForCheckpointItems(t, lifecycle.proxy, 1)

		target := canonicalProjectPath(t, filepath.Join(dir, "checkpoint-switch.marasi"))
		waitPrepared := awaitTargetPrepared(t, lifecycle)
		openResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			openResult <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		}()
		waitPrepared()
		waitForProjectPause(t, lifecycle)

		// While the switch waits on the held Checkpoint item, stale/malformed
		// settles fail immediately with 409 project_changed without deadlocking
		// and leave the item held.
		for _, tc := range []struct {
			name    string
			method  string
			path    string
			body    string
			headers map[string]string
		}{
			{"single forward stale", http.MethodPost, "/checkpoint/" + responseID.String() + "/forward", `{}`, stale},
			{"single drop stale", http.MethodPost, "/checkpoint/" + responseID.String() + "/drop", `{}`, stale},
			{"bulk forward stale", http.MethodPost, "/checkpoint/forward", fmt.Sprintf(`{"ids":[%q]}`, responseID), stale},
			{"bulk drop stale", http.MethodPost, "/checkpoint/drop", fmt.Sprintf(`{"ids":[%q]}`, responseID), stale},
			{"single drop malformed", http.MethodPost, "/checkpoint/" + responseID.String() + "/drop", `{}`, malformed},
			{"list stale", http.MethodGet, "/checkpoint", "", stale},
			{"intercept flag stale", http.MethodPost, "/checkpoint/intercept", `{"intercept":false}`, stale},
		} {
			resCh := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				resCh <- requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, tc.headers)
			}()
			select {
			case res := <-resCh:
				assertProjectChanged(t, res)
			case <-time.After(10 * time.Second):
				t.Fatalf("%s deadlocked waiting on project switch", tc.name)
			}
		}
		if len(lifecycle.proxy.CheckpointItems()) != 1 {
			t.Fatalf("\nwanted:\nheld item untouched after rejected settles\ngot:\n%d items", len(lifecycle.proxy.CheckpointItems()))
		}

		// Settling with the current open project's token succeeds without
		// deadlocking and unblocks the waiting project switch.
		dropCh := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			dropCh <- requestControlAPIWithHeaders(server, http.MethodPost, "/checkpoint/"+responseID.String()+"/drop", `{}`, valid)
		}()
		select {
		case res := <-dropCh:
			if res.Code != http.StatusOK {
				t.Fatalf("dropping held item with valid token: %d %s", res.Code, res.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("valid drop deadlocked waiting on project switch")
		}
		if err := receiveCheckpointHold(t, holdDone); !errors.Is(err, errHoldDropped) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", errHoldDropped, err)
		}
		select {
		case res := <-openResult:
			if res.Code != http.StatusOK {
				t.Fatalf("opening target after drop: %d %s", res.Code, res.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("project switch did not finish after held item was dropped")
		}

		// After the switch, token1 is now stale (generation 2).
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, "/checkpoint/forward", fmt.Sprintf(`{"ids":[%q]}`, uuid.New()), valid))
		assertProjectChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, "/checkpoint/drop", fmt.Sprintf(`{"ids":[%q]}`, uuid.New()), valid))
	})

	t.Run("should allow bulk forward with matching or omitted token", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		installCheckpoint(t, lifecycle.proxy)
		token1 := fmt.Sprintf("%s.1", server.RunID())

		id1, done1 := startCheckpointHTTPResponseHold(t, lifecycle.proxy)
		waitForCheckpointItems(t, lifecycle.proxy, 1)
		res := requestControlAPIWithHeaders(server, http.MethodPost, "/checkpoint/forward", fmt.Sprintf(`{"ids":[%q]}`, id1), map[string]string{"X-Marasi-Project-Token": token1})
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"done":1`) {
			t.Fatalf("bulk forward with matching token: %d %s", res.Code, res.Body.String())
		}
		if err := receiveCheckpointHold(t, done1); err != nil {
			t.Fatalf("forwarded hold returned error: %v", err)
		}

		// Omitted header still works unchanged.
		id2, done2 := startCheckpointHTTPResponseHold(t, lifecycle.proxy)
		waitForCheckpointItems(t, lifecycle.proxy, 1)
		res2 := requestControlAPI(server, http.MethodPost, "/checkpoint/"+id2.String()+"/forward", `{}`)
		if res2.Code != http.StatusOK {
			t.Fatalf("single forward omitting token: %d %s", res2.Code, res2.Body.String())
		}
		if err := receiveCheckpointHold(t, done2); err != nil {
			t.Fatalf("forwarded hold returned error: %v", err)
		}
	})
}
