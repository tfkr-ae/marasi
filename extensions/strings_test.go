package extensions

import (
	"reflect"
	"strings"
	"testing"
)

func TestStringsLibrary(t *testing.T) {
	tests := []struct {
		name    string
		luaCode string
		want    any
	}{
		{
			name:    "strings:upper should make all characters upper case",
			luaCode: `return marasi.strings:upper("marasi")`,
			want:    "MARASI",
		},
		{
			name:    "strings:lower should make all characters lower case",
			luaCode: `return marasi.strings:lower("MaraSi")`,
			want:    "marasi",
		},
		{
			name:    "strings:reverse should reverse the input string",
			luaCode: `return marasi.strings:reverse("isaram")`,
			want:    "marasi",
		},
		{
			name:    "strings:len should return the correct string length",
			luaCode: `return marasi.strings:len("marasi")`,
			want:    6.0,
		},
		{
			name:    `strings:replace (without replacement and occurence) should fall back to ""`,
			luaCode: `return marasi.strings:replace("marasi test script", " test")`,
			want:    "marasi script",
		},
		{
			name:    `strings:replace (with replacement and without occurence) should fall back to unlimited occurences`,
			luaCode: `return marasi.strings:replace("marasi marasi marasi script", "marasi ", "")`,
			want:    "script",
		},
		{
			name:    `strings:replace (with replacement and with occurence) should replace string n-number of times`,
			luaCode: `return marasi.strings:replace("marasi marasi marasi script", "marasi ", "", 2)`,
			want:    "marasi script",
		},
		{
			name:    "strings:contains should return true if input contains substring",
			luaCode: `return marasi.strings:contains("Authorization: Bearer 12345", "Authorization")`,
			want:    true,
		},
		{
			name:    "strings:contains should return false if input doesn't contain substring",
			luaCode: `return marasi.strings:contains("Authorization: Bearer 12345", "JWT")`,
			want:    false,
		},
		{
			name:    "strings:has_prefix should return true if string has prefix",
			luaCode: `return marasi.strings:has_prefix("Authorization: Bearer 12345", "Authorization:")`,
			want:    true,
		},
		{
			name:    "strings:has_prefix should return false if string doesn't have the prefix",
			luaCode: `return marasi.strings:has_prefix("Authorization: Bearer 12345", "Authorization: Basic")`,
			want:    false,
		},
		{
			name:    "strings:has_suffix should return true if the string has a suffix",
			luaCode: `return marasi.strings:has_suffix("https://marasi.app/document.txt", ".txt")`,
			want:    true,
		},
		{
			name:    "strings:has_suffix should return false if the string doesn't have a suffix",
			luaCode: `return marasi.strings:has_suffix("https://marasi.app/document.txt", ".jpg")`,
			want:    false,
		},
		{
			name:    "strings:split should split string at the separator",
			luaCode: `return marasi.strings:split("marasi, app, split, comma", ", ")`,
			want:    []any{"marasi", "app", "split", "comma"},
		},
		{
			name:    "strings:trim should trim the input string from spaces",
			luaCode: `return marasi.strings:trim(" marasi app   ")`,
			want:    "marasi app",
		},
		{
			name:    "strings:substring should return the substring of a string",
			luaCode: `return marasi.strings:substring("marasi", 0, 3)`,
			want:    "mar",
		},
		{
			name:    "strings:substring should return the substring of a string with multibyte characters",
			luaCode: `return marasi.strings:substring("السلام عليكم", 0, 3)`,
			want:    "الس",
		},
		{
			name:    "strings:substring should correctly clamp start to 0 if input is negative",
			luaCode: `return marasi.strings:substring("marasi", -5, 3)`,
			want:    "mar",
		},
		{
			name:    "strings:substring should correctly clamp end to len(input) if end > len(input)",
			luaCode: `return marasi.strings:substring("marasi", 3, 7)`,
			want:    "asi",
		},
		{
			name:    "strings:substring should correctly clamp end to len(input) if end is not provided",
			luaCode: `return marasi.strings:substring("marasi", 3)`,
			want:    "asi",
		},
		{
			name:    "strings:substring should return an empty string if start > len(inputs)",
			luaCode: `return marasi.strings:substring("marasi", 7, 10)`,
			want:    "",
		},
		{
			name:    "strings:substring should return an empty string if end < start",
			luaCode: `return marasi.strings:substring("marasi", 4, 2)`,
			want:    "",
		},
		{
			name:    "strings:substring should return an empty string if input string is empty",
			luaCode: `return marasi.strings:substring("", 0, 1)`,
			want:    "",
		},
		// index
		{
			name:    "strings:index should return 0-based byte index of first match",
			luaCode: `return marasi.strings:index("hello world world", "world")`,
			want:    6.0,
		},
		{
			name:    "strings:index should return -1 when substring is absent",
			luaCode: `return marasi.strings:index("hello", "xyz")`,
			want:    -1.0,
		},
		{
			name:    "strings:index should return 0 for empty substring",
			luaCode: `return marasi.strings:index("hello", "")`,
			want:    0.0,
		},
		// last_index
		{
			name:    "strings:last_index should return 0-based byte index of last match",
			luaCode: `return marasi.strings:last_index("ababa", "ba")`,
			want:    3.0,
		},
		{
			name:    "strings:last_index should return -1 when substring is absent",
			luaCode: `return marasi.strings:last_index("hello", "xyz")`,
			want:    -1.0,
		},
		// join
		{
			name:    "strings:join should join table items with separator",
			luaCode: `return marasi.strings:join({"a", "b", "c"}, ", ")`,
			want:    "a, b, c",
		},
		{
			name:    "strings:join should default separator to empty string",
			luaCode: `return marasi.strings:join({"ma", "ra", "si"})`,
			want:    "marasi",
		},
		{
			name:    "strings:join should return empty string for empty table",
			luaCode: `return marasi.strings:join({}, ",")`,
			want:    "",
		},
		{
			name:    "strings:join should accept numbers alongside strings",
			luaCode: `return marasi.strings:join({"pair", 42}, "-")`,
			want:    "pair-42",
		},
		// trim_prefix & trim_suffix
		{
			name:    "strings:trim_prefix should remove matching prefix",
			luaCode: `return marasi.strings:trim_prefix("Bearer tok123", "Bearer ")`,
			want:    "tok123",
		},
		{
			name:    "strings:trim_prefix should leave string unchanged when prefix does not match",
			luaCode: `return marasi.strings:trim_prefix("Basic tok123", "Bearer ")`,
			want:    "Basic tok123",
		},
		{
			name:    "strings:trim_suffix should remove matching suffix",
			luaCode: `return marasi.strings:trim_suffix("report.json", ".json")`,
			want:    "report",
		},
		{
			name:    "strings:trim_suffix should leave string unchanged when suffix does not match",
			luaCode: `return marasi.strings:trim_suffix("report.txt", ".json")`,
			want:    "report.txt",
		},
		// repeat (Lua keyword: invoke via bracket syntax, with or without self)
		{
			name:    "strings:repeat should repeat input count times with self",
			luaCode: `return marasi.strings["repeat"](marasi.strings, "ab", 3)`,
			want:    "ababab",
		},
		{
			name:    "strings:repeat should repeat input count times without self",
			luaCode: `return marasi.strings["repeat"]("ab", 3)`,
			want:    "ababab",
		},
		{
			name:    "strings:repeat should return empty string for count 0",
			luaCode: `return marasi.strings["repeat"](marasi.strings, "ab", 0)`,
			want:    "",
		},
		{
			name:    "strings:repeat should allow exact 1 MiB output",
			luaCode: `return #marasi.strings["repeat"](marasi.strings, "a", 1048576)`,
			want:    1048576.0,
		},
		// format
		{
			name:    "strings:format should format %s %d %f %x %X %q and %%",
			luaCode: `return marasi.strings:format("%s=%d %.2f %04x %04X %q 100%%", "n", 42, 3.14159, 255, 255, "a\"b\nc")`,
			want:    `n=42 3.14 00ff 00FF "a\"b\nc" 100%`,
		},
		{
			name:    "strings:format should support alignment and sign flags",
			luaCode: `return marasi.strings:format("%-4s|%5d|%+d", "hi", 7, 3)`,
			want:    "hi  |    7|+3",
		},
		{
			name:    "strings:format should format non-string values with %s",
			luaCode: `return marasi.strings:format("%s %s %s", 123, true, nil)`,
			want:    "123 true nil",
		},
		{
			name:    "strings:format should allow exact 1 MiB output",
			luaCode: `return #marasi.strings:format("%s", marasi.strings["repeat"](marasi.strings, "x", 1048576))`,
			want:    1048576.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extension, _ := setupTestExtension(t, "")

			err := extension.ExecuteLua(tt.luaCode)
			if err != nil {
				t.Fatalf("executing lua code %s : %v", tt.luaCode, err)
			}

			got := GoValue(extension.LuaState, -1)

			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("\nwanted:\n%v (%T)\ngot:\n%v (%T)", tt.want, tt.want, got, got)
			}
		})
	}
}

