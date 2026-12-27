package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func TestExtensionLiveEvents_ReplayIsolationBackpressureAndRateLimits(t *testing.T) {
	t.Parallel()

	t.Run("should publish extension.event and extension.log with seq=0 without touching replay buffer or broadcaster seq", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()

		// Advance core replay buffer with 3 core events.
		publishNumbered(server.events, 1, 3)

		// Connect a live subscriber and flood live-only extension events & logs
		// well past the 4096-event replay buffer capacity (using many distinct
		// extension IDs and advancing the test clock so rate limits allow all of them).
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		server.events.now = func() time.Time { return now }

		liveResp, liveReader := connectResumedStream(t, httpServer.URL, "", "")
		defer liveResp.Body.Close()

		extID := uuid.New()
		server.events.publishExtensionLive(extID, "extension.event", extensionEvent{
			ID:        extID,
			PackageID: "tfkr/live",
			Name:      "Live",
			Event:     "ping",
			Payload:   map[string]any{"n": 1},
			Time:      now,
		})
		server.events.publishExtensionLive(extID, "extension.log", extensionLogEvent{
			ID:        extID,
			PackageID: "tfkr/live",
			Name:      "Live",
			Time:      now,
			Level:     "info",
			Source:    "print",
			Text:      "hello",
		})

		frame1 := readStreamFrame(t, liveReader)
		if frame1.id != "" || frame1.name != "extension.event" {
			t.Fatalf("\nwanted:\nlive extension.event with no SSE id\ngot:\n%+v", frame1)
		}
		frame2 := readStreamFrame(t, liveReader)
		if frame2.id != "" || frame2.name != "extension.log" {
			t.Fatalf("\nwanted:\nlive extension.log with no SSE id\ngot:\n%+v", frame2)
		}

		// Close live subscriber, then flood 5,000 live extension events/logs across
		// advancing timestamps (more than eventReplayEvents = 4096).
		liveResp.Body.Close()
		waitForSubscriberCount(t, server.events, 0)

		for i := range 5000 {
			if i%50 == 0 {
				now = now.Add(2 * time.Second)
			}
			server.events.publishExtensionLive(extID, "extension.event", extensionEvent{
				ID:        extID,
				PackageID: "tfkr/live",
				Name:      "Live",
				Event:     "flood",
				Payload:   i,
				Time:      now,
			})
		}

		// Core event #4 must get seq=4, and resuming from seq=1 must replay #2, #3, #4
		// with ZERO extension events/logs and ZERO stream.reset!
		publishNumbered(server.events, 4, 1)

		resumedResp, resumedReader := connectResumedStream(t, httpServer.URL, eventID(server.RunID(), 1), "")
		defer resumedResp.Body.Close()
		requireNumbered(t, resumedReader, server.RunID(), 2, 3)
	})

	t.Run("should drop live extension events at >=50% queue with single coalesced extension.resync without disconnecting", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		server.events.now = func() time.Time { return now }

		sub, _ := server.events.resume("")
		defer server.events.unsubscribe(sub)

		// Fill queue to exactly 511 items (< 50% of 1024).
		publishNumbered(server.events, 1, 511)
		extID := uuid.New()

		// Item 512 (< 512 before enqueue): delivered normally!
		server.events.publishExtensionLive(extID, "extension.event", map[string]int{"ok": 1})
		if got := len(sub.events); got != 512 {
			t.Fatalf("\nwanted:\n512 queued items\ngot:\n%d", got)
		}

		// Now queue length is 512 (>= 50%). Flood 1,500 extension events & logs.
		// Subscriber MUST NOT be disconnected (never stream.dropped), and EXACTLY ONE
		// coalesced live extension.resync ({"reason":"backpressure"}, seq=0) must be queued.
		for i := range 1500 {
			if i%50 == 0 {
				now = now.Add(2 * time.Second)
			}
			if i%2 == 0 {
				server.events.publishExtensionLive(extID, "extension.event", map[string]int{"drop": i})
			} else {
				server.events.publishExtensionLive(extID, "extension.log", map[string]int{"drop": i})
			}
		}

		if got := len(sub.events); got != 513 {
			t.Fatalf("\nwanted:\n513 queued items (512 + 1 coalesced extension.resync)\ngot:\n%d", got)
		}

		// Core events must still be delivered to this healthy subscriber!
		publishNumbered(server.events, 512, 2)
		if got := len(sub.events); got != 515 {
			t.Fatalf("\nwanted:\n515 queued items after 2 core events\ngot:\n%d", got)
		}

		// Drain the queue and inspect what arrived.
		resyncCount := 0
		droppedCount := 0
		extEventCount := 0
		coreCount := 0
		for len(sub.events) > 0 {
			ev := <-sub.events
			switch ev.name {
			case "n":
				coreCount++
			case "extension.event":
				extEventCount++
			case "extension.resync":
				resyncCount++
				if ev.seq != 0 || string(ev.data) != `{"reason":"backpressure"}` {
					t.Fatalf("\nwanted:\nextension.resync seq=0 {\"reason\":\"backpressure\"}\ngot:\n%+v %s", ev, ev.data)
				}
			case "stream.dropped":
				droppedCount++
			default:
				t.Fatalf("unexpected event: %+v", ev)
			}
		}
		if droppedCount != 0 || resyncCount != 1 || extEventCount != 1 || coreCount != 513 {
			t.Fatalf("\nwanted:\ndropped=0 resync=1 extEvent=1 core=513\ngot:\ndropped=%d resync=%d extEvent=%d core=%d",
				droppedCount, resyncCount, extEventCount, coreCount)
		}

		// After draining, a second backpressure episode must emit a fresh coalesced extension.resync.
		publishNumbered(server.events, 514, 512)
		now = now.Add(2 * time.Second)
		server.events.publishExtensionLive(extID, "extension.event", map[string]int{"drop_again": 1})
		server.events.publishExtensionLive(extID, "extension.event", map[string]int{"drop_again": 2})

		resyncAfterDrain := 0
		for len(sub.events) > 0 {
			ev := <-sub.events
			if ev.name == "extension.resync" {
				resyncAfterDrain++
			}
		}
		if resyncAfterDrain != 1 {
			t.Fatalf("\nwanted:\n1 fresh extension.resync after drain\ngot:\n%d", resyncAfterDrain)
		}
	})

	t.Run("should emit coalesced extension.resync without id over HTTP SSE and keep the stream open", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		server.events.now = func() time.Time { return now }

		gate := make(chan struct{})
		httpServer := httptest.NewServer(gatedEventWrites(server, gate))
		defer httpServer.Close()

		resp, reader := connectResumedStream(t, httpServer.URL, "", "")
		defer resp.Body.Close()

		// First event blocks on gatedWriter while 512 more fill the subscriber queue past 50%.
		publishNumbered(server.events, 1, 513)
		extID := uuid.New()
		for i := range 200 {
			if i%50 == 0 {
				now = now.Add(2 * time.Second)
			}
			server.events.publishExtensionLive(extID, "extension.event", map[string]int{"i": i})
		}
		publishNumbered(server.events, 514, 1)
		close(gate)

		resyncs := 0
		sawFinalCore := false
		for !sawFinalCore {
			frame := readStreamFrame(t, reader)
			switch frame.name {
			case "stream.dropped":
				t.Fatalf("extension flood must never trigger stream.dropped: %+v", frame)
			case "extension.resync":
				if frame.id != "" || frame.data != `{"reason":"backpressure"}` {
					t.Fatalf("\nwanted:\nextension.resync without id and backpressure reason\ngot:\n%+v", frame)
				}
				resyncs++
			case "n":
				if frame.id == eventID(server.RunID(), 514) {
					sawFinalCore = true
				}
			}
		}
		if resyncs != 1 {
			t.Fatalf("\nwanted:\n1 coalesced extension.resync over SSE\ngot:\n%d", resyncs)
		}

		// Stream remains alive after backpressure: subsequent core event arrives cleanly.
		publishNumbered(server.events, 515, 1)
		requireNumbered(t, reader, server.RunID(), 515, 1)
	})

	t.Run("should enforce per-extension (50/sec burst 100) and aggregate (200/sec) rate limits", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		server.events.now = func() time.Time { return now }

		sub, _ := server.events.resume("")
		defer server.events.unsubscribe(sub)

		ext1 := uuid.New()
		ext2 := uuid.New()
		ext3 := uuid.New()

		drainCount := func() int {
			n := 0
			for len(sub.events) > 0 {
				<-sub.events
				n++
			}
			return n
		}

		// 1. Single extension bursts 150 mixed events/logs at t=0 -> per-extension burst caps at 100.
		for i := range 150 {
			if i%2 == 0 {
				server.events.publishExtensionLive(ext1, "extension.event", i)
			} else {
				server.events.publishExtensionLive(ext1, "extension.log", i)
			}
		}
		if got := drainCount(); got != 100 {
			t.Fatalf("\nwanted:\n100 events in initial per-extension burst\ngot:\n%d", got)
		}

		// 2. Same timestamp t=0: ext2 bursts 100 (aggregate reaches 200), then ext3 is blocked by aggregate limit.
		for i := range 100 {
			server.events.publishExtensionLive(ext2, "extension.event", i)
		}
		if got := drainCount(); got != 100 {
			t.Fatalf("\nwanted:\n100 events for ext2 within 200 aggregate cap\ngot:\n%d", got)
		}
		for i := range 20 {
			server.events.publishExtensionLive(ext3, "extension.event", i)
		}
		if got := drainCount(); got != 0 {
			t.Fatalf("\nwanted:\n0 events for ext3 after aggregate 200/sec exhausted\ngot:\n%d", got)
		}

		// 3. Advance 1 second: ext1 refills 50 tokens (rate 50/sec), aggregate refills 200 tokens.
		now = now.Add(time.Second)
		for i := range 80 {
			server.events.publishExtensionLive(ext1, "extension.event", i)
		}
		if got := drainCount(); got != 50 {
			t.Fatalf("\nwanted:\n50 events for ext1 after 1s refill\ngot:\n%d", got)
		}

		// ext3 was never consumed at t=0 (because aggregate blocked it before consuming ext3 tokens),
		// so ext3 still has its full 100 burst while aggregate has 150 remaining.
		for i := range 120 {
			server.events.publishExtensionLive(ext3, "extension.event", i)
		}
		if got := drainCount(); got != 100 {
			t.Fatalf("\nwanted:\n100 events for ext3 (aggregate block must not drain ext3 bucket)\ngot:\n%d", got)
		}
	})
}

