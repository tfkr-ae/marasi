package conformance_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/internal/conformance"
	"github.com/tfkr-ae/marasi/internal/conformance/autobahn"
	"github.com/tfkr-ae/marasi/internal/conformance/h2origin"
	"github.com/tfkr-ae/marasi/service"
)

func TestBuildExtensionPackage(t *testing.T) {
	t.Parallel()

	t.Run("should build a valid packaged extension for HTTPExtension with all four hooks and hooks:write", func(t *testing.T) {
		archive, err := conformance.BuildExtensionPackage("conformance/http", conformance.HTTPExtension)
		if err != nil {
			t.Fatalf("BuildExtensionPackage: %v", err)
		}
		pkg, err := domain.ParseExtensionArchive(archive)
		if err != nil {
			t.Fatalf("ParseExtensionArchive: %v", err)
		}
		if pkg.Manifest.ID != "conformance/http" {
			t.Fatalf("\nwanted:\npackage id conformance/http\ngot:\n%q", pkg.Manifest.ID)
		}
		if !slices.Contains(pkg.Manifest.Permissions, domain.PermissionHooksWrite) {
			t.Fatalf("\nwanted:\nhooks:write permission\ngot:\n%v", pkg.Manifest.Permissions)
		}
		if pkg.Index == nil {
			t.Fatal("\nwanted:\nnon-nil index.json\ngot:\nnil")
		}
		for _, hook := range []domain.ExtensionHook{"request", "response", "ws_message", "stream_message"} {
			if !slices.Contains(pkg.Index.Hooks, hook) {
				t.Errorf("\nwanted:\nhook %q in index.json\ngot:\n%v", hook, pkg.Index.Hooks)
			}
		}

		files, err := domain.ExtractExtensionArchiveFiles(archive)
		if err != nil {
			t.Fatalf("ExtractExtensionArchiveFiles: %v", err)
		}
		validation := extensions.ValidateExtensionPackage(context.Background(), files, service.APILevel)
		if !validation.Valid {
			t.Fatalf("\nwanted:\nvalid package\ngot:\nerrors=%+v warnings=%+v", validation.Errors, validation.Warnings)
		}
	})

	t.Run("should build valid packaged extensions for autobahn and h2origin suites", func(t *testing.T) {
		cases := []struct {
			name      string
			lua       string
			wantHooks []domain.ExtensionHook
		}{
			{
				name:      "autobahn extension",
				lua:       autobahn.Suite{}.Setup().Extension,
				wantHooks: []domain.ExtensionHook{"ws_message"},
			},
			{
				name:      "h2origin redirect lua",
				lua:       h2origin.Suite{}.Setup().Lua,
				wantHooks: []domain.ExtensionHook{"request"},
			},
			{
				name:      "h2origin extension lua",
				lua:       h2origin.Suite{}.Setup().Extension,
				wantHooks: []domain.ExtensionHook{"request", "response"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				archive, err := conformance.BuildExtensionPackage("conformance/suite", tc.lua)
				if err != nil {
					t.Fatalf("BuildExtensionPackage: %v", err)
				}
				files, err := domain.ExtractExtensionArchiveFiles(archive)
				if err != nil {
					t.Fatalf("ExtractExtensionArchiveFiles: %v", err)
				}
				validation := extensions.ValidateExtensionPackage(context.Background(), files, service.APILevel)
				if !validation.Valid {
					t.Fatalf("\nwanted:\nvalid package\ngot:\nerrors=%+v", validation.Errors)
				}
				if validation.Index == nil {
					t.Fatal("wanted non-nil index")
				}
				for _, hook := range tc.wantHooks {
					if !slices.Contains(validation.Index.Hooks, hook) {
						t.Errorf("\nwanted:\nhook %q\ngot:\n%v", hook, validation.Index.Hooks)
					}
				}
			})
		}
	})

	t.Run("should reject invalid Lua before building an archive", func(t *testing.T) {
		if _, err := conformance.BuildExtensionPackage("conformance/bad", `this is not valid lua`); err == nil {
			t.Fatal("\nwanted:\nan error for invalid Lua\ngot:\nnil")
		}
	})
}

func TestInstanceInstallExtension(t *testing.T) {
	t.Parallel()

	const (
		extID  = "01937d13-9632-7f84-add5-14ec2c2c7f43"
		digest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	)

	t.Run("should install via POST /extensions and approve via POST /extensions/{id}/approve with zero /extension/* calls", func(t *testing.T) {
		type recordedReq struct {
			method      string
			path        string
			contentType string
			body        []byte
		}
		var reqs []recordedReq
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			reqs = append(reqs, recordedReq{
				method:      r.Method,
				path:        r.URL.Path,
				contentType: r.Header.Get("Content-Type"),
				body:        body,
			})
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/extensions":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":     extID,
					"digest": digest,
					"status": "untrusted",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/extensions/"+extID+"/approve":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":     extID,
					"status": "enabled",
				})
			default:
				http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer server.Close()

		inst := &conformance.Instance{Control: strings.TrimPrefix(server.URL, "http://")}
		if err := inst.InstallExtension(context.Background(), conformance.HTTPExtension); err != nil {
			t.Fatalf("InstallExtension: %v", err)
		}
		if len(reqs) != 2 {
			t.Fatalf("\nwanted:\n2 requests (install + approve)\ngot:\n%d: %+v", len(reqs), reqs)
		}
		if reqs[0].method != http.MethodPost || reqs[0].path != "/extensions" || reqs[0].contentType != "application/zip" {
			t.Fatalf("\nwanted:\nPOST /extensions application/zip\ngot:\n%s %s ct=%q", reqs[0].method, reqs[0].path, reqs[0].contentType)
		}
		pkg, err := domain.ParseExtensionArchive(reqs[0].body)
		if err != nil {
			t.Fatalf("uploaded body is not a valid extension archive: %v", err)
		}
		if !slices.Contains(pkg.Manifest.Permissions, domain.PermissionHooksWrite) {
			t.Fatalf("uploaded package missing hooks:write permission: %v", pkg.Manifest.Permissions)
		}
		if reqs[1].method != http.MethodPost || reqs[1].path != "/extensions/"+extID+"/approve" {
			t.Fatalf("\nwanted:\nPOST /extensions/%s/approve\ngot:\n%s %s", extID, reqs[1].method, reqs[1].path)
		}
		if want := `{"digest":"` + digest + `"}`; string(reqs[1].body) != want {
			t.Fatalf("\nwanted:\napprove body %s\ngot:\n%s", want, reqs[1].body)
		}
	})

	t.Run("should fail if approval quarantines the extension into error status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/extensions":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": extID, "digest": digest, "status": "untrusted"})
			case "/extensions/" + extID + "/approve":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":            extID,
					"status":        "error",
					"error_code":    "index_mismatch",
					"error_message": "hooks mismatch",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		inst := &conformance.Instance{Control: strings.TrimPrefix(server.URL, "http://")}
		err := inst.InstallExtension(context.Background(), conformance.HTTPExtension)
		if err == nil || !strings.Contains(err.Error(), "index_mismatch") {
			t.Fatalf("\nwanted:\nerror mentioning index_mismatch\ngot:\n%v", err)
		}
	})
}
