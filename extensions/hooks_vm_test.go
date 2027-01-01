package extensions

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func prepareHooksTestRuntime(t *testing.T, pkgID string, hooksLua string, hooks []domain.ExtensionHook, granted []domain.ExtensionPermission) (*Runtime, *mockProxyService) {
	t.Helper()
	rt, proxy := newPackagedTestRuntime(t, pkgID)
	rt.Data.Name = "Display Name Different From Package ID"
	scopeStore := scope.NewMemory()
	trafficRepo := &mockTrafficRepo{metadataStore: map[uuid.UUID]map[string]any{}}
	extRepo := &mockExtensionRepo{}
	proxy.GetScopeFunc = func() (*scope.Store, error) { return scopeStore, nil }
	proxy.GetTrafficRepoFunc = func() (domain.TrafficRepository, error) { return trafficRepo, nil }
	proxy.GetExtensionRepoFunc = func() (domain.ExtensionRepository, error) { return extRepo, nil }
	proxy.GetClientFunc = func() (*http.Client, error) { return http.DefaultClient, nil }

	err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
		PackageID:          pkgID,
		HooksLua:           strPtr(hooksLua),
		Index:              &domain.ExtensionIndex{Hooks: hooks, Routes: map[string]domain.ExtensionIndexRoute{}},
		Permissions:        granted,
		GrantedPermissions: granted,
	})
	if err != nil {
		t.Fatalf("PreparePackage(%s): %v", pkgID, err)
	}
	return rt, proxy
}

