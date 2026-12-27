package extensions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestRequestBuilder_PermissionAndVMGates(t *testing.T) {
	t.Parallel()

	t.Run("should require network permission and reject readonly routes and Hooks VM send()", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("pong:" + r.Header.Get("X-From")))
		}))
		defer origin.Close()

		// 1. Without network permission, marasi:request_builder() is rejected in both VMs.
		rtNoNet, proxyNoNet := newPackagedTestRuntime(t, "tfkr/no-net")
		proxyNoNet.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }
		err := rtNoNet.PreparePackage(context.Background(), proxyNoNet, nil, PackageSpec{
			PackageID: "tfkr/no-net",
			HooksLua: strPtr(`
return {
	request = function(req)
		local ok, err = pcall(function() marasi:request_builder(req) end)
		marasi:state():set("hook_ok", ok)
		marasi:state():set("hook_err", tostring(err))
	end,
}
`),
			RoutesLua: strPtr(`
return {
	try_net = function()
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send()
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{"try_net": {ReadOnly: false}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage no-net: %v", err)
		}
		if err := rtNoNet.CallRequestHandler(&Request{
			Request:  httptest.NewRequest(http.MethodGet, "http://example.com/", nil),
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		rawOK, _ := rtNoNet.currentGeneration().state.GetRaw("hook_ok")
		rawErr, _ := rtNoNet.currentGeneration().state.GetRaw("hook_err")
		var hookErr string
		_ = json.Unmarshal(rawErr, &hookErr)
		if string(rawOK) != "false" || !strings.Contains(hookErr, `permission "network"`) {
			t.Fatalf("\nwanted:\nfalse with permission network error\ngot:\nok=%s err=%s", rawOK, hookErr)
		}
		if _, err := rtNoNet.CallRoute(context.Background(), "try_net", nil); err == nil || !strings.Contains(err.Error(), `permission "network"`) {
			t.Fatalf("\nwanted:\nnetwork permission error from Routes VM\ngot:\n%v", err)
		}

		// 2. With network permission:
		//    - Hooks VM rejects blocking send()
		//    - Routes VM readonly route rejects marasi:request_builder() (EffectNetwork)
		//    - Routes VM writable route allows send() and cloning from req in Hooks VM send_async()
		rtNet, proxyNet := newPackagedTestRuntime(t, "tfkr/with-net")
		proxyNet.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }
		err = rtNet.PreparePackage(context.Background(), proxyNet, nil, PackageSpec{
			PackageID: "tfkr/with-net",
			HooksLua: strPtr(`
return {
	request = function(req)
		local ok, err = pcall(function()
			marasi:request_builder(req):set_url("` + origin.URL + `"):send()
		end)
		marasi:state():set("hook_send_ok", ok)
		marasi:state():set("hook_send_err", tostring(err))
		marasi:request_builder(req):set_url("` + origin.URL + `"):send_async(function(res, send_err)
			assert(send_err == nil)
			marasi:state():set("hook_async_body", res:body())
		end)
	end,
}
`),
			RoutesLua: strPtr(`
return {
	ro_builder = {
		readonly = true,
		handler = function()
			marasi:request_builder()
		end,
	},
	send_now = function()
		local res, err = marasi:request_builder()
			:set_method("GET")
			:set_url("` + origin.URL + `")
			:add_header("X-From", "route")
			:send()
		assert(err == nil, tostring(err))
		return { status = res:status_code(), body = res:body() }
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"ro_builder": {ReadOnly: true},
					"send_now":   {ReadOnly: false},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("PreparePackage with-net: %v", err)
		}

		// Readonly route must reject marasi:request_builder() itself (EffectNetwork).
		if _, err := rtNet.CallRoute(context.Background(), "ro_builder", nil); err == nil || !strings.Contains(err.Error(), "readonly") {
			t.Fatalf("\nwanted:\nreadonly rejection for marasi:request_builder\ngot:\n%v", err)
		}

		// Writable route blocking send() succeeds.
		got, err := rtNet.CallRoute(context.Background(), "send_now", nil)
		if err != nil {
			t.Fatalf("send_now: %v", err)
		}
		m := got.(map[string]any)
		if m["status"] != float64(200) || m["body"] != "pong:route" {
			t.Fatalf("\nwanted:\n200 pong:route\ngot:\n%#v", m)
		}

		// Hooks VM rejects blocking send() and allows send_async() cloning req headers.
		req := httptest.NewRequest(http.MethodGet, "http://example.com/orig", nil)
		req.Header.Set("X-From", "hook")
		if err := rtNet.CallRequestHandler(&Request{Request: req, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		rtNet.WaitExecution()

		st := rtNet.currentGeneration().state
		rawSendOK, _ := st.GetRaw("hook_send_ok")
		rawSendErr, _ := st.GetRaw("hook_send_err")
		if string(rawSendOK) != "false" || !strings.Contains(string(rawSendErr), "Routes VM") {
			t.Fatalf("\nwanted:\nHooks VM send() refused\ngot:\nok=%s err=%s", rawSendOK, rawSendErr)
		}
		rawAsyncBody, _ := st.GetRaw("hook_async_body")
		var asyncBody string
		_ = json.Unmarshal(rawAsyncBody, &asyncBody)
		if asyncBody != "pong:hook" {
			t.Fatalf("\nwanted:\npong:hook from send_async\ngot:\n%q", asyncBody)
		}
	})
}

func TestRequestBuilder_SendAsyncConcurrencyCap(t *testing.T) {
	t.Parallel()

	t.Run("should cap concurrent send_async at 32 per Extension across Hooks and Routes VMs and release slots on completion", func(t *testing.T) {
		release := make(chan struct{})
		var inFlight atomic.Int32
		allArrived := make(chan struct{})
		var arrivedOnce sync.Once

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if inFlight.Add(1) == MaxConcurrentAsyncRequests {
				arrivedOnce.Do(func() { close(allArrived) })
			}
			<-release
			_, _ = w.Write([]byte("ok"))
		}))
		defer origin.Close()

		rt, proxy := newPackagedTestRuntime(t, "tfkr/async-cap")
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/async-cap",
			HooksLua: strPtr(`
return {
	request = function(req)
		-- Fire 16 concurrent send_async from Hooks VM.
		for i = 1, 16 do
			marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function(res, err)
				assert(err == nil)
				marasi:state():incr("done", 1)
			end)
		end
	end,
}
`),
			RoutesLua: strPtr(`
return {
	fire = function(input)
		local n = input.n or 1
		for i = 1, n do
			marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function(res, err)
				assert(err == nil)
				marasi:state():incr("done", 1)
			end)
		end
		return { ok = true }
	end,
	done_count = {
		readonly = true,
		handler = function()
			return { done = marasi:state():get("done") or 0 }
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"fire":       {ReadOnly: false},
					"done_count": {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// 16 from Hooks VM...
		if err := rt.CallRequestHandler(&Request{
			Request:  httptest.NewRequest(http.MethodGet, "http://example.com/", nil),
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		// ...plus 16 from Routes VM = 32 concurrent in-flight requests!
		if _, err := rt.CallRoute(context.Background(), "fire", map[string]any{"n": 16}); err != nil {
			t.Fatalf("fire 16: %v", err)
		}

		select {
		case <-allArrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for 32 in-flight requests (got %d)", inFlight.Load())
		}

		// The 33rd concurrent send_async must raise a Lua error.
		if _, err := rt.CallRoute(context.Background(), "fire", map[string]any{"n": 1}); err == nil {
			t.Fatal("\nwanted:\nLua error when exceeding 32 concurrent send_async cap\ngot:\nnil")
		} else if !strings.Contains(err.Error(), "32") {
			t.Fatalf("\nwanted:\nerror mentioning cap of 32\ngot:\n%v", err)
		}

		// Release all 32 requests and wait for completion.
		close(release)
		rt.WaitExecution()

		got, err := rt.CallRoute(context.Background(), "done_count", nil)
		if err != nil {
			t.Fatalf("done_count: %v", err)
		}
		if got.(map[string]any)["done"] != float64(32) {
			t.Fatalf("\nwanted:\n32 completed callbacks\ngot:\n%#v", got)
		}

		// Slots released: firing another send_async succeeds.
		if _, err := rt.CallRoute(context.Background(), "fire", map[string]any{"n": 1}); err != nil {
			t.Fatalf("fire after release: %v", err)
		}
		rt.WaitExecution()
		got, _ = rt.CallRoute(context.Background(), "done_count", nil)
		if got.(map[string]any)["done"] != float64(33) {
			t.Fatalf("\nwanted:\n33 completed callbacks\ngot:\n%#v", got)
		}
	})
}

func TestRequestBuilder_SendAsyncCallbackBudgetReloadAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("should run callback under originating VM budget and route errors to both extension.log and Proxy logs", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("hi"))
		}))
		defer origin.Close()

		var proxyLogsMu sync.Mutex
		var proxyLogs []string

		rt, proxy := newPackagedTestRuntime(t, "tfkr/async-err")
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }
		proxy.WriteLogFunc = func(level, message string, _ ...func(*domain.Log) error) error {
			proxyLogsMu.Lock()
			proxyLogs = append(proxyLogs, level+" "+message)
			proxyLogsMu.Unlock()
			return nil
		}

		var onLogMu sync.Mutex
		var onLogs []ExtensionLog
		rt.OnLog = func(entry ExtensionLog) error {
			onLogMu.Lock()
			onLogs = append(onLogs, entry)
			onLogMu.Unlock()
			return nil
		}
		rt.SetHooksBudget(80 * time.Millisecond)

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/async-err",
			HooksLua: strPtr(`
return {
	request = function(req)
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function()
			-- Spin past the 80ms Hooks VM budget.
			while true do end
		end)
	end,
}
`),
			RoutesLua: strPtr(`
return {
	boom = function()
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function()
			error("route_cb_boom")
		end)
		return { ok = true }
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{"boom": {ReadOnly: false}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// 1. Trigger Hooks VM callback timeout.
		if err := rt.CallRequestHandler(&Request{
			Request:  httptest.NewRequest(http.MethodGet, "http://example.com/", nil),
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		// 2. Trigger Routes VM callback Lua error.
		if _, err := rt.CallRoute(context.Background(), "boom", nil); err != nil {
			t.Fatalf("boom: %v", err)
		}
		rt.WaitExecution()

		// Verify extension.log ring buffer received both errors with right sources.
		ringLogs := rt.LogSnapshot()
		var sawHookTimeout, sawRouteBoom bool
		for _, entry := range ringLogs {
			if entry.Level == ExtensionLogLevelError && entry.Source == ExtensionLogSourceHook && strings.Contains(entry.Text, "deadline") {
				sawHookTimeout = true
			}
			if entry.Level == ExtensionLogLevelError && entry.Source == ExtensionLogSourceRoute && strings.Contains(entry.Text, "route_cb_boom") {
				sawRouteBoom = true
			}
		}
		if !sawHookTimeout {
			t.Errorf("\nwanted:\nhook timeout error in extension.log ring buffer\ngot:\n%+v", ringLogs)
		}
		if !sawRouteBoom {
			t.Errorf("\nwanted:\nroute_cb_boom error in extension.log ring buffer\ngot:\n%+v", ringLogs)
		}

		// Verify Proxy logs received both callback errors too.
		proxyLogsMu.Lock()
		joinedProxy := strings.Join(proxyLogs, "\n")
		proxyLogsMu.Unlock()
		if !strings.Contains(joinedProxy, "route_cb_boom") {
			t.Errorf("\nwanted:\nroute_cb_boom in Proxy logs\ngot:\n%s", joinedProxy)
		}
		if !strings.Contains(joinedProxy, "deadline") {
			t.Errorf("\nwanted:\ntimeout error in Proxy logs\ngot:\n%s", joinedProxy)
		}
	})

	t.Run("should skip send_async callback cleanly without logging error if Extension reloads or unloads before completion", func(t *testing.T) {
		arrived := make(chan struct{})
		release := make(chan struct{})
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(arrived)
			<-release
			_, _ = w.Write([]byte("late"))
		}))
		defer origin.Close()

		var proxyLogsMu sync.Mutex
		var proxyLogs []string
		rt, proxy := newPackagedTestRuntime(t, "tfkr/async-reload")
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }
		proxy.WriteLogFunc = func(level, message string, _ ...func(*domain.Log) error) error {
			proxyLogsMu.Lock()
			proxyLogs = append(proxyLogs, level+" "+message)
			proxyLogsMu.Unlock()
			return nil
		}

		spec := PackageSpec{
			PackageID: "tfkr/async-reload",
			RoutesLua: strPtr(`
return {
	start = function()
		marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function()
			error("should_never_run")
		end)
		return { started = true }
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"start": {ReadOnly: false}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionNetwork},
		}
		if err := rt.PreparePackage(context.Background(), proxy, nil, spec); err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		if _, err := rt.CallRoute(context.Background(), "start", nil); err != nil {
			t.Fatalf("start: %v", err)
		}
		<-arrived

		// Reload the extension while the async request is in flight.
		if err := rt.ReloadPackage(context.Background(), spec, nil); err != nil {
			t.Fatalf("ReloadPackage: %v", err)
		}
		close(release)
		rt.WaitExecution()

		if logs := rt.LogSnapshot(); len(logs) != 0 {
			t.Fatalf("\nwanted:\n0 extension logs after clean skip on reload\ngot:\n%+v", logs)
		}
		proxyLogsMu.Lock()
		defer proxyLogsMu.Unlock()
		if len(proxyLogs) != 0 {
			t.Fatalf("\nwanted:\n0 proxy logs after clean skip on reload\ngot:\n%v", proxyLogs)
		}
	})
}

func TestRequestBuilder_ReferenceIncludesRequestBuilder(t *testing.T) {
	ref := Reference()
	var found bool
	for _, lib := range ref.Libraries {
		if lib.Name != "marasi" {
			continue
		}
		for _, fn := range lib.Functions {
			if fn.Name == "request_builder" {
				found = true
				if fn.Permission != domain.PermissionNetwork {
					t.Errorf("\nwanted:\nPermissionNetwork\ngot:\n%q", fn.Permission)
				}
				if fn.Effect != EffectNetwork {
					t.Errorf("\nwanted:\nEffectNetwork\ngot:\n%q", fn.Effect)
				}
				if fn.VM != VMBoth {
					t.Errorf("\nwanted:\nVMBoth\ngot:\n%q", fn.VM)
				}
			}
		}
	}
	if !found {
		t.Fatal("marasi:request_builder missing from Reference()")
	}
}
