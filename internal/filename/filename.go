// Package filename checks names that become one file or directory inside a
// directory Marasi manages.
package filename

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Valid reports whether name is one local filename and not the directory that
// would hold it.
func Valid(name string) bool {
	// "." is local and its own base, but it names the directory itself.
	if name == "" || name == "." || strings.ContainsRune(name, 0) || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return false
	}
	// Windows drops trailing dots and spaces, so "..." is the directory too.
	return runtime.GOOS != "windows" || strings.TrimRight(name, ". ") != ""
}

// ValidDir reports whether name is Valid and opens the entry it spells. Use it
// for a directory that is removed with everything under it, where opening
// another entry loses that entry's data.
func ValidDir(name string) bool {
	return Valid(name) && (runtime.GOOS != "windows" || !windowsAlias(name))
}

// windowsAlias reports whether Windows opens a different entry than the one
// name spells. It drops trailing dots and spaces, so "a." is "a", and it reads
// what follows a colon as a stream of the entry before it, so
// "a::$INDEX_ALLOCATION" is the directory "a".
func windowsAlias(name string) bool {
	return strings.TrimRight(name, ". ") != name || strings.Contains(name, ":")
}
