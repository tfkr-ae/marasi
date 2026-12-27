package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func installAndApprovePackage(t *testing.T, server *Server, files map[string]string) extensionInstallationDetail {
	t.Helper()
	archive := buildExtensionZip(t, files)
	instResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", archive, map[string]string{"Content-Type": "application/zip"})
	if instResp.Code != http.StatusOK {
		t.Fatalf("install package: %d %s", instResp.Code, instResp.Body.String())
	}
	var installed extensionInstallationDetail
	decodeResponse(t, instResp, &installed)

	appResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
	if appResp.Code != http.StatusOK {
		t.Fatalf("approve package: %d %s", appResp.Code, appResp.Body.String())
	}
	var approved extensionInstallationDetail
	decodeResponse(t, appResp, &approved)
	return approved
}

func TestDualVMService_VMCountsAndIndexMismatchQuarantine(t *testing.T) {
	t.Parallel()

	t.Run("should allocate 0, 1, or 2 VMs lazily and quarantine index_mismatch into status=error with 0 VMs", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		// 1. UI-only package -> enabled with 0 VMs.
		uiExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json":     `{"id":"tfkr/ui-only","name":"UI Only","version":"1.0.0"}`,
			"assets/index.html": `<h1>hello</h1>`,
		})
		if uiExt.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled UI-only package\ngot:\n%+v", uiExt)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, uiExt.ID); rt == nil || rt.VMCount() != 0 || rt.HasVM() {
			t.Fatalf("\nwanted:\n0 VMs for UI-only package\ngot:\n%v", rt)
		}

		// 2. Hooks-only package -> enabled with 1 VM (hooksVM only).
		hooksExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/hooks-only","name":"Hooks Only","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		if hooksExt.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled hooks-only package\ngot:\n%+v", hooksExt)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, hooksExt.ID); rt == nil || rt.VMCount() != 1 || !rt.HasHooksVM() || rt.HasRoutesVM() {
			t.Fatalf("\nwanted:\n1 VM (hooks only)\ngot:\ncount=%d hooks=%v routes=%v", rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM())
		}

		// 3. Routes-only package -> enabled with 1 VM (routesVM only).
		routesExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/routes-only","name":"Routes Only","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"ping":{"readonly":true}}}`,
			"routes.lua":    `return { ping = { readonly = true, handler = function() return "pong" end } }`,
		})
		if routesExt.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled routes-only package\ngot:\n%+v", routesExt)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, routesExt.ID); rt == nil || rt.VMCount() != 1 || rt.HasHooksVM() || !rt.HasRoutesVM() {
			t.Fatalf("\nwanted:\n1 VM (routes only)\ngot:\ncount=%d hooks=%v routes=%v", rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM())
		}

		// 4. Dual package (hooks.lua + routes.lua) -> enabled with 2 independent VMs.
		dualExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/both","name":"Both","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"ping":{}}}`,
			"hooks.lua":     `return { request = function(req) marasi:state():incr("seen") end }`,
			"routes.lua":    `return { ping = function() return { seen = marasi:state():get("seen") } end }`,
		})
		if dualExt.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled dual package\ngot:\n%+v", dualExt)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, dualExt.ID); rt == nil || rt.VMCount() != 2 || !rt.HasHooksVM() || !rt.HasRoutesVM() {
			t.Fatalf("\nwanted:\n2 VMs\ngot:\ncount=%d hooks=%v routes=%v", rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM())
		}

		// 5. Mismatched index.json -> quarantined into status="error", error_code="index_mismatch", 0 VMs.
		mismatchExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/mismatch","name":"Mismatch","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"ping":{"readonly":true}}}`,
			"routes.lua":    `return { ping = { readonly = false, handler = function() return "pong" end } }`,
		})
		if mismatchExt.Status != domain.ExtensionStatusError || mismatchExt.ErrorCode != "index_mismatch" {
			t.Fatalf("\nwanted:\nstatus=error error_code=index_mismatch\ngot:\nstatus=%s error_code=%s msg=%s",
				mismatchExt.Status, mismatchExt.ErrorCode, mismatchExt.ErrorMessage)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, mismatchExt.ID); rt == nil || rt.VMCount() != 0 || rt.HasVM() {
			t.Fatalf("\nwanted:\n0 VMs for quarantined index_mismatch package")
		}

		// Invoking a route on a quarantined error extension returns 409 extension_error.
		fnResp := requestControlAPI(server, http.MethodPost, "/extensions/"+mismatchExt.ID.String()+"/fn/ping", `{}`)
		if fnResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 extension_error\ngot:\n%d %s", fnResp.Code, fnResp.Body.String())
		}
		var errBody map[string]any
		decodeResponse(t, fnResp, &errBody)
		if errBody["error"] != "extension_error" {
			t.Fatalf("\nwanted:\nerror=extension_error\ngot:\n%v", errBody)
		}
	})
}

func TestExtensionFnRoute_RPCAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("should handle empty body, JSON sentinels, marasi.error, NaN/Inf, size limits, readonly, tokens, statuses, and busy queue", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		projectToken := formatProjectToken(server.RunID(), 1)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/rpc","name":"RPC Tool","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"echo": {"readonly": true},
					"ret_nil": {"readonly": true},
					"ret_empty": {"readonly": true},
					"ret_sentinels": {"readonly": true},
					"ret_nan": {"readonly": true},
					"big_resp": {"readonly": true},
					"err_default": {"readonly": true},
					"err_422": {"readonly": true},
					"err_401": {"readonly": true},
					"ro_write_state": {"readonly": true},
					"ro_emit": {"readonly": true},
					"write_state": {"readonly": false},
					"read_state": {"readonly": true},
					"sleep": {"readonly": false}
				}
			}`,
			"hooks.lua": `return { request = function(req) marasi:state():incr("hook_hits") end }`,
			"routes.lua": `
return {
	echo = {
		readonly = true,
		handler = function(input)
			return { input = input, id = marasi.id(), has_config = (marasi.config ~= nil), has_ext_id = (extension_id ~= nil) }
		end,
	},
	ret_nil = { readonly = true, handler = function() return nil end },
	ret_empty = { readonly = true, handler = function() return {} end },
	ret_sentinels = {
		readonly = true,
		handler = function()
			return {
				obj = marasi.empty_object(),
				arr = {},
				nothing = marasi.null,
				bin = marasi.bytes("abc"),
			}
		end,
	},
	ret_nan = { readonly = true, handler = function() return { bad = 0/0 } end },
	big_resp = {
		readonly = true,
		handler = function()
			local chunk = marasi.strings["repeat"](marasi.strings, "x", 512 * 1024)
			local arr = {}
			for i = 1, 34 do arr[i] = chunk end
			return arr
		end,
	},
	err_default = { readonly = true, handler = function() marasi.error("bad_arg", "missing name") end },
	err_422 = { readonly = true, handler = function() marasi.error("validation_failed", "bad email", 422) end },
	err_401 = { readonly = true, handler = function() marasi.error("spoof_auth", "nope", 401) end },
	ro_write_state = { readonly = true, handler = function() marasi:state():set("x", 1) end },
	ro_emit = { readonly = true, handler = function() marasi:emit("ev", {}) end },
	write_state = function(input)
		marasi:state():set("k", input.v)
		return { ok = true }
	end,
	read_state = { readonly = true, handler = function() return { k = marasi:state():get("k") or marasi.null } end },
	sleep = function(input)
		marasi.utils:sleep(input.ms or 200)
		return { done = true }
	end,
}
`,
		})
		if ext.Status != domain.ExtensionStatusEnabled || ext.ExtensionToken == "" {
			t.Fatalf("\nwanted:\nenabled with token\ngot:\n%+v", ext)
		}

		basePath := "/extensions/" + ext.ID.String() + "/fn/"
		validHeaders := map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": ext.ExtensionToken,
		}

		// 1. Empty body treated as {} + Go-bound identity checks.
		emptyResp := requestControlAPIWithHeaders(server, http.MethodPost, basePath+"echo", "", validHeaders)
		if emptyResp.Code != http.StatusOK {
			t.Fatalf("empty body echo: %d %s", emptyResp.Code, emptyResp.Body.String())
		}
		var echoGot map[string]any
		decodeResponse(t, emptyResp, &echoGot)
		if echoGot["id"] != ext.ID.String() || echoGot["has_config"] != false || echoGot["has_ext_id"] != false {
			t.Fatalf("\nwanted:\nid=%s has_config=false has_ext_id=false\ngot:\n%#v", ext.ID, echoGot)
		}
		if _, isEmptyArr := echoGot["input"].([]any); !isEmptyArr {
			// Empty {} decoded into Lua table {} re-encodes as [] on echo.
			t.Fatalf("expected input to be empty table, got %T %#v", echoGot["input"], echoGot["input"])
		}

		// 2. Raw JSON returns: nil -> null, {} -> [], sentinels.
		nilResp := requestControlAPI(server, http.MethodPost, basePath+"ret_nil", "")
		if nilResp.Code != http.StatusOK || strings.TrimSpace(nilResp.Body.String()) != "null" {
			t.Fatalf("\nwanted:\n200 null\ngot:\n%d %q", nilResp.Code, nilResp.Body.String())
		}
		emptyArrResp := requestControlAPI(server, http.MethodPost, basePath+"ret_empty", "")
		if emptyArrResp.Code != http.StatusOK || strings.TrimSpace(emptyArrResp.Body.String()) != "[]" {
			t.Fatalf("\nwanted:\n200 []\ngot:\n%d %q", emptyArrResp.Code, emptyArrResp.Body.String())
		}
		sentResp := requestControlAPI(server, http.MethodPost, basePath+"ret_sentinels", "")
		if sentResp.Code != http.StatusOK || strings.TrimSpace(sentResp.Body.String()) != `{"arr":[],"bin":"YWJj","nothing":null,"obj":{}}` {
			t.Fatalf("\nwanted:\n200 sentinels JSON\ngot:\n%d %s", sentResp.Code, sentResp.Body.String())
		}

		// 3. NaN/Inf fails cleanly via buffered JSON encoding (500 internal_server_error, NOT 200).
		nanResp := requestControlAPI(server, http.MethodPost, basePath+"ret_nan", "")
		if nanResp.Code != http.StatusInternalServerError {
			t.Fatalf("\nwanted:\n500 internal_server_error on NaN\ngot:\n%d %s", nanResp.Code, nanResp.Body.String())
		}

		// 4. marasi.error(code, message, status?) (400 default, 422 custom, 401 rejected as lua_error).
		err400 := requestControlAPI(server, http.MethodPost, basePath+"err_default", "")
		if err400.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", err400.Code, err400.Body.String())
		}
		var e400 map[string]string
		decodeResponse(t, err400, &e400)
		if e400["error"] != "bad_arg" || e400["message"] != "missing name" {
			t.Fatalf("\nwanted:\nbad_arg / missing name\ngot:\n%#v", e400)
		}

		err422 := requestControlAPI(server, http.MethodPost, basePath+"err_422", "")
		if err422.Code != http.StatusUnprocessableEntity {
			t.Fatalf("\nwanted:\n422\ngot:\n%d %s", err422.Code, err422.Body.String())
		}
		var e422 map[string]string
		decodeResponse(t, err422, &e422)
		if e422["error"] != "validation_failed" || e422["message"] != "bad email" {
			t.Fatalf("\nwanted:\nvalidation_failed / bad email\ngot:\n%#v", e422)
		}

		err401 := requestControlAPI(server, http.MethodPost, basePath+"err_401", "")
		if err401.Code == http.StatusUnauthorized {
			t.Fatalf("\nwanted:\n401 forbidden from marasi.error\ngot:\n401 %s", err401.Body.String())
		}
		var e401 map[string]string
		decodeResponse(t, err401, &e401)
		if err401.Code != http.StatusBadRequest || e401["error"] != "lua_error" {
			t.Fatalf("\nwanted:\n400 lua_error for disallowed 401 status\ngot:\n%d %#v", err401.Code, e401)
		}

		// 5. readonly enforcement via HTTP RPC.
		for _, route := range []string{"ro_write_state", "ro_emit"} {
			r := requestControlAPI(server, http.MethodPost, basePath+route, "")
			if r.Code != http.StatusBadRequest {
				t.Fatalf("%s: wanted 400 lua_error, got %d %s", route, r.Code, r.Body.String())
			}
			var body map[string]string
			decodeResponse(t, r, &body)
			if body["error"] != "lua_error" || !strings.Contains(body["message"], "readonly") {
				t.Fatalf("%s: wanted lua_error mentioning readonly, got %#v", route, body)
			}
		}

		// 6. Unknown route -> 404 function_not_found.
		notFound := requestControlAPI(server, http.MethodPost, basePath+"does_not_exist", `{}`)
		if notFound.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 function_not_found\ngot:\n%d %s", notFound.Code, notFound.Body.String())
		}
		var nfBody map[string]string
		decodeResponse(t, notFound, &nfBody)
		if nfBody["error"] != "function_not_found" {
			t.Fatalf("\nwanted:\nfunction_not_found\ngot:\n%#v", nfBody)
		}

		// 7. Request > 4 MiB -> 413 request_too_large.
		oversizedReq := bytes.Repeat([]byte("a"), (4<<20)+16)
		tooBigReq := requestControlAPIBytes(server, http.MethodPost, basePath+"echo", oversizedReq, map[string]string{"Content-Type": "application/json"})
		if tooBigReq.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("\nwanted:\n413 request_too_large\ngot:\n%d %s", tooBigReq.Code, tooBigReq.Body.String())
		}
		var bigReqBody map[string]string
		decodeResponse(t, tooBigReq, &bigReqBody)
		if bigReqBody["error"] != "request_too_large" {
			t.Fatalf("\nwanted:\nrequest_too_large\ngot:\n%#v", bigReqBody)
		}

		// 8. Response > 16 MiB -> 413 response_too_large.
		tooBigResp := requestControlAPI(server, http.MethodPost, basePath+"big_resp", `{}`)
		if tooBigResp.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("\nwanted:\n413 response_too_large\ngot:\n%d %s", tooBigResp.Code, tooBigResp.Body.String())
		}
		var bigRespBody map[string]string
		decodeResponse(t, tooBigResp, &bigRespBody)
		if bigRespBody["error"] != "response_too_large" {
			t.Fatalf("\nwanted:\nresponse_too_large\ngot:\n%#v", bigRespBody)
		}

		// 9. Precondition tokens: stale project token -> 409 project_changed, stale ext token -> 409 extension_changed.
		badProj := requestControlAPIWithHeaders(server, http.MethodPost, basePath+"echo", `{}`, map[string]string{
			"X-Marasi-Project-Token": "wrong.999",
		})
		if badProj.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", badProj.Code, badProj.Body.String())
		}
		badExt := requestControlAPIWithHeaders(server, http.MethodPost, basePath+"echo", `{}`, map[string]string{
			"X-Marasi-Extension-Token": "stale-token",
		})
		assertExtensionChanged(t, badExt)

		// 10. Queue saturation (16 waiters) -> 17th returns 503 extension_busy.
		extRT := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if extRT == nil {
			t.Fatalf("\nwanted:\nloaded extension runtime %s\ngot:\nnil", ext.ID)
		}
		holderCtx, cancelHolder := context.WithCancel(context.Background())
		defer cancelHolder()
		holderDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, basePath+"sleep", strings.NewReader(`{"ms":5000}`)).WithContext(holderCtx)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			holderDone <- rec.Code
		}()
		lockDeadline := time.Now().Add(5 * time.Second)
		for {
			if locked, _ := extRT.RoutesLockState(); locked {
				break
			}
			if time.Now().After(lockDeadline) {
				t.Fatalf("\nwanted:\nroutes VM locked by holder\ngot:\nunlocked")
			}
			time.Sleep(5 * time.Millisecond)
		}

		waiterCtx, cancelWaiters := context.WithCancel(context.Background())
		defer cancelWaiters()
		var waiterWG sync.WaitGroup
		for range extensions.DefaultRoutesMaxWaiters {
			waiterWG.Add(1)
			go func() {
				defer waiterWG.Done()
				req := httptest.NewRequest(http.MethodPost, basePath+"sleep", strings.NewReader(`{"ms":10}`)).WithContext(waiterCtx)
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
			}()
		}
		waiterDeadline := time.Now().Add(5 * time.Second)
		for {
			_, waiters := extRT.RoutesLockState()
			if waiters == extensions.DefaultRoutesMaxWaiters {
				break
			}
			if time.Now().After(waiterDeadline) {
				t.Fatalf("\nwanted:\n%d parked waiters\ngot:\n%d", extensions.DefaultRoutesMaxWaiters, waiters)
			}
			time.Sleep(5 * time.Millisecond)
		}

		busyResp := requestControlAPI(server, http.MethodPost, basePath+"sleep", `{"ms":10}`)
		if busyResp.Code != http.StatusServiceUnavailable {
			t.Fatalf("\nwanted:\n503 extension_busy\ngot:\n%d %s", busyResp.Code, busyResp.Body.String())
		}
		var busyBody map[string]string
		decodeResponse(t, busyResp, &busyBody)
		if busyBody["error"] != "extension_busy" {
			t.Fatalf("\nwanted:\n503 extension_busy\ngot:\n%#v", busyBody)
		}

		cancelWaiters()
		waiterWG.Wait()
		cancelHolder()
		<-holderDone

		// 11. State clears when disabled and re-enabled; disabled/untrusted/removed return 409.
		if resp := requestControlAPI(server, http.MethodPost, basePath+"write_state", `{"v":"persisted-while-loaded"}`); resp.Code != http.StatusOK {
			t.Fatalf("write_state: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/enable", `{"enabled":false}`); resp.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", resp.Code, resp.Body.String())
		}
		disabledResp := requestControlAPI(server, http.MethodPost, basePath+"read_state", `{}`)
		if disabledResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 extension_disabled\ngot:\n%d %s", disabledResp.Code, disabledResp.Body.String())
		}
		var disBody map[string]string
		decodeResponse(t, disabledResp, &disBody)
		if disBody["error"] != "extension_disabled" {
			t.Fatalf("\nwanted:\nextension_disabled\ngot:\n%#v", disBody)
		}

		// Re-enable -> state must have been cleared on unload!
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/enable", `{"enabled":true}`); resp.Code != http.StatusOK {
			t.Fatalf("re-enable: %d %s", resp.Code, resp.Body.String())
		}
		afterReenable := requestControlAPI(server, http.MethodPost, basePath+"read_state", `{}`)
		if afterReenable.Code != http.StatusOK {
			t.Fatalf("read_state after re-enable: %d %s", afterReenable.Code, afterReenable.Body.String())
		}
		var stateAfter map[string]any
		decodeResponse(t, afterReenable, &stateAfter)
		if stateAfter["k"] != nil {
			t.Fatalf("\nwanted:\ncleared state after disable/re-enable\ngot:\n%#v", stateAfter)
		}

		// Untrusted extension returns 409 extension_untrusted.
		untrustedZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/untrusted-fn","name":"Untrusted","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"ping":{}}}`,
			"routes.lua":    `return { ping = function() return 1 end }`,
		})
		uInst := requestControlAPIBytes(server, http.MethodPost, "/extensions", untrustedZip, map[string]string{"Content-Type": "application/zip"})
		if uInst.Code != http.StatusOK {
			t.Fatalf("install untrusted: %d %s", uInst.Code, uInst.Body.String())
		}
		var uDTO extensionInstallationDetail
		decodeResponse(t, uInst, &uDTO)
		uFn := requestControlAPI(server, http.MethodPost, "/extensions/"+uDTO.ID.String()+"/fn/ping", `{}`)
		if uFn.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 extension_untrusted\ngot:\n%d %s", uFn.Code, uFn.Body.String())
		}
		var uErr map[string]string
		decodeResponse(t, uFn, &uErr)
		if uErr["error"] != "extension_untrusted" {
			t.Fatalf("\nwanted:\nextension_untrusted\ngot:\n%#v", uErr)
		}

		// Removed extension returns 409 extension_removed.
		if delResp := requestControlAPI(server, http.MethodDelete, "/extensions/"+ext.ID.String(), ""); delResp.Code != http.StatusOK {
			t.Fatalf("uninstall: %d %s", delResp.Code, delResp.Body.String())
		}
		remFn := requestControlAPI(server, http.MethodPost, basePath+"read_state", `{}`)
		if remFn.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 extension_removed\ngot:\n%d %s", remFn.Code, remFn.Body.String())
		}
		var remErr map[string]string
		decodeResponse(t, remFn, &remErr)
		if remErr["error"] != "extension_removed" {
			t.Fatalf("\nwanted:\nextension_removed\ngot:\n%#v", remErr)
		}

		// Unknown installation UUID returns 404 not_found.
		missingFn := requestControlAPI(server, http.MethodPost, "/extensions/"+uuid.Must(uuid.NewV7()).String()+"/fn/ping", `{}`)
		if missingFn.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 not_found\ngot:\n%d %s", missingFn.Code, missingFn.Body.String())
		}

		_ = lifecycle
	})

	t.Run("should not log an ERROR proxy log when the HTTP caller disconnects", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		startProxyDBWriter(t, lifecycle.proxy)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/disconnect","name":"Disconnect","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"sleep":{}}}`,
			"routes.lua": `return {
	sleep = function(input)
		marasi.utils:sleep(input.ms or 5000)
		return { ok = true }
	end,
}`,
		})
		extRT := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if extRT == nil {
			t.Fatalf("\nwanted:\nloaded extension runtime %s\ngot:\nnil", ext.ID)
		}

		reqCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/sleep", strings.NewReader(`{"ms":5000}`)).WithContext(reqCtx)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
		}()

		deadline := time.Now().Add(5 * time.Second)
		for {
			if locked, _ := extRT.RoutesLockState(); locked {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("\nwanted:\nroutes VM locked\ngot:\nunlocked")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		<-done

		// Flush any queued proxy logs via a marker write so DBWriteChannel drains.
		if err := lifecycle.proxy.WriteLog("INFO", "disconnect-marker"); err != nil {
			t.Fatalf("WriteLog: %v", err)
		}
		pollDeadline := time.Now().Add(5 * time.Second)
		var logsBody string
		for time.Now().Before(pollDeadline) {
			logsResp := requestControlAPI(server, http.MethodGet, "/logs", "")
			logsBody = logsResp.Body.String()
			if strings.Contains(logsBody, "disconnect-marker") {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if strings.Contains(logsBody, "Running route sleep") {
			t.Fatalf("\nwanted:\nno ERROR proxy log for disconnected caller\ngot:\n%s", logsBody)
		}
	})
}

func TestExtensionFnRoute_CheckJSONUnmarshalError(t *testing.T) {
	t.Parallel()
	server, _, _, _ := newProjectOpenServer(t)
	ext := installAndApprovePackage(t, server, map[string]string{
		"manifest.json": `{"id":"tfkr/badjson","name":"BadJSON","version":"1.0.0"}`,
		"index.json":    `{"hooks":[],"routes":{"echo":{}}}`,
		"routes.lua":    `return { echo = function(x) return x end }`,
	})
	resp := requestControlAPI(server, http.MethodPost, "/extensions/"+ext.ID.String()+"/fn/echo", `{not valid json`)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("\nwanted:\n400 invalid_extension_request\ngot:\n%d %s", resp.Code, resp.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["error"] != "invalid_extension_request" {
		t.Fatalf("\nwanted:\ninvalid_extension_request\ngot:\n%#v", body)
	}
}
