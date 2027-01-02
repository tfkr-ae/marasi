package extensions

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

func TestEvaluatePackageModules(t *testing.T) {
	t.Parallel()

	t.Run("should evaluate hooks.lua and routes.lua in isolated sandbox with pure marasi helpers and no privileged methods", func(t *testing.T) {
		files := map[string][]byte{
			"hooks.lua": []byte(`
				assert(type(marasi) == "table", "pure marasi table must exist during module evaluation")
				assert(type(marasi.strings) == "table", "marasi.strings must exist during module evaluation")
				assert(type(marasi.regex) == "table", "marasi.regex must exist during module evaluation")
				assert(type(marasi.encoding) == "table", "marasi.encoding must exist during module evaluation")
				assert(type(marasi.crypto) == "table", "marasi.crypto must exist during module evaluation")
				assert(type(marasi.utils) == "table", "marasi.utils must exist during module evaluation")
				assert(marasi.utils.sleep == nil, "marasi.utils.sleep must not exist during pure module evaluation")
				assert(type(marasi.random) == "table", "marasi.random must exist during module evaluation")
				assert(marasi.null ~= nil, "marasi.null must exist during module evaluation")
				assert(type(marasi.empty_object) == "function", "marasi.empty_object must exist during module evaluation")
				assert(type(marasi.bytes) == "function", "marasi.bytes must exist during module evaluation")
				assert(marasi.log == nil and marasi.state == nil and marasi.documents == nil and marasi.emit == nil and marasi.dispatch == nil and marasi.request_builder == nil, "privileged marasi methods must not exist during pure module evaluation")
				assert(print == nil, "print must not exist during pure module evaluation")
				assert(load == nil and loadfile == nil and dofile == nil)
				return {
					request = function(req) end,
					response = function(res) end,
				}
			`),
			"routes.lua": []byte(`
				assert(marasi.log == nil and marasi.documents == nil, "privileged marasi methods must not exist during pure module evaluation")
				return {
					list = {
						handler = function(params) return {} end,
						readonly = true,
						description = "List items",
					},
					save = function(params) return { ok = true } end,
				}
			`),
		}

		res := EvaluatePackageModules(context.Background(), files)
		if len(res.Errors) != 0 {
			t.Fatalf("\nwanted:\nno errors\ngot:\n%+v", res.Errors)
		}
		wantHooks := []domain.ExtensionHook{"request", "response"}
		if !slices.Equal(res.Hooks, wantHooks) {
			t.Fatalf("\nwanted:\nhooks %v\ngot:\n%v", wantHooks, res.Hooks)
		}
		listRoute, ok := res.Routes["list"]
		if !ok || !listRoute.ReadOnly || listRoute.Description != "List items" {
			t.Fatalf("\nwanted:\nlist readonly=true description='List items'\ngot:\n%+v ok=%v", listRoute, ok)
		}
		saveRoute, ok := res.Routes["save"]
		if !ok || saveRoute.ReadOnly || saveRoute.Description != "" {
			t.Fatalf("\nwanted:\nsave readonly=false description=''\ngot:\n%+v ok=%v", saveRoute, ok)
		}
	})

	t.Run("should support package-local require mapped to lib/a/b.lua with per-VM package.loaded caching", func(t *testing.T) {
		files := map[string][]byte{
			"lib/counter.lua": []byte(`
				local state = { loads = 1 }
				return state
			`),
			"lib/util/math_helper.lua": []byte(`
				local c = require("counter")
				c.loads = c.loads + 1
				return {
					double = function(n) return n * 2 end,
					counter = c,
				}
			`),
			"hooks.lua": []byte(`
				local a = require("util.math_helper")
				local b = require("util.math_helper")
				assert(a == b, "require must return cached table from package.loaded")
				assert(package.loaded["util.math_helper"] == a, "package.loaded must hold cached module")
				assert(a.counter.loads == 2, "counter must only load once per VM")
				assert(a.double(21) == 42)
				return {
					ws_message = function(msg) end,
					stream_message = function(msg) end,
				}
			`),
			"routes.lua": []byte(`
				-- Routes VM has its own package.loaded, independent from hooks.lua
				local c = require("counter")
				assert(c.loads == 1, "routes.lua must have a fresh per-VM package.loaded")
				return {
					ping = function() return "pong" end,
				}
			`),
		}

		res := EvaluatePackageModules(context.Background(), files)
		if len(res.Errors) != 0 {
			t.Fatalf("\nwanted:\nno errors\ngot:\n%+v", res.Errors)
		}
		wantHooks := []domain.ExtensionHook{"stream_message", "ws_message"}
		if !slices.Equal(res.Hooks, wantHooks) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantHooks, res.Hooks)
		}
	})

	t.Run("should reject path traversal, absolute paths, missing modules, and circular requires", func(t *testing.T) {
		cases := []struct {
			name    string
			files   map[string][]byte
			wantSub string
		}{
			{
				name: "path traversal with dotdot",
				files: map[string][]byte{
					"routes.lua": []byte(`local x = require("../manifest"); return { a = function() end }`),
				},
				wantSub: "invalid module name",
			},
			{
				name: "absolute path",
				files: map[string][]byte{
					"routes.lua": []byte(`local x = require("/etc/passwd"); return { a = function() end }`),
				},
				wantSub: "invalid module name",
			},
			{
				name: "backslash path",
				files: map[string][]byte{
					"routes.lua": []byte(`local x = require("a\\b"); return { a = function() end }`),
				},
				wantSub: "invalid module name",
			},
			{
				name: "empty segment",
				files: map[string][]byte{
					"routes.lua": []byte(`local x = require("a..b"); return { a = function() end }`),
				},
				wantSub: "invalid module name",
			},
			{
				name: "missing module",
				files: map[string][]byte{
					"routes.lua": []byte(`local x = require("does.not.exist"); return { a = function() end }`),
				},
				wantSub: "not found",
			},
			{
				name: "circular require a -> b -> a",
				files: map[string][]byte{
					"lib/a.lua":  []byte(`return require("b")`),
					"lib/b.lua":  []byte(`return require("a")`),
					"routes.lua": []byte(`local a = require("a"); return { ping = function() end }`),
				},
				wantSub: "circular require",
			},
			{
				name: "unused lib module with syntax error",
				files: map[string][]byte{
					"lib/broken.lua": []byte(`local = invalid lua`),
					"routes.lua":     []byte(`return { ping = function() end }`),
				},
				wantSub: "syntax",
			},
			{
				name: "unused lib module accessing marasi at top level",
				files: map[string][]byte{
					"lib/side_effect.lua": []byte(`marasi:log("boom"); return {}`),
					"routes.lua":          []byte(`return { ping = function() end }`),
				},
				wantSub: "nil value",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := EvaluatePackageModules(context.Background(), tc.files)
				if len(res.Errors) == 0 {
					t.Fatalf("\nwanted:\nan error containing %q\ngot:\nno errors", tc.wantSub)
				}
				joined := diagnosticMessages(res.Errors)
				if !strings.Contains(strings.ToLower(joined), strings.ToLower(tc.wantSub)) {
					t.Fatalf("\nwanted:\nerror containing %q\ngot:\n%+v", tc.wantSub, res.Errors)
				}
			})
		}
	})

	t.Run("should enforce CPU debug-hook budget even when pcall tries to catch it", func(t *testing.T) {
		files := map[string][]byte{
			"routes.lua": []byte(`
				pcall(function()
					while true do end
				end)
				while true do end
				return {}
			`),
		}
		start := time.Now()
		res := EvaluatePackageModules(context.Background(), files, WithModuleEvalBudget(100*time.Millisecond))
		elapsed := time.Since(start)
		if len(res.Errors) == 0 {
			t.Fatal("\nwanted:\ntimeout error\ngot:\nno errors")
		}
		if res.Errors[0].Code != "eval_timeout" {
			t.Fatalf("\nwanted:\ncode eval_timeout\ngot:\n%+v", res.Errors)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("\nwanted:\nprompt interruption near 100ms budget\ngot:\n%v", elapsed)
		}
	})

	t.Run("should enforce hooks.lua return table contract", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
		}{
			{"returns nil", `local x = 1`},
			{"returns string", `return "nope"`},
			{"unknown hook key", `return { processRequest = function() end }`},
			{"non-string key", `return { [1] = function() end }`},
			{"non-function hook value", `return { request = "not a function" }`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := EvaluatePackageModules(context.Background(), map[string][]byte{
					"hooks.lua": []byte(tc.src),
				})
				if len(res.Errors) == 0 {
					t.Fatalf("\nwanted:\nerror for %s\ngot:\nnone", tc.name)
				}
			})
		}
	})

	t.Run("should allow pure marasi.* helpers at top level in lib, hooks, and routes while rejecting mutations and privileged calls", func(t *testing.T) {
		files := map[string][]byte{
			"lib/engine.lua": []byte(`
				local S = marasi.strings
				local R = marasi.regex
				local pat = R:compile("^/api/")
				local digest = marasi.crypto:sha256(marasi.encoding.base64:encode("ok"))
				local uid = marasi.utils:uuid()
				local rand = marasi.random:string(8)
				local empty = marasi.empty_object()
				local raw = marasi.bytes("hi")
				assert(S:lower("ABC") == "abc")
				assert(pat:match("/api/v1") == true)
				assert(type(digest) == "string" and #digest == 64)
				assert(type(uid) == "string" and #uid > 0)
				assert(type(rand) == "string" and #rand == 8)
				assert(marasi.null ~= nil and empty ~= nil and raw ~= nil)
				return {
					normalize = function(s) return S:lower(s) end,
					matches = function(s) return pat:match(s) end,
				}
			`),
			"hooks.lua": []byte(`
				local engine = require("engine")
				local S = marasi.strings
				return {
					request = function(req)
						local _ = engine.normalize(S:trim(req:path()))
					end,
				}
			`),
			"routes.lua": []byte(`
				local engine = require("engine")
				return {
					on_load = function() end,
					check = {
						readonly = true,
						handler = function(p) return { matched = engine.matches(p.path) } end,
					},
				}
			`),
		}

		res := EvaluatePackageModules(context.Background(), files)
		if len(res.Errors) != 0 {
			t.Fatalf("\nwanted:\nno errors\ngot:\n%+v", res.Errors)
		}
		if !res.OnLoad {
			t.Fatal("\nwanted:\nOnLoad=true\ngot:\nfalse")
		}
		if _, exists := res.Routes["on_load"]; exists {
			t.Fatalf("\nwanted:\non_load omitted from Routes\ngot:\n%+v", res.Routes)
		}

		// Attempting to mutate the read-only pure marasi table at top level must fail.
		mutRes := EvaluatePackageModules(context.Background(), map[string][]byte{
			"lib/mutate.lua": []byte(`marasi.evil = true; return {}`),
		})
		if len(mutRes.Errors) == 0 || !strings.Contains(diagnosticMessages(mutRes.Errors), "read-only") {
			t.Fatalf("\nwanted:\nread-only error on marasi mutation\ngot:\n%+v", mutRes.Errors)
		}
	})

	t.Run("should enforce routes.lua return table contract", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
		}{
			{"returns nil", `local x = 1`},
			{"invalid route name", `return { ["-bad"] = function() end }`},
			{"non-string route key", `return { [1] = function() end }`},
			{"non-function non-table route value", `return { ok = 42 }`},
			{"table missing handler", `return { ok = { readonly = true } }`},
			{"table with non-function handler", `return { ok = { handler = "fn" } }`},
			{"table with unknown key", `return { ok = { handler = function() end, extra = true } }`},
			{"table with non-boolean readonly", `return { ok = { handler = function() end, readonly = "true" } }`},
			{"table with non-string description", `return { ok = { handler = function() end, description = 123 } }`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := EvaluatePackageModules(context.Background(), map[string][]byte{
					"routes.lua": []byte(tc.src),
				})
				if len(res.Errors) == 0 {
					t.Fatalf("\nwanted:\nerror for %s\ngot:\nnone", tc.name)
				}
			})
		}
	})
}

