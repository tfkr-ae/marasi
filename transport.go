package marasi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"

	utls "github.com/refraction-networking/utls"
)

// originDialer opens the engine's origin connections on the current route.
// It is the only thing that connects to the origin: every other Marasi client
// sends through the proxy's own listener (see Proxy.Client).
type originDialer struct {
	// resolveRoute brings the current route up to date with the selection
	// and the list, swapping it when what they resolve to changed.
	// currentRoute returns the route new connections use without resolving
	// it.
	resolveRoute func() *Route
	currentRoute func() *Route
	dial         func(context.Context, string, string) (net.Conn, error)
	// preDialUpstreamTarget, when non-nil, checks the target origin address
	// before opening a tunnel through an upstream proxy.
	preDialUpstreamTarget func(context.Context, string) error
}

// newOriginDialer builds the dialer to the origin. Each new connection asks
// resolveRoute how to reach the origin, dials through the route (a tunnel
// when it is an upstream proxy), and for TLS runs a utls handshake that
// mimics Chrome inside it. A dial that a swap overtook runs again on the new
// route (see dialOnCurrentRoute). Waypoints need nothing here: their modifier
// has already rewritten the URL host to the destination, which is the
// tunnel's target.
func newOriginDialer(resolveRoute, currentRoute func() *Route, dial func(context.Context, string, string) (net.Conn, error)) *originDialer {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return &originDialer{resolveRoute: resolveRoute, currentRoute: currentRoute, dial: dial}
}

// dialPlain opens a connection to addr on the current route.
func (rt *originDialer) dialPlain(ctx context.Context, network, addr string) (net.Conn, error) {
	return dialOnCurrentRoute(ctx, rt.resolveRoute, rt.currentRoute, func(route *Route) (net.Conn, error) {
		if !route.Direct() && rt.preDialUpstreamTarget != nil {
			if err := rt.preDialUpstreamTarget(ctx, addr); err != nil {
				return nil, err
			}
		}
		return route.dial(ctx, rt.dial, network, addr)
	})
}

// dialTLS opens a TLS connection to addr on the current route.
func (rt *originDialer) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	return dialOnCurrentRoute(ctx, rt.resolveRoute, rt.currentRoute, func(route *Route) (net.Conn, error) {
		return rt.openTLS(ctx, network, addr, route)
	})
}

// openTLS dials through route and, inside it, runs a utls handshake that
// mimics Chrome. An origin that speaks none of Chrome's TLS versions is
// dialled once more and offered older ones
// (docs/adr/2026-12-22-an-origin-limited-to-outdated-tls-is-retried-with-it.md).
func (rt *originDialer) openTLS(ctx context.Context, network, addr string, route *Route) (net.Conn, error) {
	conn, err := rt.dialAndHandshake(ctx, network, addr, route, chromeTLSClient)
	if errors.Is(err, errOutdatedTLS) {
		return rt.dialAndHandshake(ctx, network, addr, route, outdatedTLSClient)
	}
	return conn, err
}

// dialAndHandshake dials addr through route and runs client's handshake.
func (rt *originDialer) dialAndHandshake(ctx context.Context, network, addr string, route *Route, client originTLSClient) (net.Conn, error) {
	if !route.Direct() && rt.preDialUpstreamTarget != nil {
		if err := rt.preDialUpstreamTarget(ctx, addr); err != nil {
			return nil, err
		}
	}
	tcpConn, err := route.dial(ctx, rt.dial, network, addr)
	if err != nil {
		return nil, err
	}
	return handshakeOrigin(ctx, tcpConn, addr, route, client)
}

// originTLSClient makes the TLS client that speaks to an origin over conn,
// before its handshake, offering by ALPN from what originALPN(ctx) gives.
type originTLSClient func(ctx context.Context, conn net.Conn, config *utls.Config) (*utls.UConn, error)

// originALPNKey carries, on a dial's context, the protocols the origin's TLS
// handshake offers by ALPN.
type originALPNKey struct{}

// originALPNOffer is what an origin's TLS handshake offers by ALPN.
type originALPNOffer struct {
	protocols []string
	// exact is set for a list the tester chose: it is offered as it is, on the
	// outdated TLS retry too, and an empty one sends no ALPN extension.
	exact bool
}

// withOriginALPN asks the origin dials under ctx to offer protocols by ALPN,
// in order: the list the client offered Marasi, so the origin chooses what it
// would choose going direct (docs/adr/2026-11-19-marasi-gives-the-client-the-origins-protocol.md).
func withOriginALPN(ctx context.Context, protocols []string) context.Context {
	return context.WithValue(ctx, originALPNKey{}, originALPNOffer{protocols: protocols})
}

// withLaunchTarget asks the origin dials under ctx for the TLS handshake target
// names: its SNI, and its ALPN list when it has one, exactly as given.
func withLaunchTarget(ctx context.Context, target domain.LaunchTarget) context.Context {
	if !target.TLS {
		return ctx
	}
	if target.ALPN != nil {
		ctx = context.WithValue(ctx, originALPNKey{}, originALPNOffer{protocols: target.ALPN, exact: true})
	}
	return withOriginSNI(ctx, target.SNI)
}

// withLaunchTargetDial wraps withLaunchTarget and preserves the original target
// hostname as TLS SNI when a Waypoint redirected the dial address and no
// explicit target SNI was set.
func withLaunchTargetDial(ctx context.Context, target domain.LaunchTarget, waypointed bool) context.Context {
	ctx = withLaunchTarget(ctx, target)
	if waypointed && target.TLS && target.SNI == "" {
		ctx = withOriginSNI(ctx, unbracketHost(target.Host))
	}
	return ctx
}

