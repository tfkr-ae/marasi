package marasi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
)

type tlsWireOrigin struct {
	addr     string
	host     string
	port     int
	requests chan string
	snis     chan string
}

func newTLSWireOrigin(t *testing.T, cert tls.Certificate) *tlsWireOrigin {
	t.Helper()
	snis := make(chan string, 8)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			snis <- hello.ServerName
			return &cert, nil
		},
	})
	if err != nil {
		t.Fatalf("listening TLS wire origin: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("splitting origin addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parsing origin port: %v", err)
	}
	origin := &tlsWireOrigin{
		addr:     ln.Addr().String(),
		host:     host,
		port:     port,
		requests: make(chan string, 8),
		snis:     snis,
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go origin.serve(conn)
		}
	}()
	return origin
}

func (o *tlsWireOrigin) serve(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	for {
		head, err := h1.ReadRequestHead(br)
		if err != nil {
			return
		}
		framing, err := h1.RequestFraming(head)
		if err != nil {
			return
		}
		body, err := h1.ReadBody(br, framing)
		if err != nil {
			return
		}
		var got bytes.Buffer
		head.WriteTo(&got)
		body.WriteTo(&got)
		o.requests <- got.String()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
			return
		}
	}
}

func (o *tlsWireOrigin) received(t *testing.T) (string, string) {
	t.Helper()
	select {
	case req := <-o.requests:
		select {
		case sni := <-o.snis:
			return req, sni
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for origin SNI")
			return "", ""
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for origin request")
		return "", ""
	}
}

func TestProxy_LaunchWithTarget_HTTPS_H1(t *testing.T) {
	t.Parallel()

	t.Run("should connect to explicit target with SNI, preserve typed Host, run modifiers, and record target metadata", func(t *testing.T) {
		origin := newTLSWireOrigin(t, newSelfSigned(t, "front.example", time.Now().Add(24*time.Hour)))
		h := startLaunchHarness(t, WithTLS())
		h.proxy.AddRequestPairModifier(func(_ *Proxy, pair *Pair) error {
			pair.Request.Header.Set("X-Pipeline", "ran")
			return nil
		})

		raw := "GET /secret HTTP/1.1\r\nHost: spoofed.internal\r\nX-Test: 1\r\n\r\n"
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte(raw),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeNormal,
			Target: &domain.LaunchTarget{
				Host: origin.host,
				Port: origin.port,
				TLS:  true,
				SNI:  "front.example",
			},
		})
		if err != nil {
			t.Fatalf("LaunchSyncWithOptions() returned unexpected error: %v", err)
		}
		if launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch status\nwanted:\ncompleted\ngot:\n%+v", launch)
		}

		gotReq, gotSNI := origin.received(t)
		if gotSNI != "front.example" {
			t.Fatalf("origin SNI\nwanted:\nfront.example\ngot:\n%q", gotSNI)
		}
		wantReq := "GET /secret HTTP/1.1\r\nHost: spoofed.internal\r\nX-Test: 1\r\nX-Pipeline: ran\r\n\r\n"
		if gotReq != wantReq {
			t.Fatalf("origin request\nwanted:\n%q\ngot:\n%q", wantReq, gotReq)
		}

		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		wantTarget := map[string]any{
			"host": origin.host,
			"port": float64(origin.port),
			"tls":  true,
			"sni":  "front.example",
		}
		if !reflect.DeepEqual(stored.Metadata["target"], wantTarget) {
			t.Fatalf("metadata.target\nwanted:\n%#v\ngot:\n%#v", wantTarget, stored.Metadata["target"])
		}
		if certErr, _ := stored.Metadata["origin_certificate_error"].(string); strings.Contains(certErr, "not ") {
			t.Fatalf("origin_certificate_error should verify against front.example, got: %q", certErr)
		}
	})

	t.Run("should reject invalid launch target before creating a launch", func(t *testing.T) {
		h := startLaunchHarness(t, WithTLS())
		_, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:         []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Target:      &domain.LaunchTarget{Host: "", Port: 443, TLS: true},
		})
		if !errors.Is(err, domain.ErrInvalidLaunchTarget) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrInvalidLaunchTarget, err)
		}
		if got := h.proxy.Launches(); len(got) != 0 {
			t.Fatalf("expected no pending launches, got %v", got)
		}
	})

	t.Run("should preserve typed Host on HTTPS target when explicit SNI is omitted", func(t *testing.T) {
		origin := newTLSWireOrigin(t, newSelfSigned(t, "127.0.0.1", time.Now().Add(24*time.Hour)))
		h := startLaunchHarness(t, WithTLS())

		raw := "GET /nosni HTTP/1.1\r\nHost: virtual.internal\r\n\r\n"
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte(raw),
			LaunchpadID: h.launchpadID,
			Target: &domain.LaunchTarget{
				Host: origin.host,
				Port: origin.port,
				TLS:  true,
			},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}

		gotReq, gotSNI := origin.received(t)
		if gotSNI != "" {
			t.Fatalf("origin SNI for IP target without override\nwanted:\n\"\"\ngot:\n%q", gotSNI)
		}
		if wantReq := "GET /nosni HTTP/1.1\r\nHost: virtual.internal\r\n\r\n"; gotReq != wantReq {
			t.Fatalf("origin request\nwanted:\n%q\ngot:\n%q", wantReq, gotReq)
		}
	})
}

