package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIProjectToken(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should document --project-token and MARASI_PROJECT_TOKEN in --help", func(t *testing.T) {
		stdout, stderr, err := runMarasi(binary, "--help")
		if err != nil || stderr != "" {
			t.Fatalf("running --help: %v %s", err, stderr)
		}
		if !strings.Contains(stdout, "--project-token") || !strings.Contains(stdout, "(env MARASI_PROJECT_TOKEN)") {
			t.Fatalf("\nwanted:\n--project-token and (env MARASI_PROJECT_TOKEN) in help\ngot:\n%s", stdout)
		}
	})

	t.Run("should forward --project-token on project-scoped commands and surface project_changed after switch and restart", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectDir := t.TempDir()
		firstProject := filepath.Join(projectDir, "first.marasi")
		secondProject := filepath.Join(projectDir, "second.marasi")
		base := []string{"--config-dir", configDir, "--instance", "tok"}
		t.Cleanup(func() { runMarasi(binary, append(base, "service", "stop")...) })

		if _, stderr, err := runMarasi(binary, append(base, "service", "start", "--project", firstProject, "--port", "0", "--json")...); err != nil {
			t.Fatalf("starting service: %v %s", err, stderr)
		}

		readStatus := func() (runID, token string) {
			t.Helper()
			stdout, stderr, err := runMarasi(binary, append(base, "service", "status", "--json")...)
			if err != nil {
				t.Fatalf("service status --json: %v %s", err, stderr)
			}
			var status struct {
				API          int    `json:"api"`
				RunID        string `json:"run_id"`
				ProjectToken string `json:"project_token"`
			}
			if err := json.Unmarshal([]byte(stdout), &status); err != nil {
				t.Fatalf("decoding status: %v %s", err, stdout)
			}
			if status.API != 1 {
				t.Fatalf("wanted api 1, got %d", status.API)
			}
			if status.RunID == "" || status.ProjectToken == "" {
				t.Fatalf("wanted non-empty run_id and project_token, got %s", stdout)
			}
			return status.RunID, status.ProjectToken
		}

		runID1, token1 := readStatus()
		if token1 != runID1+".1" {
			t.Fatalf("\nwanted:\n%s.1\ngot:\n%q", runID1, token1)
		}

		// Human status prints project token.
		humanStatus, stderr, err := runMarasi(binary, append(base, "service", "status")...)
		if err != nil || stderr != "" || !strings.Contains(humanStatus, "project token: "+token1+"\n") {
			t.Fatalf("\nwanted:\nhuman status containing project token %q\ngot:\nstdout=%q stderr=%q err=%v", token1, humanStatus, stderr, err)
		}

		// Valid --project-token succeeds on project-scoped commands.
		if _, stderr, err := runMarasi(binary, append(base, "--project-token", token1, "traffic", "list", "--json")...); err != nil {
			t.Fatalf("traffic list with valid token: %v %s", err, stderr)
		}
		if _, stderr, err := runMarasiWithStdin(binary, `{"ok":true}`, append(base, "--project-token", token1, "document", "create", "client", "marasi-app", "--kind", "note", "--name", "Pin", "--json")...); err != nil {
			t.Fatalf("document create with valid token: %v %s", err, stderr)
		}

		// MARASI_PROJECT_TOKEN env var is also forwarded.
		cmd := exec.Command(binary, append(base, "traffic", "list", "--json")...)
		cmd.Env = append(os.Environ(), "MARASI_PROJECT_TOKEN="+token1)
		if _, stderr, err := runCommand(cmd); err != nil {
			t.Fatalf("traffic list with MARASI_PROJECT_TOKEN: %v %s", err, stderr)
		}

		// Switch project -> generation advances to 2.
		if _, stderr, err := runMarasi(binary, append(base, "project", "open", "--path", secondProject, "--json")...); err != nil {
			t.Fatalf("opening second project: %v %s", err, stderr)
		}
		runID2, token2 := readStatus()
		if runID2 != runID1 || token2 != runID1+".2" {
			t.Fatalf("\nwanted:\nsame run_id %q and token %q\ngot:\nrun_id=%q token=%q", runID1, runID1+".2", runID2, token2)
		}

		// Stale token1 fails clearly with project_changed in human mode and JSON mode.
		for _, sub := range [][]string{
			{"traffic", "list"},
			{"traffic", "get", "0193802f-f0e7-73d9-a764-06d21e367809"},
			{"document", "list", "client", "marasi-app"},
			{"checkpoint", "list"},
			{"launchpad", "list"},
			{"project", "export", filepath.Join(projectDir, "stale-export.marasi")},
		} {
			args := append(append([]string{}, base...), "--project-token", token1)
			args = append(args, sub...)
			stdout, stderr, err := runMarasi(binary, args...)
			if err == nil || stdout != "" || !strings.Contains(stderr, "project_changed") {
				t.Fatalf("\n%v human wanted:\nnon-zero error with project_changed on stderr\ngot:\nstdout=%q stderr=%q err=%v", sub, stdout, stderr, err)
			}

			jsonArgs := append(args, "--json")
			stdout, stderr, err = runMarasi(binary, jsonArgs...)
			if err == nil || stderr != "" || !strings.Contains(stdout, "project_changed") {
				t.Fatalf("\n%v json wanted:\nnon-zero error with project_changed on stdout\ngot:\nstdout=%q stderr=%q err=%v", sub, stdout, stderr, err)
			}
		}

		// Valid token2 succeeds after the switch.
		if _, stderr, err := runMarasi(binary, append(base, "--project-token", token2, "traffic", "list", "--json")...); err != nil {
			t.Fatalf("traffic list with updated token: %v %s", err, stderr)
		}

		// Stop and restart -> new run_id, token changes to <new_run_id>.1, old token2 is rejected.
		if _, stderr, err := runMarasi(binary, append(base, "service", "stop")...); err != nil {
			t.Fatalf("stopping service: %v %s", err, stderr)
		}
		if _, stderr, err := runMarasi(binary, append(base, "service", "start", "--project", secondProject, "--port", "0", "--json")...); err != nil {
			t.Fatalf("restarting service: %v %s", err, stderr)
		}
		runID3, token3 := readStatus()
		if runID3 == runID1 || token3 != runID3+".1" {
			t.Fatalf("\nwanted:\nnew run_id != %q and token <new_run_id>.1\ngot:\nrun_id=%q token=%q", runID1, runID3, token3)
		}
		_, stderr, err = runMarasi(binary, append(base, "--project-token", token2, "traffic", "list")...)
		if err == nil || !strings.Contains(stderr, "project_changed") {
			t.Fatalf("\nwanted:\nproject_changed after restart with previous run's token\ngot:\nstderr=%q err=%v", stderr, err)
		}
	})
}
