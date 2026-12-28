package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	argumentInstalledID = "01937d13-9632-7f84-add5-14ec2c2c7f43"
	argumentRemovedID   = "01937d13-9632-75b1-9e73-c5129b06fa8c"
	argumentDocumentID  = "01937d13-9632-7a11-8a11-c5129b06fa8c"
)

// startExtensionListAPI answers GET /extensions with items and every other
// request with an object that has only the package digest approving needs.
func startExtensionListAPI(t *testing.T, configDir, items string) *cannedControlRequest {
	t.Helper()
	return startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/extensions" {
			io.WriteString(w, `{"items":[`+items+`]}`)
			return
		}
		io.WriteString(w, `{"digest":"sha256:`+strings.Repeat("a", 64)+`"}`)
	})
}

func TestExtensionArgument(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	installed := `{"id":"` + argumentInstalledID + `","package_id":"tfkr/alpha","state":"installed"}`
	removed := `{"id":"` + argumentRemovedID + `","package_id":"tfkr/alpha","state":"removed"}`
	removedOnly := `{"id":"` + argumentRemovedID + `","package_id":"tfkr/gone","state":"removed"}`

	t.Run("should take a package id wherever an installation uuid is taken", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startExtensionListAPI(t, configDir, removed+","+installed)
		documents := "/documents/extension/" + argumentInstalledID
		for _, test := range []struct {
			args []string
			want string
		}{
			{[]string{"extension", "get", "tfkr/alpha"}, "GET /extensions/" + argumentInstalledID},
			{[]string{"extension", "approve", "tfkr/alpha", "--project-token", "p"}, "POST /extensions/" + argumentInstalledID + "/approve"},
			{[]string{"extension", "enable", "tfkr/alpha"}, "POST /extensions/" + argumentInstalledID + "/enable"},
			{[]string{"extension", "disable", "tfkr/alpha"}, "POST /extensions/" + argumentInstalledID + "/enable"},
			{[]string{"extension", "logs", "tfkr/alpha"}, "GET /extensions/" + argumentInstalledID + "/logs"},
			{[]string{"extension", "call", "tfkr/alpha", "ping"}, "POST /extensions/" + argumentInstalledID + "/fn/ping"},
			{[]string{"extension", "remove", "tfkr/alpha"}, "DELETE /extensions/" + argumentInstalledID},
			{[]string{"document", "list", "extension", "tfkr/alpha"}, "GET " + documents},
			{[]string{"document", "get", "extension", "tfkr/alpha", argumentDocumentID}, "GET " + documents + "/" + argumentDocumentID},
			{[]string{"document", "attachment", "list", "extension", "tfkr/alpha", argumentDocumentID}, "GET " + documents + "/" + argumentDocumentID + "/attachments"},
		} {
			_, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work", "--json"}, test.args...)...)
			got := sent.snapshot()
			if err != nil || got.Method+" "+got.Path != test.want {
				t.Fatalf("\n%v wanted:\n%s\ngot:\n%s %s stderr %q err %v", test.args, test.want, got.Method, got.Path, stderr, err)
			}
		}
	})

	t.Run("should add an installed extension to the library by package id", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startExtensionListAPI(t, configDir, installed)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "library", "add", "tfkr/alpha")
		got := sent.snapshot()
		if want := `{"installation_id":"` + argumentInstalledID + `"}`; err != nil || got.Path != "/extensions/library" || got.Body != want {
			t.Fatalf("\nwanted:\nPOST /extensions/library %s\ngot:\n%s %s %s stderr %q err %v", want, got.Method, got.Path, got.Body, stderr, err)
		}
	})

	t.Run("should name the extension as it was given in a confirmation", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startExtensionListAPI(t, configDir, installed)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "extension", "disable", "tfkr/alpha")
		if want := "extension tfkr/alpha disabled\n"; err != nil || stderr != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q err %v", want, stderr, err)
		}
	})

	t.Run("should refuse a package id that names no single installed extension", func(t *testing.T) {
		twin := strings.Replace(installed, argumentInstalledID, argumentDocumentID, 1)
		for _, test := range []struct{ name, items, arg, want string }{
			{"unknown", installed, "tfkr/nope", `no installed extension has package id "tfkr/nope"`},
			{"removed", removedOnly, "tfkr/gone", `extension "tfkr/gone" is not installed; name its removed copy by installation UUID`},
			{"shared", installed + "," + twin, "tfkr/alpha", `more than one installed extension has package id "tfkr/alpha"`},
		} {
			configDir := serviceConfigDir(t)
			sent := startExtensionListAPI(t, configDir, test.items)
			for _, args := range [][]string{{"extension", "remove", test.arg}, {"document", "list", "extension", test.arg}} {
				sent.reset()
				_, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, args...)...)
				if err == nil || !strings.Contains(stderr, test.want) || len(sent.requests()) != 1 {
					t.Fatalf("\n%s %v wanted:\n%q after one request\ngot:\n%q requests %v err %v", test.name, args, test.want, stderr, sent.requests(), err)
				}
			}
		}
	})

	t.Run("should reject a malformed extension or a package id for restoring kept data before a request", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"extension", "get", "alpha"}, want: `invalid extension "alpha": expected an installation UUID or a package ID`},
			{args: []string{"document", "list", "extension", "alpha"}, want: `invalid extension "alpha"`},
			{args: []string{"document", "get", "extension", "tfkr/alpha", "nope"}, want: `invalid uuid "nope"`},
			{args: []string{"extension", "call", "tfkr/alpha", "echo", "--input", "{"}, want: "decoding extension input"},
			{args: []string{"extension", "install", "--package-id", "tfkr/alpha", "--reattach-from", "tfkr/alpha"}, want: "--reattach-from takes an installation UUID, not a package ID, because several removed copies can share one"},
		})
	})
}
