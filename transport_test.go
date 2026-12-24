package marasi

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newDirectDialer builds the origin dialer as Serve does, on a route that is
// always direct.
func newDirectDialer(dial func(context.Context, string, string) (net.Conn, error)) *originDialer {
	direct := DirectRoute()
	always := func() *Route { return direct }
	return newOriginDialer(always, always, dial)
}

func TestH1Engine_OriginTLS(t *testing.T) {
	t.Parallel()

	t.Run("should speak HTTP/1.1 to a TLS origin that also offers h2", func(t *testing.T) {
		protos := make(chan string, 1)
		origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			protos <- r.Proto
			io.WriteString(w, "marasi tls")
		}))
		origin.EnableHTTP2 = true
		origin.StartTLS()
		t.Cleanup(origin.Close)
		authority := strings.TrimPrefix(origin.URL, "https://")
		addr, _, ca := serveH1EngineMITMProxy(t)
		conn, br := dialProxy(t, addr)
		openTunnel(t, conn, br, authority)
		tlsConn, tlsReader := clientTLS(t, conn, br, ca, "127.0.0.1")

		fmt.Fprintf(tlsConn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", authority)
		res, err := http.ReadResponse(tlsReader, nil)
		if err != nil {
			t.Fatalf("reading the response: %v", err)
		}
		body, _ := io.ReadAll(res.Body)
		proto := <-protos

		if res.StatusCode != http.StatusOK || string(body) != "marasi tls" || proto != "HTTP/1.1" {
			t.Fatalf("\nwanted:\n200 %q over HTTP/1.1\ngot:\n%d %q over %q", "marasi tls", res.StatusCode, body, proto)
		}
	})

	t.Run("should answer a TLS origin on a closed port with a 502 naming the refusal", func(t *testing.T) {
		authority := closedAddress(t)
		addr, _, ca := serveH1EngineMITMProxy(t)
		conn, br := dialProxy(t, addr)
		openTunnel(t, conn, br, authority)
		tlsConn, tlsReader := clientTLS(t, conn, br, ca, "127.0.0.1")

		fmt.Fprintf(tlsConn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", authority)
		res, err := http.ReadResponse(tlsReader, nil)
		if err != nil {
			t.Fatalf("reading the response: %v", err)
		}
		body, _ := io.ReadAll(res.Body)

		if res.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "connection refused") {
			t.Fatalf("\nwanted:\n502 naming %q\ngot:\n%d %q", "connection refused", res.StatusCode, body)
		}
	})
}

func TestOriginDialer_ExplicitSNI(t *testing.T) {
	t.Parallel()

	startSNIListener := func(t *testing.T, cert tls.Certificate) (string, <-chan string) {
		t.Helper()
		seenSNI := make(chan string, 4)
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				seenSNI <- hello.ServerName
				return &cert, nil
			},
		})
		if err != nil {
			t.Fatalf("listening TLS: %v", err)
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
					if tc, ok := c.(*tls.Conn); ok {
						_ = tc.Handshake()
					}
				}(conn)
			}
		}()
		return ln.Addr().String(), seenSNI
	}

	t.Run("should send explicit SNI and verify certificate against it", func(t *testing.T) {
		addr, seenSNI := startSNIListener(t, newSelfSigned(t, "front.example", time.Now().Add(24*time.Hour)))
		dialer := newDirectDialer(nil)

		conn, err := dialer.dialTLS(withOriginSNI(context.Background(), "front.example"), "tcp", addr)
		if err != nil {
			t.Fatalf("dialTLS() returned unexpected error: %v", err)
		}
		defer conn.Close()

		if got := <-seenSNI; got != "front.example" {
			t.Fatalf("origin observed SNI\nwanted:\nfront.example\ngot:\n%q", got)
		}
		rc := conn.(*routedConn)
		// Self-signed cert for front.example has an untrusted-authority error,
		// not a hostname mismatch error against 127.0.0.1.
		if certErr := rc.certificateError(); certErr == nil || strings.Contains(certErr.Error(), "not ") {
			t.Fatalf("certificateError() should verify against front.example, got: %v", certErr)
		}
	})

	t.Run("should report hostname mismatch against explicit SNI when cert is for another host", func(t *testing.T) {
		addr, seenSNI := startSNIListener(t, newSelfSigned(t, "127.0.0.1", time.Now().Add(24*time.Hour)))
		dialer := newDirectDialer(nil)

		conn, err := dialer.dialTLS(withOriginSNI(context.Background(), "front.example"), "tcp", addr)
		if err != nil {
			t.Fatalf("dialTLS() returned unexpected error: %v", err)
		}
		defer conn.Close()

		if got := <-seenSNI; got != "front.example" {
			t.Fatalf("origin observed SNI\nwanted:\nfront.example\ngot:\n%q", got)
		}
		rc := conn.(*routedConn)
		if certErr := rc.certificateError(); certErr == nil || !strings.Contains(certErr.Error(), "front.example") {
			t.Fatalf("certificateError() should report mismatch against front.example, got: %v", certErr)
		}
	})

	t.Run("should derive SNI from dial address when explicit SNI is omitted", func(t *testing.T) {
		addr, seenSNI := startSNIListener(t, newSelfSigned(t, "127.0.0.1", time.Now().Add(24*time.Hour)))
		dialer := newDirectDialer(nil)

		conn, err := dialer.dialTLS(context.Background(), "tcp", addr)
		if err != nil {
			t.Fatalf("dialTLS() returned unexpected error: %v", err)
		}
		defer conn.Close()

		if got := <-seenSNI; got != "" {
			t.Fatalf("origin observed SNI for IP target without override\nwanted:\n\"\"\ngot:\n%q", got)
		}
		rc := conn.(*routedConn)
		if certErr := rc.certificateError(); certErr == nil || strings.Contains(certErr.Error(), "not ") {
			t.Fatalf("certificateError() should verify against 127.0.0.1, got: %v", certErr)
		}
	})
}
