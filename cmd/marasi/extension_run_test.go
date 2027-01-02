package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	runExtensionID = "01937d13-9632-7f84-add5-14ec2c2c7f43"
	runFirstID     = "01937d13-9632-75b1-9e73-c5129b06fa8c"
	runSecondID    = "01937d13-9632-7aa2-8f3e-3b1f0c9d2e11"
)

// startExtensionActionAPI answers a read with an extension that declares one
// action for each target, and any route call with status and result.
func startExtensionActionAPI(t *testing.T, configDir string, status int, result string) *cannedControlRequest {
	t.Helper()
	return startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"id":"`+runExtensionID+`","package_id":"tfkr/alpha","status":"enabled","rig_token":"token-1","manifest":{"actions":[`+
				`{"id":"mark","label":"Mark","on":"pair","route":"mark_pairs"},`+
				`{"id":"retest","label":"Retest","on":"finding","route":"retest"},`+
				`{"id":"cover","label":"Cover","on":"test_case","route":"cover"},`+
				`{"id":"wipe","label":"Wipe","on":"pair","route":"wipe","confirm":true},`+
				`{"id":"rebuild","label":"Rebuild","on":"project","route":"rebuild","confirm":true},`+
				`{"id":"overview","label":"Overview","on":"project","route":"overview"}]}}`)
			return
		}
		w.WriteHeader(status)
		io.WriteString(w, result)
	})
}

func TestExtensionRunCommand(t *testing.T) {
	t.Parallel()
	binary := buildMarasi(t)

	t.Run("should send the action's input to its route and refuse a package that changed", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startExtensionActionAPI(t, configDir, http.StatusOK, `{}`)
		for _, test := range []struct {
			args        []string
			route, body string
		}{
			{[]string{"mark", runFirstID, runSecondID}, "mark_pairs", `{"type":"pair","ids":["` + runFirstID + `","` + runSecondID + `"]}`},
			{[]string{"retest", strings.ToUpper(runFirstID)}, "retest", `{"type":"finding","ids":["` + runFirstID + `"]}`},
			{[]string{"cover", runFirstID}, "cover", `{"type":"test_case","ids":["` + runFirstID + `"]}`},
			{[]string{"overview"}, "overview", `{"type":"project"}`},
			{[]string{"wipe", runFirstID, "--yes"}, "wipe", `{"type":"pair","ids":["` + runFirstID + `"]}`},
		} {
			_, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work", "rig", "run", runExtensionID}, test.args...)...)
			got := sent.snapshot()
			if err != nil || got.Method != http.MethodPost || got.Path != "/rigs/"+runExtensionID+"/fn/"+test.route || got.Body != test.body || got.Header.Get("X-Marasi-Rig-Token") != "token-1" {
				t.Errorf("%v\nwanted:\nPOST fn/%s %s with the extension token\ngot:\n%s %s %s token %q stderr %q err %v",
					test.args, test.route, test.body, got.Method, got.Path, got.Body, got.Header.Get("X-Marasi-Rig-Token"), stderr, err)
			}
		}
	})

	t.Run("should print the message and what the result would open", func(t *testing.T) {
		for _, test := range []struct{ name, result, stdout, stderr string }{
			{"pair", `{"message":"Done","open":{"type":"pair","id":"` + runFirstID + `"}}`, "Done\nopen: pair " + runFirstID + "\n", ""},
			{"finding", `{"open":{"type":"finding","id":"` + runFirstID + `"}}`, "open: finding " + runFirstID + "\n", ""},
			{"test case", `{"open":{"type":"test_case","id":"` + runFirstID + `"}}`, "open: test_case " + runFirstID + "\n", ""},
			{"launchpad", `{"open":{"type":"launchpad","id":"` + runFirstID + `"}}`, "open: launchpad " + runFirstID + "\n", ""},
			{"query", `{"open":{"type":"query","query":"highlight = 3"}}`, "open: query highlight = 3\n", ""},
			{"interface", `{"message":"Done","open":{"type":"interface"}}`, "Done\nopen: interface\n", ""},
			{"interface with focus", `{"open":{"type":"interface","focus":"entry-42"}}`, "open: interface entry-42\n", ""},
			{"interface focus terminal escape", `{"open":{"type":"interface","focus":"a\u001b[2Jb"}}`, "open: interface a\ufffd[2Jb\n", ""},
			{"interface rejects extra id", `{"message":"Done","open":{"type":"interface","id":"` + runFirstID + `"}}`, "Done\n", ""},
			{"web address", `{"message":"Done","open":{"type":"url","url":"https://marasi.app"}}`, "Done\n", ""},
			{"text open", `{"message":"Done","open":"settings"}`, "Done\n", ""},
			{"terminal escape", `{"message":"one\ntwo\u001b[2J"}`, "one\ntwo\ufffd[2J\n", ""},
			{"nothing", `[]`, "", "action mark finished\n"},
		} {
			t.Run("should handle "+test.name, func(t *testing.T) {
				configDir := serviceConfigDir(t)
				startExtensionActionAPI(t, configDir, http.StatusOK, test.result)
				args := []string{"--config-dir", configDir, "--instance", "work", "rig", "run", runExtensionID, "mark", runFirstID}
				stdout, stderr, err := runMarasi(binary, args...)
				if err != nil || stdout != test.stdout || stderr != test.stderr {
					t.Errorf("\nwanted:\nstdout %q stderr %q\ngot:\nstdout %q stderr %q err %v", test.stdout, test.stderr, stdout, stderr, err)
				}
				stdout, stderr, err = runMarasi(binary, append(args, "--json")...)
				if err != nil || stdout != test.result || stderr != "" {
					t.Errorf("\nwanted:\nthe route's result %q\ngot:\nstdout %q stderr %q err %v", test.result, stdout, stderr, err)
				}
			})
		}
	})

	t.Run("should run nothing for an action it cannot run as asked", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startExtensionActionAPI(t, configDir, http.StatusOK, `{}`)
		for _, test := range []struct {
			args []string
			want string
		}{
			{[]string{"nope"}, `rig tfkr/alpha has no action "nope"; it has mark, retest, cover, wipe, rebuild, overview`},
			{[]string{"mark"}, `action "mark" runs on pairs; name at least one pair id`},
			{[]string{"cover"}, `action "cover" runs on test cases; name at least one test case id`},
			{[]string{"overview", runFirstID}, `action "overview" runs on the project and takes no ids`},
			{[]string{"wipe", runFirstID, runSecondID}, `action "wipe" asks for confirmation before acting on 2 items; pass --yes to run it`},
			{[]string{"rebuild"}, `action "rebuild" asks for confirmation before acting on the project; pass --yes to run it`},
		} {
			sent.reset()
			stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work", "rig", "run", runExtensionID}, test.args...)...)
			if err == nil || stdout != "" || !strings.Contains(stderr, test.want) {
				t.Errorf("%v\nwanted:\n%q\ngot:\nstdout %q stderr %q err %v", test.args, test.want, stdout, stderr, err)
			}
			for _, request := range sent.requests() {
				if request.Method != http.MethodGet {
					t.Errorf("%v\nwanted:\nno route call\ngot:\n%s %s", test.args, request.Method, request.Path)
				}
			}
		}
	})

	t.Run("should reject bad ids before a request and accept 1,000", func(t *testing.T) {
		tooMany := []string{"rig", "run", runExtensionID, "mark"}
		for range 1001 {
			tooMany = append(tooMany, runFirstID)
		}
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"rig", "run", runExtensionID}, want: "requires at least 2 arg(s)"},
			{args: []string{"rig", "run", "alpha", "mark"}, want: `invalid rig "alpha"`},
			{args: []string{"rig", "run", "tfkr/alpha", "mark", "nope"}, want: `invalid uuid "nope"`},
			{args: tooMany, want: "an action runs on at most 1000 ids, not 1001"},
		})
		configDir := serviceConfigDir(t)
		startExtensionActionAPI(t, configDir, http.StatusOK, `{"message":"Done"}`)
		stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work"}, tooMany[:1004]...)...)
		if err != nil || stdout != "Done\n" {
			t.Fatalf("\nwanted:\nDone\ngot:\nstdout %q stderr %q err %v", stdout, stderr, err)
		}
	})

	t.Run("should report the extension's own error", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startExtensionActionAPI(t, configDir, http.StatusUnprocessableEntity, `{"error":"no_schema","message":"Import a schema first"}`)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "rig", "run", runExtensionID, "mark", runFirstID)
		if err == nil || !strings.Contains(stderr, "running rig action: no_schema: Import a schema first") {
			t.Fatalf("\nwanted:\nthe extension's error\ngot:\n%q err %v", stderr, err)
		}
	})
}
