package extensions

import (
	"reflect"
	"strings"
	"testing"
)

func TestRegexLibrary(t *testing.T) {
	t.Run("should compile a pattern into regexp userdata with working methods", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		err := ext.ExecuteLua(`
			local re = marasi.regex:compile("(?P<kind>Bearer|Basic) ([A-Za-z0-9._-]+)")
			local named = re:find_named_submatch("Authorization: Bearer tok_123")
			return {
				matched = re:match("Bearer tok_123"),
				anchored = re:is_anchored_match("Bearer tok_123"),
				not_anchored = re:is_anchored_match("Authorization: Bearer tok_123"),
				kind = named.kind,
				replaced = re:replace("Bearer tok_123", "$1 [REDACTED]"),
				pat = re:pattern(),
			}
		`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}
		got := GoValue(ext.LuaState, -1)
		want := map[string]any{
			"matched":      true,
			"anchored":     true,
			"not_anchored": false,
			"kind":         "Bearer",
			"replaced":     "Bearer [REDACTED]",
			"pat":          "(?P<kind>Bearer|Basic) ([A-Za-z0-9._-]+)",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%#v\ngot:\n%#v", want, got)
		}
	})

	t.Run("should perform one-shot RE2 matching", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		err := ext.ExecuteLua(`
			return {
				yes = marasi.regex:match("^/api/v[0-9]+/users$", "/api/v2/users"),
				no = marasi.regex:match("^/api/v[0-9]+/users$", "/api/v2/orders"),
			}
		`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}
		got := GoValue(ext.LuaState, -1)
		want := map[string]any{"yes": true, "no": false}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%#v\ngot:\n%#v", want, got)
		}
	})

	t.Run("should enforce 4 KiB pattern cap and reject invalid RE2 syntax cleanly", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")

		// Exact 4 KiB (4096 bytes) pattern must succeed for both compile and match.
		if err := ext.ExecuteLua(`
			local pat = marasi.strings["repeat"](marasi.strings, "a", 4096)
			local re = marasi.regex:compile(pat)
			assert(re:match(pat) == true)
			assert(marasi.regex:match(pat, pat) == true)
		`); err != nil {
			t.Fatalf("\nwanted:\nexact 4 KiB pattern to succeed\ngot:\n%v", err)
		}

		// 4097 bytes must fail cleanly for both compile and match.
		for _, code := range []string{
			`marasi.regex:compile(marasi.strings["repeat"](marasi.strings, "a", 4097))`,
			`marasi.regex:match(marasi.strings["repeat"](marasi.strings, "a", 4097), "a")`,
		} {
			got := luaError(t, ext, code)
			if !strings.Contains(strings.ToLower(got), "exceeds") {
				t.Errorf("%s\nwanted:\nerror mentioning exceeds\ngot:\n%q", code, got)
			}
		}

		// Invalid RE2 syntax and unsupported backtracking features (lookahead) must fail cleanly.
		for _, code := range []string{
			`marasi.regex:compile("(")`,
			`marasi.regex:compile("(?=lookahead)")`,
			`marasi.regex:match("[unclosed", "abc")`,
		} {
			got := luaError(t, ext, code)
			if got == "" || !strings.Contains(strings.ToLower(got), "regex") {
				t.Errorf("%s\nwanted:\nclean regex compile error\ngot:\n%q", code, got)
			}
		}
	})

	t.Run("should keep Lua string stdlib absent in extension runtime", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		if err := ext.ExecuteLua(`return string == nil`); err != nil {
			t.Fatalf("executing lua: %v", err)
		}
		if got := GoValue(ext.LuaState, -1); got != true {
			t.Fatalf("\nwanted:\nstring == nil (true)\ngot:\n%v", got)
		}
	})
}
