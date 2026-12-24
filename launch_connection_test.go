package marasi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
	"github.com/tfkr-ae/marasi/internal/upstreamtest"
	"golang.org/x/net/http2"
)

func TestProxy_LaunchConnection_OpenListGetCloseAndEvents(t *testing.T) {
	t.Parallel()

	origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
		// Hold open until peer closes.
		_, _ = io.Copy(io.Discard, conn)
	})

	var (
		mu     sync.Mutex
		opened []domain.LaunchConnection
		closed []domain.LaunchConnection
	)
	openedCh := make(chan domain.LaunchConnection, 4)
	closedCh := make(chan domain.LaunchConnection, 4)

	h := startLaunchHarness(t,
		WithLaunchConnectionOpenedHandler(func(lc domain.LaunchConnection) {
			mu.Lock()
			opened = append(opened, lc)
			mu.Unlock()
			openedCh <- lc
		}),
		WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			mu.Lock()
			closed = append(closed, lc)
			mu.Unlock()
			closedCh <- lc
		}),
	)

	// Open first connection without name: defaults to its UUID.
	c1, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection c1: %v", err)
	}
	if c1.ID == uuid.Nil || c1.Name != c1.ID.String() || c1.State != domain.LaunchConnectionOpen || c1.Reason != "" || c1.ClosedAt != nil {
		t.Fatalf("unexpected c1: %+v", c1)
	}
	select {
	case ev := <-openedCh:
		if ev.ID != c1.ID || ev.Name != c1.Name || ev.State != domain.LaunchConnectionOpen {
			t.Fatalf("unexpected opened event for c1: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for opened event c1")
	}

	// Open second connection with explicit name.
	c2, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		Name:   "smuggle-socket",
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection c2: %v", err)
	}
	if c2.Name != "smuggle-socket" || c2.State != domain.LaunchConnectionOpen {
		t.Fatalf("unexpected c2: %+v", c2)
	}
	<-openedCh

	// List returns currently open connections oldest-first.
	list := h.proxy.LaunchConnections()
	if len(list) != 2 || list[0].ID != c1.ID || list[1].ID != c2.ID {
		t.Fatalf("\nwanted:\n[%s, %s]\ngot:\n%+v", c1.ID, c2.ID, list)
	}

	// Get returns open connection.
	got1, err := h.proxy.GetLaunchConnection(c1.ID)
	if err != nil || got1.ID != c1.ID || got1.State != domain.LaunchConnectionOpen {
		t.Fatalf("GetLaunchConnection(c1): got %+v, err %v", got1, err)
	}

	// Unknown ID returns ErrLaunchConnectionNotFound.
	if _, err := h.proxy.GetLaunchConnection(uuid.New()); !errors.Is(err, domain.ErrLaunchConnectionNotFound) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionNotFound, err)
	}
	if _, err := h.proxy.CloseLaunchConnection(uuid.New()); !errors.Is(err, domain.ErrLaunchConnectionNotFound) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionNotFound, err)
	}

	// Close c1 explicitly.
	closed1, err := h.proxy.CloseLaunchConnection(c1.ID)
	if err != nil {
		t.Fatalf("CloseLaunchConnection(c1): %v", err)
	}
	if closed1.State != domain.LaunchConnectionClosed || closed1.Reason != domain.LaunchConnectionReasonUser || closed1.ClosedAt == nil {
		t.Fatalf("unexpected closed1: %+v", closed1)
	}
	select {
	case ev := <-closedCh:
		if ev.ID != c1.ID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonUser || ev.ClosedAt == nil {
			t.Fatalf("unexpected closed event for c1: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for closed event c1")
	}

	// List now contains only c2.
	list = h.proxy.LaunchConnections()
	if len(list) != 1 || list[0].ID != c2.ID {
		t.Fatalf("\nwanted:\n[%s]\ngot:\n%+v", c2.ID, list)
	}

	// Get still returns c1 from closed history.
	gotClosed, err := h.proxy.GetLaunchConnection(c1.ID)
	if err != nil || gotClosed.State != domain.LaunchConnectionClosed || gotClosed.Reason != domain.LaunchConnectionReasonUser || gotClosed.ClosedAt == nil {
		t.Fatalf("GetLaunchConnection(closed c1): got %+v, err %v", gotClosed, err)
	}

	// Closing c1 again returns ErrLaunchConnectionClosed along with closed record.
	again, err := h.proxy.CloseLaunchConnection(c1.ID)
	if !errors.Is(err, domain.ErrLaunchConnectionClosed) || again.ID != c1.ID || again.Reason != domain.LaunchConnectionReasonUser {
		t.Fatalf("\nwanted:\nErrLaunchConnectionClosed for c1\ngot:\n%+v, err %v", again, err)
	}
}

