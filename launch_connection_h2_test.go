package marasi

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"golang.org/x/net/http2"
)

// newH2CTestOrigin serves plain-TCP HTTP/2 (prior-knowledge h2c) frame by frame
// like newH2TestOrigin, handing each accepted connection to the test.
func newH2CTestOrigin(t *testing.T, settings ...http2.Setting) *h2TestOrigin {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for h2c origin: %v", err)
	}
	origin := &h2TestOrigin{
		addr:  l.Addr().String(),
		conns: make(chan *h2TestPeer, 4),
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				preface := make([]byte, len(http2.ClientPreface))
				if _, err := io.ReadFull(conn, preface); err != nil || string(preface) != http2.ClientPreface {
					conn.Close()
					return
				}
				peer := newH2TestPeer(conn)
				peer.write(func(f *http2.Framer) error { return f.WriteSettings(settings...) })
				first, err := peer.framer.ReadFrame()
				if err != nil {
					conn.Close()
					return
				}
				sf, ok := first.(*http2.SettingsFrame)
				if !ok {
					conn.Close()
					return
				}
				sf.ForeachSetting(func(s http2.Setting) error {
					peer.settings = append(peer.settings, s)
					return nil
				})
				peer.write(func(f *http2.Framer) error { return f.WriteSettingsAck() })
				go peer.read()
				origin.conns <- peer
			}()
		}
	}()
	return origin
}

func splitHostPortInt(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("splitting %q: %v", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parsing port %q: %v", portStr, err)
	}
	return host, port
}

