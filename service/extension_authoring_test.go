package service

import (
	"bytes"
	"encoding/json"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func TestWriteJSONBuffersBeforeWriteHeader(t *testing.T) {
	t.Parallel()

	t.Run("should return a clean 500 JSON refusal instead of truncated 200 on NaN, Inf, or unencodable fields", func(t *testing.T) {
		cases := []struct {
			name  string
			value any
		}{
			{"NaN", map[string]any{"ok": "prefix", "bad": math.NaN()}},
			{"positive Inf", map[string]any{"ok": "prefix", "bad": math.Inf(1)}},
			{"negative Inf", map[string]any{"ok": "prefix", "bad": math.Inf(-1)}},
			{"unsupported channel", struct {
				Prefix string `json:"prefix"`
				Ch     chan int
			}{Prefix: "already-encoded-if-unbuffered", Ch: make(chan int)}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/test", nil)

				writeJSON(rec, req, http.StatusOK, tc.value)

				if rec.Code != http.StatusInternalServerError {
					t.Fatalf("\nwanted:\n500 Internal Server Error\ngot:\n%d body=%q", rec.Code, rec.Body.String())
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("\nwanted:\napplication/json\ngot:\n%q", ct)
				}
				var envelope map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
					t.Fatalf("\nwanted:\nvalid JSON error envelope\ngot:\n%q (%v)", rec.Body.String(), err)
				}
				if envelope["error"] != "internal_server_error" {
					t.Fatalf("\nwanted:\nerror=internal_server_error\ngot:\n%v", envelope)
				}
			})
		}
	})

	t.Run("should preserve SetEscapeHTML(false) on valid JSON responses", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/test", nil)

		writeJSON(rec, req, http.StatusCreated, map[string]string{"html": "<a>&</a>"})

		if rec.Code != http.StatusCreated {
			t.Fatalf("\nwanted:\n201\ngot:\n%d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"<a>&</a>"`) {
			t.Fatalf("\nwanted:\nunescaped HTML characters\ngot:\n%q", rec.Body.String())
		}
	})
}