func TestProxy_LaunchConnection_TLSWithSNI_LoopCheck_AndWaypoint(t *testing.T) {
	t.Parallel()

	t.Run("should perform TLS handshake with explicit SNI", func(t *testing.T) {
		t.Parallel()
		cert := newSelfSigned(t, "front.example", time.Now().Add(24*time.Hour))
		sniCh := make(chan string, 1)
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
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
			conn, err := tlsLn.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = io.Copy(io.Discard, conn)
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
		if !lc.Target.TLS || lc.Target.SNI != "front.example" || lc.Target.Port != port {
			t.Fatalf("unexpected TLS launch connection: %+v", lc)
		}
		select {
		case gotSNI := <-sniCh:
			if gotSNI != "front.example" {
				t.Fatalf("\nwanted SNI:\nfront.example\ngot:\n%q", gotSNI)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for TLS ClientHello SNI")
		}
	})

	t.Run("should refuse opening a launch connection targeting the proxy listener", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		proxyPort, err := strconv.Atoi(h.proxy.Port)
		if err != nil {
			t.Fatalf("parsing proxy port: %v", err)
		}
		_, err = h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: h.proxy.Addr, Port: proxyPort, TLS: false},
		})
		if err == nil || !errors.Is(err, errLoop) {
			t.Fatalf("\nwanted:\nerrLoop\ngot:\n%v", err)
		}
		if list := h.proxy.LaunchConnections(); len(list) != 0 {
			t.Fatalf("expected no open connections after loop refusal, got %d", len(list))
		}
	})

	t.Run("should honour waypoint override when dialing launch connection", func(t *testing.T) {
		t.Parallel()
		accepted := make(chan struct{}, 1)
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			accepted <- struct{}{}
			_, _ = io.Copy(io.Discard, conn)
		})
		h := startLaunchHarness(t)
		h.proxy.waypointMu.Lock()
		h.proxy.Waypoints = map[string]string{
			"virtual.example:80": origin.addr,
		}
		h.proxy.waypointMu.Unlock()

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: "virtual.example", TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection via waypoint: %v", err)
		}
		if lc.Target.Host != "virtual.example" || lc.Target.Port != 80 {
			t.Fatalf("unexpected target on waypoint connection: %+v", lc.Target)
		}
		select {
		case <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for waypoint origin connection")
		}
	})
}

func TestProxy_LaunchConnection_ClosedHistoryBounded(t *testing.T) {
	t.Parallel()

	origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
		_, _ = io.Copy(io.Discard, conn)
	})
	h := startLaunchHarness(t)
	h.proxy.closedLaunchConnLimit = 3

	var ids []uuid.UUID
	for range 5 {
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		if _, err := h.proxy.CloseLaunchConnection(lc.ID); err != nil {
			t.Fatalf("CloseLaunchConnection: %v", err)
		}
		ids = append(ids, lc.ID)
	}

	// First two evicted; last three still readable.
	for i := 0; i < 2; i++ {
		if _, err := h.proxy.GetLaunchConnection(ids[i]); !errors.Is(err, domain.ErrLaunchConnectionNotFound) {
			t.Fatalf("ids[%d] should be evicted, got err %v", i, err)
		}
	}
	for i := 2; i < 5; i++ {
		got, err := h.proxy.GetLaunchConnection(ids[i])
		if err != nil || got.State != domain.LaunchConnectionClosed {
			t.Fatalf("ids[%d] should remain in closed history, got %+v err %v", i, got, err)
		}
	}
}

