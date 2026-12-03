package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

func TestServiceEvents(t *testing.T) {
	t.Parallel()

	t.Run("should connect and flush an event stream", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, _ := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()
	})

	t.Run("should accept explicit broad and missing accept headers", func(t *testing.T) {
		for _, accept := range []string{"text/event-stream", "*/*", ""} {
			server := newTestServer(nil, func() {})
			httpServer := httptest.NewServer(server)
			request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/events", nil)
			if err != nil {
				t.Fatalf("creating request: %v", err)
			}
			if accept != "" {
				request.Header.Set("Accept", accept)
			}

			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatalf("connecting with Accept %q: %v", accept, err)
			}
			if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
				response.Body.Close()
				httpServer.Close()
				t.Fatalf("\nAccept %q wanted:\ntext/event-stream\ngot:\n%s", accept, got)
			}
			response.Body.Close()
			httpServer.Close()
		}
	})

	t.Run("should reject non-GET methods", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		for _, method := range []string{http.MethodHead, http.MethodPost} {
			request, err := http.NewRequest(method, httpServer.URL+"/events", nil)
			if err != nil {
				t.Fatalf("creating %s request: %v", method, err)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatalf("sending %s request: %v", method, err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("\n%s wanted:\n%d\ngot:\n%d", method, http.StatusMethodNotAllowed, response.StatusCode)
			}
		}
	})

	t.Run("should frame publications with the run id and a sequence number", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, reader := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()

		server.events.publish("traffic.request", struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		}{ID: "0193802f-f0e7-73d9-a764-06d21e367809", Path: "/a?b=c"})

		want := "id: " + server.RunID() + ".1\nevent: traffic.request\ndata: {\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"path\":\"/a?b=c\"}\n\n"
		if got := readRawEventFrame(t, reader); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should flush heartbeat comments without waiting fifteen seconds", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		server.heartbeatInterval = time.Millisecond
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, reader := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()

		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat: %v", err)
		}
		blank, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat terminator: %v", err)
		}
		if got := line + blank; got != ": heartbeat\n\n" {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", ": heartbeat\\n\\n", got)
		}
	})

	t.Run("should wait for an idle interval after a publication before heartbeating", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		server.heartbeatInterval = 80 * time.Millisecond
		// The bubble's clock moves only when every goroutine in it waits, so
		// the intervals are exact however loaded the machine is.
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil)
			stream := &streamRecorder{header: http.Header{}}
			served := make(chan struct{})
			go func() {
				defer close(served)
				server.serveEvents(stream, request)
			}()
			defer func() { cancel(); <-served }()

			time.Sleep(50 * time.Millisecond)
			server.events.publish("traffic.request", map[string]string{"path": "/active"})
			synctest.Wait()
			published := "event: traffic.request\ndata: {\"path\":\"/active\"}\n\n"
			if got := stream.text(); !strings.HasSuffix(got, published) || strings.Contains(got, "heartbeat") {
				t.Fatalf("\nwanted publication before heartbeat\ngot:\n%s", got)
			}

			time.Sleep(80*time.Millisecond - time.Nanosecond)
			synctest.Wait()
			if got := stream.text(); strings.Contains(got, "heartbeat") {
				t.Fatalf("\nwanted:\nno heartbeat during the new idle interval\ngot:\n%s", got)
			}

			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if got := stream.text(); !strings.HasSuffix(got, published+": heartbeat\n\n") {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", ": heartbeat\\n\\n after the publication", got)
			}
		})
	})

	t.Run("should send publications in order to concurrent subscribers", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		firstResponse, first := connectEventStream(t, httpServer.URL)
		defer firstResponse.Body.Close()
		secondResponse, second := connectEventStream(t, httpServer.URL)
		defer secondResponse.Body.Close()

		server.events.publish("first", map[string]string{"value": "one"})
		server.events.publish("second", map[string]string{"value": "two"})

		wantFirst := "event: first\ndata: {\"value\":\"one\"}\n\n"
		wantSecond := "event: second\ndata: {\"value\":\"two\"}\n\n"
		for name, reader := range map[string]*bufio.Reader{"first subscriber": first, "second subscriber": second} {
			if got := readEventFrame(t, reader); got != wantFirst {
				t.Fatalf("\n%s wanted:\n%s\ngot:\n%s", name, wantFirst, got)
			}
			if got := readEventFrame(t, reader); got != wantSecond {
				t.Fatalf("\n%s wanted:\n%s\ngot:\n%s", name, wantSecond, got)
			}
		}
	})

	t.Run("should remove a subscriber when its request is cancelled", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, _ := connectEventStream(t, httpServer.URL)

		if err := response.Body.Close(); err != nil {
			t.Fatalf("closing event stream: %v", err)
		}
		waitForSubscriberCount(t, server.events, 0)
	})

	t.Run("should close streams without a final event during service shutdown", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, reader := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()

		stopResponse, err := http.Post(httpServer.URL+"/service/stop", "", nil)
		if err != nil {
			t.Fatalf("stopping service: %v", err)
		}
		stopResponse.Body.Close()

		if _, err := reader.ReadString('\n'); err == nil {
			t.Fatal("\nwanted:\nclosed stream\ngot:\nmore stream data")
		}
	})

	t.Run("should publish request and response handler values on the event stream", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, reader := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")

		if err := server.HandleRequest(domain.ProxyRequest{
			ID:          id,
			Scheme:      "https",
			Method:      "GET",
			Host:        "example.com",
			Path:        "/a?b=c",
			Raw:         []byte("raw request"),
			Metadata:    map[string]any{"foo": "bar", "prettified-request": "pretty request", "prettified-response": "pretty response"},
			RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if err := server.HandleResponse(domain.ProxyResponse{
			ID:          id,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "application/json",
			Length:      "12",
			Raw:         []byte("raw response"),
			Metadata:    map[string]any{"foo": "bar", "prettified-request": "pretty request", "prettified-response": "pretty response"},
			RespondedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
		}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if got := readEventFrame(t, reader); got != "event: traffic.request\ndata: {\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a?b=c\",\"metadata\":{\"foo\":\"bar\"},\"requested_at\":\"2026-01-02T03:04:05Z\",\"sitemap_node\":\"https://example.com/a\",\"client_protocol\":\"http/1.1\",\"origin_protocol\":\"http/1.1\"}\n\n" {
			t.Fatalf("\nwanted exact traffic.request frame\ngot:\n%s", got)
		}
		if got := readEventFrame(t, reader); got != "event: traffic.response\ndata: {\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"status\":\"200 OK\",\"status_code\":200,\"content_type\":\"application/json\",\"length\":\"12\",\"metadata\":{\"foo\":\"bar\"},\"responded_at\":\"2026-01-02T03:04:06Z\",\"upstream_proxy\":null}\n\n" {
			t.Fatalf("\nwanted exact traffic.response frame\ngot:\n%s", got)
		}
	})

	t.Run("should publish an abandoned checkpoint item with its request_id and reason", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, reader := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()

		if err := server.HandleCheckpointAbandoned(domain.CheckpointItem{
			ID:   uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809"),
			Type: domain.CheckpointTypeResponse,
		}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if err := server.HandleCheckpointAbandoned(domain.CheckpointItem{
			ID:           uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780b"),
			Type:         domain.CheckpointTypeWebSocket,
			ConnectionID: uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780c"),
			RequestID:    uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a"),
		}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		wantHTTP := "event: checkpoint.dropped\ndata: {\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"type\":\"response\",\"request_id\":null,\"reason\":\"abandoned\"}\n\n"
		if got := readEventFrame(t, reader); got != wantHTTP {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantHTTP, got)
		}
		wantWebSocket := "event: checkpoint.dropped\ndata: {\"id\":\"0193802f-f0e7-73d9-a764-06d21e36780b\",\"type\":\"websocket\",\"request_id\":\"0193802f-f0e7-73d9-a764-06d21e36780a\",\"reason\":\"abandoned\"}\n\n"
		if got := readEventFrame(t, reader); got != wantWebSocket {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantWebSocket, got)
		}
	})

	t.Run("should return nil from handlers when a subscriber queue fills", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, _ := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()

		done := make(chan error, 1)
		go func() {
			for range eventQueueSize + 1 {
				if err := server.HandleRequest(domain.ProxyRequest{Path: "/overflow"}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("\nwanted:\nhandlers to return while the subscriber is not reading\ngot:\nblocked publication")
		}
	})
}

func TestProjectOpenEvents(t *testing.T) {
	t.Parallel()

	t.Run("should frame project open progress for event clients", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		response, reader := connectEventStream(t, httpServer.URL)
		defer response.Body.Close()

		lifecycle.opening("/projects/next.marasi")
		lifecycle.upgrading("/projects/next.marasi", db.MigrationStep{Migration: "00026_pair_route.sql", Applied: 1, Total: 2})
		lifecycle.openingFailed("/projects/next.marasi", errors.New("applying migration: disk full"))

		for _, want := range []string{
			"event: project.opening\ndata: {\"project\":\"/projects/next.marasi\"}\n\n",
			"event: project.upgrading\ndata: {\"project\":\"/projects/next.marasi\",\"migration\":\"00026_pair_route.sql\",\"applied\":1,\"total\":2}\n\n",
			"event: project.opening_failed\ndata: {\"project\":\"/projects/next.marasi\",\"error\":\"applying migration: disk full\"}\n\n",
		} {
			if got := readEventFrame(t, reader); got != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		}
	})
}

