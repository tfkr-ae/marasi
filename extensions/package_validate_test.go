package extensions

import (
	"context"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestValidateExtensionPackage_StringMethodLinterAliasesAndPcallRegex(t *testing.T) {
	t.Parallel()

	t.Run("should suppress lua_string_method warnings for marasi.strings and marasi.regex aliases and pcall-compiled regexes", func(t *testing.T) {
		files := map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/autorize-like","name":"Autorize Like","version":"1.0.0","permissions":["hooks:read"]}`),
			"lib/engine.lua": []byte(`
local S = marasi.strings
local R = marasi.regex
local S2, R2 = marasi.strings, marasi.regex
local compile = marasi.regex.compile

local function match_all(pat, input)
	local s = S:lower(input or "")
	local u = S:upper(s)
	local u2 = S2:upper(s)

	local direct = R:compile(pat)
	local direct2 = R2:compile(pat)
	local ok1, re1 = pcall(marasi.regex.compile, marasi.regex, pat)
	local ok2, re2 = pcall(function() return marasi.regex:compile(pat) end)
	local ok3, re3 = pcall(function()
		local p = S:trim(pat)
		return R:compile(p)
	end)
	local ok4, re4 = pcall(R.compile, R, pat)
	local ok5, re5 = pcall(compile, marasi.regex, pat)
	local ok6, re6
	ok6, re6 = pcall(function() return marasi.regex:compile(pat) end)

	local m0 = R:match(pat, u)
	local m1 = direct:match(u) and direct:find(u)
	local m2 = direct2:match(u2)
	local m3 = ok1 and re1 and re1:match(u) and re1:find(u)
	local m4 = ok2 and re2 and re2:match(u) and re2:find(u)
	local m5 = ok3 and re3 and re3:match(u)
	local m6 = ok4 and re4 and re4:find(u)
	local m7 = ok5 and re5 and re5:match(u)
	local m8 = ok6 and re6 and re6:match(u)
	return m0, m1, m2, m3, m4, m5, m6, m7, m8
end

return { match_all = match_all }
`),
			"hooks.lua": []byte(`
local engine = require("engine")
return {
	request = function(req)
		engine.match_all("^/api", req:path())
	end,
}
`),
		}

		res := ValidateExtensionPackage(context.Background(), files, 1)
		if !res.Valid {
			t.Fatalf("\nwanted:\nvalid=true\ngot:\nerrors=%+v", res.Errors)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("\nwanted:\nzero warnings\ngot:\n%+v", res.Warnings)
		}

		packed, err := PackFiles(context.Background(), files, 1)
		if err != nil {
			t.Fatalf("PackFiles: %v", err)
		}
		if len(packed.Warnings) != 0 {
			t.Fatalf("\nwanted:\nzero pack warnings\ngot:\n%+v", packed.Warnings)
		}
	})

	t.Run("should still emit lua_string_method warnings on non-alias variables, table fields, and non-regex methods", func(t *testing.T) {
		files := map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/real-warnings","name":"Real Warnings","version":"1.0.0","permissions":["hooks:read"]}`),
			"hooks.lua": []byte(`
local S = marasi.strings
return {
	request = function(req)
		-- Calling a method on marasi.strings produces a string, NOT an alias.
		local lowered = marasi.strings:lower(req:path())
		local bad1 = lowered:lower()
		local ok, re = pcall(function() return marasi.regex:compile("^/api") end)
		-- Only :match and :find are suppressed on compiled regexes; :lower is still invalid.
		local bad2 = ok and re:lower()
		-- Accessing .re on another object is not the local regex variable.
		local obj = { re = "hello" }
		local bad3 = obj.re:match("h")
		-- Unrelated pcall does not suppress warnings.
		local ok2, str = pcall(function() return S:upper("x") end)
		local bad4 = ok2 and str:find("X")
		return bad1, bad2, bad3, bad4
	end,
}
`),
		}

		res := ValidateExtensionPackage(context.Background(), files, 1)
		if !res.Valid {
			t.Fatalf("\nwanted:\nvalid=true\ngot:\nerrors=%+v", res.Errors)
		}
		if len(res.Warnings) != 4 {
			t.Fatalf("\nwanted:\n4 warnings\ngot:\n%d: %+v", len(res.Warnings), res.Warnings)
		}
		for _, w := range res.Warnings {
			if w.Code != "lua_string_method" {
				t.Errorf("\nwanted:\nlua_string_method\ngot:\n%+v", w)
			}
		}
	})
}