func TestExtensionContractRoute(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)

	t.Run("should serve unadmitted GET /rigs/contract with schemas, permissions, hooks, action targets, and annotated lua_api", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/rigs/contract", nil)
		// Unadmitted routes must ignore stale/bogus precondition tokens.
		req.Header.Set("X-Marasi-Project-Token", "stale.999")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK\ngot:\n%d (%s)", rec.Code, rec.Body.String())
		}

		var contract struct {
			APILevel       int                              `json:"api_level"`
			Permissions    []domain.ExtensionPermissionInfo `json:"permissions"`
			ActionTargets  []domain.ExtensionActionTarget   `json:"action_targets"`
			SettingTypes   []string                         `json:"setting_types"`
			Hooks          []string                         `json:"hooks"`
			ManifestSchema map[string]any                   `json:"manifest_schema"`
			IndexSchema    map[string]any                   `json:"index_schema"`
			LuaAPI         extensions.APIReference          `json:"lua_api"`
		}
		decodeResponse(t, rec, &contract)

		if contract.APILevel != 1 {
			t.Fatalf("\nwanted:\napi_level=1\ngot:\n%d", contract.APILevel)
		}
		if len(contract.Permissions) != 14 {
			t.Fatalf("\nwanted:\n14 permissions\ngot:\n%d", len(contract.Permissions))
		}
		exfilKeys := []domain.ExtensionPermission{}
		for _, p := range contract.Permissions {
			if p.Description == "" || p.Category == "" {
				t.Errorf("permission missing category/description: %+v", p)
			}
			if p.ExfiltrationWarning {
				exfilKeys = append(exfilKeys, p.Key)
			}
		}
		wantExfil := []domain.ExtensionPermission{domain.PermissionHooksWrite, domain.PermissionNetwork}
		if !slices.Equal(exfilKeys, wantExfil) {
			t.Fatalf("\nwanted:\nexfiltration warnings on %v\ngot:\n%v", wantExfil, exfilKeys)
		}

		wantTargets := []domain.ExtensionActionTarget{"pair", "finding", "test_case", "project"}
		if !slices.Equal(contract.ActionTargets, wantTargets) {
			t.Fatalf("\nwanted:\naction_targets %v\ngot:\n%v", wantTargets, contract.ActionTargets)
		}
		if want := []string{"text", "number", "boolean", "choice"}; !slices.Equal(contract.SettingTypes, want) {
			t.Fatalf("\nwanted:\nsetting_types %v\ngot:\n%v", want, contract.SettingTypes)
		}
		properties, _ := contract.ManifestSchema["properties"].(map[string]any)
		if settings, _ := properties["settings"].(map[string]any); settings["type"] != "array" {
			t.Fatalf("\nwanted:\na settings array in manifest_schema\ngot:\n%v", properties["settings"])
		}
		wantHooks := []string{"request", "response", "ws_message", "stream_message"}
		if !slices.Equal(contract.Hooks, wantHooks) {
			t.Fatalf("\nwanted:\nhooks %v\ngot:\n%v", wantHooks, contract.Hooks)
		}

		if contract.ManifestSchema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
			t.Fatalf("\nwanted:\ndraft 2020-12 manifest_schema\ngot:\n%v", contract.ManifestSchema["$schema"])
		}
		if contract.IndexSchema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
			t.Fatalf("\nwanted:\ndraft 2020-12 index_schema\ngot:\n%v", contract.IndexSchema["$schema"])
		}

		// Verify lua_api mirrors live Reference() with vm, permission, effect annotations.
		liveRef := extensions.Reference()
		if len(contract.LuaAPI.Libraries) != len(liveRef.Libraries) || len(contract.LuaAPI.Types) != len(liveRef.Types) {
			t.Fatalf("\nwanted:\nlua_api matching Reference() (%d libs, %d types)\ngot:\n%d libs, %d types",
				len(liveRef.Libraries), len(liveRef.Types), len(contract.LuaAPI.Libraries), len(contract.LuaAPI.Types))
		}
		for _, lib := range contract.LuaAPI.Libraries {
			for _, fn := range lib.Functions {
				if fn.VM == "" || fn.Effect == "" {
					t.Errorf("lua_api %s:%s missing vm/effect annotation: %+v", lib.Name, fn.Name, fn)
				}
			}
		}
		for _, typ := range contract.LuaAPI.Types {
			for _, m := range typ.Methods {
				if m.VM == "" || m.Effect == "" {
					t.Errorf("lua_api %s:%s missing vm/effect annotation: %+v", typ.Name, m.Name, m)
				}
			}
		}
	})

	t.Run("should describe action input, action results and reserved events", func(t *testing.T) {
		response := requestControlAPI(server, http.MethodGet, "/rigs/contract", "")
		type schema struct {
			AdditionalProperties *bool    `json:"additionalProperties"`
			Required             []string `json:"required"`
			Properties           map[string]struct {
				Type     string   `json:"type"`
				Const    string   `json:"const"`
				Enum     []string `json:"enum"`
				MaxItems int      `json:"maxItems"`
				OneOf    []struct {
					AdditionalProperties *bool    `json:"additionalProperties"`
					Required             []string `json:"required"`
					Properties           map[string]struct {
						Type  string   `json:"type"`
						Const string   `json:"const"`
						Enum  []string `json:"enum"`
					} `json:"properties"`
				} `json:"oneOf"`
			} `json:"properties"`
		}
		var contract struct {
			Input struct {
				OneOf []schema `json:"oneOf"`
			} `json:"action_input_schema"`
			Result schema `json:"action_result_schema"`
			Events []struct {
				Name    string `json:"name"`
				Payload schema `json:"payload_schema"`
			} `json:"reserved_events"`
		}
		decodeResponse(t, response, &contract)

		if len(contract.Input.OneOf) != 2 {
			t.Fatalf("\nwanted:\nan input with ids and one for the project\ngot:\n%+v", contract.Input)
		}
		withIDs, project := contract.Input.OneOf[0].Properties, contract.Input.OneOf[1].Properties
		if !slices.Equal(withIDs["type"].Enum, []string{"pair", "finding", "test_case"}) || withIDs["ids"].MaxItems != 1000 || project["type"].Const != "project" {
			t.Errorf("\nwanted:\nup to 1000 ids of a pair, finding or test_case, or the project\ngot:\n%+v", contract.Input)
		}
		if len(contract.Events) != 2 || contract.Events[0].Name != "notify" || !slices.Equal(contract.Events[0].Payload.Required, []string{"message"}) || contract.Events[1].Name != "badge" {
			t.Fatalf("\nwanted:\nnotify (with required message) and badge reserved events\ngot:\n%+v", contract.Events)
		}
		badge := contract.Events[1].Payload
		if badge.AdditionalProperties == nil || *badge.AdditionalProperties ||
			badge.Properties["count"].Type != "integer" ||
			badge.Properties["dot"].Type != "boolean" ||
			!slices.Equal(badge.Properties["tone"].Enum, []string{"neutral", "warning", "error"}) {
			t.Errorf("\nwanted:\nbadge schema with count integer, dot boolean, tone enum and no additionalProperties\ngot:\n%+v", badge)
		}
		if len(contract.Result.Required) != 0 {
			t.Errorf("\nwanted:\na result with nothing required\ngot:\n%v", contract.Result.Required)
		}
		for name, described := range map[string]schema{"action result": contract.Result, "notify": contract.Events[0].Payload} {
			open := described.Properties["open"].OneOf
			if len(open) != 3 ||
				!slices.Equal(open[0].Properties["type"].Enum, []string{"pair", "finding", "test_case", "launchpad"}) ||
				open[1].Properties["type"].Const != "query" ||
				open[2].Properties["type"].Const != "interface" ||
				open[2].Properties["focus"].Type != "string" ||
				open[2].AdditionalProperties == nil || *open[2].AdditionalProperties {
				t.Errorf("%s\nwanted:\nopen with entity by id, query, or interface (with optional focus and no additionalProperties)\ngot:\n%+v", name, open)
			}
		}
	})

	t.Run("should work even when server has no project lifecycle", func(t *testing.T) {
		bare := NewServer(nil, nil, nil, func() {}, "test", "inst", "")
		defer bare.Close()
		resp := requestControlAPI(bare, http.MethodGet, "/rigs/contract", "")
		if resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
	})
}

