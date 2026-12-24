package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// newListeningProxy serves a proxy with the base pipeline and no modifiers,
// so a launch reaches the origin through the listener as it does in a service.
// The options apply after the defaults and before the proxy serves, since the
// writer reads the repositories while it runs.
func newListeningProxy(t *testing.T, options ...func(*marasi.Proxy) error) *marasi.Proxy {
	t.Helper()
	database, err := db.New(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	repo := db.NewProxyRepo(database)
	t.Cleanup(func() { repo.Close() })
	proxy, err := marasi.New(append([]func(*marasi.Proxy) error{
		marasi.WithConfigDir(t.TempDir()),
		marasi.WithDefaultRepositories(repo),
		marasi.WithLogHandler(func(domain.Log) error { return nil }),
		marasi.WithBasePipeline(),
	}, options...)...)
	if err != nil {
		t.Fatalf("creating proxy: %v", err)
	}
	listener, err := proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		t.Fatalf("creating proxy listener: %v", err)
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- proxy.Serve(listener) }()
	t.Cleanup(func() {
		proxy.Close()
		select {
		case <-serveResult:
		case <-time.After(30 * time.Second):
			t.Error("proxy serve did not stop")
		}
	})
	return proxy
}

// newLaunchServer serves launches for one launchpad through a listening
// proxy. With listening false the proxy has no listener, so a launch fails
// to reach it.
func newLaunchServer(t *testing.T, launchpadID uuid.UUID, listening bool) *Server {
	t.Helper()
	repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{launchpadID: {ID: launchpadID, Name: "Login"}}}
	proxy := &marasi.Proxy{}
	if listening {
		proxy = newListeningProxy(t)
	}
	proxy.LaunchpadRepo = repo
	server := newTestServer(proxy, func() {})
	if err := proxy.WithOptions(
		marasi.WithLaunchStartedHandler(server.HandleLaunchStarted),
		marasi.WithLaunchFinishedHandler(server.HandleLaunchFinished),
	); err != nil {
		t.Fatalf("installing launch handlers: %v", err)
	}
	return server
}

func launchBody(origin *httptest.Server, path string) string {
	raw := "GET " + path + " HTTP/1.1\r\nHost: " + strings.TrimPrefix(origin.URL, "http://") + "\r\n\r\n"
	return `{"raw":"` + base64.StdEncoding.EncodeToString([]byte(raw)) + `","scheme":"http"}`
}