func TestProxy_LaunchConnection_H2_TLSReuseAndPipeline(t *testing.T) {
	t.Parallel()

	t.Run("should negotiate ALPN h2 alone with SNI and reuse streams 1, 3, 5 across sequential launches and launchpads through the full HTTP/2 pipeline", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		h := startLaunchHarness(t, WithTLS())
		otherPad, err := h.repository.CreateLaunchpad("second-pad", "")
		if err != nil {
			t.Fatalf("creating second launchpad: %v", err)
		}

		// Attach a request modifier (simulating Lua extension) and verify it runs on every launch.
		var modRuns atomic.Int32
		h.proxy.AddRequestPairModifier(func(_ *Proxy, pair *Pair) error {
			n := modRuns.Add(1)
			pair.Request.Header.Set("x-ext", "run-"+strconv.Itoa(int(n)))
			return nil
		})

		// Open TLS h2 launch connection with explicit SNI.
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{
				Host: host,
				Port: port,
				TLS:  true,
				SNI:  "front-h2.example",
			},
			Name:     "shared-h2",
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection(h2 TLS): %v", err)
		}
		if lc.Protocol != domain.LaunchConnectionProtocolH2 || lc.State != domain.LaunchConnectionOpen || lc.Name != "shared-h2" {
			t.Fatalf("unexpected opened h2 launch connection: %+v", lc)
		}

		// Origin must have received ALPN ["h2"] alone and explicit SNI during Open.
		select {
		case offered := <-origin.offered:
			if !slices.Equal(offered, []string{domain.ProtocolHTTP2}) {
				t.Fatalf("ALPN offered\nwanted:\n[h2]\ngot:\n%v", offered)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ALPN offered")
		}
		upstream := origin.accept(t)
		tlsConn, ok := upstream.conn.(*tls.Conn)
		if !ok {
			t.Fatalf("expected TLS origin conn, got %T", upstream.conn)
		}
		if gotSNI := tlsConn.ConnectionState().ServerName; gotSNI != "front-h2.example" {
			t.Fatalf("origin SNI\nwanted:\nfront-h2.example\ngot:\n%q", gotSNI)
		}

		// Launch 1 (from default launchpad): preserves :authority and host, decodes gzip response.
		raw1 := "POST /step1 HTTP/2\r\n:authority: tenant-a.internal\r\nhost: host-a.internal\r\nx-seq: 1\r\n\r\nbody-1"
		done1 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte(raw1),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("launch 1 error: %v", launchErr)
			}
			done1 <- launch
		}()

		id1 := upstream.nthStream(t, 0)
		if id1 != 1 {
			t.Fatalf("first stream ID\nwanted:\n1\ngot:\n%d", id1)
		}
		req1 := upstream.stream(t, id1)
		wantFields1 := h2Fields{
			{":method", "POST", false},
			{":path", "/step1", false},
			{":authority", "tenant-a.internal", false},
			{":scheme", "https", false},
			{"host", "host-a.internal", false},
			{"x-seq", "1", false},
			{"x-ext", "run-1", false},
		}
		if len(req1.headers) != 1 || !equalFields(req1.headers[0], wantFields1) || string(req1.data) != "body-1" {
			t.Fatalf("stream 1 request\nwanted:\n%v %q\ngot:\n%v %q", wantFields1, "body-1", req1.headers, req1.data)
		}
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write([]byte("decoded-reply-1"))
		_ = gz.Close()
		upstream.headers(id1, false, ":status", "200", "content-type", "text/plain", "content-encoding", "gzip")
		upstream.data(id1, true, gzBuf.String())

		l1 := waitLaunch(t, done1)
		if l1.Status != domain.LaunchCompleted {
			t.Fatalf("launch 1\nwanted:\ncompleted\ngot:\n%+v", l1)
		}

		// Launch 2 (from second launchpad): runs on stream 3 of the SAME connection.
		raw2 := "GET /step2 HTTP/2\r\n:authority: tenant-b.internal\r\nx-seq: 2\r\n\r\n"
		done2 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte(raw2),
				LaunchpadID:  otherPad,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("launch 2 error: %v", launchErr)
			}
			done2 <- launch
		}()

		id2 := upstream.nthStream(t, 1)
		if id2 != 3 {
			t.Fatalf("second stream ID\nwanted:\n3\ngot:\n%d", id2)
		}
		req2 := upstream.stream(t, id2)
		if gotAuth, _ := req2.headers[0].get(":authority"); gotAuth != "tenant-b.internal" {
			t.Fatalf("stream 3 :authority\nwanted:\ntenant-b.internal\ngot:\n%q", gotAuth)
		}
		if gotExt, _ := req2.headers[0].get("x-ext"); gotExt != "run-2" {
			t.Fatalf("stream 3 x-ext\nwanted:\nrun-2\ngot:\n%q", gotExt)
		}
		upstream.headers(id2, false, ":status", "201", "content-type", "text/plain")
		upstream.data(id2, true, "reply-2")

		l2 := waitLaunch(t, done2)
		if l2.Status != domain.LaunchCompleted {
			t.Fatalf("launch 2\nwanted:\ncompleted\ngot:\n%+v", l2)
		}

		// Launch 3: runs on stream 5 of the SAME connection.
		raw3 := "GET /step3 HTTP/2\r\n:authority: tenant-c.internal\r\n\r\n"
		done3 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte(raw3),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("launch 3 error: %v", launchErr)
			}
			done3 <- launch
		}()

		id3 := upstream.nthStream(t, 2)
		if id3 != 5 {
			t.Fatalf("third stream ID\nwanted:\n5\ngot:\n%d", id3)
		}
		_ = upstream.stream(t, id3)
		upstream.headers(id3, true, ":status", "204")

		l3 := waitLaunch(t, done3)
		if l3.Status != domain.LaunchCompleted {
			t.Fatalf("launch 3\nwanted:\ncompleted\ngot:\n%+v", l3)
		}

		// Verify no second connection was dialed to the origin.
		select {
		case extra := <-origin.conns:
			extra.conn.Close()
			t.Fatal("expected only 1 origin connection across all 3 launches, got a second")
		default:
		}

		// Verify captured pair metadata, decoded response, and launchpad linkage.
		row1, err := h.repository.GetRequestResponseRow(l1.ID)
		if err != nil {
			t.Fatalf("reading stored pair 1: %v", err)
		}
		if row1.Metadata["connection_id"] != lc.ID.String() {
			t.Fatalf("pair 1 metadata.connection_id\nwanted:\n%s\ngot:\n%v", lc.ID, row1.Metadata["connection_id"])
		}
		wantTarget := map[string]any{
			"host": host,
			"port": float64(port),
			"tls":  true,
			"sni":  "front-h2.example",
		}
		if !reflect.DeepEqual(row1.Metadata["target"], wantTarget) {
			t.Fatalf("pair 1 metadata.target\nwanted:\n%#v\ngot:\n%#v", wantTarget, row1.Metadata["target"])
		}
		if !strings.HasSuffix(string(row1.Response.Raw), "\r\n\r\ndecoded-reply-1") {
			t.Fatalf("pair 1 response should be gzip-decoded, got:\n%q", string(row1.Response.Raw))
		}
		if row1.Request.ClientProtocol != domain.ProtocolHTTP2 || row1.Request.OriginProtocol != domain.ProtocolHTTP2 {
			t.Fatalf("pair 1 protocols\nwanted:\nh2->h2\ngot:\n%s->%s", row1.Request.ClientProtocol, row1.Request.OriginProtocol)
		}

		row2, err := h.repository.GetRequestResponseRow(l2.ID)
		if err != nil {
			t.Fatalf("reading stored pair 2: %v", err)
		}
		if row2.Metadata["connection_id"] != lc.ID.String() || row2.Metadata["launchpad_id"] != otherPad.String() {
			t.Fatalf("pair 2 metadata: %+v", row2.Metadata)
		}

		// Connection stays open after all 3 launches.
		gotConn, err := h.proxy.GetLaunchConnection(lc.ID)
		if err != nil || gotConn.State != domain.LaunchConnectionOpen {
			t.Fatalf("expected connection to remain open, got %+v err=%v", gotConn, err)
		}
	})

	t.Run("should fail to open TLS h2 launch connection without falling back when origin only speaks HTTP/1.1 or offers no ALPN", func(t *testing.T) {
		cert := newSelfSigned(t, "127.0.0.1", time.Now().Add(24*time.Hour))

		// Sub-case A: origin explicitly lists only http/1.1 in ALPN (rejects h2 at handshake).
		rawLn1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		defer rawLn1.Close()
		tlsLn1 := tls.NewListener(rawLn1, &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"http/1.1"},
		})
		go func() {
			for {
				conn, err := tlsLn1.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_ = c.(*tls.Conn).Handshake()
					_, _ = io.Copy(io.Discard, c)
				}(conn)
			}
		}()
		host1, port1 := splitHostPortInt(t, rawLn1.Addr().String())

		// Sub-case B: origin accepts TLS without negotiating ALPN (NegotiatedProtocol == "").
		rawLn2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		defer rawLn2.Close()
		tlsLn2 := tls.NewListener(rawLn2, &tls.Config{
			Certificates: []tls.Certificate{cert},
		})
		go func() {
			for {
				conn, err := tlsLn2.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_ = c.(*tls.Conn).Handshake()
					_, _ = io.Copy(io.Discard, c)
				}(conn)
			}
		}()
		host2, port2 := splitHostPortInt(t, rawLn2.Addr().String())

		h := startLaunchHarness(t, WithTLS())
		if _, err = h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host1, Port: port1, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		}); err == nil || errors.Is(err, domain.ErrInvalidLaunchConnection) {
			t.Fatalf("expected ALPN refusal against http/1.1-only TLS origin, got %v", err)
		}
		if _, err = h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host2, Port: port2, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		}); !errors.Is(err, errOriginNotH2) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", errOriginNotH2, err)
		}
		if got := h.proxy.LaunchConnections(); len(got) != 0 {
			t.Fatalf("expected no open launch connections after refused h2 open, got %+v", got)
		}
	})
}