func newFullExtensionEventServer(t *testing.T) (*Server, *ProjectLifecycle, *listenerLifecycle) {
	t.Helper()
	var listener *listenerLifecycle
	lifecycle, proxy, dir := newTestProjectLifecycle(t, func(runtime *extensions.Runtime) error {
		return listener.ExtensionEvents(runtime)
	})
	listener = NewListenerLifecycle(proxy, io.Discard)
	t.Cleanup(func() { _ = listener.Shutdown() })
	listener.BindProject(lifecycle)
	project := canonicalProjectPath(t, filepath.Join(dir, "ext-live.marasi"))
	if err := lifecycle.Open(context.Background(), project); err != nil {
		t.Fatalf("opening project: %v", err)
	}
	server := NewServer(proxy, listener, lifecycle, func() {}, "dev", "default", project)
	if err := proxy.WithOptions(
		marasi.WithBasePipeline(),
		marasi.WithDefaultModifierPipeline(),
		marasi.WithRequestHandler(server.HandleRequest),
		marasi.WithResponseHandler(server.HandleResponse),
	); err != nil {
		t.Fatalf("configuring proxy pipeline: %v", err)
	}
	t.Cleanup(server.Close)
	return server, lifecycle, listener
}

func readUntilSSE(t *testing.T, reader *bufio.Reader, wantName string) streamFrame {
	t.Helper()
	for range 50 {
		frame := readStreamFrame(t, reader)
		if frame.name == wantName {
			return frame
		}
	}
	t.Fatalf("did not receive SSE event %q", wantName)
	return streamFrame{}
}

