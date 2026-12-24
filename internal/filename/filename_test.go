package filename

import (
	"runtime"
	"testing"
)

func TestValid(t *testing.T) {
	for _, name := range []string{"pentest", "with space", ".hidden", "v1.2", "a..b", "~"} {
		if !Valid(name) {
			t.Errorf("Valid(%q): wanted true, got false", name)
		}
	}
	for _, name := range []string{"", ".", "..", "./", "a/b", "../a", "/a", "a/", "a\x00b"} {
		if Valid(name) {
			t.Errorf("Valid(%q): wanted false, got true", name)
		}
	}
	// Only Windows reads these as another entry. Elsewhere they are ordinary names.
	for _, name := range []string{"...", ". .", "a.", "a ", "a:b", "a::$INDEX_ALLOCATION"} {
		if got, want := Valid(name), runtime.GOOS != "windows"; got != want {
			t.Errorf("Valid(%q): wanted %t, got %t", name, want, got)
		}
		if !windowsAlias(name) {
			t.Errorf("windowsAlias(%q): wanted true, got false", name)
		}
	}
}