func TestListenerEvents(t *testing.T) {
	t.Parallel()

	t.Run("should not replay normal service startup", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		if _, err := lifecycle.Start(context.Background(), listenerSettings("127.0.0.1", 0)); err != nil {
			t.Fatalf("starting initial listener: %v", err)
		}
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		server.heartbeatInterval = time.Millisecond
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat after startup: %v", err)
		}
		blank, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat terminator: %v", err)
		}
		if line+blank != ": heartbeat\n\n" {
			t.Fatalf("\nwanted:\nno startup event\ngot:\n%s", line+blank)
		}
	})

	t.Run("should publish completed state changes in order and keep no-ops silent", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		server.heartbeatInterval = 500 * time.Millisecond
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()

		startedResponse := requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		if startedResponse.Code != http.StatusOK {
			t.Fatalf("starting listener: %d %s", startedResponse.Code, startedResponse.Body.String())
		}
		var started ListenerStatus
		if err := json.Unmarshal(startedResponse.Body.Bytes(), &started); err != nil {
			t.Fatalf("decoding listener start: %v", err)
		}
		address := statusAddress(t, started)
		_, activePort, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatalf("splitting active listener endpoint: %v", err)
		}
		activeEndpoint := fmt.Sprintf(`{"address":"127.0.0.1","port":%s}`, activePort)
		requestListener(t, server, http.MethodPost, "/listener/update", activeEndpoint)
		requestListener(t, server, http.MethodPost, "/listener/start", activeEndpoint)
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("occupying listener endpoint: %v", err)
		}
		defer occupied.Close()
		requestListener(t, server, http.MethodPost, "/listener/update", fmt.Sprintf(`{"address":"127.0.0.1","port":%d}`, occupied.Addr().(*net.TCPAddr).Port))
		updatedResponse := requestListener(t, server, http.MethodPost, "/listener/update", `{"address":"127.0.0.1","port":0}`)
		var updated ListenerStatus
		if err := json.Unmarshal(updatedResponse.Body.Bytes(), &updated); err != nil {
			t.Fatalf("decoding listener update: %v", err)
		}
		requestListener(t, server, http.MethodPost, "/listener/stop", "")
		requestListener(t, server, http.MethodPost, "/listener/stop", "")

		want := []string{
			fmt.Sprintf("event: listener.started\ndata: {\"status\":\"active\",\"proxy_listener\":%q}\n\n", address),
			fmt.Sprintf("event: listener.updated\ndata: {\"status\":\"active\",\"proxy_listener\":%q}\n\n", statusAddress(t, updated)),
			"event: listener.stopped\ndata: {\"status\":\"inactive\",\"proxy_listener\":null,\"reason\":\"requested\"}\n\n",
		}
		for _, expected := range want {
			if got := readEventFrame(t, reader); got != expected {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", expected, got)
			}
		}
		heartbeat, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat after listener events: %v", err)
		}
		blank, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading heartbeat terminator: %v", err)
		}
		if heartbeat+blank != ": heartbeat\n\n" {
			t.Fatalf("\nwanted:\nno extra listener event\ngot:\n%s", heartbeat+blank)
		}
	})

	t.Run("should publish requested stop when WebSocket closure fails", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()
		requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		readEventFrame(t, reader)
		proxy.cleanupErr = errors.New("closing WebSockets failed")

		response := requestListener(t, server, http.MethodPost, "/listener/stop", "")
		if response.Code != http.StatusOK || response.Body.String() != "{\"status\":\"inactive\",\"proxy_listener\":null}\n" {
			t.Fatalf("\nwanted:\n200 inactive listener\ngot:\n%d %s", response.Code, response.Body.String())
		}
		want := "event: listener.stopped\ndata: {\"status\":\"inactive\",\"proxy_listener\":null,\"reason\":\"requested\"}\n\n"
		if got := readEventFrame(t, reader); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should publish one updated event when WebSocket closure fails", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()
		requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		readEventFrame(t, reader)
		proxy.cleanupErr = errors.New("closing WebSockets failed")

		response := requestListener(t, server, http.MethodPost, "/listener/update", `{"address":"127.0.0.1","port":0}`)
		if response.Code != http.StatusOK {
			t.Fatalf("updating listener: %d %s", response.Code, response.Body.String())
		}
		status := lifecycle.Status()
		want := fmt.Sprintf("event: listener.updated\ndata: {\"status\":\"active\",\"proxy_listener\":%q}\n\n", statusAddress(t, status))
		if got := readEventFrame(t, reader); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should publish failed stop instead of update success when replacement fails before readiness", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()
		requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		readEventFrame(t, reader)
		proxy.serve = func(net.Listener) error { return errors.New("replacement failed before readiness") }

		response := requestListener(t, server, http.MethodPost, "/listener/update", `{"address":"127.0.0.1","port":0}`)
		assertListenerError(t, response, http.StatusConflict, "listener_unavailable")
		want := "event: listener.stopped\ndata: {\"status\":\"inactive\",\"proxy_listener\":null,\"reason\":\"failed\"}\n\n"
		if got := readEventFrame(t, reader); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should publish failed stop after an unexpected serve failure", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()
		if _, err := lifecycle.Start(context.Background(), listenerSettings("127.0.0.1", 0)); err != nil {
			t.Fatalf("starting listener: %v", err)
		}
		readEventFrame(t, reader)
		served := <-proxy.served
		if err := served.Close(); err != nil {
			t.Fatalf("failing listener: %v", err)
		}

		want := "event: listener.stopped\ndata: {\"status\":\"inactive\",\"proxy_listener\":null,\"reason\":\"failed\"}\n\n"
		if got := readEventFrame(t, reader); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should preserve an unexpected failure that races with replacement", func(t *testing.T) {
		proxy := newListenerTestProxy()
		secondBind := make(chan struct{})
		releaseBind := make(chan struct{})
		bindCalls := 0
		proxy.bind = func(address, port string) (net.Listener, error) {
			bindCalls++
			if bindCalls == 2 {
				close(secondBind)
				<-releaseBind
			}
			return net.Listen("tcp", net.JoinHostPort(address, port))
		}
		proxy.serve = func(listener net.Listener) error {
			_, err := listener.Accept()
			return err
		}
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")
		httpServer := httptest.NewServer(server)
		defer httpServer.Close()
		stream, reader := connectEventStream(t, httpServer.URL)
		defer stream.Body.Close()
		requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		readEventFrame(t, reader)
		old := <-proxy.served
		updateDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			updateDone <- requestListener(t, server, http.MethodPost, "/listener/update", `{"address":"127.0.0.1","port":0}`)
		}()
		<-secondBind
		if err := old.Close(); err != nil {
			t.Fatalf("failing old listener: %v", err)
		}
		// Wait until the lifecycle records the failure, then restore its notification.
		ended := <-lifecycle.serveEnded
		lifecycle.serveEnded <- ended
		close(releaseBind)
		response := <-updateDone
		if response.Code != http.StatusOK {
			t.Fatalf("updating after serving failure: %d %s", response.Code, response.Body.String())
		}

		failed := "event: listener.stopped\ndata: {\"status\":\"inactive\",\"proxy_listener\":null,\"reason\":\"failed\"}\n\n"
		if got := readEventFrame(t, reader); got != failed {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", failed, got)
		}
		updated := lifecycle.Status()
		wantUpdated := fmt.Sprintf("event: listener.updated\ndata: {\"status\":\"active\",\"proxy_listener\":%q}\n\n", statusAddress(t, updated))
		if got := readEventFrame(t, reader); got != wantUpdated {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantUpdated, got)
		}
	})
}

