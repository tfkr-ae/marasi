package marasi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

// newSelfSigned makes a self-signed certificate for host, valid until
// notAfter.
func newSelfSigned(t *testing.T, host string, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    notAfter.Add(-30 * 24 * time.Hour),
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// newOriginWithCertificate starts an HTTPS origin that presents certificate,
// and speaks HTTP/2 too when h2 is set.
func newOriginWithCertificate(t *testing.T, certificate tls.Certificate, h2 bool) *httptest.Server {
	t.Helper()
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "origin "+r.Proto)
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	origin.EnableHTTP2 = h2
	origin.StartTLS()
	t.Cleanup(origin.Close)
	return origin
}

// nextResponse waits for the next stored response.
func nextResponse(t *testing.T, captured *capturedPair) domain.ProxyResponse {
	t.Helper()
	return awaitValue(t, captured.response, "the response was not captured")
}

func TestOriginCertificateError(t *testing.T) {
	t.Parallel()
	const untrusted, expired, wrongHost = "authority", "expired", "not "
	valid, past := time.Now().Add(24*time.Hour), time.Now().Add(-24*time.Hour)

	for _, tc := range []struct {
		name     string
		host     string
		notAfter time.Time
		h2       bool
		want     []string
	}{
		{"should accept a self-signed HTTP/1.1 origin and record why it did not verify", "127.0.0.1", valid, false, []string{untrusted}},
		{"should accept a self-signed HTTP/2 origin and record why it did not verify", "127.0.0.1", valid, true, []string{untrusted}},
		{"should record both problems of an expired, self-signed certificate", "127.0.0.1", past, false, []string{expired, untrusted}},
		{"should record a certificate for another host", "other.example", valid, false, []string{wrongHost, untrusted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := newOriginWithCertificate(t, newSelfSigned(t, tc.host, tc.notAfter), tc.h2)
			addr, captured, ca := serveH1EngineMITMProxy(t)
			conn, br := dialProxy(t, addr)
			authority := origin.Listener.Addr().String()
			openTunnel(t, conn, br, authority)

			// Every pair on the connection is flagged, not only the first.
			var roundTrip func(*http.Request) (*http.Response, error)
			if tc.h2 {
				tlsConn, _ := clientTLS(t, conn, br, ca, "127.0.0.1", "h2", "http/1.1")
				protocols := new(http.Protocols)
				protocols.SetHTTP2(true)
				transport := &http.Transport{
					Protocols: protocols,
					DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
						return tlsConn, nil
					},
				}
				client, err := transport.NewClientConn(t.Context(), "https", authority)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = client.Close() })
				roundTrip = client.RoundTrip
			} else {
				tlsConn, tbr := clientTLS(t, conn, br, ca, "127.0.0.1")
				roundTrip = func(req *http.Request) (*http.Response, error) {
					if err := req.Write(tlsConn); err != nil {
						return nil, err
					}
					return http.ReadResponse(tbr, req)
				}
			}
			for range 2 {
				req, _ := http.NewRequest(http.MethodGet, "https://"+authority+"/", nil)
				res, err := roundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "origin HTTP/") {
					t.Fatalf("wanted the origin's 200\ngot: %d %q", res.StatusCode, body)
				}
				stored := nextResponse(t, captured)
				got, _ := stored.Metadata["origin_certificate_error"].(string)
				for _, want := range tc.want {
					if !strings.Contains(got, want) {
						t.Fatalf("wanted origin_certificate_error to contain %q\ngot: %q", want, got)
					}
				}
				if stored.Metadata["proxy_error"] != nil {
					t.Fatalf("wanted no proxy error\ngot: %v", stored.Metadata)
				}
			}
		})
	}

	t.Run("should record nothing for an origin reached over plain HTTP", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		t.Cleanup(origin.Close)
		addr, captured, _ := serveH1EngineMITMProxy(t)
		conn, br := dialProxy(t, addr)
		req, _ := http.NewRequest(http.MethodGet, origin.URL, nil)
		if err := req.WriteProxy(conn); err != nil {
			t.Fatal(err)
		}
		if _, err := http.ReadResponse(br, req); err != nil {
			t.Fatal(err)
		}
		if got, ok := nextResponse(t, captured).Metadata["origin_certificate_error"]; ok {
			t.Fatalf("wanted no origin_certificate_error\ngot: %v", got)
		}
	})
}

func TestVerifyOriginCertificate(t *testing.T) {
	t.Parallel()
	signed := func(t *testing.T, notAfter time.Time) (*x509.Certificate, *x509.CertPool) {
		t.Helper()
		leaf, err := x509.ParseCertificate(newSelfSigned(t, "origin.example", notAfter).Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(leaf)
		return leaf, roots
	}

	t.Run("should accept a trusted certificate for the host", func(t *testing.T) {
		leaf, roots := signed(t, time.Now().Add(time.Hour))
		if err := verifyOriginCertificate([]*x509.Certificate{leaf}, "origin.example", roots); err != nil {
			t.Fatalf("wanted no error\ngot: %v", err)
		}
	})

	t.Run("should report only the expiry of a trusted certificate that expired", func(t *testing.T) {
		leaf, roots := signed(t, time.Now().Add(-time.Hour))
		err := verifyOriginCertificate([]*x509.Certificate{leaf}, "origin.example", roots)
		if err == nil || !strings.Contains(err.Error(), "expired") || strings.Contains(err.Error(), ";") {
			t.Fatalf("wanted the expiry alone\ngot: %v", err)
		}
		if !isCertificateVerificationError(err) {
			t.Fatalf("wanted a certificate verification error\ngot: %T", err)
		}
	})
}
