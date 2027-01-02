package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

func strPtr(s string) *string { return &s }

func newPackagedTestRuntime(t *testing.T, pkgID string) (*Runtime, *mockProxyService) {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	proxy := &mockProxyService{}
	rt := &Runtime{
		Data: &domain.Extension{
			ID:        id,
			Name:      pkgID,
			PackageID: strPtr(pkgID),
			Enabled:   true,
			State:     domain.ExtensionStateInstalled,
		},
	}
	rt.SetParentExecutionContext(context.Background())
	t.Cleanup(rt.UnloadVM)
	return rt, proxy
}

func TestDualVM_LazyAllocationAndIndexParity(t *testing.T) {
	t.Run("should allocate zero VMs for UI-only package", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/ui-only")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/ui-only",
		})
		if err != nil {
			t.Fatalf("PreparePackage UI-only: %v", err)
		}
		if rt.VMCount() != 0 || rt.HasHooksVM() || rt.HasRoutesVM() || rt.HasVM() {
			t.Fatalf("\nwanted:\n0 VMs\ngot:\ncount=%d hooks=%v routes=%v hasVM=%v",
				rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM(), rt.HasVM())
		}
	})

	t.Run("should allocate one VM when only hooks.lua exists", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/hooks-only")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID:          "tfkr/hooks-only",
			HooksLua:           strPtr(`return { request = function(req) marasi:state():incr("hits") end }`),
			Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{"request"}, Routes: map[string]domain.ExtensionIndexRoute{}},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage hooks-only: %v", err)
		}
		if rt.VMCount() != 1 || !rt.HasHooksVM() || rt.HasRoutesVM() || !rt.HasVM() {
			t.Fatalf("\nwanted:\n1 VM (hooks only)\ngot:\ncount=%d hooks=%v routes=%v",
				rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM())
		}
	})

	t.Run("should allocate one VM when only routes.lua exists", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/routes-only")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/routes-only",
			RoutesLua: strPtr(`return { ping = function(input) return { pong = input.msg } end }`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"ping": {ReadOnly: false}},
			},
		})
		if err != nil {
			t.Fatalf("PreparePackage routes-only: %v", err)
		}
		if rt.VMCount() != 1 || rt.HasHooksVM() || !rt.HasRoutesVM() || !rt.HasVM() {
			t.Fatalf("\nwanted:\n1 VM (routes only)\ngot:\ncount=%d hooks=%v routes=%v",
				rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM())
		}
	})

	t.Run("should allocate two independent VMs with require() sharing marasi:state() when both exist", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/dual")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/dual",
			LibFiles: map[string][]byte{
				"lib/helper.lua": []byte(`return { bump = function(x) return x + 10 end }`),
			},
			HooksLua: strPtr(`
local h = require("helper")
local localCounter = 0
return {
	request = function(req)
		localCounter = localCounter + 1
		marasi:state():incr("seen", h.bump(0))
		marasi:state():set("hook_local", localCounter)
	end,
}
`),
			RoutesLua: strPtr(`
local h = require("helper")
local localCounter = 99
return {
	stats = {
		readonly = true,
		handler = function()
			return {
				seen = marasi:state():get("seen"),
				hook_local = marasi:state():get("hook_local"),
				route_local = localCounter,
				bumped = h.bump(5),
			}
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"stats": {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage dual: %v", err)
		}
		if rt.VMCount() != 2 || !rt.HasHooksVM() || !rt.HasRoutesVM() {
			t.Fatalf("\nwanted:\n2 independent VMs\ngot:\ncount=%d hooks=%v routes=%v",
				rt.VMCount(), rt.HasHooksVM(), rt.HasRoutesVM())
		}

		req := &Request{Request: httptest.NewRequest(http.MethodGet, "http://example.com/", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		res, err := rt.CallRoute(context.Background(), "stats", map[string]any{})
		if err != nil {
			t.Fatalf("CallRoute stats: %v", err)
		}
		got, ok := res.(map[string]any)
		if !ok {
			t.Fatalf("\nwanted:\nmap[string]any\ngot:\n%T %#v", res, res)
		}
		if got["seen"] != float64(10) || got["hook_local"] != float64(1) || got["route_local"] != float64(99) || got["bumped"] != float64(15) {
			t.Fatalf("\nwanted:\nseen=10 hook_local=1 route_local=99 bumped=15\ngot:\n%#v", got)
		}
	})

	t.Run("should reject index.json mismatches with ErrIndexMismatch and leave zero VMs", func(t *testing.T) {
		cases := []struct {
			name string
			spec PackageSpec
		}{
			{
				name: "hook mismatch",
				spec: PackageSpec{
					PackageID:          "tfkr/bad-hooks",
					HooksLua:           strPtr(`return { request = function() end }`),
					Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{"response"}, Routes: map[string]domain.ExtensionIndexRoute{}},
					Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
					GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
				},
			},
			{
				name: "route name mismatch",
				spec: PackageSpec{
					PackageID: "tfkr/bad-route-name",
					RoutesLua: strPtr(`return { actual = function() return 1 end }`),
					Index: &domain.ExtensionIndex{
						Hooks:  []domain.ExtensionHook{},
						Routes: map[string]domain.ExtensionIndexRoute{"declared": {ReadOnly: false}},
					},
				},
			},
			{
				name: "readonly flag mismatch",
				spec: PackageSpec{
					PackageID: "tfkr/bad-readonly",
					RoutesLua: strPtr(`return { check = { readonly = false, handler = function() return 1 end } }`),
					Index: &domain.ExtensionIndex{
						Hooks:  []domain.ExtensionHook{},
						Routes: map[string]domain.ExtensionIndexRoute{"check": {ReadOnly: true}},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rt, proxy := newPackagedTestRuntime(t, tc.spec.PackageID)
				err := rt.PreparePackage(context.Background(), proxy, nil, tc.spec)
				if !errors.Is(err, ErrIndexMismatch) {
					t.Fatalf("\nwanted:\nErrIndexMismatch\ngot:\n%v", err)
				}
				if rt.VMCount() != 0 || rt.HasVM() {
					t.Fatalf("\nwanted:\n0 VMs on index mismatch\ngot:\n%d", rt.VMCount())
				}
			})
		}
	})

	t.Run("should fail pure module load when top-level code accesses marasi", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/impure")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/impure",
			RoutesLua: strPtr(`marasi:log("side effect at load"); return { ping = function() return true end }`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"ping": {}},
			},
		})
		if err == nil {
			t.Fatal("\nwanted:\nerror accessing marasi during pure module evaluation\ngot:\nnil")
		}
		if rt.VMCount() != 0 {
			t.Fatalf("\nwanted:\n0 VMs after failed pure eval\ngot:\n%d", rt.VMCount())
		}
	})
}

func TestDualVM_ExecutionIdentityAndSurface(t *testing.T) {
	t.Run("should omit extension_id global and marasi:config() and expose read-only marasi.id()", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/identity")
		var loggedExtID uuid.UUID
		proxy.WriteLogFunc = func(_ string, _ string, opts ...func(*domain.Log) error) error {
			entry := &domain.Log{}
			for _, opt := range opts {
				_ = opt(entry)
			}
			if entry.ExtensionID != nil {
				loggedExtID = *entry.ExtensionID
			}
			return nil
		}

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/identity",
			RoutesLua: strPtr(`
return {
	inspect = function()
		local has_ext_id = (extension_id ~= nil)
		local has_config = (marasi.config ~= nil)
		local spoof_ok = pcall(function() marasi.id = function() return "spoofed" end end)
		-- Setting an unrelated global extension_id must never change marasi.id() or log attribution.
		extension_id = "00000000-0000-0000-0000-000000000000"
		marasi:log("hello from packaged")
		return {
			has_ext_id = has_ext_id,
			has_config = has_config,
			spoof_ok = spoof_ok,
			id = marasi.id(),
		}
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"inspect": {}},
			},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		res, err := rt.CallRoute(context.Background(), "inspect", map[string]any{})
		if err != nil {
			t.Fatalf("CallRoute inspect: %v", err)
		}
		got := res.(map[string]any)
		if got["has_ext_id"] != false {
			t.Fatalf("expected extension_id global to be absent, got %v", got["has_ext_id"])
		}
		if got["has_config"] != false {
			t.Fatalf("expected marasi.config to be absent, got %v", got["has_config"])
		}
		if got["spoof_ok"] != false {
			t.Fatalf("expected reassigning marasi.id to fail, got spoof_ok=%v", got["spoof_ok"])
		}
		if got["id"] != rt.Data.ID.String() {
			t.Fatalf("\nwanted:\nmarasi.id()=%s\ngot:\n%v", rt.Data.ID.String(), got["id"])
		}
		if loggedExtID != rt.Data.ID {
			t.Fatalf("\nwanted:\nlog attributed to Go-bound %s\ngot:\n%s", rt.Data.ID, loggedExtID)
		}
	})
}

