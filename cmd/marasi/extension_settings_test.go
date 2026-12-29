package main

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	settingsExtID  = "01937d13-9632-7f84-add5-14ec2c2c7f43"
	settingsDocID  = "01937d13-9632-75b1-9e73-c5129b06fa8c"
	settingsDigest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	settingsDetail = `{"id":"` + settingsExtID + `","package_id":"tfkr/tuned","version":"1.0.0","status":"enabled","digest":"` + settingsDigest + `","permissions":[],` +
		`"manifest":{"settings":[` +
		`{"key":"header","label":"Header","type":"text","default":"Authorization"},` +
		`{"key":"highlight","label":"Colour","type":"number","default":3,"min":1,"max":8},` +
		`{"key":"enabled","label":"Enabled","type":"boolean","default":true}]},` +
		`"settings":{"header":"X-\u001b[2JKey","highlight":3,"enabled":true},"settings_token":"` + settingsDocID + `.4"}`
	settingsDocuments = `{"items":[{"id":"` + settingsDocID + `","kind":"marasi.settings","revision":4,"body":{"header":"X-Key","gone":1}}],"next_cursor":null}`
)

// startSettingsAPI answers as an installed extension with settings, whose saved
// settings documents are documents.
func startSettingsAPI(t *testing.T, configDir, documents string) *cannedControlRequest {
	t.Helper()
	return startCannedControlAPIHandler(t, configDir, "settings", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/documents/") {
			io.WriteString(w, documents)
			return
		}
		io.WriteString(w, settingsDetail)
	})
}

func TestExtensionSettingsCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	run := func(configDir string, args ...string) (string, string, error) {
		return runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "settings", "rig"}, args...)...)
	}

	t.Run("should print every setting, one value, or JSON", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startSettingsAPI(t, configDir, settingsDocuments)

		var rows []string
		stdout, stderr, err := run(configDir, "settings", "get", settingsExtID)
		for line := range strings.Lines(stdout) {
			rows = append(rows, strings.Join(strings.Fields(line), " "))
		}
		want := []string{
			"KEY TYPE VALUE DEFAULT",
			`header text "X-\x1b[2JKey" "Authorization"`,
			"highlight number 3 3",
			"enabled boolean true true",
			"KEY TYPE VALUE DEFAULT",
		}
		if err != nil || stderr != "" || !slices.Equal(rows, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q\nstderr %q, error %v", want, rows, stderr, err)
		}
		if stdout, _, err := run(configDir, "settings", "get", settingsExtID, "highlight"); err != nil || stdout != "3\n" {
			t.Fatalf("\nwanted:\n3\ngot:\n%q, error %v", stdout, err)
		}
		if stdout, _, err := run(configDir, "settings", "get", settingsExtID, "--json"); err != nil || stdout != `{"enabled":true,"header":"X-\u001b[2JKey","highlight":3}`+"\n" {
			t.Fatalf("\nwanted:\nthe values as JSON\ngot:\n%q, error %v", stdout, err)
		}
		if _, stderr, err := run(configDir, "settings", "get", settingsExtID, "heder"); err == nil || !strings.Contains(stderr, `"heder" is not declared`) {
			t.Fatalf("\nwanted:\nan undeclared key error\ngot:\n%q, error %v", stderr, err)
		}
	})

	t.Run("should merge changes into the saved document and send its revision", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSettingsAPI(t, configDir, settingsDocuments)

		_, stderr, err := run(configDir, "settings", "set", settingsExtID, "highlight=5", "enabled=false")
		got := sent.snapshot()
		if err != nil || stderr != "rig "+settingsExtID+" settings saved\n" ||
			got.Method != http.MethodPut || got.Path != "/documents/rig/"+settingsExtID+"/"+settingsDocID ||
			got.Header.Get("If-Match") != `"4"` || got.Body != `{"body":{"enabled":false,"header":"X-Key","highlight":5}}` {
			t.Fatalf("\nwanted:\nPUT of the merged values at revision 4\ngot:\n%+v\nstderr %q, error %v", got, stderr, err)
		}

		if _, stderr, err := run(configDir, "settings", "set", settingsExtID, "--reset", "header"); err != nil || sent.snapshot().Body != `{"body":{}}` {
			t.Fatalf("\nwanted:\nheader removed\ngot:\n%q, stderr %q, error %v", sent.snapshot().Body, stderr, err)
		}
	})

	t.Run("should create the document for the first saved setting", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSettingsAPI(t, configDir, `{"items":[],"next_cursor":null}`)
		_, stderr, err := run(configDir, "settings", "set", settingsExtID, "header=a=b")
		got := sent.snapshot()
		if err != nil || got.Method != http.MethodPost || got.Path != "/documents/rig/"+settingsExtID ||
			got.Body != `{"kind":"marasi.settings","name":"Rig settings","body":{"header":"a=b"}}` {
			t.Fatalf("\nwanted:\nPOST of header a=b\ngot:\n%+v\nstderr %q, error %v", got, stderr, err)
		}
	})

	t.Run("should write nothing for a value that does not fit", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSettingsAPI(t, configDir, settingsDocuments)
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"settings", "set", settingsExtID, "highlight=9"}, "must be at most 8"},
			{[]string{"settings", "set", settingsExtID, "highlight=red"}, "must be a number"},
			{[]string{"settings", "set", settingsExtID, "highlight=NaN"}, "must be a number"},
			{[]string{"settings", "set", settingsExtID, "enabled=yes"}, "must be true or false"},
			{[]string{"settings", "set", settingsExtID, "heder=x"}, `"heder" is not declared`},
			{[]string{"settings", "set", settingsExtID, "--reset", "heder"}, `"heder" is not declared`},
			{[]string{"settings", "set", settingsExtID, "header"}, "KEY=VALUE"},
			{[]string{"settings", "set", settingsExtID, "header=x", "header=y"}, "more than once"},
			{[]string{"settings", "set", settingsExtID, "header=x", "--reset", "header"}, "more than once"},
			{[]string{"settings", "set", settingsExtID}, "KEY=VALUE"},
			{[]string{"approve", settingsExtID, "--project-token", "p", "--set", "highlight=9"}, "must be at most 8"},
		} {
			_, stderr, err := run(configDir, tc.args...)
			if err == nil || !strings.Contains(stderr, tc.want) {
				t.Errorf("%v\nwanted:\n%q\ngot:\n%q, error %v", tc.args, tc.want, stderr, err)
			}
		}
		for _, request := range sent.requests() {
			if request.Method != http.MethodGet {
				t.Errorf("\nwanted:\nonly reads\ngot:\n%s %s", request.Method, request.Path)
			}
		}
	})

	t.Run("should show the settings an approval starts with and send the ones it sets", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startSettingsAPI(t, configDir, settingsDocuments)
		_, stderr, err := run(configDir, "approve", settingsExtID, "--project-token", "p", "--set", "highlight=5")
		want := "tfkr/tuned 1.0.0\ndigest: " + settingsDigest + "\npermissions: none\nsettings:\n" +
			`  header: "X-\x1b[2JKey" (default "Authorization")` + "\n" +
			"  highlight: 5 (default 3)\n  enabled: true\nrig " + settingsExtID + " approved\n"
		if err != nil || stderr != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q, error %v", want, stderr, err)
		}
		if got := sent.snapshot(); got.Path != "/rigs/"+settingsExtID+"/approve" || got.Body != `{"digest":"`+settingsDigest+`","settings_token":"`+settingsDocID+`.4","settings":{"highlight":5}}` {
			t.Fatalf("\nwanted:\nan approval with settings_token and highlight 5\ngot:\n%+v", got)
		}
	})
}
