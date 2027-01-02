package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func TestExtensionLifecycle_OnLoadAndHookDispatch(t *testing.T) {
	t.Parallel()

	t.Run("should hydrate state via on_load across install, enable, replace, and headless project reopen, and persist hook dispatches to documents", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("probe-ok:" + r.URL.Path))
		}))
		defer origin.Close()

		makePkg := func(version string) map[string]string {
			return map[string]string{
				"manifest.json": fmt.Sprintf(`{
					"id": "tfkr/autorize-lifecycle",
					"name": "Autorize Lifecycle",
					"version": %q,
					"permissions": ["hooks:read", "network"]
				}`, version),
				"index.json": `{
					"hooks": ["request"],
					"routes": {
						"save_config": {"readonly": false},
						"record_result": {"readonly": false},
						"read_state": {"readonly": true}
					},
					"on_load": true
				}`,
				"lib/engine.lua": `
local S = marasi.strings
return {
	normalize = function(p)
		local ok, re = pcall(function() return marasi.regex:compile("^/api/") end)
		if ok and re and re:match(p or "") then
			return S:lower(p)
		end
		return nil
	end,
}
`,
				"hooks.lua": fmt.Sprintf(`
local engine = require("engine")
return {
	request = function(req)
		local cfg = marasi:state():get("config")
		if cfg == nil or not cfg.enabled then
			return
		end
		local norm = engine.normalize(req:path())
		if norm == nil then
			return
		end
		marasi:dispatch("record_result", {
			source = "hook",
			role = cfg.role,
			path = norm,
		})
		marasi:request_builder():set_method("GET"):set_url(%q .. norm):send_async(function(res, err)
			if err == nil and res ~= nil then
				marasi:dispatch("record_result", {
					source = "send_async",
					role = cfg.role,
					path = norm,
					body = res:body(),
				})
			end
		end)
	end,
}
`, origin.URL),
				"routes.lua": `
return {
	on_load = function()
		local docs = marasi:documents()
		local listed = docs:list("config", { limit = 1, include_body = true })
		if #listed.items > 0 then
			marasi:state():set("config", listed.items[1].body)
		else
			-- Seed a default config document during on_load to prove data_fingerprint stays in sync.
			local seeded = docs:create("config", {
				name = "Default Config",
				body = { enabled = true, role = "seeded-role" },
			})
			marasi:state():set("config", seeded.body)
		end
	end,
	save_config = function(input)
		local docs = marasi:documents()
		local listed = docs:list("config", { limit = 1, include_body = true })
		if #listed.items > 0 then
			local doc = docs:update(listed.items[1].id, {
				name = "Saved Config",
				body = input,
				if_match = listed.items[1].revision,
			})
			marasi:state():set("config", doc.body)
			return doc
		end
		local doc = docs:create("config", { name = "Saved Config", body = input })
		marasi:state():set("config", doc.body)
		return doc
	end,
	record_result = function(payload)
		return marasi:documents():create("result", {
			name = payload.source .. ":" .. payload.path,
			body = payload,
		})
	end,
	read_state = {
		readonly = true,
		handler = function()
			local results = marasi:documents():list("result", { limit = 50, include_body = true })
			return {
				config = marasi:state():get("config"),
				results = results.items,
			}
		end,
	},
}
`,
			}
		}

		// 1. Fresh install & approve: on_load seeds config document and hydrates state.
		ext := installAndApprovePackage(t, server, makePkg("1.0.0"))
		if ext.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled\ngot:\n%+v", ext)
		}

		// External call to on_load must be refused with 404 function_not_found.
		onLoadResp := callExtensionFn(t, server, ext.ID.String(), "on_load", `{}`)
		if onLoadResp.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 function_not_found for POST /fn/on_load\ngot:\n%d %s", onLoadResp.Code, onLoadResp.Body.String())
		}

		// Save updated config into documents.
		saveResp := callExtensionFn(t, server, ext.ID.String(), "save_config", `{"enabled":true,"role":"low-priv"}`)
		if saveResp.Code != http.StatusOK {
			t.Fatalf("save_config: %d %s", saveResp.Code, saveResp.Body.String())
		}

		// 2. Disable and re-enable: state is wiped on disable and re-hydrated by on_load on enable!
		if resp := requestControlAPI(server, http.MethodPost, "/rigs/"+ext.ID.String()+"/enable", `{"enabled":false}`); resp.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodPost, "/rigs/"+ext.ID.String()+"/enable", `{"enabled":true}`); resp.Code != http.StatusOK {
			t.Fatalf("re-enable: %d %s", resp.Code, resp.Body.String())
		}
		afterEnable := callExtensionFn(t, server, ext.ID.String(), "read_state", `{}`)
		if afterEnable.Code != http.StatusOK {
			t.Fatalf("read_state after enable: %d %s", afterEnable.Code, afterEnable.Body.String())
		}
		var stateAfterEnable map[string]any
		decodeResponse(t, afterEnable, &stateAfterEnable)
		if cfg := stateAfterEnable["config"].(map[string]any); cfg["role"] != "low-priv" {
			t.Fatalf("\nwanted:\nhydrated role=low-priv after enable\ngot:\n%#v", cfg)
		}

		// 3. Replace + approve (like rig push --watch): new generation re-hydrates via on_load!
		replacePayload, err := json.Marshal(map[string]any{
			"files":   makePkg("1.1.0"),
			"replace": true,
			"approve": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp := requestControlAPI(server, http.MethodPost, "/rigs", string(replacePayload)); resp.Code != http.StatusOK {
			t.Fatalf("replace+approve: %d %s", resp.Code, resp.Body.String())
		}

		// 4. Headless project reopen (no route call before traffic!):
		// Switch away and back; on_load must hydrate marasi:state() before hooks run,
		// and data_fingerprint seeded by on_load must NOT trigger imported_data_changed!
		other := canonicalProjectPath(t, filepath.Join(configDir, "other-lifecycle.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatalf("open other: %v", err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("reopen current: %v", err)
		}

		// Directly fire a request hook WITHOUT calling any route first (headless).
		rt := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if rt == nil || !rt.HasHooksVM() || !rt.HasRoutesVM() {
			t.Fatalf("\nwanted:\nactive Hooks+Routes VMs after headless reopen\ngot:\n%v", rt)
		}
		if err := rt.CallRequestHandler(&extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://target.test/api/Orders", nil),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("CallRequestHandler after reopen: %v", err)
		}
		rt.WaitExecution()

		// Both direct hook dispatch and send_async callback dispatch must have persisted Documents!
		afterDispatch := callExtensionFn(t, server, ext.ID.String(), "read_state", `{}`)
		if afterDispatch.Code != http.StatusOK {
			t.Fatalf("read_state after dispatch: %d %s", afterDispatch.Code, afterDispatch.Body.String())
		}
		var body map[string]any
		decodeResponse(t, afterDispatch, &body)
		results, _ := body["results"].([]any)
		if len(results) != 2 {
			t.Fatalf("\nwanted:\n2 persisted result documents from hook + send_async dispatch\ngot:\n%#v", results)
		}
		sources := []string{}
		for _, item := range results {
			doc := item.(map[string]any)
			docBody := doc["body"].(map[string]any)
			sources = append(sources, docBody["source"].(string))
			if docBody["role"] != "low-priv" || docBody["path"] != "/api/orders" {
				t.Fatalf("\nwanted:\nrole=low-priv path=/api/orders\ngot:\n%#v", docBody)
			}
		}
		slices.Sort(sources)
		if !slices.Equal(sources, []string{"hook", "send_async"}) {
			t.Fatalf("\nwanted:\nsources [hook, send_async]\ngot:\n%v", sources)
		}

		// Reopen one more time to confirm documents written by dispatched routes refreshed data_fingerprint!
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatalf("open other 2: %v", err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("reopen current 2: %v", err)
		}
		detailResp := requestControlAPI(server, http.MethodGet, "/rigs/"+ext.ID.String(), "")
		if detailResp.Code != http.StatusOK {
			t.Fatalf("GET rig after second reopen: %d %s", detailResp.Code, detailResp.Body.String())
		}
		var detail map[string]any
		decodeResponse(t, detailResp, &detail)
		if detail["status"] != string(domain.ExtensionStatusEnabled) {
			t.Fatalf("\nwanted:\nstatus=enabled after reopen with dispatched docs\ngot:\n%#v", detail)
		}
	})

	t.Run("should not fail project open when on_load errors and should not run on_load during disabled rig replacement", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/onload-fail-open","name":"OnLoad Fail Open","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"ping":{"readonly":true}},"on_load":true}`,
			"routes.lua": `
