package marasi

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingListener counts the connections it accepts.
type countingListener struct {
	net.Listener
	accepted *atomic.Int32
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// newOriginWithTLS starts an HTTPS origin limited by config, and counts its
// connections.
func newOriginWithTLS(t *testing.T, config *tls.Config) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	accepted := &atomic.Int32{}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "origin "+tls.VersionName(r.TLS.Version))
	}))
	origin.Listener = countingListener{Listener: origin.Listener, accepted: accepted}
	config.Certificates = []tls.Certificate{newSelfSigned(t, "127.0.0.1", time.Now().Add(time.Hour))}
	origin.TLS = config
	origin.StartTLS()
	t.Cleanup(origin.Close)
	return origin, accepted
}

func TestOriginOutdatedTLS(t *testing.T) {
	t.Parallel()

	// get sends one request to origin through the proxy at addr.
	get := func(t *testing.T, addr string, ca *x509.Certificate, origin *httptest.Server) (*http.Response, string) {
		t.Helper()
		conn, br := dialProxy(t, addr)
		authority := origin.Listener.Addr().String()
		openTunnel(t, conn, br, authority)
		tlsConn, tbr := clientTLS(t, conn, br, ca, "127.0.0.1", "h2", "http/1.1")
		// Marasi's own answer picks http/1.1, and an origin without ALPN
		// leaves none: HTTP/1.1 either way.
		io.WriteString(tlsConn, "GET / HTTP/1.1\r\nHost: "+authority+"\r\n\r\n")
		res, err := http.ReadResponse(tbr, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		return res, string(body)
	}

	for _, tc := range []struct {
		name    string
		version uint16
		want    string
	}{
		{"should reach an origin limited to TLS 1.0 and record the version", tls.VersionTLS10, "TLS 1.0"},
		{"should reach an origin limited to TLS 1.1 and record the version", tls.VersionTLS11, "TLS 1.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, accepted := newOriginWithTLS(t, &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tc.version, NextProtos: []string{"http/1.1"}})
			addr, captured, ca := serveH1EngineMITMProxy(t)
			res, body := get(t, addr, ca, origin)
			if res.StatusCode != http.StatusOK || body != "origin "+tc.want {
				t.Fatalf("wanted 200 over %s\ngot: %d %q", tc.want, res.StatusCode, body)
			}
			stored := nextResponse(t, captured)
			if got := stored.Metadata["origin_outdated_tls"]; got != tc.want {
				t.Fatalf("wanted origin_outdated_tls %q\ngot: %v", tc.want, got)
			}
			if stored.Metadata["origin_certificate_error"] == nil {
				t.Fatalf("wanted the certificate checked on the retry too\ngot: %v", stored.Metadata)
			}
			if got := accepted.Load(); got != 2 {
				t.Fatalf("wanted the Chrome handshake and one retry\ngot: %d connections", got)
			}
		})
	}

	t.Run("should not retry or record a version for an origin that speaks TLS 1.2", func(t *testing.T) {
		origin, accepted := newOriginWithTLS(t, &tls.Config{MaxVersion: tls.VersionTLS12})
		addr, captured, ca := serveH1EngineMITMProxy(t)
		if res, body := get(t, addr, ca, origin); res.StatusCode != http.StatusOK || body != "origin TLS 1.2" {
			t.Fatalf("wanted 200 over TLS 1.2\ngot: %d %q", res.StatusCode, body)
		}
		if got, ok := nextResponse(t, captured).Metadata["origin_outdated_tls"]; ok || accepted.Load() != 1 {
			t.Fatalf("wanted one connection and no origin_outdated_tls\ngot: %d, %v", accepted.Load(), got)
		}
	})

	t.Run("should not retry a handshake that failed for another reason", func(t *testing.T) {
		origin, accepted := newOriginWithTLS(t, &tls.Config{ClientAuth: tls.RequireAnyClientCert, MaxVersion: tls.VersionTLS12})
		addr, captured, ca := serveH1EngineMITMProxy(t)
		if res, _ := get(t, addr, ca, origin); res.StatusCode != http.StatusBadGateway {
			t.Fatalf("wanted a 502\ngot: %d", res.StatusCode)
		}
		cause, _ := nextResponse(t, captured).Metadata["proxy_error"].(string)
		if cause == "" || strings.Contains(cause, "protocol version") || accepted.Load() != 1 {
			t.Fatalf("wanted one connection and its own cause\ngot: %d connections, %q", accepted.Load(), cause)
		}
	})
}