func TestProxy_LaunchConnection_H2_PlainH2C(t *testing.T) {
	t.Parallel()

	t.Run("should establish prior-knowledge h2c on open and reuse streams 1 and 3", func(t *testing.T) {
		origin := newH2CTestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		h := startLaunchHarness(t)
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: false},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection(h2c): %v", err)
		}
		if lc.Protocol != domain.LaunchConnectionProtocolH2 || lc.Target.TLS {
			t.Fatalf("unexpected h2c connection: %+v", lc)
		}

		// Prior-knowledge preface and SETTINGS must already be established on open!
		upstream := origin.accept(t)

		// Sequential launch 1 on stream 1.
		done1 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /h2c-1 HTTP/2\r\n:authority: spoofed-h2c.internal\r\nhost: host-h2c.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("launch 1 error: %v", launchErr)
			}
			done1 <- launch
		}()
		id1 := upstream.nthStream(t, 0)
		if id1 != 1 {
			t.Fatalf("stream 1 ID\nwanted:\n1\ngot:\n%d", id1)
		}
		req1 := upstream.stream(t, id1)
		if gotScheme, _ := req1.headers[0].get(":scheme"); gotScheme != "http" {
			t.Fatalf(":scheme\nwanted:\nhttp\ngot:\n%q", gotScheme)
		}
		if gotAuth, _ := req1.headers[0].get(":authority"); gotAuth != "spoofed-h2c.internal" {
			t.Fatalf(":authority\nwanted:\nspoofed-h2c.internal\ngot:\n%q", gotAuth)
		}
		if gotHost, _ := req1.headers[0].get("host"); gotHost != "host-h2c.internal" {
			t.Fatalf("host\nwanted:\nhost-h2c.internal\ngot:\n%q", gotHost)
		}
		upstream.headers(id1, false, ":status", "200")
		upstream.data(id1, true, "one")
		if l1 := waitLaunch(t, done1); l1.Status != domain.LaunchCompleted {
			t.Fatalf("launch 1\nwanted:\ncompleted\ngot:\n%+v", l1)
		}

		// Sequential launch 2 on stream 3 of the same h2c socket.
		done2 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /h2c-2 HTTP/2\r\n:authority: other-h2c.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("launch 2 error: %v", launchErr)
			}
			done2 <- launch
		}()
		id2 := upstream.nthStream(t, 1)
		if id2 != 3 {
			t.Fatalf("stream 2 ID\nwanted:\n3\ngot:\n%d", id2)
		}
		_ = upstream.stream(t, id2)
		upstream.headers(id2, false, ":status", "200")
		upstream.data(id2, true, "two")
		if l2 := waitLaunch(t, done2); l2.Status != domain.LaunchCompleted {
			t.Fatalf("launch 2\nwanted:\ncompleted\ngot:\n%+v", l2)
		}

		select {
		case extra := <-origin.conns:
			extra.conn.Close()
			t.Fatal("expected only 1 h2c origin connection")
		default:
		}
	})

	t.Run("should fail to open plain h2 connection when origin speaks HTTP/1.1 instead of HTTP/2", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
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
					// Answer immediately with HTTP/1.1 bytes instead of an HTTP/2 SETTINGS frame.
					_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
				}(conn)
			}
		}()
		host, port := splitHostPortInt(t, ln.Addr().String())

		h := startLaunchHarness(t)
		_, err = h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: false},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err == nil || errors.Is(err, domain.ErrInvalidLaunchConnection) {
			t.Fatalf("expected OpenLaunchConnection(h2c) to fail on HTTP/2 SETTINGS read, got %v", err)
		}
	})
}