// originALPN is what an origin dial under ctx offers: the list
// withLaunchTarget or withOriginALPN set, or http/1.1 alone when neither did or
// withOriginALPN set an empty one.
func originALPN(ctx context.Context) originALPNOffer {
	if offer, _ := ctx.Value(originALPNKey{}).(originALPNOffer); offer.exact || len(offer.protocols) > 0 {
		return offer
	}
	return originALPNOffer{protocols: []string{domain.ProtocolHTTP1}}
}

// originSNIKey carries, on a dial's context, an explicit SNI override for the
// origin's TLS handshake and certificate verification.
type originSNIKey struct{}

// withOriginSNI asks origin TLS handshakes under ctx to send sni as ServerName
// and verify the origin certificate against sni. An empty sni leaves default
// derivation from the dial address unchanged.
func withOriginSNI(ctx context.Context, sni string) context.Context {
	if sni == "" {
		return ctx
	}
	return context.WithValue(ctx, originSNIKey{}, sni)
}

// originSNI returns the explicit SNI override on ctx, or "" when unset.
func originSNI(ctx context.Context) string {
	sni, _ := ctx.Value(originSNIKey{}).(string)
	return sni
}

// handshakeOrigin runs client's handshake with the origin at addr over conn,
// opened through route. A failure over the TLS version is errOutdatedTLS. An origin certificate that does not verify against
// the system roots plus the route's CA is accepted, and the *originTLSConn it
// returns says why. It closes conn when the handshake fails.
func handshakeOrigin(ctx context.Context, conn net.Conn, addr string, route *Route, client originTLSClient) (net.Conn, error) {
	sniHost := originSNI(ctx)
	if sniHost == "" {
		var err error
		sniHost, _, err = net.SplitHostPort(addr)
		if err != nil {
			sniHost = addr
		}
	}

	roots, err := route.rootCAs()
	if err != nil {
		conn.Close()
		return nil, route.fail(UpstreamProxyInvalid, err.Error(), err)
	}
	// The handshake accepts any certificate: verifyOriginCertificate checks
	// it below.
	uTlsConfig := &utls.Config{
		ServerName:         sniHost,
		InsecureSkipVerify: true,
	}

	// Every failure below closes conn: when the route is a tunnel
	// through an upstream proxy, nothing else would.
	uConn, err := client(ctx, conn, uTlsConfig)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := uConn.HandshakeContext(ctx); err != nil {
		conn.Close()
		if isTLSVersionError(err) {
			err = fmt.Errorf("%w: %w", errOutdatedTLS, err)
		}
		return nil, route.originHandshakeFailure(err)
	}

	// Only connections through this route trust its CA. Direct
	// connections and other routes keep the system roots.
	return &originTLSConn{
		UConn:          uConn,
		certificateErr: verifyOriginCertificate(uConn.ConnectionState().PeerCertificates, sniHost, roots),
	}, nil
}

// chromeTLSClient is a TLS client over conn that mimics Chrome.
func chromeTLSClient(ctx context.Context, conn net.Conn, config *utls.Config) (*utls.UConn, error) {
	uConn := utls.UClient(conn, config, utls.HelloChrome_Auto)
	if err := uConn.BuildHandshakeState(); err != nil {
		return nil, fmt.Errorf("building handshake state: %w", err)
	}
	offer := originALPN(ctx)
	if len(offer.protocols) == 0 {
		removeALPN(uConn, config)
		return uConn, nil
	}
	// HelloChrome_Auto ignores the config's NextProtos, so the ALPN
	// extension is given the list itself, before the handshake.
	for _, ext := range uConn.Extensions {
		if alpnExt, ok := ext.(*utls.ALPNExtension); ok {
			alpnExt.AlpnProtocols = offer.protocols
			return uConn, nil
		}
	}
	return nil, errors.New("could not find ALPNExtension")
}

// removeALPN takes the ALPN extension out of the ClientHello built on uConn,
// with the application settings (ALPS) extensions that mean nothing without it.
// The list the preset left in config and in the hello goes too, so an origin
// that answers with a protocol nobody offered fails the handshake.
func removeALPN(uConn *utls.UConn, config *utls.Config) {
	uConn.Extensions = slices.DeleteFunc(uConn.Extensions, func(ext utls.TLSExtension) bool {
		switch ext.(type) {
		case *utls.ALPNExtension, *utls.ApplicationSettingsExtension, *utls.ApplicationSettingsExtensionNew:
			return true
		}
		return false
	})
	config.NextProtos = nil
	uConn.HandshakeState.Hello.AlpnProtocols = nil
}

// dialOnCurrentRoute opens a connection with open on the resolved route.
// When the route was swapped while open ran, its result, a connection or an
// error, belongs to the old route: it is discarded and open runs again on
// the route now current, so no request is carried on a route already
// swapped out. When the final attempt fails, its route is recorded as the
// one the request tried (see recordTried).
func dialOnCurrentRoute(ctx context.Context, resolveRoute, currentRoute func() *Route, open func(*Route) (net.Conn, error)) (net.Conn, error) {
	route := resolveRoute()
	for {
		conn, err := open(route)
		if current := currentRoute(); current != route {
			if conn != nil {
				conn.Close()
			}
			route = current
			continue
		}
		if err != nil {
			recordTried(ctx, route)
			return nil, err
		}
		return &routedConn{Conn: conn, route: route}, nil
	}
}

// recordTried records route on the route record of the request whose dial
// failed, so its pair's snapshot holds the route that was tried. The dial
// context carries the request's values.
func recordTried(ctx context.Context, route *Route) {
	if record, ok := core.RouteRecordFromContext(ctx); ok {
		record.Tried(route.Snapshot())
	}
}
