package marasi

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"

	"github.com/tfkr-ae/marasi/domain"

	utls "github.com/refraction-networking/utls"
)

// originOutdatedTLSMetadataKey is the metadata field that names the TLS
// version of the origin connection that carried a pair when it is older than
// TLS 1.2. Any other pair has no such field.
const originOutdatedTLSMetadataKey = "origin_outdated_tls"

// errOutdatedTLS says an origin speaks none of the TLS versions it was offered.
var errOutdatedTLS = errors.New("the origin speaks none of the TLS versions offered")

// isTLSVersionError reports whether a handshake failed because the origin
// speaks none of the versions offered: it chose an older one, or answered
// with a protocol_version alert. utls has no error type for either.
func isTLSVersionError(err error) bool {
	text := err.Error()
	return strings.Contains(text, "tls: server selected unsupported protocol version") ||
		strings.Contains(text, "tls: protocol version not supported")
}

// outdatedTLSClient is a TLS client over conn for an origin that refused the
// versions Chrome offers. It offers TLS 1.0 to 1.2 and every cipher suite
// utls has, insecure ones too. TLS 1.2 stays on offer so that a forged
// refusal cannot push an origin that speaks it to an older version. h2 is not
// offered, since HTTP/2 needs TLS 1.2, unless the tester chose the list: that
// one is offered as it is.
func outdatedTLSClient(ctx context.Context, conn net.Conn, config *utls.Config) (*utls.UConn, error) {
	config.MinVersion, config.MaxVersion = utls.VersionTLS10, utls.VersionTLS12
	for _, suite := range slices.Concat(utls.CipherSuites(), utls.InsecureCipherSuites()) {
		config.CipherSuites = append(config.CipherSuites, suite.ID)
	}
	offer := originALPN(ctx)
	for _, protocol := range offer.protocols {
		if offer.exact || protocol != domain.ProtocolHTTP2 {
			config.NextProtos = append(config.NextProtos, protocol)
		}
	}
	return utls.UClient(conn, config, utls.HelloGolang), nil
}

// outdatedTLS names the connection's TLS version when it is older than TLS
// 1.2, and is "" otherwise.
func (c *routedConn) outdatedTLS() string {
	if conn, ok := c.Conn.(*originTLSConn); ok {
		if version := conn.ConnectionState().Version; version < utls.VersionTLS12 {
			return utls.VersionName(version)
		}
	}
	return ""
}
