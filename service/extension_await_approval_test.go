package service

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtensionInstallAwaitApproval(t *testing.T) {
	t.Parallel()

	zipType := map[string]string{"Content-Type": "application/zip"}
	requireInstalled := func(t *testing.T, resp *httptest.ResponseRecorder, status string) extLifecycleDetailDTO {
		t.Helper()
		requireStatus(t, resp, http.StatusOK)
		var detail extLifecycleDetailDTO
		decodeResponse(t, resp, &detail)
		if string(detail.Status) != status {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", status, resp.Body.String())
		}
		return detail
	}

	t.Run("should keep an approved package with no saved data waiting, through a project switch, until it is approved", func(t *testing.T) {
		for source, install := range map[string]func(*Server, []byte) *httptest.ResponseRecorder{
			"an upload": func(server *Server, archive []byte) *httptest.ResponseRecorder {
				return requestControlAPIBytes(server, http.MethodPost, "/extensions?await_approval=true", archive, zipType)
			},
			"the library": func(server *Server, _ []byte) *httptest.ResponseRecorder {
				return requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/waits","await_approval":true}`)
			},
		} {
			t.Run("should wait when installed from "+source, func(t *testing.T) {
				server, _, dir, current := newProjectOpenServer(t)
				archive := buildExtensionZip(t, reviewedPackage("tfkr/waits", "1.0.0"))
				requireStatus(t, requestControlAPIBytes(server, http.MethodPost, "/extensions/library", archive, zipType), http.StatusOK)
				first := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/waits", "1.0.0"))
				requireStatus(t, requestControlAPI(server, http.MethodDelete, "/extensions/"+first.ID.String(), ""), http.StatusOK)

				id := requireInstalled(t, install(server, archive), "untrusted").ID.String()
				assertExtensionRoute(t, server, id, http.StatusConflict, "extension_untrusted")
				for _, path := range []string{filepath.Join(dir, "other.marasi"), current} {
					requireStatus(t, requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(path)), http.StatusOK)
				}
				requireInstalled(t, requestControlAPI(server, http.MethodGet, "/extensions/"+id, ""), "untrusted")

				requireStatus(t, approveInstalledExtension(server, id), http.StatusOK)
				assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
			})
		}
	})

	t.Run("should keep an approved replacement waiting", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/waits", "1.0.0")).ID.String()
		requireInstalled(t, uploadReplacement(t, server, reviewedPackage("tfkr/waits", "2.0.0")), "untrusted")
		requireStatus(t, approveInstalledExtension(server, id), http.StatusOK)

		back := buildExtensionZip(t, reviewedPackage("tfkr/waits", "1.0.0"))
		requireInstalled(t, requestControlAPIBytes(server, http.MethodPost, "/extensions?replace=true&await_approval=true", back, zipType), "untrusted")
		assertExtensionRoute(t, server, id, http.StatusConflict, "extension_untrusted")
	})

	t.Run("should refuse to wait for an approval the request carries, and a value that is not a boolean", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		archive := buildExtensionZip(t, reviewedPackage("tfkr/waits", "1.0.0"))
		for _, query := range []string{"approve=true&await_approval=true", "await_approval=yes"} {
			assertControlAPIError(t, requestControlAPIBytes(server, http.MethodPost, "/extensions?"+query, archive, zipType), http.StatusBadRequest, "bad_request")
		}
		if resp := requestControlAPI(server, http.MethodGet, "/extensions", ""); strings.Contains(resp.Body.String(), "tfkr/waits") {
			t.Fatalf("\nwanted:\nnothing installed\ngot:\n%s", resp.Body.String())
		}
	})
}
