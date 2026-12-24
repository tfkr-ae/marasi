package marasi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
	"github.com/tfkr-ae/marasi/internal/upstreamtest"
)

func TestProxy_LaunchConnection_NormalH1Reuse_HostPreservation_Decoding_AndIdleWatch(t *testing.T) {
	t.Parallel()

	t.Run("should reuse one plain TCP socket across normal HTTP/1.1 launches, preserve typed Host, recalculate Content-Length, decode gzip, record metadata, and restart idle watch", func(t *testing.T) {
		t.Parallel()

		var acceptCount atomic.Int32
		var observedReqs = make(chan string, 4)
		closeOrigin := make(chan struct{})

		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write([]byte("decoded-body"))
		_ = gz.Close()
		gzPayload := gzBuf.Bytes()

		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			acceptCount.Add(1)
			br := bufio.NewReader(conn)

			// Request 1: POST with gzip response.
			head1, err := h1.ReadRequestHead(br)
			if err != nil {
				return
			}
			framing1, err := h1.RequestFraming(head1)
			if err != nil {
				return
			}
			body1, err := h1.ReadBody(br, framing1)
			if err != nil {
				return
			}
			var raw1 bytes.Buffer
			head1.WriteTo(&raw1)
			body1.WriteTo(&raw1)
			observedReqs <- raw1.String()

			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Encoding: gzip\r\nContent-Length: "+strconv.Itoa(len(gzPayload))+"\r\n\r\n")
			_, _ = conn.Write(gzPayload)

			// Request 2: GET from another launchpad on the same socket.
			head2, err := h1.ReadRequestHead(br)
			if err != nil {
				return
			}
			var raw2 bytes.Buffer
			head2.WriteTo(&raw2)
			observedReqs <- raw2.String()

			_, _ = io.WriteString(conn, "HTTP/1.1 201 Created\r\nContent-Type: text/plain\r\nContent-Length: 6\r\n\r\nsecond")

			// Hold socket open until test asks origin to close while idle.
			<-closeOrigin
		})

		closedCh := make(chan domain.LaunchConnection, 2)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))
		secondLP, err := h.proxy.LaunchpadRepo.CreateLaunchpad("Second", "Cross-LP normal reuse")
		if err != nil {
			t.Fatalf("CreateLaunchpad: %v", err)
		}

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
			Name:   "h1-plain",
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		// Launch 1: wrong Content-Length (99 -> recalculated to 5) and mismatched Host header.
		l1, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("POST /first HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 99\r\nX-Custom: one\r\n\r\nhello"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil || l1.Status != domain.LaunchCompleted {
			t.Fatalf("launch 1\nwanted:\ncompleted\ngot:\n%+v err=%v", l1, err)
		}

		// Launch 2: mode omitted (defaults to normal), from a second launchpad, different typed Host.
		l2, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /second HTTP/1.1\r\nHost: another.internal\r\n\r\n"),
			LaunchpadID:  secondLP,
			ConnectionID: &connID,
		})
		if err != nil || l2.Status != domain.LaunchCompleted {
			t.Fatalf("launch 2\nwanted:\ncompleted\ngot:\n%+v err=%v", l2, err)
		}

		if got := acceptCount.Load(); got != 1 {
			t.Fatalf("accepted origin connections\nwanted:\n1\ngot:\n%d", got)
		}

		req1 := <-observedReqs
		wantReq1 := "POST /first HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 5\r\nX-Custom: one\r\n\r\nhello"
		if req1 != wantReq1 {
			t.Fatalf("origin request 1\nwanted:\n%q\ngot:\n%q", wantReq1, req1)
		}
		req2 := <-observedReqs
		wantReq2 := "GET /second HTTP/1.1\r\nHost: another.internal\r\n\r\n"
		if req2 != wantReq2 {
			t.Fatalf("origin request 2\nwanted:\n%q\ngot:\n%q", wantReq2, req2)
		}

		// Verify stored pairs: gzip decoded, connection_id and target metadata recorded.
		row1, err := h.repository.GetRequestResponseRow(l1.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow l1: %v", err)
		}
		if row1.Response.StatusCode != 200 || !strings.HasSuffix(string(row1.Response.Raw), "decoded-body") {
			t.Fatalf("row1 should store decoded gzip body, got status=%d raw=%q", row1.Response.StatusCode, string(row1.Response.Raw))
		}
		if row1.Metadata["decoded_content_encoding"] != "gzip" {
			t.Fatalf("row1 decoded_content_encoding\nwanted:\ngzip\ngot:\n%#v", row1.Metadata["decoded_content_encoding"])
		}
		if row1.Metadata["connection_id"] != connID.String() {
			t.Fatalf("row1 connection_id\nwanted:\n%s\ngot:\n%#v", connID.String(), row1.Metadata["connection_id"])
		}
		wantTarget := map[string]any{
			"host": origin.host,
			"port": float64(origin.port),
			"tls":  false,
		}
		if !reflect.DeepEqual(row1.Metadata["target"], wantTarget) {
			t.Fatalf("row1 target\nwanted:\n%#v\ngot:\n%#v", wantTarget, row1.Metadata["target"])
		}

		row2, err := h.repository.GetRequestResponseRow(l2.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow l2: %v", err)
		}
		if row2.Response.StatusCode != 201 || !strings.HasSuffix(string(row2.Response.Raw), "second") {
			t.Fatalf("unexpected row2: status=%d raw=%q", row2.Response.StatusCode, string(row2.Response.Raw))
		}
		if row2.Metadata["connection_id"] != connID.String() || !reflect.DeepEqual(row2.Metadata["target"], wantTarget) {
			t.Fatalf("unexpected row2 metadata: %#v", row2.Metadata)
		}

		// Connection is still open; closing origin now must trigger idle watcher -> origin_closed!
		if state, err := h.proxy.GetLaunchConnection(connID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("expected connection open after keep-alive launches, got %+v err=%v", state, err)
		}
		close(closeOrigin)
		select {
		case ev := <-closedCh:
			if ev.ID != connID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonOriginClosed {
				t.Fatalf("idle close event\nwanted:\norigin_closed for %s\ngot:\n%+v", connID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for idle watcher to detect origin close after normal H1 launches")
		}
	})

	t.Run("should reuse one TLS socket with SNI across normal HTTP/1.1 launches and record TLS metadata", func(t *testing.T) {
		t.Parallel()

		cert := newSelfSigned(t, "front.example", time.Now().Add(24*time.Hour))
		var acceptCount atomic.Int32
		sniCh := make(chan string, 2)
		reqs := make(chan string, 4)

		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer rawLn.Close()
		tlsLn := tls.NewListener(rawLn, &tls.Config{
			Certificates: []tls.Certificate{cert},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				sniCh <- hello.ServerName
				return nil, nil
			},
		})
		go func() {
			for {
				conn, err := tlsLn.Accept()
				if err != nil {
					return
				}
				acceptCount.Add(1)
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					for {
						head, err := h1.ReadRequestHead(br)
						if err != nil {
							return
						}
						var buf bytes.Buffer
						head.WriteTo(&buf)
						reqs <- buf.String()
						if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\ntls"); err != nil {
							return
						}
					}
				}(conn)
			}
		}()

		host, portStr, _ := net.SplitHostPort(rawLn.Addr().String())
		port, _ := strconv.Atoi(portStr)

		h := startLaunchHarness(t)
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: host, Port: port, TLS: true, SNI: "front.example"},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection TLS: %v", err)
		}
		connID := lc.ID

		for i, path := range []string{"/tls-1", "/tls-2"} {
			l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET " + path + " HTTP/1.1\r\nHost: spoofed-tls.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &connID,
			})
			if err != nil || l.Status != domain.LaunchCompleted {
				t.Fatalf("TLS launch %d\nwanted:\ncompleted\ngot:\n%+v err=%v", i+1, l, err)
			}
			row, err := h.repository.GetRequestResponseRow(l.ID)
			if err != nil {
				t.Fatalf("GetRequestResponseRow %d: %v", i+1, err)
			}
			if row.Request.Scheme != "https" || row.Response.StatusCode != 200 {
				t.Fatalf("row %d: scheme=%q status=%d", i+1, row.Request.Scheme, row.Response.StatusCode)
			}
			if row.Metadata["connection_id"] != connID.String() {
				t.Fatalf("row %d missing connection_id: %#v", i+1, row.Metadata)
			}
			// Self-signed cert should record origin_certificate_error on every pair.
			if certErr, _ := row.Metadata["origin_certificate_error"].(string); certErr == "" {
				t.Fatalf("row %d expected origin_certificate_error for self-signed cert, got meta=%#v", i+1, row.Metadata)
			}
			wantTarget := map[string]any{
				"host": host,
				"port": float64(port),
				"tls":  true,
				"sni":  "front.example",
			}
			if !reflect.DeepEqual(row.Metadata["target"], wantTarget) {
				t.Fatalf("row %d target\nwanted:\n%#v\ngot:\n%#v", i+1, wantTarget, row.Metadata["target"])
			}
		}

		if got := acceptCount.Load(); got != 1 {
			t.Fatalf("accepted TLS connections\nwanted:\n1\ngot:\n%d", got)
		}
		if gotSNI := <-sniCh; gotSNI != "front.example" {
			t.Fatalf("SNI\nwanted:\nfront.example\ngot:\n%q", gotSNI)
		}
		for _, want := range []string{
			"GET /tls-1 HTTP/1.1\r\nHost: spoofed-tls.internal\r\n\r\n",
			"GET /tls-2 HTTP/1.1\r\nHost: spoofed-tls.internal\r\n\r\n",
		} {
			if got := <-reqs; got != want {
				t.Fatalf("TLS request\nwanted:\n%q\ngot:\n%q", want, got)
			}
		}
	})
}

