// Package filename checks names that become one file or directory inside a
// directory Marasi manages.
package filename

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Valid reports whether name names one entry directly inside a directory.
func Valid(name string) bool {
	// "." is local and its own base, but it names the directory itself.
	if name == "" || name == "." || strings.ContainsRune(name, 0) || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return false
	}
	return runtime.GOOS != "windows" || !windowsAlias(name)
}

// windowsAlias reports whether Windows opens a different entry than the one
// name spells. It drops trailing dots and spaces, so "..." is the directory
// itself and "a." is "a", and it reads what follows a colon as a stream of the
// entry before it, so "a::$INDEX_ALLOCATION" is the directory "a".
func windowsAlias(name string) bool {
	return strings.TrimRight(name, ". ") != name || strings.Contains(name, ":")
}
