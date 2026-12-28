package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

type replacedExtensionDTO struct {
	extLifecycleDetailDTO
	// ReplacedPermissions is nil when the field is absent.
	ReplacedPermissions *[]string `json:"replaced_permissions"`
	GrantedPermissions  []string  `json:"granted_permissions"`
}

func uploadReplacement(t *testing.T, server *Server, files map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return requestControlAPIBytes(server, http.MethodPost, "/extensions?replace=true", buildExtensionZip(t, files), map[string]string{"Content-Type": "application/zip"})
}

func decodeReplacement(t *testing.T, resp *httptest.ResponseRecorder) replacedExtensionDTO {
	t.Helper()
	if resp.Code != http.StatusOK {
		t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
	}
	var detail replacedExtensionDTO
	decodeResponse(t, resp, &detail)
	return detail
}

// permittedPackage is reviewedPackage declaring permissions.
func permittedPackage(id, version, permissions string) map[string]string {
	files := reviewedPackage(id, version)
	files["manifest.json"] = strings.Replace(files["manifest.json"], `"name"`, `"permissions":`+permissions+`,"name"`, 1)
	return files
}

func saveExtensionDocument(t *testing.T, server *Server, id string) {
	t.Helper()
	resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+id, `{"kind":"note","name":"evidence","body":{"v":1}}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("creating document: %d %s", resp.Code, resp.Body.String())
	}
}

func assertExtensionRoute(t *testing.T, server *Server, id string, status int, want string) {
	t.Helper()
	resp := requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/fn/version", `{}`)
	if resp.Code != status || !strings.Contains(resp.Body.String(), want) {
		t.Fatalf("\nwanted:\n%d %s\ngot:\n%d %s", status, want, resp.Code, resp.Body.String())
	}
}

func assertReplacedPermissions(t *testing.T, got *[]string, want ...string) {
	t.Helper()
	if got == nil || !slices.Equal(*got, want) {
		t.Fatalf("\nwanted:\nreplaced_permissions %q\ngot:\n%v", want, got)
	}
}

func TestExtensionInstallReplace(t *testing.T) {
	t.Parallel()

	t.Run("should replace the installed copy from an upload or the library and wait for approval", func(t *testing.T) {
		for _, source := range []string{"upload", "library"} {
			t.Run(source, func(t *testing.T) {
				server, _, _, _ := newProjectOpenServer(t)
				first := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/replaced", "1.0.0"))
				id := first.ID.String()
				saveExtensionDocument(t, server, id)
				events := connectServiceEvents(t, server)

				var resp *httptest.ResponseRecorder
				if source == "upload" {
					resp = uploadReplacement(t, server, reviewedPackage("tfkr/replaced", "2.0.0"))
				} else {
					installTestLibraryPackage(t, server, reviewedPackage("tfkr/replaced", "2.0.0"))
					resp = requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/replaced","replace":true}`)
				}
				got := decodeReplacement(t, resp)
				if got.ID != first.ID || got.Version != "2.0.0" || got.Digest == first.Digest || !got.Enabled || got.Status != domain.ExtensionStatusUntrusted || got.TrustReason != domain.TrustReasonUntrustedDigest {
					t.Fatalf("\nwanted:\n2.0.0 on the same installation, enabled but untrusted\ngot:\n%+v", got)
				}
				assertExtensionRoute(t, server, id, http.StatusConflict, "extension_untrusted")
				docs := requestControlAPI(server, http.MethodGet, "/documents/extension/"+id, "")
				if !strings.Contains(docs.Body.String(), `"evidence"`) {
					t.Fatalf("\nwanted:\nthe saved document\ngot:\n%s", docs.Body.String())
				}
				event := nextHTTPServiceEvent(t, events)
				if event.name != "extension.updated" || !strings.Contains(string(event.data), id) {
					t.Fatalf("\nwanted:\nextension.updated for %s\ngot:\n%s %s", id, event.name, event.data)
				}

				if resp := approveInstalledExtension(server, id); resp.Code != http.StatusOK {
					t.Fatalf("approve: %d %s", resp.Code, resp.Body.String())
				}
				assertExtensionRoute(t, server, id, http.StatusOK, "2.0.0")
			})
		}
	})

	t.Run("should install when no copy is installed and never reuse a removed one", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		events := connectServiceEvents(t, server)
		first := decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/fresh", "1.0.0")))
		if first.Status != domain.ExtensionStatusUntrusted || first.ReplacedPermissions != nil {
			t.Fatalf("\nwanted:\nuntrusted with no replaced_permissions\ngot:\n%+v", first)
		}
		if event := nextHTTPServiceEvent(t, events); event.name != "extension.added" {
			t.Fatalf("\nwanted:\nextension.added\ngot:\n%s", event.name)
		}
		saveExtensionDocument(t, server, first.ID.String())
		if resp := requestControlAPI(server, http.MethodDelete, "/extensions/"+first.ID.String(), ""); resp.Code != http.StatusOK {
			t.Fatalf("remove: %d %s", resp.Code, resp.Body.String())
		}
		second := decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/fresh", "2.0.0")))
		if second.ID == first.ID {
			t.Fatalf("\nwanted:\na new installation beside the removed one\ngot:\n%s", second.ID)
		}
	})

	t.Run("should change nothing for the installed digest", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		first := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/same", "1.0.0"))
		id := first.ID.String()
		saveExtensionDocument(t, server, id)
		before := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "").Body.String()
		events := connectServiceEvents(t, server)

		if resp := uploadReplacement(t, server, reviewedPackage("tfkr/same", "1.0.0")); resp.Code != http.StatusOK || resp.Body.String() != before {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", before, resp.Code, resp.Body.String())
		}
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")

		// The next event is the disable, so the replacement published none.
		requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":false}`)
		if event := nextHTTPServiceEvent(t, events); event.name != "extension.enabled" {
			t.Fatalf("\nwanted:\nno event before extension.enabled\ngot:\n%s", event.name)
		}
	})

	t.Run("should keep a disabled extension disabled", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/off", "1.0.0")).ID.String()
		requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":false}`)

		if got := decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/off", "2.0.0"))); got.Enabled || got.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted and not enabled\ngot:\n%+v", got)
		}
		approveInstalledExtension(server, id)
		if got := readTestExtension(t, server, id); got.Status != domain.ExtensionStatusDisabled {
			t.Fatalf("\nwanted:\ndisabled after approval\ngot:\n%+v", got)
		}
	})

	t.Run("should start an approved digest only when there is no saved data", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/known", "1.0.0")).ID.String()
		decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/known", "2.0.0")))

		if got := decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/known", "1.0.0"))); got.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled without a prompt\ngot:\n%+v", got)
		}
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")

		saveExtensionDocument(t, server, id)
		decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/known", "2.0.0")))
		got := decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/known", "1.0.0")))
		if got.Status != domain.ExtensionStatusUntrusted || got.TrustReason != domain.TrustReasonUnactivatedProject || got.ImportedData == nil || got.ImportedData.DocumentCount != 1 {
			t.Fatalf("\nwanted:\nuntrusted (unactivated_project) with one saved document\ngot:\n%+v", got)
		}
		assertExtensionRoute(t, server, id, http.StatusConflict, "extension_untrusted")
	})

	t.Run("should report the permissions approved for the replaced version, also after reopening", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		path := canonicalProjectPath(t, filepath.Join(dir, "permissions.marasi"))
		if err := lifecycle.Open(context.Background(), path); err != nil {
			t.Fatal(err)
		}
		id := installAndApproveTestPackage(t, server, permittedPackage("tfkr/perms", "1.0.0", `["traffic:read","hooks:read"]`)).ID.String()
		read := func() *[]string {
			t.Helper()
			return decodeReplacement(t, requestControlAPI(server, http.MethodGet, "/extensions/"+id, "")).ReplacedPermissions
		}
		reopen := func() {
			t.Helper()
			for _, next := range []string{canonicalProjectPath(t, filepath.Join(dir, "other.marasi")), path} {
				if err := lifecycle.Open(context.Background(), next); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := read(); got != nil {
			t.Fatalf("\nwanted:\nno replaced_permissions before a replacement\ngot:\n%v", *got)
		}

		got := decodeReplacement(t, uploadReplacement(t, server, permittedPackage("tfkr/perms", "2.0.0", `["hooks:read","network"]`)))
		assertReplacedPermissions(t, got.ReplacedPermissions, "hooks:read", "traffic:read")
		reopen()
		assertReplacedPermissions(t, read(), "hooks:read", "traffic:read")

		// 2.0.0 was never approved, so 3.0.0 still compares with 1.0.0.
		got = decodeReplacement(t, uploadReplacement(t, server, permittedPackage("tfkr/perms", "3.0.0", `[]`)))
		assertReplacedPermissions(t, got.ReplacedPermissions, "hooks:read", "traffic:read")
		if resp := approveInstalledExtension(server, id); resp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", resp.Code, resp.Body.String())
		}
		reopen()
		assertReplacedPermissions(t, read(), "hooks:read", "traffic:read")

		// An approved version with no permissions is not the same as none approved.
		got = decodeReplacement(t, uploadReplacement(t, server, permittedPackage("tfkr/perms", "4.0.0", `["network"]`)))
		assertReplacedPermissions(t, got.ReplacedPermissions)

		var list struct {
			Items []struct {
				ID                  uuid.UUID `json:"id"`
				ReplacedPermissions *[]string `json:"replaced_permissions"`
			} `json:"items"`
		}
		if err := json.Unmarshal(requestControlAPI(server, http.MethodGet, "/extensions", "").Body.Bytes(), &list); err != nil || len(list.Items) != 1 {
			t.Fatalf("listing extensions: %+v, %v", list, err)
		}
		assertReplacedPermissions(t, list.Items[0].ReplacedPermissions)
	})

	t.Run("should never change the extension library from an upload", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		installTestLibraryPackage(t, server, reviewedPackage("tfkr/kept", "1.0.0"))
		before := requestControlAPI(server, http.MethodGet, "/extensions/library", "").Body.String()
		decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/kept", "2.0.0")))
		decodeReplacement(t, uploadReplacement(t, server, reviewedPackage("tfkr/kept", "3.0.0")))
		if after := requestControlAPI(server, http.MethodGet, "/extensions/library", "").Body.String(); after != before {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", before, after)
		}
	})

	t.Run("should refuse an unusable replacement and leave the installed copy running", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/refused", "1.0.0")).ID.String()
		next := buildExtensionZip(t, reviewedPackage("tfkr/refused", "2.0.0"))
		tooNew := reviewedPackage("tfkr/refused", "2.0.0")
		tooNew["manifest.json"] = `{"id":"tfkr/refused","name":"Reviewed","version":"2.0.0","min_api_level":99}`
		zipType := map[string]string{"Content-Type": "application/zip"}
		for _, tc := range []struct {
			name   string
			resp   *httptest.ResponseRecorder
			status int
			code   string
		}{
			{"without replace", requestControlAPIBytes(server, http.MethodPost, "/extensions", next, zipType), http.StatusConflict, "extension_already_installed"},
			{"replace=false", requestControlAPIBytes(server, http.MethodPost, "/extensions?replace=false", next, zipType), http.StatusConflict, "extension_already_installed"},
			{"replace not a boolean", requestControlAPIBytes(server, http.MethodPost, "/extensions?replace=yes", next, zipType), http.StatusBadRequest, "bad_request"},
			{"with saved data to reattach", requestControlAPIBytes(server, http.MethodPost, "/extensions?replace=true&reattach_from="+id, next, zipType), http.StatusBadRequest, "bad_request"},
			{"not in the library", requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/refused","replace":true}`), http.StatusNotFound, "not_found"},
			{"newer API level", uploadReplacement(t, server, tooNew), http.StatusBadRequest, "incompatible_api_level"},
			{"removed route", requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/update-from-library", `{}`), http.StatusNotFound, ""},
		} {
			if tc.resp.Code != tc.status || !strings.Contains(tc.resp.Body.String(), tc.code) {
				t.Errorf("\n%s wanted:\n%d %s\ngot:\n%d %s", tc.name, tc.status, tc.code, tc.resp.Code, tc.resp.Body.String())
			}
		}
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
	})
}
