package main

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func pushTestFolder(version, permissions string) map[string]string {
	return map[string]string{
		"manifest.json": `{"id":"tfkr/pushed","name":"Pushed","version":"` + version + `","permissions":` + permissions + `}`,
		"routes.lua":    `return { version = function() return { v = "` + version + `" } end }`,
	}
}

func TestExtensionPushCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	installed := `{"id":"` + argumentInstalledID + `","package_id":"tfkr/pushed","version":"1.0.0","status":"untrusted"}`

	t.Run("should upload the packed folder with replace and say how to approve it", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "push", http.StatusOK, installed)
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "push", "extension", "push", folder)
		want := "extension tfkr/pushed 1.0.0 pushed as " + argumentInstalledID + " (untrusted)\nto start it: marasi extension approve tfkr/pushed\n"
		if err != nil || stdout != "" || stderr != want {
			t.Fatalf("\nwanted:\nstderr %q\ngot:\nstdout %q stderr %q err %v", want, stdout, stderr, err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPost || got.Path != "/extensions" || got.RawQuery != "replace=true" || got.ContentType != "application/zip" {
			t.Fatalf("\nwanted:\nPOST /extensions?replace=true application/zip\ngot:\n%s %s?%s %s", got.Method, got.Path, got.RawQuery, got.ContentType)
		}
		if pkg, err := domain.ParseExtensionArchive([]byte(got.Body)); err != nil || pkg.Manifest.ID != "tfkr/pushed" || len(pkg.Index.Routes) != 1 {
			t.Fatalf("\nwanted:\nthe packed folder\ngot:\n%+v (err=%v)", pkg, err)
		}
	})

	t.Run("should write only the installation in JSON mode", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "push", http.StatusOK, installed)
		folder := writeExtensionFolder(t, pushTestFolder("1.0.0", `[]`))
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "push", "extension", "push", folder, "--json")
		if err != nil || stdout != installed || stderr != "" {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q err %v", installed, stdout, stderr, err)
		}
	})

	t.Run("should send nothing for a folder that is not a valid package", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "push", http.StatusOK, installed)
		files := pushTestFolder("1.0.0", `[]`)
		files["routes.lua"] = "return {\n"
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "push", "extension", "push", writeExtensionFolder(t, files))
		if err == nil || !strings.Contains(stderr, "packing extension: ") || !strings.Contains(stderr, "routes.lua:") || len(sent.requests()) != 0 {
			t.Fatalf("\nwanted:\nthe error in routes.lua and no request\ngot:\nstderr %q err %v requests %v", stderr, err, sent.requests())
		}
	})
}

func TestExtensionUpdateCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	update := func(t *testing.T, item, argument string) (*cannedControlRequest, string, error) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPIHandler(t, configDir, "update", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost:
				io.WriteString(w, `{"id":"`+argumentInstalledID+`","package_id":"tfkr/alpha","version":"2.0.0","status":"untrusted"}`)
			case r.URL.Path == "/extensions":
				io.WriteString(w, `{"items":[`+item+`]}`)
			default:
				io.WriteString(w, item)
			}
		})
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "update", "extension", "update", argument)
		return sent, stderr, err
	}

	for _, argument := range []string{"tfkr/alpha", argumentInstalledID} {
		t.Run("should replace the project's copy named by "+argument, func(t *testing.T) {
			sent, stderr, err := update(t, `{"id":"`+argumentInstalledID+`","package_id":"tfkr/alpha","state":"installed","library_digest":"abc"}`, argument)
			got := sent.snapshot()
			want := "extension tfkr/alpha 2.0.0 updated from the library as " + argumentInstalledID + " (untrusted)\nto start it: marasi extension approve tfkr/alpha\n"
			if err != nil || stderr != want || got.Path != "/extensions" || got.Body != `{"package_id":"tfkr/alpha","replace":true}` {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q err %v, %s %s", want, stderr, err, got.Path, got.Body)
			}
		})
	}

	for _, test := range []struct{ name, item, want string }{
		{"a removed copy", `{"id":"` + argumentInstalledID + `","package_id":"tfkr/alpha","state":"removed"}`, "is not installed"},
		{"a package the library lacks", `{"id":"` + argumentInstalledID + `","package_id":"tfkr/alpha","state":"installed"}`, "tfkr/alpha is not in the extension library"},
	} {
		t.Run("should not install or replace "+test.name, func(t *testing.T) {
			sent, stderr, err := update(t, test.item, argumentInstalledID)
			if got := sent.snapshot(); err == nil || !strings.Contains(stderr, test.want) || got.Method != http.MethodGet {
				t.Fatalf("\nwanted:\n%q and no install\ngot:\n%q err %v, last request %s", test.want, stderr, err, got.Method)
			}
		})
	}
}
