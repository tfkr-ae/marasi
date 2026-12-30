package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/service"
)

func TestProjectCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should open a project by path on the selected instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "explicit.marasi"))
		body := fmt.Sprintf(`{"project":%q}`+"\n", path)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", path)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		wantBody, err := json.Marshal(struct {
			Path string `json:"path"`
		}{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPost || got.Path != "/project/open" || got.Body != string(wantBody) {
			t.Fatalf("\nwanted:\nPOST /project/open body %s\ngot:\n%s %s body %q", wantBody, got.Method, got.Path, got.Body)
		}
		if stdout != "project: "+path+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", "project: "+path+"\n", stdout, stderr)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", path, "--json")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", body, stdout, stderr, err)
		}
	})

	t.Run("should report on stderr what a switch waits for", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "waiting.marasi"))
		other := canonicalProjectPath(t, filepath.Join(t.TempDir(), "other.marasi"))
		posted := make(chan struct{})
		waiting := fmt.Sprintf(`{"project":%q,"waiting_for":[{"kind":"checkpoint","id":"0193802f-f0e7-73d9-a764-06d21e36780a","type":"request","summary":"GET http://example.com/ HTTP/1.1"},{"kind":"rig","name":"workshop"},{"kind":"work","count":1}]}`, path)
		elsewhere := fmt.Sprintf(`{"project":%q,"waiting_for":[{"kind":"work","count":3}]}`, other)
		wantStderr := "waiting for Checkpoint request 0193802f-f0e7-73d9-a764-06d21e36780a: GET http://example.com/ HTTP/1.1\n" +
			"waiting for rig workshop\n" +
			"waiting for 1 request or control call in project work\n"
		stderr := newAwaitedOutput(wantStderr)
		startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/events" {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, ": connected\n\n")
				w.(http.Flusher).Flush()
				<-posted
				fmt.Fprintf(w, "event: project.waiting\ndata: %s\n\nevent: project.waiting\ndata: %s\n\n", elsewhere, waiting)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			close(posted)
			stderr.wait()
			fmt.Fprintf(w, `{"project":%q}`+"\n", path)
		})

		var stdout bytes.Buffer
		command := exec.Command(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", path)
		command.Stdout, command.Stderr = &stdout, stderr
		if err := command.Run(); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if stdout.String() != "project: "+path+"\n" || stderr.String() != wantStderr {
			t.Fatalf("\nwanted:\nstdout %q, stderr %q\ngot:\nstdout %q, stderr %q", "project: "+path+"\n", wantStderr, stdout.String(), stderr.String())
		}
	})

	t.Run("should treat switch as an alias for open", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "alias.marasi"))
		body := fmt.Sprintf(`{"project":%q}`+"\n", path)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "switch", "--path", path)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		wantBody, err := json.Marshal(struct {
			Path string `json:"path"`
		}{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPost || got.Path != "/project/open" || got.Body != string(wantBody) {
			t.Fatalf("\nwanted:\nPOST /project/open body %s\ngot:\n%s %s body %q", wantBody, got.Method, got.Path, got.Body)
		}
		if stdout != "project: "+path+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", "project: "+path+"\n", stdout, stderr)
		}
	})

	t.Run("should resolve a name under the selected config directory", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path, err := service.ResolveNamedProjectPath(configDir, "named")
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"project":%q}`+"\n", path)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		for _, command := range []string{"open", "switch"} {
			for _, name := range []string{"named", "named.marasi"} {
				sent.reset()
				stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", command, "--name", name)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				wantBody, err := json.Marshal(struct {
					Path string `json:"path"`
				}{Path: path})
				if err != nil {
					t.Fatal(err)
				}
				got := sent.snapshot()
				if got.Method != http.MethodPost || got.Path != "/project/open" || got.Body != string(wantBody) {
					t.Fatalf("\nwanted:\nPOST /project/open body %s\ngot:\n%s %s body %q", wantBody, got.Method, got.Path, got.Body)
				}
				if stdout != "project: "+path+"\n" || stderr != "" {
					t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", "project: "+path+"\n", stdout, stderr)
				}
			}
		}
	})

	t.Run("should resolve a relative path in the CLI process", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		parent, err := os.MkdirTemp(".", "project-cli-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(parent) })
		relativePath := filepath.Join(parent, "relative.marasi")
		if filepath.IsAbs(relativePath) {
			t.Fatal("setup: path should be relative")
		}
		path := canonicalProjectPath(t, relativePath)
		body := fmt.Sprintf(`{"project":%q}`+"\n", path)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", relativePath)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		wantBody, err := json.Marshal(struct {
			Path string `json:"path"`
		}{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		got := sent.snapshot()
		if got.Body != string(wantBody) {
			t.Fatalf("\nwanted:\nbody %s\ngot:\n%s", wantBody, got.Body)
		}
		if stdout != "project: "+path+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", "project: "+path+"\n", stdout, stderr)
		}
	})

	t.Run("should pass a successful response through byte for byte in JSON mode", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "json.marasi"))
		body := " {\n  \"project\": \"passed-through\"\n} "
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		for _, command := range []string{"open", "switch"} {
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", command, "--path", path, "--json")
			if err != nil || stdout != body || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", body, stdout, stderr, err)
			}
		}
	})

	t.Run("should reject selectors and arguments before dialing", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "unused.marasi"))
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"project":"unused"}`)
		for _, args := range [][]string{
			{"project", "open"},
			{"project", "switch"},
			{"project", "open", "extra"},
			{"project", "switch", "extra"},
			{"project", "open", "--path", path, "--name", "named"},
			{"project", "open", "--path", "missing-extension"},
			{"project", "open", "--path", filepath.Join(t.TempDir(), "missing", "gone.marasi")},
			{"project", "open", "--name", "../escape"},
			{"project", "open", "--name", "nested/name"},
			{"project", "switch", "--name", "scratchpad.marasi.marasi"},
		} {
			sent.reset()
			commandArgs := append([]string{"--config-dir", configDir, "--instance", "work"}, args...)
			if _, _, err := runMarasi(binary, commandArgs...); err == nil {
				t.Fatalf("\nwanted:\ninvalid invocation\ngot:\naccepted %v", args)
			}
			got := sent.snapshot()
			if got.Method != "" {
				t.Fatalf("\nwanted:\nno control request for %v\ngot:\n%s %s", args, got.Method, got.Path)
			}
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", "missing-extension")
		if err == nil || stdout != "" || !strings.Contains(stderr, "missing-extension") {
			t.Fatalf("\nwanted:\npath named in the error\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--name", "../escape", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "../escape")
	})

	t.Run("should normalize unavailable instances and control errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "errors.marasi"))
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", path)
		if err == nil || stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\nunreachable instance error with empty stdout\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", path, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "instance work is not running")

		startCannedControlAPI(t, configDir, "owned", http.StatusConflict, `{"error":"project_already_open"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "owned", "project", "open", "--path", path)
		if err == nil || stdout != "" || !strings.Contains(stderr, "opening project: 409 Conflict") {
			t.Fatalf("\nwanted:\nproject ownership conflict on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "owned", "project", "switch", "--path", path, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "opening project: project_already_open")

		startCannedControlAPI(t, configDir, "newer", http.StatusConflict, `{"error":"newer_marasi_required","message":"update Marasi to open it"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "newer", "project", "open", "--path", path)
		if err == nil || stdout != "" || !strings.Contains(stderr, "opening project: newer_marasi_required: update Marasi to open it") {
			t.Fatalf("\nwanted:\nthe refusal's message on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		startCannedControlAPI(t, configDir, "busy", http.StatusConflict, `{"error":"project_busy"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "busy", "project", "open", "--path", path)
		if err == nil || stdout != "" || !strings.Contains(stderr, "opening project: 409 Conflict") {
			t.Fatalf("\nwanted:\nbusy project on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "busy", "project", "open", "--path", path, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "opening project: project_busy")

		startCannedControlAPI(t, configDir, "malformed", http.StatusBadGateway, `{`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "malformed", "project", "open", "--path", path, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "opening project: 502 Bad Gateway")
	})

	t.Run("should normalize cancellation", func(t *testing.T) {
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "cancel.marasi"))
		assertInterruptedCommand(t, binary, "project", "open", "--path", path)
	})

	t.Run("should cross-compile for Windows", func(t *testing.T) {
		output := filepath.Join(t.TempDir(), "marasi.exe")
		command := exec.Command("go", "build", "-o", output, ".")
		command.Env = append(os.Environ(), "GOWORK=off", "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
		if combined, err := command.CombinedOutput(); err != nil {
			t.Fatalf("\nwanted:\nwindows cross-compile\ngot:\n%s\n%v", combined, err)
		}
	})
}

func TestProjectListCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should list regular projects by name without requiring an instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectsDir := filepath.Join(configDir, "projects")
		if err := os.Mkdir(projectsDir, 0700); err != nil {
			t.Fatal(err)
		}
		modified := map[string]time.Time{
			"zeta":  time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			"alpha": time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC),
		}
		for _, name := range []string{"zeta", "alpha"} {
			path := filepath.Join(projectsDir, name+".marasi")
			if err := os.WriteFile(path, []byte(name), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, modified[name], modified[name]); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(projectsDir, "folder.marasi"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projectsDir, "ignored.txt"), nil, 0600); err != nil {
			t.Fatal(err)
		}

		alpha, err := filepath.EvalSymlinks(filepath.Join(projectsDir, "alpha.marasi"))
		if err != nil {
			t.Fatal(err)
		}
		zeta, err := filepath.EvalSymlinks(filepath.Join(projectsDir, "zeta.marasi"))
		if err != nil {
			t.Fatal(err)
		}
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "../ignored", "project", "list")
		want := fmt.Sprintf("NAME   MODIFIED              BYTES  PAIRS  PROJECT\nalpha  2025-06-07T08:09:10Z  5      -      %s\nzeta   2026-01-02T03:04:05Z  4      -      %s\nNAME   MODIFIED              BYTES  PAIRS  PROJECT\n", alpha, zeta)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, and nil error; got stdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "project", "list", "--json")
		wantJSON := fmt.Sprintf("{\"items\":[{\"name\":\"alpha\",\"project\":%q,\"modified_at\":\"2025-06-07T08:09:10Z\",\"project_bytes\":5,\"pairs\":null},{\"name\":\"zeta\",\"project\":%q,\"modified_at\":\"2026-01-02T03:04:05Z\",\"project_bytes\":4,\"pairs\":null}]}\n", alpha, zeta)
		if err != nil || stdout != wantJSON || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, and nil error; got stdout %q, stderr %q, error %v", wantJSON, stdout, stderr, err)
		}
		for _, name := range []string{"alpha", "zeta"} {
			if _, err := os.Stat(filepath.Join(projectsDir, name+".marasi.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("project list created a lock for %s: %v", name, err)
			}
		}
	})

	t.Run("should treat a missing projects directory as an empty list without creating it", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectsDir := filepath.Join(configDir, "projects")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "../ignored", "project", "list")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("wanted empty output and nil error, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		if _, err := os.Stat(projectsDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("project list created %s: %v", projectsDir, err)
		}

		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "project", "list")
		if err != nil || stdout != "{\"items\":[]}\n" || stderr != "" {
			t.Fatalf("wanted empty JSON list and empty stderr, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		if _, err := os.Stat(projectsDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("project list created %s: %v", projectsDir, err)
		}
	})

	t.Run("should list symlink names with canonical paths and their targets' times and retain duplicate targets", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectsDir := filepath.Join(configDir, "projects")
		if err := os.Mkdir(projectsDir, 0700); err != nil {
			t.Fatal(err)
		}
		targetDir := t.TempDir()
		target := filepath.Join(targetDir, "target.marasi")
		if err := os.WriteFile(target, []byte("target"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projectsDir, "inside.marasi"), []byte("inside"), 0600); err != nil {
			t.Fatal(err)
		}
		targetTime := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
		insideTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		if err := os.Chtimes(target, targetTime, targetTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(projectsDir, "inside.marasi"), insideTime, insideTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(projectsDir, "folder.marasi"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(targetDir, "target-directory"), 0700); err != nil {
			t.Fatal(err)
		}
		for name, path := range map[string]string{
			"alias.marasi":          target,
			"alias-copy.marasi":     target,
			"directory-link.marasi": filepath.Join(targetDir, "target-directory"),
		} {
			if err := os.Symlink(path, filepath.Join(projectsDir, name)); err != nil {
				t.Skipf("creating symlink: %v", err)
			}
		}
		canonicalTarget, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		inside, err := filepath.EvalSymlinks(filepath.Join(projectsDir, "inside.marasi"))
		if err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "project", "list")
		want := fmt.Sprintf("NAME        MODIFIED              BYTES  PAIRS  PROJECT\nalias       2025-06-07T08:09:10Z  6      -      %s\nalias-copy  2025-06-07T08:09:10Z  6      -      %s\ninside      2026-01-02T03:04:05Z  6      -      %s\nNAME        MODIFIED              BYTES  PAIRS  PROJECT\n", canonicalTarget, canonicalTarget, inside)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, and nil error; got stdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "project", "list", "--json")
		wantJSON := fmt.Sprintf("{\"items\":[{\"name\":\"alias\",\"project\":%q,\"modified_at\":\"2025-06-07T08:09:10Z\",\"project_bytes\":6,\"pairs\":null},{\"name\":\"alias-copy\",\"project\":%q,\"modified_at\":\"2025-06-07T08:09:10Z\",\"project_bytes\":6,\"pairs\":null},{\"name\":\"inside\",\"project\":%q,\"modified_at\":\"2026-01-02T03:04:05Z\",\"project_bytes\":6,\"pairs\":null}]}\n", canonicalTarget, canonicalTarget, inside)
		if err != nil || stdout != wantJSON || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, and nil error; got stdout %q, stderr %q, error %v", wantJSON, stdout, stderr, err)
		}
	})

	t.Run("should fail without printing rows for broken and invalid-target symlinks", func(t *testing.T) {
		t.Run("broken symlink", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			projectsDir := filepath.Join(configDir, "projects")
			if err := os.Mkdir(projectsDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(projectsDir, "a-valid.marasi"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			broken := filepath.Join(projectsDir, "z-broken.marasi")
			if err := os.Symlink(filepath.Join(t.TempDir(), "missing.marasi"), broken); err != nil {
				t.Skipf("creating symlink: %v", err)
			}
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "project", "list")
			if err == nil || stdout != "" || !strings.Contains(stderr, broken) {
				t.Fatalf("wanted failure naming %s and no rows, got stdout %q, stderr %q, error %v", broken, stdout, stderr, err)
			}
			stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "project", "list")
			assertJSONCommandError(t, stdout, stderr, err, broken)
		})

		t.Run("target without project suffix", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			projectsDir := filepath.Join(configDir, "projects")
			if err := os.Mkdir(projectsDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(projectsDir, "a-valid.marasi"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "outside.txt")
			if err := os.WriteFile(outside, nil, 0600); err != nil {
				t.Fatal(err)
			}
			invalid := filepath.Join(projectsDir, "z-invalid.marasi")
			if err := os.Symlink(outside, invalid); err != nil {
				t.Skipf("creating symlink: %v", err)
			}
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "project", "list")
			if err == nil || stdout != "" || !strings.Contains(stderr, invalid) {
				t.Fatalf("wanted failure naming %s and no rows, got stdout %q, stderr %q, error %v", invalid, stdout, stderr, err)
			}
		})
	})

	t.Run("should count -wal and -shm files and print - for a size that cannot be read", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectsDir := filepath.Join(configDir, "projects")
		if err := os.Mkdir(projectsDir, 0700); err != nil {
			t.Fatal(err)
		}
		modified := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		live := filepath.Join(projectsDir, "live.marasi")
		unknown := filepath.Join(projectsDir, "unknown.marasi")
		for path, size := range map[string]int{live: 4096, live + "-wal": 1000, live + "-shm": 32768, unknown: 10} {
			if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range []string{live, unknown} {
			if err := os.Chtimes(path, modified, modified); err != nil {
				t.Fatal(err)
			}
		}
		// A -wal symlink to itself cannot be stat'ed.
		if err := os.Symlink(unknown+"-wal", unknown+"-wal"); err != nil {
			t.Skipf("creating symlink: %v", err)
		}
		canonicalLive, err := filepath.EvalSymlinks(live)
		if err != nil {
			t.Fatal(err)
		}
		canonicalUnknown, err := filepath.EvalSymlinks(unknown)
		if err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "project", "list")
		want := fmt.Sprintf("NAME     MODIFIED              BYTES  PAIRS  PROJECT\nlive     2026-01-02T03:04:05Z  37864  -      %s\nunknown  2026-01-02T03:04:05Z  -      -      %s\nNAME     MODIFIED              BYTES  PAIRS  PROJECT\n", canonicalLive, canonicalUnknown)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, and nil error; got stdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "project", "list", "--json")
		wantJSON := fmt.Sprintf("{\"items\":[{\"name\":\"live\",\"project\":%q,\"modified_at\":\"2026-01-02T03:04:05Z\",\"project_bytes\":37864,\"pairs\":null},{\"name\":\"unknown\",\"project\":%q,\"modified_at\":\"2026-01-02T03:04:05Z\",\"project_bytes\":null,\"pairs\":null}]}\n", canonicalLive, canonicalUnknown)
		if err != nil || stdout != wantJSON || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, and nil error; got stdout %q, stderr %q, error %v", wantJSON, stdout, stderr, err)
		}
	})

	t.Run("should name an unreadable projects directory", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectsDir := filepath.Join(configDir, "projects")
		if err := os.Mkdir(projectsDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(projectsDir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(projectsDir, 0700) })
		if _, err := os.ReadDir(projectsDir); !os.IsPermission(err) {
			t.Skipf("mode 000 does not prevent reading this directory: %v", err)
		}
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "project", "list")
		if err == nil || stdout != "" || !strings.Contains(stderr, projectsDir) {
			t.Fatalf("wanted failure naming %s and no rows, got stdout %q, stderr %q, error %v", projectsDir, stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "project", "list")
		assertJSONCommandError(t, stdout, stderr, err, projectsDir)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "project", "list", "extra")
		if err == nil || stdout != "" || strings.Contains(stderr, projectsDir) {
			t.Fatalf("wanted argument failure before reading %s, got stdout %q, stderr %q, error %v", projectsDir, stdout, stderr, err)
		}
	})

	t.Run("should keep help human-readable and reject command-local flags", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "project", "list", "extra")
		if err == nil || stdout != "" || !strings.Contains(stderr, "extra") {
			t.Fatalf("wanted a no-arguments error, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "project", "list", "--help")
		if err != nil || stderr != "" || !strings.Contains(stdout, "List named projects") || strings.HasPrefix(stdout, "{") {
			t.Fatalf("wanted human-readable help in JSON mode, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		if _, _, err := runMarasi(binary, "--config-dir", configDir, "project", "list", "-x"); err == nil {
			t.Fatal("project list accepted a command-local short flag")
		}
	})
}