return {
	on_load = function()
		error("non-fatal startup boom")
	end,
	ping = { readonly = true, handler = function() return { ok = true } end },
}
`,
		})
		if ext.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled despite on_load error\ngot:\n%+v", ext)
		}

		// Reopen project: project open must succeed and rig logs must record the error.
		other := canonicalProjectPath(t, filepath.Join(configDir, "other-err.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatalf("open other: %v", err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("reopen current: %v", err)
		}

		logsResp := requestControlAPI(server, http.MethodGet, "/rigs/"+ext.ID.String()+"/logs", "")
		if logsResp.Code != http.StatusOK {
			t.Fatalf("GET logs: %d %s", logsResp.Code, logsResp.Body.String())
		}
		if !strings.Contains(logsResp.Body.String(), "non-fatal startup boom") {
			t.Fatalf("\nwanted:\non_load error in rig logs\ngot:\n%s", logsResp.Body.String())
		}

		// Disable the rig, then replace+approve with a package whose on_load creates a document:
		// because the rig is disabled, the probe must NOT execute on_load or create any document.
		if resp := requestControlAPI(server, http.MethodPost, "/rigs/"+ext.ID.String()+"/enable", `{"enabled":false}`); resp.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", resp.Code, resp.Body.String())
		}
		replaceDisabled, _ := json.Marshal(map[string]any{
			"files": map[string]string{
				"manifest.json": `{"id":"tfkr/onload-fail-open","name":"OnLoad Fail Open","version":"2.0.0"}`,
				"index.json":    `{"hooks":[],"routes":{"ping":{"readonly":true}},"on_load":true}`,
				"routes.lua": `
