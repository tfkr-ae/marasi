//go:build windows

package db

import "os"

// openFilePath returns the name file was opened by. Windows has no path for
// an open handle, so a file replaced after it was opened is read by name.
// Replacing a directory on the path with a symlink needs privileges there.
func openFilePath(file *os.File) string {
	return file.Name()
}
