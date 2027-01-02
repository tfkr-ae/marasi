package extensions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

func TestDualVM_OnLoadLifecycleHook(t *testing.T) {
	t.Run("should run on_load in Routes VM before traffic hooks activate and exclude it from CallRoute", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/onload-hydrate")

		hooksLua := `
local S = marasi.strings
return {
	request = function(req)
		local role = marasi:state():get("role")
		marasi:state():set("seen_in_hook", S:upper(role or "missing"))
	end,
}
`
		routesLua := `
return {
	on_load = function()
		marasi:state():set("role", "admin")
		marasi:state():incr("load_count")
	end,
	inspect = {
		readonly = true,
		handler = function()
			return {
				role = marasi:state():get("role"),
				load_count = marasi:state():get("load_count"),
				seen_in_hook = marasi:state():get("seen_in_hook"),
			}
		end,
	},
}
`
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/onload-hydrate",
			HooksLua:  strPtr(hooksLua),
			RoutesLua: strPtr(routesLua),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{"inspect": {ReadOnly: true}},
				OnLoad: true,
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// on_load is excluded from external CallRoute / HasRoute.
		if rt.HasRoute(domain.ExtensionLifecycleOnLoad) {
			t.Fatal("\nwanted:\nHasRoute(\"on_load\") == false\ngot:\ntrue")
		}
		if _, err := rt.CallRoute(context.Background(), domain.ExtensionLifecycleOnLoad, map[string]any{}); !errors.Is(err, ErrRouteNotFound) {
			t.Fatalf("\nwanted:\nErrRouteNotFound for CallRoute(on_load)\ngot:\n%v", err)
		}

		// First traffic hook immediately sees hydrated state from on_load.
		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://example.com/", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		got, err := rt.CallRoute(context.Background(), "inspect", map[string]any{})
		if err != nil {
			t.Fatalf("CallRoute inspect: %v", err)
		}
		m := got.(map[string]any)
		if m["role"] != "admin" || m["load_count"] != float64(1) || m["seen_in_hook"] != "ADMIN" {
			t.Fatalf("\nwanted:\nrole=admin load_count=1 seen_in_hook=ADMIN\ngot:\n%#v", m)
		}
	})

	t.Run("should log on_load runtime errors and timeouts to rig logs without failing PreparePackage", func(t *testing.T) {
		t.Run("should log runtime error without failing PreparePackage", func(t *testing.T) {
			rt, proxy := newPackagedTestRuntime(t, "tfkr/onload-err")
			err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
				PackageID: "tfkr/onload-err",
				RoutesLua: strPtr(`
return {
	on_load = function()
		error("hydrate failed cleanly")
	end,
	ping = function() return { ok = true } end,
}
`),
				Index: &domain.ExtensionIndex{
					Hooks:  []domain.ExtensionHook{},
					Routes: map[string]domain.ExtensionIndexRoute{"ping": {}},
					OnLoad: true,
				},
			})
			if err != nil {
				t.Fatalf("\nwanted:\nPreparePackage to succeed despite on_load error\ngot:\n%v", err)
			}
			// Route must still be callable.
			got, err := rt.CallRoute(context.Background(), "ping", nil)
			if err != nil || got.(map[string]any)["ok"] != true {
				t.Fatalf("ping after failed on_load: %v %#v", err, got)
			}
			logs := rt.LogSnapshot()
			found := false
			for _, entry := range logs {
				if entry.Level == ExtensionLogLevelError && entry.Source == ExtensionLogSourceRoute &&
					strings.Contains(entry.Text, "on_load") && strings.Contains(entry.Text, "hydrate failed cleanly") {
					found = true
				}
			}
			if !found {
				t.Fatalf("\nwanted:\nerror log for on_load failure\ngot:\n%+v", logs)
			}
		})

		t.Run("should interrupt startup timeout even when pcall tries to swallow it", func(t *testing.T) {
			rt, proxy := newPackagedTestRuntime(t, "tfkr/onload-timeout")
			rt.SetOnLoadBudget(80 * time.Millisecond)

			start := time.Now()
			err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
				PackageID: "tfkr/onload-timeout",
				RoutesLua: strPtr(`
return {
	on_load = function()
		pcall(function()
			while true do end
		end)
		while true do end
	end,
	ping = function() return { ok = true } end,
}
`),
				Index: &domain.ExtensionIndex{
					Hooks:  []domain.ExtensionHook{},
					Routes: map[string]domain.ExtensionIndexRoute{"ping": {}},
					OnLoad: true,
				},
			})
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("\nwanted:\nPreparePackage to succeed after on_load timeout\ngot:\n%v", err)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("\nwanted:\nprompt on_load timeout interruption\ngot:\n%v", elapsed)
			}
			logs := rt.LogSnapshot()
			found := false
			for _, entry := range logs {
				if entry.Level == ExtensionLogLevelError && entry.Source == ExtensionLogSourceRoute &&
					strings.Contains(entry.Text, "on_load") && strings.Contains(strings.ToLower(entry.Text), "timed out") {
					found = true
				}
			}
			if !found {
				t.Fatalf("\nwanted:\ntimeout error log for on_load\ngot:\n%+v", logs)
			}
		})
	})

	t.Run("should skip on_load when SkipOnLoad is set (disabled rig dry-run probe)", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/onload-skip")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/onload-skip",
			RoutesLua: strPtr(`
return {
	on_load = function()
		marasi:state():set("ran", true)
	end,
	check = function() return { ran = marasi:state():get("ran") == true } end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"check": {}},
				OnLoad: true,
			},
			SkipOnLoad: true,
		})
		if err != nil {
			t.Fatalf("PreparePackage SkipOnLoad: %v", err)
		}
		got, err := rt.CallRoute(context.Background(), "check", nil)
		if err != nil {
			t.Fatalf("CallRoute check: %v", err)
		}
		if got.(map[string]any)["ran"] != false {
			t.Fatalf("\nwanted:\non_load skipped\ngot:\n%#v", got)
		}
	})
}

func TestDualVM_DispatchFromHooks(t *testing.T) {
	t.Run("should asynchronously dispatch from hooks and send_async callbacks without blocking traffic", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("async-body"))
		}))
		defer origin.Close()

		rt, proxy := newPackagedTestRuntime(t, "tfkr/dispatch-basic")
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }

		hooksLua := fmt.Sprintf(`
return {
	request = function(req)
		local queued = marasi:dispatch("record", { source = "hook", path = req:path() })
		assert(queued == true, "dispatch should return true when queued")
		local queuedDefault = marasi:dispatch("default_arg")
		assert(queuedDefault == true)
		marasi:request_builder():set_method("GET"):set_url(%q):send_async(function(res, err)
			if err == nil and res ~= nil then
				marasi:dispatch("record", { source = "send_async", status = res:status_code(), body = res:body() })
			end
		end)
	end,
}
`, origin.URL)
		routesLua := `
return {
	record = function(payload)
		local items = marasi:state():get("items") or {}
		items[#items + 1] = payload
		marasi:state():set("items", items)
		return { count = #items }
	end,
	default_arg = function(payload)
		assert(type(payload) == "table", "omitted dispatch payload must default to {}")
		marasi:state():incr("default_calls")
	end,
	read = {
		readonly = true,
		handler = function()
			return {
				items = marasi:state():get("items") or {},
				default_calls = marasi:state():get("default_calls") or 0,
			}
		end,
	},
}
`
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/dispatch-basic",
			HooksLua:  strPtr(hooksLua),
			RoutesLua: strPtr(routesLua),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"record":      {},
					"default_arg": {},
					"read":        {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://example.com/secret", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		rt.WaitExecution()

		got, err := rt.CallRoute(context.Background(), "read", nil)
		if err != nil {
			t.Fatalf("CallRoute read: %v", err)
		}
		m := got.(map[string]any)
		if m["default_calls"] != float64(1) {
			t.Fatalf("\nwanted:\ndefault_calls=1\ngot:\n%#v", m)
		}
		items, _ := m["items"].([]any)
		if len(items) != 2 {
			t.Fatalf("\nwanted:\n2 dispatched items (hook + send_async)\ngot:\n%#v", items)
		}
		bySource := map[string]map[string]any{}
		for _, raw := range items {
			row := raw.(map[string]any)
			bySource[row["source"].(string)] = row
		}
		if bySource["hook"]["path"] != "/secret" {
			t.Fatalf("\nwanted:\nhook path /secret\ngot:\n%#v", bySource["hook"])
		}
		if bySource["send_async"]["status"] != float64(202) || bySource["send_async"]["body"] != "async-body" {
			t.Fatalf("\nwanted:\nsend_async status 202 body async-body\ngot:\n%#v", bySource["send_async"])
		}
	})

	t.Run("should validate arguments, enforce 256 KiB cap, reject Routes VM calls, and reject on_load dispatch", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/dispatch-validate")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/dispatch-validate",
			HooksLua: strPtr(`
return {
	request = function(req)
		local results = {}
		local function try(name, fn)
			local ok, err = pcall(fn)
			results[name] = { ok = ok, err = ok and "" or tostring(err) }
		end
		try("empty_name", function() marasi:dispatch("", {}) end)
		try("unknown_route", function() marasi:dispatch("nope", {}) end)
		try("on_load_route", function() marasi:dispatch("on_load", {}) end)
		try("non_json", function() marasi:dispatch("sink", { fn = function() end }) end)
		local exact = marasi.strings["repeat"](marasi.strings, "a", 262142) -- JSON string with 2 quotes = 262144 bytes
		try("exact_256k", function() return marasi:dispatch("sink", exact) end)
		local over = marasi.strings["repeat"](marasi.strings, "a", 262143) -- 262145 bytes > 256 KiB
		try("over_256k", function() return marasi:dispatch("sink", over) end)
		marasi:state():set("results", results)
	end,
}
`),
			RoutesLua: strPtr(`
return {
	on_load = function() end,
	sink = function(p) marasi:state():incr("sink_calls") end,
	from_routes = function()
		local ok, err = pcall(function() marasi:dispatch("sink", {}) end)
		return { ok = ok, err = ok and "" or tostring(err) }
	end,
	results = {
		readonly = true,
		handler = function()
			return {
				results = marasi:state():get("results"),
				sink_calls = marasi:state():get("sink_calls") or 0,
			}
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"sink":        {},
					"from_routes": {},
					"results":     {ReadOnly: true},
				},
				OnLoad: true,
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// Calling marasi:dispatch from Routes VM must be refused.
		fromRoutes, err := rt.CallRoute(context.Background(), "from_routes", nil)
		if err != nil {
			t.Fatalf("from_routes: %v", err)
		}
		fr := fromRoutes.(map[string]any)
		if fr["ok"] != false || !strings.Contains(fr["err"].(string), "Hooks VM") {
			t.Fatalf("\nwanted:\nHooks VM refusal in routes.lua\ngot:\n%#v", fr)
		}

		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://example.com/", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		rt.WaitExecution()

		got, err := rt.CallRoute(context.Background(), "results", nil)
		if err != nil {
			t.Fatalf("CallRoute results: %v", err)
		}
		top := got.(map[string]any)
		res := top["results"].(map[string]any)
		if res["empty_name"].(map[string]any)["ok"] != false {
			t.Errorf("empty_name should fail: %#v", res["empty_name"])
		}
		if res["unknown_route"].(map[string]any)["ok"] != false {
			t.Errorf("unknown_route should fail: %#v", res["unknown_route"])
		}
		if res["on_load_route"].(map[string]any)["ok"] != false {
			t.Errorf("on_load_route should fail: %#v", res["on_load_route"])
		}
		if res["non_json"].(map[string]any)["ok"] != false {
			t.Errorf("non_json should fail: %#v", res["non_json"])
		}
		if res["exact_256k"].(map[string]any)["ok"] != true {
			t.Errorf("exact_256k should succeed: %#v", res["exact_256k"])
		}
		if res["over_256k"].(map[string]any)["ok"] != false || !strings.Contains(res["over_256k"].(map[string]any)["err"].(string), "maximum size") {
			t.Errorf("over_256k should fail with size error: %#v", res["over_256k"])
		}
		if top["sink_calls"] != float64(1) {
			t.Errorf("\nwanted:\nsink_calls=1\ngot:\n%#v", top["sink_calls"])
		}
	})

	t.Run("should enforce bounded queue of 64 with drop-newest warning log and non-blocking hooks", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/dispatch-overflow")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/dispatch-overflow",
			HooksLua: strPtr(`
return {
	request = function(req)
		local accepted = 0
		local dropped = 0
		for i = 1, 70 do
			if marasi:dispatch("collect", { seq = i }) then
				accepted = accepted + 1
			else
				dropped = dropped + 1
			end
		end
		marasi:state():set("accepted", accepted)
		marasi:state():set("dropped", dropped)
	end,
}
`),
			RoutesLua: strPtr(`
return {
	hold = function(p)
		marasi:state():set("holding", true)
		marasi.utils:sleep(p.ms or 250)
	end,
	collect = function(p)
		marasi:state():incr("processed")
		marasi:state():set("last_seq", p.seq)
	end,
	stats = {
		readonly = true,
		handler = function()
			return {
				accepted = marasi:state():get("accepted"),
				dropped = marasi:state():get("dropped"),
				processed = marasi:state():get("processed"),
				last_seq = marasi:state():get("last_seq"),
			}
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"hold":    {},
					"collect": {},
					"stats":   {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// Hold the Routes VM lock with a slow route so the dispatch worker stalls on item 1,
		// letting the remaining 64 slots fill and overflow cleanly.
		holdCtx, releaseHold := context.WithCancel(context.Background())
		defer releaseHold()
		holdDone := make(chan struct{})
		go func() {
			defer close(holdDone)
			_, _ = rt.CallRoute(holdCtx, "hold", map[string]any{"ms": 5000})
		}()

		deadline := time.Now().Add(2 * time.Second)
		for {
			locked, _ := rt.RoutesLockState()
			if locked {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for hold route to acquire Routes VM lock")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Dispatch 70 items from Hooks VM: must return promptly without blocking on hold!
		hookStart := time.Now()
		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://example.com/", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		if elapsed := time.Since(hookStart); elapsed > time.Second {
			t.Fatalf("\nwanted:\nnon-blocking dispatch hook\ngot:\n%v", elapsed)
		}

		// Release hold so the dispatch worker drains the accepted items.
		releaseHold()
		<-holdDone
		rt.WaitExecution()

		got, err := rt.CallRoute(context.Background(), "stats", nil)
		if err != nil {
			t.Fatalf("CallRoute stats: %v", err)
		}
		m := got.(map[string]any)
		accepted := int(m["accepted"].(float64))
		dropped := int(m["dropped"].(float64))
		processed := int(m["processed"].(float64))
		lastSeq := int(m["last_seq"].(float64))

		// At most 65 accepted (1 picked up by the worker immediately + 64 in channel buffer), at least 64 accepted, and at least 5 dropped.
		if accepted < MaxExtensionDispatchQueueDepth || accepted > MaxExtensionDispatchQueueDepth+1 {
			t.Fatalf("\nwanted:\naccepted in [%d, %d]\ngot:\n%d (stats=%#v)", MaxExtensionDispatchQueueDepth, MaxExtensionDispatchQueueDepth+1, accepted, m)
		}
		if accepted+dropped != 70 {
			t.Fatalf("\nwanted:\naccepted+dropped == 70\ngot:\n%d+%d", accepted, dropped)
		}
		if processed != accepted || lastSeq != accepted {
			t.Fatalf("\nwanted:\ndrop-newest semantics (processed==accepted==last_seq==%d)\ngot:\nprocessed=%d last_seq=%d", accepted, processed, lastSeq)
		}

		warnCount := 0
		for _, entry := range rt.LogSnapshot() {
			if entry.Level == ExtensionLogLevelWarn && entry.Source == ExtensionLogSourceHook &&
				strings.Contains(entry.Text, "dispatch queue full") {
				warnCount++
			}
		}
		if warnCount != dropped {
			t.Fatalf("\nwanted:\n%d overflow warning logs\ngot:\n%d", dropped, warnCount)
		}
	})

	t.Run("should log dispatched route errors and enforce readonly while continuing subsequent items", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/dispatch-errors")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/dispatch-errors",
			HooksLua: strPtr(`
return {
	request = function(req)
		marasi:dispatch("boom", {})
		marasi:dispatch("ro_bad", {})
		marasi:dispatch("ok", { v = "survived" })
	end,
}
`),
			RoutesLua: strPtr(`
return {
	boom = function() error("dispatched boom") end,
	ro_bad = {
		readonly = true,
		handler = function() marasi:state():set("forbidden", true) end,
	},
	ok = function(p) marasi:state():set("after", p.v) end,
	get = { readonly = true, handler = function() return { after = marasi:state():get("after") } end },
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"boom":   {},
					"ro_bad": {ReadOnly: true},
					"ok":     {},
					"get":    {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://example.com/", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		rt.WaitExecution()

		got, err := rt.CallRoute(context.Background(), "get", nil)
		if err != nil || got.(map[string]any)["after"] != "survived" {
			t.Fatalf("\nwanted:\nafter=survived\ngot:\n%#v err=%v", got, err)
		}
		var sawBoom, sawRO bool
		for _, entry := range rt.LogSnapshot() {
			if entry.Level == ExtensionLogLevelError && entry.Source == ExtensionLogSourceRoute {
				if strings.Contains(entry.Text, "dispatched boom") {
					sawBoom = true
				}
				if strings.Contains(entry.Text, "readonly") {
					sawRO = true
				}
			}
		}
		if !sawBoom || !sawRO {
			t.Fatalf("\nwanted:\nboth boom and readonly error logs\ngot:\nsawBoom=%v sawRO=%v logs=%+v", sawBoom, sawRO, rt.LogSnapshot())
		}
	})

	t.Run("should tear down and reload cleanly under concurrent hook dispatches without races or hangs", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/dispatch-race")
		spec := PackageSpec{
			PackageID: "tfkr/dispatch-race",
			HooksLua: strPtr(`
return {
	request = function(req)
		marasi:dispatch("work", { p = req:path() })
	end,
}
`),
			RoutesLua: strPtr(`
return {
	on_load = function()
		marasi:state():set("ready", true)
	end,
	work = function(p)
		marasi:state():incr("count")
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{"work": {}},
				OnLoad: true,
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		}
		if err := rt.PreparePackage(context.Background(), proxy, nil, spec); err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		var stop atomic.Bool
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for !stop.Load() {
					req := &Request{
						Request:  httptest.NewRequest(http.MethodGet, fmt.Sprintf("https://example.com/%d", worker), nil),
						Metadata: map[string]any{},
					}
					_ = rt.CallRequestHandler(req)
				}
			}(i)
		}

		for range 3 {
			time.Sleep(15 * time.Millisecond)
			if err := rt.ReloadPackage(context.Background(), spec, nil); err != nil {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("ReloadPackage: %v", err)
			}
		}

		stop.Store(true)
		wg.Wait()
		rt.Cancel()
		rt.WaitExecution()
	})
}