func TestProxy_LaunchConnection_InterleavedNormalAndRaw_AndWaypointMetadata(t *testing.T) {
	t.Parallel()

	var acceptCount atomic.Int32
	observed := make(chan string, 4)
	origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
		acceptCount.Add(1)
		br := bufio.NewReader(conn)

		// 1) Normal HTTP/1.1 request (Content-Length recalculated).
		head1, err := h1.ReadRequestHead(br)
		if err != nil {
			return
		}
		f1, err := h1.RequestFraming(head1)
		if err != nil {
			return
		}
		b1, err := h1.ReadBody(br, f1)
		if err != nil {
			return
		}
		var buf1 bytes.Buffer
		head1.WriteTo(&buf1)
		b1.WriteTo(&buf1)
		observed <- buf1.String()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nnorm-1")

		// 2) Raw request (exact bytes with intentionally wrong Content-Length header, body 2 bytes).
		head2, err := h1.ReadRequestHead(br)
		if err != nil {
			return
		}
		var buf2 bytes.Buffer
		head2.WriteTo(&buf2)
		tail := make([]byte, 2)
		if _, err := io.ReadFull(br, tail); err != nil {
			return
		}
		buf2.Write(tail)
		observed <- buf2.String()
		_, _ = io.WriteString(conn, "HTTP/1.1 202 Accepted\r\nContent-Length: 5\r\n\r\nraw-2")

		// 3) Normal HTTP/1.1 request from second launchpad on the same socket.
		head3, err := h1.ReadRequestHead(br)
		if err != nil {
			return
		}
		var buf3 bytes.Buffer
		head3.WriteTo(&buf3)
		observed <- buf3.String()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nnorm-3")

		_, _ = io.Copy(io.Discard, br)
	})

	h := startLaunchHarness(t)
	h.proxy.waypointMu.Lock()
	h.proxy.Waypoints = map[string]string{
		"virtual.example:80": origin.addr,
	}
	h.proxy.waypointMu.Unlock()

	secondLP, err := h.proxy.LaunchpadRepo.CreateLaunchpad("Second", "Interleaved reuse")
	if err != nil {
		t.Fatalf("CreateLaunchpad: %v", err)
	}

	lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: "virtual.example", TLS: false},
		Name:   "interleaved-wp",
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection via waypoint: %v", err)
	}
	connID := lc.ID

	// 1) Normal HTTP/1.1 launch with mismatched typed Host.
	l1, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          []byte("POST /step1 HTTP/1.1\r\nHost: spoofed-vhost.internal\r\nContent-Length: 99\r\n\r\nbody"),
		LaunchpadID:  h.launchpadID,
		Mode:         domain.LaunchModeNormal,
		ConnectionID: &connID,
	})
	if err != nil || l1.Status != domain.LaunchCompleted {
		t.Fatalf("step 1 (normal)\nwanted:\ncompleted\ngot:\n%+v err=%v", l1, err)
	}

	// 2) Raw launch on the exact same socket (wrong Content-Length preserved verbatim).
	l2, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          []byte("POST /step2 HTTP/1.1\r\nHost: raw-vhost.internal\r\nContent-Length: 999\r\n\r\nxy"),
		LaunchpadID:  h.launchpadID,
		Mode:         domain.LaunchModeRaw,
		ConnectionID: &connID,
	})
	if err != nil || l2.Status != domain.LaunchCompleted {
		t.Fatalf("step 2 (raw)\nwanted:\ncompleted\ngot:\n%+v err=%v", l2, err)
	}

	// 3) Normal HTTP/1.1 launch from second launchpad on the exact same socket.
	l3, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          []byte("GET /step3 HTTP/1.1\r\nHost: final-vhost.internal\r\n\r\n"),
		LaunchpadID:  secondLP,
		Mode:         domain.LaunchModeNormal,
		ConnectionID: &connID,
	})
	if err != nil || l3.Status != domain.LaunchCompleted {
		t.Fatalf("step 3 (normal)\nwanted:\ncompleted\ngot:\n%+v err=%v", l3, err)
	}

	if got := acceptCount.Load(); got != 1 {
		t.Fatalf("expected 1 accepted socket across interleaved normal + raw + normal launches, got %d", got)
	}

	want1 := "POST /step1 HTTP/1.1\r\nHost: spoofed-vhost.internal\r\nContent-Length: 4\r\n\r\nbody"
	if got := <-observed; got != want1 {
		t.Fatalf("step 1 wire\nwanted:\n%q\ngot:\n%q", want1, got)
	}
	want2 := "POST /step2 HTTP/1.1\r\nHost: raw-vhost.internal\r\nContent-Length: 999\r\n\r\nxy"
	if got := <-observed; got != want2 {
		t.Fatalf("step 2 wire\nwanted:\n%q\ngot:\n%q", want2, got)
	}
	want3 := "GET /step3 HTTP/1.1\r\nHost: final-vhost.internal\r\n\r\n"
	if got := <-observed; got != want3 {
		t.Fatalf("step 3 wire\nwanted:\n%q\ngot:\n%q", want3, got)
	}

	for i, tc := range []struct {
		id         uuid.UUID
		wantHost   string
		wantStatus int
		wantSuffix string
	}{
		{l1.ID, "spoofed-vhost.internal", 200, "norm-1"},
		{l2.ID, "raw-vhost.internal", 202, "raw-2"},
		{l3.ID, "final-vhost.internal", 200, "norm-3"},
	} {
		row, err := h.repository.GetRequestResponseRow(tc.id)
		if err != nil {
			t.Fatalf("row %d: %v", i+1, err)
		}
		if row.Request.Host != tc.wantHost {
			t.Fatalf("row %d stored Host\nwanted:\n%q\ngot:\n%q", i+1, tc.wantHost, row.Request.Host)
		}
		if row.Response.StatusCode != tc.wantStatus || !strings.HasSuffix(string(row.Response.Raw), tc.wantSuffix) {
			t.Fatalf("row %d response: status=%d raw=%q", i+1, row.Response.StatusCode, string(row.Response.Raw))
		}
		if row.Metadata["connection_id"] != connID.String() ||
			row.Metadata["original_host"] != "virtual.example:80" ||
			row.Metadata["override_host"] != origin.addr {
			t.Fatalf("row %d waypoint/connection metadata: %#v", i+1, row.Metadata)
		}
	}
}

