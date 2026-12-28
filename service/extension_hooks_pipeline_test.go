package service

import (
	"bufio"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func startHooksPipelineHarness(t *testing.T, enableTLS bool) (*Server, *ProjectLifecycle, string, *eventSubscriber) {
	t.Helper()
	server, lifecycle, _, _ := newProjectOpenServer(t)
	opts := []func(*marasi.Proxy) error{
		marasi.WithBasePipeline(),
		marasi.WithDefaultModifierPipeline(),
		marasi.WithRequestHandler(server.HandleRequest),
		marasi.WithResponseHandler(server.HandleResponse),
		marasi.WithWebSocketOpenHandler(server.HandleWebSocketOpen),
		marasi.WithWebSocketMessageHandler(server.HandleWebSocketMessage),
		marasi.WithWebSocketCloseHandler(server.HandleWebSocketClose),
		marasi.WithStreamMessageHandler(server.HandleStreamMessage),
	}
	if enableTLS {
		opts = append(opts, marasi.WithTLS())
	}
	if err := lifecycle.proxy.WithOptions(opts...); err != nil {
		t.Fatalf("configuring proxy pipeline: %v", err)
	}
	listener := serveProjectProxy(t, lifecycle.proxy)
	sub := server.events.subscribe()
	t.Cleanup(func() { server.events.unsubscribe(sub) })
	return server, lifecycle, listener.Addr().String(), sub
}

func proxyHTTPClient(t *testing.T, proxyAddr string, caCert *x509.Certificate, forceH2 bool) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		t.Fatalf("parsing proxy URL: %v", err)
	}
	tr := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		ForceAttemptHTTP2: forceH2,
	}
	if caCert != nil {
		pool := x509.NewCertPool()
		pool.AddCert(caCert)
		tlsCfg := &tls.Config{RootCAs: pool}
		if forceH2 {
			tlsCfg.NextProtos = []string{"h2"}
		}
		tr.TLSClientConfig = tlsCfg
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func awaitTrafficEvent(t *testing.T, sub *eventSubscriber, eventName string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-sub.events:
			if !ok {
				t.Fatalf("event subscriber closed while waiting for %s", eventName)
			}
			if ev.name != eventName {
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal(ev.data, &payload); err != nil {
				t.Fatalf("decoding %s event: %v", eventName, err)
			}
			if match == nil || match(payload) {
				return payload
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s event", eventName)
		}
	}
}

func awaitTrafficDetail(t *testing.T, server *Server, pairID string, ready func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp := requestControlAPI(server, http.MethodGet, "/traffic/"+pairID, "")
		if resp.Code == http.StatusOK {
			var detail map[string]any
			if err := json.Unmarshal(resp.Body.Bytes(), &detail); err == nil {
				if ready == nil || ready(detail) {
					return detail
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for traffic detail %s", pairID)
	return nil
}

func TestHooksPipeline_HTTP1_ReadWriteHighlightsRevocationAndTimeouts(t *testing.T) {
	t.Parallel()

	t.Run("should enforce wire immutability, handle revocation, package_id metadata, and atomic capture highlights + SSE under hooks:read", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Origin-Path", r.URL.Path)
			w.Header().Set("X-Origin-Saw-Mutated", r.Header.Get("X-Mutated"))
			_, _ = w.Write([]byte("origin:" + r.URL.Path))
		}))
		defer origin.Close()

		server, _, proxyAddr, sub := startHooksPipelineHarness(t, false)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/h1-reader","name":"H1 Reader Display","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request","response"],"routes":{"status":{"readonly":true}}}`,
			"hooks.lua": `
local stashed_req, stashed_hdr, stashed_url
return {
	request = function(req)
		if stashed_req then
			local ok1 = pcall(function() stashed_req:method() end)
			local ok2 = pcall(function() stashed_hdr:get("Host") end)
			local ok3 = pcall(function() stashed_url:path() end)
			marasi:state():set("revoked_ok", (not ok1) and (not ok2) and (not ok3))
		else
			stashed_req = req
			stashed_hdr = req:headers()
			stashed_url = req:url()
		end

		-- Wire mutators and sleep must be denied under hooks:read.
		local ok_hdr = pcall(function() req:headers():set("X-Mutated", "bad") end)
		local ok_url = pcall(function() req:url():set_path("/bad") end)
		local ok_drop = pcall(function() req:drop() end)
		local ok_sleep = pcall(function() marasi.utils.sleep(1) end)
		marasi:state():set("denied_ok", (not ok_hdr) and (not ok_url) and (not ok_drop) and (not ok_sleep))

		req:set_metadata({ req_path = req:path() })
		req:set_highlight(3)
	end,
	response = function(res)
		res:set_metadata({ res_status = res:status_code() })
		local p = res:headers():get("X-Origin-Path")
		if p == "/upgrade-hl" then
			res:set_highlight(6)
		elseif p == "/clear-hl" then
			res:set_highlight(nil)
		end
	end,
}
`,
			"routes.lua": `
return {
	status = {
		readonly = true,
		handler = function()
			return {
				revoked_ok = marasi:state():get("revoked_ok"),
				denied_ok = marasi:state():get("denied_ok"),
			}
		end,
	},
}
`,
		})
		if ext.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("wanted enabled, got %+v", ext)
		}

		client := proxyHTTPClient(t, proxyAddr, nil, false)

		// 1. /keep-hl: req sets highlight 3, res leaves highlight untouched -> stays 3.
		resp1, err := client.Get(origin.URL + "/keep-hl")
		if err != nil {
			t.Fatalf("GET /keep-hl: %v", err)
		}
		body1, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if string(body1) != "origin:/keep-hl" || resp1.Header.Get("X-Origin-Saw-Mutated") != "" {
			t.Fatalf("unexpected origin response: body=%q mutated=%q", string(body1), resp1.Header.Get("X-Origin-Saw-Mutated"))
		}

		reqEv1 := awaitTrafficEvent(t, sub, "traffic.request", func(m map[string]any) bool { return m["path"] == "/keep-hl" })
		if reqEv1["highlight"] != float64(3) {
			t.Fatalf("wanted traffic.request highlight=3, got %#v", reqEv1["highlight"])
		}
		pairID1 := reqEv1["id"].(string)
		resEv1 := awaitTrafficEvent(t, sub, "traffic.response", func(m map[string]any) bool { return m["id"] == pairID1 })
		if _, present := resEv1["highlight"]; present {
			t.Fatalf("wanted traffic.response to omit highlight when untouched, got %#v", resEv1["highlight"])
		}
		detail1 := awaitTrafficDetail(t, server, pairID1, func(d map[string]any) bool {
			resObj, _ := d["response"].(map[string]any)
			return resObj != nil && resObj["status_code"] == float64(200)
		})
		if detail1["highlight"] != float64(3) {
			t.Fatalf("wanted persisted highlight 3 on /keep-hl, got %#v", detail1["highlight"])
		}
		meta1, _ := detail1["metadata"].(map[string]any)
		if _, ok := meta1["tfkr/h1-reader"]; !ok {
			t.Fatalf("wanted metadata keyed by package_id tfkr/h1-reader, got %#v", meta1)
		}

		// 2. /upgrade-hl: req sets 3, res overwrites to 6 (also verifies handle revocation from req 1).
		resp2, err := client.Get(origin.URL + "/upgrade-hl")
		if err != nil {
			t.Fatalf("GET /upgrade-hl: %v", err)
		}
		_, _ = io.ReadAll(resp2.Body)
		resp2.Body.Close()

		reqEv2 := awaitTrafficEvent(t, sub, "traffic.request", func(m map[string]any) bool { return m["path"] == "/upgrade-hl" })
		if reqEv2["highlight"] != float64(3) {
			t.Fatalf("wanted traffic.request highlight=3, got %#v", reqEv2["highlight"])
		}
		pairID2 := reqEv2["id"].(string)
		resEv2 := awaitTrafficEvent(t, sub, "traffic.response", func(m map[string]any) bool { return m["id"] == pairID2 })
		if resEv2["highlight"] != float64(6) {
			t.Fatalf("wanted traffic.response highlight=6, got %#v", resEv2["highlight"])
		}
		detail2 := awaitTrafficDetail(t, server, pairID2, func(d map[string]any) bool {
			resObj, _ := d["response"].(map[string]any)
			return resObj != nil && resObj["status_code"] == float64(200)
		})
		if detail2["highlight"] != float64(6) {
			t.Fatalf("wanted persisted highlight 6 on /upgrade-hl, got %#v", detail2["highlight"])
		}

		// 3. /clear-hl: req sets 3, res clears with nil -> persisted highlight becomes nil.
		resp3, err := client.Get(origin.URL + "/clear-hl")
		if err != nil {
			t.Fatalf("GET /clear-hl: %v", err)
		}
		_, _ = io.ReadAll(resp3.Body)
		resp3.Body.Close()

		reqEv3 := awaitTrafficEvent(t, sub, "traffic.request", func(m map[string]any) bool { return m["path"] == "/clear-hl" })
		pairID3 := reqEv3["id"].(string)
		resEv3 := awaitTrafficEvent(t, sub, "traffic.response", func(m map[string]any) bool { return m["id"] == pairID3 })
		if got, present := resEv3["highlight"]; !present || got != nil {
			t.Fatalf("\nwanted:\ntraffic.response with highlight null on clear\ngot:\n%#v (present %v)", got, present)
		}
		detail3 := awaitTrafficDetail(t, server, pairID3, func(d map[string]any) bool {
			resObj, _ := d["response"].(map[string]any)
			return resObj != nil && resObj["status_code"] == float64(200)
		})
		if detail3["highlight"] != nil {
			t.Fatalf("wanted persisted highlight nil after clear, got %#v", detail3["highlight"])
		}

		// Verify route state recorded both denied wire mutations and handle revocation.
		stResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/status", `{}`)
		if stResp.Code != http.StatusOK {
			t.Fatalf("fn/status: %d %s", stResp.Code, stResp.Body.String())
		}
		var st map[string]any
		decodeResponse(t, stResp, &st)
		if st["revoked_ok"] != true || st["denied_ok"] != true {
			t.Fatalf("wanted revoked_ok=true denied_ok=true, got %#v", st)
		}
	})

	t.Run("should permit wire mutations, drop, and skip under hooks:write", func(t *testing.T) {
		var originHits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originHits.Add(1)
			w.Header().Set("X-Seen-Header", r.Header.Get("X-From-Hook"))
			_, _ = w.Write([]byte("orig"))
		}))
		defer origin.Close()

		server, _, proxyAddr, sub := startHooksPipelineHarness(t, false)
		installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/h1-writer","name":"H1 Writer","version":"1.0.0","permissions":["hooks:write"]}`,
			"index.json":    `{"hooks":["request","response"],"routes":{}}`,
			"hooks.lua": `
return {
	request = function(req)
		if req:path() == "/drop-me" then
			req:drop()
			return
		end
		if req:path() == "/skip-me" then
			req:skip()
			return
		end
		req:headers():set("X-From-Hook", "injected")
	end,
	response = function(res)
		res:set_status_code(201)
		res:headers():set("X-Res-Hook", "yes")
		res:set_body("rewritten-body")
	end,
}
`,
		})

		client := proxyHTTPClient(t, proxyAddr, nil, false)

		// Mutated request + response
		r1, err := client.Get(origin.URL + "/edit")
		if err != nil {
			t.Fatalf("GET /edit: %v", err)
		}
		b1, _ := io.ReadAll(r1.Body)
		r1.Body.Close()
		if r1.StatusCode != 201 || r1.Header.Get("X-Seen-Header") != "injected" || r1.Header.Get("X-Res-Hook") != "yes" || string(b1) != "rewritten-body" {
			t.Fatalf("mutations not observed: status=%d seen=%q resHook=%q body=%q", r1.StatusCode, r1.Header.Get("X-Seen-Header"), r1.Header.Get("X-Res-Hook"), string(b1))
		}
		_ = awaitTrafficEvent(t, sub, "traffic.response", func(m map[string]any) bool { return m["status_code"] == float64(201) })

		// Dropped request never reaches origin
		hitsBefore := originHits.Load()
		rDrop, err := client.Get(origin.URL + "/drop-me")
		if err != nil {
			t.Fatalf("GET /drop-me: %v", err)
		}
		_, _ = io.ReadAll(rDrop.Body)
		rDrop.Body.Close()
		if originHits.Load() != hitsBefore {
			t.Fatalf("dropped request reached origin")
		}

		// Skipped request reaches origin without response hook or capture
		rSkip, err := client.Get(origin.URL + "/skip-me")
		if err != nil {
			t.Fatalf("GET /skip-me: %v", err)
		}
		bSkip, _ := io.ReadAll(rSkip.Body)
		rSkip.Body.Close()
		if rSkip.StatusCode != 200 || string(bSkip) != "orig" {
			t.Fatalf("skipped request should bypass response hook, got status=%d body=%q", rSkip.StatusCode, string(bSkip))
		}
	})

	t.Run("should fail open under hooks:read and fail closed under hooks:write on timeout", func(t *testing.T) {
		var hits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte("reached-origin"))
		}))
		defer origin.Close()

		// Case A: hooks:read -> fails open
		serverA, lifecycleA, proxyAddrA, _ := startHooksPipelineHarness(t, false)
		extA := installAndApprovePackage(t, serverA, map[string]string{
			"manifest.json": `{"id":"tfkr/h1-read-timeout","name":"Read Timeout","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) while true do end end }`,
		})
		findExtensionRuntime(lifecycleA.proxy, extA.ID).SetHooksBudget(30 * time.Millisecond)

		clientA := proxyHTTPClient(t, proxyAddrA, nil, false)
		resA, err := clientA.Get(origin.URL + "/read-timeout")
		if err != nil {
			t.Fatalf("GET /read-timeout: %v", err)
		}
		bA, _ := io.ReadAll(resA.Body)
		resA.Body.Close()
		if string(bA) != "reached-origin" || hits.Load() != 1 {
			t.Fatalf("hooks:read timeout should fail open; got body=%q hits=%d", string(bA), hits.Load())
		}

		// Case B: hooks:write -> fails closed (dropped)
		serverB, lifecycleB, proxyAddrB, _ := startHooksPipelineHarness(t, false)
		extB := installAndApprovePackage(t, serverB, map[string]string{
			"manifest.json": `{"id":"tfkr/h1-write-timeout","name":"Write Timeout","version":"1.0.0","permissions":["hooks:write"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) while true do end end }`,
		})
		findExtensionRuntime(lifecycleB.proxy, extB.ID).SetHooksBudget(30 * time.Millisecond)

		clientB := proxyHTTPClient(t, proxyAddrB, nil, false)
		resB, err := clientB.Get(origin.URL + "/write-timeout")
		if err != nil {
			t.Fatalf("GET /write-timeout: %v", err)
		}
		bB, _ := io.ReadAll(resB.Body)
		resB.Body.Close()
		if len(bB) != 0 || hits.Load() != 1 {
			t.Fatalf("hooks:write timeout should fail closed (drop); got body=%q hits=%d", string(bB), hits.Load())
		}
	})
}

