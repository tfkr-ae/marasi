//go:build darwin || linux

package main

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// promptOnTerminal runs a secret set command on a pseudo-terminal, calls
// answer once the prompt shows, and returns everything the terminal showed,
// whether it still echoes, and the command's error.
func promptOnTerminal(t *testing.T, command *exec.Cmd, answer func(terminal *os.File)) (string, bool, error) {
	t.Helper()
	master, terminal := openTestTerminal(t)
	command.Stdin, command.Stdout, command.Stderr = terminal, terminal, terminal
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer command.Process.Kill()

	chunks := make(chan []byte, 64)
	go func() {
		defer close(chunks)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				chunks <- bytes.Clone(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()

	var shown []byte
	answered := false
	deadline := time.After(20 * time.Second)
	for {
		select {
		case chunk := <-chunks:
			shown = append(shown, chunk...)
			if !answered && bytes.Contains(shown, []byte("Value for ")) {
				answered = true
				// ReadPassword turns echo off just after the prompt is written.
				for terminalEchoes(t, terminal) {
					time.Sleep(time.Millisecond)
				}
				answer(master)
			}
		case err := <-exited:
			for {
				select {
				case chunk := <-chunks:
					shown = append(shown, chunk...)
					continue
				case <-time.After(100 * time.Millisecond):
				}
				return string(shown), terminalEchoes(t, terminal), err
			}
		case <-deadline:
			t.Fatalf("\nwanted:\nthe command to finish\ngot:\n%q", shown)
		}
	}
}

func terminalEchoes(t *testing.T, terminal *os.File) bool {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(terminal.Fd()), testGetTermios)
	if err != nil {
		t.Fatalf("reading terminal state: %v", err)
	}
	return state.Lflag&unix.ECHO != 0
}

func TestExtensionSecretPrompt(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	sent := startSecretAPI(t, configDir)
	args := []string{"--config-dir", configDir, "--instance", "work", "extension", "secret", "set", "tfkr/alpha", "API_KEY"}

	t.Run("should read a typed value without showing it", func(t *testing.T) {
		shown, echoes, err := promptOnTerminal(t, exec.Command(binary, args...), func(master *os.File) {
			master.WriteString(secretTestValue + "\n")
		})
		if err != nil || strings.Contains(shown, secretTestValue) || !strings.Contains(shown, "secret API_KEY set") || !echoes {
			t.Fatalf("\nwanted:\na confirmation without the value, echo restored\ngot:\n%q echoes %v err %v", shown, echoes, err)
		}
		if got := sent.snapshot(); got.Method != http.MethodPut || got.Body != `{"value":"`+secretTestValue+`"}` {
			t.Fatalf("\nwanted:\nPUT with the typed value\ngot:\n%s %s", got.Method, got.Body)
		}
	})

	t.Run("should set nothing and restore echo when interrupted", func(t *testing.T) {
		sent.reset()
		command := exec.Command(binary, args...)
		shown, echoes, err := promptOnTerminal(t, command, func(*os.File) {
			command.Process.Signal(syscall.SIGINT)
		})
		if err == nil || !strings.Contains(shown, "interrupted") || !echoes || sent.snapshot().Method == http.MethodPut {
			t.Fatalf("\nwanted:\nan interrupted command, echo restored, no PUT\ngot:\n%q echoes %v err %v", shown, echoes, err)
		}
	})
}
