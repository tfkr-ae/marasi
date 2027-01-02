package service

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

// writeRigFolder writes files over the ones in the folder dir, as an agent
// that edits a rig does.
func writeRigFolder(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// rigSource is a rig whose version route answers with version, without the
// index.json that packing generates.
func rigSource(version string) map[string]string {
	files := reviewedPackage("tfkr/loop", version)
	delete(files, "index.json")
	return files
}

// TestMCPRigLoop is the loop that replaces "rig push --watch": edit the
// folder, install it, and call what it does.
func TestMCPRigLoop(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	dir := t.TempDir()
	push := map[string]any{"dir": dir, "replace": true, "approve": true, "project_token": token}

	writeRigFolder(t, dir, rigSource("1.0.0"))
	writeRigFolder(t, dir, map[string]string{"README.md": "not packed"})
	first := mcpCall[rigInstallResult](t, client, "rig_install", push)
	if first.Status != domain.ExtensionStatusEnabled || !first.Development || first.Version != "1.0.0" || first.Warnings != nil {
		t.Fatalf("\nwanted:\n1.0.0 enabled as development with no warnings\ngot:\n%+v", first)
	}
	running := func(t *testing.T, want string) {
		t.Helper()
		got := mcpCall[rigCallOutput](t, client, "rig_call", map[string]any{"id": first.ID, "name": "version", "project_token": token})
		if string(got.Result) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got.Result)
		}
	}
	running(t, `"1.0.0"`)

	// Each step edits the folder that the step before it left.
	t.Run("should hot reload an edit and return what packing warned about", func(t *testing.T) {
		writeRigFolder(t, dir, map[string]string{
			"manifest.json": strings.Replace(rigSource("2.0.0")["manifest.json"], `"name"`, `"permissions":["network"],"name"`, 1),
			"routes.lua":    "local function shout(s)\n  return string.upper(s)\nend\n" + rigSource("2.0.0")["routes.lua"],
		})
		second := mcpCall[rigInstallResult](t, client, "rig_install", push)
		if second.ID != first.ID || second.Version != "2.0.0" || second.Status != domain.ExtensionStatusEnabled || !second.Development {
			t.Fatalf("\nwanted:\n2.0.0 enabled on %s as development\ngot:\n%+v", first.ID, second)
		}
		if len(second.Warnings) != 1 || second.Warnings[0].File != "routes.lua" || second.Warnings[0].Line != 2 {
			t.Fatalf("\nwanted:\none warning at routes.lua:2\ngot:\n%+v", second.Warnings)
		}
		running(t, `"2.0.0"`)
	})

	t.Run("should refuse a folder that does not pack, name the line, and keep the previous version", func(t *testing.T) {
		writeRigFolder(t, dir, map[string]string{"routes.lua": "return {\n  version = = 3\n}\n"})
		if message := client.refuse(t, "rig_install", push, "lua_syntax_error"); !strings.Contains(message, "routes.lua:2") {
			t.Fatalf("\nwanted:\nthe error at routes.lua:2\ngot:\n%s", message)
		}
		result := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"dir": dir})
		if result.Valid || len(result.Errors) != 1 || result.Errors[0].Line != 2 {
			t.Fatalf("\nwanted:\none error on line 2\ngot:\n%+v", result)
		}
		running(t, `"2.0.0"`)
	})

	t.Run("should refuse a version whose Lua fails as it loads, from a folder or an archive, and keep the previous one", func(t *testing.T) {
		broken := rigSource("3.0.0")
		broken["routes.lua"] = "local greeting = marasi:settings()\nreturn {}"
		writeRigFolder(t, dir, broken)
		if message := client.refuse(t, "rig_install", push, "lua_runtime_error"); !strings.Contains(message, "routes.lua:1") {
			t.Fatalf("\nwanted:\nthe error at routes.lua:1\ngot:\n%s", message)
		}
		// Packing evaluates the Lua as loading does, so only an archive that
		// something else packed gets as far as loading.
		broken["index.json"] = `{"hooks":[],"routes":{}}`
		client.refuse(t, "rig_install", map[string]any{"archive": buildExtensionZip(t, broken), "replace": true, "approve": true, "project_token": token}, "lua_error")
		running(t, `"2.0.0"`)
		if got := mcpCall[extensionInstallationDetail](t, client, "rig_get", map[string]any{"id": first.ID}); got.Version != "2.0.0" || !got.Development {
			t.Fatalf("\nwanted:\n2.0.0 still installed as development\ngot:\n%+v", got)
		}
	})

	t.Run("should run the fixed version and read its log", func(t *testing.T) {
		writeRigFolder(t, dir, map[string]string{
			"manifest.json": rigSource("3.0.0")["manifest.json"],
			"routes.lua":    `return { version = function() print("ran") return "3.0.0" end }`,
		})
		client.call(t, "rig_install", push)
		running(t, `"3.0.0"`)
		logs := mcpCall[extensionPackageLogs](t, client, "rig_logs", map[string]any{"id": first.ID, "project_token": token})
		if len(logs.Items) == 0 || logs.Items[len(logs.Items)-1].Text != "ran" {
			t.Fatalf("\nwanted:\nran logged last\ngot:\n%+v", logs.Items)
		}
	})
}