func TestExtensionValidateRoute(t *testing.T) {
	t.Parallel()

	server, _, configDir, _ := newProjectOpenServer(t)

	validFiles := map[string]string{
		"manifest.json": `{
			"id": "tfkr/authoring-demo",
			"name": "Authoring Demo",
			"version": "1.0.0",
			"permissions": ["hooks:read"],
			"actions": [{"id":"check","label":"Check","on":"pair","route":"inspect"}]
		}`,
		"lib/helper.lua": `return { tag = function(s) return string.lower(s) end }`,
		"hooks.lua": `
			local helper = require("helper")
			return {
				request = function(req) return helper.tag(req:path()) end,
			}
		`,
		"routes.lua": `
			return {
				inspect = {
					handler = function(params) return { ok = true } end,
					readonly = true,
					description = "Inspect pair",
				},
				mutate = function(params) return { done = true } end,
			}
		`,
	}

	assertValidResult := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK\ngot:\n%d (%s)", rec.Code, rec.Body.String())
		}
		var res domain.ExtensionValidationResult
		decodeResponse(t, rec, &res)
		if !res.Valid {
			t.Fatalf("\nwanted:\nvalid=true\ngot:\nerrors=%+v", res.Errors)
		}
		if res.Digest == "" || domain.ValidatePackageDigest(res.Digest) != nil {
			t.Fatalf("\nwanted:\nvalid digest\ngot:\n%q", res.Digest)
		}
		if res.Manifest == nil || res.Manifest.ID != "tfkr/authoring-demo" {
			t.Fatalf("\nwanted:\nthe manifest of tfkr/authoring-demo\ngot:\n%+v", res.Manifest)
		}
		if res.Index == nil || !slices.Equal(res.Index.Hooks, []domain.ExtensionHook{domain.ExtensionHookRequest}) {
			t.Fatalf("\nwanted:\ncomputed index with hook request\ngot:\n%+v", res.Index)
		}
		if !res.Index.Routes["inspect"].ReadOnly || res.Index.Routes["mutate"].ReadOnly {
			t.Fatalf("\nwanted:\ninspect readonly=true, mutate readonly=false\ngot:\n%+v", res.Index.Routes)
		}
		if res.Errors == nil || len(res.Errors) != 0 {
			t.Fatalf("\nwanted:\nempty errors slice\ngot:\n%#v", res.Errors)
		}
		if len(res.Warnings) != 1 || res.Warnings[0].File != "lib/helper.lua" {
			t.Fatalf("\nwanted:\n1 string.* warning in lib/helper.lua\ngot:\n%+v", res.Warnings)
		}
	}

	t.Run("should validate JSON files map without mutating project or localstore state", func(t *testing.T) {
		beforeExt := requestControlAPI(server, http.MethodGet, "/rigs", "")
		beforeLib := requestControlAPI(server, http.MethodGet, "/rigs/library", "")
		beforeTrust := requestControlAPI(server, http.MethodGet, "/rigs/trust", "")
		bodyBytes, err := json.Marshal(map[string]any{"files": validFiles})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/rigs/validate", bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		// Unadmitted: must ignore bogus project token.
		req.Header.Set("X-Marasi-Project-Token", "bogus.42")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		assertValidResult(t, rec)

		// Zero state mutation: project rigs, library, and trust registry unchanged.
		afterExt := requestControlAPI(server, http.MethodGet, "/rigs", "")
		if beforeExt.Body.String() != afterExt.Body.String() {
			t.Fatalf("\nwanted:\nzero state mutation on /rigs\nbefore:\n%s\nafter:\n%s", beforeExt.Body.String(), afterExt.Body.String())
		}
		afterLib := requestControlAPI(server, http.MethodGet, "/rigs/library", "")
		if beforeLib.Body.String() != afterLib.Body.String() {
			t.Fatalf("\nwanted:\nzero state mutation on /rigs/library\nbefore:\n%s\nafter:\n%s", beforeLib.Body.String(), afterLib.Body.String())
		}
		afterTrust := requestControlAPI(server, http.MethodGet, "/rigs/trust", "")
		if beforeTrust.Body.String() != afterTrust.Body.String() {
			t.Fatalf("\nwanted:\nzero state mutation on /rigs/trust\nbefore:\n%s\nafter:\n%s", beforeTrust.Body.String(), afterTrust.Body.String())
		}
		_ = configDir
	})

	t.Run("should validate raw .marasi-rig zip upload", func(t *testing.T) {
		archive := buildExtensionZip(t, validFiles)
		req := httptest.NewRequest(http.MethodPost, "/rigs/validate", bytes.NewReader(archive))
		req.Header.Set("Content-Type", "application/zip")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		assertValidResult(t, rec)
	})

	t.Run("should validate multipart .marasi-rig zip upload", func(t *testing.T) {
		archive := buildExtensionZip(t, validFiles)
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("package", "demo.marasi-rig")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(archive); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodPost, "/rigs/validate", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		assertValidResult(t, rec)
	})

	t.Run("should return 200 OK with valid=false and structured errors for invalid packages", func(t *testing.T) {
		// 1. JSON map with missing hooks permission and index mismatch.
		badPayload, _ := json.Marshal(map[string]any{
			"files": map[string]string{
				"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0"}`,
				"hooks.lua":     `return { request = function() end }`,
				"index.json":    `{"hooks":[],"routes":{}}`,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/rigs/validate", bytes.NewReader(badPayload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK for invalid package\ngot:\n%d (%s)", rec.Code, rec.Body.String())
		}
		var res domain.ExtensionValidationResult
		decodeResponse(t, rec, &res)
		if res.Valid || len(res.Errors) < 2 {
			t.Fatalf("\nwanted:\nvalid=false with missing_hook_permission and index_mismatch\ngot:\n%+v", res)
		}

		// 2. Corrupt zip bytes uploaded as raw zip -> 200 OK with valid=false.
		zipReq := httptest.NewRequest(http.MethodPost, "/rigs/validate", strings.NewReader("not-a-valid-zip"))
		zipReq.Header.Set("Content-Type", "application/zip")
		zipRec := httptest.NewRecorder()
		server.ServeHTTP(zipRec, zipReq)

		if zipRec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK for corrupt zip package\ngot:\n%d (%s)", zipRec.Code, zipRec.Body.String())
		}
		var zipRes domain.ExtensionValidationResult
		decodeResponse(t, zipRec, &zipRes)
		if zipRes.Valid || len(zipRes.Errors) == 0 || zipRes.Errors[0].Code != "invalid_rig_archive" {
			t.Fatalf("\nwanted:\nvalid=false with invalid_extension_archive\ngot:\n%+v", zipRes)
		}
	})

	t.Run("should return 400 only for malformed HTTP/JSON upload envelopes", func(t *testing.T) {
		cases := []struct {
			name        string
			contentType string
			body        string
		}{
			{"empty body", "", ""},
			{"malformed JSON", "application/json", "{not-json"},
			{"JSON missing files key", "application/json", `{}`},
			{"JSON null files", "application/json", `{"files": null}`},
			{"JSON unknown envelope key", "application/json", `{"files": {}, "extra": true}`},
			{"invalid Content-Type header", "application/json; bad==param", `{}`},
			{"malformed multipart body", "multipart/form-data; boundary=xyz", "not multipart"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/rigs/validate", strings.NewReader(tc.body))
				if tc.contentType != "" {
					req.Header.Set("Content-Type", tc.contentType)
				}
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("%s: wanted 400 Bad Request, got %d (%s)", tc.name, rec.Code, rec.Body.String())
				}
			})
		}
	})
}