func TestProjectCommandLifecycle(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	t.Cleanup(func() {
		runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop")
		runMarasi(binary, "--config-dir", configDir, "--instance", "other", "service", "stop")
	})

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		fmt.Fprint(w, "proxied "+request.URL.Path)
	}))
	t.Cleanup(origin.Close)

	workListener := startNamedInstance(t, binary, configDir, "work", "--project-name", "one")
	otherListener := startNamedInstance(t, binary, configDir, "other", "--project-name", "two")
	onePath, err := service.ResolveNamedProjectPath(configDir, "one")
	if err != nil {
		t.Fatal(err)
	}
	twoPath, err := service.ResolveNamedProjectPath(configDir, "two")
	if err != nil {
		t.Fatal(err)
	}
	threePath := canonicalProjectPath(t, filepath.Join(t.TempDir(), "three.marasi"))

	if got := getViaProxy(t, workListener, origin.URL+"/before"); got != "proxied /before" {
		t.Fatalf("\nwanted:\nproxied /before\ngot:\n%s", got)
	}

	stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", threePath)
	if err != nil || stdout != "project: "+threePath+"\n" || stderr != "" {
		t.Fatalf("\nwanted:\nopened %s\ngot:\nstdout %q, stderr %q, error %v", threePath, stdout, stderr, err)
	}
	switchStdout, switchStderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "switch", "--path", threePath)
	if err != nil || switchStdout != stdout || switchStderr != "" {
		t.Fatalf("\nwanted:\nswitch no-op matching open\ngot:\nstdout %q, stderr %q, error %v", switchStdout, switchStderr, err)
	}

	statusStdout, statusStderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
	if err != nil || statusStderr != "" || !strings.Contains(statusStdout, "project: "+threePath+"\n") {
		t.Fatalf("\nwanted:\nstatus reporting %s\ngot:\nstdout %q, stderr %q, error %v", threePath, statusStdout, statusStderr, err)
	}

	if got := getViaProxy(t, workListener, origin.URL+"/after"); got != "proxied /after" {
		t.Fatalf("\nwanted:\nproxied /after\ngot:\n%s", got)
	}
	trafficStdout, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "traffic", "list", "--json")
	if err != nil || !strings.Contains(trafficStdout, "/after") || strings.Contains(trafficStdout, "/before") {
		t.Fatalf("\nwanted:\nnew project traffic /after only\ngot:\n%s\n%v", trafficStdout, err)
	}

	summaries := projectTraffic(t, onePath)
	if len(summaries) != 1 || summaries[0].Path != "/before" {
		t.Fatalf("\nwanted:\nold project path /before\ngot:\n%v", summaries)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--path", twoPath)
	if err == nil || stdout != "" || !strings.Contains(stderr, "opening project: 409 Conflict") {
		t.Fatalf("\nwanted:\nproject ownership conflict opening owned project\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "other", "project", "switch", "--path", threePath, "--json")
	assertJSONCommandError(t, stdout, stderr, err, "opening project: project_already_open")
	if got := getViaProxy(t, otherListener, origin.URL+"/other"); got != "proxied /other" {
		t.Fatalf("\nwanted:\nproxied /other\ngot:\n%s", got)
	}

	fourPath, err := service.ResolveNamedProjectPath(configDir, "four")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "open", "--name", "four")
	if err != nil || stdout != "project: "+fourPath+"\n" || stderr != "" {
		t.Fatalf("\nwanted:\nopened %s\ngot:\nstdout %q, stderr %q, error %v", fourPath, stdout, stderr, err)
	}

	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop"); err != nil {
		t.Fatalf("stopping work: %v", err)
	}
	after := projectTraffic(t, threePath)
	if len(after) != 1 || after[0].Path != "/after" {
		t.Fatalf("\nwanted:\nswitched project path /after\ngot:\n%v", after)
	}
	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "start", "--port", "0"); err != nil {
		t.Fatalf("restarting work: %v", err)
	}
	scratchpad, err := service.ResolveNamedProjectPath(configDir, "scratchpad")
	if err != nil {
		t.Fatal(err)
	}
	statusStdout, _, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
	if err != nil || !strings.Contains(statusStdout, "project: "+scratchpad+"\n") || strings.Contains(statusStdout, threePath) {
		t.Fatalf("\nwanted:\nrestarted scratchpad, not %s\ngot:\n%s\n%v", threePath, statusStdout, err)
	}

	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop"); err != nil {
		t.Fatalf("stopping work: %v", err)
	}
	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "other", "service", "stop"); err != nil {
		t.Fatalf("stopping other: %v", err)
	}
}

func canonicalProjectPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := service.ResolveProjectPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func startNamedInstance(t *testing.T, binary, configDir, name, projectFlag, projectValue string) string {
	t.Helper()
	_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", name, "service", "start", projectFlag, projectValue, "--port", "0")
	if err != nil {
		t.Fatalf("starting %s: %v\n%s", name, err, stderr)
	}
	const prefix = "proxy listener started on "
	index := strings.Index(stderr, prefix)
	if index < 0 {
		t.Fatalf("\nwanted:\nproxy listener startup output\ngot:\n%s", stderr)
	}
	return strings.TrimSpace(stderr[index+len(prefix):])
}

func getViaProxy(t *testing.T, proxyAddress, target string) string {
	t.Helper()
	body, err := proxyGet(t, proxyAddress, target)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	return body
}

func projectTraffic(t *testing.T, path string) []*domain.RequestResponseSummary {
	t.Helper()
	dbConn, err := db.New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	repository := db.NewProxyRepo(dbConn)
	t.Cleanup(func() { repository.Close() })
	summaries, err := repository.GetRequestResponseSummary()
	if err != nil {
		t.Fatal(err)
	}
	return summaries
}

func TestProjectManageCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	t.Cleanup(func() {
		runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop")
		runMarasi(binary, "--config-dir", configDir, "--instance", "other", "service", "stop")
	})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		fmt.Fprint(w, "proxied "+request.URL.Path)
	}))
	t.Cleanup(origin.Close)

	workListener := startNamedInstance(t, binary, configDir, "work", "--project-name", "one")
	startNamedInstance(t, binary, configDir, "other", "--project-name", "two")
	marasiWork := func(args ...string) (string, string, error) {
		return runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work", "project"}, args...)...)
	}
	for _, path := range []string{"/a", "/b"} {
		if got := getViaProxy(t, workListener, origin.URL+path); got != "proxied "+path {
			t.Fatalf("\nwanted:\nproxied %s\ngot:\n%s", path, got)
		}
	}

	stdout, stderr, err := marasiWork("rename", "--name", "one", "--new-name", "renamed", "--json")
	assertJSONCommandError(t, stdout, stderr, err, "renaming project: project_is_open")
	stdout, stderr, err = marasiWork("delete", "--name", "two", "--json")
	assertJSONCommandError(t, stdout, stderr, err, "deleting project: project_already_open")
	stdout, stderr, err = marasiWork("delete", "--name", "missing", "--json")
	assertJSONCommandError(t, stdout, stderr, err, "deleting project: project_not_found")
	if _, stderr, err := marasiWork("rename", "--name", "one", "--new-name", "../escape"); err == nil || !strings.Contains(stderr, "invalid project name") {
		t.Fatalf("\nwanted:\nan invalid name refused\ngot:\nstderr %q, error %v", stderr, err)
	}

	if _, _, err := marasiWork("open", "--name", "spare"); err != nil {
		t.Fatalf("opening spare: %v", err)
	}
	copyPath, err := service.ResolveNamedProjectPath(configDir, "copy")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = marasiWork("duplicate", "--name", "one", "--new-name", "copy")
	if want := "name: copy\nproject: " + copyPath + "\n"; err != nil || stdout != want || stderr != "" {
		t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
	}
	stdout, stderr, err = marasiWork("duplicate", "--name", "one", "--new-name", "COPY", "--json")
	assertJSONCommandError(t, stdout, stderr, err, "duplicating project: project_name_taken")

	renamedPath, err := service.ResolveNamedProjectPath(configDir, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = marasiWork("rename", "--name", "copy", "--new-name", "renamed", "--json")
	if want := fmt.Sprintf("{\"name\":\"renamed\",\"project\":%q}\n", renamedPath); err != nil || stdout != want || stderr != "" {
		t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
	}

	stdout, _, err = marasiWork("list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Name  string `json:"name"`
			Pairs *int64 `json:"pairs"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(stdout), &list); err != nil {
		t.Fatal(err)
	}
	pairs := map[string]string{}
	for _, item := range list.Items {
		pairs[item.Name] = "null"
		if item.Pairs != nil {
			pairs[item.Name] = fmt.Sprint(*item.Pairs)
		}
	}
	if want := map[string]string{"one": "2", "renamed": "2", "spare": "0", "two": "0"}; fmt.Sprint(pairs) != fmt.Sprint(want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, pairs)
	}

	stdout, stderr, err = marasiWork("delete", "--name", "renamed")
	if want := "name: renamed\nproject: " + renamedPath + "\n"; err != nil || stdout != want || stderr != "" {
		t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
	}
	if _, err := os.Stat(renamedPath); !os.IsNotExist(err) {
		t.Fatalf("\nwanted:\nrenamed deleted\ngot:\n%v", err)
	}
}

// awaitedOutput collects a command's output so a fake control API can wait
// until the command has printed want.
type awaitedOutput struct {
	bytes.Buffer
	want    string
	printed chan struct{}
}

func newAwaitedOutput(want string) *awaitedOutput {
	return &awaitedOutput{want: want, printed: make(chan struct{})}
}

func (o *awaitedOutput) Write(p []byte) (int, error) {
	before := strings.Contains(o.String(), o.want)
	n, err := o.Buffer.Write(p)
	if !before && strings.Contains(o.String(), o.want) {
		close(o.printed)
	}
	return n, err
}

// wait gives up after 5 seconds, so a command that prints something else ends
// and its test compares the output.
func (o *awaitedOutput) wait() {
	select {
	case <-o.printed:
	case <-time.After(5 * time.Second):
	}
}
