package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func newServiceTestPackagedHookExtension(t *testing.T, name, hooksLua string) *domain.Extension {
	t.Helper()
	pkgID := "tfkr/" + strings.ToLower(name)
	eval := extensions.EvaluatePackageModules(context.Background(), map[string][]byte{
		"hooks.lua": []byte(hooksLua),
	})
	if len(eval.Errors) > 0 {
		t.Fatalf("evaluating test hooks.lua for %s: %+v", name, eval.Errors)
	}
	indexBytes, err := json.Marshal(eval.Index())
	if err != nil {
		t.Fatalf("marshaling test index: %v", err)
	}
	manifestBytes, err := json.Marshal(map[string]any{
		"id":          pkgID,
		"name":        name,
		"version":     "1.0.0",
		"permissions": []string{"hooks:write", "network"},
	})
	if err != nil {
		t.Fatalf("marshaling test manifest: %v", err)
	}
	manifestStr := string(manifestBytes)
	indexStr := string(indexBytes)
	hooksStr := hooksLua
	return &domain.Extension{
		ID:           uuid.Must(uuid.NewV7()),
		PackageID:    &pkgID,
		Name:         name,
		Version:      "1.0.0",
		ManifestJSON: &manifestStr,
		IndexJSON:    &indexStr,
		HooksLua:     &hooksStr,
		Enabled:      true,
		State:        domain.ExtensionStateInstalled,
	}
}

func TestLegacyExtensionRoutesReturn404AndAPILevelStays1(t *testing.T) {
	t.Parallel()

	t.Run("should keep APILevel at 1", func(t *testing.T) {
		if APILevel != 1 {
			t.Fatalf("\nwanted:\nAPILevel=1\ngot:\n%d", APILevel)
		}
	})

	t.Run("should return 404 on every removed legacy /extension/* route including Checkpoint legacy UUID shim", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		// Fresh project must seed zero extensions (no workshop).
		listRes := requestControlAPI(server, http.MethodGet, "/rigs", "")
		if listRes.Code != http.StatusOK {
			t.Fatalf("GET /rigs: %d %s", listRes.Code, listRes.Body.String())
		}
		var list extensionInstallationList
		decodeResponse(t, listRes, &list)
		if len(list.Items) != 0 {
			t.Fatalf("\nwanted:\n0 seeded extensions on fresh project\ngot:\n%+v", list.Items)
		}

		// Install and approve a real packaged extension so we can verify even a
		// live extension UUID returns 404 on legacy /extension/* paths.
		archive := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/legacy-404-probe","name":"Probe","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"ping":{"readonly":true}}}`,
			"routes.lua":    `return { ping = { handler = function() return { ok = true } end, readonly = true } }`,
		})
		inst := requestControlAPIBytes(server, http.MethodPost, "/rigs", archive, map[string]string{"Content-Type": "application/zip"})
		if inst.Code != http.StatusOK {
			t.Fatalf("install probe: %d %s", inst.Code, inst.Body.String())
		}
		var installed extensionInstallationDetail
		decodeResponse(t, inst, &installed)
		requireStatus(t, approveInstalledExtension(server, installed.ID.String()), http.StatusOK)

		const (
			legacyCheckpointID = "01937d13-9632-75b1-9e73-c5129b06fa8c"
			legacyWorkshopID   = "01937d13-9632-7f84-add5-14ec2c2c7f43"
		)
		extID := installed.ID.String()

		cases := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/extension", ""},
			{http.MethodPost, "/extension", `{"name":"legacy","lua_content":"-- x"}`},
			{http.MethodGet, "/extension/" + extID, ""},
			{http.MethodPost, "/extension/" + extID, `{"lua_content":"-- x"}`},
			{http.MethodDelete, "/extension/" + extID, ""},
			{http.MethodGet, "/extension/" + extID + "/logs", ""},
			{http.MethodGet, "/extension/" + extID + "/settings", ""},
			{http.MethodPost, "/extension/" + extID + "/settings", `{"settings":{}}`},
			{http.MethodPost, "/extension/" + extID + "/call", `{"function":"ping"}`},
			{http.MethodGet, "/extension/" + extID + "/ui", ""},
			{http.MethodPost, "/extension/" + extID + "/enable", `{"enabled":false}`},
			// Temporary Phase 2 Checkpoint legacy UUID shim must also return 404.
			{http.MethodGet, "/extension/" + legacyCheckpointID, ""},
			{http.MethodPost, "/extension/" + legacyCheckpointID, `{"lua_content":"function interceptRequest() return false end"}`},
			{http.MethodPost, "/extension/" + legacyCheckpointID + "/enable", `{"enabled":false}`},
			{http.MethodDelete, "/extension/" + legacyCheckpointID, ""},
			// Legacy /extensions/* routes must also return 404 after the rename to /rigs/*.
			{http.MethodGet, "/extensions", ""},
			{http.MethodPost, "/extensions", `{}`},
			{http.MethodGet, "/extensions/" + extID, ""},
			{http.MethodGet, "/extensions/library", ""},
			{http.MethodGet, "/extensions/trust", ""},
			{http.MethodGet, "/extensions/contract", ""},
			// Legacy Workshop UUID must return 404.
			{http.MethodGet, "/extension/" + legacyWorkshopID, ""},
			{http.MethodPost, "/extension/" + legacyWorkshopID, `{"lua_content":"-- x"}`},
		}

		for _, tc := range cases {
			resp := requestControlAPI(server, tc.method, tc.path, tc.body)
			if resp.Code != http.StatusNotFound {
				t.Errorf("%s %s:\nwanted:\n404 Not Found\ngot:\n%d (%s)", tc.method, tc.path, resp.Code, resp.Body.String())
			}
		}
	})
}
