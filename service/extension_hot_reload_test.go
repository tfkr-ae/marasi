package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func pushApproved(t *testing.T, server *Server, files map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return requestControlAPIBytes(server, http.MethodPost, "/extensions?replace=true&approve=true", buildExtensionZip(t, files), map[string]string{"Content-Type": "application/zip"})
}

func TestExtensionInstallApprove(t *testing.T) {
	t.Parallel()

	t.Run("should install and replace already running, with one event each", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		events := connectServiceEvents(t, server)

		first := decodeReplacement(t, pushApproved(t, server, permittedPackage("tfkr/live", "1.0.0", `["scope:read"]`)))
		id := first.ID.String()
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
		saveExtensionDocument(t, server, id)
		second := decodeReplacement(t, pushApproved(t, server, permittedPackage("tfkr/live", "2.0.0", `["scope:read","network"]`)))
		if second.ID != first.ID || second.Version != "2.0.0" || second.Status != domain.ExtensionStatusEnabled || strings.Join(second.GrantedPermissions, ",") != "network,scope:read" {
			t.Fatalf("\nwanted:\n2.0.0 running on %s with network and scope:read\ngot:\n%+v", first.ID, second)
		}
		assertReplacedPermissions(t, second.ReplacedPermissions, "scope:read")
		assertExtensionRoute(t, server, id, http.StatusOK, "2.0.0")
		requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":false}`)

		for _, want := range []struct{ name, version, status string }{
			{"extension.added", "1.0.0", "enabled"},
			{"document.created", "", ""},
			{"extension.updated", "2.0.0", "enabled"},
			{"extension.enabled", "2.0.0", "disabled"},
		} {
			event := nextHTTPServiceEvent(t, events)
			data := string(event.data)
			if event.name != want.name || (want.version != "" && (!strings.Contains(data, `"version":"`+want.version+`"`) || !strings.Contains(data, `"status":"`+want.status+`"`))) {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%s %s", want, event.name, data)
			}
		}
	})

	t.Run("should stay approved with its saved data after reopening the project", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		path := canonicalProjectPath(t, filepath.Join(dir, "live.marasi"))
		if err := lifecycle.Open(context.Background(), path); err != nil {
			t.Fatal(err)
		}
		id := decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "1.0.0"))).ID.String()
		saveExtensionDocument(t, server, id)
		decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "2.0.0")))
		for _, next := range []string{canonicalProjectPath(t, filepath.Join(dir, "other.marasi")), path} {
			if err := lifecycle.Open(context.Background(), next); err != nil {
				t.Fatal(err)
			}
		}
		assertExtensionRoute(t, server, id, http.StatusOK, "2.0.0")
	})

	t.Run("should mark a version as development until it is installed any other way", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		path := canonicalProjectPath(t, filepath.Join(dir, "live.marasi"))
		if err := lifecycle.Open(context.Background(), path); err != nil {
			t.Fatal(err)
		}
		v1, v2 := reviewedPackage("tfkr/live", "1.0.0"), reviewedPackage("tfkr/live", "2.0.0")
		installTestLibraryPackage(t, server, v2)
		id := decodeReplacement(t, pushApproved(t, server, v1)).ID.String()
		assertMarked := func(want bool) {
			t.Helper()
			detail := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "").Body.String()
			list := requestControlAPI(server, http.MethodGet, "/extensions", "").Body.String()
			for _, body := range []string{detail, list} {
				if strings.Contains(body, `"development":true`) != want || strings.Contains(body, `"development"`) != want {
					t.Fatalf("\nwanted:\ndevelopment %v, and absent when false\ngot:\n%s", want, body)
				}
			}
		}
		assertMarked(true)
		fromLibrary := func() *httptest.ResponseRecorder {
			return requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/live","replace":true}`)
		}

		for _, step := range []struct {
			name  string
			send  func() *httptest.ResponseRecorder
			want  bool
			event bool
		}{
			{"another watched push", func() *httptest.ResponseRecorder { return pushApproved(t, server, v2) }, true, true},
			{"the same watched push", func() *httptest.ResponseRecorder { return pushApproved(t, server, v2) }, true, false},
			{"the same bytes from the library", fromLibrary, false, true},
			{"the same bytes from the library again", fromLibrary, false, false},
			{"the same bytes from a watch", func() *httptest.ResponseRecorder { return pushApproved(t, server, v2) }, true, true},
			{"a one-off push", func() *httptest.ResponseRecorder { return uploadReplacement(t, server, v1) }, false, true},
			{"a watched push", func() *httptest.ResponseRecorder { return pushApproved(t, server, v1) }, true, true},
			{"a library update", fromLibrary, false, true},
			{"a last watched push", func() *httptest.ResponseRecorder { return pushApproved(t, server, v1) }, true, true},
		} {
			events := connectServiceEvents(t, server)
			if got := decodeReplacement(t, step.send()); got.Development != step.want {
				t.Fatalf("\n%s wanted:\ndevelopment %v\ngot:\n%+v", step.name, step.want, got)
			}
			assertMarked(step.want)
			// Turning it off sends an event of its own, so a missing one shows.
			requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":false}`)
			event := nextHTTPServiceEvent(t, events)
			if (event.name == "extension.updated") != step.event || strings.Contains(string(event.data), `"development":true`) != step.want {
				t.Fatalf("\n%s wanted:\nextension.updated %v with development %v\ngot:\n%s %s", step.name, step.event, step.want, event.name, event.data)
			}
			requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":true}`)
		}

		for _, next := range []string{canonicalProjectPath(t, filepath.Join(dir, "other.marasi")), path} {
			if err := lifecycle.Open(context.Background(), next); err != nil {
				t.Fatal(err)
			}
		}
		assertMarked(true)

		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/extensions/"+id, ""), http.StatusOK)
		assertMarked(false)
	})

	t.Run("should keep the mark of the running version when a push does not load", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/live", "1.0.0")).ID.String()
		broken := reviewedPackage("tfkr/live", "2.0.0")
		broken["routes.lua"] = `error("boom")`
		requireStatus(t, pushApproved(t, server, broken), http.StatusBadRequest)
		if got := decodeReplacement(t, requestControlAPI(server, http.MethodGet, "/extensions/"+id, "")); got.Development {
			t.Fatalf("\nwanted:\nno development mark\ngot:\n%+v", got)
		}
	})

	t.Run("should start an installed digest that still waits for approval", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, permittedPackage("tfkr/live", "1.0.0", `["scope:read"]`)).ID.String()
		saveExtensionDocument(t, server, id)
		next := permittedPackage("tfkr/live", "2.0.0", `["network"]`)
		decodeReplacement(t, uploadReplacement(t, server, next))

		got := decodeReplacement(t, pushApproved(t, server, next))
		if got.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled\ngot:\n%+v", got)
		}
		assertReplacedPermissions(t, got.ReplacedPermissions, "scope:read")
		assertExtensionRoute(t, server, id, http.StatusOK, "2.0.0")
	})

	t.Run("should replace a disabled extension without turning it on", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/live", "1.0.0")).ID.String()
		requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":false}`)

		broken := reviewedPackage("tfkr/live", "2.0.0")
		broken["routes.lua"] = `error("boom")`
		if resp := pushApproved(t, server, broken); resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for a version that does not load\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if got := decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "2.0.0"))); got.Version != "2.0.0" || got.Status != domain.ExtensionStatusDisabled {
			t.Fatalf("\nwanted:\n2.0.0 disabled\ngot:\n%+v", got)
		}
		requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":true}`)
		assertExtensionRoute(t, server, id, http.StatusOK, "2.0.0")
	})

	t.Run("should report a version that does not load and keep the running one", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		id := decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "1.0.0"))).ID.String()
		before := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "").Body.String()
		trusted := requestControlAPI(server, http.MethodGet, "/extensions/trust", "").Body.String()
		events := connectServiceEvents(t, server)

		raises := reviewedPackage("tfkr/live", "2.0.0")
		raises["routes.lua"] = `error("boom")`
		mismatch := reviewedPackage("tfkr/live", "2.0.0")
		mismatch["index.json"] = `{"hooks":[],"routes":{"other":{}}}`
		hooks := reviewedPackage("tfkr/live", "2.0.0")
		hooks["index.json"] = `{"hooks":["request"],"routes":{"version":{"readonly":true}}}`
		hooks["hooks.lua"] = `return { request = function() end }`
		invalid := reviewedPackage("tfkr/live", "2.0.0")
		invalid["manifest.json"] = `{"id":"tfkr/live"}`
		for _, tc := range []struct {
			files      map[string]string
			code, text string
		}{
			{raises, "lua_error", "boom"},
			{mismatch, "index_mismatch", "index.json"},
			{hooks, "invalid_extension_manifest", "hooks:read"},
			{invalid, "invalid_extension_manifest", "name"},
		} {
			resp := pushApproved(t, server, tc.files)
			if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), `"`+tc.code+`"`) || !strings.Contains(resp.Body.String(), tc.text) {
				t.Errorf("\nwanted:\n400 %s with %q\ngot:\n%d %s", tc.code, tc.text, resp.Code, resp.Body.String())
			}
		}
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
		if after := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "").Body.String(); after != before {
			t.Errorf("\nwanted:\n%s\ngot:\n%s", before, after)
		}
		if after := requestControlAPI(server, http.MethodGet, "/extensions/trust", "").Body.String(); after != trusted {
			t.Errorf("\nwanted:\n%s\ngot:\n%s", trusted, after)
		}

		decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "3.0.0")))
		assertExtensionRoute(t, server, id, http.StatusOK, "3.0.0")
		if event := nextHTTPServiceEvent(t, events); event.name != "extension.updated" || !strings.Contains(string(event.data), `"3.0.0"`) {
			t.Fatalf("\nwanted:\nno event before 3.0.0\ngot:\n%s %s", event.name, event.data)
		}
	})

	t.Run("should give each version the settings it declares and keep the saved values", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		version := func(version, key, settings string) map[string]string {
			files := reviewedPackage("tfkr/live", version)
			files["manifest.json"] = strings.Replace(files["manifest.json"], `"name"`, `"settings":`+settings+`,"name"`, 1)
			files["routes.lua"] = `return { version = { readonly = true, handler = function() return marasi:settings():get("` + key + `") end } }`
			return files
		}
		const colour = `{"key":"colour","label":"Colour","type":"text","default":"red"}`
		const shape = `{"key":"shape","label":"Shape","type":"text","default":"round"}`
		plain := reviewedPackage("tfkr/live", "0.1.0")
		id := decodeReplacement(t, pushApproved(t, server, plain)).ID.String()

		decodeReplacement(t, pushApproved(t, server, version("1.0.0", "colour", `[`+colour+`]`)))
		assertExtensionRoute(t, server, id, http.StatusOK, `"red"`)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/documents/extension/"+id, `{"kind":"`+domain.ExtensionSettingsDocumentKind+`","name":"settings","body":{"colour":"blue"}}`), http.StatusOK)
		assertExtensionRoute(t, server, id, http.StatusOK, `"blue"`)

		broken := version("2.0.0", "shape", `[`+shape+`]`)
		broken["routes.lua"] = `error("boom")`
		if resp := pushApproved(t, server, broken); resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		assertExtensionRoute(t, server, id, http.StatusOK, `"blue"`)

		decodeReplacement(t, pushApproved(t, server, version("2.0.0", "shape", `[`+shape+`]`)))
		assertExtensionRoute(t, server, id, http.StatusOK, `"round"`)

		// A version without settings in between does not lose the saved value.
		decodeReplacement(t, pushApproved(t, server, plain))
		decodeReplacement(t, pushApproved(t, server, version("3.0.0", "colour", `[`+colour+`,`+shape+`]`)))
		assertExtensionRoute(t, server, id, http.StatusOK, `"blue"`)

		// Nor does an unapproved one, whose saved settings were never loaded.
		decodeReplacement(t, uploadReplacement(t, server, version("4.0.0", "colour", `[`+colour+`]`)))
		decodeReplacement(t, pushApproved(t, server, version("4.0.0", "colour", `[`+colour+`]`)))
		assertExtensionRoute(t, server, id, http.StatusOK, `"blue"`)
	})

	t.Run("should install nothing when a first version does not load", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		files := reviewedPackage("tfkr/live", "1.0.0")
		files["routes.lua"] = `error("boom")`
		if resp := pushApproved(t, server, files); resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if list := requestControlAPI(server, http.MethodGet, "/extensions", "").Body.String(); strings.Contains(list, "tfkr/live") {
			t.Fatalf("\nwanted:\nnothing installed\ngot:\n%s", list)
		}
	})

	t.Run("should refuse approve for a library package and for saved data to reattach", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		installTestLibraryPackage(t, server, reviewedPackage("tfkr/live", "1.0.0"))
		id := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/live", "1.0.0")).ID.String()
		requestControlAPI(server, http.MethodDelete, "/extensions/"+id, "")
		archive := buildExtensionZip(t, reviewedPackage("tfkr/live", "2.0.0"))
		zipType := map[string]string{"Content-Type": "application/zip"}
		for name, resp := range map[string]*httptest.ResponseRecorder{
			"library package":        requestControlAPI(server, http.MethodPost, "/extensions?approve=true", `{"package_id":"tfkr/live"}`),
			"library replacement":    requestControlAPI(server, http.MethodPost, "/extensions?approve=true", `{"package_id":"tfkr/live","replace":true}`),
			"approve in the body":    requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/live","approve":true}`),
			"without a content type": requestControlAPIBytes(server, http.MethodPost, "/extensions?approve=true", []byte(`{"package_id":"tfkr/live"}`), nil),
			"saved data to reattach": requestControlAPIBytes(server, http.MethodPost, "/extensions?approve=true&reattach_from="+id, archive, zipType),
			"approve not a boolean":  requestControlAPIBytes(server, http.MethodPost, "/extensions?approve=yes", archive, zipType),
		} {
			if resp.Code != http.StatusBadRequest {
				t.Errorf("\n%s wanted:\n400\ngot:\n%d %s", name, resp.Code, resp.Body.String())
			}
		}
		if got := readTestExtension(t, server, id); got.Status != domain.ExtensionStatusRemoved {
			t.Errorf("\nwanted:\nstill removed\ngot:\n%+v", got)
		}
	})
}
