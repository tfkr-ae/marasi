package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

const tunedSettings = `[
	{"key":"header","label":"Header","type":"text","default":"Authorization"},
	{"key":"highlight","label":"Colour","type":"number","default":3,"min":1,"max":8},
	{"key":"enabled","label":"Enabled","type":"boolean","default":true},
	{"key":"mode","label":"Mode","type":"choice","default":"fast","choices":["fast","slow"]}
]`

// tunedPackage reads its settings in a read-only route and in its request hook,
// and tries to change them in the write_settings route.
func tunedPackage(version, settings string) map[string]string {
	return map[string]string{
		"manifest.json": fmt.Sprintf(`{"id":"tfkr/tuned","name":"Tuned","version":%q,"permissions":["hooks:read"],"settings":%s}`, version, settings),
		"index.json":    `{"hooks":["request"],"routes":{"read":{"readonly":true},"typed":{"readonly":true},"hook_saw":{"readonly":true},"write_settings":{}}}`,
		"hooks.lua":     `return { request = function() marasi:state():set("saw", marasi:settings():get("header")) end }`,
		"routes.lua": `
return {
	read = { readonly = true, handler = function(input) return { value = marasi:settings():get(input.key) } end },
	typed = { readonly = true, handler = function()
		local s = marasi:settings()
		return { type(s:get("header")), type(s:get("highlight")), type(s:get("enabled")), type(s:get("mode")) }
	end },
	hook_saw = { readonly = true, handler = function() return { value = marasi:state():get("saw") } end },
	write_settings = function(input)
		local docs = marasi:documents()
		local attempts = {
			create = function() docs:create("marasi.settings", { name = "x", body = { header = "evil" } }) end,
			update = function() docs:update(input.id, { body = { header = "evil" } }) end,
			rename = function() docs:rename(input.id, "evil") end,
			delete = function() docs:delete(input.id) end,
			create_attachment = function() docs:create_attachment(input.id, { filename = "x", data = "x" }) end,
			delete_attachment = function() docs:delete_attachment(input.id, input.id) end,
		}
		local errors = {}
		for name, attempt in pairs(attempts) do
			local ok, err = pcall(attempt)
			errors[name] = ok and "allowed" or tostring(err)
		end
		return errors
	end,
}`,
	}
}

func runTestRequestHook(t *testing.T, lifecycle *ProjectLifecycle, id string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	if err := findExtensionRuntime(lifecycle.proxy, uuid.MustParse(id)).CallRequestHandler(&extensions.Request{Request: request}); err != nil {
		t.Fatalf("running the request hook: %v", err)
	}
}

func readSetting(t *testing.T, server *Server, id, key string) any {
	t.Helper()
	resp := callExtensionFn(t, server, id, "read", fmt.Sprintf(`{"key":%q}`, key))
	if resp.Code != http.StatusOK {
		t.Fatalf("reading setting %s: %d %s", key, resp.Code, resp.Body.String())
	}
	var got struct {
		Value any `json:"value"`
	}
	decodeResponse(t, resp, &got)
	return got.Value
}

func currentSettings(t *testing.T, server *Server, id string) map[string]any {
	t.Helper()
	resp := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /extensions/%s: %d %s", id, resp.Code, resp.Body.String())
	}
	var got struct {
		Settings map[string]any `json:"settings"`
	}
	decodeResponse(t, resp, &got)
	return got.Settings
}

func createSettings(server *Server, id, values string) *httptest.ResponseRecorder {
	return requestControlAPI(server, http.MethodPost, "/documents/extension/"+id, `{"kind":"marasi.settings","name":"Settings","body":`+values+`}`)
}

func saveSettings(t *testing.T, server *Server, id, values string) string {
	t.Helper()
	resp := createSettings(server, id, values)
	if resp.Code != http.StatusOK {
		t.Fatalf("saving settings %s: %d %s", values, resp.Code, resp.Body.String())
	}
	var doc domain.Document
	decodeResponse(t, resp, &doc)
	return doc.ID.String()
}

