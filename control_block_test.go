package marasi

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/core"
)

// startFakeDNSServer starts a minimal real UDP DNS server answering A and AAAA
// queries from records (hostname -> list of IPs) so net.Dialer's real Resolver
// and net.Dialer.Control execute on resolved peer IPs without external DNS.
func startFakeDNSServer(t *testing.T, lookup func(qname string, qtype uint16) []netip.Addr) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket udp: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			req := buf[:n]
			// Parse single question name starting at offset 12.
			off := 12
			var labels []string
			for off < n {
				l := int(req[off])
				off++
				if l == 0 {
					break
				}
				if off+l > n {
					break
				}
				labels = append(labels, string(req[off:off+l]))
				off += l
			}
			if off+4 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(req[off : off+2])
			questionEnd := off + 4
			qname := strings.ToLower(strings.Join(labels, "."))

			ips := lookup(qname, qtype)
			var answers []byte
			var anCount uint16
			for _, ip := range ips {
				if qtype == 1 && ip.Is4() {
					a4 := ip.As4()
					answers = append(answers, 0xc0, 0x0c) // pointer to question name
					answers = binary.BigEndian.AppendUint16(answers, 1)
					answers = binary.BigEndian.AppendUint16(answers, 1)
					answers = binary.BigEndian.AppendUint32(answers, 0)
					answers = binary.BigEndian.AppendUint16(answers, 4)
					answers = append(answers, a4[:]...)
					anCount++
				} else if qtype == 28 && ip.Is6() {
					a16 := ip.As16()
					answers = append(answers, 0xc0, 0x0c)
					answers = binary.BigEndian.AppendUint16(answers, 28)
					answers = binary.BigEndian.AppendUint16(answers, 1)
					answers = binary.BigEndian.AppendUint32(answers, 0)
					answers = binary.BigEndian.AppendUint16(answers, 16)
					answers = append(answers, a16[:]...)
					anCount++
				}
			}

			resp := make([]byte, 0, questionEnd+len(answers))
			resp = append(resp, req[0], req[1]) // ID
			resp = append(resp, 0x81, 0x80)     // QR=1, RD=1, RA=1, RCODE=0
			resp = append(resp, req[4], req[5]) // QDCOUNT
			resp = binary.BigEndian.AppendUint16(resp, anCount)
			resp = append(resp, 0, 0, 0, 0) // NSCOUNT, ARCOUNT
			resp = append(resp, req[12:questionEnd]...)
			resp = append(resp, answers...)
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	dnsAddr := pc.LocalAddr().String()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", dnsAddr)
		},
	}
}

func startCountingTCPListener(t *testing.T, network, address string) (net.Listener, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen(network, address)
	if err != nil {
		t.Fatalf("Listen %s %s: %v", network, address, err)
	}
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_, _ = io.WriteString(conn, "OK")
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln, &accepted
}

