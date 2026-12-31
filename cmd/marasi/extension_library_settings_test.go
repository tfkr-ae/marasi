package main

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	librarySettingsToken = "01937d13-9632-75b1-9e73-c5129b06fa8c.2"
	librarySettingsPkg   = `{"package_id":"tfkr/tuned","version":"1.0.0","digest":"` + settingsDigest + `","auto_include":false,` +
		`"manifest":{"id":"tfkr/tuned","name":"Tuned","version":"1.0.0","settings":[` +
		`{"key":"header","label":"Header","type":"text","default":"Authorization"},` +
		`{"key":"highlight","label":"Colour","type":"number","default":3,"min":1,"max":8},` +
		`{"key":"enabled","label":"Enabled","type":"boolean","default":true}]}}`
	librarySettingsBody = `{"package_id":"tfkr/tuned","settings":{"header":"X-Global","highlight":3,"enabled":true},` +
		`"overrides":{"header":"X-Global"},"settings_token":"` + librarySettingsToken + `","updated_at":"2026-12-31T15:00:00Z"}`
)

func startLibrarySettingsAPI(t *testing.T, configDir, settingsJSON string) *cannedControlRequest {
	t.Helper()
	return startCannedControlAPIHandler(t, configDir, "libsettings", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/rigs/library/tfkr/tuned" {
			_, _ = io.WriteString(w, librarySettingsPkg)
			return
		}
		_, _ = io.WriteString(w, settingsJSON)
	})
}

func TestExtensionLibrarySettingsCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	run := func(configDir string, args ...string) (string, string, error) {
		return runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "libsettings", "rig", "library", "settings"}, args...)...)
	}

	t.Run("should print every setting with source, one value, or JSON", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startLibrarySettingsAPI(t, configDir, librarySettingsBody)

		var rows []string
		stdout, stderr, err := run(configDir, "get", "tfkr/tuned")
		for line := range strings.Lines(stdout) {
			rows = append(rows, strings.Join(strings.Fields(line), " "))
		}
		want := []string{
			"KEY TYPE VALUE DEFAULT SOURCE",
			`header text "X-Global" "Authorization" global`,
			"highlight number 3 3 default",
			"enabled boolean true true default",
			"KEY TYPE VALUE DEFAULT SOURCE",
		}
		if err != nil || stderr != "" || !slices.Equal(rows, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q\nstderr %q, error %v", want, rows, stderr, err)
		}
		if stdout, _, err := run(configDir, "get", "tfkr/tuned", "header"); err != nil || stdout != "X-Global\n" {
			t.Fatalf("\nwanted:\nX-Global\ngot:\n%q, error %v", stdout, err)
		}
		if stdout, _, err := run(configDir, "get", "tfkr/tuned", "--json"); err != nil || !strings.Contains(stdout, `"settings_token":"`+librarySettingsToken+`"`) || !strings.Contains(stdout, `"overrides":{"header":"X-Global"}`) {
			t.Fatalf("\nwanted:\nfull settings JSON\ngot:\n%q, error %v", stdout, err)
		}
		if _, stderr, err := run(configDir, "get", "tfkr/tuned", "unknown"); err == nil || !strings.Contains(stderr, `"unknown" is not declared`) {
			t.Fatalf("\nwanted:\nundeclared key error\ngot:\n%q, error %v", stderr, err)
		}
	})

	t.Run("should merge changes into overrides and send If-Match token", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startLibrarySettingsAPI(t, configDir, librarySettingsBody)

		_, stderr, err := run(configDir, "set", "tfkr/tuned", "highlight=5", "enabled=false")
		got := sent.snapshot()
		if err != nil || stderr != "rig tfkr/tuned library settings saved\n" ||
			got.Method != http.MethodPut || got.Path != "/rigs/library/tfkr/tuned/settings" ||
			got.Header.Get("If-Match") != `"`+librarySettingsToken+`"` ||
			got.Body != `{"settings":{"enabled":false,"header":"X-Global","highlight":5}}` {
			t.Fatalf("\nwanted:\nPUT merged overrides with If-Match\ngot:\n%+v\nstderr %q, error %v", got, stderr, err)
		}

		_, stderr, err = run(configDir, "set", "tfkr/tuned", "--reset", "header")
		got = sent.snapshot()
		if err != nil || stderr != "rig tfkr/tuned library settings saved\n" || got.Body != `{"settings":{}}` {
			t.Fatalf("\nwanted:\nPUT empty overrides after --reset header\ngot:\n%+v stderr %q, error %v", got, stderr, err)
		}
	})

	t.Run("should reset one key or all keys with optional --if-match", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startLibrarySettingsAPI(t, configDir, librarySettingsBody)

		_, stderr, err := run(configDir, "reset", "tfkr/tuned", "header", "--if-match", librarySettingsToken)
		got := sent.snapshot()
		if err != nil || stderr != "rig tfkr/tuned library setting header reset\n" ||
			got.Method != http.MethodDelete || got.Path != "/rigs/library/tfkr/tuned/settings/header" ||
			got.Header.Get("If-Match") != `"`+librarySettingsToken+`"` {
			t.Fatalf("\nwanted:\nDELETE /rigs/library/tfkr/tuned/settings/header with If-Match\ngot:\n%+v stderr %q err %v", got, stderr, err)
		}

		_, stderr, err = run(configDir, "reset", "tfkr/tuned")
		got = sent.snapshot()
		if err != nil || stderr != "rig tfkr/tuned library settings reset\n" ||
			got.Method != http.MethodDelete || got.Path != "/rigs/library/tfkr/tuned/settings" ||
			got.Header.Get("If-Match") != "" {
			t.Fatalf("\nwanted:\nDELETE /rigs/library/tfkr/tuned/settings without If-Match\ngot:\n%+v stderr %q err %v", got, stderr, err)
		}
	})

	t.Run("should reject invalid values without sending a write request", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startLibrarySettingsAPI(t, configDir, librarySettingsBody)
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"set", "tfkr/tuned", "highlight=9"}, "must be at most 8"},
			{[]string{"set", "tfkr/tuned", "enabled=yes"}, "must be true or false"},
			{[]string{"set", "tfkr/tuned", "unknown=x"}, `"unknown" is not declared`},
			{[]string{"set", "tfkr/tuned", "--reset", "unknown"}, `"unknown" is not declared`},
			{[]string{"set", "tfkr/tuned", "header=x", "--reset", "header"}, "more than once"},
			{[]string{"set", "tfkr/tuned"}, "KEY=VALUE"},
		} {
			_, stderr, err := run(configDir, tc.args...)
			if err == nil || !strings.Contains(stderr, tc.want) {
				t.Errorf("%v\nwanted:\n%q\ngot:\n%q, error %v", tc.args, tc.want, stderr, err)
			}
		}
		for _, req := range sent.requests() {
			if req.Method != http.MethodGet {
				t.Errorf("\nwanted:\nonly GET requests\ngot:\n%s %s", req.Method, req.Path)
			}
		}
	})
}
