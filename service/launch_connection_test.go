package service

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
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
	"github.com/tfkr-ae/marasi/internal/h1"
)

func assertControlRefusal(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("\nwanted:\nstatus %d code %q\ngot:\n%d %s", status, code, response.Code, response.Body.String())
	}
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || payload.Error != code || payload.Message == "" {
		t.Fatalf("\nwanted:\n%d {\"error\":%q,\"message\":\"...\"}\ngot:\n%d %s", status, code, response.Code, response.Body.String())
	}
}

func newLaunchConnectionServer(t *testing.T, launchpadID uuid.UUID) (*Server, *marasi.Proxy) {
	t.Helper()
	repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{
		launchpadID: {ID: launchpadID, Name: "Login"},
	}}
	proxy := newListeningProxy(t)
	proxy.LaunchpadRepo = repo
	server := newTestServer(proxy, func() {})
	if err := proxy.WithOptions(
		marasi.WithLaunchStartedHandler(server.HandleLaunchStarted),
		marasi.WithLaunchFinishedHandler(server.HandleLaunchFinished),
		marasi.WithLaunchConnectionOpenedHandler(server.HandleLaunchConnectionOpened),
		marasi.WithLaunchConnectionClosedHandler(server.HandleLaunchConnectionClosed),
	); err != nil {
		t.Fatalf("installing launch handlers: %v", err)
	}
	return server, proxy
}

func startScriptedTCPOrigin(t *testing.T, handler func(net.Conn)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening scripted origin: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				handler(c)
			}(conn)
		}
	}()
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("splitting origin addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parsing origin port: %v", err)
	}
	return host, port
}