func startLaunch(t *testing.T, server *Server, launchpadID uuid.UUID, body string) uuid.UUID {
	t.Helper()
	response := requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", body)
	var started struct {
		LaunchID uuid.UUID `json:"launch_id"`
		Status   string    `json:"status"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil || response.Code != http.StatusOK {
		t.Fatalf("\nwanted:\n200 start response\ngot:\n%d %s", response.Code, response.Body.String())
	}
	want := `{"launch_id":"` + started.LaunchID.String() + `","status":"pending"}` + "\n"
	if response.Body.String() != want {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, response.Body.String())
	}
	return started.LaunchID
}

func TestLaunchControlAPI(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should start a launch and publish started then completed", func(t *testing.T) {
		received := make(chan *http.Request, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- r
		}))
		defer origin.Close()
		server := newLaunchServer(t, launchpadID, true)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		id := startLaunch(t, server, launchpadID, launchBody(origin, "/login"))

		if request := <-received; request.URL.Path != "/login" || request.Header.Get("x-marasi-launch-id") != "" {
			t.Fatalf("\nwanted:\n/login with no launch id field\ngot:\n%s with launch %q", request.URL.Path, request.Header.Get("x-marasi-launch-id"))
		}
		record := `{"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"%s"}`
		for _, want := range []string{
			"launch.started " + strings.Replace(record, "%s", "pending", 1),
			"launch.completed " + strings.Replace(record, "%s", "completed", 1),
		} {
			if got := nextEvent(subscriber, 5*time.Second); got != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		}
	})

	t.Run("should publish launch.failed with its reason", func(t *testing.T) {
		// A proxy that is not listening cannot be reached: a network error.
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		server := newLaunchServer(t, launchpadID, false)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		id := startLaunch(t, server, launchpadID, launchBody(closed, "/gone"))

		nextEvent(subscriber, 5*time.Second)
		want := `launch.failed {"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"failed","reason":"network_error"}`
		if got := nextEvent(subscriber, 5*time.Second); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should list and read pending launches", func(t *testing.T) {
		release := make(chan struct{})
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
		}))
		defer origin.Close()
		defer close(release)
		server := newLaunchServer(t, launchpadID, true)

		id := startLaunch(t, server, launchpadID, launchBody(origin, "/slow"))

		record := `{"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"pending"}`
		if response := requestLaunchpad(server, http.MethodGet, "/launch", ""); response.Code != http.StatusOK || response.Body.String() != `{"items":[`+record+`]}`+"\n" {
			t.Fatalf("\nwanted:\n200 {\"items\":[%s]}\ngot:\n%d %s", record, response.Code, response.Body.String())
		}
		if response := requestLaunchpad(server, http.MethodGet, "/launch/"+id.String(), ""); response.Code != http.StatusOK || response.Body.String() != record+"\n" {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", record, response.Code, response.Body.String())
		}
	})

	t.Run("should keep an empty list stable and reject unknown or bad ids", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		if response := requestLaunchpad(server, http.MethodGet, "/launch", ""); response.Code != http.StatusOK || response.Body.String() != "{\"items\":[]}\n" {
			t.Fatalf("\nwanted:\n200 {\"items\":[]}\ngot:\n%d %s", response.Code, response.Body.String())
		}
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodGet, "/launch/0193802f-f0e7-73d9-a764-06d21e367809", ""), http.StatusNotFound, "not_found")
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodGet, "/launch/not-a-uuid", ""), http.StatusBadRequest, "bad_request")
	})

	t.Run("should cancel a pending launch and publish launch.cancelled", func(t *testing.T) {
		received := make(chan struct{}, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- struct{}{}
			<-r.Context().Done()
		}))
		defer origin.Close()
		server := newLaunchServer(t, launchpadID, true)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		id := startLaunch(t, server, launchpadID, launchBody(origin, "/slow"))
		<-received

		record := `{"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"cancelled"}`
		if response := requestLaunchpad(server, http.MethodPost, "/launch/"+id.String()+"/cancel", ""); response.Code != http.StatusOK || response.Body.String() != record+"\n" {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", record, response.Code, response.Body.String())
		}
		nextEvent(subscriber, 5*time.Second)
		if got, want := nextEvent(subscriber, 5*time.Second), "launch.cancelled "+record; got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should refuse to cancel a finished launch with its final status", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{row: &domain.RequestResponseRow{
			Request: domain.ProxyRequest{ID: id},
			Metadata: map[string]any{
				"launchpad":    true,
				"launchpad_id": launchpadID.String(),
				"launch":       map[string]any{"status": "failed", "reason": "upstream_error"},
			},
		}}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})

		response := requestLaunchpad(server, http.MethodPost, "/launch/"+id.String()+"/cancel", "")

		want := `{"error":"launch_finished","launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"failed","reason":"upstream_error"}` + "\n"
		if response.Code != http.StatusConflict || response.Body.String() != want {
			t.Fatalf("\nwanted:\n409 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
	})

	t.Run("should read a finished launch from its stored pair", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{row: &domain.RequestResponseRow{
			Request: domain.ProxyRequest{ID: id},
			Metadata: map[string]any{
				"launchpad":    true,
				"launchpad_id": launchpadID.String(),
				"launch":       map[string]any{"status": "cancelled"},
			},
		}}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})

		response := requestLaunchpad(server, http.MethodGet, "/launch/"+id.String(), "")

		want := `{"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"cancelled"}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
	})

	t.Run("should interrupt a launch held at Checkpoint when the project switches", func(t *testing.T) {
		received := make(chan struct{}, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- struct{}{}
		}))
		defer origin.Close()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		proxy := lifecycle.proxy
		held := make(chan struct{}, 1)
		if err := proxy.WithOptions(
			marasi.WithLaunchStartedHandler(server.HandleLaunchStarted),
			marasi.WithLaunchFinishedHandler(server.HandleLaunchFinished),
			marasi.WithInterceptHandler(func(domain.CheckpointItem) error { held <- struct{}{}; return nil }),
			marasi.WithBasePipeline(),
			marasi.WithDefaultModifierPipeline(),
		); err != nil {
			t.Fatalf("installing pipeline: %v", err)
		}
		listener, err := proxy.GetListener("127.0.0.1", "0")
		if err != nil {
			t.Fatalf("creating proxy listener: %v", err)
		}
		serveResult := make(chan error, 1)
		go func() { serveResult <- proxy.Serve(listener) }()
		t.Cleanup(func() {
			_ = proxy.CloseTransport()
			<-serveResult
		})
		launchpad, err := proxy.LaunchpadRepo.CreateLaunchpad("Login", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		id := startLaunch(t, server, launchpad, launchBody(origin, "/held"))
		select {
		case <-held:
		case <-time.After(30 * time.Second):
			t.Fatal("the launch was not held at Checkpoint")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := lifecycle.Open(ctx, canonicalProjectPath(t, filepath.Join(dir, "next.marasi"))); err != nil {
			t.Fatalf("opening the next project: %v", err)
		}

		want := `launch.failed {"launch_id":"` + id.String() + `","launchpad_id":"` + launchpad.String() + `","status":"failed","reason":"interrupted"}`
		for got := ""; got != want; {
			got = nextEvent(subscriber, 5*time.Second)
			if got == "" {
				t.Fatalf("\nwanted:\n%s\ngot:\nno more events", want)
			}
		}
		read := requestLaunchpad(server, http.MethodGet, "/launch/"+id.String(), "")
		wantRead := `{"launch_id":"` + id.String() + `","launchpad_id":"` + launchpad.String() + `","status":"failed","reason":"interrupted"}` + "\n"
		if read.Code != http.StatusOK || read.Body.String() != wantRead {
			t.Fatalf("\nwanted:\nGET /launch/{id} in the next project 200 %s\ngot:\n%d %s", wantRead, read.Code, read.Body.String())
		}
		if refused := requestLaunchpad(server, http.MethodPost, "/launch/"+id.String()+"/cancel", ""); refused.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\ncancel in the next project 409\ngot:\n%d %s", refused.Code, refused.Body.String())
		}
		if err := lifecycle.Shutdown(); err != nil {
			t.Fatalf("shutting down: %v", err)
		}
		connection, err := db.New(current, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("opening the original project: %v", err)
		}
		original := db.NewProxyRepo(connection)
		defer original.Close()
		metadata, err := original.GetMetadata(id)
		if err != nil {
			t.Fatalf("\nwanted:\npair %s in the original project\ngot:\n%v", id, err)
		}
		if got, want := metadata["launch"], map[string]any{"status": "failed", "reason": "interrupted"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\nmetadata.launch %v\ngot:\n%v", want, got)
		}
		select {
		case <-received:
			t.Fatal("\nwanted:\nno request at the origin\ngot:\none")
		default:
		}
	})

	t.Run("should not cancel unknown or bad ids", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{TrafficRepo: &stubTrafficRepository{}}, func() {})
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launch/0193802f-f0e7-73d9-a764-06d21e367809/cancel", ""), http.StatusNotFound, "not_found")
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launch/not-a-uuid/cancel", ""), http.StatusBadRequest, "bad_request")
	})
}

func TestLaunchControlAPI_Target(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should accept optional target without scheme and preserve typed Host", func(t *testing.T) {
		received := make(chan *http.Request, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- r
		}))
		defer origin.Close()
		host, portStr, err := net.SplitHostPort(origin.Listener.Addr().String())
		if err != nil {
			t.Fatalf("splitting origin addr: %v", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("parsing port: %v", err)
		}

		server := newLaunchServer(t, launchpadID, true)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		raw := base64.StdEncoding.EncodeToString([]byte("GET /vhost HTTP/1.1\r\nHost: spoofed.internal\r\n\r\n"))
		body := fmt.Sprintf(`{"raw":%q,"target":{"host":%q,"port":%d,"tls":false}}`, raw, host, port)
		id := startLaunch(t, server, launchpadID, body)

		req := <-received
		if req.URL.Path != "/vhost" || req.Host != "spoofed.internal" {
			t.Fatalf("origin request\nwanted:\n/vhost Host=spoofed.internal\ngot:\n%s Host=%q", req.URL.Path, req.Host)
		}
		nextEvent(subscriber, 5*time.Second) // launch.started
		want := `launch.completed {"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"completed"}`
		if got := nextEvent(subscriber, 5*time.Second); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should accept target with matching scheme", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer origin.Close()
		host, portStr, _ := net.SplitHostPort(origin.Listener.Addr().String())
		port, _ := strconv.Atoi(portStr)
		server := newLaunchServer(t, launchpadID, true)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		raw := base64.StdEncoding.EncodeToString([]byte("GET /match HTTP/1.1\r\nHost: spoofed.internal\r\n\r\n"))
		body := fmt.Sprintf(`{"raw":%q,"scheme":"http","target":{"host":%q,"port":%d,"tls":false}}`, raw, host, port)
		id := startLaunch(t, server, launchpadID, body)

		nextEvent(subscriber, 5*time.Second)
		want := `launch.completed {"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"completed"}`
		if got := nextEvent(subscriber, 5*time.Second); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should reject invalid targets and scheme mismatches with 400 invalid_launchpad_request", func(t *testing.T) {
		server := newLaunchServer(t, launchpadID, false)
		raw := base64.StdEncoding.EncodeToString([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		cases := []struct {
			name string
			body string
		}{
			{"missing scheme and target", fmt.Sprintf(`{"raw":%q}`, raw)},
			{"empty target host", fmt.Sprintf(`{"raw":%q,"target":{"host":"","tls":false}}`, raw)},
			{"explicit port 0", fmt.Sprintf(`{"raw":%q,"target":{"host":"127.0.0.1","port":0,"tls":false}}`, raw)},
			{"negative port", fmt.Sprintf(`{"raw":%q,"target":{"host":"127.0.0.1","port":-1,"tls":false}}`, raw)},
			{"port above 65535", fmt.Sprintf(`{"raw":%q,"target":{"host":"127.0.0.1","port":65536,"tls":false}}`, raw)},
			{"sni without tls", fmt.Sprintf(`{"raw":%q,"target":{"host":"127.0.0.1","tls":false,"sni":"front.example"}}`, raw)},
			{"scheme https with tls false", fmt.Sprintf(`{"raw":%q,"scheme":"https","target":{"host":"127.0.0.1","tls":false}}`, raw)},
			{"scheme http with tls true", fmt.Sprintf(`{"raw":%q,"scheme":"http","target":{"host":"127.0.0.1","tls":true}}`, raw)},
			{"invalid scheme with target", fmt.Sprintf(`{"raw":%q,"scheme":"ftp","target":{"host":"127.0.0.1","tls":false}}`, raw)},
			{"unknown target field", fmt.Sprintf(`{"raw":%q,"target":{"host":"127.0.0.1","tls":false,"extra":1}}`, raw)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				response := requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", tc.body)
				assertLaunchpadError(t, response, http.StatusBadRequest, "invalid_launchpad_request")
			})
		}
	})
}