func TestProxy_LaunchConnection_RawReuseAcrossLaunchpadsAndPipelinedBytes(t *testing.T) {
	t.Parallel()

	var acceptCount atomic.Int32
	origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
		acceptCount.Add(1)
		br := bufio.NewReader(conn)
		// First request: answer with TWO pipelined HTTP/1.1 responses back-to-back.
		if _, err := h1.ReadRequestHead(br); err != nil {
			return
		}
		_, _ = io.WriteString(conn,
			"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 5\r\n\r\nfirst"+
				"HTTP/1.1 201 Created\r\nContent-Type: text/plain\r\nContent-Length: 6\r\n\r\nsecond")
		// Next request arrives on the exact same TCP connection (from a different launchpad).
		if _, err := h1.ReadRequestHead(br); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 202 Accepted\r\nContent-Type: text/plain\r\nContent-Length: 5\r\n\r\nthird")
		// Keep open until client closes.
		_, _ = io.Copy(io.Discard, br)
	})

	h := startLaunchHarness(t)
	// Create a second launchpad to verify cross-launchpad connection reuse.
	secondLP, err := h.proxy.LaunchpadRepo.CreateLaunchpad("Second", "Cross-LP reuse")
	if err != nil {
		t.Fatalf("CreateLaunchpad: %v", err)
	}

	lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		Name:   "shared-conn",
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection: %v", err)
	}
	connID := lc.ID

	// Launch 1 from first launchpad reads only the first HTTP response; second stays buffered.
	l1, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          []byte("GET /one HTTP/1.1\r\nHost: example.test\r\n\r\n"),
		LaunchpadID:  h.launchpadID,
		Mode:         domain.LaunchModeRaw,
		ConnectionID: &connID,
	})
	if err != nil || l1.Status != domain.LaunchCompleted {
		t.Fatalf("launch 1: got %+v err %v", l1, err)
	}

	// Launch 2: 0-byte raw launch from second launchpad drains the buffered second pipelined response!
	l2, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          nil,
		LaunchpadID:  secondLP,
		Mode:         domain.LaunchModeRaw,
		ConnectionID: &connID,
	})
	if err != nil || l2.Status != domain.LaunchCompleted {
		t.Fatalf("launch 2 (0-byte buffered read): got %+v err %v", l2, err)
	}

	// Launch 3 from second launchpad sends a second request over the exact same socket!
	l3, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          []byte("GET /three HTTP/1.1\r\nHost: example.test\r\n\r\n"),
		LaunchpadID:  secondLP,
		Mode:         domain.LaunchModeRaw,
		ConnectionID: &connID,
	})
	if err != nil || l3.Status != domain.LaunchCompleted {
		t.Fatalf("launch 3: got %+v err %v", l3, err)
	}

	if got := acceptCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 accepted origin connection across 3 launches, got %d", got)
	}
	// Connection is still open.
	if state, err := h.proxy.GetLaunchConnection(connID); err != nil || state.State != domain.LaunchConnectionOpen {
		t.Fatalf("expected connection still open, got %+v err %v", state, err)
	}

	// Verify stored pairs and metadata.
	row1, err := h.proxy.TrafficRepo.GetRequestResponseRow(l1.ID)
	if err != nil {
		t.Fatalf("GetRequestResponseRow l1: %v", err)
	}
	if row1.Response.StatusCode != 200 || !strings.HasSuffix(string(row1.Response.Raw), "first") || row1.Metadata["connection_id"] != connID.String() {
		t.Fatalf("unexpected row1: status=%d raw=%q meta=%#v", row1.Response.StatusCode, string(row1.Response.Raw), row1.Metadata)
	}
	row2, err := h.proxy.TrafficRepo.GetRequestResponseRow(l2.ID)
	if err != nil {
		t.Fatalf("GetRequestResponseRow l2: %v", err)
	}
	if row2.Response.StatusCode != 201 || !strings.HasSuffix(string(row2.Response.Raw), "second") || row2.Metadata["connection_id"] != connID.String() || len(row2.Request.Raw) != 0 {
		t.Fatalf("unexpected row2: status=%d reqLen=%d raw=%q meta=%#v", row2.Response.StatusCode, len(row2.Request.Raw), string(row2.Response.Raw), row2.Metadata)
	}
	row3, err := h.proxy.TrafficRepo.GetRequestResponseRow(l3.ID)
	if err != nil {
		t.Fatalf("GetRequestResponseRow l3: %v", err)
	}
	if row3.Response.StatusCode != 202 || !strings.HasSuffix(string(row3.Response.Raw), "third") || row3.Metadata["connection_id"] != connID.String() {
		t.Fatalf("unexpected row3: status=%d raw=%q meta=%#v", row3.Response.StatusCode, string(row3.Response.Raw), row3.Metadata)
	}
}