func TestLaunchConnectionControlAPI(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should open, list oldest-first, get, close, and emit SSE events", func(t *testing.T) {
		t.Parallel()
		host, port := startScriptedTCPOrigin(t, func(conn net.Conn) {
			_, _ = io.Copy(io.Discard, conn)
		})
		server, _ := newLaunchConnectionServer(t, launchpadID)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		// Empty list initially.
		if resp := requestControlAPI(server, http.MethodGet, "/launch/connection", ""); resp.Code != http.StatusOK || resp.Body.String() != "{\"items\":[]}\n" {
			t.Fatalf("\nwanted:\n200 {\"items\":[]}\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// Open first connection without name (defaults to UUID).
		open1 := requestControlAPI(server, http.MethodPost, "/launch/connection",
			`{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false}`)
		if open1.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", open1.Code, open1.Body.String())
		}
		var rec1 struct {
			ID       uuid.UUID `json:"id"`
			Name     string    `json:"name"`
			Host     string    `json:"host"`
			Port     int       `json:"port"`
			TLS      bool      `json:"tls"`
			State    string    `json:"state"`
			Reason   string    `json:"reason"`
			OpenedAt string    `json:"opened_at"`
			ClosedAt string    `json:"closed_at"`
		}
		if err := json.Unmarshal(open1.Body.Bytes(), &rec1); err != nil {
			t.Fatalf("unmarshalling open1: %v", err)
		}
		if rec1.ID == uuid.Nil || rec1.Name != rec1.ID.String() || rec1.Host != host || rec1.Port != port || rec1.TLS || rec1.State != "open" || rec1.OpenedAt == "" || rec1.ClosedAt != "" || rec1.Reason != "" {
			t.Fatalf("unexpected rec1: %+v (body: %s)", rec1, open1.Body.String())
		}

		// Verify launch.connection.opened SSE event.
		if ev := nextEvent(subscriber, 5*time.Second); !strings.HasPrefix(ev, "launch.connection.opened ") || !strings.Contains(ev, rec1.ID.String()) {
			t.Fatalf("\nwanted:\nlaunch.connection.opened for %s\ngot:\n%s", rec1.ID, ev)
		}

		// Open second connection with explicit name.
		open2 := requestControlAPI(server, http.MethodPost, "/launch/connection",
			`{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false,"name":"second-conn"}`)
		if open2.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", open2.Code, open2.Body.String())
		}
		var rec2 struct {
			ID   uuid.UUID `json:"id"`
			Name string    `json:"name"`
		}
		if err := json.Unmarshal(open2.Body.Bytes(), &rec2); err != nil || rec2.Name != "second-conn" {
			t.Fatalf("unexpected open2: %s err=%v", open2.Body.String(), err)
		}
		nextEvent(subscriber, 5*time.Second)

		// List returns oldest-first.
		listResp := requestControlAPI(server, http.MethodGet, "/launch/connection", "")
		if listResp.Code != http.StatusOK {
			t.Fatalf("GET /launch/connection: %d %s", listResp.Code, listResp.Body.String())
		}
		var list struct {
			Items []struct {
				ID uuid.UUID `json:"id"`
			} `json:"items"`
		}
		if err := json.Unmarshal(listResp.Body.Bytes(), &list); err != nil || len(list.Items) != 2 || list.Items[0].ID != rec1.ID || list.Items[1].ID != rec2.ID {
			t.Fatalf("expected oldest-first [%s, %s], got %s", rec1.ID, rec2.ID, listResp.Body.String())
		}

		// Get open connection.
		get1 := requestControlAPI(server, http.MethodGet, "/launch/connection/"+rec1.ID.String(), "")
		if get1.Code != http.StatusOK || !strings.Contains(get1.Body.String(), `"state":"open"`) {
			t.Fatalf("GET /launch/connection/{id}: %d %s", get1.Code, get1.Body.String())
		}

		// Close first connection -> 200 closed with reason "user" + SSE event.
		close1 := requestControlAPI(server, http.MethodPost, "/launch/connection/"+rec1.ID.String()+"/close", "")
		if close1.Code != http.StatusOK || !strings.Contains(close1.Body.String(), `"state":"closed"`) || !strings.Contains(close1.Body.String(), `"reason":"user"`) || !strings.Contains(close1.Body.String(), `"closed_at":"`) {
			t.Fatalf("POST /launch/connection/{id}/close: %d %s", close1.Code, close1.Body.String())
		}
		if ev := nextEvent(subscriber, 5*time.Second); !strings.HasPrefix(ev, "launch.connection.closed ") || !strings.Contains(ev, `"reason":"user"`) {
			t.Fatalf("\nwanted:\nlaunch.connection.closed user\ngot:\n%s", ev)
		}

		// Get recently closed connection still returns 200 with closed_at and reason.
		getClosed := requestControlAPI(server, http.MethodGet, "/launch/connection/"+rec1.ID.String(), "")
		if getClosed.Code != http.StatusOK || !strings.Contains(getClosed.Body.String(), `"state":"closed"`) || !strings.Contains(getClosed.Body.String(), `"reason":"user"`) {
			t.Fatalf("GET closed connection: %d %s", getClosed.Code, getClosed.Body.String())
		}

		// Closing again returns 409 connection_closed.
		closeAgain := requestControlAPI(server, http.MethodPost, "/launch/connection/"+rec1.ID.String()+"/close", "")
		if closeAgain.Code != http.StatusConflict || !strings.Contains(closeAgain.Body.String(), `"error":"connection_closed"`) {
			t.Fatalf("\nwanted:\n409 connection_closed\ngot:\n%d %s", closeAgain.Code, closeAgain.Body.String())
		}

		// Unknown and bad UUIDs.
		unknownID := uuid.New().String()
		assertControlRefusal(t, requestControlAPI(server, http.MethodGet, "/launch/connection/"+unknownID, ""), http.StatusNotFound, "not_found")
		assertControlRefusal(t, requestControlAPI(server, http.MethodGet, "/launch/connection/not-a-uuid", ""), http.StatusBadRequest, "bad_request")
		assertControlRefusal(t, requestControlAPI(server, http.MethodPost, "/launch/connection/"+unknownID+"/close", ""), http.StatusNotFound, "not_found")
		assertControlRefusal(t, requestControlAPI(server, http.MethodPost, "/launch/connection/not-a-uuid/close", ""), http.StatusBadRequest, "bad_request")
	})

	t.Run("should validate POST /launch/connection requests and return 502 on dial failure", func(t *testing.T) {
		t.Parallel()
		server, _ := newLaunchConnectionServer(t, launchpadID)

		badBodies := []string{
			`{}`,
			`{"host":"","tls":false}`,
			`{"host":"127.0.0.1","port":70000,"tls":false}`,
			`{"host":"127.0.0.1","port":0,"tls":false}`,
			`{"host":"127.0.0.1","tls":false,"sni":"front.example"}`,
			`{"host":"127.0.0.1","tls":false,"protocol":"http3"}`,
			`{"host":"127.0.0.1","tls":false,"unknown":1}`,
		}
		for _, body := range badBodies {
			resp := requestControlAPI(server, http.MethodPost, "/launch/connection", body)
			if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), `"error":"invalid_launch_connection_request"`) {
				t.Fatalf("body %s:\nwanted:\n400 invalid_launch_connection_request\ngot:\n%d %s", body, resp.Code, resp.Body.String())
			}
		}

		// Closed port -> 502 upstream_error.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		_, closedPort, _ := net.SplitHostPort(ln.Addr().String())
		ln.Close()
		resp := requestControlAPI(server, http.MethodPost, "/launch/connection",
			`{"host":"127.0.0.1","port":`+closedPort+`,"tls":false}`)
		if resp.Code != http.StatusBadGateway || !strings.Contains(resp.Body.String(), `"error":"upstream_error"`) {
			t.Fatalf("\nwanted:\n502 upstream_error\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
	})

	t.Run("should reuse launch connection on raw launch and return 400/404/409 appropriately", func(t *testing.T) {
		t.Parallel()
		var accepts atomic.Int32
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		host, port := startScriptedTCPOrigin(t, func(conn net.Conn) {
			accepts.Add(1)
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			started <- struct{}{}
			<-release
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\ntwo")
			_, _ = io.Copy(io.Discard, br)
		})
		defer close(release)

		server, _ := newLaunchConnectionServer(t, launchpadID)
		openResp := requestControlAPI(server, http.MethodPost, "/launch/connection",
			`{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false}`)
		if openResp.Code != http.StatusOK {
			t.Fatalf("open: %d %s", openResp.Code, openResp.Body.String())
		}
		var opened struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openResp.Body.Bytes(), &opened)

		rawEnc := base64.StdEncoding.EncodeToString([]byte("GET /a HTTP/1.1\r\nHost: x\r\n\r\n"))

		// Conflicting target or scheme with connection_id -> 400 invalid_launchpad_request.
		assertControlAPIError(t, requestControlAPI(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+opened.ID.String()+`","target":{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false}}`),
			http.StatusBadRequest, "invalid_launchpad_request")
		assertControlAPIError(t, requestControlAPI(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+opened.ID.String()+`","scheme":"http"}`),
			http.StatusBadRequest, "invalid_launchpad_request")

		// Unknown connection_id -> 404 not_found.
		assertControlRefusal(t, requestControlAPI(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+uuid.New().String()+`"}`),
			http.StatusNotFound, "not_found")

		// Start first raw launch over connection_id.
		launch1ID := startLaunch(t, server, launchpadID,
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+opened.ID.String()+`"}`)
		<-started

		// Second concurrent launch on same connection -> 409 connection_busy.
		assertControlRefusal(t, requestControlAPI(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+opened.ID.String()+`"}`),
			http.StatusConflict, "connection_busy")

		// Finish first launch, then send second launch on the same connection.
		release <- struct{}{}
		waitForLaunchCompleted(t, server, launch1ID)

		launch2ID := startLaunch(t, server, launchpadID,
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+opened.ID.String()+`"}`)
		waitForLaunchCompleted(t, server, launch2ID)

		if got := accepts.Load(); got != 1 {
			t.Fatalf("expected 1 accepted socket, got %d", got)
		}

		// Close connection, then launch -> 409 connection_closed.
		if resp := requestControlAPI(server, http.MethodPost, "/launch/connection/"+opened.ID.String()+"/close", ""); resp.Code != http.StatusOK {
			t.Fatalf("close: %d %s", resp.Code, resp.Body.String())
		}
		assertControlRefusal(t, requestControlAPI(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+rawEnc+`","mode":"raw","connection_id":"`+opened.ID.String()+`"}`),
			http.StatusConflict, "connection_closed")
	})

	t.Run("should close open launch connections with reason interrupted on project switch", func(t *testing.T) {
		t.Parallel()
		host, port := startScriptedTCPOrigin(t, func(conn net.Conn) {
			_, _ = io.Copy(io.Discard, conn)
		})
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		proxy := lifecycle.proxy
		if err := proxy.WithOptions(
			marasi.WithLaunchConnectionOpenedHandler(server.HandleLaunchConnectionOpened),
			marasi.WithLaunchConnectionClosedHandler(server.HandleLaunchConnectionClosed),
			marasi.WithBasePipeline(),
		); err != nil {
			t.Fatalf("WithOptions: %v", err)
		}
		listener, err := proxy.GetListener("127.0.0.1", "0")
		if err != nil {
			t.Fatalf("GetListener: %v", err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- proxy.Serve(listener) }()
		t.Cleanup(func() {
			_ = proxy.CloseTransport()
			<-serveDone
		})

		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		openResp := requestControlAPI(server, http.MethodPost, "/launch/connection",
			`{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false}`)
		if openResp.Code != http.StatusOK {
			t.Fatalf("open: %d %s", openResp.Code, openResp.Body.String())
		}
		var opened struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openResp.Body.Bytes(), &opened)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := lifecycle.Open(ctx, canonicalProjectPath(t, filepath.Join(dir, "next.marasi"))); err != nil {
			t.Fatalf("lifecycle.Open: %v", err)
		}

		// Find launch.connection.closed with reason interrupted.
		found := false
		for range 20 {
			ev := nextEvent(subscriber, 5*time.Second)
			if ev == "" {
				break
			}
			if strings.HasPrefix(ev, "launch.connection.closed ") && strings.Contains(ev, opened.ID.String()) && strings.Contains(ev, `"reason":"interrupted"`) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("did not observe launch.connection.closed (interrupted) for %s on project switch", opened.ID)
		}
	})
}

func waitForLaunchCompleted(t *testing.T, server *Server, launchID uuid.UUID) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp := requestControlAPI(server, http.MethodGet, "/launch/"+launchID.String(), "")
		if resp.Code == http.StatusOK && strings.Contains(resp.Body.String(), `"status":"completed"`) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for launch %s to complete", launchID)
}
