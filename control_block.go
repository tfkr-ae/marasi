package marasi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/tfkr-ae/marasi/core"
)

// errControlListenerBlocked is returned by the origin dialer when an
// extension-originated request attempts to connect to Marasi's own Control
// listener network address.
var errControlListenerBlocked = errors.New("extension requests cannot connect to Marasi's control listener")

// SetControlListenerAddressProvider registers a callback returning the active
// Control listener network address ("host:port"), or "" when inactive.
func (proxy *Proxy) SetControlListenerAddressProvider(fn func() string) {
	proxy.controlListenerAddrMu.Lock()
	proxy.controlListenerAddr = fn
	proxy.controlListenerAddrMu.Unlock()
}

func (proxy *Proxy) activeControlListenerAddress() string {
	proxy.controlListenerAddrMu.RLock()
	fn := proxy.controlListenerAddr
	proxy.controlListenerAddrMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn()
}

// SetOriginResolver overrides the DNS resolver used by the origin dialer (and
// by the upstream-proxy pre-dial control-listener check). Passing nil restores
// net.DefaultResolver.
func (proxy *Proxy) SetOriginResolver(r *net.Resolver) {
	proxy.originResolverMu.Lock()
	proxy.originResolver = r
	proxy.originResolverMu.Unlock()
}

func (proxy *Proxy) getOriginResolver() *net.Resolver {
	proxy.originResolverMu.RLock()
	r := proxy.originResolver
	proxy.originResolverMu.RUnlock()
	return r
}

func (proxy *Proxy) newOriginDialer() *originDialer {
	d := newOriginDialer(proxy.resolveRoute, proxy.CurrentRoute, proxy.dialTransport)
	d.preDialUpstreamTarget = proxy.checkUpstreamTargetNotControlListener
	return d
}

// checkUpstreamTargetNotControlListener enforces a pre-dial host/port check
// when an extension-originated request is routed through an Upstream proxy,
// rejecting targets whose literal IP, localhost alias, or DNS resolution
// matches the active Control listener network address before opening a tunnel.
func (proxy *Proxy) checkUpstreamTargetNotControlListener(ctx context.Context, targetAddr string) error {
	if !core.IsExtensionOrigin(ctx) {
		return nil
	}
	controlAddr := proxy.activeControlListenerAddress()
	if controlAddr == "" {
		return nil
	}
	ctrlIP, ctrlPort, ctrlLocalhost, err := parseControlListenerEndpoint(controlAddr)
	if err != nil {
		// Fail closed if the active control address cannot be parsed.
		return fmt.Errorf("%w: invalid control listener address %q", errControlListenerBlocked, controlAddr)
	}

	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || uint16(port) != ctrlPort {
		return nil
	}

	trimmed := strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if trimmed == "" {
		return nil
	}

	// 1. Literal IP (IPv4, IPv6, IPv4-mapped IPv6, unspecified 0.0.0.0 / ::).
	if ip, err := netip.ParseAddr(trimmed); err == nil {
		matched, matchErr := matchesControlListenerIP(ip, ctrlIP, ctrlLocalhost, localInterfaceIPs)
		if matchErr != nil {
			return fmt.Errorf("%w: %v", errControlListenerBlocked, matchErr)
		}
		if matched {
			return fmt.Errorf("%w (%s)", errControlListenerBlocked, controlAddr)
		}
		return nil
	}

	// 2. localhost and *.localhost (RFC 6761) resolve to loopback.
	lower := strings.ToLower(trimmed)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		for _, loopIP := range []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")} {
			matched, matchErr := matchesControlListenerIP(loopIP, ctrlIP, ctrlLocalhost, localInterfaceIPs)
			if matchErr != nil {
				return fmt.Errorf("%w: %v", errControlListenerBlocked, matchErr)
			}
			if matched {
				return fmt.Errorf("%w (%s)", errControlListenerBlocked, controlAddr)
			}
		}
		return nil
	}

	// 3. Resolve hostname locally to catch DNS records pointing at the Control listener.
	resolver := proxy.getOriginResolver()
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupNetIP(ctx, "ip", trimmed)
	if err != nil {
		// An upstream-only internal hostname that does not resolve locally is
		// allowed to proceed to the upstream proxy.
		return nil
	}
	for _, ip := range ips {
		matched, matchErr := matchesControlListenerIP(ip, ctrlIP, ctrlLocalhost, localInterfaceIPs)
		if matchErr != nil {
			return fmt.Errorf("%w: %v", errControlListenerBlocked, matchErr)
		}
		if matched {
			return fmt.Errorf("%w (%s)", errControlListenerBlocked, controlAddr)
		}
	}
	return nil
}

