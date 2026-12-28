package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

// watchProcess is a running command that prints until it is stopped, such as
// extension push --watch or events, and its output lines.
type watchProcess struct {
	t       *testing.T
	command *exec.Cmd
	lines   chan string
	done    chan struct{} // closed once the command has ended with err
	err     error
}

func startExtensionWatch(t *testing.T, command *exec.Cmd) *watchProcess {
	t.Helper()
	reader, writer := io.Pipe()
	command.Stdout, command.Stderr = writer, writer
	watch := &watchProcess{t: t, command: command, lines: make(chan string, 1000), done: make(chan struct{})}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(nil, 1<<20)
		for scanner.Scan() {
			watch.lines <- scanner.Text()
		}
		close(watch.lines)
	}()
	go func() {
		watch.err = command.Wait()
		writer.Close()
		close(watch.done)
	}()
	t.Cleanup(func() {
		command.Process.Kill()
		for range watch.lines {
			// Unread output would keep the command from ending.
		}
		<-watch.done
	})
	return watch
}

// waitFor returns the lines up to the first one containing want.
func (watch *watchProcess) waitFor(want string) string {
	watch.t.Helper()
	var seen []string
	timeout := time.After(e2eTimeout)
	for {
		select {
		case line, open := <-watch.lines:
			if !open {
				watch.t.Fatalf("\nwanted:\n%q\ngot:\nthe watch ended after %q", want, seen)
			}
			seen = append(seen, line)
			if strings.Contains(line, want) {
				return strings.Join(seen, "\n")
			}
		case <-timeout:
			watch.t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, seen)
		}
	}
}

func (watch *watchProcess) waitExit() error {
	watch.t.Helper()
	select {
	case <-watch.done:
		return watch.err
	case <-time.After(e2eTimeout):
		watch.t.Fatal("the watch did not end")
		return nil
	}
}

func saveExtensionFile(t *testing.T, folder, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func saveExtensionFolder(t *testing.T, folder string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		saveExtensionFile(t, folder, name, content)
	}
}

func TestExtensionPushWatchRequests(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	start := func(t *testing.T, folder string, push http.HandlerFunc, args ...string) (*watchProcess, *cannedControlRequest, *atomic.Pointer[string]) {
		configDir := serviceConfigDir(t)
		token := &atomic.Pointer[string]{}
		first := "run.1"
		token.Store(&first)
		sent := startCannedControlAPIHandler(t, configDir, "watch", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/service/status" {
				fmt.Fprintf(w, `{"status":"running","project_token":%q}`, *token.Load())
				return
			}
			push(w, r)
		})
		command := exec.Command(binary, append([]string{"--config-dir", configDir, "--instance", "watch", "extension", "push", folder, "--watch"}, args...)...)
		return startExtensionWatch(t, command), sent, token
	}
	accept := func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"id":"`+argumentInstalledID+`","package_id":"tfkr/pushed","version":"1.0.0","status":"enabled","digest":"d1"}`+"\n")
	}
	pushes := func(sent *cannedControlRequest) (out []controlRequest) {
		for _, request := range sent.requests() {
			if request.Method == http.MethodPost {
				out = append(out, request)
			}
		}
		return out
	}

	t.Run("should send one approved push per save under the first project token and end on an interrupt", func(t *testing.T) {
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))
		watch, sent, _ := start(t, folder, accept)
		watch.waitFor("pushed as")
		saveExtensionFile(t, folder, "README.md", "not part of a package")
		time.Sleep(time.Second)
		got := pushes(sent)
		if len(got) != 1 || got[0].Path != "/extensions" || got[0].RawQuery != "replace=true&approve=true" || got[0].Header.Get("X-Marasi-Project-Token") != "run.1" {
			t.Fatalf("\nwanted:\none POST /extensions?replace=true&approve=true with run.1\ngot:\n%+v", got)
		}
		if runtime.GOOS == "windows" {
			return
		}
		watch.command.Process.Signal(syscall.SIGINT)
		if err := watch.waitExit(); err != nil {
			t.Fatalf("\nwanted:\nexit 0\ngot:\n%v", err)
		}
	})

	t.Run("should not send a save that is still being written", func(t *testing.T) {
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))
		watch, sent, _ := start(t, folder, accept)
		watch.waitFor("pushed as")

		// Every prefix written here is a valid module, so only waiting can tell
		// that the file is not finished.
		file, err := os.Create(filepath.Join(folder, "routes.lua"))
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(file, "return { version = function() return 1 end }\n")
		for range 30 {
			io.WriteString(file, "-- more\n")
			time.Sleep(40 * time.Millisecond)
		}
		io.WriteString(file, "-- end")
		file.Close()
		watch.waitFor("pushed as")
		got := pushes(sent)
		if len(got) != 2 {
			t.Fatalf("\nwanted:\n2 pushes\ngot:\n%d", len(got))
		}
		pkg, err := domain.ParseExtensionArchive([]byte(got[1].Body))
		if err != nil || !bytes.HasSuffix(pkg.Files["routes.lua"], []byte("-- end")) {
			t.Fatalf("\nwanted:\nthe finished file\ngot:\n%+v (err=%v)", pkg, err)
		}
	})

	t.Run("should stop without sending the save when the project changed", func(t *testing.T) {
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))
		watch, sent, token := start(t, folder, accept)
		watch.waitFor("pushed as")
		next := "run.2"
		token.Store(&next)
		saveExtensionFolder(t, folder, pushTestFolder("2.0.0", `[]`))
		watch.waitFor("the open project changed")
		if err := watch.waitExit(); exitCode(err) != 1 || len(pushes(sent)) != 1 {
			t.Fatalf("\nwanted:\nexit 1 after one push\ngot:\n%v after %d", err, len(pushes(sent)))
		}
	})

	t.Run("should stop when the instance says the project changed during the push", func(t *testing.T) {
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))
		watch, _, _ := start(t, folder, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"project_changed","message":"no"}`)
		})
		watch.waitFor("the open project changed")
		if err := watch.waitExit(); exitCode(err) != 1 {
			t.Fatalf("\nwanted:\nexit 1\ngot:\n%v", err)
		}
	})

	t.Run("should write one JSON object per save and carry on after a refusal", func(t *testing.T) {
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))
		var count atomic.Int32
		watch, _, _ := start(t, folder, func(w http.ResponseWriter, r *http.Request) {
			if count.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"lua_error","message":"boom"}`)
				return
			}
			accept(w, r)
		}, "--json")
		refused := watch.waitFor("boom")
		saveExtensionFolder(t, folder, pushTestFolder("2.0.0", `[]`))
		accepted := watch.waitFor(argumentInstalledID)
		for _, line := range []string{refused, accepted} {
			var object map[string]any
			if err := json.Unmarshal([]byte(line), &object); err != nil {
				t.Errorf("\nwanted:\none JSON object\ngot:\n%q", line)
			}
		}
	})

	t.Run("should end at once when the folder does not exist", func(t *testing.T) {
		watch, sent, _ := start(t, filepath.Join(t.TempDir(), "missing"), accept)
		watch.waitFor("missing")
		if err := watch.waitExit(); exitCode(err) != 1 || len(pushes(sent)) != 0 {
			t.Fatalf("\nwanted:\nexit 1 and no push\ngot:\n%v", err)
		}
	})
}