func connectEventStream(t *testing.T, url string) (*http.Response, *bufio.Reader) {
	t.Helper()
	response, err := http.Get(url + "/events")
	if err != nil {
		t.Fatalf("connecting to events: %v", err)
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		response.Body.Close()
		t.Fatalf("\nwanted:\ntext/event-stream\ngot:\n%s", got)
	}
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		response.Body.Close()
		t.Fatalf("reading connected comment: %v", err)
	}
	blank, err := reader.ReadString('\n')
	if err != nil {
		response.Body.Close()
		t.Fatalf("reading connected comment terminator: %v", err)
	}
	if got := line + blank; got != ": connected\n\n" {
		response.Body.Close()
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", ": connected\\n\\n", got)
	}
	return response, reader
}

// readEventFrame reads one SSE frame and returns it without its id line,
// failing unless that id is from this run.
func readEventFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	id, frame := readEventFrameWithID(t, reader)
	if id != "" && !strings.HasPrefix(id, processRunID+".") {
		t.Fatalf("\nwanted:\nan id from run %s\ngot:\n%s", processRunID, id)
	}
	return frame
}

// readEventFrameWithID reads one SSE frame and returns its id and the frame
// without its id line.
func readEventFrameWithID(t *testing.T, reader *bufio.Reader) (string, string) {
	t.Helper()
	var id, frame string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading event frame: %v", err)
		}
		if after, ok := strings.CutPrefix(line, "id: "); ok && frame == "" && id == "" {
			id = strings.TrimSuffix(after, "\n")
			continue
		}
		frame += line
		if line == "\n" {
			// An idle stream sends heartbeats, which a slow step can let in
			// between the events a test waits for.
			if frame == ": heartbeat\n\n" {
				frame = ""
				continue
			}
			return id, frame
		}
	}
}

