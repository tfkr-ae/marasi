package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestExtensionTrustCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	digest, script := strings.Repeat("a", 64), strings.Repeat("b", 64)

	t.Run("should list approved packages and checkpoint scripts", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"packages":[{"digest":"`+digest+`","package_id":"tfkr/alpha","granted_permissions":["hooks:read","traffic:read"],"approved_at":"2026-12-28T10:00:00Z"},{"digest":"`+digest+`","package_id":"tfkr/b","granted_permissions":[],"approved_at":"2026-12-28T10:00:00Z"}],"checkpoint_scripts":[{"digest":"`+script+`","approved_at":"2026-12-28T11:00:00Z"}]}`)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "trust", "list")
		pad := strings.Repeat(" ", 58)
		header := "DIGEST" + pad + "  KIND               PACKAGE     APPROVED AT           PERMISSIONS\n"
		want := header +
			digest + "  extension          tfkr/alpha  2026-12-28T10:00:00Z  hooks:read, traffic:read\n" +
			digest + "  extension          tfkr/b      2026-12-28T10:00:00Z  -\n" +
			script + "  checkpoint script  -           2026-12-28T11:00:00Z  -\n" + header
		got := sent.snapshot()
		if err != nil || stdout != want || stderr != "" || got.Method != http.MethodGet || got.Path != "/extensions/trust" {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s%s %s stderr %q err %v", want, stdout, got.Method, got.Path, stderr, err)
		}
	})

	t.Run("should revoke a digest", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"digest":"`+digest+`"}`)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "trust", "revoke", digest)
		got := sent.snapshot()
		if err != nil || got.Method != http.MethodDelete || got.Path != "/extensions/trust/"+digest || stderr != "trust in "+digest+" revoked\n" {
			t.Fatalf("\nwanted:\nDELETE /extensions/trust/%s\ngot:\n%s %s stderr %q err %v", digest, got.Method, got.Path, stderr, err)
		}
	})

	t.Run("should pass responses through in JSON mode", func(t *testing.T) {
		assertJSONPassthrough(t, binary,
			[]string{"extension", "trust", "list"},
			[]string{"extension", "trust", "revoke", digest},
			[]string{"extension", "secret", "list", "tfkr/alpha"},
			[]string{"extension", "secret", "remove", "tfkr/alpha", "API_KEY"},
		)
	})

	t.Run("should reject anything but a digest before a request", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"extension", "trust", "revoke"}},
			{args: []string{"extension", "trust", "revoke", "tfkr/alpha"}, want: "from marasi extension trust list"},
		})
	})
}