func TestProxy_LaunchConnection_NormalH1_LuaExtensionsAndCheckpoint(t *testing.T) {
	t.Parallel()

	var acceptCount atomic.Int32
	observed := make(chan string, 2)
	origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
		acceptCount.Add(1)
		br := bufio.NewReader(conn)
		for range 2 {
			head, err := h1.ReadRequestHead(br)
			if err != nil {
				return
			}
			var buf bytes.Buffer
			head.WriteTo(&buf)
			observed <- buf.String()
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok")
		}
		_, _ = io.Copy(io.Discard, br)
	})

	held := make(chan domain.CheckpointItem, 2)
	h := startLaunchHarness(t, WithInterceptHandler(func(item domain.CheckpointItem) error {
		held <- item
		return nil
	}))
	h.workshop(t, `
		function processRequest(request)
			request:headers():set("X-Lua-Req", "injected")
		end
		function processResponse(response)
			response:headers():set("X-Lua-Res", "annotated")
		end
	`)

	lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection: %v", err)
	}
	connID := lc.ID

	// Hold request in Checkpoint, edit a header and Host (keeping origin-form path), and forward.
	h.proxy.SetIntercept(true)
	done := make(chan domain.Launch, 1)
	go func() {
		l, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /ext-check HTTP/1.1\r\nHost: initial.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if launchErr != nil {
			t.Errorf("LaunchSyncWithOptions: %v", launchErr)
		}
		done <- l
	}()

	item := receiveCheckpointItem(t, held, "normal launch on connection to be held in Checkpoint")
	if !strings.Contains(string(item.Raw), "X-Lua-Req: injected") {
		t.Fatalf("Checkpoint item should reflect Lua processRequest edit, got:\n%s", string(item.Raw))
	}
	edited := []byte("GET /ext-check HTTP/1.1\r\nHost: checkpoint-host.internal\r\nX-Lua-Req: injected\r\nX-Checkpoint: edited\r\n\r\n")
	if err := h.proxy.ForwardCheckpoint(item.ID, CheckpointForward{Raw: &edited}); err != nil {
		t.Fatalf("ForwardCheckpoint: %v", err)
	}
	h.proxy.SetIntercept(false)

	l1 := waitLaunch(t, done)
	if l1.Status != domain.LaunchCompleted {
		t.Fatalf("launch 1\nwanted:\ncompleted\ngot:\n%+v", l1)
	}
	gotWire := <-observed
	wantWire := "GET /ext-check HTTP/1.1\r\nHost: checkpoint-host.internal\r\nX-Lua-Req: injected\r\nX-Checkpoint: edited\r\n\r\n"
	if gotWire != wantWire {
		t.Fatalf("origin wire after Lua + Checkpoint\nwanted:\n%q\ngot:\n%q", wantWire, gotWire)
	}

	row1, err := h.repository.GetRequestResponseRow(l1.ID)
	if err != nil {
		t.Fatalf("GetRequestResponseRow: %v", err)
	}
	if !strings.Contains(string(row1.Response.Raw), "X-Lua-Res: annotated") {
		t.Fatalf("stored response should reflect Lua processResponse edit, got:\n%s", string(row1.Response.Raw))
	}
	if row1.Metadata["intercepted"] != true || row1.Metadata["connection_id"] != connID.String() {
		t.Fatalf("expected intercepted & connection_id metadata, got: %#v", row1.Metadata)
	}

	// Second launch reuses the same connection after Checkpoint + Lua.
	l2, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          []byte("GET /after-checkpoint HTTP/1.1\r\nHost: still-open.internal\r\n\r\n"),
		LaunchpadID:  h.launchpadID,
		Mode:         domain.LaunchModeNormal,
		ConnectionID: &connID,
	})
	if err != nil || l2.Status != domain.LaunchCompleted {
		t.Fatalf("launch 2\nwanted:\ncompleted\ngot:\n%+v err=%v", l2, err)
	}
	if got := acceptCount.Load(); got != 1 {
		t.Fatalf("expected 1 accepted connection across both launches, got %d", got)
	}
}