func TestProxy_LaunchConnection_H2_StreamedPairsBusyMismatchAndPinning(t *testing.T) {
	t.Parallel()

	t.Run("should carry a streamed gRPC pair and subsequent HTTP/2 launch on the same h2 launch connection", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)
		h := startLaunchHarness(t, WithTLS())

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		upstream := origin.accept(t)

		reqPayload := "\x0a\x05hello"
		resPayload := "\x0a\x05world"
		rawGRPC := "POST /test.Echo/Say HTTP/2\r\n:authority: grpc.internal\r\ncontent-type: application/grpc\r\nte: trailers\r\n\r\n" + grpcEnvelope(0, reqPayload)
		done1 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte(rawGRPC),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("gRPC launch error: %v", launchErr)
			}
			done1 <- launch
		}()

		id1 := upstream.nthStream(t, 0)
		if id1 != 1 {
			t.Fatalf("gRPC stream ID\nwanted:\n1\ngot:\n%d", id1)
		}
		req1 := upstream.stream(t, id1)
		if string(req1.data) != grpcEnvelope(0, reqPayload) {
			t.Fatalf("gRPC request body\nwanted:\n%q\ngot:\n%q", grpcEnvelope(0, reqPayload), req1.data)
		}
		upstream.headers(id1, false, ":status", "200", "content-type", "application/grpc")
		upstream.data(id1, false, grpcEnvelope(0, resPayload))
		upstream.headers(id1, true, "grpc-status", "0")

		l1 := waitLaunch(t, done1)
		if l1.Status != domain.LaunchCompleted {
			t.Fatalf("gRPC launch\nwanted:\ncompleted\ngot:\n%+v", l1)
		}

		// Verify streamed messages and connection_id metadata were persisted.
		messages := storedMessages(t, h.proxy, l1.ID)
		if len(messages) != 2 || messages[0].Direction != "request" || string(messages[0].Payload) != reqPayload || messages[1].Direction != "response" || string(messages[1].Payload) != resPayload {
			t.Fatalf("unexpected stored stream messages: %+v", messages)
		}
		meta, err := h.proxy.TrafficRepo.GetMetadata(l1.ID)
		if err != nil {
			t.Fatalf("GetMetadata: %v", err)
		}
		if meta["connection_id"] != lc.ID.String() {
			t.Fatalf("gRPC pair metadata.connection_id\nwanted:\n%s\ngot:\n%v", lc.ID, meta["connection_id"])
		}

		// Follow up with a regular HTTP/2 launch on stream 3 of the same connection.
		done2 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /after-grpc HTTP/2\r\n:authority: grpc.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("follow-up launch error: %v", launchErr)
			}
			done2 <- launch
		}()
		id2 := upstream.nthStream(t, 1)
		if id2 != 3 {
			t.Fatalf("follow-up stream ID\nwanted:\n3\ngot:\n%d", id2)
		}
		_ = upstream.stream(t, id2)
		upstream.headers(id2, true, ":status", "200")
		if l2 := waitLaunch(t, done2); l2.Status != domain.LaunchCompleted {
			t.Fatalf("follow-up launch\nwanted:\ncompleted\ngot:\n%+v", l2)
		}
	})

	t.Run("should enforce busy, closed, and protocol mismatch refusals on h2 and default launch connections", func(t *testing.T) {
		h2Origin := newH2TestOrigin(t)
		h2Host, h2Port := splitHostPortInt(t, h2Origin.addr)
		rawOrigin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
			_, _ = io.Copy(io.Discard, conn)
		})

		h := startLaunchHarness(t, WithTLS())
		h2Conn, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: h2Host, Port: h2Port, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection(h2): %v", err)
		}
		upstream := h2Origin.accept(t)

		defaultConn, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: rawOrigin.host, Port: rawOrigin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection(default): %v", err)
		}

		// Protocol mismatches:
		// 1. Raw launch on h2 connection -> ErrLaunchConnectionProtocolMismatch.
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &h2Conn.ID,
		}); !errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch) {
			t.Fatalf("raw on h2:\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionProtocolMismatch, err)
		}
		// 2. Normal HTTP/1.1 launch on h2 connection -> ErrLaunchConnectionProtocolMismatch.
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &h2Conn.ID,
		}); !errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch) {
			t.Fatalf("HTTP/1.1 on h2:\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionProtocolMismatch, err)
		}
		// 3. Normal HTTP/2 launch on default connection -> ErrLaunchConnectionProtocolMismatch.
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET / HTTP/2\r\n:authority: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &defaultConn.ID,
		}); !errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch) {
			t.Fatalf("HTTP/2 on default:\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionProtocolMismatch, err)
		}

		// Single launch in flight: concurrent HTTP/2 launch -> ErrLaunchConnectionBusy.
		done1 := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /hold HTTP/2\r\n:authority: x\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &h2Conn.ID,
			})
			if launchErr != nil {
				t.Errorf("launch 1 error: %v", launchErr)
			}
			done1 <- launch
		}()
		id1 := upstream.nthStream(t, 0)
		_ = upstream.stream(t, id1)

		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /concurrent HTTP/2\r\n:authority: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &h2Conn.ID,
		}); !errors.Is(err, domain.ErrLaunchConnectionBusy) {
			t.Fatalf("concurrent on h2:\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionBusy, err)
		}

		upstream.headers(id1, true, ":status", "200")
		if l1 := waitLaunch(t, done1); l1.Status != domain.LaunchCompleted {
			t.Fatalf("launch 1\nwanted:\ncompleted\ngot:\n%+v", l1)
		}

		// Close h2 connection, then attempt launch -> ErrLaunchConnectionClosed.
		if _, err := h.proxy.CloseLaunchConnection(h2Conn.ID); err != nil {
			t.Fatalf("CloseLaunchConnection: %v", err)
		}
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /after-close HTTP/2\r\n:authority: x\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &h2Conn.ID,
		}); !errors.Is(err, domain.ErrLaunchConnectionClosed) {
			t.Fatalf("after close:\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionClosed, err)
		}
	})

	t.Run("should run Lua extensions and Checkpoint edits on pinned h2 connection and fail closed on redirect attempts", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)
		otherOrigin := newH2TestOrigin(t)

		luaExt := &domain.Extension{
			ID:      uuid.New(),
			Name:    "h2-conn-ext",
			Enabled: true,
			LuaContent: `
function processRequest(req)
	req:headers():set("x-lua", "applied")
	if req:path() == "/lua-redirect-host" then
		req:url():set_host("` + otherOrigin.addr + `")
	end
	if req:path() == "/lua-redirect-scheme" then
		req:url():set_scheme("http")
	end
end
`,
		}
		h := startLaunchHarness(t, WithTLS(), WithExtension(luaExt))

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		upstream := origin.accept(t)

		// 1. Lua redirect of URL host fails closed with upstream_error + 502, never dials otherOrigin.
		lRedirectHost, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /lua-redirect-host HTTP/2\r\n:authority: pinned.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &lc.ID,
		})
		if err != nil || lRedirectHost.Status != domain.LaunchFailed || lRedirectHost.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("Lua host redirect\nwanted:\nfailed/upstream_error\ngot:\n%+v err=%v", lRedirectHost, err)
		}
		if row, err := h.repository.GetRequestResponseRow(lRedirectHost.ID); err != nil || row.Response.StatusCode != 502 {
			t.Fatalf("Lua host redirect stored response\nwanted:\n502\ngot:\n%+v err=%v", row, err)
		}

		// 2. Lua redirect of URL scheme fails closed with upstream_error + 502.
		lRedirectScheme, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /lua-redirect-scheme HTTP/2\r\n:authority: pinned.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &lc.ID,
		})
		if err != nil || lRedirectScheme.Status != domain.LaunchFailed || lRedirectScheme.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("Lua scheme redirect\nwanted:\nfailed/upstream_error\ngot:\n%+v err=%v", lRedirectScheme, err)
		}

		// 3. Checkpoint edit attempting absolute-URI redirect off the pinned connection fails closed.
		h.proxy.SetIntercept(true)
		doneCPRedirect := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /cp-redirect HTTP/2\r\n:authority: pinned.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("CP redirect launch error: %v", launchErr)
			}
			doneCPRedirect <- launch
		}()
		heldReq := waitForCheckpoint(t, h.proxy, 1)[0]
		editedRedirect := []byte("GET https://" + otherOrigin.addr + "/evil HTTP/2\r\n:scheme: https\r\n:authority: pinned.internal\r\n\r\n")
		if err := h.proxy.ForwardCheckpoint(heldReq.ID, CheckpointForward{Raw: &editedRedirect}); err != nil {
			t.Fatalf("ForwardCheckpoint redirect: %v", err)
		}
		lCPRedirect := waitLaunch(t, doneCPRedirect)
		if lCPRedirect.Status != domain.LaunchFailed || lCPRedirect.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("Checkpoint redirect\nwanted:\nfailed/upstream_error\ngot:\n%+v", lCPRedirect)
		}

		// Confirm otherOrigin was never contacted!
		select {
		case bad := <-otherOrigin.conns:
			bad.conn.Close()
			t.Fatal("redirected origin should never have been dialed")
		default:
		}

		// 4. Connection is STILL open and usable for a Checkpoint edit that stays on the pinned connection!
		doneCPKeep := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /cp-edit HTTP/2\r\n:authority: pinned.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("CP keep launch error: %v", launchErr)
			}
			doneCPKeep <- launch
		}()
		heldEdit := waitForCheckpoint(t, h.proxy, 1)[0]
		editedSame := []byte("GET /cp-edited HTTP/2\r\n:scheme: https\r\n:authority: edited-auth.internal\r\nx-lua: applied\r\nx-cp: yes\r\n\r\n")
		if err := h.proxy.ForwardCheckpoint(heldEdit.ID, CheckpointForward{Raw: &editedSame}); err != nil {
			t.Fatalf("ForwardCheckpoint edit: %v", err)
		}
		h.proxy.SetIntercept(false)

		id1 := upstream.nthStream(t, 0)
		if id1 != 1 {
			t.Fatalf("first stream reaching origin after failed redirects should be 1, got %d", id1)
		}
		req1 := upstream.stream(t, id1)
		if gotPath, _ := req1.headers[0].get(":path"); gotPath != "/cp-edited" {
			t.Fatalf(":path\nwanted:\n/cp-edited\ngot:\n%q", gotPath)
		}
		if gotAuth, _ := req1.headers[0].get(":authority"); gotAuth != "edited-auth.internal" {
			t.Fatalf(":authority\nwanted:\nedited-auth.internal\ngot:\n%q", gotAuth)
		}
		if gotCP, _ := req1.headers[0].get("x-cp"); gotCP != "yes" {
			t.Fatalf("x-cp\nwanted:\nyes\ngot:\n%q", gotCP)
		}
		upstream.headers(id1, true, ":status", "200")
		if lKeep := waitLaunch(t, doneCPKeep); lKeep.Status != domain.LaunchCompleted {
			t.Fatalf("CP keep launch\nwanted:\ncompleted\ngot:\n%+v", lKeep)
		}
	})
}

