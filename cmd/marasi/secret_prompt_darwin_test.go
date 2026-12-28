package main

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

const testGetTermios = unix.TIOCGETA

// openTestTerminal returns both ends of a new pseudo-terminal.
func openTestTerminal(t *testing.T) (master, terminal *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { master.Close() })
	fd := int(master.Fd())
	for _, request := range []uint{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		if err := unix.IoctlSetInt(fd, request, 0); err != nil {
			t.Fatalf("unlocking pseudo-terminal: %v", err)
		}
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		t.Fatal(err)
	}
	// The terminal's number is the master's minor device number.
	terminal, err = os.OpenFile(fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(stat.Rdev))), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening terminal: %v", err)
	}
	t.Cleanup(func() { terminal.Close() })
	return master, terminal
}
