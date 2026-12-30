package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestServiceStatusCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should print exact status for the selected named instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "juice-shop.marasi")
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"13.09.2026","channel":"release","instance":"work","project":%q,"proxy_listener":"127.0.0.1:8080"}`, project))

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/service/status" || got.RawQuery != "" {
			t.Fatalf("\nwanted:\nGET /service/status\ngot:\n%s %s?%s", got.Method, got.Path, got.RawQuery)
		}
		want := fmt.Sprintf("status: running\nversion: 13.09.2026\nchannel: release\ninstance: work\nproject: %s\nproxy listener: 127.0.0.1:8080\n", project)
		if stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q, stderr %q", want, stdout, stderr)
		}
	})

	t.Run("should print an unknown channel for an instance from a build before channels", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		startCannedControlAPI(t, configDir, "work", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"17.10.2026","instance":"work","project":%q,"proxy_listener":null}`, project))

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
		want := fmt.Sprintf("status: running\nversion: 17.10.2026\nchannel: unknown\ninstance: work\nproject: %s\nproxy listener: inactive\n", project)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should print an inactive proxy listener", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		startCannedControlAPI(t, configDir, "work", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null}`, project))

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
		want := fmt.Sprintf("status: running\nversion: dev\nchannel: none\ninstance: work\nproject: %s\nproxy listener: inactive\n", project)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should print whether the instance needs a restart to run the installed build", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		for _, test := range []struct {
			field string
			want  string
		}{
			{field: "true", want: "yes"},
			{field: "false", want: "no"},
		} {
			startCannedControlAPI(t, configDir, "work-"+test.want, http.StatusOK, fmt.Sprintf(`{"status":"running","version":"01.10.2026","channel":"release","instance":"work","project":%q,"proxy_listener":null,"restart_required":%s}`, project, test.field))

			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work-"+test.want, "service", "status")
			want := fmt.Sprintf("status: running\nversion: 01.10.2026\nchannel: release\ninstance: work\nproject: %s\nproxy listener: inactive\nrestart required: %s\n", project, test.want)
			if err != nil || stdout != want || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
			}
		}
	})

	t.Run("should print the open project's upstream proxy and whether this machine lists it", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		for index, test := range []struct {
			fields string
			want   string
		}{
			{fields: `"upstream_proxy":"","upstream_proxy_configured":true`, want: "upstream proxy: none\n"},
			{fields: `"upstream_proxy":"burp","upstream_proxy_configured":true`, want: "upstream proxy: burp\n"},
			{fields: `"upstream_proxy":"burp","upstream_proxy_configured":false`, want: "upstream proxy: burp (not configured on this machine; requests fail)\n"},
		} {
			instance := fmt.Sprintf("work-%d", index)
			startCannedControlAPI(t, configDir, instance, http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null,"restart_required":false,%s}`, project, test.fields))

			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", instance, "service", "status")
			want := fmt.Sprintf("status: running\nversion: dev\nchannel: none\ninstance: work\nproject: %s\nproxy listener: inactive\nrestart required: no\n%s", project, test.want)
			if err != nil || stdout != want || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
			}
		}
	})

	t.Run("should pass a successful response through byte for byte in JSON mode", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		body := " {\n  \"unexpected\": true\n} "
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status", "--json")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", body, stdout, stderr, err)
		}
	})

	t.Run("should report a missing named instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", " work ", "service", "status")
		if err == nil || stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\ninstance work is not running on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "instance work is not running")
	})

	t.Run("should format API failures in human and JSON modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusInternalServerError, `{"error":"internal_server_error"}`)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
		if err == nil || stdout != "" || !strings.Contains(stderr, "getting service status: 500 Internal Server Error") {
			t.Fatalf("\nwanted:\nHTTP status error on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "getting service status: internal_server_error")
	})

	for name, body := range map[string]string{
		"missing API error":    `{}`,
		"malformed API error":  `{`,
		"non-string API error": `{"error":42}`,
	} {
		t.Run("should use HTTP status for "+name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusBadGateway, body)

			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
			if err == nil || stdout != "" || !strings.Contains(stderr, "getting service status: 502 Bad Gateway") {
				t.Fatalf("\nwanted:\nHTTP status error on stderr\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
			}

			stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status", "--json")
			assertJSONCommandError(t, stdout, stderr, err, "getting service status: 502 Bad Gateway")
		})
	}

	t.Run("should reject a project path with an unresolved symlink", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		target := filepath.Join(configDir, "target.marasi")
		if err := os.WriteFile(target, nil, 0600); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(configDir, "alias.marasi")
		if err := os.Symlink(target, alias); err != nil {
			t.Skipf("creating symlink: %v", err)
		}
		body := fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null}`, alias)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
		if err == nil || stdout != "" {
			t.Fatalf("\nwanted:\ncanonical project error with empty stdout\ngot:\nstdout %q, error %v", stdout, err)
		}
	})

	for name, body := range map[string]string{
		"malformed JSON":         `{`,
		"missing field":          fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"wrong status":           fmt.Sprintf(`{"status":"stopped","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"empty field":            fmt.Sprintf(`{"status":"running","version":"","channel":null,"instance":"work","project":%q,"proxy_listener":null}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"non-canonical instance": fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":" work ","project":%q,"proxy_listener":null}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"non-canonical project":  `{"status":"running","version":"dev","channel":null,"instance":"work","project":"scratchpad.marasi","proxy_listener":null}`,
		"non-string channel":     fmt.Sprintf(`{"status":"running","version":"dev","channel":42,"instance":"work","project":%q,"proxy_listener":null}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"empty channel":          fmt.Sprintf(`{"status":"running","version":"dev","channel":"","instance":"work","project":%q,"proxy_listener":null}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"negative websockets":    fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null,"open_websockets":-1}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
		"non-integer websockets": fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null,"open_websockets":"two"}`, filepath.Join(string(filepath.Separator), "work", "scratchpad.marasi")),
	} {
		t.Run("should reject "+name+" in human mode and pass it through in JSON mode", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

			stdout, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
			if err == nil || stdout != "" {
				t.Fatalf("\nwanted:\nhuman rendering error with empty stdout\ngot:\nstdout %q, error %v", stdout, err)
			}

			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status", "--json")
			if err != nil || stdout != body || stderr != "" {
				t.Fatalf("\nwanted:\nJSON passthrough %q\ngot:\nstdout %q, stderr %q, error %v", body, stdout, stderr, err)
			}
		})
	}

	t.Run("should reject positional arguments and command-specific flags", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			[]string{"service", "status", "extra"},
			[]string{"service", "status", "--project", "scratchpad"},
		))
	})

	t.Run("should print open websockets when reported and document the field in help", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		startCannedControlAPI(t, configDir, "work-ws", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"work","project":%q,"proxy_listener":null,"open_websockets":2}`, project))

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work-ws", "service", "status")
		want := fmt.Sprintf("status: running\nversion: dev\nchannel: none\ninstance: work\nproject: %s\nproxy listener: inactive\nopen websockets: 2\n", project)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}

		helpStdout, helpStderr, err := runMarasi(binary, "service", "status", "--help")
		if err != nil || helpStderr != "" || !strings.Contains(helpStdout, "open_websockets") || !strings.Contains(helpStdout, "Out-of-scope") {
			t.Fatalf("\nwanted:\nhelp mentioning open_websockets and out-of-scope exclusion\ngot:\nstdout %q, stderr %q, error %v", helpStdout, helpStderr, err)
		}
	})

	t.Run("should query a running built service", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		projectDir, err := os.MkdirTemp(".", "status-project-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(projectDir) })
		project := filepath.Join(projectDir, "juice-shop.marasi")
		t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })

		_, startStderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "start", "--project", project, "--port", "0")
		if err != nil {
			t.Fatalf("starting service: %v", err)
		}
		const prefix = "proxy listener started on "
		index := strings.Index(startStderr, prefix)
		if index < 0 {
			t.Fatalf("\nwanted:\nproxy listener startup output\ngot:\n%s", startStderr)
		}
		listener := strings.TrimSpace(startStderr[index+len(prefix):])
		absoluteProject, err := filepath.Abs(project)
		if err != nil {
			t.Fatal(err)
		}
		canonicalProject, err := filepath.EvalSymlinks(absoluteProject)
		if err != nil {
			t.Fatal(err)
		}
		statusJSON, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status", "--json")
		var reported struct {
			RunID        string `json:"run_id"`
			ProjectToken string `json:"project_token"`
		}
		if err != nil || json.Unmarshal([]byte(statusJSON), &reported) != nil || reported.RunID == "" || reported.ProjectToken == "" {
			t.Fatalf("\nwanted:\nstatus with run_id and project_token\ngot:\n%s, %v", statusJSON, err)
		}
		want := fmt.Sprintf("status: running\nversion: dev\napi: 1\nchannel: none\ninstance: work\nproject: %s\nproxy listener: %s\nrestart required: no\nupstream proxy: none\ncontrol listener network address: none\nos: %s\nrun id: %s\nproject token: %s\nopen websockets: 0\n", canonicalProject, listener, runtime.GOOS, reported.RunID, reported.ProjectToken)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "status")
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})
}

func TestServiceListCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should list running instances by name and ignore --instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		alpha := startCannedControlAPI(t, configDir, "alpha", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"alpha","project":%q,"proxy_listener":null}`, project))
		zeta := startCannedControlAPI(t, configDir, "zeta", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"13.09.2026","channel":null,"instance":"zeta","project":%q,"proxy_listener":"127.0.0.1:8080"}`, project))
		instancesDir := filepath.Join(configDir, "instances")
		for _, name := range []string{"orphan.lock", "orphan.log"} {
			if err := os.WriteFile(filepath.Join(instancesDir, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}

		alphaStatus := fmt.Sprintf("status: running\nversion: dev\nchannel: none\ninstance: alpha\nproject: %s\nproxy listener: inactive\n", project)
		zetaStatus := fmt.Sprintf("status: running\nversion: 13.09.2026\nchannel: none\ninstance: zeta\nproject: %s\nproxy listener: 127.0.0.1:8080\n", project)
		want := alphaStatus + "\n" + zetaStatus
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", strings.Repeat("x", 120), "service", "list")
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
		for _, instance := range []struct {
			name     string
			response *cannedControlRequest
			want     string
		}{
			{name: "alpha", response: alpha, want: alphaStatus},
			{name: "zeta", response: zeta, want: zetaStatus},
		} {
			got := instance.response.snapshot()
			if got.Method != http.MethodGet || got.Path != "/service/status" || got.RawQuery != "" {
				t.Errorf("%s: wanted GET /service/status, got %s %s?%s", instance.name, got.Method, got.Path, got.RawQuery)
			}
			statusStdout, statusStderr, statusErr := runMarasi(binary, "--config-dir", configDir, "--instance", instance.name, "service", "status")
			if statusErr != nil || statusStdout != instance.want || statusStderr != "" {
				t.Errorf("%s: service status wanted stdout %q, empty stderr, nil error; got stdout %q, stderr %q, error %v", instance.name, instance.want, statusStdout, statusStderr, statusErr)
			}
		}
	})

	t.Run("should omit stale sockets and mark unreadable status responses unhealthy", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		startCannedControlAPI(t, configDir, "bad", http.StatusInternalServerError, `{"error":"internal_server_error"}`)
		startCannedControlAPIHandler(t, configDir, "dropped", func(w http.ResponseWriter, _ *http.Request) {
			connection, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijacking control connection: %v", err)
				return
			}
			connection.Close()
		})
		startCannedControlAPI(t, configDir, "garbage", http.StatusOK, `{"unexpected":true}`)
		startCannedControlAPI(t, configDir, "running", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"running","project":%q,"proxy_listener":null}`, project))
		if err := os.WriteFile(filepath.Join(configDir, "instances", "stale.sock"), nil, 0600); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "service", "list")
		want := fmt.Sprintf("status: unhealthy\ninstance: bad\n\nstatus: unhealthy\ninstance: dropped\n\nstatus: unhealthy\ninstance: garbage\n\nstatus: running\nversion: dev\nchannel: none\ninstance: running\nproject: %s\nproxy listener: inactive\n", project)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr, nil error\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should omit a socket removed before its dial", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		zetaSocketPath, _, err := instanceResourcePaths(configDir, "zeta")
		if err != nil {
			t.Fatal(err)
		}
		startCannedControlAPI(t, configDir, "zeta", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"zeta","project":%q,"proxy_listener":null}`, project))
		startCannedControlAPIHandler(t, configDir, "alpha", func(w http.ResponseWriter, _ *http.Request) {
			if err := os.Remove(zetaSocketPath); err != nil {
				t.Errorf("removing zeta socket: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"status":"running","version":"dev","channel":null,"instance":"alpha","project":%q,"proxy_listener":null}`, project)
		})

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "service", "list")
		want := fmt.Sprintf("status: running\nversion: dev\nchannel: none\ninstance: alpha\nproject: %s\nproxy listener: inactive\n", project)
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("wanted stdout %q, empty stderr, nil error; got stdout %q, stderr %q, error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should print one JSON items object with both row shapes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
		if err != nil {
			t.Fatal(err)
		}
		project := filepath.Join(canonicalConfigDir, "scratchpad.marasi")
		startCannedControlAPI(t, configDir, "broken", http.StatusInternalServerError, `{"error":"internal_server_error"}`)
		startCannedControlAPI(t, configDir, "running", http.StatusOK, fmt.Sprintf(`{"status":"running","version":"dev","channel":null,"instance":"running","project":%q,"proxy_listener":null}`, project))
		want := fmt.Sprintf("{\"items\":[{\"status\":\"unhealthy\",\"instance\":\"broken\"},{\"status\":\"running\",\"version\":\"dev\",\"channel\":null,\"instance\":\"running\",\"project\":%q,\"proxy_listener\":null}]}\n", project)
		for _, args := range [][]string{
			{"--json", "--config-dir", configDir, "service", "list"},
			{"--config-dir", configDir, "service", "list", "--json"},
		} {
			stdout, stderr, err := runMarasi(binary, args...)
			if err != nil || stdout != want || stderr != "" {
				t.Fatalf("%v: wanted stdout %q, empty stderr, nil error; got stdout %q, stderr %q, error %v", args, want, stdout, stderr, err)
			}
		}
	})

	t.Run("should treat a missing instances directory as an empty list without creating it", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		instancesDir := filepath.Join(configDir, "instances")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "service", "list")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("wanted empty success, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		if _, err := os.Stat(instancesDir); !os.IsNotExist(err) {
			t.Fatalf("wanted no instances directory, got stat error %v", err)
		}

		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "service", "list")
		if err != nil || stdout != "{\"items\":[]}\n" || stderr != "" {
			t.Fatalf("wanted empty JSON list, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should report directory read failures and reject invalid invocations before scanning", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		instancesDir := filepath.Join(configDir, "instances")
		if err := os.WriteFile(instancesDir, nil, 0600); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "service", "list")
		if err == nil || stdout != "" || !strings.Contains(stderr, instancesDir) {
			t.Fatalf("wanted directory error naming %q and no rows, got stdout %q, stderr %q, error %v", instancesDir, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "service", "list")
		assertJSONCommandError(t, stdout, stderr, err, instancesDir)

		for _, args := range [][]string{
			{"--config-dir", configDir, "service", "list", "extra"},
			{"--config-dir", configDir, "service", "list", "--project", "scratchpad"},
		} {
			stdout, stderr, err = runMarasi(binary, args...)
			if err == nil || stdout != "" || strings.Contains(stderr, instancesDir) {
				t.Fatalf("%v should fail before reading %q, got stdout %q, stderr %q, error %v", args, instancesDir, stdout, stderr, err)
			}
		}

		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "service", "list", "--help")
		if err != nil || stderr != "" || !strings.Contains(stdout, "List service instances") || strings.HasPrefix(stdout, "{") {
			t.Fatalf("wanted human help in JSON mode, got stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should report an unreadable instances directory", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		instancesDir := filepath.Join(configDir, "instances")
		if err := os.Mkdir(instancesDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(instancesDir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(instancesDir, 0700) })
		if _, err := os.ReadDir(instancesDir); !os.IsPermission(err) {
			t.Skipf("mode 000 does not prevent reading this directory: %v", err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "service", "list")
		if err == nil || stdout != "" || !strings.Contains(stderr, instancesDir) {
			t.Fatalf("wanted a read error naming %q and no rows, got stdout %q, stderr %q, error %v", instancesDir, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--json", "--config-dir", configDir, "service", "list")
		assertJSONCommandError(t, stdout, stderr, err, instancesDir)
	})
}
