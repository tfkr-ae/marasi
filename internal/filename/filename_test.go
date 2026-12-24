package filename

import (
	"runtime"
	"testing"
)

func TestValid(t *testing.T) {
	windows := runtime.GOOS == "windows"
	for _, test := range []struct {
		names     []string
		valid     bool
		validDir  bool
		asWindows bool // Windows opens another entry for these names.
	}{
		{names: []string{"pentest", "with space", ".hidden", "v1.2", "a..b", "~"}, valid: true, validDir: true},
		{names: []string{"", ".", "..", "./", "a/b", "../a", "/a", "a/", "a\x00b"}},
		// The directory itself on Windows, ordinary names elsewhere.
		{names: []string{"...", ". .", " "}, valid: !windows, validDir: !windows, asWindows: true},
		// Another entry on Windows, ordinary names elsewhere.
		{names: []string{"a.", "a ", " a "}, valid: true, validDir: !windows, asWindows: true},
	} {
		for _, name := range test.names {
			if got := Valid(name); got != test.valid {
				t.Errorf("Valid(%q): wanted %t, got %t", name, test.valid, got)
			}
			if got := ValidDir(name); got != test.validDir {
				t.Errorf("ValidDir(%q): wanted %t, got %t", name, test.validDir, got)
			}
			if test.asWindows && !windowsAlias(name) {
				t.Errorf("windowsAlias(%q): wanted true, got false", name)
			}
		}
	}
	for _, name := range []string{"a:b", "a::$INDEX_ALLOCATION"} {
		if got := ValidDir(name); got == windows {
			t.Errorf("ValidDir(%q): wanted %t, got %t", name, !windows, got)
		}
	}
}