func TestProxy_LaunchConnection_H2_LifecycleAndClosures(t *testing.T) {
	t.Parallel()

	t.Run("should transition to closed (origin_closed) immediately when origin sends GOAWAY while idle", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithTLS(), WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		upstream := origin.accept(t)

		// Send GOAWAY while the h2 launch connection is idle.
		if err := upstream.write(func(f *http2.Framer) error {
			return f.WriteGoAway(0, http2.ErrCodeNo, []byte("bye"))
		}); err != nil {
			t.Fatalf("WriteGoAway: %v", err)
		}

		select {
		case ev := <-closedCh:
			if ev.ID != lc.ID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonOriginClosed || ev.ClosedAt == nil {
				t.Fatalf("\nwanted:\norigin_closed for %s\ngot:\n%+v", lc.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for launch.connection.closed after idle GOAWAY")
		}

		got, err := h.proxy.GetLaunchConnection(lc.ID)
		if err != nil || got.State != domain.LaunchConnectionClosed || got.Reason != domain.LaunchConnectionReasonOriginClosed {
			t.Fatalf("GetLaunchConnection after GOAWAY: %+v err=%v", got, err)
		}
	})

	t.Run("should transition to closed (origin_closed) immediately when origin closes socket while idle", func(t *testing.T) {
		origin := newH2CTestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: false},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		upstream := origin.accept(t)
		_ = upstream.conn.Close()

		select {
		case ev := <-closedCh:
			if ev.ID != lc.ID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonOriginClosed {
				t.Fatalf("\nwanted:\norigin_closed for %s\ngot:\n%+v", lc.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for launch.connection.closed after idle origin close")
		}
	})

	t.Run("should reset the origin stream and close the h2 launch connection with reason cancelled when an in-flight launch is cancelled", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithTLS(), WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		upstream := origin.accept(t)

		launchID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          []byte("GET /slow HTTP/2\r\n:authority: slow.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeNormal,
			ConnectionID: &lc.ID,
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions: %v", err)
		}

		// Wait until the origin has received the stream's request headers.
		id1 := upstream.nthStream(t, 0)
		_ = upstream.stream(t, id1)

		// Cancel the in-flight launch.
		if _, err := h.proxy.CancelLaunch(launchID); err != nil {
			t.Fatalf("CancelLaunch: %v", err)
		}

		// Verify the origin stream was reset with CANCEL.
		upstream.await(t, "RST_STREAM CANCEL", func(p *h2TestPeer) bool {
			s := p.streams[id1]
			return s != nil && s.reset != ""
		})
		resetStream := upstream.stream(t, id1)
		if resetStream.reset != http2.ErrCodeCancel.String() {
			t.Fatalf("origin stream reset\nwanted:\n%s\ngot:\n%q", http2.ErrCodeCancel, resetStream.reset)
		}

		// Verify the launch connection closed with reason "cancelled".
		select {
		case ev := <-closedCh:
			if ev.ID != lc.ID || ev.State != domain.LaunchConnectionClosed || ev.Reason != domain.LaunchConnectionReasonCancelled {
				t.Fatalf("\nwanted:\ncancelled for %s\ngot:\n%+v", lc.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for launch.connection.closed (cancelled)")
		}

		// Verify the launch itself finished as cancelled.
		select {
		case fin := <-h.finished:
			if fin.ID != launchID || fin.Status != domain.LaunchCancelled {
				t.Fatalf("finished launch\nwanted:\ncancelled\ngot:\n%+v", fin)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for finished launch")
		}
	})

	t.Run("should close idle h2 connection immediately on route swap and retire busy h2 connection after completion", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithTLS(), WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))

		idleConn, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Name:     "h2-idle",
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection idle: %v", err)
		}
		_ = origin.accept(t)

		busyConn, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Name:     "h2-busy",
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection busy: %v", err)
		}
		busyUpstream := origin.accept(t)

		doneBusy := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /in-flight HTTP/2\r\n:authority: x\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &busyConn.ID,
			})
			if launchErr != nil {
				t.Errorf("busy launch error: %v", launchErr)
			}
			doneBusy <- launch
		}()
		id1 := busyUpstream.nthStream(t, 0)
		_ = busyUpstream.stream(t, id1)

		// Swap route.
		h.proxy.setRoute(&Route{Name: "new-route", Scheme: UpstreamProxyHTTP, Host: "127.0.0.1", Port: 9})

		// Idle h2 connection closes immediately with route_swapped.
		select {
		case ev := <-closedCh:
			if ev.ID != idleConn.ID || ev.Reason != domain.LaunchConnectionReasonRouteSwapped {
				t.Fatalf("\nwanted:\nidle %s route_swapped\ngot:\n%+v", idleConn.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for idle h2 connection route_swapped close")
		}

		// Busy h2 connection remains open until in-flight launch finishes.
		if state, err := h.proxy.GetLaunchConnection(busyConn.ID); err != nil || state.State != domain.LaunchConnectionOpen {
			t.Fatalf("busy h2 connection should stay open while in flight, got %+v err=%v", state, err)
		}

		busyUpstream.headers(id1, true, ":status", "200")
		if l := waitLaunch(t, doneBusy); l.Status != domain.LaunchCompleted {
			t.Fatalf("in-flight launch\nwanted:\ncompleted\ngot:\n%+v", l)
		}

		select {
		case ev := <-closedCh:
			if ev.ID != busyConn.ID || ev.Reason != domain.LaunchConnectionReasonRouteSwapped {
				t.Fatalf("\nwanted:\nbusy %s route_swapped\ngot:\n%+v", busyConn.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for busy h2 connection route_swapped close")
		}
	})

	t.Run("should close open h2 connections with reason interrupted on CloseLaunchConnections and preserve :authority on waypoint-routed h2 connections", func(t *testing.T) {
		origin := newH2TestOrigin(t)

		closedCh := make(chan domain.LaunchConnection, 4)
		h := startLaunchHarness(t, WithTLS(), WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) {
			closedCh <- lc
		}))
		h.proxy.Waypoints["aliased.example:443"] = origin.addr

		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: "aliased.example", Port: 443, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection via waypoint: %v", err)
		}
		upstream := origin.accept(t)

		done := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte("GET /wp HTTP/2\r\n:authority: custom-tenant.internal\r\n\r\n"),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("waypoint launch error: %v", launchErr)
			}
			done <- launch
		}()
		id1 := upstream.nthStream(t, 0)
		req1 := upstream.stream(t, id1)
		if gotAuth, _ := req1.headers[0].get(":authority"); gotAuth != "custom-tenant.internal" {
			t.Fatalf("waypoint h2 :authority\nwanted:\ncustom-tenant.internal\ngot:\n%q", gotAuth)
		}
		upstream.headers(id1, true, ":status", "200")
		l := waitLaunch(t, done)
		if l.Status != domain.LaunchCompleted {
			t.Fatalf("waypoint launch\nwanted:\ncompleted\ngot:\n%+v", l)
		}
		row, err := h.repository.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Metadata["original_host"] != "aliased.example:443" || row.Metadata["override_host"] != origin.addr || row.Metadata["connection_id"] != lc.ID.String() {
			t.Fatalf("unexpected waypoint metadata: %+v", row.Metadata)
		}

		// Interrupted shutdown closes open h2 connection with reason interrupted.
		h.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
		select {
		case ev := <-closedCh:
			if ev.ID != lc.ID || ev.Reason != domain.LaunchConnectionReasonInterrupted {
				t.Fatalf("\nwanted:\ninterrupted for %s\ngot:\n%+v", lc.ID, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for interrupted close event")
		}
	})

	t.Run("should preserve user Proxy-Authorization, claim launch, and record origin TLS metadata on pinned HTTP/2 launch connection", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, port := splitHostPortInt(t, origin.addr)

		h := startLaunchHarness(t, WithTLS())
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target:   domain.LaunchTarget{Host: host, Port: port, TLS: true},
			Protocol: domain.LaunchConnectionProtocolH2,
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		upstream := origin.accept(t)

		raw := "GET /h2-auth HTTP/2\r\n:authority: auth.internal\r\nproxy-authorization: Basic dXNlcjpwYXNz\r\nx-marasi-metadata: {\"connection_id\":\"spoofed\"}\r\n\r\n"
		done := make(chan domain.Launch, 1)
		go func() {
			l, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:          []byte(raw),
				LaunchpadID:  h.launchpadID,
				Mode:         domain.LaunchModeNormal,
				ConnectionID: &lc.ID,
			})
			if launchErr != nil {
				t.Errorf("LaunchSyncWithOptions: %v", launchErr)
			}
			done <- l
		}()

		id1 := upstream.nthStream(t, 0)
		req1 := upstream.stream(t, id1)
		if gotAuth, _ := req1.headers[0].get("proxy-authorization"); gotAuth != "Basic dXNlcjpwYXNz" {
			t.Fatalf("origin h2 proxy-authorization\nwanted:\nBasic dXNlcjpwYXNz\ngot:\n%q", gotAuth)
		}
		upstream.headers(id1, true, ":status", "200")

		l := waitLaunch(t, done)
		if l.Status != domain.LaunchCompleted {
			t.Fatalf("\nwanted:\ncompleted\ngot:\n%+v", l)
		}
		row, err := h.repository.GetRequestResponseRow(l.ID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Metadata["connection_id"] != lc.ID.String() {
			t.Fatalf("metadata.connection_id\nwanted:\n%s\ngot:\n%#v", lc.ID.String(), row.Metadata["connection_id"])
		}
		if row.Metadata["launchpad_id"] != h.launchpadID.String() {
			t.Fatalf("metadata.launchpad_id\nwanted:\n%s\ngot:\n%#v", h.launchpadID.String(), row.Metadata["launchpad_id"])
		}
		if certErr, _ := row.Metadata[originCertificateErrorMetadataKey].(string); certErr == "" {
			t.Fatalf("expected %s recorded on self-signed pinned HTTP/2 launch, got %#v", originCertificateErrorMetadataKey, row.Metadata)
		}
	})
}
