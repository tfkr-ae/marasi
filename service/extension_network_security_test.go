package service

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/internal/upstreamtest"
)

func startServiceFakeDNS(t *testing.T, lookup func(qname string, qtype uint16) []netip.Addr) *net.Resolver {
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
			off := 12
			var labels []string
			for off < n {
				l := int(req[off])
				off++
				if l == 0 || off+l > n {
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
					answers = append(answers, 0xc0, 0x0c)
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
			resp = append(resp, req[0], req[1])
			resp = append(resp, 0x81, 0x80)
			resp = append(resp, req[4], req[5])
			resp = binary.BigEndian.AppendUint16(resp, anCount)
			resp = append(resp, 0, 0, 0, 0)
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

func startLiveControlListener(t *testing.T, server *Server, host string, port uint16) (string, func()) {
	t.Helper()
	control := server.EnableControlAddress("", nil, io.Discard)
	var access ControlAccess
	if host == "0.0.0.0" || host == "::" {
		// Explicit --no-password consent for wildcard bind in test.
		access.Password = RemovePassword()
	}
	status, err := control.Start(context.Background(), ListenerSettings{Address: &host, Port: &port}, access)
	if err != nil {
		t.Fatalf("starting control listener on %s:%d: %v", host, port, err)
	}
	if status.ControlListener == nil {
		t.Fatal("\nwanted:\nnon-nil ControlListener address\ngot:\nnil")
	}
	cleanup := func() {
		_ = control.Shutdown(context.Background())
	}
	t.Cleanup(cleanup)
	return *status.ControlListener, cleanup
}

func TestExtensionNetwork_PermissionsCapCallbackAndLoopGuardsE2E(t *testing.T) {
	t.Parallel()

	t.Run("should enforce network permission, Hooks VM send() rejection, send_async 32-cap, callback budget, and dual error logging through live proxy", func(t *testing.T) {
		server, lifecycle, proxyAddr, _ := startHooksPipelineHarness(t, false)
		client := proxyHTTPClient(t, proxyAddr, nil, false)

		releaseHold := make(chan struct{})
		var holdCount atomic.Int32
		allHeld := make(chan struct{})
		var heldOnce sync.Once
		var leakedChainHeader atomic.Bool

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(core.ExtensionChainHeader) != "" || r.Header.Get("x-extension-id") != "" {
				leakedChainHeader.Store(true)
			}
			switch r.URL.Path {
			case "/hold":
				if holdCount.Add(1) == extensions.MaxConcurrentAsyncRequests {
					heldOnce.Do(func() { close(allHeld) })
				}
				<-releaseHold
				_, _ = io.WriteString(w, "held-ok")
			default:
				_, _ = io.WriteString(w, "origin-ok:"+r.URL.Path)
			}
		}))
		defer origin.Close()

		// Extension without network permission -> rejected.
		noNet := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/e2e-no-net",
				"name": "No Net",
				"version": "1.0.0",
				"permissions": []
			}`,
			"index.json": `{"hooks": [], "routes": {"ping": {"readonly": false}}}`,
			"routes.lua": `return { ping = function() return marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `/ok"):send() end }`,
		})
		resp := callExtensionFn(t, server, noNet.ID.String(), "ping", `{}`)
		if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "network") {
			t.Fatalf("\nwanted:\n400 permission denied for network\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// Extension with hooks:read + network.
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/e2e-net-cap",
				"name": "Net Cap",
				"version": "1.0.0",
				"permissions": ["hooks:read", "network"]
			}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"fire_hold": {"readonly": false},
					"cb_error": {"readonly": false},
					"cb_budget": {"readonly": false},
					"inspect": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		if req:url():path() == "/trigger-hook-send" then
			local ok, err = pcall(function()
				marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `/ok"):send()
			end)
			marasi:state():set("hook_send_ok", ok)
			marasi:state():set("hook_send_err", tostring(err))
		end
	end,
}
`,
			"routes.lua": `
return {
	fire_hold = function(input)
		for i = 1, (input.n or 1) do
			marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `/hold"):send_async(function(res, err)
				assert(err == nil, tostring(err))
				marasi:state():incr("held_done", 1)
			end)
		end
		return { fired = input.n or 1 }
	end,
	cb_error = function()
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `/err"):send_async(function()
			error("e2e_callback_boom")
		end)
		return { ok = true }
	end,
	cb_budget = function()
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `/budget"):send_async(function()
			while true do end
		end)
		return { ok = true }
	end,
	inspect = {
		readonly = true,
		handler = function()
			return {
				hook_send_ok = marasi:state():get("hook_send_ok"),
				hook_send_err = marasi:state():get("hook_send_err"),
				held_done = marasi:state():get("held_done") or 0,
			}
		end,
	},
}
`,
		})

		// 1. Trigger Hooks VM blocking send() -> refused.
		r, err := client.Get(origin.URL + "/trigger-hook-send")
		if err != nil {
			t.Fatalf("GET /trigger-hook-send: %v", err)
		}
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()

		inspectResp := callExtensionFn(t, server, ext.ID.String(), "inspect", `{}`)
		var state map[string]any
		decodeResponse(t, inspectResp, &state)
		if state["hook_send_ok"] != false || !strings.Contains(fmt.Sprint(state["hook_send_err"]), "Routes VM") {
			t.Fatalf("\nwanted:\nHooks VM send() refused\ngot:\n%#v", state)
		}

		// 2. Fire 32 concurrent send_async requests; 33rd must raise Lua error.
		if resp := callExtensionFn(t, server, ext.ID.String(), "fire_hold", `{"n":32}`); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK from fire_hold 32\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		select {
		case <-allHeld:
		case <-time.After(10 * time.Second):
			t.Fatalf("\nwanted:\n32 in-flight held requests\ngot:\n%d", holdCount.Load())
		}
		if resp := callExtensionFn(t, server, ext.ID.String(), "fire_hold", `{"n":1}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "32") {
			t.Fatalf("\nwanted:\n400 Lua error above 32 cap\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		close(releaseHold)

		// Wait for all 32 callbacks to complete.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var st map[string]any
			decodeResponse(t, callExtensionFn(t, server, ext.ID.String(), "inspect", `{}`), &st)
			if st["held_done"] == float64(32) {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		decodeResponse(t, callExtensionFn(t, server, ext.ID.String(), "inspect", `{}`), &state)
		if state["held_done"] != float64(32) {
			t.Fatalf("\nwanted:\n32 completed held_done\ngot:\n%#v", state)
		}

		// Wait for all 32 send_async goroutines to finish before lowering the
		// routes budget for cb_budget.
		var extRT *extensions.Runtime
		for _, rt := range lifecycle.proxy.LoadedExtensions() {
			if rt.Data.ID == ext.ID {
				extRT = rt
				break
			}
		}
		if extRT == nil {
			t.Fatalf("\nwanted:\nloaded extension runtime %s\ngot:\nnil", ext.ID)
		}
		extRT.WaitExecution()

		// 3. Callback Lua error + callback budget timeout -> routed to both extension.log and Proxy logs.
		if resp := callExtensionFn(t, server, ext.ID.String(), "cb_error", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK from cb_error\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		extRT.WaitExecution()

		extRT.SetRoutesBudget(100 * time.Millisecond)
		if resp := callExtensionFn(t, server, ext.ID.String(), "cb_budget", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK from cb_budget\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		extRT.WaitExecution()

		// Check GET /extensions/{id}/logs.
		logsResp := requestControlAPI(server, http.MethodGet, "/extensions/"+ext.ID.String()+"/logs", "")
		if logsResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}/logs: %d %s", logsResp.Code, logsResp.Body.String())
		}
		logsBody := logsResp.Body.String()
		if !strings.Contains(logsBody, "e2e_callback_boom") || !strings.Contains(logsBody, "deadline") {
			t.Fatalf("\nwanted:\nboth e2e_callback_boom and deadline in extension.log\ngot:\n%s", logsBody)
		}

		// Check Proxy logs (GET /logs), polling briefly for the async DB writer.
		var proxyLogsBody string
		logDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(logDeadline) {
			proxyLogsResp := requestControlAPI(server, http.MethodGet, "/logs", "")
			if proxyLogsResp.Code != http.StatusOK {
				t.Fatalf("GET /logs: %d %s", proxyLogsResp.Code, proxyLogsResp.Body.String())
			}
			proxyLogsBody = proxyLogsResp.Body.String()
			if strings.Contains(proxyLogsBody, "e2e_callback_boom") && strings.Contains(proxyLogsBody, "deadline") {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !strings.Contains(proxyLogsBody, "e2e_callback_boom") || !strings.Contains(proxyLogsBody, "deadline") {
			t.Fatalf("\nwanted:\nboth e2e_callback_boom and deadline in Proxy logs\ngot:\n%s", proxyLogsBody)
		}
		if leakedChainHeader.Load() {
			t.Fatal("\nwanted:\nno internal extension sender-chain or x-extension-id header leaked to origin\ngot:\nheader leaked")
		}
	})

	t.Run("should stop A->B->A recursion loops and enforce depth-4 cutoff across live proxy traffic", func(t *testing.T) {
		server, lifecycle, proxyAddr, _ := startHooksPipelineHarness(t, false)
		client := proxyHTTPClient(t, proxyAddr, nil, false)

		var originPathsMu sync.Mutex
		var originPaths []string
		var leakedHeader atomic.Bool
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(core.ExtensionChainHeader) != "" || r.Header.Get("x-extension-id") != "" {
				leakedHeader.Store(true)
			}
			originPathsMu.Lock()
			originPaths = append(originPaths, r.URL.Path)
			originPathsMu.Unlock()
			_, _ = io.WriteString(w, "ok:"+r.URL.Path)
		}))
		defer origin.Close()

		// Install 5 extensions (A, B, C, D, E):
		// - For /loop: A triggers B, B tries to trigger A -> A is skipped on [A, B], loop stops cleanly!
		// - For /chain: A -> B -> C -> D (depth 4 allowed) -> E tries depth 5 -> refused!
		makeHopExt := func(pkgID, triggerPath, nextPath string) extensionInstallationDetail {
			t.Helper()
			return installAndApprovePackage(t, server, map[string]string{
				"manifest.json": fmt.Sprintf(`{
					"id": %q,
					"name": %q,
					"version": "1.0.0",
					"permissions": ["hooks:read", "network"]
				}`, pkgID, pkgID),
				"index.json": `{"hooks": ["request"], "routes": {"stats": {"readonly": true}}}`,
				"hooks.lua": fmt.Sprintf(`
return {
	request = function(req)
		local p = req:url():path()
		marasi:state():incr("seen_" .. p, 1)
		if p == %q then
			local ok, err = pcall(function()
				marasi:request_builder():set_method("GET"):set_url(%q):send_async()
			end)
			if not ok then
				marasi:state():set("last_err", tostring(err))
			end
		end
	end,
}
`, triggerPath, origin.URL+nextPath),
				"routes.lua": `
return {
	stats = {
		readonly = true,
		handler = function()
			return {
				last_err = marasi:state():get("last_err"),
				keys = marasi:state():keys(),
				seen_loop_start = marasi:state():get("seen_/loop-start") or 0,
				seen_from_a = marasi:state():get("seen_/from-a") or 0,
				seen_from_b = marasi:state():get("seen_/from-b") or 0,
				seen_hop0 = marasi:state():get("seen_/hop0") or 0,
				seen_hop1 = marasi:state():get("seen_/hop1") or 0,
				seen_hop2 = marasi:state():get("seen_/hop2") or 0,
				seen_hop3 = marasi:state():get("seen_/hop3") or 0,
				seen_hop4 = marasi:state():get("seen_/hop4") or 0,
				seen_hop5 = marasi:state():get("seen_/hop5") or 0,
			}
		end,
	},
}
`,
			})
		}

		// 1. A -> B -> A loop guard test.
		loopA := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/loop-a","name":"Loop A","version":"1.0.0","permissions":["hooks:read","network"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"stats":{"readonly":true}}}`,
			"hooks.lua": fmt.Sprintf(`
return {
	request = function(req)
		local p = req:url():path()
		if p == "/loop-start" or p == "/from-b" then
			marasi:state():incr("a_triggers", 1)
			marasi:request_builder():set_method("GET"):set_url(%q):send_async()
		end
	end,
}
`, origin.URL+"/from-a"),
			"routes.lua": `return { stats = { readonly = true, handler = function() return { a_triggers = marasi:state():get("a_triggers") or 0 } end } }`,
		})
		loopB := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/loop-b","name":"Loop B","version":"1.0.0","permissions":["hooks:read","network"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"stats":{"readonly":true}}}`,
			"hooks.lua": fmt.Sprintf(`
return {
	request = function(req)
		local p = req:url():path()
		if p == "/from-a" then
			marasi:state():incr("b_triggers", 1)
			marasi:request_builder():set_method("GET"):set_url(%q):send_async()
		end
	end,
}
`, origin.URL+"/from-b"),
			"routes.lua": `return { stats = { readonly = true, handler = function() return { b_triggers = marasi:state():get("b_triggers") or 0 } end } }`,
		})

		r, err := client.Get(origin.URL + "/loop-start")
		if err != nil {
			t.Fatalf("GET /loop-start: %v", err)
		}
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()

		// Wait for A and B async requests to settle.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			originPathsMu.Lock()
			hasFromB := false
			for _, p := range originPaths {
				if p == "/from-b" {
					hasFromB = true
				}
			}
			originPathsMu.Unlock()
			if hasFromB {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		for _, rt := range lifecycle.proxy.LoadedExtensions() {
			rt.WaitExecution()
		}

		var aStats, bStats map[string]any
		decodeResponse(t, callExtensionFn(t, server, loopA.ID.String(), "stats", `{}`), &aStats)
		decodeResponse(t, callExtensionFn(t, server, loopB.ID.String(), "stats", `{}`), &bStats)
		if aStats["a_triggers"] != float64(1) || bStats["b_triggers"] != float64(1) {
			t.Fatalf("\nwanted:\nA triggered once, B triggered once (A skipped on /from-b)\ngot:\nA=%#v B=%#v", aStats, bStats)
		}

		// 2. Depth-4 cutoff across 5 distinct extensions: hop0 -> hop1(depth 1) -> hop2(depth 2) -> hop3(depth 3) -> hop4(depth 4) -> hop5(depth 5 REFUSED!).
		_ = makeHopExt("tfkr/hop-1", "/hop0", "/hop1")
		_ = makeHopExt("tfkr/hop-2", "/hop1", "/hop2")
		_ = makeHopExt("tfkr/hop-3", "/hop2", "/hop3")
		_ = makeHopExt("tfkr/hop-4", "/hop3", "/hop4")
		hop5 := makeHopExt("tfkr/hop-5", "/hop4", "/hop5")

		r2, err := client.Get(origin.URL + "/hop0")
		if err != nil {
			t.Fatalf("GET /hop0: %v", err)
		}
		_, _ = io.ReadAll(r2.Body)
		_ = r2.Body.Close()

		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var st map[string]any
			decodeResponse(t, callExtensionFn(t, server, hop5.ID.String(), "stats", `{}`), &st)
			if st["last_err"] != nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		for _, rt := range lifecycle.proxy.LoadedExtensions() {
			rt.WaitExecution()
		}

		var hop5Stats map[string]any
		decodeResponse(t, callExtensionFn(t, server, hop5.ID.String(), "stats", `{}`), &hop5Stats)
		if !strings.Contains(fmt.Sprint(hop5Stats["last_err"]), "chain depth") {
			t.Fatalf("\nwanted:\ndepth-4 cutoff error on hop 5\ngot:\n%#v", hop5Stats)
		}
		originPathsMu.Lock()
		for _, p := range originPaths {
			if p == "/hop5" {
				originPathsMu.Unlock()
				t.Fatal("\nwanted:\n/hop5 blocked before reaching origin (depth 5 > 4)\ngot:\n/hop5 reached origin")
			}
		}
		originPathsMu.Unlock()
		if leakedHeader.Load() {
			t.Fatal("\nwanted:\nno internal sender-chain header leaked to origin\ngot:\nheader leaked")
		}
	})
}