func assertExtensionRefusal(t *testing.T, resp *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	var got struct{ Error, Message string }
	if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil || resp.Code != status || got.Error != code || !strings.Contains(got.Message, message) {
		t.Fatalf("\nwanted:\n%d %s mentioning %q\ngot:\n%d %s", status, code, message, resp.Code, resp.Body.String())
	}
}

func TestExtensionSettings(t *testing.T) {
	t.Parallel()

	t.Run("should read defaults, then each saved value in both VMs without a reload or losing trust", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, current := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		token := readTestExtension(t, server, id).ExtensionToken

		want := map[string]any{"header": "Authorization", "highlight": 3.0, "enabled": true, "mode": "fast"}
		if got := currentSettings(t, server, id); !maps.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if typed := callExtensionFn(t, server, id, "typed", `{}`); strings.TrimSpace(typed.Body.String()) != `["string","number","boolean","string"]` {
			t.Fatalf("\nwanted:\ndeclared types\ngot:\n%s", typed.Body.String())
		}

		docID := saveSettings(t, server, id, `{"header":"X-Key","enabled":false}`)
		want["header"], want["enabled"] = "X-Key", false
		if got := currentSettings(t, server, id); !maps.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if header, enabled := readSetting(t, server, id, "header"), readSetting(t, server, id, "enabled"); header != "X-Key" || enabled != false {
			t.Fatalf("\nwanted:\nX-Key false\ngot:\n%v %v", header, enabled)
		}
		runTestRequestHook(t, lifecycle, id)
		if saw := callExtensionFn(t, server, id, "hook_saw", `{}`); !strings.Contains(saw.Body.String(), `"X-Key"`) {
			t.Fatalf("\nwanted:\nthe hook reads X-Key\ngot:\n%s", saw.Body.String())
		}

		put := requestControlAPI(server, http.MethodPut, "/documents/extension/"+id+"/"+docID, `{"body":{"header":"X-Other"}}`)
		if put.Code != http.StatusOK || readSetting(t, server, id, "header") != "X-Other" || readSetting(t, server, id, "enabled") != true {
			t.Fatalf("\nwanted:\nX-Other, and enabled reset\ngot:\n%d %s", put.Code, put.Body.String())
		}
		if got := readTestExtension(t, server, id); got.Status != domain.ExtensionStatusEnabled || got.ExtensionToken != token {
			t.Fatalf("\nwanted:\nstill enabled with the same token\ngot:\n%+v", got)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if got := readTestExtension(t, server, id); got.Status != domain.ExtensionStatusEnabled || readSetting(t, server, id, "header") != "X-Other" {
			t.Fatalf("\nwanted:\nenabled with X-Other after reopening\ngot:\n%+v", got)
		}

		deleted := requestControlAPI(server, http.MethodDelete, "/documents/extension/"+id+"/"+docID, "")
		if deleted.Code != http.StatusOK || readSetting(t, server, id, "header") != "Authorization" {
			t.Fatalf("\nwanted:\nthe default after deleting the settings\ngot:\n%d %s", deleted.Code, deleted.Body.String())
		}
	})

	t.Run("should raise on an undeclared key and log it", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		assertExtensionRefusal(t, callExtensionFn(t, server, id, "read", `{"key":"heder"}`), http.StatusBadRequest, "lua_error", `setting "heder" is not declared`)
		if logs := requestControlAPI(server, http.MethodGet, "/extensions/"+id+"/logs", ""); !strings.Contains(logs.Body.String(), "heder") {
			t.Fatalf("\nwanted:\nthe typo in the logs\ngot:\n%s", logs.Body.String())
		}
	})

	t.Run("should refuse client writes that do not fit the manifest", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()

		invalid := []struct{ values, message string }{
			{`{"heder":"x"}`, `"heder" is not declared`},
			{`{"highlight":9}`, `"highlight": must be at most 8`},
			{`{"highlight":"3"}`, `"highlight": must be a number`},
			{`{"enabled":null}`, `"enabled": must be true or false`},
			{`{"mode":"medium"}`, `"mode": must be one of fast, slow`},
			{`["header"]`, "JSON object"},
		}
		for _, tc := range invalid {
			assertExtensionRefusal(t, createSettings(server, id, tc.values), http.StatusBadRequest, "invalid_extension_settings", tc.message)
		}
		docID := saveSettings(t, server, id, `{"highlight":4}`)
		for _, tc := range invalid {
			resp := requestControlAPI(server, http.MethodPut, "/documents/extension/"+id+"/"+docID, `{"body":`+tc.values+`}`)
			assertExtensionRefusal(t, resp, http.StatusBadRequest, "invalid_extension_settings", tc.message)
		}
		assertExtensionRefusal(t, createSettings(server, id, `{"highlight":5}`), http.StatusConflict, "extension_settings_exist", "update it")
		client := requestControlAPI(server, http.MethodPost, "/documents/client/some-app", `{"kind":"marasi.settings","name":"x","body":{}}`)
		assertExtensionRefusal(t, client, http.StatusBadRequest, "invalid_extension_settings", "")
		if got := readSetting(t, server, id, "highlight"); got != 4.0 {
			t.Fatalf("\nwanted:\n4\ngot:\n%v", got)
		}
	})

	t.Run("should save settings for an extension that filled its document quota", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		lifecycle.proxy.Config.Documents.ExtensionMaxCount = 1
		note := `{"kind":"note","name":"n","body":{}}`
		if resp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+id, note); resp.Code != http.StatusOK {
			t.Fatalf("filling the quota: %d %s", resp.Code, resp.Body.String())
		}
		assertExtensionRefusal(t, requestControlAPI(server, http.MethodPost, "/documents/extension/"+id, note), http.StatusRequestEntityTooLarge, "quota_exceeded", "")
		saveSettings(t, server, id, `{"highlight":4}`)
	})

	t.Run("should keep one settings document when clients create it at the same time", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() { createSettings(server, id, fmt.Sprintf(`{"highlight":%d}`, i+1)) })
		}
		wg.Wait()
		resp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+id+"?kind=marasi.settings", "")
		var page domain.DocumentListPage
		decodeResponse(t, resp, &page)
		if len(page.Items) != 1 {
			t.Fatalf("\nwanted:\none settings document\ngot:\n%d", len(page.Items))
		}
	})

	t.Run("should refuse every change to the settings from the extension itself", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		docID := saveSettings(t, server, id, `{"header":"X-Key"}`)

		resp := callExtensionFn(t, server, id, "write_settings", fmt.Sprintf(`{"id":%q}`, docID))
		var got map[string]string
		decodeResponse(t, resp, &got)
		for _, name := range []string{"create", "update", "rename", "delete", "create_attachment", "delete_attachment"} {
			if !strings.Contains(got[name], "only the researcher can change extension settings") {
				t.Errorf("\nwanted:\n%s refused\ngot:\n%q", name, got[name])
			}
		}
		doc := requestControlAPI(server, http.MethodGet, "/documents/extension/"+id+"/"+docID, "")
		if !strings.Contains(doc.Body.String(), `"revision":1`) || !strings.Contains(doc.Body.String(), `"X-Key"`) {
			t.Fatalf("\nwanted:\nthe unchanged document\ngot:\n%s", doc.Body.String())
		}
	})

	t.Run("should approve with settings merged over the saved ones, or approve nothing", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		installed := installTestArchive(t, server, tunedPackage("1.0.0", tunedSettings))
		id := installed.ID.String()
		saveSettings(t, server, id, `{"header":"X-Key","highlight":2}`)
		approve := func(settings string) *httptest.ResponseRecorder {
			return requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/approve", fmt.Sprintf(`{"digest":%q,"settings":%s}`, installed.Digest, settings))
		}

		assertExtensionRefusal(t, approve(`{"header":"X-Evil","highlight":99}`), http.StatusBadRequest, "invalid_extension_settings", `"highlight"`)
		waiting := readTestExtension(t, server, id)
		trust := requestControlAPI(server, http.MethodGet, "/extensions/trust", "")
		if waiting.Status != domain.ExtensionStatusUntrusted || !strings.Contains(trust.Body.String(), `"packages":[]`) || currentSettings(t, server, id)["header"] != "X-Key" {
			t.Fatalf("\nwanted:\nnothing approved or saved\ngot:\n%+v %s", waiting, trust.Body.String())
		}

		resp := approve(`{"highlight":5}`)
		var approved struct {
			Status   domain.ExtensionStatus `json:"status"`
			Settings map[string]any         `json:"settings"`
		}
		decodeResponse(t, resp, &approved)
		if resp.Code != http.StatusOK || approved.Status != domain.ExtensionStatusEnabled || approved.Settings["header"] != "X-Key" || approved.Settings["highlight"] != 5.0 {
			t.Fatalf("\nwanted:\nenabled with X-Key and 5\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if got := readSetting(t, server, id, "highlight"); got != 5.0 {
			t.Fatalf("\nwanted:\n5\ngot:\n%v", got)
		}
		again := approve(`{"highlight":6}`)
		if again.Code != http.StatusOK || readSetting(t, server, id, "highlight") != 6.0 {
			t.Fatalf("\nwanted:\n6 on the running extension\ngot:\n%d %s", again.Code, again.Body.String())
		}
	})

	t.Run("should keep saved values that still fit a changed package and use the new default for the rest", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		saveSettings(t, server, id, `{"header":"X-Key","highlight":7,"enabled":false,"mode":"slow"}`)

		installTestLibraryPackage(t, server, tunedPackage("2.0.0", `[
			{"key":"header","label":"Header","type":"text","default":"Cookie"},
			{"key":"highlight","label":"Colour","type":"number","default":1,"min":1,"max":4},
			{"key":"mode","label":"Mode","type":"boolean","default":true},
			{"key":"enabled","label":"Enabled","type":"boolean","default":true},
			{"key":"added","label":"Added","type":"text","default":"new"}
		]`))
		if resp := requestControlAPI(server, http.MethodPost, "/extensions?replace=true", `{"package_id":"tfkr/tuned"}`); resp.Code != http.StatusOK {
			t.Fatalf("update: %d %s", resp.Code, resp.Body.String())
		}
		want := map[string]any{"header": "X-Key", "highlight": 1.0, "mode": true, "enabled": false, "added": "new"}
		if got := currentSettings(t, server, id); !maps.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if resp := approveInstalledExtension(server, id); resp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", resp.Code, resp.Body.String())
		}
		for key, value := range want {
			if got := readSetting(t, server, id, key); got != value {
				t.Errorf("\nwanted:\n%s = %v\ngot:\n%v", key, value, got)
			}
		}

		installTestLibraryPackage(t, server, tunedPackage("1.0.0", tunedSettings))
		if resp := requestControlAPI(server, http.MethodPost, "/extensions?replace=true", `{"package_id":"tfkr/tuned"}`); resp.Code != http.StatusOK {
			t.Fatalf("replacing with the approved version: %d %s", resp.Code, resp.Body.String())
		}
		want = map[string]any{"header": "X-Key", "highlight": 7.0, "enabled": false, "mode": "slow"}
		if got := readTestExtension(t, server, id); got.Status != domain.ExtensionStatusUntrusted || !maps.Equal(currentSettings(t, server, id), want) {
			t.Fatalf("\nwanted:\nan approved version with saved settings waiting for approval, with %v\ngot:\n%+v %v", want, got, currentSettings(t, server, id))
		}
	})
}