return {
	on_load = function()
		marasi:documents():create("probe", { name = "Must Not Exist", body = { bad = true } })
	end,
	ping = { readonly = true, handler = function() return { ok = true } end },
}
`,
			},
			"replace": true,
			"approve": true,
		})
		if resp := requestControlAPI(server, http.MethodPost, "/rigs", string(replaceDisabled)); resp.Code != http.StatusOK {
			t.Fatalf("replace disabled rig: %d %s", resp.Code, resp.Body.String())
		}
		docsResp := requestControlAPI(server, http.MethodGet, "/documents/rig/"+ext.ID.String(), "")
		if docsResp.Code != http.StatusOK {
			t.Fatalf("GET documents: %d %s", docsResp.Code, docsResp.Body.String())
		}
		var docList struct {
			Items []any `json:"items"`
		}
		decodeResponse(t, docsResp, &docList)
		if len(docList.Items) != 0 {
			t.Fatalf("\nwanted:\n0 documents (disabled probe must not run on_load)\ngot:\n%#v", docList.Items)
		}
	})

	t.Run("should expose on_load and marasi:dispatch in rig contract", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		resp := requestControlAPI(server, http.MethodGet, "/rigs/contract", "")
		if resp.Code != http.StatusOK {
			t.Fatalf("GET /rigs/contract: %d %s", resp.Code, resp.Body.String())
		}
		var contract extensionContractResponse
		decodeResponse(t, resp, &contract)

		props := contract.IndexSchema["properties"].(map[string]any)
		if _, ok := props["on_load"]; !ok {
			t.Fatalf("\nwanted:\non_load property in index_schema\ngot:\n%#v", props)
		}
		if item, ok := contract.LuaAPI.Find("on_load"); !ok || item.VM != extensions.VMRoutes {
			t.Fatalf("\nwanted:\non_load in lua_api with vm=routes\ngot:\nok=%v item=%+v", ok, item)
		}
		if item, ok := contract.LuaAPI.Find("marasi:dispatch"); !ok || item.VM != extensions.VMHooks || item.Effect != extensions.EffectEmit {
			t.Fatalf("\nwanted:\nmarasi:dispatch in lua_api with vm=hooks effect=emit\ngot:\nok=%v item=%+v", ok, item)
		}
	})
}
