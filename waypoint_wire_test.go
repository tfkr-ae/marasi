package marasi

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/upstreamtest"
	"github.com/tfkr-ae/marasi/localstore"
	"github.com/tfkr-ae/marasi/scope"
)

func newWireWaypointProxy(t *testing.T, opts ...func(*Proxy) error) (*Proxy, string, *x509.CertPool) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := newTestRepository(t)
	scopeStore, err := scope.Open(repo)
	if err != nil {
		t.Fatalf("opening scope store: %v", err)
	}
	baseOpts := []func(*Proxy) error{
		WithLogger(logger),
		WithConfigDir(t.TempDir()),
		WithDefaultRepositories(repo),
		WithTLS(),
		WithBasePipeline(),
		WithDefaultModifierPipeline(),
	}
	baseOpts = append(baseOpts, opts...)
	proxy, err := New(baseOpts...)
	if err != nil {
		t.Fatalf("creating proxy: %v", err)
	}
	proxy.Scope = scopeStore
	addr := serveTestProxy(t, proxy)
	pool := x509.NewCertPool()
	pool.AddCert(proxy.Cert)
	return proxy, addr, pool
}

func TestWaypointWireBehavior(t *testing.T) {
	t.Parallel()

	t.Run("should preserve Host on HTTP/1.1 absolute-form and record final chained override in metadata", func(t *testing.T) {
		t.Parallel()
		sawHost := make(chan string, 2)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawHost <- r.Host
			_, _ = io.WriteString(w, "vhost-ok")
		}))
		t.Cleanup(origin.Close)
		originAddr := strings.TrimPrefix(origin.URL, "http://")
		originHost, originPort, err := net.SplitHostPort(originAddr)
		if err != nil {
			t.Fatalf("splitting origin addr: %v", err)
		}

		captured := make(chan domain.ProxyRequest, 2)
		proxy, proxyAddr, _ := newWireWaypointProxy(t, WithRequestHandler(func(req domain.ProxyRequest) error {
			captured <- req
			return nil
		}))

		// Multi-hop chain with host-only + exact-port precedence + case-insensitive match.
		hostsText := fmt.Sprintf("# lab\n%s lab-box\nlab-box:%s app.internal:%s\nlab-box app.internal\n", originHost, originPort, originPort)
		if err := proxy.SetWaypointsText(hostsText); err != nil {
			t.Fatalf("setting waypoints: %v", err)
		}

		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr})},
			Timeout:   5 * time.Second,
		}
		resp, err := client.Get("http://App.Internal:" + originPort + "/hello")
		if err != nil {
			t.Fatalf("proxying request: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "vhost-ok" {
			t.Fatalf("\nwanted:\n200 vhost-ok\ngot:\n%d %q", resp.StatusCode, string(body))
		}

		wantHost := "App.Internal:" + originPort
		if gotHost := <-sawHost; gotHost != wantHost {
			t.Fatalf("\nwanted origin Host:\n%q\ngot:\n%q", wantHost, gotHost)
		}
		req := <-captured
		if req.Host != wantHost {
			t.Fatalf("\nwanted captured Host:\n%q\ngot:\n%q", wantHost, req.Host)
		}
		if req.Metadata["original_host"] != wantHost || req.Metadata["override_host"] != originAddr {
			t.Fatalf("\nwanted metadata original_host=%q override_host=%q\ngot:\n%v", wantHost, originAddr, req.Metadata)
		}
		if !strings.Contains(string(req.Raw), "Host: "+wantHost) {
			t.Fatalf("\nwanted raw request with Host: %s\ngot:\n%s", wantHost, string(req.Raw))
		}
	})

	t.Run("should preserve Host and TLS SNI on proxied HTTPS HTTP/1.1 and HTTP/2", func(t *testing.T) {
		t.Parallel()
		type observed struct {
			sni   string
			host  string
			proto string
		}
		saw := make(chan observed, 4)

		origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sni := ""
			if r.TLS != nil {
				sni = r.TLS.ServerName
			}
			saw <- observed{sni: sni, host: r.Host, proto: r.Proto}
			_, _ = io.WriteString(w, "tls-ok")
		}))
		origin.EnableHTTP2 = true
		origin.StartTLS()
		t.Cleanup(origin.Close)
		originAddr := strings.TrimPrefix(origin.URL, "https://")
		originHost, originPort, _ := net.SplitHostPort(originAddr)

		proxy, proxyAddr, caPool := newWireWaypointProxy(t)
		// Host-only rule preserves request port; exact-port rule overrides port.
		hostsText := fmt.Sprintf("%s host-only.internal\n%s exact-port.internal:443\n", originHost, originAddr)
		if err := proxy.SetWaypointsText(hostsText); err != nil {
			t.Fatalf("setting waypoints: %v", err)
		}

		// 1. HTTPS HTTP/1.1 with host-only mapping preserving custom port.
		h1Client := &http.Client{
			Transport: &http.Transport{
				Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr}),
				TLSClientConfig: &tls.Config{RootCAs: caPool, NextProtos: []string{"http/1.1"}},
			},
			Timeout: 5 * time.Second,
		}
		resp, err := h1Client.Get("https://host-only.internal:" + originPort + "/h1")
		if err != nil {
			t.Fatalf("HTTPS h1 request: %v", err)
		}
		resp.Body.Close()
		gotH1 := <-saw
		if gotH1.sni != "host-only.internal" || gotH1.host != "host-only.internal:"+originPort {
			t.Fatalf("\nwanted h1 SNI=host-only.internal Host=host-only.internal:%s\ngot:\n%+v", originPort, gotH1)
		}

		// 2. HTTPS HTTP/2 with exact host:port mapping remapping 443 -> originPort.
		h2Transport := &http.Transport{
			Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr}),
			TLSClientConfig:   &tls.Config{RootCAs: caPool, NextProtos: []string{"h2", "http/1.1"}},
			ForceAttemptHTTP2: true,
		}
		h2Client := &http.Client{Transport: h2Transport, Timeout: 5 * time.Second}
		resp2, err := h2Client.Get("https://exact-port.internal/h2")
		if err != nil {
			t.Fatalf("HTTPS h2 request: %v", err)
		}
		resp2.Body.Close()
		gotH2 := <-saw
		if gotH2.sni != "exact-port.internal" || gotH2.host != "exact-port.internal" || !strings.HasPrefix(gotH2.proto, "HTTP/2") {
			t.Fatalf("\nwanted h2 SNI=exact-port.internal Host=exact-port.internal HTTP/2\ngot:\n%+v", gotH2)
		}
	})

	t.Run("should prefer exact host:port over host-only and support IPv6", func(t *testing.T) {
		t.Parallel()
		originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "originA:"+r.Host)
		}))
		t.Cleanup(originA.Close)
		originB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "originB:"+r.Host)
		}))
		t.Cleanup(originB.Close)

		addrA := strings.TrimPrefix(originA.URL, "http://")
		addrB := strings.TrimPrefix(originB.URL, "http://")
		hostA, portA, _ := net.SplitHostPort(addrA)

		proxy, proxyAddr, _ := newWireWaypointProxy(t)
		// Host-only maps vhost.internal -> hostA (preserving portA), while exact :8089 maps -> addrB.
		hostsText := fmt.Sprintf("%s vhost.internal\n%s vhost.internal:8089\n", hostA, addrB)
		if err := proxy.SetWaypointsText(hostsText); err != nil {
			t.Fatalf("setting waypoints: %v", err)
		}

		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr})},
			Timeout:   5 * time.Second,
		}
		respA, err := client.Get("http://vhost.internal:" + portA + "/")
		if err != nil {
			t.Fatalf("host-only request: %v", err)
		}
		bodyA, _ := io.ReadAll(respA.Body)
		respA.Body.Close()
		if string(bodyA) != "originA:vhost.internal:"+portA {
			t.Fatalf("\nwanted:\noriginA:vhost.internal:%s\ngot:\n%s", portA, string(bodyA))
		}

		respB, err := client.Get("http://vhost.internal:8089/")
		if err != nil {
			t.Fatalf("exact-port request: %v", err)
		}
		bodyB, _ := io.ReadAll(respB.Body)
		respB.Body.Close()
		if string(bodyB) != "originB:vhost.internal:8089" {
			t.Fatalf("\nwanted:\noriginB:vhost.internal:8089\ngot:\n%s", string(bodyB))
		}

		// IPv6 loopback check (skip only if loopback IPv6 is unavailable on host).
		ln6, err := net.Listen("tcp6", "[::1]:0")
		if err == nil {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "ipv6:"+r.Host)
			})
			srv6 := &http.Server{Handler: mux}
			go srv6.Serve(ln6)
			t.Cleanup(func() { _ = srv6.Close() })
			_, port6, _ := net.SplitHostPort(ln6.Addr().String())

			if err := proxy.SetWaypointsText(fmt.Sprintf("::1 ipv6-bare.internal\n[::1]:%s ipv6-port.internal:80\n", port6)); err != nil {
				t.Fatalf("setting ipv6 waypoints: %v", err)
			}
			r1, err := client.Get("http://ipv6-bare.internal:" + port6 + "/")
			if err != nil {
				t.Fatalf("ipv6 bare request: %v", err)
			}
			b1, _ := io.ReadAll(r1.Body)
			r1.Body.Close()
			if string(b1) != "ipv6:ipv6-bare.internal:"+port6 {
				t.Fatalf("\nwanted:\nipv6:ipv6-bare.internal:%s\ngot:\n%s", port6, string(b1))
			}

			r2, err := client.Get("http://ipv6-port.internal/")
			if err != nil {
				t.Fatalf("ipv6 bracketed port request: %v", err)
			}
			b2, _ := io.ReadAll(r2.Body)
			r2.Body.Close()
			if string(b2) != "ipv6:ipv6-port.internal" {
				t.Fatalf("\nwanted:\nipv6:ipv6-port.internal\ngot:\n%s", string(b2))
			}
		}
	})

	t.Run("should honor waypoints on out-of-scope traffic, h2c, and upstream proxy tunnels", func(t *testing.T) {
		t.Parallel()
		sawHost := make(chan string, 4)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawHost <- r.Host
			_, _ = io.WriteString(w, "ok")
		}))
		t.Cleanup(origin.Close)
		originAddr := strings.TrimPrefix(origin.URL, "http://")

		captured := make(chan domain.ProxyRequest, 4)
		proxy, proxyAddr, _ := newWireWaypointProxy(t, WithRequestHandler(func(req domain.ProxyRequest) error {
			captured <- req
			return nil
		}))

		// Put everything out of scope by setting default policy to "out".
		if err := proxy.Scope.SetDefault(domain.ScopeOut); err != nil {
			t.Fatalf("setting scope default out: %v", err)
		}
		if err := proxy.SetWaypointsText(originAddr + " oos.internal:80\n"); err != nil {
			t.Fatalf("setting waypoints: %v", err)
		}

		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr})},
			Timeout:   5 * time.Second,
		}
		resp, err := client.Get("http://oos.internal/skip")
		if err != nil {
			t.Fatalf("out-of-scope request: %v", err)
		}
		resp.Body.Close()
		if gotHost := <-sawHost; gotHost != "oos.internal" {
			t.Fatalf("\nwanted out-of-scope Host oos.internal\ngot:\n%q", gotHost)
		}
		select {
		case req := <-captured:
			t.Fatalf("\nwanted:\nout-of-scope request not captured\ngot:\n%+v", req)
		case <-time.After(100 * time.Millisecond):
		}

		// Upstream proxy tunnel must CONNECT to the resolved Waypoint dial address while preserving Host.
		upstream := upstreamtest.NewHTTP(t)
		store, err := localstore.Open(context.Background(), proxy.ConfigDir)
		if err != nil {
			t.Fatalf("opening localstore: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if _, err := store.AddUpstreamProxy(context.Background(), localstore.UpstreamProxyRecord{
			Name: "up",
			URL:  upstream.URL("http", "", ""),
		}); err != nil {
			t.Fatalf("adding upstream proxy: %v", err)
		}
		proxy.SelectUpstreamProxy("up")

		respUp, err := client.Get("http://oos.internal/via-up")
		if err != nil {
			t.Fatalf("upstream-proxied waypoint request: %v", err)
		}
		respUp.Body.Close()
		if gotHost := <-sawHost; gotHost != "oos.internal" {
			t.Fatalf("\nwanted Host oos.internal through upstream\ngot:\n%q", gotHost)
		}
		targets := upstream.Targets()
		if len(targets) == 0 || targets[len(targets)-1] != originAddr {
			t.Fatalf("\nwanted upstream CONNECT target %q\ngot:\n%+v", originAddr, targets)
		}

		// h2c prior knowledge inside plain CONNECT tunnel.
		proxy.SelectUpstreamProxy("")
		h2cOrigin := newWaypointH2CTestOrigin(t)
		if err := proxy.SetWaypointsText(h2cOrigin.addr + " h2c.internal:80\n"); err != nil {
			t.Fatalf("setting h2c waypoint: %v", err)
		}
		rawConn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
		if err != nil {
			t.Fatalf("dialling proxy: %v", err)
		}
		t.Cleanup(func() { _ = rawConn.Close() })
		_, _ = io.WriteString(rawConn, "CONNECT h2c.internal:80 HTTP/1.1\r\nHost: h2c.internal:80\r\n\r\n")
		br := bufio.NewReader(rawConn)
		connectResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil || connectResp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT for h2c failed: %v %+v", err, connectResp)
		}
		var h2cProtos http.Protocols
		h2cProtos.SetUnencryptedHTTP2(true)
		h2cTransport := &http.Transport{
			Protocols: &h2cProtos,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return &bufferedConn{Conn: rawConn, reader: br}, nil
			},
		}
		h2cClient := &http.Client{Transport: h2cTransport, Timeout: 5 * time.Second}
		h2cResp, err := h2cClient.Get("http://h2c.internal/hello")
		if err != nil {
			t.Fatalf("h2c request: %v", err)
		}
		h2cBody, _ := io.ReadAll(h2cResp.Body)
		h2cResp.Body.Close()
		if string(h2cBody) != "h2c:h2c.internal" {
			t.Fatalf("\nwanted:\nh2c:h2c.internal\ngot:\n%q", string(h2cBody))
		}
	})

	t.Run("should refuse waypoint loops targeting proxy listener on HTTP/1.1, HTTPS, HTTP/2, out-of-scope, raw launch, and launch connection", func(t *testing.T) {
		t.Parallel()
		capturedReq := make(chan domain.ProxyRequest, 8)
		capturedRes := make(chan domain.ProxyResponse, 8)
		proxy, proxyAddr, caPool := newWireWaypointProxy(t,
			WithRequestHandler(func(req domain.ProxyRequest) error { capturedReq <- req; return nil }),
			WithResponseHandler(func(res domain.ProxyResponse) error { capturedRes <- res; return nil }),
		)
		if err := proxy.SetWaypointsText(proxyAddr + " loop.internal\n"); err != nil {
			t.Fatalf("setting loop waypoint: %v", err)
		}

		// 1. Proxied HTTP/1.1 loop -> 502.
		client := &http.Client{
			Transport: &http.Transport{
				Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr}),
				TLSClientConfig: &tls.Config{RootCAs: caPool},
			},
			Timeout: 5 * time.Second,
		}
		resp1, err := client.Get("http://loop.internal/a")
		if err != nil {
			t.Fatalf("HTTP/1.1 loop request: %v", err)
		}
		body1, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusBadGateway || !strings.Contains(string(body1), errLoop.Error()) {
			t.Fatalf("\nwanted:\n502 loop error\ngot:\n%d %q", resp1.StatusCode, string(body1))
		}

		// 2. Proxied HTTPS HTTP/1.1 loop -> 502.
		resp2, err := client.Get("https://loop.internal/b")
		if err != nil {
			t.Fatalf("HTTPS loop request: %v", err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusBadGateway || !strings.Contains(string(body2), errLoop.Error()) {
			t.Fatalf("\nwanted:\n502 loop error on HTTPS\ngot:\n%d %q", resp2.StatusCode, string(body2))
		}

		// 3. Proxied HTTPS HTTP/2 (client offering h2 alone) loop -> 502.
		h2Client := &http.Client{
			Transport: &http.Transport{
				Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr}),
				TLSClientConfig:   &tls.Config{RootCAs: caPool, NextProtos: []string{"h2"}},
				ForceAttemptHTTP2: true,
			},
			Timeout: 5 * time.Second,
		}
		respH2, err := h2Client.Get("https://loop.internal/h2")
		if err != nil {
			t.Fatalf("HTTP/2 loop request: %v", err)
		}
		bodyH2, _ := io.ReadAll(respH2.Body)
		respH2.Body.Close()
		if respH2.StatusCode != http.StatusBadGateway || !strings.Contains(string(bodyH2), errLoop.Error()) {
			t.Fatalf("\nwanted:\n502 loop error on HTTP/2\ngot:\n%d %q", respH2.StatusCode, string(bodyH2))
		}

		// 4. Out-of-scope waypoint loop -> 502 and stores both request and response (no orphaned request).
		if err := proxy.Scope.SetDefault(domain.ScopeOut); err != nil {
			t.Fatalf("setting scope default out: %v", err)
		}
		for len(capturedReq) > 0 {
			<-capturedReq
		}
		for len(capturedRes) > 0 {
			<-capturedRes
		}
		respOOS, err := client.Get("http://loop.internal/oos")
		if err != nil {
			t.Fatalf("out-of-scope loop request: %v", err)
		}
		bodyOOS, _ := io.ReadAll(respOOS.Body)
		respOOS.Body.Close()
		if respOOS.StatusCode != http.StatusBadGateway || !strings.Contains(string(bodyOOS), errLoop.Error()) {
			t.Fatalf("\nwanted:\n502 loop error on out-of-scope request\ngot:\n%d %q", respOOS.StatusCode, string(bodyOOS))
		}
		var oosReq domain.ProxyRequest
		select {
		case oosReq = <-capturedReq:
		case <-time.After(3 * time.Second):
			t.Fatal("\nwanted:\ncaptured loop request\ngot:\ntimeout")
		}
		select {
		case oosRes := <-capturedRes:
			if oosRes.ID != oosReq.ID || oosRes.StatusCode != http.StatusBadGateway {
				t.Fatalf("\nwanted:\ncaptured 502 response for %s\ngot:\n%+v", oosReq.ID, oosRes)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("\nwanted:\ncaptured 502 response for out-of-scope loop (no orphan)\ngot:\ntimeout")
		}

		// 5. Launch connection loop -> errLoop.
		if _, err := proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: "loop.internal", Port: 80, TLS: false},
		}); !errors.Is(err, errLoop) {
			t.Fatalf("\nwanted:\nerrLoop from OpenLaunchConnection\ngot:\n%v", err)
		}

		// 6. Raw launch waypoint loop -> failed launch with 502 loop error response.
		h := startLaunchHarness(t)
		hListenerAddr := net.JoinHostPort(h.proxy.Addr, h.proxy.Port)
		if err := h.proxy.SetWaypointsText(hListenerAddr + " raw-loop.internal\n"); err != nil {
			t.Fatalf("setting raw launch loop waypoint: %v", err)
		}
		rawLoop, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("GET /loop HTTP/1.1\r\nHost: raw-loop.internal\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: "raw-loop.internal", Port: 80, TLS: false},
		})
		if err != nil || rawLoop.Status != domain.LaunchFailed {
			t.Fatalf("\nwanted:\nfailed raw launch on waypoint loop\ngot:\n%+v err=%v", rawLoop, err)
		}
		rawRow, err := h.proxy.TrafficRepo.GetRequestResponseRow(rawLoop.ID)
		if err != nil || rawRow.Response.StatusCode != http.StatusBadGateway {
			t.Fatalf("\nwanted:\n502 response for raw launch waypoint loop\ngot:\nrow=%+v err=%v", rawRow, err)
		}
	})

	t.Run("should preserve Host and TLS SNI on normal launch, raw launch, and keep open launch connection alive after waypoint update", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var seenSNI string
		origin1 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if r.TLS != nil {
				seenSNI = r.TLS.ServerName
			}
			mu.Unlock()
			_, _ = io.WriteString(w, "origin1:"+r.Host)
		}))
		t.Cleanup(origin1.Close)
		origin2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "origin2:"+r.Host)
		}))
		t.Cleanup(origin2.Close)

		addr1 := strings.TrimPrefix(origin1.URL, "https://")
		addr2 := strings.TrimPrefix(origin2.URL, "https://")

		h := startLaunchHarness(t, WithTLS())
		if err := h.proxy.SetWaypointsText(addr1 + " sni-check.internal:443\n"); err != nil {
			t.Fatalf("setting waypoint: %v", err)
		}

		// Normal launch via waypoint preserves Host and TLS SNI.
		normalLaunch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("GET /normal HTTP/1.1\r\nHost: sni-check.internal\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeNormal,
			UseHTTPS:    true,
		})
		if err != nil || normalLaunch.Status != domain.LaunchCompleted {
			t.Fatalf("\nwanted:\ncompleted normal launch\ngot:\n%+v err=%v", normalLaunch, err)
		}
		mu.Lock()
		gotNormalSNI := seenSNI
		seenSNI = ""
		mu.Unlock()
		if gotNormalSNI != "sni-check.internal" {
			t.Fatalf("\nwanted:\nnormal launch SNI sni-check.internal\ngot:\n%q", gotNormalSNI)
		}
		normalRow, err := h.proxy.TrafficRepo.GetRequestResponseRow(normalLaunch.ID)
		if err != nil || !strings.Contains(string(normalRow.Response.Raw), "origin1:sni-check.internal") {
			t.Fatalf("\nwanted:\nnormal launch response origin1:sni-check.internal\ngot:\n%s (err=%v)", string(normalRow.Response.Raw), err)
		}

		// Raw launch via waypoint preserves original target hostname as SNI.
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("GET /raw HTTP/1.1\r\nHost: sni-check.internal\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: "sni-check.internal", Port: 443, TLS: true},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("raw TLS launch\nwanted:\ncompleted\ngot:\n%+v err=%v", launch, err)
		}
		mu.Lock()
		gotSNI := seenSNI
		mu.Unlock()
		if gotSNI != "sni-check.internal" {
			t.Fatalf("\nwanted:\nraw launch SNI sni-check.internal\ngot:\n%q", gotSNI)
		}

		// Open launch connection to origin1, then update waypoint to origin2:
		// open connection must stay alive and keep talking to origin1.
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{Host: "sni-check.internal", Port: 443, TLS: true},
		})
		if err != nil {
			t.Fatalf("OpenLaunchConnection: %v", err)
		}
		if err := h.proxy.SetWaypointsText(addr2 + " sni-check.internal:443\n"); err != nil {
			t.Fatalf("updating waypoint: %v", err)
		}

		connID := lc.ID
		reused, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:          []byte("GET /pinned HTTP/1.1\r\nHost: sni-check.internal\r\n\r\n"),
			LaunchpadID:  h.launchpadID,
			Mode:         domain.LaunchModeRaw,
			ConnectionID: &connID,
		})
		if err != nil || reused.Status != domain.LaunchCompleted {
			t.Fatalf("reused launch connection after waypoint update\nwanted:\ncompleted\ngot:\n%+v err=%v", reused, err)
		}
		row, err := h.proxy.TrafficRepo.GetRequestResponseRow(reused.ID)
		if err != nil {
			t.Fatalf("reading reused pair: %v", err)
		}
		if !strings.Contains(string(row.Response.Raw), "origin1:sni-check.internal") {
			t.Fatalf("\nwanted open launch connection to remain on origin1\ngot:\n%s", string(row.Response.Raw))
		}
	})

	t.Run("should preserve Host on WebSocket upgrade and keep open WebSocket alive after waypoint update", func(t *testing.T) {
		t.Parallel()
		sawUpgradeHost := make(chan string, 1)
		wsOrigin, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening ws origin: %v", err)
		}
		t.Cleanup(func() { _ = wsOrigin.Close() })
		go func() {
			conn, err := wsOrigin.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			br := bufio.NewReader(conn)
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			sawUpgradeHost <- req.Host
			// Answer minimal 101 Switching Protocols, read one masked client text frame,
			// and reply with a valid unmasked server text frame ("hi").
			_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
			inFrame := make([]byte, 8)
			if _, err := io.ReadFull(br, inFrame); err != nil {
				return
			}
			_, _ = conn.Write([]byte{0x81, 0x02, 'h', 'i'})
		}()

		proxy, proxyAddr, _ := newWireWaypointProxy(t)
		if err := proxy.SetWaypointsText(wsOrigin.Addr().String() + " ws.internal:80\n"); err != nil {
			t.Fatalf("setting ws waypoint: %v", err)
		}

		clientConn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
		if err != nil {
			t.Fatalf("dialling proxy: %v", err)
		}
		t.Cleanup(func() { _ = clientConn.Close() })

		_, _ = io.WriteString(clientConn, "GET http://ws.internal/socket HTTP/1.1\r\nHost: ws.internal\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		br := bufio.NewReader(clientConn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("ws upgrade\nwanted:\n101\ngot:\n%v %+v", err, resp)
		}
		if gotHost := <-sawUpgradeHost; gotHost != "ws.internal" {
			t.Fatalf("\nwanted ws upgrade Host ws.internal\ngot:\n%q", gotHost)
		}

		// Clear waypoints while the upgraded socket is open; existing socket must keep relaying.
		if err := proxy.SetWaypointsText(""); err != nil {
			t.Fatalf("clearing waypoints: %v", err)
		}
		// Send a valid masked client text frame ("hi") and read the unmasked server reply ("hi").
		frame := []byte{0x81, 0x82, 0x00, 0x00, 0x00, 0x00, 'h', 'i'}
		if _, err := clientConn.Write(frame); err != nil {
			t.Fatalf("writing ws frame after waypoint update: %v", err)
		}
		_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		reply := make([]byte, 4)
		if _, err := io.ReadFull(br, reply); err != nil {
			t.Fatalf("reading echoed ws frame after waypoint update: %v", err)
		}
		if string(reply[2:]) != "hi" {
			t.Fatalf("\nwanted:\nhi\ngot:\n%q", string(reply[2:]))
		}
	})
}

type waypointH2CTestOrigin struct {
	addr string
}

func newWaypointH2CTestOrigin(t *testing.T) *waypointH2CTestOrigin {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening h2c origin: %v", err)
	}
	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Protocols: &protos,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "h2c:"+r.Host)
		}),
	}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	return &waypointH2CTestOrigin{addr: ln.Addr().String()}
}
