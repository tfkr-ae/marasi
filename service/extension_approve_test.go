package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

// requireStatus fails the test unless resp has the status want.
func requireStatus(t *testing.T, resp *httptest.ResponseRecorder, want int) {
	t.Helper()
	if resp.Code != want {
		t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", want, resp.Code, resp.Body.String())
	}
}

// approveInstalledExtension approves id as a client does: it reads the
// installed package, then approves the digest it read.
func approveInstalledExtension(server *Server, id string) *httptest.ResponseRecorder {
	read := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "")
	if read.Code != http.StatusOK {
		return read
	}
	var installed struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &installed); err != nil {
		panic(fmt.Sprintf("decoding extension %s: %v", id, err))
	}
	return approveExtensionDigest(server, id, installed.Digest)
}

func approveExtensionDigest(server *Server, id, digest string) *httptest.ResponseRecorder {
	return requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/approve", fmt.Sprintf(`{"digest":%q}`, digest))
}

// installTestLibraryPackage puts files in the Extension library.
func installTestLibraryPackage(t *testing.T, server *Server, files map[string]string) {
	t.Helper()
	resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", buildExtensionZip(t, files), map[string]string{"Content-Type": "application/zip"})
	if resp.Code != http.StatusOK {
		t.Fatalf("library install: %d %s", resp.Code, resp.Body.String())
	}
}

// installTestArchive uploads files as a package and returns the installation.
func installTestArchive(t *testing.T, server *Server, files map[string]string) extLifecycleDetailDTO {
	t.Helper()
	resp := requestControlAPIBytes(server, http.MethodPost, "/extensions", buildExtensionZip(t, files), map[string]string{"Content-Type": "application/zip"})
	if resp.Code != http.StatusOK {
		t.Fatalf("install: %d %s", resp.Code, resp.Body.String())
	}
	var installed extLifecycleDetailDTO
	decodeResponse(t, resp, &installed)
	return installed
}

func readTestExtension(t *testing.T, server *Server, id string) extLifecycleDetailDTO {
	t.Helper()
	resp := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /extensions/%s: %d %s", id, resp.Code, resp.Body.String())
	}
	var detail extLifecycleDetailDTO
	decodeResponse(t, resp, &detail)
	return detail
}

func reviewedPackage(id, version string) map[string]string {
	return map[string]string{
		"manifest.json": fmt.Sprintf(`{"id":%q,"name":"Reviewed","version":%q}`, id, version),
		"index.json":    `{"hooks":[],"routes":{"version":{"readonly":true}}}`,
		"routes.lua":    fmt.Sprintf(`return { version = { readonly = true, handler = function() return %q end } }`, version),
	}
}

