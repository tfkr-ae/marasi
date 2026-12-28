package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

func toolkitPackageFiles(version string) map[string]string {
	return map[string]string{
		"manifest.json":     fmt.Sprintf(`{"id":"tfkr/toolkit","name":"Toolkit","version":%q,"permissions":["hooks:read"]}`, version),
		"index.json":        `{"hooks":["request"],"routes":{"ping":{"readonly":true}}}`,
		"hooks.lua":         `return { request = function(req) end }`,
		"routes.lua":        `return { ping = { readonly = true, handler = function() return "pong" end } }`,
		"lib/helper.lua":    `return {}`,
		"assets/index.html": "<p>toolkit</p>",
	}
}

func TestExtensionLibraryAddInstalled(t *testing.T) {
	t.Parallel()

	type installation struct {
		ID                 uuid.UUID              `json:"id"`
		Digest             string                 `json:"digest"`
		Version            string                 `json:"version"`
		Status             domain.ExtensionStatus `json:"status"`
		DiffersFromLibrary *bool                  `json:"differs_from_library"`
		LibraryVersion     string                 `json:"library_version"`
		LibraryDigest      string                 `json:"library_digest"`
	}
	installArchive := func(t *testing.T, server *Server, archive []byte) installation {
		t.Helper()
		resp := requestControlAPIBytes(server, http.MethodPost, "/extensions", archive, map[string]string{"Content-Type": "application/zip"})
		if resp.Code != http.StatusOK {
			t.Fatalf("installing extension: %d %s", resp.Code, resp.Body.String())
		}
		var installed installation
		decodeResponse(t, resp, &installed)
		return installed
	}
	getInstallation := func(t *testing.T, server *Server, id uuid.UUID) installation {
		t.Helper()
		resp := requestControlAPI(server, http.MethodGet, "/extensions/"+id.String(), "")
		if resp.Code != http.StatusOK {
			t.Fatalf("getting extension: %d %s", resp.Code, resp.Body.String())
		}
		var got installation
		decodeResponse(t, resp, &got)
		return got
	}
	addInstalled := func(server *Server, id uuid.UUID, headers map[string]string) *httptest.ResponseRecorder {
		all := map[string]string{"Content-Type": "application/json"}
		for name, value := range headers {
			all[name] = value
		}
		return requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/library", fmt.Sprintf(`{"installation_uuid":%q}`, id), all)
	}

	t.Run("should copy an installation's package without its documents or secrets", func(t *testing.T) {
		server, lifecycle, configDir, _ := newProjectOpenServer(t)
		installed := installArchive(t, server, buildExtensionZip(t, toolkitPackageFiles("1.0.0")))
		if resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+installed.ID.String(), `{"kind":"note","name":"client-data","body":{"v":1}}`); resp.Code != http.StatusOK {
			t.Fatalf("creating document: %d %s", resp.Code, resp.Body.String())
		}

		if resp := addInstalled(server, installed.ID, nil); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		archive, entry, err := store.ReadLibraryArchive(context.Background(), "tfkr/toolkit")
		if err != nil {
			t.Fatal(err)
		}
		if entry.Digest != installed.Digest || entry.Version != "1.0.0" || entry.AutoInclude {
			t.Fatalf("\nwanted:\ndigest %s version 1.0.0 auto_include=false\ngot:\n%+v", installed.Digest, entry)
		}
		files, err := domain.ExtractExtensionArchiveFiles(archive)
		if err != nil {
			t.Fatal(err)
		}
		want := toolkitPackageFiles("1.0.0")
		if len(files) != len(want) {
			t.Fatalf("\nwanted:\nonly the %d package files\ngot:\n%d files", len(want), len(files))
		}
		for path, content := range want {
			if string(files[path]) != content {
				t.Fatalf("%s\nwanted:\n%q\ngot:\n%q", path, content, files[path])
			}
		}

		// A project that installs the copy starts with no saved data.
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}
		resp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/toolkit"}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("installing from library: %d %s", resp.Code, resp.Body.String())
		}
		var copied extensionInstallationDetail
		decodeResponse(t, resp, &copied)
		if copied.Digest != installed.Digest || copied.ImportedData == nil || copied.ImportedData.DocumentCount != 0 {
			t.Fatalf("\nwanted:\ndigest %s with no documents\ngot:\n%+v", installed.Digest, copied)
		}
	})

	t.Run("should report that the copies differ in either direction and stop once they match", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		installed := installArchive(t, server, buildExtensionZip(t, toolkitPackageFiles("2.0.0")))
		if got := getInstallation(t, server, installed.ID); got.DiffersFromLibrary == nil || *got.DiffersFromLibrary || got.LibraryDigest != "" {
			t.Fatalf("\nwanted:\ndiffers_from_library=false with no library copy\ngot:\n%+v", got)
		}
		for _, version := range []string{"1.0.0", "3.0.0"} {
			resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", buildExtensionZip(t, toolkitPackageFiles(version)), nil)
			if resp.Code != http.StatusOK {
				t.Fatalf("adding %s: %d %s", version, resp.Code, resp.Body.String())
			}
			var entry localstore.LibraryPackage
			decodeResponse(t, resp, &entry)
			got := getInstallation(t, server, installed.ID)
			if got.DiffersFromLibrary == nil || !*got.DiffersFromLibrary || got.LibraryVersion != version || got.LibraryDigest != entry.Digest {
				t.Fatalf("\nwanted:\ndiffers_from_library=true version %s digest %s\ngot:\n%+v", version, entry.Digest, got)
			}
		}

		if resp := addInstalled(server, installed.ID, nil); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		got := getInstallation(t, server, installed.ID)
		if got.DiffersFromLibrary == nil || *got.DiffersFromLibrary || got.LibraryVersion != "2.0.0" || got.LibraryDigest != installed.Digest {
			t.Fatalf("\nwanted:\ndiffers_from_library=false version 2.0.0\ngot:\n%+v", got)
		}
	})

	t.Run("should leave the project's copy installed and running when the library's copy is removed", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		installed := installArchive(t, server, buildExtensionZip(t, toolkitPackageFiles("1.0.0")))
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("approving: %d %s", resp.Code, resp.Body.String())
		}
		if resp := addInstalled(server, installed.ID, nil); resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodDelete, "/extensions/library/tfkr/toolkit", ""); resp.Code != http.StatusOK {
			t.Fatalf("removing from library: %d %s", resp.Code, resp.Body.String())
		}
		got := getInstallation(t, server, installed.ID)
		if got.Status != domain.ExtensionStatusEnabled || got.Digest != installed.Digest || got.LibraryDigest != "" {
			t.Fatalf("\nwanted:\nenabled with digest %s and no library copy\ngot:\n%+v", installed.Digest, got)
		}
		resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/fn/ping", `{}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\nroute still answers\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
	})

	t.Run("should refuse missing and removed installations stale tokens and malformed requests", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		installed := installArchive(t, server, buildExtensionZip(t, toolkitPackageFiles("1.0.0")))

		assertControlAPIError(t, addInstalled(server, uuid.Must(uuid.NewV7()), nil), http.StatusNotFound, "not_found")
		assertControlRefusal(t, addInstalled(server, installed.ID, map[string]string{"X-Marasi-Project-Token": "stale:1"}), http.StatusConflict, "project_changed")
		assertControlRefusal(t, addInstalled(server, installed.ID, map[string]string{extensionTokenHeader: "stale"}), http.StatusConflict, "extension_changed")
		for _, request := range []string{
			`{}`,
			`{"installation_uuid":"nope"}`,
			fmt.Sprintf(`{"installation_uuid":%q,"path":"/tmp/x"}`, installed.ID),
		} {
			resp := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/library", request, map[string]string{"Content-Type": "application/json"})
			assertControlAPIError(t, resp, http.StatusBadRequest, "bad_request")
		}

		if resp := requestControlAPI(server, http.MethodDelete, "/extensions/"+installed.ID.String(), ""); resp.Code != http.StatusOK {
			t.Fatalf("uninstalling: %d %s", resp.Code, resp.Body.String())
		}
		assertControlAPIError(t, addInstalled(server, installed.ID, nil), http.StatusConflict, "extension_removed")

		if resp := requestControlAPI(server, http.MethodGet, "/extensions/library", ""); resp.Body.String() != "{\"items\":[]}\n" {
			t.Fatalf("\nwanted:\nan empty library\ngot:\n%s", resp.Body.String())
		}
	})
}
