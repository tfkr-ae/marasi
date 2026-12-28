package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const secretTestValue = "sk-live-do-not-print"

// startSecretAPI serves a library holding tfkr/library, an open project with
// tfkr/alpha installed, and the secret routes.
func startSecretAPI(t *testing.T, configDir string) *cannedControlRequest {
	t.Helper()
	return startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/extensions":
			io.WriteString(w, `{"items":[{"id":"`+argumentInstalledID+`","package_id":"tfkr/alpha","state":"installed"}]}`)
		case r.URL.Path == "/extensions/"+argumentInstalledID:
			io.WriteString(w, `{"id":"`+argumentInstalledID+`","package_id":"tfkr/alpha","state":"installed"}`)
		case r.URL.Path == "/extensions/library":
			io.WriteString(w, `{"items":[{"package_id":"tfkr/library"}]}`)
		case r.Method == http.MethodGet:
			io.WriteString(w, `{"items":[{"key":"API_KEY","updated_at":"2026-12-28T10:00:00Z"}]}`)
		default:
			io.WriteString(w, `{"key":"API_KEY","updated_at":"2026-12-28T10:00:00Z"}`)
		}
	})
}

func TestExtensionSecretCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	secrets := "/extensions/library/tfkr/alpha/secrets"
	valueFile := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(valueFile, []byte(secretTestValue+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("should list secret keys by package id or installation uuid", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		want := "KEY      UPDATED AT\nAPI_KEY  2026-12-28T10:00:00Z\nKEY      UPDATED AT\n"
		for _, extension := range []string{"tfkr/alpha", argumentInstalledID} {
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "secret", "list", extension)
			got := sent.snapshot()
			if err != nil || stdout != want || stderr != "" || got.Method != http.MethodGet || got.Path != secrets {
				t.Fatalf("\nwanted:\nGET %s stdout %q\ngot:\n%s %s stdout %q stderr %q err %v", secrets, want, got.Method, got.Path, stdout, stderr, err)
			}
		}
	})

	t.Run("should set a value from a file or stdin without its final line ending and never print it", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		for _, test := range []struct {
			extension, stdin string
			flags            []string
		}{
			{extension: "tfkr/alpha", stdin: secretTestValue + "\n"},
			{extension: argumentInstalledID, stdin: secretTestValue},
			{extension: "tfkr/alpha", flags: []string{"--file", valueFile}},
			{extension: "tfkr/alpha", flags: []string{"--file", valueFile, "--json"}},
		} {
			args := append([]string{"--config-dir", configDir, "--instance", "work", "extension", "secret", "set", test.extension, "API_KEY"}, test.flags...)
			stdout, stderr, err := runMarasiWithStdin(binary, test.stdin, args...)
			got := sent.snapshot()
			if err != nil || got.Method != http.MethodPut || got.Path != secrets+"/API_KEY" || got.Body != `{"value":"`+secretTestValue+`"}` {
				t.Fatalf("\n%v wanted:\nPUT %s/API_KEY with the value\ngot:\n%s %s %s stderr %q err %v", args, secrets, got.Method, got.Path, got.Body, stderr, err)
			}
			if strings.Contains(stdout+stderr, secretTestValue) {
				t.Fatalf("\nwanted:\nno secret value in output\ngot:\nstdout %q stderr %q", stdout, stderr)
			}
		}
	})

	t.Run("should set a secret for a package that is only in the library", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		_, stderr, err := runMarasiWithStdin(binary, secretTestValue, "--config-dir", configDir, "--instance", "work", "extension", "secret", "set", "tfkr/library", "API_KEY")
		if want := "/extensions/library/tfkr/library/secrets/API_KEY"; err != nil || sent.snapshot().Path != want || stderr != "extension tfkr/library secret API_KEY set\n" {
			t.Fatalf("\nwanted:\nPUT %s\ngot:\n%s stderr %q err %v", want, sent.snapshot().Path, stderr, err)
		}
	})

	t.Run("should refuse to set a secret for an unknown package id", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		_, stderr, err := runMarasiWithStdin(binary, secretTestValue, "--config-dir", configDir, "--instance", "work", "extension", "secret", "set", "tfkr/nope", "API_KEY")
		if err == nil || !strings.Contains(stderr, `no installed extension has package id "tfkr/nope"`) || sent.snapshot().Method == http.MethodPut {
			t.Fatalf("\nwanted:\nunknown package id error and no PUT\ngot:\n%s stderr %q err %v", sent.snapshot().Method, stderr, err)
		}
	})

	t.Run("should remove a secret", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "secret", "remove", "tfkr/alpha", "API_KEY")
		got := sent.snapshot()
		if err != nil || got.Method != http.MethodDelete || got.Path != secrets+"/API_KEY" || stderr != "extension tfkr/alpha secret API_KEY removed\n" {
			t.Fatalf("\nwanted:\nDELETE %s/API_KEY\ngot:\n%s %s stderr %q err %v", secrets, got.Method, got.Path, stderr, err)
		}
	})

	t.Run("should refuse a missing, empty or non-text value", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		for _, test := range []struct{ stdin, want string }{
			{"", "requires --file, piped stdin, or a terminal to prompt on"},
			{"\n", "the secret value is empty"},
			{"\xff\xfe", "the secret value is not valid UTF-8 text"},
		} {
			_, stderr, err := runMarasiWithStdin(binary, test.stdin, "--config-dir", configDir, "--instance", "work", "extension", "secret", "set", "tfkr/alpha", "API_KEY")
			if err == nil || !strings.Contains(stderr, test.want) || sent.snapshot().Method == http.MethodPut {
				t.Fatalf("\nwanted:\n%q and no PUT\ngot:\n%s stderr %q err %v", test.want, sent.snapshot().Method, stderr, err)
			}
		}
	})

	t.Run("should reject invalid arguments before a request without repeating a value", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"extension", "secret", "list"}},
			{args: []string{"extension", "secret", "list", "alpha"}, want: `invalid extension "alpha"`},
			{args: []string{"extension", "secret", "set", "tfkr/alpha", "bad key"}, stdin: "x", want: "invalid secret key"},
			{args: []string{"extension", "secret", "remove", "tfkr/alpha", "bad key"}, want: "invalid secret key"},
		})
		configDir := serviceConfigDir(t)
		sent := startSecretAPI(t, configDir)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "secret", "set", "tfkr/alpha", "API_KEY", secretTestValue)
		if err == nil || !strings.Contains(stderr, "never takes the value as an argument") || strings.Contains(stdout+stderr, secretTestValue) || len(sent.requests()) != 0 {
			t.Fatalf("\nwanted:\nrefusal of a value argument, without printing it\ngot:\nstdout %q stderr %q err %v", stdout, stderr, err)
		}
	})
}