// checkPeerNotControlListener rejects a resolved TCP peer address ("ip:port")
// if its IP and port match the active Control listener network address.
func checkPeerNotControlListener(peerAddr, controlAddr string, getLocalIPs func() ([]netip.Addr, error)) error {
	if controlAddr == "" {
		return nil
	}
	ctrlIP, ctrlPort, ctrlLocalhost, err := parseControlListenerEndpoint(controlAddr)
	if err != nil {
		return fmt.Errorf("%w: invalid control listener address %q", errControlListenerBlocked, controlAddr)
	}
	peerAP, err := netip.ParseAddrPort(peerAddr)
	if err != nil {
		return fmt.Errorf("%w: invalid resolved peer address %q", errControlListenerBlocked, peerAddr)
	}
	if peerAP.Port() != ctrlPort {
		return nil
	}
	matched, matchErr := matchesControlListenerIP(peerAP.Addr(), ctrlIP, ctrlLocalhost, getLocalIPs)
	if matchErr != nil {
		return fmt.Errorf("%w: %v", errControlListenerBlocked, matchErr)
	}
	if matched {
		return fmt.Errorf("%w (%s)", errControlListenerBlocked, controlAddr)
	}
	return nil
}

func parseControlListenerEndpoint(addr string) (ip netip.Addr, port uint16, isLocalhost bool, err error) {
	if ap, parseErr := netip.ParseAddrPort(addr); parseErr == nil {
		return ap.Addr().Unmap().WithZone(""), ap.Port(), false, nil
	}
	host, portStr, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return netip.Addr{}, 0, false, splitErr
	}
	p, portErr := strconv.ParseUint(portStr, 10, 16)
	if portErr != nil {
		return netip.Addr{}, 0, false, portErr
	}
	trimmed := strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if strings.EqualFold(trimmed, "localhost") {
		return netip.MustParseAddr("127.0.0.1"), uint16(p), true, nil
	}
	parsedIP, ipErr := netip.ParseAddr(trimmed)
	if ipErr != nil {
		return netip.Addr{}, 0, false, ipErr
	}
	return parsedIP.Unmap().WithZone(""), uint16(p), false, nil
}

func matchesControlListenerIP(peerIP, ctrlIP netip.Addr, ctrlLocalhost bool, getLocalIPs func() ([]netip.Addr, error)) (bool, error) {
	peer := peerIP.Unmap().WithZone("")
	ctrl := ctrlIP.Unmap().WithZone("")

	if peer == ctrl {
		return true, nil
	}
	if ctrlLocalhost && peer.IsLoopback() {
		return true, nil
	}
	// Dialing 0.0.0.0 or :: connects to a local loopback/interface address on macOS/Linux.
	if peer.IsUnspecified() {
		return true, nil
	}
	if ctrl.IsUnspecified() {
		if peer.IsLoopback() {
			return true, nil
		}
		locals, err := getLocalIPs()
		if err != nil {
			return true, fmt.Errorf("enumerating local interfaces for wildcard control listener block: %w", err)
		}
		for _, local := range locals {
			if peer == local.Unmap().WithZone("") {
				return true, nil
			}
		}
	}
	return false, nil
}

func localInterfaceIPs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		if parsed, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, parsed.Unmap().WithZone(""))
		}
	}
	return out, nil
}