func TestLaunchControlAPI_Raw(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should send exact unparsed bytes in raw mode and publish launch and traffic events", func(t *testing.T) {
		payload := []byte("POST /smuggle HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 99\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
		received := make(chan []byte, 1)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening raw origin: %v", err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			received <- buf
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}()
		host, portStr, _ := net.SplitHostPort(ln.Addr().String())
		port, _ := strconv.Atoi(portStr)

		server := newLaunchServer(t, launchpadID, true)
		if err := server.proxy.WithOptions(
			marasi.WithRequestHandler(server.HandleRequest),
			marasi.WithResponseHandler(server.HandleResponse),
		); err != nil {
			t.Fatalf("installing traffic handlers: %v", err)
		}
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		raw := base64.StdEncoding.EncodeToString(payload)
		body := fmt.Sprintf(`{"mode":"raw","raw":%q,"target":{"host":%q,"port":%d,"tls":false}}`, raw, host, port)
		id := startLaunch(t, server, launchpadID, body)

		select {
		case got := <-received:
			if string(got) != string(payload) {
				t.Fatalf("origin wire\nwanted:\n%q\ngot:\n%q", payload, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for raw origin bytes")
		}

		var sawStarted, sawRequest, sawResponse, sawCompleted bool
		wantCompleted := `launch.completed {"launch_id":"` + id.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"completed"}`
		for !sawCompleted {
			event := nextEvent(subscriber, 5*time.Second)
			if event == "" {
				t.Fatalf("timed out waiting for raw launch events (started=%v req=%v res=%v)", sawStarted, sawRequest, sawResponse)
			}
			switch {
			case strings.HasPrefix(event, "launch.started ") && strings.Contains(event, id.String()):
				sawStarted = true
			case strings.HasPrefix(event, "traffic.request ") && strings.Contains(event, id.String()):
				sawRequest = true
			case strings.HasPrefix(event, "traffic.response ") && strings.Contains(event, id.String()):
				sawResponse = true
			case event == wantCompleted:
				sawCompleted = true
			}
		}
		if !sawStarted || !sawRequest || !sawResponse {
			t.Fatalf("expected launch.started, traffic.request, traffic.response before launch.completed (started=%v req=%v res=%v)", sawStarted, sawRequest, sawResponse)
		}
	})

	t.Run("should accept read_timeout_ms 0 and positive read_timeout_ms in raw mode", func(t *testing.T) {
		holdOpen := make(chan struct{})
		defer close(holdOpen)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening stalling origin: %v", err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					buf := make([]byte, 32)
					_, _ = c.Read(buf)
					<-holdOpen
				}(conn)
			}
		}()
		host, portStr, _ := net.SplitHostPort(ln.Addr().String())
		port, _ := strconv.Atoi(portStr)

		server := newLaunchServer(t, launchpadID, true)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		raw := base64.StdEncoding.EncodeToString([]byte("PARTIAL"))

		// read_timeout_ms: 0
		id0 := startLaunch(t, server, launchpadID, fmt.Sprintf(`{"mode":"raw","raw":%q,"target":{"host":%q,"port":%d,"tls":false},"read_timeout_ms":0}`, raw, host, port))
		want0 := `launch.completed {"launch_id":"` + id0.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"completed"}`
		for {
			got := nextEvent(subscriber, 5*time.Second)
			if got == want0 {
				break
			}
		}

		// positive read_timeout_ms expiring with 0 bytes
		idPos := startLaunch(t, server, launchpadID, fmt.Sprintf(`{"mode":"raw","raw":%q,"target":{"host":%q,"port":%d,"tls":false},"read_timeout_ms":100}`, raw, host, port))
		wantPos := `launch.completed {"launch_id":"` + idPos.String() + `","launchpad_id":"` + launchpadID.String() + `","status":"completed"}`
		for {
			got := nextEvent(subscriber, 5*time.Second)
			if got == wantPos {
				break
			}
		}

		row, err := server.proxy.TrafficRepo.GetRequestResponseRow(idPos)
		if err != nil {
			t.Fatalf("reading timed-out raw pair: %v", err)
		}
		if timedOut, _ := row.Metadata["raw_response_timed_out"].(bool); !timedOut {
			t.Fatalf("metadata.raw_response_timed_out\nwanted:\ntrue\ngot:\n%#v", row.Metadata["raw_response_timed_out"])
		}
	})

	t.Run("should reject invalid raw mode and read_timeout_ms combinations with 400 invalid_launchpad_request", func(t *testing.T) {
		server := newLaunchServer(t, launchpadID, false)
		raw := base64.StdEncoding.EncodeToString([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		cases := []struct {
			name string
			body string
		}{
			{"raw without target", fmt.Sprintf(`{"mode":"raw","raw":%q,"scheme":"http"}`, raw)},
			{"raw with framing", fmt.Sprintf(`{"mode":"raw","raw":%q,"framing":"grpc","target":{"host":"127.0.0.1","port":80,"tls":false}}`, raw)},
			{"normal mode with read_timeout_ms", fmt.Sprintf(`{"mode":"normal","raw":%q,"scheme":"http","read_timeout_ms":100}`, raw)},
			{"default mode with read_timeout_ms", fmt.Sprintf(`{"raw":%q,"scheme":"http","read_timeout_ms":0}`, raw)},
			{"raw with negative read_timeout_ms", fmt.Sprintf(`{"mode":"raw","raw":%q,"target":{"host":"127.0.0.1","port":80,"tls":false},"read_timeout_ms":-1}`, raw)},
			{"unknown mode", fmt.Sprintf(`{"mode":"bogus","raw":%q,"scheme":"http"}`, raw)},
			{"empty string mode", fmt.Sprintf(`{"mode":"","raw":%q,"scheme":"http"}`, raw)},
			{"raw with disagreeing scheme", fmt.Sprintf(`{"mode":"raw","raw":%q,"scheme":"https","target":{"host":"127.0.0.1","port":80,"tls":false}}`, raw)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				response := requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", tc.body)
				assertLaunchpadError(t, response, http.StatusBadRequest, "invalid_launchpad_request")
			})
		}
	})
}