func TestProxy_LaunchConnection_Errors_ReadTimeout_Cancel_AndOriginClose(t *testing.T) {
	t.Parallel()

	t.Run("should refuse unknown, busy, closed, and conflicting target on connection_id launch", func(t *testing.T) {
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

		// Unknown connection ID.
		unknown := uuid.New()
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET / HTTP/1.1\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &unknown,
		}); !errors.Is(err, domain.ErrLaunchConnectionNotFound) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionNotFound, err)
		}

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		connID := lc.ID

		// Conflicting target + connection_id refused.
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET / HTTP/1.1\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			Target:       &domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
			ConnectionID: &connID,
		}); err == nil {
			t.Fatal("expected error when combining connection_id and target")
		}

		// Start first launch; while in flight, second launch gets ErrLaunchConnectionBusy.
		firstID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions first: %v", err)
		}
		<-started

		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /busy HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		}); !errors.Is(err, domain.ErrLaunchConnectionBusy) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionBusy, err)
		}

		// Let first launch complete.
		release <- struct{}{}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			l, err := h.proxy.GetLaunch(firstID)
			if err == nil && l.Status == domain.LaunchCompleted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Close connection, then attempt launch -> ErrLaunchConnectionClosed (never reconnects).
		if _, err := h.proxy.CloseLaunchConnection(connID); err != nil {
			t.Fatalf("CloseLaunchConnection: %v", err)
		}
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /after-close HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		}); !errors.Is(err, domain.ErrLaunchConnectionClosed) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionClosed, err)
		}
	})

	t.Run("should keep connection open on read_timeout (0 and positive) for split request and delayed response", func(t *testing.T) {
		t.Parallel()
		var acceptCount atomic.Int32
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			acceptCount.Add(1)
			br := bufio.NewReader(conn)
			// Expect a request split across two raw launches!
			head, err := h1.ReadRequestHead(br)
			if err != nil {
				return
			}
			if head.Target != "/split" {
				return
			}
			// Delay response briefly so a short positive read_timeout expires first, then respond.
			time.Sleep(150 * time.Millisecond)
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ndone")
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

		// Part 1: write first half of request with read_timeout = 0.
		zero := time.Duration(0)
		l1, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /split HTTP/1.1\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
			ReadTimeout:  &zero,
		})
		if err != nil || l1.Status != domain.LaunchCompleted {
			t.Fatalf("part 1: got %+v err %v", l1, err)
		}
		if got, err := h.proxy.GetLaunchConnection(connID); err != nil || got.State != domain.LaunchConnectionOpen {
			t.Fatalf("expected connection open after read_timeout=0, got %+v err %v", got, err)
		}

		// Part 2: finish request with short read_timeout (40ms) so timeout hits before origin replies.
		short := 40 * time.Millisecond
		l2, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("Host: split.example\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
			ReadTimeout:  &short,
		})
		if err != nil || l2.Status != domain.LaunchCompleted {
			t.Fatalf("part 2: got %+v err %v", l2, err)
		}
		if got, err := h.proxy.GetLaunchConnection(connID); err != nil || got.State != domain.LaunchConnectionOpen {
			t.Fatalf("expected connection open after positive read_timeout, got %+v err %v", got, err)
		}
		row2, err := h.proxy.TrafficRepo.GetRequestResponseRow(l2.ID)
		if err != nil || row2.Metadata[rawResponseTimedOutMetadataKey] != true {
			t.Fatalf("expected raw_response_timed_out on l2, got row=%+v err=%v", row2, err)
		}

		// Part 3: 0-byte raw launch collects the delayed response on the same socket!
		l3, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          nil,
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		})
		if err != nil || l3.Status != domain.LaunchCompleted {
			t.Fatalf("part 3: got %+v err %v", l3, err)
		}
		row3, err := h.proxy.TrafficRepo.GetRequestResponseRow(l3.ID)
		if err != nil || row3.Response.StatusCode != 200 || !strings.HasSuffix(string(row3.Response.Raw), "done") {
			t.Fatalf("expected delayed 200 done on l3, got status=%d raw=%q err=%v", row3.Response.StatusCode, string(row3.Response.Raw), err)
		}
		if got := acceptCount.Load(); got != 1 {
			t.Fatalf("expected 1 accepted socket, got %d", got)
		}
	})

	t.Run("should close connection with reason cancelled when in-flight launch is cancelled", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{}, 1)
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			buf := make([]byte, 16)
			_, _ = conn.Read(buf)
			started <- struct{}{}
			_, _ = io.Copy(io.Discard, conn)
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
			Mode:         domain.LaunchModeRaw,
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
	})

	t.Run("should close connection with reason origin_closed on Connection: close response", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 3\r\n\r\nbye")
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
			Raw:          []byte("GET /bye HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		})
		if err != nil || l.Status != domain.LaunchCompleted {
			t.Fatalf("launch: got %+v err %v", l, err)
		}

		select {
		case ev := <-closedCh:
			if ev.ID != connID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonOriginClosed {
				t.Fatalf("\nwanted:\nclosed origin_closed for %s\ngot:\n%+v", connID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for launch.connection.closed (origin_closed)")
		}
	})
}

func TestProxy_LaunchConnection_ManualTLSOverRawTCP(t *testing.T) {
	t.Parallel()

	cert := newSelfSigned(t, "manual.tls.example", time.Now().Add(24*time.Hour))
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	defer rawLn.Close()
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MaxVersion:   tls.VersionTLS12,
	})
	go func() {
		conn, err := tlsLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Drive TLS handshake so server writes ServerHello in response to raw ClientHello.
		_ = conn.(*tls.Conn).Handshake()
	}()
	host, portStr, _ := net.SplitHostPort(rawLn.Addr().String())
	port, _ := strconv.Atoi(portStr)

	// Capture a real TLS 1.2 ClientHello bytes by running tls.Client over net.Pipe.
	clientPipe, serverPipe := net.Pipe()
	clientHelloCh := make(chan []byte, 1)
	go func() {
		defer serverPipe.Close()
		buf := make([]byte, 4096)
		n, _ := serverPipe.Read(buf)
		clientHelloCh <- bytes.Clone(buf[:n])
	}()
	go func() {
		defer clientPipe.Close()
		tc := tls.Client(clientPipe, &tls.Config{
			ServerName:         "manual.tls.example",
			InsecureSkipVerify: true,
			MaxVersion:         tls.VersionTLS12,
		})
		_ = tc.Handshake()
	}()
	clientHello := <-clientHelloCh
	if len(clientHello) < 6 || clientHello[0] != 0x16 {
		t.Fatalf("expected TLS handshake record (0x16), got %x", clientHello)
	}

	h := startLaunchHarness(t)
	// Open a PLAIN TCP launch connection (tls: false) to the TLS listener!
	lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: host, Port: port, TLS: false},
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection plain TCP to TLS listener: %v", err)
	}
	connID := lc.ID

	// Send raw ClientHello bytes and capture raw ServerHello bytes!
	rt := 300 * time.Millisecond
	l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw:          clientHello,
		LaunchpadID:  h.launchpadID,
		Mode:         domain.LaunchModeRaw,
		ConnectionID: &connID,
		ReadTimeout:  &rt,
	})
	if err != nil || l.Status != domain.LaunchCompleted {
		t.Fatalf("manual TLS launch: got %+v err %v", l, err)
	}
	row, err := h.proxy.TrafficRepo.GetRequestResponseRow(l.ID)
	if err != nil {
		t.Fatalf("GetRequestResponseRow: %v", err)
	}
	// TLS record type 0x16 (Handshake), handshake message type 0x02 (ServerHello).
	resp := []byte(row.Response.Raw)
	if len(resp) < 6 || resp[0] != 0x16 || resp[5] != 0x02 {
		t.Fatalf("expected raw TLS ServerHello (0x16 ... 0x02), got len=%d prefix=%x", len(resp), resp[:min(len(resp), 10)])
	}
	if row.Response.Status != "" || row.Response.StatusCode != 0 {
		t.Fatalf("expected non-HTTP empty status/0 code, got status=%q code=%d", row.Response.Status, row.Response.StatusCode)
	}
	// Connection stays open after read_timeout!
	if state, err := h.proxy.GetLaunchConnection(connID); err != nil || state.State != domain.LaunchConnectionOpen {
		t.Fatalf("expected raw TCP connection to remain open after ServerHello read_timeout, got %+v err %v", state, err)
	}
}

