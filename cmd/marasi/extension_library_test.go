package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExtensionLibraryCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	extID := "01937d13-9632-7f84-add5-14ec2c2c7f43"
	entry := `{"package_id":"tfkr/alpha","version":"1.2.0","digest":"abc","auto_include":true}` + "\n"

	t.Run("should list the library with each package's auto-include setting", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "list", http.StatusOK, `{"items":[{"package_id":"tfkr/alpha","version":"1.2.0","manifest":{"name":"Alpha"},"auto_include":true},{"package_id":"tfkr/beta","version":"0.1.0","manifest":{"name":"Beta"},"auto_include":false}]}`)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "list", "extension", "library", "list")
		got := sent.snapshot()
		header := "PACKAGE     NAME   VERSION  AUTO-INCLUDE\n"
		want := header +
			"tfkr/alpha  Alpha  1.2.0    on\n" +
			"tfkr/beta   Beta   0.1.0    off\n" +
			header
		if err != nil || stdout != want || stderr != "" || got.Method != http.MethodGet || got.Path != "/extensions/library" {
			t.Fatalf("\nwanted:\nGET /extensions/library stdout %q\ngot:\n%s %s stdout %q stderr %q err %v", want, got.Method, got.Path, stdout, stderr, err)
		}
	})

	t.Run("should add a file or an installation and confirm on stderr", func(t *testing.T) {
		archive := string(buildTestExtensionZip(t, map[string]string{"manifest.json": `{"id":"tfkr/alpha","name":"Alpha","version":"1.2.0"}`}))
		file := filepath.Join(t.TempDir(), "alpha.marasi-ext")
		if err := os.WriteFile(file, []byte(archive), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			args                      []string
			stdin, contentType, wants string
		}{
			{[]string{"--file", file}, "", "application/zip", archive},
			{nil, archive, "application/zip", archive},
			{[]string{extID}, "", "application/json", `{"installation_id":"` + extID + `"}`},
			// An agent's stdin is often an open pipe, which must not compete
			// with a named installation.
			{[]string{extID}, "ignored", "application/json", `{"installation_id":"` + extID + `"}`},
		} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "add", http.StatusOK, entry)
			args := append([]string{"--config-dir", configDir, "--instance", "add", "extension", "library", "add"}, tc.args...)
			var stdout, stderr string
			var err error
			if tc.stdin != "" {
				stdout, stderr, err = runMarasiWithStdin(binary, tc.stdin, args...)
			} else {
				stdout, stderr, err = runMarasi(binary, args...)
			}
			got := sent.snapshot()
			if err != nil || stdout != "" || stderr != "extension tfkr/alpha 1.2.0 added to the library\n" ||
				got.Method != http.MethodPost || got.Path != "/extensions/library" || got.ContentType != tc.contentType || got.Body != tc.wants {
				t.Fatalf("%v\nwanted:\nPOST /extensions/library %s\ngot:\n%s %s %s body %q stdout %q stderr %q err %v",
					tc.args, tc.contentType, got.Method, got.Path, got.ContentType, got.Body, stdout, stderr, err)
			}
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("\nwanted:\nthe added file left in place\ngot:\n%v", err)
		}
	})

	t.Run("should remove a package and set auto-include", func(t *testing.T) {
		for _, tc := range []struct {
			args                       []string
			method, path, body, stderr string
		}{
			{[]string{"remove", "tfkr/alpha"}, http.MethodDelete, "/extensions/library/tfkr/alpha", "", "extension tfkr/alpha removed from the library\n"},
			{[]string{"auto-include", "tfkr/alpha", "on"}, http.MethodPost, "/extensions/library/tfkr/alpha/auto-include", `{"auto_include":true}`, "extension tfkr/alpha auto-include on\n"},
			{[]string{"auto-include", "tfkr/alpha", "off"}, http.MethodPost, "/extensions/library/tfkr/alpha/auto-include", `{"auto_include":false}`, "extension tfkr/alpha auto-include off\n"},
		} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "change", http.StatusOK, entry)
			stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "change", "extension", "library"}, tc.args...)...)
			got := sent.snapshot()
			if err != nil || stdout != "" || stderr != tc.stderr || got.Method != tc.method || got.Path != tc.path || got.Body != tc.body {
				t.Fatalf("%v\nwanted:\n%s %s %q stderr %q\ngot:\n%s %s %q stdout %q stderr %q err %v",
					tc.args, tc.method, tc.path, tc.body, tc.stderr, got.Method, got.Path, got.Body, stdout, stderr, err)
			}
		}
	})

	t.Run("should pass successful responses through byte for byte in JSON mode", func(t *testing.T) {
		assertJSONPassthrough(t, binary,
			[]string{"extension", "library", "list"},
			[]string{"extension", "library", "add", extID},
			[]string{"extension", "library", "remove", "tfkr/alpha"},
			[]string{"extension", "library", "auto-include", "tfkr/alpha", "on"},
		)
	})

	t.Run("should reject invalid inputs before sending a request", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"extension", "library", "add"}, want: "requires"},
			{args: []string{"extension", "library", "add", "not-a-uuid"}, want: "invalid extension"},
			{args: []string{"extension", "library", "add", extID, "--file", "x"}, want: "not both"},
			{args: []string{"extension", "library", "remove", "../bad"}, want: "package id"},
			{args: []string{"extension", "library", "auto-include", "tfkr/alpha"}, want: "accepts 2 arg"},
			{args: []string{"extension", "library", "auto-include", "tfkr/alpha", "yes"}, want: "requires on or off"},
		})
	})

	t.Run("should show in extension get how the library's copy compares without calling either newer", func(t *testing.T) {
		for _, tc := range []struct{ fields, want string }{
			{`"differs_from_library":true,"library_version":"1.0.0","library_digest":"def"`, "version: 2.0.0\nstatus: enabled\ndigest: abc\ndiffers_from_library: true\nlibrary_version: 1.0.0\nlibrary_digest: def\n"},
			{`"differs_from_library":false,"library_version":"2.0.0","library_digest":"abc"`, "version: 2.0.0\nstatus: enabled\ndigest: abc\ndiffers_from_library: false\nlibrary_version: 2.0.0\nlibrary_digest: abc\n"},
			{`"differs_from_library":false`, "version: 2.0.0\nstatus: enabled\ndigest: abc\n"},
			{`"replaced_permissions":["network","scope:read"]`, "version: 2.0.0\nstatus: enabled\ndigest: abc\nreplaced_permissions: network, scope:read\n"},
			{`"development":true`, "version: 2.0.0\nstatus: enabled\ndigest: abc\ndevelopment: true\n"},
			{`"replaced_permissions":[]`, "version: 2.0.0\nstatus: enabled\ndigest: abc\nreplaced_permissions: none\n"},
		} {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "get", http.StatusOK, `{"version":"2.0.0","status":"enabled","digest":"abc",`+tc.fields+`}`)
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "get", "extension", "get", extID)
			if err != nil || stdout != tc.want || stderr != "" {
				t.Fatalf("\nwanted:\n%q\ngot:\nstdout %q stderr %q err %v", tc.want, stdout, stderr, err)
			}
		}
	})
}

