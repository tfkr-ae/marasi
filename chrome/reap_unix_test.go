//go:build !windows

package chrome

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStart_ReapsChrome(t *testing.T) {
	t.Run("should leave no zombie once Chrome exits", func(t *testing.T) {
		script := filepath.Join(t.TempDir(), "reaped-chrome")
		pidFile := filepath.Join(t.TempDir(), "pid")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho $$ > '"+pidFile+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		l := NewLauncher(WithConfigDir(t.TempDir()), WithCustomPaths([]PathConfig{{OS: runtime.GOOS, Path: script}}))
		if err := l.Start(); err != nil {
			t.Fatal(err)
		}
		var state string
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			raw, _ := os.ReadFile(pidFile)
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				continue
			}
			out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			if state = strings.TrimSpace(string(out)); state == "" {
				return
			}
		}
		t.Fatalf("\nwanted:\nthe process gone\ngot:\nstate %q", state)
	})
}