func TestHooksVM_PermissionsAndVMRestrictions(t *testing.T) {
	t.Parallel()

	t.Run("should forbid sleep and sync project DB writes inside Hooks VM", func(t *testing.T) {
		hooksLua := `
local function expect_err(label, fn)
	local ok, err = pcall(fn)
	if ok then
		error("expected error for " .. label .. " in Hooks VM")
	end
	marasi:state():set(label, tostring(err))
end

return {
	request = function(req)
		assert(marasi.repo == nil)
		expect_err("sleep_dot", function() marasi.utils.sleep(10) end)
		expect_err("sleep_colon", function() marasi.utils:sleep(10) end)
		expect_err("documents", function() marasi:documents() end)
		expect_err("traffic", function() marasi:traffic() end)
		expect_err("logbook", function() marasi:logbook() end)
		expect_err("launchpad", function() marasi:launchpad() end)
		expect_err("scope_add", function() marasi:scope():add_rule({ action = "include", host = "example\\.com" }) end)
		expect_err("builder_send", function() marasi:request_builder():set_method("GET"):set_url("http://127.0.0.1:1/"):send() end)
	end,
}
`
		rt, _ := prepareHooksTestRuntime(t, "tfkr/hooks-ban", hooksLua, []domain.ExtensionHook{"request"}, []domain.ExtensionPermission{
			domain.PermissionHooksWrite,
			domain.PermissionScopeRead,
			domain.PermissionScopeWrite,
			domain.PermissionTrafficWrite,
			domain.PermissionLogbookWrite,
			domain.PermissionLaunchpadWrite,
			domain.PermissionNetwork,
		})

		req := &Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://example.com/check", nil),
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		for _, key := range []string{"sleep_dot", "sleep_colon", "documents", "traffic", "logbook", "launchpad", "scope_add", "builder_send"} {
			raw, ok := rt.currentGeneration().state.GetRaw(key)
			if !ok {
				t.Fatalf("missing recorded error for %s", key)
			}
			var msg string
			_ = json.Unmarshal(raw, &msg)
			if !strings.Contains(msg, "Hooks VM") || !strings.Contains(msg, "Routes VM") {
				t.Errorf("%s: wanted Hooks/Routes VM restriction error, got %q", key, msg)
			}
		}
	})

	t.Run("should allow wire inspection and package_id metadata under hooks:read while refusing all wire mutators and drop/skip", func(t *testing.T) {
		hooksLua := `
local function assert_denied(label, fn)
	local ok, err = pcall(fn)
	if ok then
		error("expected permission error for " .. label)
	end
	if not marasi.strings:contains(tostring(err), "hooks:write") then
		error("expected hooks:write permission error for " .. label .. ", got: " .. tostring(err))
	end
end

return {
	request = function(req)
		assert(req:method() == "POST")
		assert(req:path() == "/items")
		assert(req:headers():get("X-In") == "yes")
		assert(req:url():path() == "/items")
		assert(req:body() == "hello")

		-- Standalone marasi.utils:url() is NOT a hook handle and may be mutated.
		local standalone = marasi.utils:url("https://example.com/a")
		standalone:set_path("/b")
		assert(standalone:path() == "/b")

		-- Wire-transparent own-pair metadata keyed by stable package_id is allowed.
		req:set_metadata({ seen = true })

		-- All wire mutators and drop/skip must be denied under hooks:read.
		assert_denied("req.headers:set", function() req:headers():set("X-Out", "1") end)
		assert_denied("req.headers:add", function() req:headers():add("X-Out", "1") end)
		assert_denied("req.headers:delete", function() req:headers():delete("X-In") end)
		assert_denied("req.url:set_scheme", function() req:url():set_scheme("http") end)
		assert_denied("req.url:set_host", function() req:url():set_host("evil.test") end)
		assert_denied("req.url:set_path", function() req:url():set_path("/evil") end)
		assert_denied("req.url:set_query", function() req:url():set_query("a=1") end)
		assert_denied("req.url:set_param", function() req:url():set_param("a", "1") end)
		assert_denied("req.url:del_param", function() req:url():del_param("a") end)
		assert_denied("req:set_host", function() req:set_host("evil.test") end)
		assert_denied("req:set_body", function() req:set_body("mutated") end)
		assert_denied("req:set_cookie", function() req:set_cookie(marasi.utils:cookie("c", "1")) end)
		assert_denied("req:set_cookies", function() req:set_cookies({}) end)
		assert_denied("req:drop", function() req:drop() end)
		assert_denied("req:skip", function() req:skip() end)
	end,
	response = function(res)
		assert(res:status_code() == 200)
		assert(res:headers():get("X-Resp") == "ok")
		assert(res:body() == "resp-body")
		res:set_metadata({ resp_seen = true })

		assert_denied("res.headers:set", function() res:headers():set("X-Mut", "1") end)
		assert_denied("res.headers:add", function() res:headers():add("X-Mut", "1") end)
		assert_denied("res.headers:delete", function() res:headers():delete("X-Resp") end)
		assert_denied("res.url:set_path", function() res:url():set_path("/nope") end)
		assert_denied("res:set_status_code", function() res:set_status_code(418) end)
		assert_denied("res:set_body", function() res:set_body("mutated") end)
		assert_denied("res:set_cookie", function() res:set_cookie(marasi.utils:cookie("s", "1")) end)
		assert_denied("res:set_cookies", function() res:set_cookies({}) end)
		assert_denied("res:drop", function() res:drop() end)
		assert_denied("res:skip", function() res:skip() end)
		assert_denied("res:request():drop", function() res:request():drop() end)
	end,
	ws_message = function(msg)
		assert(msg:payload() == "ping")
		msg:set_metadata({ ws_seen = true })

		assert_denied("wsmsg:set_opcode", function() msg:set_opcode(2) end)
		assert_denied("wsmsg:set_payload", function() msg:set_payload("pong") end)
		assert_denied("wsmsg:drop", function() msg:drop() end)
		assert_denied("wsmsg:skip", function() msg:skip() end)
	end,
	stream_message = function(msg)
		assert(msg:payload() == "chunk")
		msg:set_metadata({ stream_seen = true })

		assert_denied("streammsg:set_payload", function() msg:set_payload("edited") end)
		assert_denied("streammsg:set_text", function() msg:set_text("edited") end)
		assert_denied("streammsg:drop", function() msg:drop() end)
		assert_denied("streammsg:skip", function() msg:skip() end)
	end,
}
`
		rt, _ := prepareHooksTestRuntime(t, "tfkr/passive-reader", hooksLua, []domain.ExtensionHook{"request", "response", "stream_message", "ws_message"}, []domain.ExtensionPermission{
			domain.PermissionHooksRead,
		})

		// 1. Request hook
		httpReq := httptest.NewRequest(http.MethodPost, "https://example.com/items", strings.NewReader("hello"))
		httpReq.Header.Set("X-In", "yes")
		hookReq := &Request{Request: httpReq, ID: uuid.New(), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(hookReq); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		if hookReq.Drop || hookReq.Skip {
			t.Fatalf("expected no drop/skip under hooks:read, got drop=%v skip=%v", hookReq.Drop, hookReq.Skip)
		}
		if _, ok := hookReq.Metadata["tfkr/passive-reader"]; !ok {
			t.Fatalf("expected request metadata keyed by package_id tfkr/passive-reader, got %#v", hookReq.Metadata)
		}
		if _, leaked := hookReq.Metadata[rt.Data.Name]; leaked {
			t.Fatalf("request metadata must not use display Name %q, got %#v", rt.Data.Name, hookReq.Metadata)
		}

		// 2. Response hook
		respReq := httptest.NewRequest(http.MethodGet, "https://example.com/items", nil)
		respMeta := map[string]any{}
		respReq = core.ContextWithMetadata(respReq, respMeta)
		httpRes := &http.Response{
			StatusCode: 200,
			Status:     "200 OK",
			Header:     http.Header{"X-Resp": {"ok"}},
			Body:       io.NopCloser(strings.NewReader("resp-body")),
			Request:    respReq,
		}
		if err := rt.CallResponseHandler(httpRes); err != nil {
			t.Fatalf("CallResponseHandler: %v", err)
		}
		if httpRes.StatusCode != 200 {
			t.Fatalf("expected status 200 unchanged, got %d", httpRes.StatusCode)
		}
		gotRespMeta, _ := core.MetadataFromContext(httpRes.Request.Context())
		if _, ok := gotRespMeta["tfkr/passive-reader"]; !ok {
			t.Fatalf("expected response metadata keyed by package_id, got %#v", gotRespMeta)
		}

		// 3. WebSocket message hook
		wsMsg := &marasiws.Message{ID: uuid.New(), ConnectionID: uuid.New(), RequestID: uuid.New(), Direction: "client", Opcode: 1, Payload: []byte("ping")}
		if err := rt.CallWebSocketMessageHandler(wsMsg); err != nil {
			t.Fatalf("CallWebSocketMessageHandler: %v", err)
		}
		if wsMsg.Dropped || wsMsg.Skipped || string(wsMsg.Payload) != "ping" {
			t.Fatalf("expected wsmsg unmutated, got %+v", wsMsg)
		}
		if _, ok := wsMsg.Metadata["tfkr/passive-reader"]; !ok {
			t.Fatalf("expected wsmsg metadata keyed by package_id, got %#v", wsMsg.Metadata)
		}

		// 4. Stream message hook
		streamMsg := &stream.LiveMessage{ID: uuid.New(), PairID: uuid.New(), Direction: "response", Framing: stream.FramingSSE, Payload: []byte("chunk"), Metadata: map[string]any{}}
		if err := rt.CallStreamMessageHandler(streamMsg); err != nil {
			t.Fatalf("CallStreamMessageHandler: %v", err)
		}
		if streamMsg.Dropped || streamMsg.Skipped || string(streamMsg.Payload) != "chunk" {
			t.Fatalf("expected streammsg unmutated, got %+v", streamMsg)
		}
		if _, ok := streamMsg.Metadata["tfkr/passive-reader"]; !ok {
			t.Fatalf("expected streammsg metadata keyed by package_id, got %#v", streamMsg.Metadata)
		}
	})

	t.Run("should allow all wire mutators plus drop and skip under hooks:write (implying hooks:read)", func(t *testing.T) {
		hooksLua := `
return {
	request = function(req)
		assert(req:method() == "POST")
		req:headers():set("X-Edited", "yes")
		req:headers():add("X-Multi", "a")
		req:headers():delete("X-Drop-Me")
		req:url():set_path("/rewritten")
		req:url():set_param("k", "v")
		req:set_host("rewritten.test")
		req:set_body("new-req-body")
		req:set_cookie(marasi.utils:cookie("sid", "42"))
		req:set_metadata({ mutated = true })
		req:drop()
	end,
	response = function(res)
		assert(res:status_code() == 200)
		res:headers():set("X-Res-Edited", "yes")
		res:set_status_code(202)
		res:set_body("new-res-body")
		res:set_cookie(marasi.utils:cookie("rc", "9"))
		res:set_metadata({ res_mutated = true })
		res:skip()
	end,
	ws_message = function(msg)
		assert(msg:payload() == "orig")
		msg:set_opcode(2)
		msg:set_payload("mut-ws")
		msg:set_metadata({ ws_mut = true })
		msg:drop()
	end,
	stream_message = function(msg)
		assert(msg:payload() == "orig")
		msg:set_payload("mut-stream")
		msg:set_metadata({ stream_mut = true })
		msg:skip()
	end,
}
`
		rt, _ := prepareHooksTestRuntime(t, "tfkr/active-writer", hooksLua, []domain.ExtensionHook{"request", "response", "stream_message", "ws_message"}, []domain.ExtensionPermission{
			domain.PermissionHooksWrite, // intentionally ONLY hooks:write (implies hooks:read)
		})

		// 1. Request
		httpReq := httptest.NewRequest(http.MethodPost, "https://example.com/orig", strings.NewReader("old"))
		httpReq.Header.Set("X-Drop-Me", "bye")
		hookReq := &Request{Request: httpReq, ID: uuid.New(), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(hookReq); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		if httpReq.Header.Get("X-Edited") != "yes" || httpReq.Header.Get("X-Drop-Me") != "" || httpReq.URL.Path != "/rewritten" || httpReq.URL.Query().Get("k") != "v" || httpReq.Host != "rewritten.test" || !hookReq.Drop {
			t.Fatalf("request mutations not applied: header=%v url=%v host=%q drop=%v", httpReq.Header, httpReq.URL, httpReq.Host, hookReq.Drop)
		}
		bodyBytes, _ := io.ReadAll(httpReq.Body)
		if string(bodyBytes) != "new-req-body" {
			t.Fatalf("wanted body new-req-body, got %q", string(bodyBytes))
		}

		// 2. Response
		respReq := core.ContextWithMetadata(httptest.NewRequest(http.MethodGet, "https://example.com/", nil), map[string]any{})
		httpRes := &http.Response{
			StatusCode: 200,
			Status:     "200 OK",
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("old")),
			Request:    respReq,
		}
		if err := rt.CallResponseHandler(httpRes); err != nil {
			t.Fatalf("CallResponseHandler: %v", err)
		}
		skipped, _ := core.SkipFlagFromContext(httpRes.Request.Context())
		if httpRes.StatusCode != 202 || httpRes.Header.Get("X-Res-Edited") != "yes" || !skipped {
			t.Fatalf("response mutations not applied: status=%d header=%v skip=%v", httpRes.StatusCode, httpRes.Header, skipped)
		}

		// 3. WebSocket
		wsMsg := &marasiws.Message{ID: uuid.New(), ConnectionID: uuid.New(), RequestID: uuid.New(), Direction: "client", Opcode: 1, Payload: []byte("orig")}
		if err := rt.CallWebSocketMessageHandler(wsMsg); err != nil {
			t.Fatalf("CallWebSocketMessageHandler: %v", err)
		}
		if wsMsg.Opcode != 2 || string(wsMsg.Payload) != "mut-ws" || !wsMsg.Dropped {
			t.Fatalf("wsmsg mutations not applied: %+v", wsMsg)
		}

		// 4. Stream
		streamMsg := &stream.LiveMessage{ID: uuid.New(), PairID: uuid.New(), Direction: "response", Framing: stream.FramingSSE, Payload: []byte("orig"), Metadata: map[string]any{}}
		if err := rt.CallStreamMessageHandler(streamMsg); err != nil {
			t.Fatalf("CallStreamMessageHandler: %v", err)
		}
		if string(streamMsg.Payload) != "mut-stream" || !streamMsg.Skipped {
			t.Fatalf("streammsg mutations not applied: %+v", streamMsg)
		}
	})
}

func TestHooksVM_InvocationScopedHandleRevocation(t *testing.T) {
	t.Parallel()

	t.Run("should invalidate req, res, wsmsg, streammsg, and derived headers/url/request handles upon hook return", func(t *testing.T) {
		hooksLua := `
local stashed_req, stashed_req_hdr, stashed_req_url
local stashed_res, stashed_res_hdr, stashed_res_url, stashed_res_req, stashed_res_req_hdr, stashed_res_req_url
local stashed_ws, stashed_stream

local function assert_expired(label, fn)
	local ok, err = pcall(fn)
	if ok then
		error("expected expired handle error for " .. label)
	end
	if not marasi.strings:contains(tostring(err), "expired") then
		error("expected expired error for " .. label .. ", got: " .. tostring(err))
	end
end

return {
	request = function(req)
		if not stashed_req then
			stashed_req = req
			stashed_req_hdr = req:headers()
			stashed_req_url = req:url()
			assert(stashed_req:method() == "GET")
			assert(stashed_req_hdr:get("X-A") == "1")
			assert(stashed_req_url:path() == "/first")
			return
		end
		-- Invocation 2: all handles stashed in invocation 1 must be expired.
		assert_expired("req:method", function() stashed_req:method() end)
		assert_expired("req:set_body", function() stashed_req:set_body("x") end)
		assert_expired("tostring(req)", function() tostring(stashed_req) end)
		assert_expired("req_hdr:get", function() stashed_req_hdr:get("X-A") end)
		assert_expired("req_hdr:set", function() stashed_req_hdr:set("X-A", "2") end)
		assert_expired("tostring(req_hdr)", function() tostring(stashed_req_hdr) end)
		assert_expired("req_url:path", function() stashed_req_url:path() end)
		assert_expired("req_url:set_path", function() stashed_req_url:set_path("/x") end)
		assert_expired("tostring(req_url)", function() tostring(stashed_req_url) end)
		assert_expired("scope:matches(stashed_req)", function() marasi:scope():matches(stashed_req) end)
		assert_expired("marasi:request_builder(stashed_req)", function() marasi:request_builder(stashed_req) end)
		assert_expired("builder:set_headers(stashed_req_hdr)", function() marasi:request_builder():set_headers(stashed_req_hdr) end)
		assert_expired("builder:set_url(stashed_req_url)", function() marasi:request_builder():set_url(stashed_req_url) end)
		-- Current invocation's own handle still works.
		assert(req:url():path() == "/second")
	end,
	response = function(res)
		if not stashed_res then
			stashed_res = res
			stashed_res_hdr = res:headers()
			stashed_res_url = res:url()
			stashed_res_req = res:request()
			stashed_res_req_hdr = stashed_res_req:headers()
			stashed_res_req_url = stashed_res_req:url()
			assert(stashed_res:status_code() == 200)
			return
		end
		assert_expired("res:status_code", function() stashed_res:status_code() end)
		assert_expired("res:set_body", function() stashed_res:set_body("x") end)
		assert_expired("tostring(res)", function() tostring(stashed_res) end)
		assert_expired("res_hdr:get", function() stashed_res_hdr:get("X-R") end)
		assert_expired("res_hdr:set", function() stashed_res_hdr:set("X-R", "2") end)
		assert_expired("res_url:path", function() stashed_res_url:path() end)
		assert_expired("res_req:method", function() stashed_res_req:method() end)
		assert_expired("res_req_hdr:get", function() stashed_res_req_hdr:get("X-A") end)
		assert_expired("res_req_url:path", function() stashed_res_req_url:path() end)
		assert_expired("scope:matches(stashed_res)", function() marasi:scope():matches(stashed_res) end)
		assert(res:status_code() == 201)
	end,
	ws_message = function(msg)
		if not stashed_ws then
			stashed_ws = msg
			assert(stashed_ws:payload() == "one")
			return
		end
		assert_expired("ws:payload", function() stashed_ws:payload() end)
		assert_expired("ws:set_payload", function() stashed_ws:set_payload("x") end)
		assert_expired("tostring(ws)", function() tostring(stashed_ws) end)
		assert(msg:payload() == "two")
	end,
	stream_message = function(msg)
		if not stashed_stream then
			stashed_stream = msg
			assert(stashed_stream:payload() == "one")
			return
		end
		assert_expired("stream:payload", function() stashed_stream:payload() end)
		assert_expired("stream:set_payload", function() stashed_stream:set_payload("x") end)
		assert_expired("tostring(stream)", function() tostring(stashed_stream) end)
		assert(msg:payload() == "two")
	end,
}
`
		rt, _ := prepareHooksTestRuntime(t, "tfkr/handle-revoke", hooksLua, []domain.ExtensionHook{"request", "response", "stream_message", "ws_message"}, []domain.ExtensionPermission{
			domain.PermissionHooksWrite,
			domain.PermissionScopeRead,
			domain.PermissionNetwork,
		})

		// Request 1 & 2
		r1 := httptest.NewRequest(http.MethodGet, "https://example.com/first", nil)
		r1.Header.Set("X-A", "1")
		if err := rt.CallRequestHandler(&Request{Request: r1, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("req 1: %v", err)
		}
		r2 := httptest.NewRequest(http.MethodGet, "https://example.com/second", nil)
		if err := rt.CallRequestHandler(&Request{Request: r2, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("req 2: %v", err)
		}

		// Response 1 & 2
		rr1 := core.ContextWithMetadata(r1, map[string]any{})
		res1 := &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"X-R": {"1"}}, Body: io.NopCloser(strings.NewReader("a")), Request: rr1}
		if err := rt.CallResponseHandler(res1); err != nil {
			t.Fatalf("res 1: %v", err)
		}
		rr2 := core.ContextWithMetadata(r2, map[string]any{})
		res2 := &http.Response{StatusCode: 201, Status: "201 Created", Header: http.Header{}, Body: io.NopCloser(strings.NewReader("b")), Request: rr2}
		if err := rt.CallResponseHandler(res2); err != nil {
			t.Fatalf("res 2: %v", err)
		}

		// WS 1 & 2
		if err := rt.CallWebSocketMessageHandler(&marasiws.Message{ID: uuid.New(), Opcode: 1, Payload: []byte("one")}); err != nil {
			t.Fatalf("ws 1: %v", err)
		}
		if err := rt.CallWebSocketMessageHandler(&marasiws.Message{ID: uuid.New(), Opcode: 1, Payload: []byte("two")}); err != nil {
			t.Fatalf("ws 2: %v", err)
		}

		// Stream 1 & 2
		if err := rt.CallStreamMessageHandler(&stream.LiveMessage{ID: uuid.New(), Framing: stream.FramingSSE, Payload: []byte("one"), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("stream 1: %v", err)
		}
		if err := rt.CallStreamMessageHandler(&stream.LiveMessage{ID: uuid.New(), Framing: stream.FramingSSE, Payload: []byte("two"), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("stream 2: %v", err)
		}
	})

	t.Run("should reject stashed hook handle inside send_async callback after hook returns", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("async-ok"))
		}))
		defer origin.Close()

		hooksLua := `
return {
	request = function(req)
		local hdr = req:headers()
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function(resp, err)
			assert(err == nil)
			assert(resp:body() == "async-ok")
			local ok1, e1 = pcall(function() req:method() end)
			local ok2, e2 = pcall(function() hdr:get("X-A") end)
			marasi:state():set("ok1", ok1)
			marasi:state():set("e1", tostring(e1))
			marasi:state():set("ok2", ok2)
			marasi:state():set("e2", tostring(e2))
		end)
	end,
}
`
		rt, proxy := prepareHooksTestRuntime(t, "tfkr/async-revoke", hooksLua, []domain.ExtensionHook{"request"}, []domain.ExtensionPermission{
			domain.PermissionHooksRead,
			domain.PermissionNetwork,
		})
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }

		req := httptest.NewRequest(http.MethodGet, "https://example.com/async", nil)
		if err := rt.CallRequestHandler(&Request{Request: req, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		rt.WaitExecution()

		st := rt.currentGeneration().state
		raw1, ok := st.GetRaw("e1")
		if !ok {
			t.Fatal("send_async callback did not record result")
		}
		var e1, e2 string
		_ = json.Unmarshal(raw1, &e1)
		raw2, _ := st.GetRaw("e2")
		_ = json.Unmarshal(raw2, &e2)
		if !strings.Contains(e1, "expired") || !strings.Contains(e2, "expired") {
			t.Fatalf("expected expired errors inside send_async callback, got e1=%q e2=%q", e1, e2)
		}
	})
}

