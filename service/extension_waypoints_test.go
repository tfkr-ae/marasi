package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/extensions"
)

func TestExtensionWaypointsAPI(t *testing.T) {
	t.Parallel()

	t.Run("should enforce waypoints:read and waypoints:write across Hooks VM, Routes VM, and SSE events", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		// 1. Seed initial hosts text via Control API.
		seedResp := requestControlAPI(server, http.MethodPut, "/waypoint/text", `{"text":"# lab\n10.0.0.5 lab-box\nlab-box app.internal\n"}`)
		if seedResp.Code != http.StatusOK {
			t.Fatalf("seeding waypoints: %d %s", seedResp.Code, seedResp.Body.String())
		}

		// 2. Rig with hooks:read + waypoints:read ONLY: can read in Hooks & Routes, cannot write in either.
		reader := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/wp-reader",
				"name": "WP Reader",
				"version": "1.0.0",
				"permissions": ["hooks:read", "waypoints:read"]
			}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"inspect": {"readonly": true},
					"try_write": {"readonly": false},
					"hook_seen": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local wp = marasi:waypoints()
		local ok_write, err_write = pcall(function() wp:add("x.internal", "10.0.0.9") end)
		marasi:state():set("hook_resolved", wp:resolve("app.internal:443") or marasi.null)
		marasi:state():set("hook_count", #wp:list())
		marasi:state():set("hook_text", wp:text())
		marasi:state():set("hook_write_ok", ok_write)
		marasi:state():set("hook_write_err", ok_write and "" or tostring(err_write))
	end,
}
`,
			"routes.lua": `
return {
	inspect = {
		readonly = true,
		handler = function()
			local wp = marasi:waypoints()
			return {
				items = wp:list(),
				text = wp:text(),
				resolved = wp:resolve("app.internal:443"),
				resolved_host = wp:resolve("app.internal"),
				missing = wp:resolve("nope.internal") or marasi.null,
			}
		end,
	},
	try_write = function()
		marasi:waypoints():add("denied.internal", "10.0.0.9")
		return { ok = true }
	end,
	hook_seen = {
		readonly = true,
		handler = function()
			return {
				resolved = marasi:state():get("hook_resolved"),
				count = marasi:state():get("hook_count"),
				text = marasi:state():get("hook_text"),
				write_ok = marasi:state():get("hook_write_ok"),
				write_err = marasi:state():get("hook_write_err"),
			}
		end,
	},
}
`,
		})

		// Routes VM read succeeds.
		inspectResp := callExtensionFn(t, server, reader.ID.String(), "inspect", `{}`)
		if inspectResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 inspect\ngot:\n%d %s", inspectResp.Code, inspectResp.Body.String())
		}
		var inspectBody struct {
			Items        []waypointSummary `json:"items"`
			Text         string            `json:"text"`
			Resolved     string            `json:"resolved"`
			ResolvedHost string            `json:"resolved_host"`
			Missing      any               `json:"missing"`
		}
		if err := json.Unmarshal(inspectResp.Body.Bytes(), &inspectBody); err != nil {
			t.Fatalf("decoding inspect: %v", err)
		}
		if len(inspectBody.Items) != 2 || inspectBody.Resolved != "10.0.0.5:443" || inspectBody.ResolvedHost != "10.0.0.5" || inspectBody.Missing != nil {
			t.Fatalf("\nwanted:\n2 items, resolved 10.0.0.5:443 / 10.0.0.5, missing nil\ngot:\n%+v", inspectBody)
		}

		// Routes VM write fails without waypoints:write.
		denyResp := callExtensionFn(t, server, reader.ID.String(), "try_write", `{}`)
		if denyResp.Code == http.StatusOK || !strings.Contains(denyResp.Body.String(), "waypoints:write") {
			t.Fatalf("\nwanted:\npermission error naming waypoints:write\ngot:\n%d %s", denyResp.Code, denyResp.Body.String())
		}

		// Hooks VM read succeeds and write is refused.
		loaded, ok := lifecycle.proxy.GetExtension("WP Reader")
		if !ok {
			t.Fatal("WP Reader extension not loaded")
		}
		hookReq := &extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://app.internal/", nil),
			Metadata: map[string]any{},
		}
		if err := loaded.CallRequestHandler(hookReq); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		hookResp := callExtensionFn(t, server, reader.ID.String(), "hook_seen", `{}`)
		if hookResp.Code != http.StatusOK {
			t.Fatalf("hook_seen: %d %s", hookResp.Code, hookResp.Body.String())
		}
		var hookBody struct {
			Resolved string `json:"resolved"`
			Count    int    `json:"count"`
			Text     string `json:"text"`
			WriteOK  bool   `json:"write_ok"`
			WriteErr string `json:"write_err"`
		}
		if err := json.Unmarshal(hookResp.Body.Bytes(), &hookBody); err != nil {
			t.Fatalf("decoding hook_seen: %v", err)
		}
		if hookBody.Resolved != "10.0.0.5:443" || hookBody.Count != 2 || hookBody.WriteOK || hookBody.WriteErr == "" {
			t.Fatalf("\nwanted:\nhook resolved 10.0.0.5:443, count 2, write refused\ngot:\n%+v", hookBody)
		}

		// 3. Rig with waypoints:write (and hooks:read, NO waypoints:read):
		//    - Can write in Routes VM (publishing SSE events and updating live routing)
		//    - Cannot read without waypoints:read
		//    - Cannot write in Hooks VM or readonly routes
		writer := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/wp-writer",
				"name": "WP Writer",
				"version": "1.0.0",
				"permissions": ["hooks:read", "waypoints:write"]
			}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"try_read": {"readonly": true},
					"readonly_write": {"readonly": true},
					"mutate": {"readonly": false},
					"bad_text": {"readonly": false},
					"bad_add": {"readonly": false},
					"bad_update": {"readonly": false},
					"bad_remove": {"readonly": false},
					"hook_write_state": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local ok, err = pcall(function() marasi:waypoints():add("hook.internal", "10.0.0.2") end)
		marasi:state():set("hook_ok", ok)
		marasi:state():set("hook_err", ok and "" or tostring(err))
	end,
}
`,
			"routes.lua": `
return {
	try_read = {
		readonly = true,
		handler = function()
			return marasi:waypoints():list()
		end,
	},
	readonly_write = {
		readonly = true,
		handler = function()
			return marasi:waypoints():add("ro.internal", "10.0.0.2")
		end,
	},
	mutate = function(input)
		local wp = marasi:waypoints()
		local added = wp:add("api.internal", "10.0.0.8")
		local updated = wp:update("api.internal", "10.0.0.9")
		local removed = wp:remove("api.internal")
		local replaced = wp:set_text("# from lua\n10.0.0.7 svc.internal\n")
		return {
			added_count = #added.items,
			updated_text = updated.text,
			removed_count = #removed.items,
			replaced = replaced,
		}
	end,
	bad_text = function()
		return marasi:waypoints():set_text("10.0.0.1 dup.internal\n10.0.0.2 DUP.INTERNAL\n")
	end,
	bad_add = function()
		return marasi:waypoints():add("svc.internal", "10.0.0.9")
	end,
	bad_update = function()
		return marasi:waypoints():update("missing.internal", "10.0.0.9")
	end,
	bad_remove = function()
		return marasi:waypoints():remove("missing.internal")
	end,
	hook_write_state = {
		readonly = true,
		handler = function()
			return {
				ok = marasi:state():get("hook_ok"),
				err = marasi:state():get("hook_err"),
			}
		end,
	},
}
`,
		})

		// Read denied without waypoints:read.
		if resp := callExtensionFn(t, server, writer.ID.String(), "try_read", `{}`); resp.Code == http.StatusOK || !strings.Contains(resp.Body.String(), "waypoints:read") {
			t.Fatalf("\nwanted:\nwaypoints:read refusal\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		// Write denied in readonly route.
		if resp := callExtensionFn(t, server, writer.ID.String(), "readonly_write", `{}`); resp.Code == http.StatusOK {
			t.Fatalf("\nwanted:\nreadonly route write refusal\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		// Write denied in Hooks VM even when waypoints:write is granted.
		loadedWriter, ok := lifecycle.proxy.GetExtension("WP Writer")
		if !ok {
			t.Fatal("WP Writer extension not loaded")
		}
		if err := loadedWriter.CallRequestHandler(hookReq); err != nil {
			t.Fatalf("WP Writer CallRequestHandler: %v", err)
		}
		hwResp := callExtensionFn(t, server, writer.ID.String(), "hook_write_state", `{}`)
		if hwResp.Code != http.StatusOK || !strings.Contains(hwResp.Body.String(), `"ok":false`) {
			t.Fatalf("\nwanted:\nHooks VM write refused\ngot:\n%d %s", hwResp.Code, hwResp.Body.String())
		}

		// Subscribe to SSE events before running mutate.
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		mutResp := callExtensionFn(t, server, writer.ID.String(), "mutate", `{}`)
		if mutResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 mutate\ngot:\n%d %s", mutResp.Code, mutResp.Body.String())
		}
		assertEventContains(t, sub, "waypoint.added", `"api.internal"`)
		assertEventContains(t, sub, "waypoint.updated", `"10.0.0.9"`)
		assertEventContains(t, sub, "waypoint.removed", `"lab-box"`)
		assertEventContains(t, sub, "waypoint.updated", `"# from lua\n10.0.0.7 svc.internal\n"`)

		// Validation and domain errors propagate cleanly across all four write methods.
		for _, tc := range []struct {
			route   string
			wantSub string
		}{
			{"bad_text", "line 2"},
			{"bad_add", "waypoint already exists"},
			{"bad_update", "hostname has no waypoint configured"},
			{"bad_remove", "hostname has no waypoint configured"},
		} {
			resp := callExtensionFn(t, server, writer.ID.String(), tc.route, `{}`)
			if resp.Code == http.StatusOK || !strings.Contains(resp.Body.String(), tc.wantSub) || strings.Contains(resp.Body.String(), "lua_pushfstring") {
				t.Fatalf("%s:\nwanted:\nerror containing %q\ngot:\n%d %s", tc.route, tc.wantSub, resp.Code, resp.Body.String())
			}
		}

		// 4. Workshop Bench script inherits waypoints:read and waypoints:write and publishes SSE events.
		runBody := `{"code":"local wp = marasi:waypoints(); wp:add('bench.internal', '10.0.0.11'); return { resolved = wp:resolve('bench.internal:8080'), count = #wp:list() }"}`
		benchResp := requestControlAPI(server, http.MethodPost, "/workshop/run", runBody)
		if benchResp.Code != http.StatusOK || !strings.Contains(benchResp.Body.String(), `"10.0.0.11:8080"`) {
			t.Fatalf("\nwanted:\nworkshop script to add & resolve waypoint\ngot:\n%d %s", benchResp.Code, benchResp.Body.String())
		}
		assertEventContains(t, sub, "waypoint.added", `"bench.internal"`)

		// 5. Workshop Bench hook has waypoints:read (and NOT waypoints:write).
		hookCode := `return { request = function(req) local wp = marasi:waypoints(); local resolved = wp:resolve("bench.internal:443"); local ok = pcall(function() wp:add("nope.internal", "10.0.0.1") end); req:set_metadata({ wp = resolved, wp_write_ok = ok }) end }`
		attachPayload, _ := json.Marshal(map[string]string{"code": hookCode})
		attachResp := requestControlAPI(server, http.MethodPost, "/workshop/hook/attach", string(attachPayload))
		if attachResp.Code != http.StatusOK {
			t.Fatalf("attaching workshop hook: %d %s", attachResp.Code, attachResp.Body.String())
		}
		benchHook := lifecycle.proxy.WorkshopHookRuntime()
		if benchHook == nil {
			t.Fatal("expected attached workshop hook runtime")
		}
		testHookReq := &extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://bench.internal/", nil),
			Metadata: map[string]any{},
		}
		if err := benchHook.CallRequestHandler(testHookReq); err != nil {
			t.Fatalf("bench hook CallRequestHandler: %v", err)
		}
		wsMeta, _ := testHookReq.Metadata["workshop"].(map[string]any)
		if wsMeta == nil || wsMeta["wp"] != "10.0.0.11:443" || wsMeta["wp_write_ok"] != false {
			t.Fatalf("\nwanted:\nbench hook resolved 10.0.0.11:443 and write refused\ngot:\n%#v", testHookReq.Metadata)
		}
	})
}

func assertEventContains(t *testing.T, sub *eventSubscriber, wantName, wantSub string) {
	t.Helper()
	for range 20 {
		line := nextEvent(sub, 5*time.Second)
		if line == "" {
			t.Fatalf("timed out waiting for event %s containing %s", wantName, wantSub)
		}
		name, data, _ := strings.Cut(line, " ")
		if name != wantName {
			continue
		}
		if !strings.Contains(data, wantSub) {
			t.Fatalf("event %s:\nwanted substring:\n%s\ngot:\n%s", wantName, wantSub, data)
		}
		return
	}
	t.Fatalf("did not receive event %s containing %s", wantName, wantSub)
}