func TestExtensionNetwork_ControlListenerBlockingE2E(t *testing.T) {
	t.Parallel()

	t.Run("should allow other loopback ports while blocking Control listener across direct, DNS-rebound, IPv4-mapped IPv6, and Launchpad launches", func(t *testing.T) {
		server, lifecycle, _, _ := startHooksPipelineHarness(t, false)
		ctrlAddr, _ := startLiveControlListener(t, server, "127.0.0.1", 0)
		_, ctrlPortStr, _ := net.SplitHostPort(ctrlAddr)
		ctrlPort, _ := strconv.Atoi(ctrlPortStr)

		// Another loopback app on a different port must remain reachable!
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "local-app:"+r.URL.Path)
		}))
		defer app.Close()
		_, appPortStr, _ := net.SplitHostPort(strings.TrimPrefix(app.URL, "http://"))

		// Fake UDP DNS server for DNS-rebound and IPv4-mapped IPv6 AAAA records.
		lifecycle.proxy.SetOriginResolver(startServiceFakeDNS(t, func(qname string, qtype uint16) []netip.Addr {
			switch qname {
			case "rebind.test":
				if qtype == 1 {
					return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
				}
			case "rebind-v6.test":
				if qtype == 28 {
					return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}
				}
			}
			return nil
		}))

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/ctrl-block-test",
				"name": "Control Block Test",
				"version": "1.0.0",
				"permissions": ["network", "launchpad:read", "launchpad:write"]
			}`,
			"index.json": `{
				"hooks": [],
				"routes": {
					"fetch": {"readonly": false},
					"launch_ctrl": {"readonly": false}
				}
			}`,
			"routes.lua": `