func diagnosticMessages(diags []domain.ExtensionValidationDiagnostic) string {
	var parts []string
	for _, d := range diags {
		parts = append(parts, d.File+":"+d.Code+":"+d.Message)
	}
	return strings.Join(parts, " | ")
}

func TestValidateExtensionPackage(t *testing.T) {
	t.Parallel()

	t.Run("should compute digest and index for valid package without index.json", func(t *testing.T) {
		files := map[string][]byte{
			"manifest.json": []byte(`{
				"id": "tfkr/validator-demo",
				"name": "Validator Demo",
				"version": "1.0.0",
				"permissions": ["hooks:read"],
				"actions": [{"id":"run","label":"Run","on":"pair","route":"scan"}]
			}`),
			"hooks.lua": []byte(`
				local helper = require("util")
				return {
					request = function(req) return helper.ok end,
				}
			`),
			"routes.lua": []byte(`
				return {
					scan = {
						handler = function(params) return { ok = true } end,
						readonly = true,
						description = "Scan a pair",
					},
				}
			`),
			"lib/util.lua": []byte(`return { ok = true }`),
		}

		res := ValidateExtensionPackage(context.Background(), files, 1)
		if !res.Valid {
			t.Fatalf("\nwanted:\nvalid=true\ngot:\nerrors=%+v", res.Errors)
		}
		if res.Digest == "" || domain.ValidatePackageDigest(res.Digest) != nil {
			t.Fatalf("\nwanted:\nvalid sha256 digest\ngot:\n%q", res.Digest)
		}
		if res.Index == nil {
			t.Fatal("\nwanted:\ncomputed index\ngot:\nnil")
		}
		if !slices.Equal(res.Index.Hooks, []domain.ExtensionHook{"request"}) {
			t.Fatalf("\nwanted:\nhooks [request]\ngot:\n%v", res.Index.Hooks)
		}
		scan, ok := res.Index.Routes["scan"]
		if !ok || !scan.ReadOnly || scan.Description != "Scan a pair" {
			t.Fatalf("\nwanted:\nscan route metadata\ngot:\n%+v ok=%v", scan, ok)
		}
		if len(res.Errors) != 0 || len(res.Warnings) != 0 {
			t.Fatalf("\nwanted:\nno errors or warnings\ngot:\nerrors=%+v warnings=%+v", res.Errors, res.Warnings)
		}
	})

	t.Run("should reject hooks.lua without hooks:read or hooks:write in manifest.json", func(t *testing.T) {
		base := func(perms string) map[string][]byte {
			return map[string][]byte{
				"manifest.json": []byte(`{"id":"tfkr/hooks-perm","name":"Hooks Perm","version":"1.0.0","permissions":[` + perms + `]}`),
				"hooks.lua":     []byte(`return { request = function(req) end }`),
			}
		}

		noPerm := ValidateExtensionPackage(context.Background(), base(`"traffic:read"`), 1)
		if noPerm.Valid {
			t.Fatal("\nwanted:\nvalid=false when hooks.lua lacks hooks:read/hooks:write\ngot:\nvalid=true")
		}
		if !strings.Contains(diagnosticMessages(noPerm.Errors), "missing_hook_permission") {
			t.Fatalf("\nwanted:\nmissing_hook_permission error\ngot:\n%+v", noPerm.Errors)
		}

		for _, perm := range []string{`"hooks:read"`, `"hooks:write"`} {
			okRes := ValidateExtensionPackage(context.Background(), base(perm), 1)
			if !okRes.Valid {
				t.Fatalf("permission %s: wanted valid=true, got errors=%+v", perm, okRes.Errors)
			}
		}
	})

	t.Run("should verify exact parity with index.json when present", func(t *testing.T) {
		manifest := []byte(`{"id":"tfkr/parity","name":"Parity","version":"1.0.0","permissions":["hooks:read"]}`)
		hooks := []byte(`return { request = function() end, response = function() end }`)
		routes := []byte(`return {
			list = { handler = function() end, readonly = true, description = "List" },
			save = function() end,
		}`)

		t.Run("should pass on exact parity regardless of hook order", func(t *testing.T) {
			res := ValidateExtensionPackage(context.Background(), map[string][]byte{
				"manifest.json": manifest,
				"hooks.lua":     hooks,
				"routes.lua":    routes,
				"index.json":    []byte(`{"hooks":["response","request"],"routes":{"list":{"readonly":true},"save":{"readonly":false}}}`),
			}, 1)
			if !res.Valid {
				t.Fatalf("\nwanted:\nvalid=true\ngot:\n%+v", res.Errors)
			}
		})

		mismatchCases := []struct {
			name  string
			index string
		}{
			{"missing hook in index", `{"hooks":["request"],"routes":{"list":{"readonly":true},"save":{"readonly":false}}}`},
			{"extra hook in index", `{"hooks":["request","response","ws_message"],"routes":{"list":{"readonly":true},"save":{"readonly":false}}}`},
			{"missing route in index", `{"hooks":["request","response"],"routes":{"list":{"readonly":true}}}`},
			{"extra route in index", `{"hooks":["request","response"],"routes":{"list":{"readonly":true},"save":{"readonly":false},"ghost":{"readonly":false}}}`},
			{"readonly flag mismatch true vs false", `{"hooks":["request","response"],"routes":{"list":{"readonly":false},"save":{"readonly":false}}}`},
			{"readonly flag mismatch false vs true", `{"hooks":["request","response"],"routes":{"list":{"readonly":true},"save":{"readonly":true}}}`},
		}
		for _, tc := range mismatchCases {
			t.Run(tc.name, func(t *testing.T) {
				res := ValidateExtensionPackage(context.Background(), map[string][]byte{
					"manifest.json": manifest,
					"hooks.lua":     hooks,
					"routes.lua":    routes,
					"index.json":    []byte(tc.index),
				}, 1)
				if res.Valid {
					t.Fatalf("%s: wanted valid=false, got valid=true", tc.name)
				}
				if !strings.Contains(diagnosticMessages(res.Errors), "index_mismatch") {
					t.Fatalf("%s: wanted index_mismatch error, got %+v", tc.name, res.Errors)
				}
			})
		}
	})

	t.Run("should verify every manifest actions[].route exists in live routes", func(t *testing.T) {
		res := ValidateExtensionPackage(context.Background(), map[string][]byte{
			"manifest.json": []byte(`{
				"id": "tfkr/actions",
				"name": "Actions",
				"version": "1.0.0",
				"actions": [{"id":"a1","label":"Go","on":"pair","route":"missing_route"}]
			}`),
			"routes.lua": []byte(`return { existing = function() end }`),
		}, 1)
		if res.Valid {
			t.Fatal("\nwanted:\nvalid=false for unknown action route\ngot:\nvalid=true")
		}
		if !strings.Contains(diagnosticMessages(res.Errors), "unknown_action_route") {
			t.Fatalf("\nwanted:\nunknown_action_route error\ngot:\n%+v", res.Errors)
		}
	})

	t.Run("should warn on Lua string.* and string method calls pointing to marasi.strings and marasi.regex without false positives", func(t *testing.T) {
		files := map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/warn","name":"Warn","version":"1.0.0","permissions":["hooks:read"]}`),
			"hooks.lua": []byte(`
				-- Comments mentioning string.sub(x, 1) and s:gsub("a", "b") must be ignored
				--[[ Block comment: string.format("%s", x) and x:lower() ]]
				local literal = "string.match(x, 'a') and y:upper()"
				local longlit = [[string.find(a, b) and z:sub(1, 2)]]
				return {
					request = function(req)
						local a = marasi.strings:lower(req:path())
						local b = marasi.strings:upper(a)
						local c = marasi.regex:match("^/api", a)
						local r = marasi.random:string(8)
						local u = req:url():string()
						local bad1 = string.format("%s", a)
						local bad2 = a:match("^/api")
						local bad3 = a:gsub("a", "b")
						local bad4 = a:gmatch("%w+")
						local bad5 = a:find("api")
						local bad6 = a:lower()
						local bad7 = a:upper()
						local bad8 = a:sub(1, 3)
						return b, c, r, u, bad1, bad2, bad3, bad4, bad5, bad6, bad7, bad8
					end,
				}
			`),
			"lib/helper.lua": []byte(`
				return {
					clean = function(s) return string.lower(s) end,
				}
			`),
		}

		res := ValidateExtensionPackage(context.Background(), files, 1)
		if !res.Valid {
			t.Fatalf("\nwanted:\nvalid=true (warnings must not fail validation)\ngot:\nerrors=%+v", res.Errors)
		}
		// Expect 8 warnings in hooks.lua (bad1..bad8) + 1 warning in lib/helper.lua (string.lower).
		if len(res.Warnings) != 9 {
			t.Fatalf("\nwanted:\n9 warnings\ngot:\n%d: %+v", len(res.Warnings), res.Warnings)
		}
		for _, w := range res.Warnings {
			if w.Line <= 0 || w.Column <= 0 {
				t.Errorf("warning missing line/column: %+v", w)
			}
			if !strings.Contains(w.Message, "marasi.strings") || !strings.Contains(w.Message, "marasi.regex") {
				t.Errorf("warning must point to marasi.strings and marasi.regex: %+v", w)
			}
		}
	})
}
