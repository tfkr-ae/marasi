package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestScopeIncludeExcludeCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	changed := `{"tested_url":"https://target.com/admin","status":"out","in_scope":false,` +
		`"deleted":{"id":3,"action":"include","scheme":"","host":"target\\.com","port":"","path":"/admin(/.*)?","enabled":true,"note":"","owner":"project"},` +
		`"added":{"id":4,"action":"exclude","scheme":"","host":"target\\.com","port":"","path":"/admin(/.*)?","enabled":true,"note":"","owner":"project"},` +
		`"enabled":null,"blocked_by":null}` + "\n"
	blocked := `{"tested_url":"https://target.com/","status":"in","in_scope":false,"deleted":null,` +
		`"added":{"id":5,"action":"include","scheme":"","host":"target\\.com","port":"","path":"","enabled":true,"note":"","owner":"project"},` +
		`"enabled":null,` +
		`"blocked_by":{"id":2,"action":"exclude","scheme":"https","host":"(.*\\.)?target\\.com","port":"","path":"","enabled":true,"note":"","owner":"global","owner_id":"9"}}` + "\n"
	unchanged := `{"tested_url":"https://target.com/a","status":"in","in_scope":true,"deleted":null,"added":null,` +
		`"enabled":{"id":6,"action":"include","scheme":"","host":"target\\.com","port":"","path":"/a(/.*)?","enabled":true,"note":"","owner":"project"},"blocked_by":null}` + "\n"

	for _, test := range []struct {
		name     string
		args     []string
		response string
		body     string
		want     string
	}{
		{"should put a URL out of scope and print what changed", []string{"scope", "exclude", "https://target.com/admin"}, changed,
			`{"status":"out","url":"https://target.com/admin"}`,
			"tested_url: https://target.com/admin\nin_scope: false\n" +
				"deleted: rule 3 (include, project) host=target\\.com path=/admin(/.*)?\n" +
				"added: rule 4 (exclude, project) host=target\\.com path=/admin(/.*)?\n"},
		{"should put a URL in scope and name the rule that blocks it", []string{"scope", "include", "target.com"}, blocked,
			`{"status":"in","url":"target.com"}`,
			"tested_url: https://target.com/\nin_scope: false\n" +
				"added: rule 5 (include, project) host=target\\.com\n" +
				"blocked_by: rule 2 (exclude, global 9) scheme=https host=(.*\\.)?target\\.com\n"},
		{"should print an enabled rule", []string{"scope", "include", "https://target.com/a"}, unchanged,
			`{"status":"in","url":"https://target.com/a"}`,
			"tested_url: https://target.com/a\nin_scope: true\n" +
				"enabled: rule 6 (include, project) host=target\\.com path=/a(/.*)?\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, test.response)
			stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)...)
			request := sent.snapshot()
			if err != nil || stdout != test.want || stderr != "" || request.Method != http.MethodPost || request.Path != "/scope/url" || request.Body != test.body {
				t.Fatalf("\nwanted:\nPOST /scope/url %s\n%s\ngot:\n%s %s %s\nstdout %q, stderr %q, error %v", test.body, test.want, request.Method, request.Path, request.Body, stdout, stderr, err)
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
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, changed)
		for _, args := range [][]string{
			{"scope", "include"},
			{"scope", "exclude", "https://a.test", "https://b.test"},
		} {
			stdout, _, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, args...)...)
			if err == nil || stdout != "" || len(sent.requests()) != 0 {
				t.Fatalf("\nwanted:\ninvalid invocation before dialing\ngot:\nargs %v, stdout %q, error %v, requests %#v", args, stdout, err, sent.requests())
			}
		}
	})

	t.Run("should report API errors in human and JSON modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"bad_request"}`)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "scope", "include", " ")
		if err == nil || stdout != "" || !strings.Contains(stderr, "putting a URL in scope: bad_request") {
			t.Fatalf("\nwanted:\nAPI error on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "scope", "exclude", " ")
		assertJSONCommandError(t, stdout, stderr, err, "putting a URL out of scope: bad_request")
	})

	t.Run("should print full help for both commands", func(t *testing.T) {
		for _, test := range []struct {
			args []string
			want []string
		}{
			{[]string{"scope", "include", "--help"}, []string{"blocked_by", "everything below it", "never edits or deletes a global", "--json"}},
			{[]string{"scope", "exclude", "--help"}, []string{"blocked_by", "everything below it", "never edits or deletes a global", "--json"}},
		} {
			stdout, stderr, err := runMarasi(binary, test.args...)
			for _, want := range test.want {
				if err != nil || stderr != "" || !strings.Contains(stdout, want) {
					t.Fatalf("%v\nwanted:\nhelp containing %q\ngot:\nstdout %q, stderr %q, error %v", test.args, want, stdout, stderr, err)
				}
			}
		}
	})
}
