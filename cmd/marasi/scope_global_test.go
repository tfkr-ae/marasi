package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestScopeGlobalCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	const id = "0b6f5f7c-3c43-4b39-9a8e-0d0f1c2a3b4c"
	global := `{"id":"` + id + `","action":"exclude","scheme":"","host":"noise\\.test","port":"","path":"","enabled":true,"note":"noise"}` + "\n"

	t.Run("should list the globals as a table", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		body := `{"items":[` + strings.TrimSpace(global) + `,{"id":"7d0c1e2f-0000-4000-8000-000000000001","action":"include","scheme":"https","host":"target\\.test","port":"443","path":"/api.*","enabled":false,"note":"","builtin":true}]}` + "\n"
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "global", "list")
		request := sent.snapshot()
		if err != nil || request.Method != http.MethodGet || request.Path != "/scope/globals" || request.Body != "" {
			t.Fatalf("\nwanted:\nGET /scope/globals\ngot:\n%s %s %q, error %v", request.Method, request.Path, request.Body, err)
		}
		want := "ID                                    ACTION   ENABLED  BUILTIN  SCHEME  HOST          PORT  PATH    NOTE\n" +
			id + "  exclude  true     false    -       noise\\.test   -     -       noise\n" +
			"7d0c1e2f-0000-4000-8000-000000000001  include  false    true     https   target\\.test  443   /api.*  \n" +
			"ID                                    ACTION   ENABLED  BUILTIN  SCHEME  HOST          PORT  PATH    NOTE\n"
		if stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", want, stdout, stderr)
		}

		configDir = serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "global", "list")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nthe response on stdout\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	tests := []struct {
		name, method, path, body, confirmed string
		args                                []string
	}{
		{"should add a global with only the given patterns", http.MethodPost, "/scope/globals", `{"action":"exclude","host":"noise\\.test","note":"noise"}`, "global scope rule " + id + " added\n",
			[]string{"scope", "global", "add", "exclude", "--host", `noise\.test`, "--note", "noise"}},
		{"should add a disabled global", http.MethodPost, "/scope/globals", `{"action":"include","enabled":false}`, "global scope rule " + id + " added\n",
			[]string{"scope", "global", "add", "include", "--disabled"}},
		{"should update only the given fields", http.MethodPost, "/scope/globals/" + id, `{"action":"include","enabled":false,"path":""}`, "global scope rule " + id + " updated\n",
			[]string{"scope", "global", "update", id, "--path", "", "--action", "include", "--disable"}},
		{"should remove a global", http.MethodDelete, "/scope/globals/" + id, "", "global scope rule " + id + " removed\n",
			[]string{"scope", "global", "remove", id}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, global)
			stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)...)
			request := sent.snapshot()
			if err != nil || stdout != "" || stderr != test.confirmed || request.Method != test.method || request.Path != test.path || request.Body != test.body {
				t.Fatalf("\nwanted:\n%s %s %s, stderr %q\ngot:\n%s %s %s, stdout %q, stderr %q, error %v", test.method, test.path, test.body, test.confirmed, request.Method, request.Path, request.Body, stdout, stderr, err)
			}

			configDir = serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusOK, global)
			stdout, stderr, err = runMarasi(binary, append([]string{"--json", "--config-dir", configDir, "--instance", "work"}, test.args...)...)
			if err != nil || stdout != global || stderr != "" {
				t.Fatalf("\nwanted:\nthe response on stdout\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
			}
		})
	}

	t.Run("should refuse bad invocations before dialing", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, global)
		for _, args := range [][]string{
			{"scope", "global", "add"},
			{"scope", "global", "add", "maybe"},
			{"scope", "global", "update", id},
			{"scope", "global", "update", id, "--enable", "--disable"},
			{"scope", "global", "remove"},
			{"scope", "global", "list", "extra"},
			{"scope", "global", "reset", "extra"},
		} {
			stdout, _, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, args...)...)
			if err == nil || stdout != "" || len(sent.requests()) != 0 {
				t.Fatalf("\nwanted:\ninvalid invocation before dialing\ngot:\nargs %v, stdout %q, error %v, requests %#v", args, stdout, err, sent.requests())
			}
		}
	})

	t.Run("should reset the built-ins and confirm, or print the globals with --json", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		body := `{"items":[` + strings.TrimSpace(global) + `]}` + "\n"
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "global", "reset")
		request := sent.snapshot()
		if err != nil || stdout != "" || stderr != "built-in global scope rules reset\n" || request.Method != http.MethodPost || request.Path != "/scope/globals/reset" || request.Body != "" {
			t.Fatalf("\nwanted:\nPOST /scope/globals/reset and a confirmation on stderr\ngot:\n%s %s %q, stdout %q, stderr %q, error %v", request.Method, request.Path, request.Body, stdout, stderr, err)
		}

		configDir = serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "global", "reset")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nthe response on stdout\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should report an unknown global", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusNotFound, `{"error":"global_scope_rule_not_found"}`)
		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "global", "remove", id)
		assertJSONCommandError(t, stdout, stderr, err, "removing global scope rule: global_scope_rule_not_found")
	})

	t.Run("should mark an orphaned copy and a built-in's copy in the scope list", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"enabled":true,"default":"in","rules":[{"id":1,"action":"exclude","scheme":"","host":"a","port":"","path":"","enabled":true,"note":"","owner":"global","owner_id":"`+id+`","orphaned":true,"builtin":false},{"id":2,"action":"exclude","scheme":"","host":"b","port":"","path":"","enabled":true,"note":"","owner":"global","owner_id":"x","orphaned":false,"builtin":false},{"id":3,"action":"exclude","scheme":"","host":"c","port":"","path":"","enabled":true,"note":"","owner":"global","owner_id":"y","orphaned":false,"builtin":true},{"id":4,"action":"exclude","scheme":"","host":"d","port":"","path":"","enabled":true,"note":"","owner":"global","owner_id":"z","orphaned":true,"builtin":true}]}`+"\n")
		stdout, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "list")
		for _, want := range []string{
			"1   exclude  global (orphaned)            true",
			"2   exclude  global                       true",
			"3   exclude  global (built-in)            true",
			"4   exclude  global (built-in, orphaned)  true",
		} {
			if err != nil || !strings.Contains(stdout, want) {
				t.Fatalf("\nwanted:\na line %q\ngot:\nstdout %q, error %v", want, stdout, err)
			}
		}
	})

	t.Run("should print full help for each command", func(t *testing.T) {
		for _, test := range []struct {
			args []string
			want string
		}{
			{[]string{"scope", "global", "--help"}, "Every project opened"},
			{[]string{"scope", "global", "list", "--help"}, `"items"`},
			{[]string{"scope", "global", "add", "--help"}, "must match the whole of"},
			{[]string{"scope", "global", "update", "--help"}, "keeps its enabled state"},
			{[]string{"scope", "global", "remove", "--help"}, "orphaned"},
			{[]string{"scope", "global", "reset", "--help"}, "shipped state"},
			{[]string{"scope", "global", "--help"}, "built-in"},
			{[]string{"scope", "global", "--help"}, "scope.globals.updated"},
			{[]string{"scope", "list", "--help"}, `"orphaned"`},
			{[]string{"scope", "list", "--help"}, `"builtin"`},
			{[]string{"scope", "global", "list", "--help"}, `"builtin"`},
		} {
			stdout, stderr, err := runMarasi(binary, test.args...)
			if err != nil || stderr != "" || !strings.Contains(stdout, test.want) {
				t.Fatalf("%v\nwanted:\nhelp containing %q\ngot:\nstdout %q, stderr %q, error %v", test.args, test.want, stdout, stderr, err)
			}
		}
	})
}