func TestHooksPipeline_HTTP2_ReadWriteHighlightsAndTimeouts(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-H2-Seen", r.Header.Get("X-H2-Hook"))
		_, _ = w.Write([]byte("h2-origin"))
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()

	t.Run("should annotate and highlight HTTP/2 pair and fail open on timeout under hooks:read", func(t *testing.T) {
		server, lifecycle, proxyAddr, sub := startHooksPipelineHarness(t, true)
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/h2-reader","name":"H2 Reader","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request","response"],"routes":{}}`,
			"hooks.lua": `
return {
	request = function(req)
		if req:path() == "/hang" then
			while true do end
		end
		req:set_metadata({ proto = req:protocol() })
		req:set_highlight(2)
	end,
	response = function(res)
		res:set_metadata({ res_proto = res:protocol() })
		res:set_highlight(5)
	end,
}
`,
		})
		findExtensionRuntime(lifecycle.proxy, ext.ID).SetHooksBudget(30 * time.Millisecond)

		client := proxyHTTPClient(t, proxyAddr, lifecycle.proxy.Cert, true)

		resp, err := client.Get(origin.URL + "/h2-ok")
		if err != nil {
			t.Fatalf("HTTP/2 GET /h2-ok: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.ProtoMajor != 2 || string(body) != "h2-origin" {
			t.Fatalf("wanted HTTP/2 200 h2-origin, got proto=%s body=%q", resp.Proto, string(body))
		}

		reqEv := awaitTrafficEvent(t, sub, "traffic.request", func(m map[string]any) bool { return m["path"] == "/h2-ok" })
		if reqEv["highlight"] != float64(2) || reqEv["client_protocol"] != domain.ProtocolHTTP2 {
			t.Fatalf("wanted h2 traffic.request highlight=2, got %#v", reqEv)
		}
		pairID := reqEv["id"].(string)
		resEv := awaitTrafficEvent(t, sub, "traffic.response", func(m map[string]any) bool { return m["id"] == pairID })
		if resEv["highlight"] != float64(5) {
			t.Fatalf("wanted h2 traffic.response highlight=5, got %#v", resEv)
		}
		detail := awaitTrafficDetail(t, server, pairID, func(d map[string]any) bool {
			resObj, _ := d["response"].(map[string]any)
			return resObj != nil && resObj["status_code"] == float64(200)
		})
		if detail["highlight"] != float64(5) {
			t.Fatalf("wanted persisted h2 highlight 5, got %#v", detail["highlight"])
		}

		// Timeout fails open under hooks:read
		hangResp, err := client.Get(origin.URL + "/hang")
		if err != nil {
			t.Fatalf("HTTP/2 GET /hang: %v", err)
		}
		hangBody, _ := io.ReadAll(hangResp.Body)
		hangResp.Body.Close()
		if string(hangBody) != "h2-origin" {
			t.Fatalf("wanted hooks:read timeout on HTTP/2 to fail open, got %q", string(hangBody))
		}
	})

	t.Run("should mutate HTTP/2 pair and fail closed on timeout under hooks:write", func(t *testing.T) {
		server, lifecycle, proxyAddr, _ := startHooksPipelineHarness(t, true)
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/h2-writer","name":"H2 Writer","version":"1.0.0","permissions":["hooks:write"]}`,
			"index.json":    `{"hooks":["request","response"],"routes":{}}`,
			"hooks.lua": `
return {
	request = function(req)
		if req:path() == "/hang" then
			while true do end
		end
		req:headers():set("X-H2-Hook", "mutated")
	end,
	response = function(res)
		res:set_body("h2-rewritten")
	end,
}
`,
		})
		findExtensionRuntime(lifecycle.proxy, ext.ID).SetHooksBudget(30 * time.Millisecond)

		client := proxyHTTPClient(t, proxyAddr, lifecycle.proxy.Cert, true)

		resp, err := client.Get(origin.URL + "/h2-edit")
		if err != nil {
			t.Fatalf("HTTP/2 GET /h2-edit: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.ProtoMajor != 2 || resp.Header.Get("X-H2-Seen") != "mutated" || string(body) != "h2-rewritten" {
			t.Fatalf("wanted mutated h2 response, got proto=%s seen=%q body=%q", resp.Proto, resp.Header.Get("X-H2-Seen"), string(body))
		}

		// Timeout fails closed under hooks:write
		hitsBefore := hits.Load()
		hangResp, err := client.Get(origin.URL + "/hang")
		if err != nil {
			t.Fatalf("HTTP/2 GET /hang: %v", err)
		}
		hangBody, _ := io.ReadAll(hangResp.Body)
		hangResp.Body.Close()
		if len(hangBody) != 0 || hits.Load() != hitsBefore {
			t.Fatalf("wanted hooks:write timeout on HTTP/2 to drop, got body=%q hits=%d (before=%d)", string(hangBody), hits.Load(), hitsBefore)
		}
	})
}

func startEchoWebSocketOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		sum := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])

		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		for {
			frame, err := marasiws.ReadFrame(buf)
			if err != nil {
				return
			}
			if frame.Opcode == marasiws.OpClose {
				_ = marasiws.WriteFrame(conn, marasiws.Frame{Fin: true, Opcode: marasiws.OpClose, Payload: frame.Payload}, false)
				return
			}
			_ = marasiws.WriteFrame(conn, marasiws.Frame{Fin: true, Opcode: frame.Opcode, Payload: []byte("echo:" + string(frame.Payload))}, false)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHooksPipeline_WebSocket_ReadWriteRevocationAndTimeouts(t *testing.T) {
	t.Parallel()

	origin := startEchoWebSocketOrigin(t)

	t.Run("should inspect, set package_id metadata, revoke stashed handle, deny mutators, and fail open on timeout under hooks:read", func(t *testing.T) {
		server, lifecycle, proxyAddr, sub := startHooksPipelineHarness(t, false)
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/ws-reader","name":"WS Reader","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["ws_message"],"routes":{"status":{"readonly":true}}}`,
			"hooks.lua": `
local stashed
return {
	ws_message = function(msg)
		if msg:direction() ~= "client" then return end
		if msg:payload() == "hang" then
			while true do end
		end
		if stashed then
			local ok = pcall(function() stashed:payload() end)
			marasi:state():set("revoked_ok", not ok)
		else
			stashed = msg
		end
		local ok_mut = pcall(function() msg:set_payload("hacked") end)
		local ok_drop = pcall(function() msg:drop() end)
		marasi:state():set("denied_ok", (not ok_mut) and (not ok_drop))
		msg:set_metadata({ seen = msg:payload() })
	end,
}
`,
			"routes.lua": `
return {
	status = {
		readonly = true,
		handler = function()
			return {
				revoked_ok = marasi:state():get("revoked_ok"),
				denied_ok = marasi:state():get("denied_ok"),
			}
		end,
	},
}
`,
		})
		findExtensionRuntime(lifecycle.proxy, ext.ID).SetHooksBudget(30 * time.Millisecond)

		conn, req := upgradeWebSocketThroughProxy(t, proxyAddr, origin.URL)
		defer conn.Close()
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, req)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("ws upgrade failed: resp=%v err=%v", resp, err)
		}

		opened := awaitTrafficEvent(t, sub, "websocket.opened", nil)
		wsConnID := opened["id"].(string)

		for _, msg := range []string{"first", "second", "hang"} {
			if err := marasiws.WriteFrame(conn, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte(msg)}, true); err != nil {
				t.Fatalf("write ws frame %q: %v", msg, err)
			}
			reply, err := marasiws.ReadFrame(reader)
			if err != nil {
				t.Fatalf("read ws reply for %q: %v", msg, err)
			}
			if string(reply.Payload) != "echo:"+msg {
				t.Fatalf("wanted echo:%s, got %q", msg, string(reply.Payload))
			}
		}

		// Verify handle revocation & denied mutators via route.
		stResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/status", `{}`)
		var st map[string]any
		decodeResponse(t, stResp, &st)
		if st["revoked_ok"] != true || st["denied_ok"] != true {
			t.Fatalf("wanted revoked_ok=true denied_ok=true, got %#v", st)
		}

		// Verify persisted WS message metadata keyed by stable package_id.
		deadline := time.Now().Add(5 * time.Second)
		foundMeta := false
		for time.Now().Before(deadline) && !foundMeta {
			msgResp := requestControlAPI(server, http.MethodGet, "/websocket/"+wsConnID+"/message", "")
			if msgResp.Code == http.StatusOK {
				var page struct {
					Items []struct {
						Direction string         `json:"direction"`
						Payload   []byte         `json:"payload"`
						Metadata  map[string]any `json:"metadata"`
					} `json:"items"`
				}
				if json.Unmarshal(msgResp.Body.Bytes(), &page) == nil {
					for _, item := range page.Items {
						if item.Direction == "client" && string(item.Payload) == "first" {
							if m, ok := item.Metadata["tfkr/ws-reader"].(map[string]any); ok && m["seen"] == "first" {
								foundMeta = true
								break
							}
						}
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !foundMeta {
			t.Fatal("expected persisted ws message metadata keyed by package_id tfkr/ws-reader")
		}
	})

	t.Run("should edit payload, drop messages, and fail closed on timeout under hooks:write", func(t *testing.T) {
		server, lifecycle, proxyAddr, _ := startHooksPipelineHarness(t, false)
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/ws-writer","name":"WS Writer","version":"1.0.0","permissions":["hooks:write"]}`,
			"index.json":    `{"hooks":["ws_message"],"routes":{}}`,
			"hooks.lua": `
return {
	ws_message = function(msg)
		if msg:direction() ~= "client" then return end
		if msg:payload() == "drop-me" then
			msg:drop()
		elseif msg:payload() == "hang" then
			while true do end
		elseif msg:payload() == "hello" then
			msg:set_payload("rewritten")
		end
	end,
}
`,
		})
		findExtensionRuntime(lifecycle.proxy, ext.ID).SetHooksBudget(30 * time.Millisecond)

		conn, req := upgradeWebSocketThroughProxy(t, proxyAddr, origin.URL)
		defer conn.Close()
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, req)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("ws upgrade failed: resp=%v err=%v", resp, err)
		}

		// Send drop-me, hang (timeout -> fail closed drop), then hello (rewritten -> echo:rewritten).
		// Only echo:rewritten should arrive!
		for _, payload := range []string{"drop-me", "hang", "hello"} {
			if err := marasiws.WriteFrame(conn, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte(payload)}, true); err != nil {
				t.Fatalf("write ws frame %q: %v", payload, err)
			}
		}
		reply, err := marasiws.ReadFrame(reader)
		if err != nil {
			t.Fatalf("read ws reply: %v", err)
		}
		if string(reply.Payload) != "echo:rewritten" {
			t.Fatalf("wanted only echo:rewritten (drop-me and hang dropped), got %q", string(reply.Payload))
		}
	})
}