func TestValidateExtensionPackage_OnLoadLifecycleHook(t *testing.T) {
	t.Parallel()

	t.Run("should recognize on_load in routes.lua, set index.on_load=true, and exclude it from routes", func(t *testing.T) {
		files := map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/onload-ok","name":"OnLoad OK","version":"1.0.0"}`),
			"routes.lua": []byte(`
return {
	on_load = function()
		marasi:state():set("hydrated", true)
	end,
	status = {
		readonly = true,
		handler = function() return { hydrated = marasi:state():get("hydrated") } end,
	},
}
`),
		}

		res := ValidateExtensionPackage(context.Background(), files, 1)
		if !res.Valid {
			t.Fatalf("\nwanted:\nvalid=true\ngot:\nerrors=%+v", res.Errors)
		}
		if res.Index == nil || !res.Index.OnLoad {
			t.Fatalf("\nwanted:\nindex.OnLoad=true\ngot:\n%+v", res.Index)
		}
		if _, exists := res.Index.Routes[domain.ExtensionLifecycleOnLoad]; exists {
			t.Fatalf("\nwanted:\non_load excluded from index.Routes\ngot:\n%+v", res.Index.Routes)
		}
		if _, exists := res.Index.Routes["status"]; !exists {
			t.Fatalf("\nwanted:\nstatus route present\ngot:\n%+v", res.Index.Routes)
		}

		// PackFiles should produce an index.json that passes parity checks.
		packed, err := PackFiles(context.Background(), files, 1)
		if err != nil {
			t.Fatalf("PackFiles: %v", err)
		}
		if packed.Package.Index == nil || !packed.Package.Index.OnLoad {
			t.Fatalf("\nwanted:\npacked index.OnLoad=true\ngot:\n%+v", packed.Package.Index)
		}
	})

	t.Run("should reject non-function on_load, action targeting on_load, and index.json on_load mismatches", func(t *testing.T) {
		t.Run("should reject non-function on_load", func(t *testing.T) {
			res := ValidateExtensionPackage(context.Background(), map[string][]byte{
				"manifest.json": []byte(`{"id":"tfkr/bad-onload","name":"Bad","version":"1.0.0"}`),
				"routes.lua":    []byte(`return { on_load = { handler = function() end } }`),
			}, 1)
			if res.Valid || !strings.Contains(diagnosticMessages(res.Errors), "invalid_lifecycle_handler") {
				t.Fatalf("\nwanted:\ninvalid_lifecycle_handler error\ngot:\nvalid=%v errors=%+v", res.Valid, res.Errors)
			}
		})

		t.Run("should reject manifest action targeting on_load", func(t *testing.T) {
			res := ValidateExtensionPackage(context.Background(), map[string][]byte{
				"manifest.json": []byte(`{
					"id": "tfkr/action-onload",
					"name": "Action OnLoad",
					"version": "1.0.0",
					"actions": [{"id":"boot","label":"Boot","on":"project","route":"on_load"}]
				}`),
				"routes.lua": []byte(`return { on_load = function() end }`),
			}, 1)
			if res.Valid || !strings.Contains(diagnosticMessages(res.Errors), "unknown_action_route") {
				t.Fatalf("\nwanted:\nunknown_action_route error\ngot:\nvalid=%v errors=%+v", res.Valid, res.Errors)
			}
		})

		t.Run("should reject index.json declaring on_load in routes map", func(t *testing.T) {
			res := ValidateExtensionPackage(context.Background(), map[string][]byte{
				"manifest.json": []byte(`{"id":"tfkr/index-route-onload","name":"Bad Index","version":"1.0.0"}`),
				"routes.lua":    []byte(`return { on_load = function() end }`),
				"index.json":    []byte(`{"hooks":[],"routes":{"on_load":{"readonly":false}}}`),
			}, 1)
			if res.Valid || !strings.Contains(diagnosticMessages(res.Errors), "invalid_rig_index") {
				t.Fatalf("\nwanted:\ninvalid_rig_index error\ngot:\nvalid=%v errors=%+v", res.Valid, res.Errors)
			}
		})

		t.Run("should reject index.json missing on_load=true", func(t *testing.T) {
			res := ValidateExtensionPackage(context.Background(), map[string][]byte{
				"manifest.json": []byte(`{"id":"tfkr/missing-onload","name":"Missing","version":"1.0.0"}`),
				"routes.lua":    []byte(`return { on_load = function() end }`),
				"index.json":    []byte(`{"hooks":[],"routes":{}}`),
			}, 1)
			if res.Valid || !strings.Contains(diagnosticMessages(res.Errors), "index_mismatch") {
				t.Fatalf("\nwanted:\nindex_mismatch error\ngot:\nvalid=%v errors=%+v", res.Valid, res.Errors)
			}
		})

		t.Run("should reject index.json declaring on_load=true when routes.lua omits it", func(t *testing.T) {
			res := ValidateExtensionPackage(context.Background(), map[string][]byte{
				"manifest.json": []byte(`{"id":"tfkr/extra-onload","name":"Extra","version":"1.0.0"}`),
				"routes.lua":    []byte(`return { ping = function() return "ok" end }`),
				"index.json":    []byte(`{"hooks":[],"routes":{"ping":{"readonly":false}},"on_load":true}`),
			}, 1)
			if res.Valid || !strings.Contains(diagnosticMessages(res.Errors), "index_mismatch") {
				t.Fatalf("\nwanted:\nindex_mismatch error\ngot:\nvalid=%v errors=%+v", res.Valid, res.Errors)
			}
		})
	})
}