func TestStringsLibraryErrors(t *testing.T) {
	tests := []struct {
		name        string
		luaCode     string
		wantContain string
	}{
		{
			name:        "repeat rejects negative count",
			luaCode:     `return marasi.strings["repeat"](marasi.strings, "a", -1)`,
			wantContain: "non-negative",
		},
		{
			name:        "repeat rejects output over 1 MiB",
			luaCode:     `return marasi.strings["repeat"](marasi.strings, "a", 1048577)`,
			wantContain: "exceeds",
		},
		{
			name:        "repeat rejects huge multiplication overflow without allocating",
			luaCode:     `return marasi.strings["repeat"](marasi.strings, "abcd", 1000000000)`,
			wantContain: "exceeds",
		},
		{
			name:        "join rejects non-string/non-number element",
			luaCode:     `return marasi.strings:join({"ok", {}}, ",")`,
			wantContain: "string",
		},
		{
			name:        "format rejects unsupported specifier %v",
			luaCode:     `return marasi.strings:format("%v", "x")`,
			wantContain: "unsupported format specifier",
		},
		{
			name:        "format rejects unsupported specifier %p",
			luaCode:     `return marasi.strings:format("%p", "x")`,
			wantContain: "unsupported format specifier",
		},
		{
			name:        "format rejects dynamic width %*s",
			luaCode:     `return marasi.strings:format("%*s", 10, "x")`,
			wantContain: "unsupported format specifier",
		},
		{
			name:        "format rejects indexed argument %[1]s",
			luaCode:     `return marasi.strings:format("%[1]s", "x")`,
			wantContain: "unsupported format specifier",
		},
		{
			name:        "format rejects trailing lone percent",
			luaCode:     `return marasi.strings:format("abc%")`,
			wantContain: "trailing",
		},
		{
			name:        "format rejects missing argument",
			luaCode:     `return marasi.strings:format("%s %d", "only-one")`,
			wantContain: "missing argument",
		},
		{
			name:        "format rejects non-number for %d",
			luaCode:     `return marasi.strings:format("%d", "not-a-number")`,
			wantContain: "number",
		},
		{
			name:        "format rejects non-number for %f",
			luaCode:     `return marasi.strings:format("%f", "not-a-number")`,
			wantContain: "number",
		},
		{
			name:        "format rejects non-string for %q",
			luaCode:     `return marasi.strings:format("%q", {})`,
			wantContain: "string",
		},
		{
			name:        "format rejects output exceeding 1 MiB",
			luaCode:     `local chunk = marasi.strings["repeat"](marasi.strings, "a", 600000); return marasi.strings:format("%s%s", chunk, chunk)`,
			wantContain: "exceeds",
		},
		{
			name:        "format rejects huge width padding exceeding 1 MiB",
			luaCode:     `return marasi.strings:format("%1048577s", "a")`,
			wantContain: "exceeds",
		},
		{
			name:        "format rejects huge float precision exceeding 1 MiB",
			luaCode:     `return marasi.strings:format("%.1048577f", 1.5)`,
			wantContain: "exceeds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extension, _ := setupTestExtension(t, "")
			got := luaError(t, extension, tt.luaCode)
			if got == "" {
				t.Fatalf("\nwanted:\nLua error containing %q\ngot:\nno error", tt.wantContain)
			}
			if !strings.Contains(strings.ToLower(got), strings.ToLower(tt.wantContain)) {
				t.Fatalf("\nwanted:\nerror containing %q\ngot:\n%q", tt.wantContain, got)
			}
		})
	}
}