return {
	fetch = function(input)
		local res, err = marasi:request_builder():set_method("GET"):set_url(input.url):send()
		if err ~= nil then
			return { status = 0, body = "", err = tostring(err) }
		end
		return { status = res:status_code(), body = res:body(), err = "" }
	end,
	launch_ctrl = function(input)
		local lp = marasi:launchpad():create("ctrl-probe", "")
		local out = marasi:launchpad():launch(lp.id, {
			raw = "GET /service/status HTTP/1.1\r\nHost: " .. input.host .. "\r\n\r\n",
			mode = input.mode or "normal",
			target = { host = input.target_host, port = input.port, tls = false },
		})
		return { launch_id = out.launch_id, status = out.status }
	end,
}
`,
		})

		// 1. Other loopback port is reachable (both direct IP and DNS-resolved loopback).
		for _, allowedURL := range []string{
			app.URL + "/ok",
			"http://rebind.test:" + appPortStr + "/via-dns",
		} {
			resp := callExtensionFn(t, server, ext.ID.String(), "fetch", fmt.Sprintf(`{"url":%q}`, allowedURL))
			if resp.Code != http.StatusOK {
				t.Fatalf("fetch %s: %d %s", allowedURL, resp.Code, resp.Body.String())
			}
			var got map[string]any
			decodeResponse(t, resp, &got)
			if got["status"] != float64(200) || !strings.HasPrefix(fmt.Sprint(got["body"]), "local-app:") {
				t.Fatalf("fetch %s\nwanted:\n200 local-app:*\ngot:\n%#v", allowedURL, got)
			}
		}

		// 2. Control listener is blocked via direct IPv4, localhost, DNS rebinding, and IPv4-mapped IPv6!
		for _, blockedURL := range []string{
			"http://" + ctrlAddr + "/service/status",
			"http://localhost:" + ctrlPortStr + "/service/status",
			"http://rebind.test:" + ctrlPortStr + "/service/status",
			"http://[::ffff:127.0.0.1]:" + ctrlPortStr + "/service/status",
			"http://rebind-v6.test:" + ctrlPortStr + "/service/status",
		} {
			resp := callExtensionFn(t, server, ext.ID.String(), "fetch", fmt.Sprintf(`{"url":%q}`, blockedURL))
			if resp.Code != http.StatusOK {
				t.Fatalf("fetch %s: %d %s", blockedURL, resp.Code, resp.Body.String())
			}
			var got map[string]any
			decodeResponse(t, resp, &got)
			// Proxy answers with 502 naming control listener block (never 200 status JSON!).
			if got["status"] == float64(200) || strings.Contains(fmt.Sprint(got["body"]), `"project_token"`) {
				t.Fatalf("blocked URL %s\nwanted:\nblocked before Control listener\ngot:\n%#v", blockedURL, got)
			}
			if got["status"] != float64(502) || !strings.Contains(fmt.Sprint(got["body"]), "control listener") {
				t.Fatalf("blocked URL %s\nwanted:\n502 control listener block\ngot:\n%#v", blockedURL, got)
			}
		}

		// 3. Lua-triggered Launchpad launches (both normal and raw mode) targeting Control listener are blocked!
		for _, mode := range []string{"normal", "raw"} {
			resp := callExtensionFn(t, server, ext.ID.String(), "launch_ctrl",
				fmt.Sprintf(`{"mode":%q,"host":%q,"target_host":"127.0.0.1","port":%d}`, mode, ctrlAddr, ctrlPort))
			if resp.Code != http.StatusOK {
				t.Fatalf("launch_ctrl (%s): %d %s", mode, resp.Code, resp.Body.String())
			}
			var launchOut map[string]any
			decodeResponse(t, resp, &launchOut)
			launchID := fmt.Sprint(launchOut["launch_id"])
			parsedID := uuid.MustParse(launchID)

			deadline := time.Now().Add(5 * time.Second)
			var final domain.Launch
			for time.Now().Before(deadline) {
				var err error
				final, err = lifecycle.proxy.GetLaunch(parsedID)
				if err == nil && final.Status != domain.LaunchPending {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if final.Status == domain.LaunchPending {
				t.Fatalf("launch_ctrl (%s)\nwanted:\nterminal launch status\ngot:\npending", mode)
			}
			detail := awaitTrafficDetail(t, server, launchID, func(d map[string]any) bool {
				return d["response"] != nil
			})
			resMap, _ := detail["response"].(map[string]any)
			if resMap["status_code"] == float64(200) {
				t.Fatalf("launch_ctrl (%s)\nwanted:\nblocked before Control listener\ngot:\n%#v", mode, detail)
			}
			rawDecoded, err := base64.StdEncoding.DecodeString(fmt.Sprint(resMap["raw"]))
			if err != nil {
				t.Fatalf("decoding response raw (%s): %v", mode, err)
			}
			if !strings.Contains(string(rawDecoded), "control listener") {
				t.Fatalf("launch_ctrl (%s)\nwanted:\ncontrol listener block in response\ngot:\n%q", mode, string(rawDecoded))
			}
		}
	})

	t.Run("should block Control listener when bound to wildcard 0.0.0.0", func(t *testing.T) {
		server, _, _, _ := startHooksPipelineHarness(t, false)
		ctrlAddr, _ := startLiveControlListener(t, server, "0.0.0.0", 0)
		_, ctrlPortStr, _ := net.SplitHostPort(ctrlAddr)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/wild-block","name":"Wild Block","version":"1.0.0","permissions":["network"]}`,
			"index.json":    `{"hooks":[],"routes":{"fetch":{"readonly":false}}}`,
			"routes.lua": `
return {
	fetch = function(input)
		local res, err = marasi:request_builder():set_method("GET"):set_url(input.url):send()
		if err ~= nil then return { status = 0, body = "", err = tostring(err) } end
		return { status = res:status_code(), body = res:body(), err = "" }
	end,
}
`,
		})

		for _, blockedURL := range []string{
			"http://127.0.0.1:" + ctrlPortStr + "/service/status",
			"http://[::ffff:127.0.0.1]:" + ctrlPortStr + "/service/status",
		} {
			resp := callExtensionFn(t, server, ext.ID.String(), "fetch", fmt.Sprintf(`{"url":%q}`, blockedURL))
			var got map[string]any
			decodeResponse(t, resp, &got)
			if got["status"] != float64(502) || !strings.Contains(fmt.Sprint(got["body"]), "control listener") {
				t.Fatalf("wildcard blocked URL %s\nwanted:\n502 control listener block\ngot:\n%#v", blockedURL, got)
			}
		}
	})

	t.Run("should block Control listener pre-dial when routing through an Upstream proxy while allowing other loopback ports", func(t *testing.T) {
		svc := newUpstreamProxyService(t)
		ctrlAddr, _ := startLiveControlListener(t, svc.server, "127.0.0.1", 0)
		_, ctrlPortStr, _ := net.SplitHostPort(ctrlAddr)

		up := upstreamtest.NewHTTP(t)
		svc.proxy.SetOriginResolver(startServiceFakeDNS(t, func(qname string, qtype uint16) []netip.Addr {
			if qname == "rebind-up.test" && qtype == 1 {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
			}
			return nil
		}))

		// Configure and select the upstream proxy via Control API.
		code, body := svc.call(t, http.MethodPost, "/upstream-proxy", fmt.Sprintf(
			`{"name":"corp","url":%q}`, "http://"+up.Addr))
		if code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("POST /upstream-proxy: %d %s", code, body)
		}
		code, body = svc.call(t, http.MethodPut, "/upstream-proxy-selection", `{"name":"corp"}`)
		if code != http.StatusOK {
			t.Fatalf("PUT /upstream-proxy-selection: %d %s", code, body)
		}

		ext := installAndApprovePackage(t, svc.server, map[string]string{
			"manifest.json": `{"id":"tfkr/up-ctrl-block","name":"Upstream Block","version":"1.0.0","permissions":["network"]}`,
			"index.json":    `{"hooks":[],"routes":{"fetch":{"readonly":false}}}`,
			"routes.lua": `
return {
	fetch = function(input)
		local res, err = marasi:request_builder():set_method("GET"):set_url(input.url):send()
		if err ~= nil then return { status = 0, body = "", err = tostring(err) } end
		return { status = res:status_code(), body = res:body(), err = "" }
	end,
}
`,
		})

		// 1. Control listener target blocked BEFORE touching the upstream proxy.
		for _, blockedURL := range []string{
			"http://" + ctrlAddr + "/service/status",
			"http://localhost:" + ctrlPortStr + "/service/status",
			"http://[::ffff:127.0.0.1]:" + ctrlPortStr + "/service/status",
			"http://rebind-up.test:" + ctrlPortStr + "/service/status",
		} {
			resp := callExtensionFn(t, svc.server, ext.ID.String(), "fetch", fmt.Sprintf(`{"url":%q}`, blockedURL))
			var got map[string]any
			decodeResponse(t, resp, &got)
			if got["status"] != float64(502) || !strings.Contains(fmt.Sprint(got["body"]), "control listener") {
				t.Fatalf("upstream blocked URL %s\nwanted:\n502 control listener block\ngot:\n%#v", blockedURL, got)
			}
		}
		if len(up.Tunnels()) != 0 {
			t.Fatalf("\nwanted:\n0 upstream proxy tunnels opened for blocked control listener targets\ngot:\n%v", up.Tunnels())
		}

		// 2. Other loopback port (svc.origin) succeeds through the upstream proxy!
		resp := callExtensionFn(t, svc.server, ext.ID.String(), "fetch", fmt.Sprintf(`{"url":%q}`, svc.origin.URL+"/via-upstream"))
		var got map[string]any
		decodeResponse(t, resp, &got)
		if got["status"] != float64(200) || got["body"] != "origin /via-upstream" {
			t.Fatalf("\nwanted:\n200 origin /via-upstream via upstream proxy\ngot:\n%#v", got)
		}
		if len(up.Tunnels()) == 0 {
			t.Fatal("\nwanted:\nother loopback target routed through upstream proxy\ngot:\n0 tunnels")
		}
	})
}