func TestExtensionLogsAndLiveEmitEndToEnd(t *testing.T) {
	t.Parallel()

	t.Run("should emit live-only extension.event and extension.log, record print + hook/route errors in 500-entry ring buffer and proxy logs, and expose GET /extensions/{id}/logs", func(t *testing.T) {
		server, _, listener := newFullExtensionEventServer(t)
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("origin-ok"))
		}))
		defer origin.Close()

		status, err := listener.Start(context.Background(), listenerSettings("127.0.0.1", 0))
		if err != nil {
			t.Fatalf("starting proxy listener: %v", err)
		}

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/console","name":"Console Tool","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"emit_and_print": {"readonly": false},
					"emit_oversized": {"readonly": false},
					"print_oversized": {"readonly": false},
					"flood_logs": {"readonly": false},
					"boom": {"readonly": false}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		marasi:emit("hook.seen", { path = req:url():path() })
		error("hook runtime failure")
	end,
}
`,
			"routes.lua": `
return {
	emit_and_print = function(input)
		marasi:emit("route.done", { msg = input.msg, empty = marasi.empty_object() })
		print("route printed", input.msg)
		return { ok = true }
	end,
	emit_oversized = function()
		local big = marasi.strings["repeat"](marasi.strings, "x", 65536)
		marasi:emit("too.big", big)
		return { ok = true }
	end,
	print_oversized = function()
		local big = marasi.strings["repeat"](marasi.strings, "y", 9000)
		print(big)
		return { ok = true }
	end,
	flood_logs = function(input)
		local n = input.n or 520
		for i = 1, n do
			print("bulk-" .. tostring(i))
		end
		return { count = n }
	end,
	boom = function()
		error("route runtime failure")
	end,
}
`,
		})
		if ext.Status != domain.ExtensionStatusEnabled || ext.ExtensionToken == "" {
			t.Fatalf("\nwanted:\nenabled extension\ngot:\n%+v", ext)
		}

		projectToken := formatProjectToken(server.RunID(), 1)
		validHeaders := map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": ext.ExtensionToken,
		}

		// Subscribe to /events before firing route & hook calls.
		sseResp, sseReader := connectResumedStream(t, httpServer.URL, "", "")
		defer sseResp.Body.Close()

		// 1. Route marasi:emit + print -> live-only extension.event & extension.log (seq = 0, no id:).
		fnResp := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/emit_and_print", `{"msg":"hi"}`, validHeaders)
		if fnResp.Code != http.StatusOK {
			t.Fatalf("emit_and_print: %d %s", fnResp.Code, fnResp.Body.String())
		}

		evFrame := readUntilSSE(t, sseReader, "extension.event")
		if evFrame.id != "" {
			t.Fatalf("\nwanted:\nno SSE id on extension.event\ngot:\nid=%q", evFrame.id)
		}
		var evBody map[string]any
		if err := json.Unmarshal([]byte(evFrame.data), &evBody); err != nil {
			t.Fatalf("decoding extension.event: %v", err)
		}
		if evBody["id"] != ext.ID.String() || evBody["package_id"] != "tfkr/console" || evBody["name"] != "Console Tool" || evBody["event"] != "route.done" || evBody["time"] == "" {
			t.Fatalf("\nwanted:\ncomplete extension.event fields\ngot:\n%#v", evBody)
		}
		payloadMap, _ := evBody["payload"].(map[string]any)
		if payloadMap["msg"] != "hi" {
			t.Fatalf("\nwanted:\npayload.msg=hi\ngot:\n%#v", evBody["payload"])
		}

		logFrame := readUntilSSE(t, sseReader, "extension.log")
		if logFrame.id != "" {
			t.Fatalf("\nwanted:\nno SSE id on extension.log\ngot:\nid=%q", logFrame.id)
		}
		var logBody map[string]any
		if err := json.Unmarshal([]byte(logFrame.data), &logBody); err != nil {
			t.Fatalf("decoding extension.log: %v", err)
		}
		if logBody["id"] != ext.ID.String() || logBody["package_id"] != "tfkr/console" || logBody["name"] != "Console Tool" ||
			logBody["level"] != "info" || logBody["source"] != "print" || logBody["text"] != "route printed\thi" {
			t.Fatalf("\nwanted:\nextension.log print entry\ngot:\n%#v", logBody)
		}

		// 2. Oversized marasi:emit (>64 KiB) rejected with 400 lua_error.
		overEmit := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/emit_oversized", `{}`)
		if overEmit.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 lua_error for >64 KiB emit\ngot:\n%d %s", overEmit.Code, overEmit.Body.String())
		}
		// Drain the route runtime error log event from overEmit.
		_ = readUntilSSE(t, sseReader, "extension.log")

		// 3. Oversized print (>8 KiB) truncated to 8 KiB on SSE and ring buffer.
		overPrint := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/print_oversized", `{}`)
		if overPrint.Code != http.StatusOK {
			t.Fatalf("print_oversized: %d %s", overPrint.Code, overPrint.Body.String())
		}
		truncFrame := readUntilSSE(t, sseReader, "extension.log")
		var truncBody map[string]any
		if err := json.Unmarshal([]byte(truncFrame.data), &truncBody); err != nil {
			t.Fatalf("decoding truncated log: %v", err)
		}
		if text, _ := truncBody["text"].(string); len(text) != extensions.MaxExtensionLogLineBytes {
			t.Fatalf("\nwanted:\ntruncated 8 KiB log text\ngot:\nlen=%d", len(text))
		}

		// 4. Route runtime error -> 400 lua_error + extension.log (level=error, source=route) + Proxy log (GET /logs).
		boomResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/boom", `{}`)
		if boomResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 lua_error\ngot:\n%d %s", boomResp.Code, boomResp.Body.String())
		}
		routeErrFrame := readUntilSSE(t, sseReader, "extension.log")
		var routeErrBody map[string]any
		_ = json.Unmarshal([]byte(routeErrFrame.data), &routeErrBody)
		if routeErrFrame.id != "" || routeErrBody["level"] != "error" || routeErrBody["source"] != "route" || !strings.Contains(routeErrBody["text"].(string), "route runtime failure") {
			t.Fatalf("\nwanted:\nlive route error extension.log\ngot:\nid=%q %#v", routeErrFrame.id, routeErrBody)
		}

		// 5. Real proxied HTTP request triggering hooks.lua -> hook emit + hook runtime error in extension.log + Proxy log.
		proxyURL, err := url.Parse("http://" + *status.ProxyListener)
		if err != nil {
			t.Fatalf("parsing proxy url: %v", err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
		proxiedResp, err := client.Get(origin.URL + "/hook-trigger")
		if err != nil {
			t.Fatalf("proxied GET: %v", err)
		}
		_, _ = io.ReadAll(proxiedResp.Body)
		proxiedResp.Body.Close()

		hookEvFrame := readUntilSSE(t, sseReader, "extension.event")
		if hookEvFrame.id != "" || !strings.Contains(hookEvFrame.data, `"event":"hook.seen"`) {
			t.Fatalf("\nwanted:\nlive hook extension.event\ngot:\n%+v", hookEvFrame)
		}
		hookErrFrame := readUntilSSE(t, sseReader, "extension.log")
		var hookErrBody map[string]any
		_ = json.Unmarshal([]byte(hookErrFrame.data), &hookErrBody)
		if hookErrFrame.id != "" || hookErrBody["level"] != "error" || hookErrBody["source"] != "hook" || !strings.Contains(hookErrBody["text"].(string), "hook runtime failure") {
			t.Fatalf("\nwanted:\nlive hook error extension.log\ngot:\nid=%q %#v", hookErrFrame.id, hookErrBody)
		}

		// 6. Verify Proxy logs (GET /logs) recorded BOTH the route runtime error and the hook runtime error.
		var foundRouteProxyLog, foundHookProxyLog bool
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && (!foundRouteProxyLog || !foundHookProxyLog) {
			logsResp := requestControlAPI(server, http.MethodGet, "/logs", "")
			var proxyLogs struct {
				Items []struct {
					Level       string     `json:"level"`
					Message     string     `json:"message"`
					ExtensionID *uuid.UUID `json:"extension_id"`
				} `json:"items"`
			}
			decodeResponse(t, logsResp, &proxyLogs)
			for _, item := range proxyLogs.Items {
				if item.ExtensionID != nil && *item.ExtensionID == ext.ID && item.Level == "ERROR" {
					if strings.Contains(item.Message, "route runtime failure") {
						foundRouteProxyLog = true
					}
					if strings.Contains(item.Message, "hook runtime failure") {
						foundHookProxyLog = true
					}
				}
			}
			if !foundRouteProxyLog || !foundHookProxyLog {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if !foundRouteProxyLog || !foundHookProxyLog {
			t.Fatalf("\nwanted:\nboth route and hook errors in Proxy logs\ngot:\nroute=%v hook=%v", foundRouteProxyLog, foundHookProxyLog)
		}

		// 7. Admitted GET /extensions/{id}/logs returns unified entries + validates precondition tokens.
		staleProj := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+ext.ID.String()+"/logs", "", map[string]string{
			"X-Marasi-Project-Token": server.RunID() + ".999",
		})
		if staleProj.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", staleProj.Code, staleProj.Body.String())
		}
		staleExt := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+ext.ID.String()+"/logs", "", map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": "stale-token",
		})
		if staleExt.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 extension_changed\ngot:\n%d %s", staleExt.Code, staleExt.Body.String())
		}
		notFound := requestControlAPI(server, http.MethodGet, "/extensions/"+uuid.NewString()+"/logs", "")
		if notFound.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 not_found\ngot:\n%d %s", notFound.Code, notFound.Body.String())
		}

		extLogsResp := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+ext.ID.String()+"/logs", "", validHeaders)
		if extLogsResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}/logs: %d %s", extLogsResp.Code, extLogsResp.Body.String())
		}
		var extLogs struct {
			Items []extensions.ExtensionLog `json:"items"`
		}
		decodeResponse(t, extLogsResp, &extLogs)
		var sawPrint, sawRouteErr, sawHookErr bool
		for _, item := range extLogs.Items {
			if item.Source == "print" && item.Level == "info" && item.Text == "route printed\thi" {
				sawPrint = true
			}
			if item.Source == "route" && item.Level == "error" && strings.Contains(item.Text, "route runtime failure") {
				sawRouteErr = true
			}
			if item.Source == "hook" && item.Level == "error" && strings.Contains(item.Text, "hook runtime failure") {
				sawHookErr = true
			}
		}
		if !sawPrint || !sawRouteErr || !sawHookErr {
			t.Fatalf("\nwanted:\nprint, route error, and hook error in GET /extensions/{id}/logs\ngot:\n%+v", extLogs.Items)
		}

		// 8. 500-entry ring buffer eviction observable over GET /extensions/{id}/logs.
		floodResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/flood_logs", `{"n":520}`)
		if floodResp.Code != http.StatusOK {
			t.Fatalf("flood_logs: %d %s", floodResp.Code, floodResp.Body.String())
		}
		afterFlood := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String()+"/logs", "")
		if afterFlood.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}/logs after flood: %d %s", afterFlood.Code, afterFlood.Body.String())
		}
		var ringLogs struct {
			Items []extensions.ExtensionLog `json:"items"`
		}
		decodeResponse(t, afterFlood, &ringLogs)
		if len(ringLogs.Items) != extensions.MaxExtensionLogEntries {
			t.Fatalf("\nwanted:\n%d entries in ring buffer\ngot:\n%d", extensions.MaxExtensionLogEntries, len(ringLogs.Items))
		}
		if ringLogs.Items[0].Text != "bulk-21" || ringLogs.Items[len(ringLogs.Items)-1].Text != "bulk-520" {
			t.Fatalf("\nwanted:\nring oldest=bulk-21 newest=bulk-520\ngot:\noldest=%q newest=%q", ringLogs.Items[0].Text, ringLogs.Items[len(ringLogs.Items)-1].Text)
		}
	})
}

func TestExtensionAssetsRoute_HardenedServingAndGating(t *testing.T) {
	t.Parallel()

	t.Run("should serve enabled package assets with hardened headers, enforce tokens/statuses, and refuse missing or invalid paths", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		projectToken := formatProjectToken(server.RunID(), 1)

		htmlBytes := `<!doctype html><script>alert(1)</script>`
		jsBytes := `console.log("nested");`
		rawBytes := "\x00\x01\x02opaque-binary"

		// 1. Install untrusted package first -> 409 extension_untrusted.
		archive := buildExtensionZip(t, map[string]string{
			"manifest.json":          `{"id":"tfkr/assets-ext","name":"Assets Ext","version":"1.0.0"}`,
			"index.json":             `{"hooks":[],"routes":{"ping":{"readonly":true}}}`,
			"routes.lua":             `local h = require("helper"); return { ping = { readonly = true, handler = function() return h.val end } }`,
			"lib/helper.lua":         `return { val = "secret-lua" }`,
			"assets/index.html":      htmlBytes,
			"assets/nested/app.js":   jsBytes,
			"assets/blob.unknownext": rawBytes,
			"assets/a;b=c.txt":       "semicolon-name",
		})
		instResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", archive, map[string]string{"Content-Type": "application/zip"})
		if instResp.Code != http.StatusOK {
			t.Fatalf("install: %d %s", instResp.Code, instResp.Body.String())
		}
		var installed extensionInstallationDetail
		decodeResponse(t, instResp, &installed)
		if installed.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted\ngot:\n%s", installed.Status)
		}

		assetBase := "/extensions/" + installed.ID.String() + "/assets/"
		untrustedResp := requestControlAPI(server, http.MethodGet, assetBase+"index.html", "")
		if untrustedResp.Code != http.StatusConflict || !strings.Contains(untrustedResp.Body.String(), `"extension_untrusted"`) {
			t.Fatalf("\nwanted:\n409 extension_untrusted\ngot:\n%d %s", untrustedResp.Code, untrustedResp.Body.String())
		}

		// 2. Approve package -> enabled.
		appResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
		if appResp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", appResp.Code, appResp.Body.String())
		}
		var enabled extensionInstallationDetail
		decodeResponse(t, appResp, &enabled)
		if enabled.Status != domain.ExtensionStatusEnabled || enabled.ExtensionToken == "" {
			t.Fatalf("\nwanted:\nenabled with token\ngot:\n%+v", enabled)
		}

		validHeaders := map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": enabled.ExtensionToken,
		}

		assertHardenedHeaders := func(t *testing.T, resp *httptest.ResponseRecorder, wantFilename string) {
			t.Helper()
			if got := resp.Header().Get("Content-Security-Policy"); got != "sandbox" {
				t.Fatalf("\nwanted:\nContent-Security-Policy: sandbox\ngot:\n%q", got)
			}
			if got := resp.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("\nwanted:\nX-Content-Type-Options: nosniff\ngot:\n%q", got)
			}
			if got := resp.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("\nwanted:\nCache-Control: no-store\ngot:\n%q", got)
			}
			disp := resp.Header().Get("Content-Disposition")
			mediaType, params, err := mime.ParseMediaType(disp)
			if err != nil || mediaType != "attachment" || params["filename"] != wantFilename {
				t.Fatalf("\nwanted:\nContent-Disposition attachment with filename=%q\ngot:\n%q (err=%v)", wantFilename, disp, err)
			}
		}

		// 3. Serve HTML, nested JS, unknown-extension binary, and semicolon filename.
		htmlResp := requestControlAPIWithHeaders(server, http.MethodGet, assetBase+"index.html", "", validHeaders)
		if htmlResp.Code != http.StatusOK || htmlResp.Body.String() != htmlBytes {
			t.Fatalf("\nwanted:\n200 html bytes\ngot:\n%d %q", htmlResp.Code, htmlResp.Body.String())
		}
		assertHardenedHeaders(t, htmlResp, "index.html")
		if ct := htmlResp.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("\nwanted:\ntext/html Content-Type\ngot:\n%q", ct)
		}

		jsResp := requestControlAPIWithHeaders(server, http.MethodGet, assetBase+"nested/app.js", "", validHeaders)
		if jsResp.Code != http.StatusOK || jsResp.Body.String() != jsBytes {
			t.Fatalf("\nwanted:\n200 js bytes\ngot:\n%d %q", jsResp.Code, jsResp.Body.String())
		}
		assertHardenedHeaders(t, jsResp, "app.js")

		binResp := requestControlAPIWithHeaders(server, http.MethodGet, assetBase+"blob.unknownext", "", validHeaders)
		if binResp.Code != http.StatusOK || binResp.Body.String() != rawBytes {
			t.Fatalf("\nwanted:\n200 binary bytes\ngot:\n%d %q", binResp.Code, binResp.Body.String())
		}
		assertHardenedHeaders(t, binResp, "blob.unknownext")
		if ct := binResp.Header().Get("Content-Type"); ct != "application/octet-stream" {
			t.Fatalf("\nwanted:\napplication/octet-stream\ngot:\n%q", ct)
		}

		semiResp := requestControlAPIWithHeaders(server, http.MethodGet, assetBase+"a;b=c.txt", "", validHeaders)
		if semiResp.Code != http.StatusOK || semiResp.Body.String() != "semicolon-name" {
			t.Fatalf("\nwanted:\n200 semicolon filename bytes\ngot:\n%d %q", semiResp.Code, semiResp.Body.String())
		}
		assertHardenedHeaders(t, semiResp, "a;b=c.txt")

		// 4. Precondition tokens enforced on asset reads.
		badProj := requestControlAPIWithHeaders(server, http.MethodGet, assetBase+"index.html", "", map[string]string{
			"X-Marasi-Project-Token": server.RunID() + ".999",
		})
		if badProj.Code != http.StatusConflict || !strings.Contains(badProj.Body.String(), `"project_changed"`) {
			t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", badProj.Code, badProj.Body.String())
		}
		badExt := requestControlAPIWithHeaders(server, http.MethodGet, assetBase+"index.html", "", map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": "wrong-token",
		})
		if badExt.Code != http.StatusConflict || !strings.Contains(badExt.Body.String(), `"extension_changed"`) {
			t.Fatalf("\nwanted:\n409 extension_changed\ngot:\n%d %s", badExt.Code, badExt.Body.String())
		}

		// 5. Missing asset -> 404; nonexistent extension -> 404; invalid UUID -> 400.
		missingAsset := requestControlAPI(server, http.MethodGet, assetBase+"does-not-exist.txt", "")
		if missingAsset.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 for missing asset\ngot:\n%d %s", missingAsset.Code, missingAsset.Body.String())
		}
		missingExt := requestControlAPI(server, http.MethodGet, "/extensions/"+uuid.NewString()+"/assets/index.html", "")
		if missingExt.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 for missing extension\ngot:\n%d %s", missingExt.Code, missingExt.Body.String())
		}
		badID := requestControlAPI(server, http.MethodGet, "/extensions/not-a-uuid/assets/index.html", "")
		if badID.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for invalid UUID\ngot:\n%d %s", badID.Code, badID.Body.String())
		}

		// 6. Invalid / traversal / non-asset paths -> 400 (never 301, never leaking manifest or lib).
		for _, badPath := range []string{
			"",
			"../manifest.json",
			"../lib/helper.lua",
			"..%2Fmanifest.json",
			"..%2Flib%2Fhelper.lua",
			"nested/../../manifest.json",
			"./index.html",
			"nested/./app.js",
			"nested//app.js",
			`nested\app.js`,
			"nested%5Capp.js",
			"index%00.html",
			"nested/",
		} {
			req := httptest.NewRequest(http.MethodGet, assetBase+badPath, nil)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("path %q:\nwanted:\n400 bad_request\ngot:\n%d %s", badPath, rec.Code, rec.Body.String())
			}
		}

		// 7. Disabled extension -> 409 extension_disabled.
		disResp := requestControlAPI(server, http.MethodPost, "/extensions/"+enabled.ID.String()+"/enable", `{"enabled":false}`)
		if disResp.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", disResp.Code, disResp.Body.String())
		}
		disabledAsset := requestControlAPI(server, http.MethodGet, assetBase+"index.html", "")
		if disabledAsset.Code != http.StatusConflict || !strings.Contains(disabledAsset.Body.String(), `"extension_disabled"`) {
			t.Fatalf("\nwanted:\n409 extension_disabled\ngot:\n%d %s", disabledAsset.Code, disabledAsset.Body.String())
		}

		// 8. Removed (dormant) extension -> 409 extension_removed.
		remResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+enabled.ID.String()+"?delete_data=false", "")
		if remResp.Code != http.StatusOK {
			t.Fatalf("remove dormant: %d %s", remResp.Code, remResp.Body.String())
		}
		removedAsset := requestControlAPI(server, http.MethodGet, assetBase+"index.html", "")
		if removedAsset.Code != http.StatusConflict || !strings.Contains(removedAsset.Body.String(), `"extension_removed"`) {
			t.Fatalf("\nwanted:\n409 extension_removed\ngot:\n%d %s", removedAsset.Code, removedAsset.Body.String())
		}

		// 9. Error (quarantined index_mismatch) extension -> 409 extension_error.
		errExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json":     `{"id":"tfkr/bad-index-assets","name":"Bad Index","version":"1.0.0"}`,
			"index.json":        `{"hooks":[],"routes":{"ping":{"readonly":true}}}`,
			"routes.lua":        `return { ping = { readonly = false, handler = function() return "x" end } }`,
			"assets/index.html": `<h1>quarantined</h1>`,
		})
		if errExt.Status != domain.ExtensionStatusError {
			t.Fatalf("\nwanted:\nstatus=error\ngot:\n%s", errExt.Status)
		}
		errAsset := requestControlAPI(server, http.MethodGet, "/extensions/"+errExt.ID.String()+"/assets/index.html", "")
		if errAsset.Code != http.StatusConflict || !strings.Contains(errAsset.Body.String(), `"extension_error"`) {
			t.Fatalf("\nwanted:\n409 extension_error\ngot:\n%d %s", errAsset.Code, errAsset.Body.String())
		}
	})
}
