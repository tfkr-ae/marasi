package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildTestExtensionZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("creating zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("writing zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip archive: %v", err)
	}
	return buf.Bytes()
}

func TestExtensionCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	extID := "01937d13-9632-7f84-add5-14ec2c2c7f43"
	otherID := "01937d13-9632-75b1-9e73-c5129b06fa8c"

	t.Run("should reject removed legacy subcommands before sending a request", func(t *testing.T) {
		for _, legacy := range [][]string{
			{"extension", "ui", extID},
			{"extension", "add", "recon"},
		} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "legacy", http.StatusOK, `{}`)
			stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "legacy"}, legacy...)...)
			got := sent.snapshot()
			if err == nil || stdout != "" || stderr == "" || got.Method != "" || got.Path != "" {
				t.Fatalf("\nwanted:\nunknown command error before request for %v\ngot:\n%s %s stdout %q stderr %q err %v", legacy, got.Method, got.Path, stdout, stderr, err)
			}
		}
	})

	t.Run("should list extensions from /extensions in an id package name version status development table", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"items":[{"id":"` + extID + `","package_id":"tfkr/alpha","name":"Alpha","version":"1.2.0","status":"enabled","enabled":true,"development":true},{"id":"` + otherID + `","package_id":"tfkr/beta","name":"Beta","version":"0.1.0","status":"untrusted","enabled":false}]}` + "\n"
		sent := startCannedControlAPI(t, configDir, "list", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "list", "extension", "list")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/extensions" || got.Body != "" {
			t.Fatalf("\nwanted:\nGET /extensions empty body\ngot:\n%s %s body %q", got.Method, got.Path, got.Body)
		}
		header := "ID                                    PACKAGE     NAME   VERSION  STATUS     DEVELOPMENT\n"
		wantStdout := header +
			extID + "  tfkr/alpha  Alpha  1.2.0    enabled    true\n" +
			otherID + "  tfkr/beta   Beta   0.1.0    untrusted  false\n" +
			header
		if stdout != wantStdout || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", wantStdout, stdout, stderr)
		}
	})

	t.Run("should leave an empty list silent", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "empty", http.StatusOK, `{"items":[]}`+"\n")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "empty", "extension", "list")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("\nwanted:\nempty streams, nil error\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should print extension details for human get from /extensions/{id}", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"id":"` + extID + `","package_id":"tfkr/alpha","name":"Alpha","version":"1.2.0","author":"TFKR","description":"Test extension","state":"installed","status":"enabled","enabled":true,"digest":"sha256:abc","permissions":["hooks:read"],"granted_permissions":["hooks:read"],"index":{"hooks":["request"],"routes":{"echo":{"readonly":true},"ping":{}}}}` + "\n"
		sent := startCannedControlAPI(t, configDir, "get", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "get", "extension", "get", extID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/extensions/"+extID || got.Body != "" {
			t.Fatalf("\nwanted:\nGET /extensions/%s empty body\ngot:\n%s %s body %q", extID, got.Method, got.Path, got.Body)
		}
		wantStdout := "id: " + extID + "\n" +
			"package_id: tfkr/alpha\n" +
			"name: Alpha\n" +
			"version: 1.2.0\n" +
			"author: TFKR\n" +
			"description: Test extension\n" +
			"status: enabled\n" +
			"digest: sha256:abc\n" +
			"permissions: hooks:read\n" +
			"granted_permissions: hooks:read\n" +
			"hooks: request\n" +
			"routes: echo, ping\n"
		if stdout != wantStdout || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", wantStdout, stdout, stderr)
		}
	})

	t.Run("should install a package archive from --file and name its id on stderr", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		archive := buildTestExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/alpha","name":"Alpha","version":"1.0.0"}`,
		})
		pkgFile := filepath.Join(t.TempDir(), "alpha.marasi-ext")
		if err := os.WriteFile(pkgFile, archive, 0o600); err != nil {
			t.Fatalf("writing archive file: %v", err)
		}
		response := `{"id":"` + extID + `","package_id":"tfkr/alpha","name":"Alpha","status":"untrusted"}` + "\n"
		sent := startCannedControlAPI(t, configDir, "install-file", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "install-file", "extension", "install", "--file", pkgFile)
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "extension tfkr/alpha installed as "+extID+" (untrusted)\n" ||
			got.Method != http.MethodPost || got.Path != "/extensions" || got.ContentType != "application/zip" || got.Body != string(archive) {
			t.Fatalf("\nwanted:\nPOST /extensions application/zip archive, stderr confirmation\ngot:\n%s %s ct=%q body_len=%d stdout=%q stderr=%q err=%v",
				got.Method, got.Path, got.ContentType, len(got.Body), stdout, stderr, err)
		}
	})

	t.Run("should install a package archive from piped stdin", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		archive := buildTestExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/alpha","name":"Alpha","version":"1.0.0"}`,
		})
		response := `{"id":"` + extID + `","package_id":"tfkr/alpha","name":"Alpha","status":"untrusted"}` + "\n"
		sent := startCannedControlAPI(t, configDir, "install-stdin", http.StatusOK, response)

		var stdout, stderr bytes.Buffer
		command := exec.Command(binary, "--config-dir", configDir, "--instance", "install-stdin", "extension", "install")
		command.Stdin = bytes.NewReader(archive)
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		got := sent.snapshot()
		if err != nil || stdout.String() != "" || stderr.String() != "extension tfkr/alpha installed as "+extID+" (untrusted)\n" ||
			got.Method != http.MethodPost || got.Path != "/extensions" || got.ContentType != "application/zip" || got.Body != string(archive) {
			t.Fatalf("\nwanted:\nPOST /extensions application/zip archive from stdin\ngot:\n%s %s ct=%q body_len=%d stdout=%q stderr=%q err=%v",
				got.Method, got.Path, got.ContentType, len(got.Body), stdout.String(), stderr.String(), err)
		}
	})

	t.Run("should install a package from the local library with --package-id", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"id":"` + extID + `","package_id":"tfkr/alpha","name":"Alpha","status":"untrusted"}` + "\n"
		sent := startCannedControlAPI(t, configDir, "install-pkg", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "install-pkg", "extension", "install", "--package-id", "tfkr/alpha", "--reattach-from", otherID)
		got := sent.snapshot()
		wantBody := `{"package_id":"tfkr/alpha","reattach_from":"` + otherID + `"}`
		if err != nil || stdout != "" || stderr != "extension tfkr/alpha installed as "+extID+" (untrusted)\n" ||
			got.Method != http.MethodPost || got.Path != "/extensions" || got.ContentType != "application/json" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nPOST /extensions application/json %q\ngot:\n%s %s ct=%q body=%q stdout=%q stderr=%q err=%v",
				wantBody, got.Method, got.Path, got.ContentType, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should show what an extension can do, then approve the digest it showed", func(t *testing.T) {
		const digest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
		for _, tc := range []struct {
			name, version, permissions, wantReview string
		}{
			{
				name: "sends-data", version: "1.2.0", permissions: `["hooks:read","network"]`,
				wantReview: "tfkr/alpha 1.2.0\n" +
					"digest: " + digest + "\n" +
					"permissions:\n" +
					"  hooks:read: Observe in-scope traffic in hooks and attach extension-scoped metadata and highlights.\n" +
					"  network: Send outbound network requests and trigger live launches (excluding the control listener).\n" +
					"warning: can send project data outside Marasi\n",
			},
			{
				name: "stays-local", version: "1.2.0", permissions: `["scope:read"]`,
				wantReview: "tfkr/alpha 1.2.0\n" +
					"digest: " + digest + "\n" +
					"permissions:\n" +
					"  scope:read: Inspect scope rules, default policy, and check whether URLs are in scope.\n",
			},
			{
				name: "no-permissions", version: `1\u001b[2J`, permissions: `[]`,
				wantReview: "tfkr/alpha 1\ufffd[2J\n" +
					"digest: " + digest + "\n" +
					"permissions: none\n",
			},
		} {
			t.Run("should show "+tc.name, func(t *testing.T) {
				configDir := serviceConfigDir(t)
				sent := startCannedControlAPI(t, configDir, "approve", http.StatusOK,
					`{"id":"`+extID+`","package_id":"tfkr/alpha","version":"`+tc.version+`","status":"enabled","digest":"`+digest+`","permissions":`+tc.permissions+`}`)

				stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "approve", "--project-token", "p", "extension", "approve", extID)
				if want := tc.wantReview + "extension " + extID + " approved\n"; err != nil || stdout != "" || stderr != want {
					t.Fatalf("\nwanted:\nempty stdout, stderr %q\ngot:\nstdout %q stderr %q err %v", want, stdout, stderr, err)
				}
				assertApprovedDigest(t, sent.requests(), extID, digest)
			})
		}
	})

	t.Run("should write only the approved installation in JSON mode", func(t *testing.T) {
		const digest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
		configDir := serviceConfigDir(t)
		body := " {\n  \"digest\": \"" + digest + "\"\n} "
		sent := startCannedControlAPI(t, configDir, "approve", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "approve", "--project-token", "p", "extension", "approve", extID, "--json")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q stderr %q err %v", body, stdout, stderr, err)
		}
		assertApprovedDigest(t, sent.requests(), extID, digest)
	})

	t.Run("should send no approval for an installation without a readable package", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "approve", http.StatusOK, `{"id":"`+extID+`","status":"error","error_code":"invalid_extension_manifest"}`)

		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "approve", "--project-token", "p", "extension", "approve", extID)
		if err == nil || !strings.Contains(stderr, "approving extension: no package to approve (invalid_extension_manifest)") {
			t.Fatalf("\nwanted:\nno package to approve\ngot:\nstderr %q err %v", stderr, err)
		}
		if got := sent.requests(); len(got) != 1 || got[0].Method != http.MethodGet {
			t.Fatalf("\nwanted:\nonly the read\ngot:\n%+v", got)
		}
	})

	t.Run("should remove an extension via DELETE /extensions/{id} and support --delete-data", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"id":"` + extID + `","name":"Alpha","state":"removed","status":"removed"}` + "\n"
		sent := startCannedControlAPI(t, configDir, "remove", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "remove", "extension", "remove", extID)
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "extension "+extID+" removed\n" ||
			got.Method != http.MethodDelete || got.Path != "/extensions/"+extID || got.RawQuery != "" || got.Body != "" {
			t.Fatalf("\nwanted:\nDELETE /extensions/%s empty query\ngot:\n%s %s?%s body %q stdout %q stderr %q err %v",
				extID, got.Method, got.Path, got.RawQuery, got.Body, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "remove", "extension", "remove", extID, "--delete-data")
		got = sent.snapshot()
		if err != nil || stdout != "" || stderr != "extension "+extID+" removed\n" ||
			got.Method != http.MethodDelete || got.Path != "/extensions/"+extID || got.RawQuery != "delete_data=true" || got.Body != "" {
			t.Fatalf("\nwanted:\nDELETE /extensions/%s?delete_data=true\ngot:\n%s %s?%s body %q stdout %q stderr %q err %v",
				extID, got.Method, got.Path, got.RawQuery, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should print logs from GET /extensions/{id}/logs with level and source", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"items":[{"time":"2026-09-19T10:00:00Z","level":"info","source":"print","text":"first"},{"time":"2026-09-19T10:00:01Z","level":"error","source":"hook","text":"boom"}]}` + "\n"
		sent := startCannedControlAPI(t, configDir, "logs", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "logs", "extension", "logs", extID)
		got := sent.snapshot()
		wantStdout := "2026-09-19T10:00:00Z info [print] first\n2026-09-19T10:00:01Z error [hook] boom\n"
		if err != nil || stdout != wantStdout || stderr != "" ||
			got.Method != http.MethodGet || got.Path != "/extensions/"+extID+"/logs" || got.Body != "" {
			t.Fatalf("\nwanted:\nGET /extensions/%s/logs stdout %q\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				extID, wantStdout, got.Method, got.Path, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should call an exported route via POST /extensions/{id}/fn/{name} and write JSON result to stdout", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"ok":true}` + "\n"
		sent := startCannedControlAPI(t, configDir, "call", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "call", "extension", "call", extID, "ping")
		got := sent.snapshot()
		if err != nil || stdout != response || stderr != "" ||
			got.Method != http.MethodPost || got.Path != "/extensions/"+extID+"/fn/ping" || got.Body != "{}" {
			t.Fatalf("\nwanted:\nPOST /extensions/%s/fn/ping body {}, stdout %q\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				extID, response, got.Method, got.Path, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should send --input, --file, or piped stdin JSON to POST /extensions/{id}/fn/{name}", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"echo":"hello"}` + "\n"
		sent := startCannedControlAPI(t, configDir, "call-input", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "call-input", "extension", "call", extID, "echo", "--input", `{"msg":"hello"}`)
		got := sent.snapshot()
		if err != nil || stdout != response || stderr != "" ||
			got.Method != http.MethodPost || got.Path != "/extensions/"+extID+"/fn/echo" || got.Body != `{"msg":"hello"}` {
			t.Fatalf("\nwanted:\nPOST /extensions/%s/fn/echo with --input body\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				extID, got.Method, got.Path, got.Body, stdout, stderr, err)
		}

		inputFile := filepath.Join(t.TempDir(), "input.json")
		if err := os.WriteFile(inputFile, []byte(`{"msg":"file"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "call-input", "extension", "call", extID, "echo", "--file", inputFile)
		got = sent.snapshot()
		if err != nil || stdout != response || stderr != "" || got.Body != `{"msg":"file"}` {
			t.Fatalf("\nwanted:\nPOST with --file body\ngot:\nbody %q stdout %q stderr %q err %v", got.Body, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasiWithStdin(binary, `{"msg":"stdin"}`, "--config-dir", configDir, "--instance", "call-input", "extension", "call", extID, "echo")
		got = sent.snapshot()
		if err != nil || stdout != response || stderr != "" || got.Body != `{"msg":"stdin"}` {
			t.Fatalf("\nwanted:\nPOST with stdin body\ngot:\nbody %q stdout %q stderr %q err %v", got.Body, stdout, stderr, err)
		}
	})

	t.Run("should enable and disable an extension via POST /extensions/{id}/enable", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"id":"` + extID + `","name":"Alpha","status":"enabled","enabled":true}` + "\n"
		sent := startCannedControlAPI(t, configDir, "enable", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "enable", "extension", "enable", extID)
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "extension "+extID+" enabled\n" ||
			got.Method != http.MethodPost || got.Path != "/extensions/"+extID+"/enable" || got.Body != `{"enabled":true}` {
			t.Fatalf("\nwanted:\nPOST /extensions/%s/enable enabled:true\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				extID, got.Method, got.Path, got.Body, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "enable", "extension", "disable", extID)
		got = sent.snapshot()
		if err != nil || stdout != "" || stderr != "extension "+extID+" disabled\n" ||
			got.Method != http.MethodPost || got.Path != "/extensions/"+extID+"/enable" || got.Body != `{"enabled":false}` {
			t.Fatalf("\nwanted:\nPOST /extensions/%s/enable enabled:false\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				extID, got.Method, got.Path, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should reject invalid inputs and wrong arguments before sending a request", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			[]string{"extension", "list", "extra"},
			[]string{"extension", "get"},
			[]string{"extension", "install"},
			[]string{"extension", "install", "--package-id", "bad id"},
			[]string{"extension", "install", "--package-id", "tfkr/alpha", "--reattach-from", "not-a-uuid"},
			[]string{"extension", "approve"},
			[]string{"extension", "logs"},
			[]string{"extension", "call", extID},
			[]string{"extension", "call", extID, "../bad"},
			[]string{"extension", "call", extID, "echo", "--input", "{"},
			[]string{"extension", "enable"},
			[]string{"extension", "disable", extID, "extra"},
			[]string{"extension", "remove"},
		))
	})

	t.Run("should document packaged extension behavior in help without legacy subcommands", func(t *testing.T) {
		stdout, _, err := runMarasi(binary, "extension", "--help")
		if err != nil {
			t.Fatalf("extension --help: %v", err)
		}
		for _, want := range []string{"install", "approve", "call", "list", "get", "logs", "enable", "disable", "remove", "push", "update", "settings", "api"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\nextension --help to mention %q\ngot:\n%s", want, stdout)
			}
		}
		for _, unwanted := range []string{"\n  add ", "\n  ui "} {
			if strings.Contains(stdout, unwanted) {
				t.Errorf("\nwanted:\nextension --help not to list removed command %q\ngot:\n%s", unwanted, stdout)
			}
		}
	})

	t.Run("should pass successful responses through byte for byte in JSON mode", func(t *testing.T) {
		pkgFile := filepath.Join(t.TempDir(), "alpha.marasi-ext")
		if err := os.WriteFile(pkgFile, buildTestExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/alpha","name":"Alpha","version":"1.0.0"}`,
		}), 0o600); err != nil {
			t.Fatal(err)
		}
		assertJSONPassthrough(t, binary,
			[]string{"extension", "list"},
			[]string{"extension", "get", extID},
			[]string{"extension", "install", "--file", pkgFile},
			[]string{"extension", "install", "--package-id", "tfkr/alpha"},
			[]string{"extension", "logs", extID},
			[]string{"extension", "call", extID, "ping"},
			[]string{"extension", "enable", extID},
			[]string{"extension", "disable", extID},
			[]string{"extension", "remove", extID},
		)
	})

	t.Run("should report missing instances and json API errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "missing", "extension", "list")
		if err == nil || stdout != "" || !strings.Contains(stderr, "instance missing is not running") {
			t.Fatalf("\nwanted:\nmissing instance on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "missing", "extension", "list", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "instance missing is not running")

		startCannedControlAPI(t, configDir, "api", http.StatusNotFound, `{"error":"not_found"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "api", "extension", "get", extID, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "getting extension: not_found")

		startCannedControlAPI(t, configDir, "call-api", http.StatusNotFound, `{"error":"function_not_found"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "call-api", "extension", "call", extID, "poke", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "calling extension: function_not_found")
	})
}

// assertApprovedDigest requires a read of installation id, then its approval by
// digest.
func assertApprovedDigest(t *testing.T, got []controlRequest, id, digest string) {
	t.Helper()
	if len(got) != 2 || got[0].Method != http.MethodGet || got[0].Path != "/extensions/"+id ||
		got[1].Method != http.MethodPost || got[1].Path != "/extensions/"+id+"/approve" || got[1].Body != `{"digest":"`+digest+`"}` {
		t.Fatalf("\nwanted:\nGET /extensions/%s, then its approve with digest %s\ngot:\n%+v", id, digest, got)
	}
}

func TestExtensionCommandLifecycle(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })

	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "start", "--project-name", "extension-cli", "--port", "0"); err != nil {
		t.Fatalf("starting service: %v", err)
	}

	archive := buildTestExtensionZip(t, map[string]string{
		"manifest.json": `{"id":"tfkr/cli-test","name":"CLI Test","version":"1.0.0","author":"TFKR","description":"End-to-end CLI test package","permissions":["hooks:read"]}`,
		"index.json":    `{"hooks":["request"],"routes":{"echo":{"readonly":false}}}`,
		"hooks.lua":     `return { request = function(req) end }`,
		"routes.lua": `return {
  echo = function(input)
    print("called:" .. input.msg)
    return { echo = input.msg }
  end,
}`,
	})
	pkgFile := filepath.Join(t.TempDir(), "cli-test.marasi-ext")
	if err := os.WriteFile(pkgFile, archive, 0o600); err != nil {
		t.Fatalf("writing archive: %v", err)
	}

	stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "install", "--file", pkgFile, "--json")
	if err != nil || stderr != "" {
		t.Fatalf("\nwanted:\nsuccessful extension install with empty stderr\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}
	var installed struct {
		ID        string `json:"id"`
		PackageID string `json:"package_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal([]byte(stdout), &installed); err != nil {
		t.Fatalf("decoding install response: %v", err)
	}
	if installed.ID == "" || installed.PackageID != "tfkr/cli-test" || installed.Status != "untrusted" {
		t.Fatalf("\nwanted:\nuntrusted tfkr/cli-test installation\ngot:\n%#v", installed)
	}
	extID := installed.ID

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "list")
	if err != nil || stderr != "" || !strings.Contains(stdout, extID) || !strings.Contains(stdout, "tfkr/cli-test") || !strings.Contains(stdout, "untrusted") {
		t.Fatalf("\nwanted:\nextension list containing %s, tfkr/cli-test, untrusted\ngot:\nstdout=%q stderr=%q err=%v", extID, stdout, stderr, err)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "call", extID, "echo", "--input", `{"msg":"nope"}`, "--json")
	assertJSONCommandError(t, stdout, stderr, err, "calling extension: extension_untrusted")

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "approve", extID)
	if err != nil || stdout != "" || !strings.HasPrefix(stderr, "tfkr/cli-test 1.0.0\n") || !strings.Contains(stderr, "  hooks:read: ") || !strings.HasSuffix(stderr, "extension "+extID+" approved\n") {
		t.Fatalf("\nwanted:\nempty stdout, the review then the approval on stderr\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "get", extID)
	if err != nil || stderr != "" || !strings.Contains(stdout, "status: enabled\n") || !strings.Contains(stdout, "routes: echo\n") {
		t.Fatalf("\nwanted:\nstatus: enabled and routes: echo\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "call", extID, "echo", "--input", `{"msg":"from-cli"}`)
	if err != nil || stderr != "" || strings.TrimSpace(stdout) != `{"echo":"from-cli"}` {
		t.Fatalf("\nwanted:\n{\"echo\":\"from-cli\"}\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "logs", extID)
	if err != nil || stderr != "" || !strings.Contains(stdout, "info [print] called:from-cli") {
		t.Fatalf("\nwanted:\nlog line containing info [print] called:from-cli\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "call", extID, "missing", "--json")
	assertJSONCommandError(t, stdout, stderr, err, "calling extension: function_not_found")

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "disable", extID)
	if err != nil || stdout != "" || stderr != "extension "+extID+" disabled\n" {
		t.Fatalf("\nwanted:\nempty stdout, stderr %q, nil err\ngot:\nstdout=%q stderr=%q err=%v", "extension "+extID+" disabled\n", stdout, stderr, err)
	}
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "call", extID, "echo", "--input", `{"msg":"off"}`, "--json")
	assertJSONCommandError(t, stdout, stderr, err, "calling extension: extension_disabled")

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "enable", extID, "--json")
	if err != nil || stderr != "" {
		t.Fatalf("\nwanted:\nsuccessful enable with empty stderr\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "call", extID, "echo", "--input", `{"msg":"back"}`)
	if err != nil || stderr != "" || strings.TrimSpace(stdout) != `{"echo":"back"}` {
		t.Fatalf("\nwanted:\n{\"echo\":\"back\"}\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "remove", extID, "--delete-data")
	if err != nil || stdout != "" || stderr != "extension "+extID+" removed\n" {
		t.Fatalf("\nwanted:\nempty stdout, stderr %q, nil err\ngot:\nstdout=%q stderr=%q err=%v", "extension "+extID+" removed\n", stdout, stderr, err)
	}
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "get", extID, "--json")
	assertJSONCommandError(t, stdout, stderr, err, "getting extension: not_found")
}
