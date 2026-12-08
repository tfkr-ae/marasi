package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestScopeCheckCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should post the positional URL unchanged to the selected instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		body := `{"in_scope":false,"tested_url":"https://example.com/path?q=1","rule":{"id":4,"action":"exclude","scheme":"","host":"example\\.com","port":"","path":"","enabled":true,"note":"","owner":"project"},"scope_enabled":false}` + "\n"
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		input := "  example.com/path?q=1  "

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "check", input)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		request := sent.snapshot()
		if request.Method != http.MethodPost || request.Path != "/scope/check" || request.Body != `{"url":"  example.com/path?q=1  "}` || request.ContentType != "application/json" {
			t.Fatalf("\nwanted:\nPOST /scope/check with the unmodified URL and application/json\ngot:\n%s %s with body %q and content type %q", request.Method, request.Path, request.Body, request.ContentType)
		}
		want := "tested_url: https://example.com/path?q=1\nin_scope: false\nrule: 4 (exclude, project)\nscope_enabled: false\n"
		if stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", want, stdout, stderr)
		}
	})

	t.Run("should omit rule lines when the rule is null", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "default", http.StatusOK, `{"in_scope":true,"tested_url":"https://example.com","rule":null,"scope_enabled":true}`+"\n")

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "scope", "check", "https://example.com")
		want := "tested_url: https://example.com\nin_scope: true\nscope_enabled: true\n"
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should pass the response through unchanged in JSON mode before or after the subcommand", func(t *testing.T) {
		body := " {\n  \"in_scope\": false, \"tested_url\": \"https://example.com\",\n  \"rule\": null, \"scope_enabled\": false\n} \n"
		for index, args := range [][]string{
			{"--json", "scope", "check", "https://example.com"},
			{"scope", "check", "https://example.com", "--json"},
		} {
			configDir := serviceConfigDir(t)
			name := []string{"json-before", "json-after"}[index]
			startCannedControlAPI(t, configDir, name, http.StatusOK, body)
			commandArgs := append([]string{"--config-dir", configDir, "--instance", name}, args...)

			stdout, stderr, err := runMarasi(binary, commandArgs...)
			if err != nil || stdout != body || stderr != "" {
				t.Fatalf("\n%v wanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", args, body, stdout, stderr, err)
			}
		}
	})

	t.Run("should fail without dialing when scope has no subcommand", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{}`)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope")
		if err == nil || stderr != "" || !strings.Contains(stdout, "Available Commands:") || !strings.Contains(stdout, "marasi scope [command]") || len(sent.requests()) != 0 {
			t.Fatalf("\nwanted:\nhelp before dialing\ngot:\nstdout %q, stderr %q, error %v, requests %#v", stdout, stderr, err, sent.requests())
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope")
		assertJSONCommandError(t, stdout, stderr, err, "marasi scope: choose check, default, disable, enable, exclude, global, include, list, or rule")
		if len(sent.requests()) != 0 {
			t.Fatalf("\nwanted:\nno requests\ngot:\n%#v", sent.requests())
		}
	})

	t.Run("should reject wrong positional counts and --url before dialing", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{}`)
		for _, args := range [][]string{
			{"scope", "check"},
			{"scope", "check", "https://example.com", "extra"},
			{"scope", "check", "--url", "https://example.com"},
		} {
			commandArgs := append([]string{"--config-dir", configDir, "--instance", "work"}, args...)
			stdout, _, err := runMarasi(binary, commandArgs...)
			if err == nil || stdout != "" || len(sent.requests()) != 0 {
				t.Fatalf("\nwanted:\ninvalid invocation before dialing\ngot:\nargs %v, stdout %q, error %v, requests %#v", args, stdout, err, sent.requests())
			}
		}
	})

	t.Run("should report API errors in human and JSON modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"bad_request"}`)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "check", "invalid")
		if err == nil || stdout != "" || !strings.Contains(stderr, "checking scope: bad_request") {
			t.Fatalf("\nwanted:\nAPI error on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "check", "invalid")
		assertJSONCommandError(t, stdout, stderr, err, "checking scope: bad_request")
	})

	t.Run("should report a missing instance without printing a result", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "missing", "scope", "check", "https://example.com")
		if err == nil || stdout != "" || !strings.Contains(stderr, "instance missing is not running") {
			t.Fatalf("\nwanted:\nmissing instance error on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "missing", "scope", "check", "https://example.com")
		assertJSONCommandError(t, stdout, stderr, err, "instance missing is not running")
	})

	t.Run("should print readable command help", func(t *testing.T) {
		stdout, stderr, err := runMarasi(binary, "scope", "check", "--help")
		if err != nil || stderr != "" || !strings.Contains(stdout, "Check whether a URL is in scope") || !strings.Contains(stdout, "Usage:") {
			t.Fatalf("\nwanted:\nreadable scope check help\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})
}

func TestScopeListCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	body := `{"enabled":true,"default":"out","rules":[{"id":1,"action":"include","scheme":"","host":"(.*\\.)?alpha\\.example","port":"","path":"","enabled":true,"note":"target","owner":"project"},{"id":3,"action":"exclude","scheme":"https","host":"alpha\\.example","port":"443","path":"/logout.*","enabled":false,"note":"","owner":"project"}]}` + "\n"

	t.Run("should get the rule list and print the default policy and a rule table", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "list")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		request := sent.snapshot()
		if request.Method != http.MethodGet || request.Path != "/scope" || request.Body != "" {
			t.Fatalf("\nwanted:\nGET /scope with no body\ngot:\n%s %s with body %q", request.Method, request.Path, request.Body)
		}
		want := "enabled: true\ndefault: out\n" +
			"ID  ACTION   OWNER    ENABLED  SCHEME  HOST                   PORT  PATH       NOTE\n" +
			"1   include  project  true     -       (.*\\.)?alpha\\.example  -     -          target\n" +
			"3   exclude  project  false    https   alpha\\.example         443   /logout.*  \n" +
			"ID  ACTION   OWNER    ENABLED  SCHEME  HOST                   PORT  PATH       NOTE\n"
		if stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", want, stdout, stderr)
		}
	})

	t.Run("should print only the switch and the default policy when there are no rules", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "default", http.StatusOK, `{"enabled":false,"default":"in","rules":[]}`+"\n")

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "scope", "list")
		want := "enabled: false\ndefault: in\n"
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should pass the response through unchanged in JSON mode", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "list", "--json")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", body, stdout, stderr, err)
		}
	})

	t.Run("should reject positional arguments before dialing", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "list", "extra")
		if err == nil || stdout != "" || len(sent.requests()) != 0 {
			t.Fatalf("\nwanted:\ninvalid invocation before dialing\ngot:\nstdout %q, error %v, requests %#v", stdout, err, sent.requests())
		}
	})

	t.Run("should report API errors in human and JSON modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusNotFound, `{"error":"not_found"}`)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "list")
		if err == nil || stdout != "" || !strings.Contains(stderr, "listing scope rules: not_found") {
			t.Fatalf("\nwanted:\nAPI error on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "list")
		assertJSONCommandError(t, stdout, stderr, err, "listing scope rules: not_found")
	})
}

func TestScopeWriteCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	rule := `{"id":7,"action":"exclude","scheme":"","host":"target\\.com","port":"","path":"/logout.*","enabled":true,"note":"keeps the session","owner":"project"}` + "\n"
	scopeBody := `{"enabled":true,"default":"out","rules":[]}` + "\n"

	tests := []struct {
		name      string
		args      []string
		response  string
		method    string
		path      string
		body      string
		confirmed string
	}{
		{"should add a rule with only the given patterns", []string{"scope", "rule", "add", "exclude", "--host", `target\.com`, "--path", "/logout.*", "--note", "keeps the session"}, rule,
			http.MethodPost, "/scope/rules", `{"action":"exclude","host":"target\\.com","note":"keeps the session","path":"/logout.*"}`, "scope rule 7 added\n"},
		{"should add a disabled rule", []string{"scope", "rule", "add", "include", "--disabled"}, rule,
			http.MethodPost, "/scope/rules", `{"action":"include","enabled":false}`, "scope rule 7 added\n"},
		{"should update only the given fields and clear an empty pattern", []string{"scope", "rule", "update", "7", "--path", "", "--action", "include", "--disable"}, rule,
			http.MethodPost, "/scope/rules/7", `{"action":"include","enabled":false,"path":""}`, "scope rule 7 updated\n"},
		{"should enable a rule", []string{"scope", "rule", "update", "7", "--enable"}, rule,
			http.MethodPost, "/scope/rules/7", `{"enabled":true}`, "scope rule 7 updated\n"},
		{"should remove a rule", []string{"scope", "rule", "remove", "7"}, rule,
			http.MethodDelete, "/scope/rules/7", "", "scope rule 7 removed\n"},
		{"should set the default policy", []string{"scope", "default", "out"}, scopeBody,
			http.MethodPost, "/scope/default", `{"default":"out"}`, "default policy set to out\n"},
		{"should switch scope on", []string{"scope", "enable"}, scopeBody,
			http.MethodPost, "/scope/enabled", `{"enabled":true}`, "scope switched on\n"},
		{"should switch scope off", []string{"scope", "disable"}, scopeBody,
			http.MethodPost, "/scope/enabled", `{"enabled":false}`, "scope switched off\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, test.response)
			stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)...)
			request := sent.snapshot()
			if err != nil || stdout != "" || stderr != test.confirmed || request.Method != test.method || request.Path != test.path || request.Body != test.body {
				t.Fatalf("\nwanted:\n%s %s %s, stderr %q\ngot:\n%s %s %s, stdout %q, stderr %q, error %v", test.method, test.path, test.body, test.confirmed, request.Method, request.Path, request.Body, stdout, stderr, err)
			}

			configDir = serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusOK, test.response)
			stdout, stderr, err = runMarasi(binary, append([]string{"--json", "--config-dir", configDir, "--instance", "work"}, test.args...)...)
			if err != nil || stdout != test.response || stderr != "" {
				t.Fatalf("\nwanted:\nthe response on stdout\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
			}
		})
	}

	t.Run("should refuse bad invocations before dialing", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, rule)
		for _, args := range [][]string{
			{"scope", "rule", "add"},
			{"scope", "rule", "update", "7"},
			{"scope", "rule", "update", "seven", "--enable"},
			{"scope", "rule", "update", "7", "--enable", "--disable"},
			{"scope", "rule", "remove"},
			{"scope", "default", "maybe"},
			{"scope", "enable", "extra"},
		} {
			stdout, _, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, args...)...)
			if err == nil || stdout != "" || len(sent.requests()) != 0 {
				t.Fatalf("\nwanted:\ninvalid invocation before dialing\ngot:\nargs %v, stdout %q, error %v, requests %#v", args, stdout, err, sent.requests())
			}
		}
	})

	t.Run("should report a refused pattern with its reason", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"invalid_scope_rule","message":"invalid scope rule: host pattern: error parsing regexp: missing closing ): `+"`(`"+`","patterns":[{"part":"host","message":"error parsing regexp: missing closing ): `+"`(`"+`","position":0}]}`)
		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "rule", "add", "include", "--host", "(")
		assertJSONCommandError(t, stdout, stderr, err, "adding scope rule: invalid_scope_rule: invalid scope rule: host pattern: error parsing regexp: missing closing ): `(`")
	})

	t.Run("should print full help for each command", func(t *testing.T) {
		for _, test := range []struct {
			args []string
			want string
		}{
			{[]string{"scope", "--help"}, "survives reopening the project"},
			{[]string{"scope", "rule", "add", "--help"}, "must match the whole of"},
			{[]string{"scope", "rule", "update", "--help"}, "Only the flags given change"},
			{[]string{"scope", "rule", "remove", "--help"}, "--disable"},
			{[]string{"scope", "default", "--help"}, "A new project starts in"},
			{[]string{"scope", "enable", "--help"}, "A new project starts with scope on"},
			{[]string{"scope", "disable", "--help"}, "every request is in scope"},
			{[]string{"scope", "list", "--help"}, `"owner"`},
			{[]string{"scope", "check", "--help"}, "lowest id"},
		} {
			stdout, stderr, err := runMarasi(binary, test.args...)
			if err != nil || stderr != "" || !strings.Contains(stdout, test.want) {
				t.Fatalf("%v\nwanted:\nhelp containing %q\ngot:\nstdout %q, stderr %q, error %v", test.args, test.want, stdout, stderr, err)
			}
		}
	})
}
