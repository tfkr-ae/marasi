package marasi

import (
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
)

// originCertificateErrorMetadataKey is the metadata field that says why the
// certificate of the origin that carried a pair did not verify. A pair whose
// origin verified, or has no TLS, has no such field.
const originCertificateErrorMetadataKey = "origin_certificate_error"

// originTLSConn is a TLS connection to an origin, with why the origin's
// certificate did not verify, nil when it did
// (docs/adr/2026-12-22-an-origin-certificate-that-does-not-verify-is-accepted-and-recorded.md).
type originTLSConn struct {
	*utls.UConn
	certificateErr error
}

// originCertificateError holds every problem found with an origin's
// certificate.
type originCertificateError struct {
	problems []error
}

func (e *originCertificateError) Error() string {
	texts := make([]string, len(e.problems))
	for i, problem := range e.problems {
		texts[i] = problem.Error()
	}
	return strings.Join(texts, "; ")
}

func (e *originCertificateError) Unwrap() []error { return e.problems }

// verifyOriginCertificate checks chain, the certificates an origin at host
// sent, against roots, nil for the system roots. x509 stops at the first
// problem, and which one that is depends on the platform, so the validity
// period, the host and the trust are checked apart and all reported.
func verifyOriginCertificate(chain []*x509.Certificate, host string, roots *x509.CertPool) error {
	if len(chain) == 0 {
		return &originCertificateError{problems: []error{errors.New("the origin sent no certificate")}}
	}
	leaf := chain[0]
	now := time.Now()
	// The trust is checked at a time the certificate is valid at, so an
	// expired certificate is not reported as untrusted too.
	trustAt := now
	var problems []error
	expired := func(detail string) {
		problems = append(problems, x509.CertificateInvalidError{Cert: leaf, Reason: x509.Expired, Detail: detail})
	}
	switch {
	case now.After(leaf.NotAfter):
		expired(fmt.Sprintf("current time %s is after %s", now.Format(time.RFC3339), leaf.NotAfter.Format(time.RFC3339)))
		trustAt = leaf.NotAfter
	case now.Before(leaf.NotBefore):
		expired(fmt.Sprintf("current time %s is before %s", now.Format(time.RFC3339), leaf.NotBefore.Format(time.RFC3339)))
		trustAt = leaf.NotBefore
	}
	if err := leaf.VerifyHostname(host); err != nil {
		problems = append(problems, err)
	}
	intermediates := x509.NewCertPool()
	for _, cert := range chain[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: trustAt}); err != nil {
		problems = append(problems, err)
	}
	if len(problems) == 0 {
		return nil
	}
	return &originCertificateError{problems: problems}
}

// certificateError is why the origin's certificate did not verify, nil when
// it did or the connection has no TLS.
func (c *routedConn) certificateError() error {
	if conn, ok := c.Conn.(*originTLSConn); ok {
		return conn.certificateErr
	}
	return nil
}

// recordOriginConn records on the pair what its request went out on: the
// route of conn, why the origin's certificate did not verify when it did
// not, and its TLS version when that is outdated. It runs before the request
// is sent, so a pair the origin never answers has them too.
func recordOriginConn(pair *Pair, conn *routedConn) {
	if pair.Route != nil {
		pair.Route.Connected(conn.route.Snapshot())
	}
	if err := conn.certificateError(); err != nil && pair.Metadata != nil {
		pair.Metadata[originCertificateErrorMetadataKey] = err.Error()
	}
	if version := conn.outdatedTLS(); version != "" && pair.Metadata != nil {
		pair.Metadata[originOutdatedTLSMetadataKey] = version
	}
}