func TestMCPRigInstall(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should install files, an archive or a library package, and wait for approval", func(t *testing.T) {
		files := map[string]any{"assets/icon.png": map[string]any{"encoding": "base64", "content": []byte("\x89PNG\x00")}}
		for name, content := range rigSource("1.0.0") {
			files[name] = strings.ReplaceAll(content, "tfkr/loop", "tfkr/files")
		}
		client.call(t, "rig_library_add", map[string]any{"archive": buildExtensionZip(t, reviewedPackage("tfkr/library", "1.0.0"))})
		for id, source := range map[string]map[string]any{
			"tfkr/files":   {"files": files},
			"tfkr/archive": {"archive": buildExtensionZip(t, reviewedPackage("tfkr/archive", "1.0.0"))},
			"tfkr/library": {"package_id": "tfkr/library"},
		} {
			source["project_token"] = token
			got := mcpCall[rigInstallResult](t, client, "rig_install", source)
			if got.PackageID != id || got.Status != domain.ExtensionStatusUntrusted || got.Development || got.ExtensionToken != "" {
				t.Fatalf("\nwanted:\n%s untrusted\ngot:\n%+v", id, got)
			}
			client.refuse(t, "rig_install", source, "rig_already_installed")
		}
	})

	t.Run("should return the warnings of files too", func(t *testing.T) {
		files := rigSource("1.0.0")
		files["manifest.json"] = strings.ReplaceAll(files["manifest.json"], "tfkr/loop", "tfkr/warned")
		files["lib/shout.lua"] = `return function(s) return string.upper(s) end`
		got := mcpCall[rigInstallResult](t, client, "rig_install", map[string]any{"files": files, "project_token": token})
		if len(got.Warnings) != 1 || got.Warnings[0].File != "lib/shout.lua" {
			t.Fatalf("\nwanted:\na warning about lib/shout.lua\ngot:\n%+v", got.Warnings)
		}
	})

	t.Run("should refuse anything but one source, and a folder that cannot be read", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "file")
		writeRigFolder(t, dir, map[string]string{"file": ""})
		for _, source := range []map[string]any{
			{},
			{"dir": dir, "files": map[string]string{}},
			{"package_id": "tfkr/loop", "archive": []byte("x")},
			{"dir": "relative"},
			{"dir": filepath.Join(dir, "missing")},
			{"dir": file},
			{"files": map[string]any{"routes.lua": 1}},
			{"files": map[string]any{"assets/a.png": map[string]any{"encoding": "base64", "content": "not base64!"}}},
		} {
			for _, tool := range []string{"rig_install", "rig_validate"} {
				source["project_token"] = token
				if tool == "rig_validate" {
					if source["package_id"] != nil {
						continue
					}
					delete(source, "project_token")
				}
				code := "invalid_arguments"
				if files, ok := source["files"].(map[string]any); ok && files["assets/a.png"] != nil {
					code = "bad_request"
				}
				client.refuse(t, tool, source, code)
			}
		}
		client.refuse(t, "rig_install", map[string]any{"files": map[string]string{}, "project_token": token}, "empty_package")
	})

	t.Run("should report a link in the folder instead of following it", func(t *testing.T) {
		dir := t.TempDir()
		writeRigFolder(t, dir, rigSource("1.0.0"))
		if err := os.Mkdir(filepath.Join(dir, "assets"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dir, "manifest.json"), filepath.Join(dir, "assets", "link.json")); err != nil {
			t.Skip(err)
		}
		result := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"dir": dir})
		if result.Valid || len(result.Errors) != 1 || result.Errors[0].File != "assets/link.json" {
			t.Fatalf("\nwanted:\nassets/link.json refused\ngot:\n%+v", result)
		}
	})

	t.Run("should validate files, an archive or a folder without installing", func(t *testing.T) {
		dir := t.TempDir()
		writeRigFolder(t, dir, rigSource("1.0.0"))
		packed := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"dir": dir})
		archive := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"archive": buildExtensionZip(t, reviewedPackage("tfkr/loop", "1.0.0"))})
		files := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"files": rigSource("1.0.0")})
		for _, result := range []domain.ExtensionValidationResult{packed, archive, files} {
			if !result.Valid || result.Manifest == nil || result.Manifest.ID != "tfkr/loop" || result.Index == nil || !result.Index.Routes["version"].ReadOnly {
				t.Fatalf("\nwanted:\na valid tfkr/loop with its version route\ngot:\n%+v", result)
			}
		}
		if bad := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"archive": []byte("no zip")}); bad.Valid || bad.Errors[0].Code != "invalid_rig_archive" {
			t.Fatalf("\nwanted:\ninvalid_rig_archive\ngot:\n%+v", bad)
		}
		list := mcpCall[extensionInstallationList](t, client, "rig_list", nil)
		if slices.ContainsFunc(list.Items, func(item extensionInstallationSummary) bool { return item.PackageID == "tfkr/loop" }) {
			t.Fatalf("\nwanted:\nno tfkr/loop installed\ngot:\n%+v", list.Items)
		}
	})

	t.Run("should refuse approve for a library package and a stale rig_token", func(t *testing.T) {
		client.refuse(t, "rig_install", map[string]any{"package_id": "tfkr/library", "replace": true, "approve": true, "project_token": token}, "bad_request")
		client.refuse(t, "rig_install", map[string]any{"package_id": "tfkr/library", "replace": true, "rig_token": "stale", "project_token": token}, "rig_changed")
	})
}