func TestProxy_LaunchConnection_IdleWatch_RouteSwap_Lifecycle_AndDeleteLaunchpad(t *testing.T) {
	t.Parallel()

	t.Run("should detect idle origin close immediately without consuming unsolicited bytes", func(t *testing.T) {
		t.Parallel()

		// Sub-case A: origin closes while idle -> immediate origin_closed event.
		closeOriginNow := make(chan struct{})
		originClose := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			<-closeOriginNow
		})

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		cClose, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: originClose.host, Port: originClose.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection cClose: %v", err)
		}
		close(closeOriginNow)

		select {
		case ev := <-closedCh:
			if ev.ID != cClose.ID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonOriginClosed {
				t.Fatalf("\nwanted:\norigin_closed for %s\ngot:\n%+v", cClose.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for idle origin_closed detection")
		}

		// Sub-case B: origin sends unsolicited banner bytes while idle; watcher must NOT consume or close.
		bannerSent := make(chan struct{})
		originBanner := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.WriteString(conn, "220 READY BANNER\r\n")
			close(bannerSent)
			_, _ = io.Copy(io.Discard, conn)
		})
		cBanner, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: originBanner.host, Port: originBanner.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection cBanner: %v", err)
		}
		<-bannerSent
		// Give watcher a moment to observe Peek(1) returning nil.
		time.Sleep(50 * time.Millisecond)

		if state, err := h.proxy.GetLaunchConnection(cBanner.ID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("connection should stay open after unsolicited bytes, got %+v err %v", state, err)
		}

		rt := 100 * time.Millisecond
		connID := cBanner.ID
		l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          nil,
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
			ReadTimeout:  &rt,
		})
		if err != nil || l.Status != domain.LaunchCompleted {
			t.Fatalf("0-byte banner launch: got %+v err %v", l, err)
		}
		row, err := h.proxy.TrafficRepo.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if got := string(row.Response.Raw); got != "220 READY BANNER\r\n" {
			t.Fatalf("\nwanted unsolicited bytes intact:\n%q\ngot:\n%q", "220 READY BANNER\r\n", got)
		}
	})

	t.Run("should close idle connections immediately on route swap and retire busy ones on completion", func(t *testing.T) {
		t.Parallel()
		busyStarted := make(chan struct{}, 1)
		releaseBusy := make(chan struct{})
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			busyStarted <- struct{}{}
			<-releaseBusy
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			_, _ = io.Copy(io.Discard, br)
		})
		defer close(releaseBusy)

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		idleConn, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
			Name:   "idle-conn",
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection idle: %v", err)
		}
		busyConn, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
			Name:   "busy-conn",
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection busy: %v", err)
		}

		busyID := busyConn.ID
		launchID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /in-flight HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &busyID,
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions busy: %v", err)
		}
		<-busyStarted

		// Trigger a route swap to a new Route pointer.
		h.proxy.setRoute(&Route{Name: "other-upstream", Scheme: UpstreamProxyHTTP, Host: "127.0.0.1", Port: 9})

		// Idle connection closes immediately with reason route_swapped.
		select {
		case ev := <-closedCh:
			if ev.ID != idleConn.ID || ev.Reason != domain.LaunchConnectionReasonRouteSwapped {
				t.Fatalf("\nwanted:\nidle %s route_swapped\ngot:\n%+v", idleConn.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for idle connection route_swapped close")
		}

		// Busy connection is still open while launch is in flight.
		if state, err := h.proxy.GetLaunchConnection(busyConn.ID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("busy connection should stay open until launch finishes, got %+v err %v", state, err)
		}

		// Let the in-flight launch finish; busy connection now retires with route_swapped.
		releaseBusy <- struct{}{}
		select {
		case ev := <-closedCh:
			if ev.ID != busyConn.ID || ev.Reason != domain.LaunchConnectionReasonRouteSwapped {
				t.Fatalf("\nwanted:\nbusy %s route_swapped\ngot:\n%+v", busyConn.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for busy connection route_swapped close")
		}
		// Verify the in-flight launch itself completed cleanly!
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			l, err := h.proxy.GetLaunch(launchID)
			if err == nil && l.Status == domain.LaunchCompleted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if l, err := h.proxy.GetLaunch(launchID); err != nil || l.Status != domain.LaunchCompleted {
			t.Fatalf("expected busy launch to complete before retirement, got %+v err %v", l, err)
		}
	})

	t.Run("should keep connections intact on launchpad deletion and close with interrupted on project switch and proxy close", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		c1, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection c1: %v", err)
		}

		// Delete launchpad: global launch connection must stay open!
		if err := h.proxy.DeleteLaunchpad(h.launchpadID); err != nil {
			t.Fatalf("DeleteLaunchpad: %v", err)
		}
		if state, err := h.proxy.GetLaunchConnection(c1.ID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("deleting launchpad must not close launch connection, got %+v err %v", state, err)
		}

		// Project switch (CloseLiveTrafficAndFlush + SetProjectResources): closes open connections with reason interrupted!
		if err := h.proxy.CloseLiveTrafficAndFlush(); err != nil {
			t.Fatalf("CloseLiveTrafficAndFlush: %v", err)
		}
		h.proxy.SetProjectResources(ProjectResources{
			Repository: h.repository,
			Scope:      h.proxy.Scope,
		})
		select {
		case ev := <-closedCh:
			if ev.ID != c1.ID || ev.Reason != domain.LaunchConnectionReasonInterrupted {
				t.Fatalf("\nwanted:\nc1 interrupted on project switch\ngot:\n%+v", ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for interrupted close on project switch")
		}

		// Open another connection and close proxy: closes with reason interrupted!
		c2, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection c2: %v", err)
		}
		if err := h.proxy.Close(); err != nil {
			t.Fatalf("Proxy.Close: %v", err)
		}
		select {
		case ev := <-closedCh:
			if ev.ID != c2.ID || ev.Reason != domain.LaunchConnectionReasonInterrupted {
				t.Fatalf("\nwanted:\nc2 interrupted on Proxy.Close\ngot:\n%+v", ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for interrupted close on Proxy.Close")
		}
	})

	t.Run("should preserve waypoint metadata on raw launches reusing a waypoint-routed connection", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			br := bufio.NewReader(conn)
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			_, _ = io.Copy(io.Discard, br)
		})

		h := startLaunchHarness(t)
		h.proxy.waypointMu.Lock()
		h.proxy.Waypoints = map[string]string{
			"wp.example:80": origin.addr,
		}
		h.proxy.waypointMu.Unlock()

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: "wp.example", TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection via waypoint: %v", err)
		}
		connID := lc.ID
		l, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /wp HTTP/1.1\r\nHost: wp.example\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		})
		if err != nil || l.Status != domain.LaunchCompleted {
			t.Fatalf("launch: got %+v err %v", l, err)
		}
		row, err := h.proxy.TrafficRepo.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Metadata["original_host"] != "wp.example:80" || row.Metadata["override_host"] != origin.addr || row.Metadata["connection_id"] != connID.String() {
			t.Fatalf("unexpected waypoint metadata on reused connection: %#v", row.Metadata)
		}
	})

	t.Run("should close multiple connections in deterministic oldest-first order on CloseLaunchConnections and route swap", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})

		var (
			mu        sync.Mutex
			closedIDs []uuid.UUID
		)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			mu.Lock()
			closedIDs = append(closedIDs, lc.ID)
			mu.Unlock()
		}))

		var wantOrder []uuid.UUID
		for range 5 {
			lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
				Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
			})
			if err != nil {
				t.Fatalf("OpenLaunchConnection: %v", err)
			}
			wantOrder = append(wantOrder, lc.ID)
			time.Sleep(2 * time.Millisecond)
		}

		h.proxy.setRoute(&Route{Name: "swap-order", Scheme: UpstreamProxyHTTP, Host: "127.0.0.1", Port: 9})
		mu.Lock()
		gotSwap := append([]uuid.UUID(nil), closedIDs...)
		closedIDs = nil
		mu.Unlock()
		if len(gotSwap) != len(wantOrder) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOrder, gotSwap)
		}
		for i := range wantOrder {
			if gotSwap[i] != wantOrder[i] {
				t.Fatalf("route swap close order\nwanted:\n%v\ngot:\n%v", wantOrder, gotSwap)
			}
		}

		h.proxy.setRoute(DirectRoute())
		wantClose := wantOrder[:0]
		for range 5 {
			lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
				Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
			})
			if err != nil {
				t.Fatalf("OpenLaunchConnection: %v", err)
			}
			wantClose = append(wantClose, lc.ID)
			time.Sleep(2 * time.Millisecond)
		}

		h.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
		mu.Lock()
		gotClose := append([]uuid.UUID(nil), closedIDs...)
		mu.Unlock()
		if len(gotClose) != len(wantClose) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantClose, gotClose)
		}
		for i := range wantClose {
			if gotClose[i] != wantClose[i] {
				t.Fatalf("CloseLaunchConnections order\nwanted:\n%v\ngot:\n%v", wantClose, gotClose)
			}
		}
	})
}