func TestProxy_LaunchConnection_NormalH1_DestinationPinningFailClosed(t *testing.T) {
	t.Parallel()

	t.Run("should fail closed when Lua processRequest redirects URL host away from pinned connection", func(t *testing.T) {
		t.Parallel()

		pinnedOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			for {
				if _, err := h1.ReadRequestHead(br); err != nil {
					return
				}
				if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
					return
				}
			}
		})
		var otherAccepts atomic.Int32
		otherOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			otherAccepts.Add(1)
			_, _ = io.Copy(io.Discard, conn)
		})

		h := startLaunchHarness(t)
		h.workshop(t, `
			function processRequest(request)
				request:url():set_host("`+otherOrigin.addr+`")
			end
		`)

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: pinnedOrigin.host, Port: pinnedOrigin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /redirected HTTP/1.1\r\nHost: pinned.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil {
			t.Fatalf("LaunchSyncWithOptions error: %v", err)
		}
		if l.Status != domain.LaunchFailed || l.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("redirected launch\nwanted:\nfailed (upstream_error)\ngot:\n%+v", l)
		}
		if got := otherAccepts.Load(); got != 0 {
			t.Fatalf("second origin must not be dialled, got %d accepts", got)
		}
		row, err := h.repository.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Response.StatusCode != 502 || row.Metadata[proxyErrorMetadataKey] == nil {
			t.Fatalf("expected 502 proxy error stored, got status=%d meta=%#v", row.Response.StatusCode, row.Metadata)
		}
		// Pinned connection stayed clean and open.
		if state, err := h.proxy.GetLaunchConnection(connID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("expected connection to stay open after pinning refusal, got %+v err=%v", state, err)
		}
	})

	t.Run("should fail closed when Lua processRequest changes URL scheme away from pinned connection", func(t *testing.T) {
		t.Parallel()

		pinnedOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})
		h := startLaunchHarness(t)
		h.workshop(t, `
			function processRequest(request)
				request:url():set_scheme("https")
			end
		`)

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: pinnedOrigin.host, Port: pinnedOrigin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /scheme-flip HTTP/1.1\r\nHost: pinned.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil {
			t.Fatalf("LaunchSyncWithOptions error: %v", err)
		}
		if l.Status != domain.LaunchFailed || l.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("scheme-changed launch\nwanted:\nfailed (upstream_error)\ngot:\n%+v", l)
		}
		row, err := h.repository.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Response.StatusCode != 502 || row.Metadata[proxyErrorMetadataKey] == nil {
			t.Fatalf("expected 502 proxy error stored, got status=%d meta=%#v", row.Response.StatusCode, row.Metadata)
		}
	})

	t.Run("should fail closed when Checkpoint edit redirects request target host or scheme away from pinned connection", func(t *testing.T) {
		t.Parallel()

		pinnedOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})
		var otherAccepts atomic.Int32
		otherOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			otherAccepts.Add(1)
			_, _ = io.Copy(io.Discard, conn)
		})

		held := make(chan domain.CheckpointItem, 4)
		h := startLaunchHarness(t, WithInterceptHandler(func(item domain.CheckpointItem) error {
			held <- item
			return nil
		}))

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: pinnedOrigin.host, Port: pinnedOrigin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID
		h.proxy.SetIntercept(true)

		for _, tc := range []struct {
			name   string
			edited string
		}{
			{
				name:   "host redirect",
				edited: "GET http://" + otherOrigin.addr + "/evil HTTP/1.1\r\nHost: " + otherOrigin.addr + "\r\n\r\n",
			},
			{
				name:   "scheme redirect",
				edited: "GET https://" + pinnedOrigin.addr + "/tls-flip HTTP/1.1\r\nHost: " + pinnedOrigin.addr + "\r\n\r\n",
			},
		} {
			done := make(chan domain.Launch, 1)
			go func() {
				l, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
					Raw:          []byte("GET /start HTTP/1.1\r\nHost: pinned.internal\r\n\r\n"),
					LaunchpadID:  h.launchpadID,
					Mode:         domain.LaunchModeNormal,
					ConnectionID: &connID,
				})
				if launchErr != nil {
					t.Errorf("%s: LaunchSyncWithOptions: %v", tc.name, launchErr)
				}
				done <- l
			}()

			item := receiveCheckpointItem(t, held, tc.name+" Checkpoint hold")
			rawEdit := []byte(tc.edited)
			if err := h.proxy.ForwardCheckpoint(item.ID, CheckpointForward{Raw: &rawEdit}); err != nil {
				t.Fatalf("%s: ForwardCheckpoint: %v", tc.name, err)
			}

			l := waitLaunch(t, done)
			if l.Status != domain.LaunchFailed || l.Reason != domain.LaunchReasonUpstreamError {
				t.Fatalf("%s\nwanted:\nfailed (upstream_error)\ngot:\n%+v", tc.name, l)
			}
		}

		if got := otherAccepts.Load(); got != 0 {
			t.Fatalf("second origin must not be dialled by Checkpoint redirect, got %d accepts", got)
		}
	})
}