func TestMCPRigLifecycle(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	files := map[string]any{
		"manifest.json": `{"id":"tfkr/life","name":"Life","version":"1.0.0","permissions":["scope:read"],` +
			`"settings":[{"key":"greeting","label":"Greeting","type":"text","default":"hi"},{"key":"times","label":"Times","type":"number","default":2,"min":1}],` +
			`"actions":[{"id":"greet","label":"Greet","on":"project","route":"echo"}],"secrets":[{"key":"API_KEY","label":"Key"}],"clients":{"app":{"entry":"assets/index.html"}},"min_api_level":1}`,
		"routes.lua": `return {
  echo = function(input) return input end,
  greeting = function() return marasi:settings():get("greeting") end,
  refuse = function() marasi.error("no_such_thing", "nothing here", 404) end,
}`,
		"assets/index.html": "<b>&</b>",
		"assets/a b/p.png":  map[string]any{"encoding": "base64", "content": []byte("\x89PNG\x00")},
	}
	installed := mcpCall[rigInstallResult](t, client, "rig_install", map[string]any{"files": files, "project_token": token})
	id := installed.ID
	with := func(fields map[string]any) map[string]any {
		fields["id"], fields["project_token"] = id, token
		return fields
	}

	t.Run("should run nothing until the reviewed digest is approved, with its settings", func(t *testing.T) {
		client.refuse(t, "rig_call", with(map[string]any{"name": "echo"}), "rig_untrusted")
		client.refuse(t, "rig_approve", with(map[string]any{"digest": strings.Repeat("0", 64)}), "rig_changed")
		client.refuse(t, "rig_approve", with(map[string]any{"digest": installed.Digest, "settings": map[string]any{"times": 0}}), "invalid_rig_settings")
		client.refuse(t, "rig_approve", with(map[string]any{"digest": installed.Digest, "settings_token": "stale.0"}), "rig_settings_changed")
		got := mcpCall[extensionInstallationDetail](t, client, "rig_approve", with(map[string]any{
			"digest": installed.Digest, "settings_token": installed.SettingsToken, "settings": map[string]any{"greeting": "ahoy"},
		}))
		if got.Status != domain.ExtensionStatusEnabled || got.Settings["greeting"] != "ahoy" || got.ExtensionToken == "" {
			t.Fatalf("\nwanted:\nenabled with its token and greeting ahoy\ngot:\n%+v", got)
		}
	})
	rigToken := mcpCall[extensionInstallationDetail](t, client, "rig_get", with(map[string]any{})).ExtensionToken

	t.Run("should pass any input to a route and return any JSON value", func(t *testing.T) {
		for _, input := range []string{`{"id":"clash","a":[1,"<&>"]}`, `[1,2]`, `"text"`, `7`, `true`, `null`} {
			got := mcpCall[rigCallOutput](t, client, "rig_call", with(map[string]any{"name": "echo", "input": json.RawMessage(input), "rig_token": rigToken}))
			if !sameJSON(t, got.Result, []byte(input)) {
				t.Errorf("\nwanted:\n%s\ngot:\n%s", input, got.Result)
			}
		}
		if got := mcpCall[rigCallOutput](t, client, "rig_call", with(map[string]any{"name": "greeting"})); string(got.Result) != `"ahoy"` {
			t.Fatalf("\nwanted:\nahoy\ngot:\n%s", got.Result)
		}
		if message := client.refuse(t, "rig_call", with(map[string]any{"name": "refuse"}), "no_such_thing"); message != "nothing here" {
			t.Fatalf("\nwanted:\nnothing here\ngot:\n%s", message)
		}
		client.refuse(t, "rig_call", with(map[string]any{"name": "missing"}), "function_not_found")
	})

	t.Run("should read the files, archive and assets, and send the files back", func(t *testing.T) {
		source := mcpCall[extensionFilesResponse](t, client, "rig_files", with(map[string]any{"rig_token": rigToken}))
		if source.Files["assets/index.html"] != "<b>&</b>" || source.Digest != installed.Digest {
			t.Fatalf("\nwanted:\nthe page as text\ngot:\n%+v", source)
		}
		valid := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"files": source.Files})
		if !valid.Valid || valid.Digest != installed.Digest {
			t.Fatalf("\nwanted:\nthe same package, %s\ngot:\n%+v", installed.Digest, valid)
		}
		archive := mcpCall[fileContent](t, client, "rig_archive_download", with(map[string]any{}))
		if archive.Filename != "tfkr-life.marasi-rig" || archive.MimeType != "application/zip" {
			t.Fatalf("\nwanted:\ntfkr-life.marasi-rig\ngot:\n%s %s", archive.Filename, archive.MimeType)
		}
		if again := mcpCall[domain.ExtensionValidationResult](t, client, "rig_validate", map[string]any{"archive": archive.Content}); again.Digest != installed.Digest {
			t.Fatalf("\nwanted:\n%s\ngot:\n%+v", installed.Digest, again)
		}
		asset := mcpCall[fileContent](t, client, "rig_asset_download", with(map[string]any{"path": "a b/p.png"}))
		if asset.Filename != "p.png" || string(asset.Content) != "\x89PNG\x00" {
			t.Fatalf("\nwanted:\np.png\ngot:\n%+v", asset)
		}
		saved := filepath.Join(t.TempDir(), "life.marasi-rig")
		client.call(t, "rig_archive_download", with(map[string]any{"save_to": saved}))
		if got, err := os.ReadFile(saved); err != nil || string(got) != string(archive.Content) {
			t.Fatalf("\nwanted:\nthe archive at %s\ngot:\n%d bytes, %v", saved, len(got), err)
		}
		client.refuse(t, "rig_asset_download", with(map[string]any{"path": "missing.png"}), "not_found")
	})

	t.Run("should copy the installed rig to the library, include it, trust it and keep its secrets", func(t *testing.T) {
		client.refuse(t, "rig_library_add", map[string]any{}, "invalid_arguments")
		client.refuse(t, "rig_library_add", map[string]any{"installation_id": id, "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "rig_library_add", map[string]any{"installation_id": id, "rig_token": "stale"}, "rig_changed")
		added := mcpCall[localstore.LibraryPackage](t, client, "rig_library_add", map[string]any{"installation_id": id, "rig_token": rigToken, "project_token": token})
		if added.PackageID != "tfkr/life" || added.Digest != installed.Digest || added.AutoInclude {
			t.Fatalf("\nwanted:\ntfkr/life in the library\ngot:\n%+v", added)
		}
		pkg := map[string]any{"author": "tfkr", "slug": "life"}
		included := mcpCall[localstore.LibraryPackage](t, client, "rig_library_auto_include", map[string]any{"author": "tfkr", "slug": "life", "auto_include": true})
		if got := mcpCall[localstore.LibraryPackage](t, client, "rig_library_get", pkg); !included.AutoInclude || !got.AutoInclude {
			t.Fatalf("\nwanted:\nauto_include on\ngot:\n%+v", got)
		}
		if list := mcpCall[extensionLibraryListResponse](t, client, "rig_library_list", nil); len(list.Items) != 1 {
			t.Fatalf("\nwanted:\n1 package\ngot:\n%+v", list.Items)
		}

		secret := map[string]any{"author": "tfkr", "slug": "life", "key": "API_KEY"}
		if set := client.call(t, "rig_secret_set", changed(secret, "value", "hunter2")); strings.Contains(string(set), "hunter2") {
			t.Fatalf("\nwanted:\nthe key without its value\ngot:\n%s", set)
		}
		if list := mcpCall[extensionSecretListResponse](t, client, "rig_secret_list", pkg); len(list.Items) != 1 || list.Items[0].Key != "API_KEY" {
			t.Fatalf("\nwanted:\nAPI_KEY\ngot:\n%+v", list.Items)
		}
		client.call(t, "rig_secret_remove", secret)
		client.refuse(t, "rig_secret_remove", secret, "not_found")
		client.call(t, "rig_library_remove", pkg)
		client.refuse(t, "rig_library_get", pkg, "not_found")
	})

	t.Run("should disable, enable, revoke and remove", func(t *testing.T) {
		client.refuse(t, "rig_disable", with(map[string]any{"rig_token": "stale"}), "rig_changed")
		if got := mcpCall[extensionInstallationDetail](t, client, "rig_disable", with(map[string]any{"rig_token": rigToken})); got.Status != domain.ExtensionStatusDisabled {
			t.Fatalf("\nwanted:\ndisabled\ngot:\n%s", got.Status)
		}
		client.refuse(t, "rig_call", with(map[string]any{"name": "echo"}), "rig_disabled")
		if got := mcpCall[extensionInstallationDetail](t, client, "rig_enable", with(map[string]any{})); got.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled\ngot:\n%s", got.Status)
		}
		if trust := mcpCall[extensionTrustListResponse](t, client, "rig_trust_list", nil); len(trust.Packages) != 1 || trust.Packages[0].Digest != installed.Digest {
			t.Fatalf("\nwanted:\n%s trusted\ngot:\n%+v", installed.Digest, trust)
		}
		client.refuse(t, "rig_trust_revoke", map[string]any{"digest": installed.Digest}, "invalid_arguments")
		client.refuse(t, "rig_trust_revoke", map[string]any{"digest": installed.Digest, "project_token": "stale.0"}, "project_changed")
		if got := mcpCall[extensionInstallationDetail](t, client, "rig_get", with(map[string]any{})); got.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nstill enabled\ngot:\n%s", got.Status)
		}
		client.call(t, "rig_trust_revoke", map[string]any{"digest": installed.Digest, "project_token": token})
		if got := mcpCall[extensionInstallationDetail](t, client, "rig_get", with(map[string]any{})); got.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted\ngot:\n%s", got.Status)
		}
		client.refuse(t, "rig_trust_revoke", map[string]any{"digest": "short", "project_token": token}, "invalid_package_digest")
		unknown := "/rigs/trust/" + strings.Repeat("0", 64)
		if got := requestControlAPIWithHeaders(server, http.MethodDelete, unknown, "", map[string]string{projectTokenHeader: "stale.0"}); got.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\nthe route to ignore a client's token and answer 404\ngot:\n%d %s", got.Code, got.Body)
		}
		if got := mcpCall[extensionInstallationSummary](t, client, "rig_remove", with(map[string]any{})); got.State != domain.ExtensionStateRemoved {
			t.Fatalf("\nwanted:\nremoved\ngot:\n%+v", got)
		}
		back := mcpCall[rigInstallResult](t, client, "rig_install", map[string]any{"files": files, "reattach_from": id, "project_token": token})
		if back.ID != id || back.Settings["greeting"] != "ahoy" {
			t.Fatalf("\nwanted:\n%s with its saved greeting\ngot:\n%+v", id, back)
		}
		client.call(t, "rig_remove", with(map[string]any{"delete_data": true}))
		client.refuse(t, "rig_get", with(map[string]any{}), "not_found")
	})

	t.Run("should require the open project's token to change a rig", func(t *testing.T) {
		for name, fields := range map[string]map[string]any{
			"rig_install": {"files": rigSource("1.0.0")},
			"rig_approve": {"id": id, "digest": installed.Digest},
			"rig_enable":  {"id": id},
			"rig_disable": {"id": id},
			"rig_call":    {"id": id, "name": "echo"},
			"rig_remove":  {"id": id},
		} {
			client.refuse(t, name, fields, "invalid_arguments")
			fields["project_token"] = "stale.0"
			client.refuse(t, name, fields, "project_changed")
		}
		client.refuse(t, "rig_list", map[string]any{"project_token": "stale.0"}, "project_changed")
		client.refuse(t, "rig_logs", map[string]any{"id": uuid.New()}, "not_found")
	})
}

