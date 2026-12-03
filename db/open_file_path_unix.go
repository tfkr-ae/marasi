//go:build unix

package db

import (
	"fmt"
	"os"
)

// openFilePath returns a path that opens the file file already has open,
// whatever its name now names: /dev/fd/N, which every Unix Marasi builds for
// provides.
func openFilePath(file *os.File) string {
	return fmt.Sprintf("/dev/fd/%d", file.Fd())
}