func TestProxy_LaunchWithTarget_PlainHTTP_H1(t *testing.T) {
	t.Parallel()

	t.Run("should tunnel plain HTTP via CONNECT so typed Host reaches origin unchanged", func(t *testing.T) {
		origin := newWireOrigin(t)
		host, portStr, err := net.SplitHostPort(origin.addr)
		if err != nil {
			t.Fatalf("splitting origin addr: %v", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("parsing origin port: %v", err)
		}
		h := startLaunchHarness(t)
		h.proxy.AddRequestPairModifier(func(_ *Proxy, pair *Pair) error {
			pair.Request.Header.Set("X-Pipeline", "plain")
			return nil
		})

		raw := "POST /vhost HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 99\r\n\r\nhello"
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte(raw),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeNormal,
			Target: &domain.LaunchTarget{
				Host: host,
				Port: port,
				TLS:  false,
			},
		})
		if err != nil {
			t.Fatalf("LaunchSyncWithOptions() returned unexpected error: %v", err)
		}
		if launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch status\nwanted:\ncompleted\ngot:\n%+v", launch)
		}

		gotReq := origin.received(t)
		wantReq := "POST /vhost HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 5\r\nX-Pipeline: plain\r\n\r\nhello"
		if gotReq != wantReq {
			t.Fatalf("origin request\nwanted:\n%q\ngot:\n%q", wantReq, gotReq)
		}

		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		wantTarget := map[string]any{
			"host": host,
			"port": float64(port),
			"tls":  false,
		}
		if !reflect.DeepEqual(stored.Metadata["target"], wantTarget) {
			t.Fatalf("metadata.target\nwanted:\n%#v\ngot:\n%#v", wantTarget, stored.Metadata["target"])
		}
	})
}