func TestProxy_LaunchConnection_ConcurrencyAndRouteEnforcement(t *testing.T) {
	t.Parallel()

	t.Run("should never allow concurrent acquire to borrow a connection during release-close or detach", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})
		h := startLaunchHarness(t)

		for _, detach := range []bool{false, true} {
			for range 20 {
				opened, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
					Target: domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
				})
				if err != nil {
					t.Fatalf("OpenLaunchConnection: %v", err)
				}
				lc, err := h.proxy.acquireLaunchConnection(opened.ID, domain.LaunchConnectionProtocolDefault)
				if err != nil {
					t.Fatalf("acquireLaunchConnection: %v", err)
				}
				var detachedSocket *routedConn
				if detach {
					detachedSocket = lc.conn
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				var borrowed atomic.Int32
				for range 6 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						if err := lc.acquire(); err == nil {
							borrowed.Add(1)
							lc.release("")
						}
					}()
				}
				close(start)
				if detach {
					lc.detachAndClose(domain.LaunchConnectionReasonOriginClosed)
				} else {
					lc.release(domain.LaunchConnectionReasonOriginClosed)
				}
				wg.Wait()
				if detachedSocket != nil {
					_ = detachedSocket.Close()
				}
				if got := borrowed.Load(); got != 0 {
					t.Fatalf("detach=%v: concurrent acquire must never borrow a dying connection, got %d", detach, got)
				}
			}
		}
	})

	t.Run("should fail closed with route_swapped on raw launch after upstream proxy config edit", func(t *testing.T) {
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

		// Edit marasi_config.yaml by removing "corp" without calling SelectUpstreamProxy.
		// Ensure file mtime/size changes so routeResolver detects the edit.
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
			Mode:         domain.LaunchModeRaw,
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

	t.Run("should not register a launch connection when CloseLaunchConnections interrupts an in-flight dial", func(t *testing.T) {
		t.Parallel()
		for _, proto := range []domain.LaunchConnectionProtocol{
			domain.LaunchConnectionProtocolDefault,
			domain.LaunchConnectionProtocolH2,
		} {
			t.Run("should discard "+string(proto)+" connection dialed across project switch", func(t *testing.T) {
				t.Parallel()
				cert := newSelfSigned(t, "mid-dial.example", time.Now().Add(24*time.Hour))
				dialArrived := make(chan struct{}, 1)
				releaseHandshake := make(chan struct{})
				connClosed := make(chan struct{}, 1)

				rawLn, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("listen: %v", err)
				}
				t.Cleanup(func() { rawLn.Close() })

				alpn := []string{"http/1.1"}
				if proto == domain.LaunchConnectionProtocolH2 {
					alpn = []string{domain.ProtocolHTTP2}
				}
				tlsLn := tls.NewListener(rawLn, &tls.Config{
					Certificates: []tls.Certificate{cert},
					NextProtos:   alpn,
					GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
						select {
						case dialArrived <- struct{}{}:
						default:
						}
						<-releaseHandshake
						return nil, nil
					},
				})
				go func() {
					conn, err := tlsLn.Accept()
					if err != nil {
						return
					}
					defer func() {
						conn.Close()
						select {
						case connClosed <- struct{}{}:
						default:
						}
					}()
					if tlsConn, ok := conn.(*tls.Conn); ok {
						if err := tlsConn.Handshake(); err != nil {
							return
						}
					}
					if proto == domain.LaunchConnectionProtocolH2 {
						// Complete the HTTP/2 server preface so startH2Origin
						// finishes and reaches the post-dial generation check.
						framer := http2.NewFramer(conn, conn)
						_ = framer.WriteSettings()
					}
					_, _ = io.Copy(io.Discard, conn)
				}()
				host, portStr, _ := net.SplitHostPort(rawLn.Addr().String())
				port, _ := strconv.Atoi(portStr)

				h := startLaunchHarness(t, WithTLS())
				openErrCh := make(chan error, 1)
				go func() {
					_, openErr := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
						Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true, SNI: "mid-dial.example"},
						Protocol: proto,
					})
					openErrCh <- openErr
				}()

				select {
				case <-dialArrived:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for in-flight dial to reach TLS origin")
				}

				// Simulate project switch closing all launch connections mid-dial.
				h.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
				close(releaseHandshake)

				select {
				case openErr := <-openErrCh:
					if !errors.Is(openErr, errLaunchConnectionInterrupted) {
						t.Fatalf("\nwanted:\n%v\ngot:\n%v", errLaunchConnectionInterrupted, openErr)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for OpenLaunchConnection to return")
				}
				if openConns := h.proxy.LaunchConnections(); len(openConns) != 0 {
					t.Fatalf("expected 0 registered launch connections after interrupted dial, got %+v", openConns)
				}
				select {
				case <-connClosed:
				case <-time.After(5 * time.Second):
					t.Fatal("expected discarded socket to be closed immediately")
				}
			})
		}
	})
}