func TestProxy_LaunchConnection_NormalH1_ProtocolMismatch_Guards_Cancel_AndOriginClose(t *testing.T) {
	t.Parallel()

	t.Run("should refuse HTTP/2 text on default launch connection with ErrLaunchConnectionProtocolMismatch", func(t *testing.T) {
		t.Parallel()

		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})
		h := startLaunchHarness(t)
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		_, err = h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /h2 HTTP/2\r\n:authority: example.test\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if !errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionProtocolMismatch, err)
		}
		// Connection remains open and unbusy.
		if state, err := h.proxy.GetLaunchConnection(connID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("expected connection still open after protocol mismatch, got %+v err=%v", state, err)
		}
	})

	t.Run("should enforce busy and closed guards on normal HTTP/1.1 launches", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			started <- struct{}{}
			<-release
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			_, _ = io.Copy(io.Discard, br)
		})
		defer close(release)

		h := startLaunchHarness(t)
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		firstID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions first: %v", err)
		}
		<-started

		// Busy guard.
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /busy HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		}); !errors.Is(err, domain.ErrLaunchConnectionBusy) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionBusy, err)
		}

		release <- struct{}{}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if l, err := h.proxy.GetLaunch(firstID); err == nil && l.Status == domain.LaunchCompleted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		if _, err := h.proxy.CloseLaunchConnection(connID); err != nil {
			t.Fatalf("CloseLaunchConnection: %v", err)
		}
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /closed HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		}); !errors.Is(err, domain.ErrLaunchConnectionClosed) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionClosed, err)
		}
	})

	t.Run("should close connection with reason cancelled when in-flight normal HTTP/1.1 launch is cancelled", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{}, 1)
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			started <- struct{}{}
			_, _ = io.Copy(io.Discard, br)
		})

		closedCh := make(chan domain.LaunchConnection, 2)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		launchID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /hang HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions: %v", err)
		}
		<-started

		if _, err := h.proxy.CancelLaunch(launchID); err != nil {
			t.Fatalf("CancelLaunch: %v", err)
		}

		select {
		case ev := <-closedCh:
			if ev.ID != connID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonCancelled {
				t.Fatalf("\nwanted:\nclosed cancelled for %s\ngot:\n%+v", connID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for launch.connection.closed (cancelled)")
		}
		if got := h.waitFinished(t); got.ID != launchID || got.Status != domain.LaunchCancelled {
			t.Fatalf("\nwanted:\ncancelled launch %s\ngot:\n%+v", launchID, got)
		}
	})

	t.Run("should abandon hold and close connection with reason cancelled when normal launch is cancelled in Checkpoint", func(t *testing.T) {
		t.Parallel()

		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})

		held := make(chan domain.CheckpointItem, 2)
		abandoned := make(chan domain.CheckpointItem, 2)
		closedCh := make(chan domain.LaunchConnection, 2)
		h := startLaunchHarness(t,
			WithInterceptHandler(func(item domain.CheckpointItem) error { held <- item; return nil }),
			WithCheckpointAbandonedHandler(func(item domain.CheckpointItem) error { abandoned <- item; return nil }),
			WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) { closedCh <- lc }),
		)
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID
		h.proxy.SetIntercept(true)

		launchID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /held-cancel HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions: %v", err)
		}
		item := receiveCheckpointItem(t, held, "normal connection launch held in Checkpoint")

		if _, err := h.proxy.CancelLaunch(launchID); err != nil {
			t.Fatalf("CancelLaunch: %v", err)
		}

		if got := receiveCheckpointItem(t, abandoned, "Checkpoint hold abandoned"); got.ID != item.ID {
			t.Fatalf("\nwanted:\nabandoned item %s\ngot:\n%s", item.ID, got.ID)
		}
		select {
		case ev := <-closedCh:
			if ev.ID != connID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonCancelled {
				t.Fatalf("\nwanted:\nclosed cancelled for %s\ngot:\n%+v", connID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for launch.connection.closed (cancelled) after Checkpoint cancel")
		}
		if got := h.waitFinished(t); got.ID != launchID || got.Status != domain.LaunchCancelled {
			t.Fatalf("\nwanted:\ncancelled launch %s\ngot:\n%+v", launchID, got)
		}
	})

	t.Run("should close connection with reason origin_closed on Connection: close and on origin EOF", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name       string
			respond    func(conn net.Conn)
			wantStatus domain.LaunchStatus
		}{
			{
				name: "Connection: close",
				respond: func(conn net.Conn) {
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 3\r\n\r\nbye")
				},
				wantStatus: domain.LaunchCompleted,
			},
			{
				name: "origin EOF before response",
				respond: func(conn net.Conn) {
					// Immediately close without answering.
				},
				wantStatus: domain.LaunchFailed,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
					br := bufio.NewReader(conn)
					if _, err := h1.ReadRequestHead(br); err != nil {
						return
					}
					tc.respond(conn)
				})

				closedCh := make(chan domain.LaunchConnection, 2)
				h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
					closedCh <- lc
				}))
				lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
					Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
				})
				if err != nil {
					t.Fatalf("OpenLaunchConnection: %v", err)
				}
				connID := lc.ID

				l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
					Raw:          []byte("GET /end HTTP/1.1\r\nHost: x\r\n\r\n"),
					LaunchpadID:  h.launchpadID,
					Mode:         domain.LaunchModeNormal,
					ConnectionID: &connID,
				})
				if err != nil || l.Status != tc.wantStatus {
					t.Fatalf("launch\nwanted:\n%s\ngot:\n%+v err=%v", tc.wantStatus, l, err)
				}
				select {
				case ev := <-closedCh:
					if ev.ID != connID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonOriginClosed {
						t.Fatalf("\nwanted:\norigin_closed for %s\ngot:\n%+v", connID, ev)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for launch.connection.closed (origin_closed)")
				}
			})
		}
	})

	t.Run("should fail closed with route_swapped on normal launch after upstream proxy config edit", func(t *testing.T) {
		t.Parallel()
		var originHits atomic.Int32
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			for {
				if _, err := h1.ReadRequestHead(br); err != nil {
					return
				}
				originHits.Add(1)
				if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
					return
				}
			}
		})
		upstream := upstreamtest.NewHTTP(t)
		h := startLaunchHarness(t)
		cfg, err := ReadConfig(h.proxy.ConfigDir)
		if err != nil {
			t.Fatalf("ReadConfig: %v", err)
		}
		if err := cfg.AddUpstreamProxy(UpstreamProxyConfig{Name: "corp", URL: upstream.URL("http", "", "")}); err != nil {
			t.Fatalf("AddUpstreamProxy: %v", err)
		}
		h.proxy.SelectUpstreamProxy("corp")

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		cfg, err = ReadConfig(h.proxy.ConfigDir)
		if err != nil {
			t.Fatalf("ReadConfig before remove: %v", err)
		}
		if err := cfg.RemoveUpstreamProxy("corp"); err != nil {
			t.Fatalf("RemoveUpstreamProxy: %v", err)
		}

		_, err = h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /retired HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if !errors.Is(err, domain.ErrLaunchConnectionClosed) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionClosed, err)
		}
		got, getErr := h.proxy.GetLaunchConnection(connID)
		if getErr != nil || got.State != domain.LaunchConnectionClosed || got.Reason != domain.LaunchConnectionReasonRouteSwapped {
			t.Fatalf("\nwanted:\nclosed (route_swapped)\ngot:\n%+v err=%v", got, getErr)
		}
		if hits := originHits.Load(); hits != 0 {
			t.Fatalf("retired route must not receive any request, got %d hits", hits)
		}
	})

	t.Run("should preserve user Proxy-Authorization and claim launch on pinned HTTP/1.1 launch connection", func(t *testing.T) {
		t.Parallel()
		receivedAuth := make(chan string, 1)
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			head, err := h1.ReadRequestHead(br)
			if err != nil {
				return
			}
			receivedAuth <- head.Header.Get("Proxy-Authorization")
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			_, _ = io.Copy(io.Discard, br)
		})

		h := startLaunchHarness(t)
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		raw := "GET /auth HTTP/1.1\r\nHost: auth.internal\r\nProxy-Authorization: Basic dXNlcjpwYXNz\r\nX-Marasi-Metadata: {\"connection_id\":\"spoofed\"}\r\n\r\n"
		l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte(raw),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &connID,
		})
		if err != nil || l.Status != domain.LaunchCompleted {
			t.Fatalf("\nwanted:\ncompleted\ngot:\n%+v err=%v", l, err)
		}

		select {
		case gotAuth := <-receivedAuth:
			if gotAuth != "Basic dXNlcjpwYXNz" {
				t.Fatalf("origin Proxy-Authorization\nwanted:\nBasic dXNlcjpwYXNz\ngot:\n%q", gotAuth)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for origin request")
		}

		row, err := h.repository.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Metadata["connection_id"] != connID.String() {
			t.Fatalf("metadata.connection_id\nwanted:\n%s\ngot:\n%#v", connID.String(), row.Metadata["connection_id"])
		}
		if row.Metadata["launchpad_id"] != h.launchpadID.String() {
			t.Fatalf("metadata.launchpad_id\nwanted:\n%s\ngot:\n%#v", h.launchpadID.String(), row.Metadata["launchpad_id"])
		}
	})

	t.Run("should still obey configured waypoints when an ordinary proxied client sends X-Marasi-Metadata with connection_id", func(t *testing.T) {
		t.Parallel()
		waypointHit := make(chan string, 1)
		waypointOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			head, err := h1.ReadRequestHead(br)
			if err != nil {
				return
			}
			waypointHit <- head.Target
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nwp")
		})

		h := startLaunchHarness(t)
		h.proxy.waypointMu.Lock()
		h.proxy.Waypoints["spoof-target.invalid:80"] = waypointOrigin.addr
		h.proxy.waypointMu.Unlock()

		proxyURL, err := url.Parse("http://" + net.JoinHostPort(h.proxy.Addr, h.proxy.Port))
		if err != nil {
			t.Fatalf("parsing proxy url: %v", err)
		}
		client := &http.Client{
			Transport: &http.Transport{
				Proxy:              http.ProxyURL(proxyURL),
				DisableCompression: true,
			},
		}
		req, err := http.NewRequest(http.MethodGet, "http://spoof-target.invalid/wp-check", nil)
		if err != nil {
			t.Fatalf("creating request: %v", err)
		}
		req.Header.Set("X-Marasi-Metadata", `{"connection_id":"fake"}`)

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxied request failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "wp" {
			t.Fatalf("\nwanted:\n200 wp from waypoint origin\ngot:\n%d %q", resp.StatusCode, string(body))
		}
		select {
		case gotTarget := <-waypointHit:
			if gotTarget != "/wp-check" {
				t.Fatalf("\nwanted:\n/wp-check\ngot:\n%q", gotTarget)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("expected ordinary proxied client to hit waypoint origin despite X-Marasi-Metadata connection_id")
		}
	})
}
