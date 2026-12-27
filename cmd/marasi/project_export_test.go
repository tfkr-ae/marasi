package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

func TestProjectExportCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should stream GET /project/export to output path in text and json modes", func(t *testing.T) {
		t.Parallel()
		configDir := serviceConfigDir(t)
		payload := []byte("SQLite format 3\x00fake-export-payload")
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, string(payload))

		outDir := t.TempDir()
		outPath := filepath.Join(outDir, "exported.marasi")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "export", outPath)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v (stderr: %q)", err, stderr)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/project/export" {
			t.Fatalf("\nwanted:\nGET /project/export\ngot:\n%s %s", got.Method, got.Path)
		}
		if stdout != outPath+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", outPath+"\n", stdout, stderr)
		}
		data, err := os.ReadFile(outPath)
		if err != nil || string(data) != string(payload) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q, %v", payload, data, err)
		}

		// JSON mode with a fresh output path.
		jsonOutPath := filepath.Join(outDir, "exported-json.marasi")
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "export", jsonOutPath, "--json")
		if err != nil || stderr != "" {
			t.Fatalf("\nwanted:\nnil error and empty stderr\ngot:\nerror %v, stderr %q", err, stderr)
		}
		wantJSON := fmt.Sprintf("{\"path\":%q}\n", jsonOutPath)
		if stdout != wantJSON {
			t.Fatalf("\nwanted:\n%s\ngot:\n%q", wantJSON, stdout)
		}
	})

	t.Run("should refuse to clobber an existing file unless --force is set", func(t *testing.T) {
		t.Parallel()
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, "new-snapshot-bytes")

		outDir := t.TempDir()
		existing := filepath.Join(outDir, "existing.marasi")
		if err := os.WriteFile(existing, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "export", existing)
		if err == nil || stdout != "" || !strings.Contains(stderr, "already exists") {
			t.Fatalf("\nwanted:\nexisting file refusal\ngot:\nstdout %q, stderr %q, err %v", stdout, stderr, err)
		}
		if got := sent.snapshot(); got.Method != "" {
			t.Fatalf("\nwanted:\nno request sent before failing on existing file\ngot:\n%s %s", got.Method, got.Path)
		}
		if body, err := os.ReadFile(existing); err != nil || string(body) != "keep-me" {
			t.Fatalf("\nwanted:\nkeep-me untouched\ngot:\n%q, %v", body, err)
		}

		// --force explicitly overwrites the existing file.
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "export", "--force", existing)
		if err != nil || stdout != existing+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil\ngot:\nstdout %q, stderr %q, err %v", existing+"\n", stdout, stderr, err)
		}
		if body, err := os.ReadFile(existing); err != nil || string(body) != "new-snapshot-bytes" {
			t.Fatalf("\nwanted:\nnew-snapshot-bytes\ngot:\n%q, %v", body, err)
		}
	})

	t.Run("should fail cleanly on invalid destinations before dialing the instance", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		missingParent := filepath.Join(dir, "no-such-dir", "out.marasi")
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"project", "export"}, want: "accepts 1 arg"},
			{args: []string{"project", "export", "a.marasi", "b.marasi"}, want: "accepts 1 arg"},
			{args: []string{"project", "export", dir}, want: "directory"},
			{args: []string{"project", "export", missingParent}, want: "no-such-dir"},
		})
	})

	t.Run("should leave no output or temp file when the server returns an error", func(t *testing.T) {
		t.Parallel()
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusInternalServerError, `{"error":"internal_server_error"}`)

		outDir := t.TempDir()
		outPath := filepath.Join(outDir, "failed.marasi")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "export", outPath, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "exporting project: internal_server_error")
		entries, readErr := os.ReadDir(outDir)
		if readErr != nil || len(entries) != 0 {
			t.Fatalf("\nwanted:\nempty output directory after error\ngot:\n%v, %v", entries, readErr)
		}
	})

	t.Run("should export live open project locally and over --remote without closing it", func(t *testing.T) {
		t.Parallel()
		configDir := serviceConfigDir(t)
		t.Cleanup(func() {
			runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop")
		})
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "live "+r.URL.Path)
		}))
		t.Cleanup(origin.Close)

		proxyAddr := startNamedInstance(t, binary, configDir, "work", "--project-name", "live")
		if got := getViaProxy(t, proxyAddr, origin.URL+"/before-export"); got != "live /before-export" {
			t.Fatalf("\nwanted:\nlive /before-export\ngot:\n%s", got)
		}

		// Create a project document in the live project.
		_, stderr, err := runMarasiWithStdin(binary, `{"v":1}`, "--config-dir", configDir, "--instance", "work",
			"document", "create", "client", "tester", "--kind", "note", "--name", "live-doc")
		if err != nil {
			t.Fatalf("creating document: %v\n%s", err, stderr)
		}

		// Export locally without closing the open project.
		localExport := filepath.Join(t.TempDir(), "local-export.marasi")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "project", "export", localExport)
		if err != nil || stdout != localExport+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q, err %v", localExport+"\n", stdout, stderr, err)
		}

		// Capture another request after export to prove the open project stayed open.
		if got := getViaProxy(t, proxyAddr, origin.URL+"/after-export"); got != "live /after-export" {
			t.Fatalf("\nwanted:\nlive /after-export\ngot:\n%s", got)
		}

		// Enable control network address and export via --remote.
		controlOut, controlErr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"service", "control", "start", "--address", "127.0.0.1", "--port", "0", "--password", "export-secret", "--json")
		if err != nil {
			t.Fatalf("starting control listener: %v\n%s", err, controlErr)
		}
		var controlStatus struct {
			ControlListener string `json:"control_listener"`
		}
		if err := json.Unmarshal([]byte(controlOut), &controlStatus); err != nil || controlStatus.ControlListener == "" {
			t.Fatalf("decoding control listener %q: %v", controlOut, err)
		}
		remoteExport := filepath.Join(t.TempDir(), "remote-export.marasi")
		stdout, stderr, err = runMarasi(binary, "--remote", "http://"+controlStatus.ControlListener, "--password", "export-secret",
			"project", "export", remoteExport)
		if err != nil || stdout != remoteExport+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q, err %v", remoteExport+"\n", stdout, stderr, err)
		}

		// Local export has 1 pair (/before-export); remote export has 2 pairs (/before-export and /after-export).
		if got := len(projectTraffic(t, localExport)); got != 1 {
			t.Fatalf("\nwanted:\n1 pair in local export\ngot:\n%d", got)
		}
		if got := len(projectTraffic(t, remoteExport)); got != 2 {
			t.Fatalf("\nwanted:\n2 pairs in remote export\ngot:\n%d", got)
		}

		// Verify committed document and persistent project_id survived in both exports.
		inspectExport := func(path string) uuid.UUID {
			t.Helper()
			conn, err := db.New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatalf("opening export %s: %v", path, err)
			}
			repo := db.NewProxyRepo(conn)
			defer repo.Close()
			id, err := repo.GetProjectID()
			if err != nil || id == uuid.Nil || id.Version() != 7 {
				t.Fatalf("\nwanted:\nUUIDv7 project_id in %s\ngot:\n%s (v%d), err=%v", path, id, id.Version(), err)
			}
			page, err := repo.ListDocuments(domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "tester"}, domain.DocumentListQuery{Limit: 10})
			if err != nil || len(page.Items) != 1 || page.Items[0].Name != "live-doc" {
				t.Fatalf("\nwanted:\n1 document live-doc in %s\ngot:\n%+v, err=%v", path, page.Items, err)
			}
			return id
		}
		localID := inspectExport(localExport)
		remoteID := inspectExport(remoteExport)
		if localID != remoteID {
			t.Fatalf("\nwanted:\nmatching project_id across exports\ngot:\nlocal %s != remote %s", localID, remoteID)
		}
	})
}