// readRawEventFrame reads one SSE frame exactly as written.
func readRawEventFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var frame string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading event frame: %v", err)
		}
		frame += line
		if line == "\n" {
			return frame
		}
	}
}

func waitForSubscriberCount(t *testing.T, broadcaster *eventBroadcaster, want int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		broadcaster.mu.Lock()
		got := len(broadcaster.subscribers)
		broadcaster.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("subscriber count did not reach %d", want)
}

func TestEventBroadcaster(t *testing.T) {
	t.Parallel()

	t.Run("should carry a gRPC pair's grpc_status on traffic.response and leave it out for any other pair", func(t *testing.T) {
		broadcaster := newEventBroadcaster()
		subscriber := broadcaster.subscribe()
		defer broadcaster.unsubscribe(subscriber)

		status := 3
		broadcaster.publishResponse(domain.ProxyResponse{StatusCode: 200, GRPCStatus: &status})
		broadcaster.publishResponse(domain.ProxyResponse{StatusCode: 200})

		if got := string((<-subscriber.events).data); !strings.Contains(got, `"grpc_status":3`) {
			t.Fatalf("\nwanted:\n\"grpc_status\":3\ngot:\n%s", got)
		}
		if got := string((<-subscriber.events).data); strings.Contains(got, "grpc_status") {
			t.Fatalf("\nwanted:\nno grpc_status\ngot:\n%s", got)
		}
	})

	t.Run("should publish exact request and response events", func(t *testing.T) {
		broadcaster := newEventBroadcaster()
		subscriber := broadcaster.subscribe()
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")

		broadcaster.publishRequest(domain.ProxyRequest{
			ID:          id,
			Scheme:      "https",
			Method:      "GET",
			Host:        "example.com",
			Path:        "/a?b=c",
			Raw:         []byte("raw request"),
			Metadata:    map[string]any{"foo": "bar", "prettified-request": "pretty request", "prettified-response": "pretty response"},
			RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		})
		broadcaster.publishResponse(domain.ProxyResponse{
			ID:          id,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "application/json",
			Length:      "12",
			Raw:         []byte("raw response"),
			Metadata:    map[string]any{"foo": "bar", "prettified-request": "pretty request", "prettified-response": "pretty response"},
			RespondedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
		})

		requestEvent := <-subscriber.events
		if requestEvent.name != "traffic.request" {
			t.Fatalf("\nwanted:\ntraffic.request\ngot:\n%s", requestEvent.name)
		}
		wantRequest := `{"id":"0193802f-f0e7-73d9-a764-06d21e367809","number":0,"scheme":"https","method":"GET","host":"example.com","path":"/a?b=c","metadata":{"foo":"bar"},"requested_at":"2026-01-02T03:04:05Z","sitemap_node":"https://example.com/a","client_protocol":"http/1.1","origin_protocol":"http/1.1"}`
		if got := string(requestEvent.data); got != wantRequest {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantRequest, got)
		}

		responseEvent := <-subscriber.events
		if responseEvent.name != "traffic.response" {
			t.Fatalf("\nwanted:\ntraffic.response\ngot:\n%s", responseEvent.name)
		}
		wantResponse := `{"id":"0193802f-f0e7-73d9-a764-06d21e367809","status":"200 OK","status_code":200,"content_type":"application/json","length":"12","metadata":{"foo":"bar"},"responded_at":"2026-01-02T03:04:06Z","upstream_proxy":null}`
		if got := string(responseEvent.data); got != wantResponse {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantResponse, got)
		}
	})

	t.Run("should send one encoding to multiple subscribers in publication order", func(t *testing.T) {
		broadcaster := newEventBroadcaster()
		first := broadcaster.subscribe()
		second := broadcaster.subscribe()

		broadcaster.publishRequest(domain.ProxyRequest{Path: "/first"})
		broadcaster.publishResponse(domain.ProxyResponse{Status: "second"})

		firstRequest := <-first.events
		firstResponse := <-first.events
		secondRequest := <-second.events
		secondResponse := <-second.events
		if firstRequest.name != "traffic.request" || firstResponse.name != "traffic.response" {
			t.Fatalf("\nwanted:\ntraffic.request then traffic.response\ngot:\n%s then %s", firstRequest.name, firstResponse.name)
		}
		if secondRequest.name != "traffic.request" || secondResponse.name != "traffic.response" {
			t.Fatalf("\nwanted:\ntraffic.request then traffic.response\ngot:\n%s then %s", secondRequest.name, secondResponse.name)
		}
		if &firstRequest.data[0] != &secondRequest.data[0] {
			t.Fatal("\nwanted:\nshared encoded request bytes\ngot:\ndifferent byte slices")
		}
		if &firstResponse.data[0] != &secondResponse.data[0] {
			t.Fatal("\nwanted:\nshared encoded response bytes\ngot:\ndifferent byte slices")
		}
	})

	t.Run("should remove an unsubscribed subscriber", func(t *testing.T) {
		broadcaster := newEventBroadcaster()
		subscriber := broadcaster.subscribe()

		broadcaster.unsubscribe(subscriber)
		broadcaster.unsubscribe(subscriber)
		broadcaster.publishRequest(domain.ProxyRequest{})

		select {
		case <-subscriber.done:
		default:
			t.Fatal("\nwanted:\nsubscriber closed\ngot:\nsubscriber open")
		}
		if got := len(broadcaster.subscribers); got != 0 {
			t.Fatalf("\nwanted:\n0 subscribers\ngot:\n%d", got)
		}
		if got := len(subscriber.events); got != 0 {
			t.Fatalf("\nwanted:\n0 queued events\ngot:\n%d", got)
		}
		if _, open := <-subscriber.events; open {
			t.Fatal("\nwanted:\nsubscriber queue closed\ngot:\nsubscriber queue open")
		}
	})

	t.Run("should disconnect only a subscriber whose queue overflows", func(t *testing.T) {
		broadcaster := newEventBroadcaster()
		slow := broadcaster.subscribe()
		healthy := broadcaster.subscribe()

		for index := range eventQueueSize + 1 {
			broadcaster.publishRequest(domain.ProxyRequest{Path: fmt.Sprintf("/%d", index)})
			select {
			case <-healthy.events:
			default:
				t.Fatalf("\nwanted:\nhealthy subscriber event %d\ngot:\nno event", index)
			}
		}

		select {
		case <-slow.done:
		default:
			t.Fatal("\nwanted:\noverflowed subscriber closed\ngot:\nsubscriber open")
		}
		select {
		case <-healthy.done:
			t.Fatal("\nwanted:\nhealthy subscriber open\ngot:\nsubscriber closed")
		default:
		}
		if got := len(broadcaster.subscribers); got != 1 {
			t.Fatalf("\nwanted:\n1 subscriber\ngot:\n%d", got)
		}

		broadcaster.publishResponse(domain.ProxyResponse{Status: "still connected"})
		if got := (<-healthy.events).name; got != "traffic.response" {
			t.Fatalf("\nwanted:\ntraffic.response\ngot:\n%s", got)
		}
	})

	t.Run("should support concurrent publication subscription and cancellation", func(t *testing.T) {
		broadcaster := newEventBroadcaster()
		start := make(chan struct{})
		finished := make(chan struct{}, 3)

		go func() {
			<-start
			for range 100 {
				broadcaster.publishRequest(domain.ProxyRequest{})
			}
			finished <- struct{}{}
		}()
		for range 2 {
			go func() {
				<-start
				for range 100 {
					subscriber := broadcaster.subscribe()
					broadcaster.unsubscribe(subscriber)
				}
				finished <- struct{}{}
			}()
		}

		close(start)
		for range 3 {
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("concurrent broadcaster operation timed out")
			}
		}
	})
}

// streamRecorder is an http.ResponseWriter and http.Flusher that keeps what
// was written, safe to read while a handler writes.
type streamRecorder struct {
	header http.Header
	mu     sync.Mutex
	body   strings.Builder
}

func (r *streamRecorder) Header() http.Header { return r.header }
func (r *streamRecorder) WriteHeader(int)     {}
func (r *streamRecorder) Flush()              {}

func (r *streamRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.Write(p)
}

func (r *streamRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String()
}