func TestProxy_LaunchWithTarget_H2(t *testing.T) {
	t.Parallel()

	t.Run("should connect HTTPS HTTP/2 launch to explicit target with SNI and preserve :authority and host", func(t *testing.T) {
		origin := newH2TestOrigin(t)
		host, portStr, err := net.SplitHostPort(origin.addr)
		if err != nil {
			t.Fatalf("splitting origin addr: %v", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("parsing origin port: %v", err)
		}
		h := startLaunchHarness(t, WithTLS())

		raw := "POST /h2?k=v HTTP/2\r\n:scheme: https\r\n:authority: spoofed-authority.internal\r\nhost: spoofed-host.internal\r\nx-test: 1\r\n\r\npayload"
		done := make(chan domain.Launch, 1)
		go func() {
			launch, launchErr := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:         []byte(raw),
				LaunchpadID: h.launchpadID,
				Mode:        domain.LaunchModeNormal,
				Target: &domain.LaunchTarget{
					Host: host,
					Port: port,
					TLS:  true,
					SNI:  "front-h2.example",
				},
			})
			if launchErr != nil {
				t.Errorf("LaunchSyncWithOptions() returned unexpected error: %v", launchErr)
			}
			done <- launch
		}()

		upstream := origin.accept(t)
		tlsConn, ok := upstream.conn.(*tls.Conn)
		if !ok {
			t.Fatalf("expected TLS origin connection, got %T", upstream.conn)
		}
		if gotSNI := tlsConn.ConnectionState().ServerName; gotSNI != "front-h2.example" {
			t.Fatalf("origin observed SNI\nwanted:\nfront-h2.example\ngot:\n%q", gotSNI)
		}
		id := upstream.nthStream(t, 0)
		req := upstream.stream(t, id)
		upstream.headers(id, false, ":status", "200", "content-type", "text/plain")
		upstream.data(id, true, "ok")

		wantFields := h2Fields{
			{":method", "POST", false},
			{":path", "/h2?k=v", false},
			{":scheme", "https", false},
			{":authority", "spoofed-authority.internal", false},
			{"host", "spoofed-host.internal", false},
			{"x-test", "1", false},
		}
		if len(req.headers) != 1 || !equalFields(req.headers[0], wantFields) || string(req.data) != "payload" {
			t.Fatalf("origin request\nwanted:\n%v %q\ngot:\n%v %q", wantFields, "payload", req.headers, req.data)
		}

		launch := waitLaunch(t, done)
		if launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v", launch)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		wantTarget := map[string]any{
			"host": host,
			"port": float64(port),
			"tls":  true,
			"sni":  "front-h2.example",
		}
		if !reflect.DeepEqual(stored.Metadata["target"], wantTarget) {
			t.Fatalf("metadata.target\nwanted:\n%#v\ngot:\n%#v", wantTarget, stored.Metadata["target"])
		}
	})

	t.Run("should connect plain h2c launch to explicit target and preserve :authority and host", func(t *testing.T) {
		originAddr := newH2COrigin(t)
		host, portStr, err := net.SplitHostPort(originAddr)
		if err != nil {
			t.Fatalf("splitting origin addr: %v", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("parsing origin port: %v", err)
		}
		h := startLaunchHarness(t)

		raw := "GET /h2c HTTP/2\r\n:authority: spoofed-h2c.internal\r\nhost: spoofed-host.internal\r\nx-test: Two\r\n\r\n"
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte(raw),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeNormal,
			Target: &domain.LaunchTarget{
				Host: host,
				Port: port,
				TLS:  false,
			},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if want := "HTTP/2.0 GET /h2c x-test=Two body="; !strings.HasSuffix(string(stored.Response.Raw), want) {
			t.Fatalf("stored response\nwanted suffix:\n%q\ngot:\n%q", want, stored.Response.Raw)
		}
		if !strings.Contains(string(stored.Request.Raw), ":authority: spoofed-h2c.internal\r\n") || !strings.Contains(string(stored.Request.Raw), "host: spoofed-host.internal\r\n") {
			t.Fatalf("stored request should preserve :authority and host, got:\n%q", string(stored.Request.Raw))
		}
		wantTarget := map[string]any{
			"host": host,
			"port": float64(port),
			"tls":  false,
		}
		if !reflect.DeepEqual(stored.Metadata["target"], wantTarget) {
			t.Fatalf("metadata.target\nwanted:\n%#v\ngot:\n%#v", wantTarget, stored.Metadata["target"])
		}
	})
}
