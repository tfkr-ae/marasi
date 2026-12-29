package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExtensionTrustAndSecretLifecycle(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	base := []string{"--config-dir", configDir, "--instance", "work"}
	t.Cleanup(func() { runMarasi(binary, append(base, "service", "stop")...) })
	run := func(stdin string, args ...string) string {
		t.Helper()
		stdout, stderr, err := runMarasiWithStdin(binary, stdin, append(base[:len(base):len(base)], args...)...)
		if err != nil {
			t.Fatalf("\n%v wanted:\nnil error\ngot:\n%v stdout %q stderr %q", args, err, stdout, stderr)
		}
		return stdout
	}
	run("", "service", "start", "--project-name", "extension-trust", "--port", "0")

	pkgFile := filepath.Join(t.TempDir(), "trust-test.marasi-rig")
	if err := os.WriteFile(pkgFile, buildTestExtensionZip(t, map[string]string{
		"manifest.json": `{"id":"tfkr/trust-test","name":"Trust Test","version":"1.0.0","author":"TFKR","description":"Trust test package","permissions":["hooks:read"]}`,
		"index.json":    `{"routes":{"ping":{"readonly":false}}}`,
		"routes.lua":    `return { ping = function(input) return { ok = true } end }`,
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	run("", "rig", "install", "--file", pkgFile)
	run("", "rig", "approve", "tfkr/trust-test")
	if got := strings.TrimSpace(run("", "rig", "call", "tfkr/trust-test", "ping")); got != `{"ok":true}` {
		t.Fatalf("\nwanted:\n{\"ok\":true}\ngot:\n%s", got)
	}

	var trust struct {
		Packages []struct {
			Digest    string `json:"digest"`
			PackageID string `json:"package_id"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(run("", "rig", "trust", "list", "--json")), &trust); err != nil {
		t.Fatal(err)
	}
	if len(trust.Packages) != 1 || trust.Packages[0].PackageID != "tfkr/trust-test" {
		t.Fatalf("\nwanted:\none approval of tfkr/trust-test\ngot:\n%+v", trust.Packages)
	}
	run("", "rig", "trust", "revoke", trust.Packages[0].Digest)
	stdout, stderr, err := runMarasi(binary, append(base[:len(base):len(base)], "rig", "call", "tfkr/trust-test", "ping", "--json")...)
	assertJSONCommandError(t, stdout, stderr, err, "calling rig: rig_untrusted")
	if got := run("", "rig", "get", "tfkr/trust-test"); !strings.Contains(got, "status: untrusted\n") {
		t.Fatalf("\nwanted:\nstatus: untrusted\ngot:\n%s", got)
	}

	run(secretTestValue+"\n", "rig", "secret", "set", "tfkr/trust-test", "API_KEY")
	if got := run("", "rig", "secret", "list", "tfkr/trust-test"); !strings.Contains(got, "API_KEY") || strings.Contains(got, secretTestValue) {
		t.Fatalf("\nwanted:\nAPI_KEY without its value\ngot:\n%s", got)
	}
	// The secret belongs to the package, so its ID still works once uninstalled.
	run("", "rig", "remove", "tfkr/trust-test")
	run("", "rig", "secret", "remove", "tfkr/trust-test", "API_KEY")
	if got := run("", "rig", "secret", "list", "tfkr/trust-test"); got != "" {
		t.Fatalf("\nwanted:\nno secrets\ngot:\n%s", got)
	}
}