func TestControlListenerBlock_DirectDNSRebindIPv6AndWildcard(t *testing.T) {
	t.Parallel()

	t.Run("should block extension dials to Control listener (direct, DNS-rebound, IPv4-mapped IPv6) while allowing other loopback ports and non-extension dials", func(t *testing.T) {
		ctrlLn, ctrlHits := startCountingTCPListener(t, "tcp4", "127.0.0.1:0")
		appLn, appHits := startCountingTCPListener(t, "tcp4", "127.0.0.1:0")
		_, ctrlPort, _ := net.SplitHostPort(ctrlLn.Addr().String())
		_, appPort, _ := net.SplitHostPort(appLn.Addr().String())

		proxy, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		proxy.SetControlListenerAddressProvider(func() string {
			return ctrlLn.Addr().String()
		})
		proxy.originResolver = startFakeDNSServer(t, func(qname string, qtype uint16) []netip.Addr {
			switch qname {
			case "rebind.test":
				if qtype == 1 {
					return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
				}
			case "rebind-v6mapped.test":
				if qtype == 28 {
					return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}
				}
			}
			return nil
		})

		extCtx := core.WithExtensionOrigin(context.Background())

		// 1. Direct IPv4 to control listener -> blocked before connect(2).
		if conn, err := proxy.dialOrigin(extCtx, "http", ctrlLn.Addr().String()); err == nil {
			_ = conn.Close()
			t.Fatal("expected direct extension dial to control listener to be blocked")
		} else if !errors.Is(err, errControlListenerBlocked) {
			t.Fatalf("\nwanted:\nerrControlListenerBlocked\ngot:\n%v", err)
		}

		// 2. DNS-rebound hostname resolving to 127.0.0.1:<ctrlPort> -> blocked at dial time.
		if conn, err := proxy.dialOrigin(extCtx, "http", net.JoinHostPort("rebind.test", ctrlPort)); err == nil {
			_ = conn.Close()
			t.Fatal("expected DNS-rebound extension dial to control listener to be blocked")
		} else if !errors.Is(err, errControlListenerBlocked) {
			t.Fatalf("\nwanted:\nerrControlListenerBlocked for DNS rebind\ngot:\n%v", err)
		}

		// 3. IPv4-mapped IPv6 literal & DNS AAAA -> blocked at dial time.
		if conn, err := proxy.dialOrigin(extCtx, "http", net.JoinHostPort("::ffff:127.0.0.1", ctrlPort)); err == nil {
			_ = conn.Close()
			t.Fatal("expected IPv4-mapped IPv6 literal dial to control listener to be blocked")
		} else if !errors.Is(err, errControlListenerBlocked) {
			t.Fatalf("\nwanted:\nerrControlListenerBlocked for ::ffff:127.0.0.1\ngot:\n%v", err)
		}
		if conn, err := proxy.dialOrigin(extCtx, "http", net.JoinHostPort("rebind-v6mapped.test", ctrlPort)); err == nil {
			_ = conn.Close()
			t.Fatal("expected IPv4-mapped IPv6 DNS dial to control listener to be blocked")
		} else if !errors.Is(err, errControlListenerBlocked) {
			t.Fatalf("\nwanted:\nerrControlListenerBlocked for AAAA ::ffff:127.0.0.1\ngot:\n%v", err)
		}

		if ctrlHits.Load() != 0 {
			t.Fatalf("\nwanted:\n0 TCP connections accepted by Control listener\ngot:\n%d", ctrlHits.Load())
		}

		// 4. Extension dial to a DIFFERENT loopback port -> allowed!
		conn, err := proxy.dialOrigin(extCtx, "http", net.JoinHostPort("rebind.test", appPort))
		if err != nil {
			t.Fatalf("expected extension dial to other loopback port to succeed, got: %v", err)
		}
		reply, _ := io.ReadAll(conn)
		_ = conn.Close()
		if string(reply) != "OK" || appHits.Load() == 0 {
			t.Fatalf("expected app listener on other loopback port to accept connection (reply=%q hits=%d)", reply, appHits.Load())
		}

		// 5. Non-extension dial to control listener -> allowed!
		nonExtConn, err := proxy.dialOrigin(context.Background(), "http", ctrlLn.Addr().String())
		if err != nil {
			t.Fatalf("expected non-extension dial to control listener to succeed, got: %v", err)
		}
		_ = nonExtConn.Close()
	})

	t.Run("should block any local interface IP and IPv4-mapped IPv6 when Control listener is bound to wildcard 0.0.0.0 or ::", func(t *testing.T) {
		proxy, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		// Unit-check matcher across wildcard 0.0.0.0 and :: with simulated local interface IPs.
		fakeLocals := func() ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("127.0.0.1"),
				netip.MustParseAddr("192.168.50.10"),
				netip.MustParseAddr("fe80::1"),
			}, nil
		}

		for _, ctrl := range []string{"0.0.0.0:19443", "[::]:19443"} {
			for _, blockedPeer := range []string{
				"127.0.0.1:19443",
				"[::1]:19443",
				"[::ffff:127.0.0.1]:19443",
				"192.168.50.10:19443",
				"[::ffff:192.168.50.10]:19443",
				"[fe80::1]:19443",
				"0.0.0.0:19443",
				"[::]:19443",
			} {
				if err := checkPeerNotControlListener(blockedPeer, ctrl, fakeLocals); !errors.Is(err, errControlListenerBlocked) {
					t.Errorf("ctrl=%s peer=%s: wanted errControlListenerBlocked, got %v", ctrl, blockedPeer, err)
				}
			}
			for _, allowedPeer := range []string{
				"127.0.0.1:19444",
				"192.168.50.10:19444",
				"192.168.50.99:19443",
				"8.8.8.8:19443",
			} {
				if err := checkPeerNotControlListener(allowedPeer, ctrl, fakeLocals); err != nil {
					t.Errorf("ctrl=%s peer=%s: wanted allowed, got %v", ctrl, allowedPeer, err)
				}
			}
		}

		// Live wildcard bind on 0.0.0.0:0.
		wildLn, wildHits := startCountingTCPListener(t, "tcp4", "0.0.0.0:0")
		_, wildPort, _ := net.SplitHostPort(wildLn.Addr().String())
		proxy.SetControlListenerAddressProvider(func() string { return wildLn.Addr().String() })

		extCtx := core.WithExtensionOrigin(context.Background())
		if conn, err := proxy.dialOrigin(extCtx, "http", net.JoinHostPort("127.0.0.1", wildPort)); err == nil {
			_ = conn.Close()
			t.Fatal("expected 127.0.0.1 dial to 0.0.0.0-bound control listener to be blocked")
		} else if !errors.Is(err, errControlListenerBlocked) {
			t.Fatalf("\nwanted:\nerrControlListenerBlocked\ngot:\n%v", err)
		}
		if wildHits.Load() != 0 {
			t.Fatalf("\nwanted:\n0 connections to wildcard listener\ngot:\n%d", wildHits.Load())
		}
	})

	t.Run("should block extension dials targeting Control listener before dialing Upstream proxy", func(t *testing.T) {
		ctrlLn, ctrlHits := startCountingTCPListener(t, "tcp4", "127.0.0.1:0")
		upstreamLn, upstreamHits := startCountingTCPListener(t, "tcp4", "127.0.0.1:0")
		_, ctrlPort, _ := net.SplitHostPort(ctrlLn.Addr().String())
		upHost, upPortStr, _ := net.SplitHostPort(upstreamLn.Addr().String())
		upPort, _ := strconv.Atoi(upPortStr)

		proxy, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		proxy.SetControlListenerAddressProvider(func() string {
			return ctrlLn.Addr().String()
		})
		proxy.originResolver = startFakeDNSServer(t, func(qname string, qtype uint16) []netip.Addr {
			if qname == "rebind.test" && qtype == 1 {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
			}
			return nil
		})
		// Point route at our fake HTTP upstream proxy.
		route := &Route{
			Name:    "test-up",
			Scheme:  UpstreamProxyHTTP,
			Host:    upHost,
			Port:    upPort,
			timeout: 2 * time.Second,
		}
		fixed := func() *Route { return route }
		d := newOriginDialer(fixed, fixed, proxy.dialTransport)
		d.preDialUpstreamTarget = proxy.checkUpstreamTargetNotControlListener
		proxy.dialer.Store(d)

		extCtx := core.WithExtensionOrigin(context.Background())
		for _, target := range []string{
			ctrlLn.Addr().String(),
			net.JoinHostPort("localhost", ctrlPort),
			net.JoinHostPort("::ffff:127.0.0.1", ctrlPort),
			net.JoinHostPort("rebind.test", ctrlPort),
		} {
			if conn, err := proxy.dialOrigin(extCtx, "http", target); err == nil {
				_ = conn.Close()
				t.Fatalf("target %s: expected upstream pre-dial block", target)
			} else if !errors.Is(err, errControlListenerBlocked) {
				t.Fatalf("target %s: wanted errControlListenerBlocked, got %v", target, err)
			}
		}
		if upstreamHits.Load() != 0 {
			t.Fatalf("\nwanted:\n0 connections to upstream proxy when target is blocked\ngot:\n%d", upstreamHits.Load())
		}
		if ctrlHits.Load() != 0 {
			t.Fatalf("\nwanted:\n0 connections to control listener\ngot:\n%d", ctrlHits.Load())
		}
	})
}