func TestHooksVM_SetHighlightValidationAndPropagation(t *testing.T) {
	t.Parallel()

	t.Run("should accept 1..8 and nil and reject out-of-bounds or non-integer highlights under hooks:read", func(t *testing.T) {
		hooksLua := `
local function assert_bad(label, fn)
	local ok, err = pcall(fn)
	if ok then
		error("expected argument error for " .. label)
	end
end

return {
	request = function(req)
		assert_bad("req 0", function() req:set_highlight(0) end)
		assert_bad("req 9", function() req:set_highlight(9) end)
		assert_bad("req -1", function() req:set_highlight(-1) end)
		assert_bad("req 1.5", function() req:set_highlight(1.5) end)
		assert_bad("req string", function() req:set_highlight("3") end)
		assert_bad("req bool", function() req:set_highlight(true) end)
		assert_bad("req table", function() req:set_highlight({}) end)

		local mode = req:headers():get("X-Highlight-Mode")
		if mode == "set-3" then
			req:set_highlight(3)
		elseif mode == "clear" then
			req:set_highlight(nil)
		end
	end,
	response = function(res)
		assert_bad("res 0", function() res:set_highlight(0) end)
		assert_bad("res 9", function() res:set_highlight(9) end)
		assert_bad("res 2.5", function() res:set_highlight(2.5) end)
		assert_bad("res string", function() res:set_highlight("5") end)

		local mode = res:headers():get("X-Highlight-Mode")
		if mode == "set-8" then
			res:set_highlight(8)
		elseif mode == "clear" then
			res:set_highlight(nil)
		end
	end,
}
`
		rt, _ := prepareHooksTestRuntime(t, "tfkr/highlighter", hooksLua, []domain.ExtensionHook{"request", "response"}, []domain.ExtensionPermission{
			domain.PermissionHooksRead,
		})

		// Request set to 3
		r1 := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		r1.Header.Set("X-Highlight-Mode", "set-3")
		h1 := &Request{Request: r1, ID: uuid.New(), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(h1); err != nil {
			t.Fatalf("req set-3: %v", err)
		}
		if !h1.HighlightSet || h1.Highlight == nil || *h1.Highlight != 3 {
			t.Fatalf("wanted HighlightSet=true Highlight=3, got set=%v val=%v", h1.HighlightSet, h1.Highlight)
		}

		// Request clear (nil)
		r2 := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		r2.Header.Set("X-Highlight-Mode", "clear")
		h2 := &Request{Request: r2, ID: uuid.New(), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(h2); err != nil {
			t.Fatalf("req clear: %v", err)
		}
		if !h2.HighlightSet || h2.Highlight != nil {
			t.Fatalf("wanted HighlightSet=true Highlight=nil, got set=%v val=%v", h2.HighlightSet, h2.Highlight)
		}

		// Request untouched
		r3 := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		h3 := &Request{Request: r3, ID: uuid.New(), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(h3); err != nil {
			t.Fatalf("req untouched: %v", err)
		}
		if h3.HighlightSet || h3.Highlight != nil {
			t.Fatalf("wanted HighlightSet=false Highlight=nil, got set=%v val=%v", h3.HighlightSet, h3.Highlight)
		}

		// Response set to 8
		res1 := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"X-Highlight-Mode": {"set-8"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    core.ContextWithMetadata(httptest.NewRequest(http.MethodGet, "https://example.com/", nil), map[string]any{}),
		}
		if err := rt.CallResponseHandler(res1); err != nil {
			t.Fatalf("res set-8: %v", err)
		}
		gotH, changed := core.HighlightFromContext(res1.Request.Context())
		if !changed || gotH == nil || *gotH != 8 {
			t.Fatalf("wanted response highlight=8 changed=true, got %v %v", gotH, changed)
		}

		// Response clear (nil)
		res2 := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"X-Highlight-Mode": {"clear"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    core.ContextWithMetadata(httptest.NewRequest(http.MethodGet, "https://example.com/", nil), map[string]any{}),
		}
		if err := rt.CallResponseHandler(res2); err != nil {
			t.Fatalf("res clear: %v", err)
		}
		gotH2, changed2 := core.HighlightFromContext(res2.Request.Context())
		if !changed2 || gotH2 != nil {
			t.Fatalf("wanted response highlight=nil changed=true, got %v %v", gotH2, changed2)
		}
	})
}

func TestHooksVM_RequestBuilderOwnershipPermissions(t *testing.T) {
	t.Parallel()

	t.Run("should allow mutating builder headers and URL under hooks:read + network without hooks:write while still denying live hook mutations", func(t *testing.T) {
		var mu sync.Mutex
		var gotPath, gotQuery, gotAuth, gotCookie string
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotAuth = r.Header.Get("Authorization")
			gotCookie = strings.Join(r.Header.Values("Cookie"), "; ")
			mu.Unlock()
			http.Redirect(w, r, "/login", http.StatusFound)
		}))
		defer origin.Close()

		hooksLua := `
return {
	request = function(req)
		-- Live hook handles must still require hooks:write.
		local okH, errH = pcall(function() req:headers():set("X-Live", "1") end)
		assert(not okH and marasi.strings:contains(tostring(errH), "hooks:write"), "expected hooks:write for live header: " .. tostring(errH))
		local okU, errU = pcall(function() req:url():set_path("/live") end)
		assert(not okU and marasi.strings:contains(tostring(errU), "hooks:write"), "expected hooks:write for live url: " .. tostring(errU))

		-- Builder-owned handles work under network alone (no hooks:write).
		local b = marasi:request_builder(req)
		b:set_url("` + origin.URL + `/orig?keep=1&drop=2")
		b:headers():delete("Cookie")
		b:headers():set("Authorization", "Bearer low-priv")
		b:headers():add("X-Extra", "a")
		b:url():set_path("/api/admin/redirect-deny")
		b:url():set_param("role", "guest")
		b:url():del_param("drop")
		b:send_async(function(res, err)
			assert(err == nil, tostring(err))
			marasi:state():set("status", res:status_code())
			marasi:state():set("location", res:headers():get("Location") or "")
		end)
	end,
}
`
		rt, proxy := prepareHooksTestRuntime(t, "tfkr/autorize-like", hooksLua, []domain.ExtensionHook{"request"}, []domain.ExtensionPermission{
			domain.PermissionHooksRead,
			domain.PermissionNetwork,
		})
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }

		req := httptest.NewRequest(http.MethodGet, "https://target.example/api/admin", nil)
		req.Header.Set("Cookie", "session=admin-secret")
		req.Header.Set("Authorization", "Bearer admin-token")
		if err := rt.CallRequestHandler(&Request{Request: req, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		rt.WaitExecution()

		st := rt.currentGeneration().state
		rawStatus, _ := st.GetRaw("status")
		rawLoc, _ := st.GetRaw("location")
		if string(rawStatus) != "302" || string(rawLoc) != `"/login"` {
			t.Fatalf("\nwanted:\n302 /login\ngot:\nstatus=%s loc=%s", rawStatus, rawLoc)
		}

		mu.Lock()
		defer mu.Unlock()
		if gotPath != "/api/admin/redirect-deny" || gotQuery != "keep=1&role=guest" || gotAuth != "Bearer low-priv" || gotCookie != "" {
			t.Fatalf("\nwanted:\npath=/api/admin/redirect-deny query=keep=1&role=guest auth=Bearer low-priv cookie=\"\"\ngot:\npath=%q query=%q auth=%q cookie=%q",
				gotPath, gotQuery, gotAuth, gotCookie)
		}
	})

	t.Run("should allow route-only rig with only network permission to mutate builder headers and url", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(r.URL.Path + "|" + r.URL.RawQuery + "|" + r.Header.Get("X-Role")))
		}))
		defer origin.Close()

		rt, proxy := newPackagedTestRuntime(t, "tfkr/route-net-only")
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/route-net-only",
			RoutesLua: strPtr(`
return {
	probe = function()
		local b = marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `/start?a=1")
		b:headers():set("X-Role", "tester")
		b:url():set_path("/probed")
		b:url():set_param("b", "2")
		local res, err = b:send()
		assert(err == nil, tostring(err))
		return { body = res:body() }
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"probe": {}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}
		got, err := rt.CallRoute(context.Background(), "probe", nil)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		if body := got.(map[string]any)["body"]; body != "/probed|a=1&b=2|tester" {
			t.Fatalf("\nwanted:\n/probed|a=1&b=2|tester\ngot:\n%#v", body)
		}
	})
}