func TestMCPRigAPI(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)

	t.Run("should list the names, each of which it finds", func(t *testing.T) {
		names := mcpCall[rigAPIResult](t, client, "rig_api", nil).Names
		if names == nil || !slices.Contains(names.Hooks, "request") || !slices.Contains(names.Libraries["marasi.strings"], "upper") || !slices.Contains(names.Types["traffic"], "set_metadata") || len(names.Standard["base"]) == 0 {
			t.Fatalf("\nwanted:\nhooks, libraries, types and standard Lua\ngot:\n%+v", names)
		}
		find := slices.Concat(names.Hooks, names.Events, names.Globals, []string{"hooks", "actions", "events"})
		for _, group := range []map[string][]string{names.Libraries, names.Types} {
			for owner, members := range group {
				find = append(find, owner)
				for _, member := range members {
					find = append(find, owner+":"+member)
				}
			}
		}
		for _, name := range find {
			if got := mcpCall[rigAPIResult](t, client, "rig_api", map[string]any{"name": name}); got.Entry == nil || got.Names != nil {
				t.Errorf("\nwanted:\nthe entry %s\ngot:\n%+v", name, got)
			}
		}
	})

	t.Run("should return one entry and refuse an unknown name", func(t *testing.T) {
		got := mcpCall[rigAPIResult](t, client, "rig_api", map[string]any{"name": "marasi.strings.upper"}).Entry
		if got.Name != "marasi.strings:upper" || got.Kind != "function" || !strings.HasPrefix(got.Signature, "(") {
			t.Fatalf("\nwanted:\nthe function marasi.strings:upper with its signature\ngot:\n%+v", got)
		}
		client.refuse(t, "rig_api", map[string]any{"name": "marasi.nothing"}, "not_found")
	})

	t.Run("should return the whole contract", func(t *testing.T) {
		got := mcpCall[extensionContractResponse](t, client, "rig_contract", nil)
		if got.APILevel != APILevel || len(got.Permissions) != 14 || len(got.LuaAPI.Libraries) == 0 {
			t.Fatalf("\nwanted:\nAPI level %d with 14 permissions and the Lua API\ngot:\n%d, %d", APILevel, got.APILevel, len(got.Permissions))
		}
		wp := mcpCall[rigAPIResult](t, client, "rig_api", map[string]any{"name": "waypoints"}).Entry
		if wp.Name != "waypoints" || wp.Kind != "type" || len(wp.Entries) != 7 {
			t.Fatalf("\nwanted:\nwaypoints type with 7 methods\ngot:\n%+v", wp)
		}
		ws := mcpCall[rigAPIResult](t, client, "rig_api", map[string]any{"name": "websocket"}).Entry
		if ws.Name != "websocket" || ws.Kind != "type" || len(ws.Entries) != 5 {
			t.Fatalf("\nwanted:\nwebsocket type with 5 methods\ngot:\n%+v", ws)
		}
		st := mcpCall[rigAPIResult](t, client, "rig_api", map[string]any{"name": "streams"}).Entry
		if st.Name != "streams" || st.Kind != "type" || len(st.Entries) != 2 {
			t.Fatalf("\nwanted:\nstreams type with 2 methods\ngot:\n%+v", st)
		}
		badge := mcpCall[rigAPIResult](t, client, "rig_api", map[string]any{"name": "badge"}).Entry
		if badge.Name != "badge" || badge.Kind != "event" || !strings.Contains(badge.Signature, "count?: integer") {
			t.Fatalf("\nwanted:\nbadge reserved event entry\ngot:\n%+v", badge)
		}
		if len(got.ReservedEvents) != 2 || got.ReservedEvents[0].Name != "notify" || got.ReservedEvents[1].Name != "badge" {
			t.Fatalf("\nwanted:\nnotify and badge in rig_contract reserved_events\ngot:\n%+v", got.ReservedEvents)
		}
	})
}