func TestExtensionApproveReviewedDigest(t *testing.T) {
	t.Parallel()

	t.Run("should refuse a digest that is no longer installed and approve neither version", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		installTestLibraryPackage(t, server, reviewedPackage("tfkr/reviewed", "1.0.0"))
		installResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reviewed"}`)
		if installResp.Code != http.StatusOK {
			t.Fatalf("install: %d %s", installResp.Code, installResp.Body.String())
		}
		var reviewed extLifecycleDetailDTO
		decodeResponse(t, installResp, &reviewed)
		id := reviewed.ID.String()

		installTestLibraryPackage(t, server, reviewedPackage("tfkr/reviewed", "2.0.0"))
		if resp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/reviewed","replace":true}`); resp.Code != http.StatusOK {
			t.Fatalf("update: %d %s", resp.Code, resp.Body.String())
		}

		resp := approveExtensionDigest(server, id, reviewed.Digest)
		if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), `"extension_changed"`) {
			t.Fatalf("\nwanted:\n409 extension_changed\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		waiting := readTestExtension(t, server, id)
		if waiting.Version != "2.0.0" || waiting.Status != domain.ExtensionStatusUntrusted || waiting.TrustReason != domain.TrustReasonUntrustedDigest {
			t.Fatalf("\nwanted:\n2.0.0 untrusted (untrusted_digest)\ngot:\n%+v", waiting)
		}
		trust := requestControlAPI(server, http.MethodGet, "/extensions/trust", "")
		if trust.Code != http.StatusOK || !strings.Contains(trust.Body.String(), `"packages":[]`) {
			t.Fatalf("\nwanted:\nno approved package\ngot:\n%d %s", trust.Code, trust.Body.String())
		}

		approved := approveExtensionDigest(server, id, waiting.Digest)
		if approved.Code != http.StatusOK || !strings.Contains(approved.Body.String(), `"status":"enabled"`) {
			t.Fatalf("\nwanted:\n200 enabled for the installed digest\ngot:\n%d %s", approved.Code, approved.Body.String())
		}
	})

	t.Run("should refuse a request that names no valid digest", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installTestArchive(t, server, reviewedPackage("tfkr/nodigest", "1.0.0")).ID.String()

		for _, tc := range []struct{ body, code string }{
			{"", "bad_request"},
			{"{}", "invalid_package_digest"},
			{`{"digest":"1.0.0"}`, "invalid_package_digest"},
			{`{"digest":"` + strings.Repeat("a", 64) + `","clear_data":true}`, "bad_request"},
		} {
			resp := requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/approve", tc.body)
			if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("\nbody %s wanted:\n400 %s\ngot:\n%d %s", tc.body, tc.code, resp.Code, resp.Body.String())
			}
		}
		if waiting := readTestExtension(t, server, id); waiting.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted\ngot:\n%+v", waiting)
		}
	})

	t.Run("should approve a digest trusted elsewhere and keep the project's saved data", func(t *testing.T) {
		server, lifecycle, projectsDir, _ := newProjectManageServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/shared", "1.0.0")).ID.String()
		docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+id, `{"kind":"note","name":"evidence","body":{"v":1}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("creating document: %d %s", docResp.Code, docResp.Body.String())
		}
		exported := requestControlAPI(server, http.MethodGet, "/project/export", "")
		if exported.Code != http.StatusOK {
			t.Fatalf("export: %d %s", exported.Code, exported.Body.String())
		}
		sharedPath := canonicalProjectPath(t, filepath.Join(projectsDir, "shared.marasi"))
		if err := os.WriteFile(sharedPath, exported.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), sharedPath); err != nil {
			t.Fatal(err)
		}
		waiting := readTestExtension(t, server, id)
		if waiting.Status != domain.ExtensionStatusUntrusted || waiting.TrustReason != domain.TrustReasonUnactivatedProject {
			t.Fatalf("\nwanted:\nuntrusted (unactivated_project)\ngot:\n%+v", waiting)
		}

		removed := requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/activate", `{"clear_data":true}`)
		if removed.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 from the removed activate route\ngot:\n%d %s", removed.Code, removed.Body.String())
		}
		approved := approveExtensionDigest(server, id, waiting.Digest)
		if approved.Code != http.StatusOK || !strings.Contains(approved.Body.String(), `"status":"enabled"`) {
			t.Fatalf("\nwanted:\n200 enabled\ngot:\n%d %s", approved.Code, approved.Body.String())
		}
		docs := requestControlAPI(server, http.MethodGet, "/documents/extension/"+id, "")
		if docs.Code != http.StatusOK || !strings.Contains(docs.Body.String(), `"evidence"`) {
			t.Fatalf("\nwanted:\nthe saved document\ngot:\n%d %s", docs.Code, docs.Body.String())
		}
	})

	t.Run("should leave a version that replaces the reviewed one during approval waiting", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		for i := range 20 {
			packageID := fmt.Sprintf("tfkr/race%d", i)
			reviewed := installTestArchive(t, server, reviewedPackage(packageID, "1.0.0"))
			installTestLibraryPackage(t, server, reviewedPackage(packageID, "2.0.0"))
			id := reviewed.ID.String()

			var wg sync.WaitGroup
			wg.Go(func() { approveExtensionDigest(server, id, reviewed.Digest) })
			wg.Go(func() {
				requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"`+packageID+`","replace":true}`)
			})
			wg.Wait()

			if got := readTestExtension(t, server, id); got.Version != "2.0.0" || got.Status != domain.ExtensionStatusUntrusted {
				t.Fatalf("\nwanted:\n2.0.0 untrusted\ngot:\n%+v", got)
			}
			call := requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/fn/version", `{}`)
			if call.Code != http.StatusConflict || !strings.Contains(call.Body.String(), `"extension_untrusted"`) {
				t.Fatalf("\nwanted:\n409 extension_untrusted\ngot:\n%d %s", call.Code, call.Body.String())
			}
		}
	})
}