func TestDualVM_LocksBudgetsAndQueueSaturation(t *testing.T) {
	t.Run("should enforce hooksVM Lua-run budget excluding lock wait time", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/hook-budget")
		rt.SetHooksBudget(time.Second)

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/hook-budget",
			HooksLua: strPtr(`
return {
	request = function(req)
		local mode = req:headers():get("X-Mode")
		if mode == "slow" then
			local start = marasi.utils:timestamp()
			while marasi.utils:timestamp() - start < 600 do end
			marasi:state():incr("slow_done")
		elseif mode == "fast" then
			local start = marasi.utils:timestamp()
			while marasi.utils:timestamp() - start < 500 do end
			marasi:state():incr("fast_done")
		elseif mode == "hang" then
			while true do end
		end
	end,
}
`),
			Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{"request"}, Routes: map[string]domain.ExtensionIndexRoute{}},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// Launch slow (600ms) then immediately fast (500ms). Total wall time ~1.1s > 1s budget,
		// so fast only succeeds if the budget starts AFTER acquiring hooksLock! Each hook keeps
		// 400ms or more of slack, so a busy machine doesn't exhaust its budget.
		slowReq := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		slowReq.Header.Set("X-Mode", "slow")
		fastReq := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		fastReq.Header.Set("X-Mode", "fast")

		var wg sync.WaitGroup
		var slowErr, fastErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			slowErr = rt.CallRequestHandler(&Request{Request: slowReq, Metadata: map[string]any{}})
		}()
		time.Sleep(10 * time.Millisecond)
		go func() {
			defer wg.Done()
			fastErr = rt.CallRequestHandler(&Request{Request: fastReq, Metadata: map[string]any{}})
		}()
		wg.Wait()
		if slowErr != nil || fastErr != nil {
			t.Fatalf("\nwanted:\nboth queued hooks to succeed (budget excludes lock wait)\ngot:\nslowErr=%v fastErr=%v", slowErr, fastErr)
		}

		// Infinite loop must be interrupted by the 1s Lua-run budget.
		hangReq := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		hangReq.Header.Set("X-Mode", "hang")
		start := time.Now()
		hangErr := rt.CallRequestHandler(&Request{Request: hangReq, Metadata: map[string]any{}})
		if hangErr == nil {
			t.Fatal("\nwanted:\ntimeout error for runaway hook\ngot:\nnil")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("runaway hook took too long to interrupt: %v", elapsed)
		}
	})

	t.Run("should enforce routesVM cancellable lock, budget, and 16-waiter queue returning ErrExtensionBusy", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/route-queue")
		rt.SetRoutesBudget(5 * time.Second)

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/route-queue",
			RoutesLua: strPtr(`
return {
	sleep = function(input)
		marasi.utils:sleep(input.ms or 200)
		return { ok = true }
	end,
	hang = function()
		while true do end
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"sleep": {},
					"hang":  {},
				},
			},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// 1 holder + 16 waiters = 17 allowed; 18th must immediately get ErrExtensionBusy.
		releaseHolderCtx, cancelHolder := context.WithCancel(context.Background())
		defer cancelHolder()

		holderDone := make(chan error, 1)
		go func() {
			_, err := rt.CallRoute(releaseHolderCtx, "sleep", map[string]any{"ms": 4000})
			holderDone <- err
		}()
		// Wait until holder acquires the slot.
		deadline := time.Now().Add(time.Second)
		for {
			locked, _ := rt.RoutesLockState()
			if locked || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}

		waiterCtx, cancelWaiters := context.WithCancel(context.Background())
		defer cancelWaiters()

		var waiterWG sync.WaitGroup
		var busyDuringFill atomic.Int32
		for range DefaultRoutesMaxWaiters {
			waiterWG.Add(1)
			go func() {
				defer waiterWG.Done()
				_, err := rt.CallRoute(waiterCtx, "sleep", map[string]any{"ms": 10})
				if errors.Is(err, ErrExtensionBusy) {
					busyDuringFill.Add(1)
				}
			}()
		}

		// Wait until all 16 waiters are parked in the queue.
		deadline = time.Now().Add(time.Second)
		for {
			_, waiters := rt.RoutesLockState()
			if waiters >= DefaultRoutesMaxWaiters || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if _, got := rt.RoutesLockState(); got != DefaultRoutesMaxWaiters {
			t.Fatalf("\nwanted:\n%d parked waiters\ngot:\n%d", DefaultRoutesMaxWaiters, got)
		}

		// The 17th waiter must immediately fail with ErrExtensionBusy.
		_, overflowErr := rt.CallRoute(context.Background(), "sleep", map[string]any{"ms": 10})
		if !errors.Is(overflowErr, ErrExtensionBusy) {
			t.Fatalf("\nwanted:\nErrExtensionBusy when 16 waiters are queued\ngot:\n%v", overflowErr)
		}

		// Cancelling waiters frees them immediately (cancellable lock).
		cancelWaiters()
		waiterWG.Wait()
		if busyDuringFill.Load() != 0 {
			t.Fatalf("unexpected ErrExtensionBusy among first 16 waiters: %d", busyDuringFill.Load())
		}

		// Cancelling holder interrupts its running sleep immediately.
		cancelHolder()
		if err := <-holderDone; err == nil {
			t.Fatal("\nwanted:\ncancellation error for cancelled holder\ngot:\nnil")
		}
	})
}

func TestDualVM_TransactionalReloadAndStateClearing(t *testing.T) {
	t.Run("should clear state on reload/unload and preserve previous VM and state on failed reload", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/reloadable")
		v1 := PackageSpec{
			PackageID: "tfkr/reloadable",
			RoutesLua: strPtr(`
return {
	set = function(input) marasi:state():set("v", input.v); return "v1" end,
	get = function() return { gen = "v1", v = marasi:state():get("v") } end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"set": {}, "get": {}},
			},
		}
		if err := rt.PreparePackage(context.Background(), proxy, nil, v1); err != nil {
			t.Fatalf("PreparePackage v1: %v", err)
		}
		if _, err := rt.CallRoute(context.Background(), "set", map[string]any{"v": "keep-me"}); err != nil {
			t.Fatalf("set v1: %v", err)
		}

		// Failed reload (index_mismatch) must preserve v1 VM AND its state!
		badV2 := PackageSpec{
			PackageID: "tfkr/reloadable",
			RoutesLua: strPtr(`return { wrong = function() return "v2" end }`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"get": {}},
			},
		}
		if err := rt.ReloadPackage(context.Background(), badV2, nil); !errors.Is(err, ErrIndexMismatch) {
			t.Fatalf("\nwanted:\nErrIndexMismatch on bad reload\ngot:\n%v", err)
		}

		gotAfterFail, err := rt.CallRoute(context.Background(), "get", map[string]any{})
		if err != nil {
			t.Fatalf("v1 route after failed reload: %v", err)
		}
		m := gotAfterFail.(map[string]any)
		if m["gen"] != "v1" || m["v"] != "keep-me" {
			t.Fatalf("\nwanted:\nprevious v1 VM and state preserved\ngot:\n%#v", m)
		}

		// Valid reload replaces VM AND clears state atomically!
		goodV2 := PackageSpec{
			PackageID: "tfkr/reloadable",
			RoutesLua: strPtr(`return { get = function() return { gen = "v2", v = marasi:state():get("v") } end }`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"get": {}},
			},
		}
		if err := rt.ReloadPackage(context.Background(), goodV2, nil); err != nil {
			t.Fatalf("valid ReloadPackage v2: %v", err)
		}
		gotAfterOK, err := rt.CallRoute(context.Background(), "get", map[string]any{})
		if err != nil {
			t.Fatalf("v2 route after reload: %v", err)
		}
		m2 := gotAfterOK.(map[string]any)
		if m2["gen"] != "v2" || m2["v"] != nil {
			t.Fatalf("\nwanted:\nv2 VM with cleared state (v=nil)\ngot:\n%#v", m2)
		}
	})
}