func TestHooksPipeline_StreamedPair_ReadWriteRevocationAndTimeouts(t *testing.T) {
	t.Parallel()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, ev := range []string{"data: one\n\n", "data: two\n\n", "data: hang\n\n", "data: drop\n\n"} {
			_, _ = io.WriteString(w, ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer origin.Close()

	t.Run("should inspect SSE stream messages, set package_id metadata, revoke stashed handle, deny mutators, and fail open on timeout under hooks:read", func(t *testing.T) {
		server, lifecycle, proxyAddr, sub := startHooksPipelineHarness(t, false)
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/stream-reader","name":"Stream Reader","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["stream_message"],"routes":{"status":{"readonly":true}}}`,
			"hooks.lua": `
local stashed
return {
	stream_message = function(msg)
		if marasi.strings:contains(msg:payload(), "hang") then
			while true do end
		end
		if stashed then
			local ok = pcall(function() stashed:payload() end)
			marasi:state():set("revoked_ok", not ok)
		else
			stashed = msg
		end
		local ok_mut = pcall(function() msg:set_payload("bad") end)
		local ok_drop = pcall(function() msg:drop() end)
		marasi:state():set("denied_ok", (not ok_mut) and (not ok_drop))
		msg:set_metadata({ seen = true })
	end,
}
`,
			"routes.lua": `
return {
	status = {
		readonly = true,
		handler = function()
			return {
				revoked_ok = marasi:state():get("revoked_ok"),
				denied_ok = marasi:state():get("denied_ok"),
			}
		end,
	},
}
`,
		})
		findExtensionRuntime(lifecycle.proxy, ext.ID).SetHooksBudget(30 * time.Millisecond)

		client := proxyHTTPClient(t, proxyAddr, nil, false)
		resp, err := client.Get(origin.URL + "/events-read")
		if err != nil {
			t.Fatalf("GET /events-read: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := string(raw)
		for _, want := range []string{"data: one", "data: two", "data: hang", "data: drop"} {
			if !strings.Contains(got, want) {
				t.Fatalf("hooks:read should forward all SSE events including timeout (fail open); missing %q in %q", want, got)
			}
		}

		stResp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/status", `{}`)
		var st map[string]any
		decodeResponse(t, stResp, &st)
		if st["revoked_ok"] != true || st["denied_ok"] != true {
			t.Fatalf("wanted revoked_ok=true denied_ok=true, got %#v", st)
		}

		// Verify persisted stream message metadata keyed by stable package_id.
		reqEv := awaitTrafficEvent(t, sub, "traffic.request", func(m map[string]any) bool { return m["path"] == "/events-read" })
		pairID := reqEv["id"].(string)
		deadline := time.Now().Add(5 * time.Second)
		foundMeta := false
		for time.Now().Before(deadline) && !foundMeta {
			msgResp := requestControlAPI(server, http.MethodGet, "/stream/"+pairID+"/message", "")
			if msgResp.Code == http.StatusOK {
				var page streamMessagePage
				if json.Unmarshal(msgResp.Body.Bytes(), &page) == nil {
					for _, item := range page.Items {
						if m, ok := item.Metadata["tfkr/stream-reader"].(map[string]any); ok && m["seen"] == true {
							foundMeta = true
							break
						}
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !foundMeta {
			t.Fatal("expected persisted stream message metadata keyed by package_id tfkr/stream-reader")
		}
	})

	t.Run("should edit stream messages, drop messages, and fail closed on timeout under hooks:write", func(t *testing.T) {
		server, lifecycle, proxyAddr, _ := startHooksPipelineHarness(t, false)
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/stream-writer","name":"Stream Writer","version":"1.0.0","permissions":["hooks:write"]}`,
			"index.json":    `{"hooks":["stream_message"],"routes":{}}`,
			"hooks.lua": `
return {
	stream_message = function(msg)
		local p = msg:payload()
		if marasi.strings:contains(p, "hang") then
			while true do end
		elseif marasi.strings:contains(p, "drop") then
			msg:drop()
		elseif marasi.strings:contains(p, "one") then
			msg:set_payload("data: edited-one\n\n")
		end
	end,
}
`,
		})
		findExtensionRuntime(lifecycle.proxy, ext.ID).SetHooksBudget(30 * time.Millisecond)

		client := proxyHTTPClient(t, proxyAddr, nil, false)
		resp, err := client.Get(origin.URL + "/events-write")
		if err != nil {
			t.Fatalf("GET /events-write: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := string(raw)
		if !strings.Contains(got, "data: edited-one") || !strings.Contains(got, "data: two") {
			t.Fatalf("expected edited-one and two in SSE body, got %q", got)
		}
		if strings.Contains(got, "data: drop") || strings.Contains(got, "data: hang") {
			t.Fatalf("expected dropped and timed-out SSE events to be absent under hooks:write, got %q", got)
		}
	})
}
