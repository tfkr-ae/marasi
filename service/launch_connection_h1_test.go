package service

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/internal/h1"
)

func TestLaunchConnectionControlAPI_NormalH1(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645905")

	t.Run("should reuse launch connection across normal HTTP/1.1 and interleaved raw launches and enforce busy, closed, and protocol mismatch errors", func(t *testing.T) {
		t.Parallel()

		var accepts atomic.Int32
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		host, port := startScriptedTCPOrigin(t, func(conn net.Conn) {
			accepts.Add(1)
			br := bufio.NewReader(conn)
			// 1) Normal HTTP/1.1 launch (held so we can assert 409 connection_busy).
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			started <- struct{}{}
			<-release
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nstep")

			// 2) Interleaved raw launch on the same socket.
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 202 Accepted\r\nContent-Length: 3\r\n\r\nraw")

			// 3) Second normal HTTP/1.1 launch (mode omitted) with Connection: close.
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 3\r\n\r\nbye")
		})
		defer close(release)

		server, _ := newLaunchConnectionServer(t, launchpadID)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		openResp := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false}`)
		if openResp.Code != http.StatusOK {
			t.Fatalf("open: %d %s", openResp.Code, openResp.Body.String())
		}
		var opened struct {
			ID uuid.UUID `json:"id"`
		}
		if err := json.Unmarshal(openResp.Body.Bytes(), &opened); err != nil {
			t.Fatalf("unmarshal open: %v", err)
		}

		normalReq := base64.StdEncoding.EncodeToString([]byte("GET /normal HTTP/1.1\r\nHost: spoofed.internal\r\n\r\n"))
		rawReq := base64.StdEncoding.EncodeToString([]byte("GET /raw HTTP/1.1\r\nHost: raw.internal\r\n\r\n"))
		h2Req := base64.StdEncoding.EncodeToString([]byte("GET /h2 HTTP/2\r\n:authority: h2.internal\r\n\r\n"))

		// HTTP/2 text on default TCP/TLS launch connection -> 400 invalid_launchpad_request.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+h2Req+`","mode":"normal","connection_id":"`+opened.ID.String()+`"}`),
			http.StatusBadRequest, "invalid_launchpad_request")

		// Unknown connection_id on normal launch -> 404 not_found.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+normalReq+`","connection_id":"`+uuid.New().String()+`"}`),
			http.StatusNotFound, "not_found")

		// 1) Start first normal HTTP/1.1 launch over connection_id.
		launch1ID := startLaunch(t, server, launchpadID,
			`{"raw":"`+normalReq+`","mode":"normal","connection_id":"`+opened.ID.String()+`"}`)
		<-started

		// Concurrent normal launch while busy -> 409 connection_busy.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+normalReq+`","connection_id":"`+opened.ID.String()+`"}`),
			http.StatusConflict, "connection_busy")

		release <- struct{}{}
		waitForLaunchCompleted(t, server, launch1ID)

		// 2) Interleaved raw launch on the same socket.
		launch2ID := startLaunch(t, server, launchpadID,
			`{"raw":"`+rawReq+`","mode":"raw","connection_id":"`+opened.ID.String()+`"}`)
		waitForLaunchCompleted(t, server, launch2ID)

		// 3) Normal launch (mode omitted) receiving Connection: close -> closes connection with origin_closed.
		launch3ID := startLaunch(t, server, launchpadID,
			`{"raw":"`+normalReq+`","connection_id":"`+opened.ID.String()+`"}`)
		waitForLaunchCompleted(t, server, launch3ID)

		if got := accepts.Load(); got != 1 {
			t.Fatalf("expected 1 accepted socket across normal + raw + normal launches, got %d", got)
		}

		// Wait for launch.connection.closed (origin_closed) SSE event.
		foundClosed := false
		for range 30 {
			ev := nextEvent(subscriber, 5*time.Second)
			if ev == "" {
				break
			}
			if strings.HasPrefix(ev, "launch.connection.closed ") &&
				strings.Contains(ev, opened.ID.String()) &&
				strings.Contains(ev, `"reason":"origin_closed"`) {
				foundClosed = true
				break
			}
		}
		if !foundClosed {
			t.Fatalf("did not observe launch.connection.closed (origin_closed) for %s", opened.ID)
		}

		// Subsequent normal launch on closed connection -> 409 connection_closed.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+normalReq+`","connection_id":"`+opened.ID.String()+`"}`),
			http.StatusConflict, "connection_closed")
	})

	t.Run("should close connection with reason cancelled when in-flight normal launch is cancelled via control API", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{}, 1)
		host, port := startScriptedTCPOrigin(t, func(conn net.Conn) {
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			started <- struct{}{}
			_, _ = io.Copy(io.Discard, br)
		})

		server, _ := newLaunchConnectionServer(t, launchpadID)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		openResp := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+host+`","port":`+strconv.Itoa(port)+`,"tls":false}`)
		if openResp.Code != http.StatusOK {
			t.Fatalf("open: %d %s", openResp.Code, openResp.Body.String())
		}
		var opened struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openResp.Body.Bytes(), &opened)

		normalReq := base64.StdEncoding.EncodeToString([]byte("GET /hang HTTP/1.1\r\nHost: spoofed.internal\r\n\r\n"))
		launchID := startLaunch(t, server, launchpadID,
			`{"raw":"`+normalReq+`","connection_id":"`+opened.ID.String()+`"}`)
		<-started

		cancelResp := requestLaunchpad(server, http.MethodPost, "/launch/"+launchID.String()+"/cancel", "")
		if cancelResp.Code != http.StatusOK {
			t.Fatalf("POST /launch/{id}/cancel: %d %s", cancelResp.Code, cancelResp.Body.String())
		}

		foundClosed := false
		for range 30 {
			ev := nextEvent(subscriber, 5*time.Second)
			if ev == "" {
				break
			}
			if strings.HasPrefix(ev, "launch.connection.closed ") &&
				strings.Contains(ev, opened.ID.String()) &&
				strings.Contains(ev, `"reason":"cancelled"`) {
				foundClosed = true
				break
			}
		}
		if !foundClosed {
			t.Fatalf("did not observe launch.connection.closed (cancelled) for %s", opened.ID)
		}

		getConn := requestLaunchpad(server, http.MethodGet, "/launch/connection/"+opened.ID.String(), "")
		if getConn.Code != http.StatusOK || !strings.Contains(getConn.Body.String(), `"state":"closed"`) || !strings.Contains(getConn.Body.String(), `"reason":"cancelled"`) {
			t.Fatalf("GET closed connection after cancel: %d %s", getConn.Code, getConn.Body.String())
		}
	})
}