func TestDualVM_JSONSentinelsAndMarasiError(t *testing.T) {
	t.Run("should encode nil, {}, empty_object, null, bytes, and raise structured RouteError", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/json-rpc")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/json-rpc",
			RoutesLua: strPtr(`
return {
	ret_nil = function() return nil end,
	ret_empty = function() return {} end,
	ret_sentinels = function()
		return {
			obj = marasi.empty_object(),
			empty_arr = {},
			nothing = marasi.null,
			raw = marasi.bytes("\0\255hi"),
		}
	end,
	err_default = function()
		marasi.error("bad_input", "missing id")
	end,
	err_custom = function()
		marasi.error("rate_limited", "slow down", 429)
	end,
	err_401 = function()
		marasi.error("fake_auth", "nope", 401)
	end,
	err_200 = function()
		marasi.error("fake_ok", "nope", 200)
	end,
	pcall_err = function()
		local ok, e = pcall(function() marasi.error("caught", "ignored", 422) end)
		return { ok = ok, msg = tostring(e) }
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"ret_nil":       {},
					"ret_empty":     {},
					"ret_sentinels": {},
					"err_default":   {},
					"err_custom":    {},
					"err_401":       {},
					"err_200":       {},
					"pcall_err":     {},
				},
			},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		nilVal, err := rt.CallRoute(context.Background(), "ret_nil", map[string]any{})
		if err != nil {
			t.Fatalf("ret_nil: %v", err)
		}
		if b, _ := json.Marshal(nilVal); string(b) != "null" {
			t.Fatalf("\nwanted:\nnull\ngot:\n%s", string(b))
		}

		emptyVal, err := rt.CallRoute(context.Background(), "ret_empty", map[string]any{})
		if err != nil {
			t.Fatalf("ret_empty: %v", err)
		}
		if b, _ := json.Marshal(emptyVal); string(b) != "[]" {
			t.Fatalf("\nwanted:\n[]\ngot:\n%s", string(b))
		}

		sentVal, err := rt.CallRoute(context.Background(), "ret_sentinels", map[string]any{})
		if err != nil {
			t.Fatalf("ret_sentinels: %v", err)
		}
		rawJSON, err := json.Marshal(sentVal)
		if err != nil {
			t.Fatalf("marshal sentinels: %v", err)
		}
		want := `{"empty_arr":[],"nothing":null,"obj":{},"raw":"AP9oaQ=="}`
		if string(rawJSON) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, string(rawJSON))
		}

		_, err = rt.CallRoute(context.Background(), "err_default", map[string]any{})
		routeErr, ok := errors.AsType[*RouteError](err)
		if !ok || routeErr.Status != 400 || routeErr.Code != "bad_input" || routeErr.Message != "missing id" {
			t.Fatalf("\nwanted:\nRouteError(400, bad_input, missing id)\ngot:\n%#v", err)
		}

		_, err = rt.CallRoute(context.Background(), "err_custom", map[string]any{})
		routeErr, ok = errors.AsType[*RouteError](err)
		if !ok || routeErr.Status != 429 || routeErr.Code != "rate_limited" || routeErr.Message != "slow down" {
			t.Fatalf("\nwanted:\nRouteError(429, rate_limited, slow down)\ngot:\n%#v", err)
		}

		// 401 and 200 must be rejected as Lua errors, NOT RouteError!
		for _, route := range []string{"err_401", "err_200"} {
			_, err = rt.CallRoute(context.Background(), route, map[string]any{})
			if err == nil {
				t.Fatalf("%s: expected error, got nil", route)
			}
			if _, isRouteErr := errors.AsType[*RouteError](err); isRouteErr {
				t.Fatalf("%s: status must be rejected as Lua error, not RouteError: %#v", route, err)
			}
		}

		// Caught marasi.error via pcall must not leak as RouteError.
		pcallVal, err := rt.CallRoute(context.Background(), "pcall_err", map[string]any{})
		if err != nil {
			t.Fatalf("pcall_err: %v", err)
		}
		pm := pcallVal.(map[string]any)
		if pm["ok"] != false || !strings.Contains(pm["msg"].(string), "caught") {
			t.Fatalf("\nwanted:\ncaught pcall result\ngot:\n%#v", pm)
		}
	})
}

func TestDualVM_ReadOnlyEffectEnforcement(t *testing.T) {
	t.Run("should allow EffectPure, EffectRead, EffectStateRead, EffectLog and reject EffectStateWrite, EffectEmit, EffectWrite, EffectNetwork in readonly routes", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		defer origin.Close()

		rt, proxy := newPackagedTestRuntime(t, "tfkr/readonly-check")
		scopeStore := scope.NewMemory()
		trafficRepo := &mockTrafficRepo{metadataStore: map[uuid.UUID]map[string]any{}}
		proxy.GetScopeFunc = func() (*scope.Store, error) { return scopeStore, nil }
		proxy.GetTrafficRepoFunc = func() (domain.TrafficRepository, error) { return trafficRepo, nil }
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }

		var emittedCount atomic.Int32
		rt.OnEmit = func(string, any) error {
			emittedCount.Add(1)
			return nil
		}

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/readonly-check",
			RoutesLua: strPtr(`
return {
	seed = function()
		marasi:state():set("greeting", "hello")
		marasi:emit("seeded", { ok = true })
		return { ok = true }
	end,
	allowed = {
		readonly = true,
		handler = function()
			-- EffectPure
			local id = marasi.id()
			local up = marasi.strings:upper("abc")
			-- EffectStateRead
			local val = marasi:state():get("greeting")
			local ks = marasi:state():keys()
			-- EffectRead
			local in_scope = marasi:scope():check("https://example.com/")
			-- EffectLog
			marasi:log("readonly log")
			print("readonly print")
			return { id = id, up = up, val = val, keys = ks, in_scope = in_scope }
		end,
	},
	ro_state_set = {
		readonly = true,
		handler = function() marasi:state():set("x", 1) end,
	},
	ro_state_delete = {
		readonly = true,
		handler = function() marasi:state():delete("greeting") end,
	},
	ro_state_incr = {
		readonly = true,
		handler = function() marasi:state():incr("c") end,
	},
	ro_state_update = {
		readonly = true,
		handler = function() marasi:state():update("c", function(v) return 1 end) end,
	},
	ro_state_clear = {
		readonly = true,
		handler = function() marasi:state():clear() end,
	},
	ro_emit = {
		readonly = true,
		handler = function() marasi:emit("boom", { a = 1 }) end,
	},
	ro_scope_write = {
		readonly = true,
		handler = function() marasi:scope():add_rule({ action = "include", host = "example\\.com" }) end,
	},
	ro_net_send = {
		readonly = true,
		handler = function() marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send() end,
	},
	ro_net_async = {
		readonly = true,
		handler = function() marasi:request_builder():set_method("GET"):set_url("` + origin.URL + `"):send_async() end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"seed":            {ReadOnly: false},
					"allowed":         {ReadOnly: true},
					"ro_state_set":    {ReadOnly: true},
					"ro_state_delete": {ReadOnly: true},
					"ro_state_incr":   {ReadOnly: true},
					"ro_state_update": {ReadOnly: true},
					"ro_state_clear":  {ReadOnly: true},
					"ro_emit":         {ReadOnly: true},
					"ro_scope_write":  {ReadOnly: true},
					"ro_net_send":     {ReadOnly: true},
					"ro_net_async":    {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionScopeRead, domain.PermissionScopeWrite, domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionScopeRead, domain.PermissionScopeWrite, domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// Non-readonly seed succeeds.
		if _, err := rt.CallRoute(context.Background(), "seed", map[string]any{}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if emittedCount.Load() != 1 {
			t.Fatalf("\nwanted:\n1 emit from writable route\ngot:\n%d", emittedCount.Load())
		}

		// Readonly route calling Pure + Read + StateRead + Log succeeds.
		got, err := rt.CallRoute(context.Background(), "allowed", map[string]any{})
		if err != nil {
			t.Fatalf("allowed readonly route failed: %v", err)
		}
		m := got.(map[string]any)
		if m["up"] != "ABC" || m["val"] != "hello" || m["in_scope"] != true {
			t.Fatalf("\nwanted:\nup=ABC val=hello in_scope=true\ngot:\n%#v", m)
		}

		// Every forbidden effect must raise a Lua error in readonly routes.
		for _, route := range []string{
			"ro_state_set",
			"ro_state_delete",
			"ro_state_incr",
			"ro_state_update",
			"ro_state_clear",
			"ro_emit",
			"ro_scope_write",
			"ro_net_send",
			"ro_net_async",
		} {
			_, err := rt.CallRoute(context.Background(), route, map[string]any{})
			if err == nil {
				t.Errorf("%s: expected Lua error in readonly route, got nil", route)
				continue
			}
			if !strings.Contains(err.Error(), "readonly") {
				t.Errorf("%s: expected readonly error message, got %q", route, err.Error())
			}
		}

		// Verify none of the blocked mutations actually took effect.
		if emittedCount.Load() != 1 {
			t.Fatalf("\nwanted:\nno emit from readonly route (still 1)\ngot:\n%d", emittedCount.Load())
		}
		if len(scopeStore.State().Rules) != 0 {
			t.Fatalf("\nwanted:\n0 scope rules after blocked readonly write\ngot:\n%d", len(scopeStore.State().Rules))
		}
	})
}

func TestDualVM_LuaStateNonJSONAndCAS(t *testing.T) {
	t.Run("should reject non-JSON values in marasi:state() and converge concurrent Lua state:update across hooksVM and routesVM", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/lua-state")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/lua-state",
			HooksLua: strPtr(`
return {
	request = function(req)
		marasi:state():update("shared", function(cur)
			return (cur or 0) + 1
		end)
	end,
}
`),
			RoutesLua: strPtr(`
return {
	bump = function()
		return marasi:state():update("shared", function(cur)
			return (cur or 0) + 1
		end)
	end,
	get = {
		readonly = true,
		handler = function()
			return {
				shared = marasi:state():get("shared"),
				keys = marasi:state():keys(),
			}
		end,
	},
	bad_fn = function()
		marasi:state():set("bad", function() end)
	end,
	bad_nan = function()
		marasi:state():set("bad", 0/0)
	end,
	bad_inf = function()
		marasi:state():set("bad", 1/0)
	end,
	bad_ud = function()
		marasi:state():set("bad", marasi:state())
	end,
	bad_cycle = function()
		local t = {}
		t.self = t
		marasi:state():set("bad", t)
	end,
	bad_cas_exhaust = function()
		marasi:state():update("k", function()
			marasi:state():incr("k")
			return 123
		end)
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"bump":            {},
					"get":             {ReadOnly: true},
					"bad_fn":          {},
					"bad_nan":         {},
					"bad_inf":         {},
					"bad_ud":          {},
					"bad_cycle":       {},
					"bad_cas_exhaust": {},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// Non-JSON values and exhausted CAS must raise Lua errors.
		for _, route := range []string{"bad_fn", "bad_nan", "bad_inf", "bad_ud", "bad_cycle", "bad_cas_exhaust"} {
			if _, err := rt.CallRoute(context.Background(), route, map[string]any{}); err == nil {
				t.Errorf("%s: expected Lua error, got nil", route)
			}
		}

		// Concurrent state:update from hooksVM and routesVM simultaneously must converge with zero lost updates.
		const n = 20
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range n {
				req := &Request{Request: httptest.NewRequest(http.MethodGet, "http://example.com/", nil), Metadata: map[string]any{}}
				if err := rt.CallRequestHandler(req); err != nil {
					t.Errorf("hook update: %v", err)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range n {
				if _, err := rt.CallRoute(context.Background(), "bump", map[string]any{}); err != nil {
					t.Errorf("route update: %v", err)
					return
				}
			}
		}()
		wg.Wait()

		got, err := rt.CallRoute(context.Background(), "get", map[string]any{})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.(map[string]any)["shared"] != float64(2*n) {
			t.Fatalf("\nwanted:\nshared=%d\ngot:\n%#v", 2*n, got)
		}
	})
}

func TestDualVM_CallRouteTimeoutNotSwallowedByPcall(t *testing.T) {
	t.Parallel()

	t.Run("should fail with DeadlineExceeded when a route catches timeout inside pcall", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/pcall-timeout")
		rt.SetRoutesBudget(50 * time.Millisecond)

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/pcall-timeout",
			RoutesLua: strPtr(`
return {
	swallow = function()
		local ok = pcall(function()
			while true do end
		end)
		return { swallowed = not ok }
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"swallow": {}},
			},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		res, err := rt.CallRoute(context.Background(), "swallow", map[string]any{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("\nwanted:\ncontext.DeadlineExceeded\ngot:\nres=%#v err=%v", res, err)
		}
	})
}

func TestDualVM_StandaloneReqAndReadOnlyURLHeaderMutations(t *testing.T) {
	t.Parallel()

	t.Run("should allow reading resp:request() in Routes VM without hooks:read and mutating standalone url/header in readonly routes", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("hello"))
		}))
		defer origin.Close()

		rt, proxy := newPackagedTestRuntime(t, "tfkr/standalone-handles")
		proxy.GetClientFunc = func() (*http.Client, error) { return origin.Client(), nil }

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/standalone-handles",
			RoutesLua: strPtr(`
return {
	send_and_inspect_req = function(input)
		local res, err = marasi:request_builder():set_method("POST"):set_url(input.url):add_header("X-Test", "abc"):set_body("payload"):send()
		assert(err == nil, tostring(err))
		local req = res:request()
		return {
			method = req:method(),
			path = req:path(),
			url_path = req:url():path(),
			header = req:headers():get("X-Test"),
		}
	end,
	readonly_standalone = {
		readonly = true,
		handler = function()
			local u = marasi.utils:url("https://example.com/a?keep=1&drop=2")
			u:set_scheme("http")
			u:set_host("other.test")
			u:set_path("/b")
			u:set_param("added", "yes")
			u:del_param("drop")
			standalone_hdr:set("X-New", "ok")
			standalone_hdr:add("X-New", "two")
			standalone_hdr:delete("X-Old")
			return {
				url = u:string(),
				x_new = standalone_hdr:get("X-New"),
				x_old = standalone_hdr:get("X-Old"),
			}
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"send_and_inspect_req": {},
					"readonly_standalone":  {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionNetwork},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionNetwork},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		// 1. Routes VM with only "network" (no hooks:read) can read resp:request().
		gotReq, err := rt.CallRoute(context.Background(), "send_and_inspect_req", map[string]any{"url": origin.URL + "/probe"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		reqMap := gotReq.(map[string]any)
		if reqMap["method"] != "POST" || reqMap["path"] != "/probe" || reqMap["url_path"] != "/probe" || reqMap["header"] != "abc" {
			t.Fatalf("\nwanted:\nmethod=POST path=/probe url_path=/probe header=abc\ngot:\n%#v", reqMap)
		}

		// 2. readonly=true route can mutate standalone url and header values.
		standaloneHeader := http.Header{"X-Old": {"old"}}
		setVMGlobal(rt, VMRoutes, "standalone_hdr", "header", &standaloneHeader)
		gotRO, err := rt.CallRoute(context.Background(), "readonly_standalone", map[string]any{})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		roMap := gotRO.(map[string]any)
		if roMap["url"] != "http://other.test/b?added=yes&keep=1" || roMap["x_new"] != "ok" || roMap["x_old"] != nil {
			t.Fatalf("\nwanted:\nmutated standalone url and header\ngot:\n%#v", roMap)
		}
	})
}

type blockingSecretProxy struct {
	*mockProxyService
	getSecret func(ctx context.Context, packageID, key string) (string, bool, error)
}

func (p *blockingSecretProxy) GetExtensionSecret(ctx context.Context, packageID, key string) (string, bool, error) {
	return p.getSecret(ctx, packageID, key)
}

func TestDualVM_ReusableExecutionContextResetAndLazyCancellation(t *testing.T) {
	t.Parallel()

	t.Run("should reset embedded ExecutionContext cleanly across timeout, pcall-timeout, cancel, routeErr, and senderChain", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/reuse-reset")
		rt.SetHooksBudget(30 * time.Millisecond)

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/reuse-reset",
			HooksLua: strPtr(`
return {
	request = function(req)
		local mode = req:headers():get("X-Mode")
		if mode == "pcall-hang" then
			local ok = pcall(function() while true do end end)
			marasi:state():set("escaped_pcall", not ok)
			return
		elseif mode == "hang" then
			while true do end
		elseif mode == "ok" then
			marasi:state():incr("ok_calls")
		end
	end,
}
`),
			RoutesLua: strPtr(`
return {
	fail_route_err = function()
		marasi.error("custom_code", "structured", 422)
	end,
	fail_plain = function()
		error("plain lua error")
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{domain.ExtensionHookRequest},
				Routes: map[string]domain.ExtensionIndexRoute{
					"fail_route_err": {},
					"fail_plain":     {},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksWrite},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksWrite},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// 1. Timeout caught inside pcall must still interrupt and not escape into subsequent Lua.
		pcallReq := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		pcallReq.Header.Set("X-Mode", "pcall-hang")
		if err := rt.CallRequestHandler(&Request{Request: pcallReq, ID: uuid.New(), Metadata: map[string]any{}}); !errors.Is(err, ErrHookInterrupted) {
			t.Fatalf("\nwanted:\nErrHookInterrupted for pcall-hang\ngot:\n%v", err)
		}
		if _, escaped := rt.currentGeneration().state.GetRaw("escaped_pcall"); escaped {
			t.Fatal("pcall-caught timeout must not execute subsequent Lua statements")
		}

		// 2. Immediate follow-up normal hook must succeed (no leaked interrupted flag or count=1 hook).
		okReq := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		okReq.Header.Set("X-Mode", "ok")
		if err := rt.CallRequestHandler(&Request{Request: okReq, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("follow-up ok hook after timeout: %v", err)
		}

		// 3. Caller context cancellation must interrupt, and follow-up must succeed.
		rt.SetHooksBudget(2 * time.Second)
		cancelCtx, cancel := context.WithCancel(context.Background())
		hangReq := httptest.NewRequest(http.MethodGet, "https://example.com/", nil).WithContext(cancelCtx)
		hangReq.Header.Set("X-Mode", "hang")
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()
		if err := rt.CallRequestHandler(&Request{Request: hangReq, ID: uuid.New(), Metadata: map[string]any{}}); !errors.Is(err, ErrHookInterrupted) {
			t.Fatalf("\nwanted:\nErrHookInterrupted for cancelled request\ngot:\n%v", err)
		}
		if err := rt.CallRequestHandler(&Request{Request: okReq, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("follow-up ok hook after cancel: %v", err)
		}

		// 4. Verify embedded ExecutionContext and senderChain are completely cleared when idle.
		chainCtx := core.WithExtensionChain(context.Background(), []uuid.UUID{uuid.New()})
		chainReq := httptest.NewRequest(http.MethodGet, "https://example.com/", nil).WithContext(chainCtx)
		chainReq.Header.Set("X-Mode", "ok")
		if err := rt.CallRequestHandler(&Request{Request: chainReq, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("chained request hook: %v", err)
		}
		hooksVM := rt.currentGeneration().hooksVM
		if hooksVM.active != nil || hooksVM.execEC.interrupted || hooksVM.execEC.interruptErr != nil ||
			hooksVM.execEC.callerCtx != nil || hooksVM.execEC.Context != nil || len(hooksVM.execEC.SenderChain) != 0 {
			t.Fatalf("expected hooksVM execution state to be fully reset when idle, got active=%v execEC=%+v", hooksVM.active, hooksVM.execEC)
		}

		// 5. RouteError on one route must not leak into a subsequent ordinary Lua error.
		if _, err := rt.CallRoute(context.Background(), "fail_route_err", nil); err == nil {
			t.Fatal("expected RouteError")
		} else if _, ok := errors.AsType[*RouteError](err); !ok {
			t.Fatalf("\nwanted:\n*RouteError\ngot:\n%T %v", err, err)
		}
		if _, err := rt.CallRoute(context.Background(), "fail_plain", nil); err == nil {
			t.Fatal("expected plain Lua error")
		} else if _, ok := errors.AsType[*RouteError](err); ok {
			t.Fatalf("plain Lua error leaked prior RouteError: %v", err)
		}
	})

	t.Run("should cancel lazily materialized hook context on budget timeout, caller cancel, and teardown", func(t *testing.T) {
		for _, mode := range []string{"timeout", "caller_cancel", "teardown"} {
			t.Run(mode, func(t *testing.T) {
				rt, baseProxy := newPackagedTestRuntime(t, "tfkr/lazy-ctx-"+mode)
				entered := make(chan struct{})
				var observedCtxErr atomic.Pointer[error]
				proxy := &blockingSecretProxy{
					mockProxyService: baseProxy,
					getSecret: func(ctx context.Context, _, _ string) (string, bool, error) {
						close(entered)
						<-ctx.Done()
						err := ctx.Err()
						observedCtxErr.Store(&err)
						return "", false, err
					},
				}

				if mode == "timeout" {
					rt.SetHooksBudget(40 * time.Millisecond)
				} else {
					rt.SetHooksBudget(2 * time.Second)
				}

				err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
					PackageID:          "tfkr/lazy-ctx-" + mode,
					HooksLua:           strPtr(`return { request = function(req) marasi:secrets():get("api_key") end }`),
					Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{domain.ExtensionHookRequest}, Routes: map[string]domain.ExtensionIndexRoute{}},
					Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
					GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
					DeclaredSecrets:    []string{"api_key"},
				})
				if err != nil {
					t.Fatalf("PreparePackage: %v", err)
				}

				reqCtx, cancelReq := context.WithCancel(context.Background())
				defer cancelReq()
				req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil).WithContext(reqCtx)

				done := make(chan error, 1)
				go func() {
					done <- rt.CallRequestHandler(&Request{Request: req, ID: uuid.New(), Metadata: map[string]any{}})
				}()

				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("hook did not enter blocking secret call")
				}

				switch mode {
				case "caller_cancel":
					cancelReq()
				case "teardown":
					rt.UnloadVM()
				}

				select {
				case callErr := <-done:
					if !errors.Is(callErr, ErrHookInterrupted) {
						t.Fatalf("\nwanted:\nErrHookInterrupted\ngot:\n%v", callErr)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("hook blocked after %s", mode)
				}

				errPtr := observedCtxErr.Load()
				if errPtr == nil || *errPtr == nil {
					t.Fatal("expected blocking host call to observe cancelled context")
				}
				if mode == "timeout" && !errors.Is(*errPtr, context.DeadlineExceeded) {
					t.Fatalf("\nwanted:\ncontext.DeadlineExceeded\ngot:\n%v", *errPtr)
				}
				if mode != "timeout" && !errors.Is(*errPtr, context.Canceled) {
					t.Fatalf("\nwanted:\ncontext.Canceled\ngot:\n%v", *errPtr)
				}
			})
		}
	})

	t.Run("should reset execution state and revoke handles if a host callback panics", func(t *testing.T) {
		rt, baseProxy := newPackagedTestRuntime(t, "tfkr/panic-reset")
		var shouldPanic atomic.Bool
		shouldPanic.Store(true)
		proxy := &blockingSecretProxy{
			mockProxyService: baseProxy,
			getSecret: func(_ context.Context, _, _ string) (string, bool, error) {
				if shouldPanic.Load() {
					panic("boom in host callback")
				}
				return "secret-ok", true, nil
			},
		}

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/panic-reset",
			HooksLua: strPtr(`
local stashed
return {
	request = function(req)
		if not stashed then
			stashed = req
			marasi:secrets():get("api_key")
			return
		end
		local ok, err = pcall(function() stashed:method() end)
		assert(not ok and marasi.strings:contains(tostring(err), "expired"), "expected stashed handle from panicked hook to be expired, got: " .. tostring(err))
		assert(marasi:secrets():get("api_key") == "secret-ok")
		assert(req:method() == "POST")
	end,
}
`),
			Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{domain.ExtensionHookRequest}, Routes: map[string]domain.ExtensionIndexRoute{}},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
			DeclaredSecrets:    []string{"api_key"},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// First call triggers panic in Go host function; go-lua's ProtectedCall
		// may propagate or catch it, so guard with recover to verify our defers.
		func() {
			defer func() { _ = recover() }()
			req1 := httptest.NewRequest(http.MethodGet, "https://example.com/1", nil)
			_ = rt.CallRequestHandler(&Request{Request: req1, ID: uuid.New(), Metadata: map[string]any{}})
		}()

		hooksVM := rt.currentGeneration().hooksVM
		if hooksVM.active != nil || hooksVM.lock.isLocked() || hooksVM.activeHookEpoch.Load() != 0 {
			t.Fatalf("expected clean VM state after panic, got active=%v locked=%v epoch=%d",
				hooksVM.active, hooksVM.lock.isLocked(), hooksVM.activeHookEpoch.Load())
		}

		// Second call must succeed and confirm stashed handle from panicked call was revoked.
		shouldPanic.Store(false)
		req2 := httptest.NewRequest(http.MethodPost, "https://example.com/2", nil)
		if err := rt.CallRequestHandler(&Request{Request: req2, ID: uuid.New(), Metadata: map[string]any{}}); err != nil {
			t.Fatalf("second hook call after panic failed: %v", err)
		}
	})

	t.Run("should handle concurrent hook invocations and teardown cleanly under race detector", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/race-stress")
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/race-stress",
			HooksLua: strPtr(`
return {
	request = function(req)
		local _ = req:method()
		local _ = req:headers():get("X-Worker")
		marasi:state():incr("count")
	end,
}
`),
			Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{domain.ExtensionHookRequest}, Routes: map[string]domain.ExtensionIndexRoute{}},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for i := range 8 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for j := 0; ; j++ {
					select {
					case <-stop:
						return
					default:
					}
					ctx := context.Background()
					var cancel context.CancelFunc
					if j%5 == 0 {
						ctx, cancel = context.WithCancel(ctx)
						if j%10 == 0 {
							cancel()
						}
					}
					httpReq := httptest.NewRequest(http.MethodGet, "https://example.com/", nil).WithContext(ctx)
					httpReq.Header.Set("X-Worker", string(rune('0'+worker)))
					_ = rt.CallRequestHandler(&Request{Request: httpReq, ID: uuid.New(), Metadata: map[string]any{}})
					if cancel != nil {
						cancel()
					}
				}
			}(i)
		}

		time.Sleep(50 * time.Millisecond)
		rt.UnloadVM()
		close(stop)
		wg.Wait()
	})
}