func TestExtensionLibraryCommandLifecycle(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	base := []string{"--config-dir", configDir, "--instance", "work"}
	t.Cleanup(func() { runMarasi(binary, append(base, "service", "stop")...) })
	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := runMarasi(binary, append(append([]string{}, base...), args...)...)
		if err != nil {
			t.Fatalf("%v: stdout %q stderr %q err %v", args, stdout, stderr, err)
		}
		return stdout
	}
	type installation struct {
		ID        string `json:"id"`
		PackageID string `json:"package_id"`
		Status    string `json:"status"`
		Digest    string `json:"digest"`
	}
	installations := func() map[string]installation {
		t.Helper()
		var list struct {
			Items []installation `json:"items"`
		}
		if err := json.Unmarshal([]byte(run("extension", "list", "--json")), &list); err != nil {
			t.Fatal(err)
		}
		byPackage := map[string]installation{}
		for _, item := range list.Items {
			byPackage[item.PackageID] = item
		}
		return byPackage
	}
	writePackage := func(slug string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), slug+".marasi-ext")
		archive := buildTestExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/` + slug + `","name":"` + slug + `","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		if err := os.WriteFile(file, archive, 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}

	run("service", "start", "--project-name", "first", "--port", "0")

	// One extension is approved in this project and added from it; the other
	// goes into the library from a file and has never been approved.
	run("extension", "install", "--file", writePackage("approved"))
	approved := installations()["tfkr/approved"]
	run("extension", "approve", approved.ID)
	run("document", "create", "extension", approved.ID, "--kind", "note", "--name", "client-data", `{"v":1}`)
	run("extension", "library", "add", approved.ID)
	run("extension", "library", "add", "--file", writePackage("unapproved"))
	if got := installations(); len(got) != 1 {
		t.Fatalf("\nwanted:\nadding a file to the library installs nothing\ngot:\n%+v", got)
	}
	run("extension", "library", "auto-include", "tfkr/approved", "on")
	run("extension", "library", "auto-include", "tfkr/unapproved", "on")

	run("project", "open", "--path", filepath.Join(configDir, "projects", "second.marasi"))
	second := installations()
	if got := second["tfkr/approved"]; got.Status != "enabled" || got.Digest != approved.Digest || got.ID == approved.ID {
		t.Fatalf("\nwanted:\ntfkr/approved running under its own installation\ngot:\n%+v", got)
	}
	if got := second["tfkr/unapproved"]; got.Status != "untrusted" {
		t.Fatalf("\nwanted:\ntfkr/unapproved waiting for approval\ngot:\n%+v", got)
	}
	if documents := run("document", "list", "extension", second["tfkr/approved"].ID); strings.TrimSpace(documents) != "" {
		t.Fatalf("\nwanted:\nno documents carried into the new project\ngot:\n%s", documents)
	}

	run("extension", "library", "remove", "tfkr/approved")
	if library := run("extension", "library", "list"); strings.Contains(library, "tfkr/approved") || !strings.Contains(library, "tfkr/unapproved") {
		t.Fatalf("\nwanted:\nonly tfkr/unapproved in the library\ngot:\n%s", library)
	}
	if got := installations()["tfkr/approved"]; got.Status != "enabled" {
		t.Fatalf("\nwanted:\ntfkr/approved still running in the project\ngot:\n%+v", got)
	}
}
