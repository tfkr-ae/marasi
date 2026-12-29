package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkshopCLI(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	projectPath := filepath.Join(t.TempDir(), "workshop-cli.marasi")

	stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "ws", "service", "start", "--project", projectPath, "--address", "127.0.0.1", "--port", "0", "--json")
	if err != nil {
		t.Fatalf("\nwanted:\nstarted service\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
	}
	t.Cleanup(func() {
		_, _, _ = runMarasi(binary, "--config-dir", configDir, "--instance", "ws", "service", "stop", "--json")
	})

	run := func(args ...string) (string, string, error) {
		full := append([]string{"--config-dir", configDir, "--instance", "ws"}, args...)
		return runMarasi(binary, full...)
	}

	t.Run("should save, list, get, run, inspect history, and delete project and library snippets", func(t *testing.T) {
		scriptFile := filepath.Join(t.TempDir(), "calc.lua")
		if err := os.WriteFile(scriptFile, []byte(`print("from cli"); return { answer = 42 }`), 0600); err != nil {
			t.Fatalf("\nwanted:\nscript file written\ngot:\n%v", err)
		}

		// Save project snippet.
		out, errOut, err := run("workshop", "snippet", "save", "--name", "Calc", "--kind", "script", "--file", scriptFile, "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nsaved project snippet\ngot:\nout=%q err=%q (%v)", out, errOut, err)
		}
		var saved struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(out), &saved); err != nil || saved.ID == "" || saved.Name != "Calc" {
			t.Fatalf("\nwanted:\nvalid saved snippet JSON\ngot:\n%q (%v)", out, err)
		}

		// Save library snippet.
		libOut, libErr, err := run("workshop", "snippet", "save", "--library", "--name", "Lib Hook", "--kind", "hook", scriptFile, "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nsaved library snippet\ngot:\nout=%q err=%q (%v)", libOut, libErr, err)
		}
		var libSaved struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(libOut), &libSaved); err != nil || libSaved.ID == "" {
			t.Fatalf("\nwanted:\nlibrary snippet ID\ngot:\n%q (%v)", libOut, err)
		}

		// List & get project snippet.
		listOut, _, err := run("workshop", "snippet", "list", "--json")
		if err != nil || !strings.Contains(listOut, saved.ID) {
			t.Fatalf("\nwanted:\nsnippet list containing %s\ngot:\n%q (%v)", saved.ID, listOut, err)
		}
		getOut, _, err := run("workshop", "snippet", "get", saved.ID, "--json")
		if err != nil || !strings.Contains(getOut, "answer = 42") {
			t.Fatalf("\nwanted:\nsnippet get containing code\ngot:\n%q (%v)", getOut, err)
		}

		// Run saved snippet by --snippet ID and inline file.
		runOut, _, err := run("workshop", "run", "--snippet", saved.ID, "--json")
		if err != nil || !strings.Contains(runOut, `"answer":42`) || !strings.Contains(runOut, `"from cli"`) {
			t.Fatalf("\nwanted:\nrun result answer=42 and log from cli\ngot:\n%q (%v)", runOut, err)
		}
		inlineOut, _, err := run("workshop", "run", scriptFile, "--json")
		if err != nil || !strings.Contains(inlineOut, `"answer":42`) {
			t.Fatalf("\nwanted:\ninline file run answer=42\ngot:\n%q (%v)", inlineOut, err)
		}

		// History runs.
		histOut, _, err := run("workshop", "history", "runs", "--json")
		if err != nil || !strings.Contains(histOut, saved.ID) {
			t.Fatalf("\nwanted:\nrun history containing snippet run\ngot:\n%q (%v)", histOut, err)
		}

		// Failing script under --json prints full {"run":{"status":"error",...}} envelope.
		failFile := filepath.Join(t.TempDir(), "fail.lua")
		if err := os.WriteFile(failFile, []byte(`error("boom from cli")`), 0600); err != nil {
			t.Fatalf("\nwanted:\nfail script written\ngot:\n%v", err)
		}
		failOut, _, err := run("workshop", "run", failFile, "--json")
		if err != nil || !strings.Contains(failOut, `"status":"error"`) || !strings.Contains(failOut, "boom from cli") {
			t.Fatalf("\nwanted:\nrun error JSON with boom from cli\ngot:\n%q (%v)", failOut, err)
		}

		// Delete both snippets.
		if out, errOut, err := run("workshop", "snippet", "delete", saved.ID, "--json"); err != nil {
			t.Fatalf("\nwanted:\ndeleted project snippet\ngot:\nout=%q err=%q (%v)", out, errOut, err)
		}
		if out, errOut, err := run("workshop", "snippet", "delete", "--library", libSaved.ID, "--json"); err != nil {
			t.Fatalf("\nwanted:\ndeleted library snippet\ngot:\nout=%q err=%q (%v)", out, errOut, err)
		}
	})

	t.Run("should attach, check status, inspect hook history, and detach a Bench hook via CLI", func(t *testing.T) {
		hookFile := filepath.Join(t.TempDir(), "hook.lua")
		if err := os.WriteFile(hookFile, []byte(`return { request = function(req) req:headers():set("X-CLI-Hook", "1") end }`), 0600); err != nil {
			t.Fatalf("\nwanted:\nhook file written\ngot:\n%v", err)
		}

		attachOut, errOut, err := run("workshop", "hook", "attach", hookFile, "--json")
		if err != nil || !strings.Contains(attachOut, `"status":"attached"`) {
			t.Fatalf("\nwanted:\nattached hook JSON\ngot:\nout=%q err=%q (%v)", attachOut, errOut, err)
		}

		statusOut, _, err := run("workshop", "hook", "status", "--json")
		if err != nil || !strings.Contains(statusOut, `"status":"attached"`) || !strings.Contains(statusOut, `"request"`) {
			t.Fatalf("\nwanted:\nattached hook status\ngot:\n%q (%v)", statusOut, err)
		}

		histOut, _, err := run("workshop", "history", "hooks", "--json")
		if err != nil || !strings.Contains(histOut, `"hook.lua"`) {
			t.Fatalf("\nwanted:\nhook history with hook.lua\ngot:\n%q (%v)", histOut, err)
		}

		detachOut, _, err := run("workshop", "hook", "detach", "--json")
		if err != nil || !strings.Contains(detachOut, `"status":"detached"`) {
			t.Fatalf("\nwanted:\ndetached hook JSON\ngot:\n%q (%v)", detachOut, err)
		}
	})
}
