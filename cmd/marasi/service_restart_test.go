package main

import (
	"bufio"
	"encoding/json"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// freePortOutsideEphemeralRange returns a free TCP port on host below the
// ephemeral ranges of Linux (32768-60999) and macOS (49152-65535). A port 0
// binding or an outgoing connection elsewhere on the host never takes it, so a
// test can release it and bind it again.
func freePortOutsideEphemeralRange(t *testing.T, host string) string {
	t.Helper()
	const low, span = 20000, 10000
	start := rand.IntN(span)
	for i := range span {
		port := strconv.Itoa(low + (start+i)%span)
		listener, err := net.Listen("tcp", net.JoinHostPort(host, port))
		if err == nil {
			listener.Close()
			return port
		}
	}
	t.Fatalf("no free port on %s from %d to %d", host, low, low+span-1)
	return ""
}

// buildMarasiVersion returns a copy, owned by the test, of the marasi command
// built with version set to v. Each version is built once per test process;
// the copy lets a test rename a new build over its binary the way an update does.
func buildMarasiVersion(t *testing.T, v string) string {
	t.Helper()
	return copyBuild(t, sharedBuild(t, v))
}

// installBuild replaces the installed build at installed with the file at next,
// the way an update does: a rename over the running executable.
func installBuild(t *testing.T, next, installed string) {
	t.Helper()
	if err := os.Rename(next, installed); err != nil {
		t.Fatalf("installing build: %v", err)
	}
}

type restartedStatus struct {
	Status        string  `json:"status"`
	Version       string  `json:"version"`
	Instance      string  `json:"instance"`
	Project       string  `json:"project"`
	ProxyListener *string `json:"proxy_listener"`
}

func readInstanceStatus(t *testing.T, socketPath string) restartedStatus {
	t.Helper()
	code, body := doInstanceRequest(t, socketPath, http.MethodGet, "/service/status", "")
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, body)
	}
	var status restartedStatus
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatalf("decoding status %q: %v", body, err)
	}
	return status
}

// readEventNamed reads events until one named want.
func readEventNamed(t *testing.T, reader *bufio.Reader, want string) (string, string) {
	t.Helper()
	for range 50 {
		name, data := readControlEvent(t, reader)
		if name == want {
			return name, data
		}
	}
	t.Fatalf("wanted %s event", want)
	return "", ""
}

func TestServiceRestart(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("restart fixture renames over a running executable and uses Unix control sockets")
	}

	t.Run("should hand the name, project, and listener to a successor from the installed build", func(t *testing.T) {
		binary := buildMarasiVersion(t, "old-build")
		next := buildMarasiVersion(t, "new-build")
		configDir := serviceConfigDir(t)
		t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		proxyAddress := startNamedInstance(t, binary, configDir, "work", "--project-name", "restart")
		socketPath := filepath.Join(configDir, "instances", "work.sock")
		before := readInstanceStatus(t, socketPath)
		installBuild(t, next, binary)

		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "service", "restart")
		if err != nil || stderr != "" {
			t.Fatalf("restart: stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		var result struct {
			Instance      string  `json:"instance"`
			Status        string  `json:"status"`
			Version       string  `json:"version"`
			ProxyListener *string `json:"proxy_listener"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil || strings.Count(stdout, "\n") != 1 {
			t.Fatalf("restart output %q: %v", stdout, err)
		}
		if result.Instance != "work" || result.Status != "restarted" || result.Version != "new-build" || result.ProxyListener == nil || *result.ProxyListener != proxyAddress {
			t.Fatalf("\nwanted:\nwork restarted on new-build at %s\ngot:\n%s", proxyAddress, stdout)
		}

		after := readInstanceStatus(t, socketPath)
		if after.Version != "new-build" || after.Instance != "work" || after.Project != before.Project || after.ProxyListener == nil || *after.ProxyListener != proxyAddress {
			t.Fatalf("\nwanted:\nnew-build serving work, %s, %s\ngot:\n%+v", before.Project, proxyAddress, after)
		}
		getViaProxy(t, proxyAddress, "http://127.0.0.1:1/")
	})

	t.Run("should keep the old build serving when the successor exits at start", func(t *testing.T) {
		binary := buildMarasiVersion(t, "old-build")
		// The CLI runs from a copy, since the installed build becomes a broken one.
		cli := copyBuild(t, binary)
		configDir := serviceConfigDir(t)
		t.Cleanup(func() { runMarasi(cli, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		proxyAddress := startNamedInstance(t, binary, configDir, "work", "--project-name", "restart")
		socketPath := filepath.Join(configDir, "instances", "work.sock")
		before := readInstanceStatus(t, socketPath)
		_, events, closeEvents := connectInstanceEvents(t, socketPath)
		defer closeEvents()

		broken := filepath.Join(t.TempDir(), "broken")
		writeExecutable(t, broken, "#!/bin/sh\necho broken build >&2\nexit 1\n")
		installBuild(t, broken, binary)

		logPath := filepath.Join(configDir, "instances", "work.log")
		stdout, stderr, err := runMarasi(cli, "--json", "--config-dir", configDir, "--instance", "work", "service", "restart")
		assertJSONCommandError(t, stdout, stderr, err, "broken build")
		assertJSONCommandError(t, stdout, stderr, err, "successor log: "+logPath)

		readEventNamed(t, events, "service.restarting")
		name, data := readEventNamed(t, events, "service.restart_failed")
		var failed struct {
			Instance string `json:"instance"`
			Error    string `json:"error"`
			Log      string `json:"log"`
		}
		if err := json.Unmarshal([]byte(data), &failed); err != nil || failed.Instance != "work" || failed.Log != logPath || !strings.Contains(failed.Error, "broken build") || strings.Contains(failed.Error, "EOF") {
			t.Fatalf("\nwanted:\nservice.restart_failed for work with broken build and log %s\ngot:\n%s %s", logPath, name, data)
		}
		logContents, err := os.ReadFile(logPath)
		if err != nil || !strings.Contains(string(logContents), "broken build") {
			t.Fatalf("wanted the successor's output in %s, got %q, %v", logPath, logContents, err)
		}

		after := readInstanceStatus(t, socketPath)
		if after.Version != "old-build" || after.Project != before.Project || after.ProxyListener == nil || *after.ProxyListener != proxyAddress {
			t.Fatalf("\nwanted:\nold-build still serving %s at %s\ngot:\n%+v", before.Project, proxyAddress, after)
		}
		getViaProxy(t, proxyAddress, "http://127.0.0.1:1/")
		stdout, stderr, err = runMarasi(cli, "--config-dir", configDir, "--instance", "work", "traffic", "list")
		if err != nil {
			t.Fatalf("wanted the reopened project to serve traffic, got stdout %q, stderr %q, %v", stdout, stderr, err)
		}
	})

	t.Run("should refuse while Checkpoint items are held unless forced", func(t *testing.T) {
		binary := buildMarasi(t)
		configDir := serviceConfigDir(t)
		t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		proxyAddress := startNamedInstance(t, binary, configDir, "work", "--project-name", "restart")
		socketPath := filepath.Join(configDir, "instances", "work.sock")
		if _, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "checkpoint", "intercept", "on"); err != nil {
			t.Fatalf("enabling intercept: %s %v", stderr, err)
		}
		held := startProxyGet(t, proxyAddress, "http://127.0.0.1:1/held")
		id := waitForCheckpointID(t, binary, configDir, "request")

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "restart")
		wantRefusal := restartWarning +
			"Error: restarting service: 1 Checkpoint items are held:\n" +
			"  " + id + " request GET /held HTTP/1.1\n" +
			"forward or drop them, or rerun with --force to drop them\n"
		if err == nil || stdout != "" || stderr != wantRefusal {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q, stderr %q, error %v", wantRefusal, stdout, stderr, err)
		}
		stdout, _, err = runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "service", "restart")
		assertJSONCommandError(t, stdout, "", err, "restarting service: checkpoint_items_held")
		if got := waitForCheckpointID(t, binary, configDir, "request"); got != id {
			t.Fatalf("wanted %s still held after the refusal, got %s", id, got)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "restart", "--force")
		wantRestart := restartWarning + "instance work restarted on version dev\nproxy listener: " + proxyAddress + "\n"
		if err != nil || stdout != "" || stderr != wantRestart {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q, stderr %q, error %v", wantRestart, stdout, stderr, err)
		}
		<-held
		stdout, _, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "checkpoint", "list")
		if err != nil || stdout != "" {
			t.Fatalf("wanted no held items in the successor, got %q, %v", stdout, err)
		}
		if status := readInstanceStatus(t, socketPath); status.ProxyListener == nil || *status.ProxyListener != proxyAddress {
			t.Fatalf("wanted the successor on %s, got %+v", proxyAddress, status)
		}
	})

	t.Run("should tell the user to start an instance when none is running", func(t *testing.T) {
		binary := buildMarasi(t)
		configDir := serviceConfigDir(t)
		want := "instance work is not running; start one with marasi service start --instance work"
		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "service", "restart")
		assertJSONCommandError(t, stdout, stderr, err, want)
	})

	t.Run("should start the successor with no proxy listener when it was stopped", func(t *testing.T) {
		binary := buildMarasi(t)
		configDir := serviceConfigDir(t)
		t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		startNamedInstance(t, binary, configDir, "work", "--project-name", "restart")
		socketPath := filepath.Join(configDir, "instances", "work.sock")
		if code, body := doInstanceRequest(t, socketPath, http.MethodPost, "/listener/stop", ""); code != http.StatusOK {
			t.Fatalf("stopping listener: %d %s", code, body)
		}

		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "service", "restart")
		if err != nil || stderr != "" || stdout != `{"instance":"work","status":"restarted","version":"dev","proxy_listener":null}`+"\n" {
			t.Fatalf("restart: stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		if status := readInstanceStatus(t, socketPath); status.ProxyListener != nil {
			t.Fatalf("wanted the successor with no proxy listener, got %+v", status)
		}
		if address := controlAddressOf(t, binary, configDir, "work"); address != nil {
			t.Fatalf("\nwanted:\nthe successor with no control listener network address\ngot:\n%s", *address)
		}
	})

	t.Run("should hand the network address, its port 0 binding, and the password to the successor when restarted over it", func(t *testing.T) {
		binary := buildMarasiVersion(t, "old-build")
		next := buildMarasiVersion(t, "new-build")
		configDir := serviceConfigDir(t)
		startControlAddressInstance(t, binary, configDir, "work", "127.0.0.1:0")
		address := *controlAddressOf(t, binary, configDir, "work")
		password := testControlPassword
		installBuild(t, next, binary)

		status, _, body := networkRequest(t, http.MethodPost, address, "/service/restart", "Bearer "+password)
		var result struct {
			Status  string `json:"status"`
			Version string `json:"version"`
		}
		if err := json.Unmarshal([]byte(body), &result); err != nil || status != http.StatusOK || result.Status != "restarted" || result.Version != "new-build" {
			t.Fatalf("\nwanted:\n200 restarted on new-build\ngot:\n%d %s", status, body)
		}

		if got := controlAddressOf(t, binary, configDir, "work"); got == nil || *got != address {
			t.Fatalf("\nwanted:\nthe successor at %s\ngot:\n%v", address, got)
		}
		status, _, body = networkRequest(t, http.MethodGet, address, "/service/status", "Bearer "+password)
		var after restartedStatus
		if err := json.Unmarshal([]byte(body), &after); err != nil || status != http.StatusOK || after.Version != "new-build" {
			t.Fatalf("\nwanted:\n200 from new-build at %s with the same password\ngot:\n%d %s", address, status, body)
		}
		for _, authorization := range []string{"", "Bearer wrong"} {
			if status, _, body := networkRequest(t, http.MethodGet, address, "/service/status", authorization); status != http.StatusUnauthorized {
				t.Fatalf("\nwanted:\n401 from the successor for %q\ngot:\n%d %s", authorization, status, body)
			}
		}
		assertPasswordNotInArguments(t, configDir)
	})

	t.Run("should take the network address back with the same password when the successor exits at start", func(t *testing.T) {
		binary := buildMarasiVersion(t, "old-build")
		cli := copyBuild(t, binary)
		configDir := serviceConfigDir(t)
		t.Cleanup(func() { runMarasi(cli, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		startControlAddressInstance(t, binary, configDir, "work", "127.0.0.1:0")
		address := *controlAddressOf(t, cli, configDir, "work")
		password := testControlPassword
		broken := filepath.Join(t.TempDir(), "broken")
		writeExecutable(t, broken, "#!/bin/sh\nexit 1\n")
		installBuild(t, broken, binary)

		status, _, body := networkRequest(t, http.MethodPost, address, "/service/restart", "Bearer "+password)
		if status != http.StatusInternalServerError || !strings.Contains(body, `"error":"restart_failed"`) || !strings.Contains(body, "exit status 1") || strings.Contains(body, "EOF") {
			t.Fatalf("\nwanted:\n500 restart_failed with exit status 1\ngot:\n%d %s", status, body)
		}

		if got := controlAddressOf(t, cli, configDir, "work"); got == nil || *got != address {
			t.Fatalf("\nwanted:\nthe old build back at %s\ngot:\n%v", address, got)
		}
		status, _, body = networkRequest(t, http.MethodGet, address, "/service/status", "Bearer "+password)
		var after restartedStatus
		if err := json.Unmarshal([]byte(body), &after); err != nil || status != http.StatusOK || after.Version != "old-build" {
			t.Fatalf("\nwanted:\n200 from old-build at %s with the same password\ngot:\n%d %s", address, status, body)
		}
	})

	t.Run("should retry without listener socket flags when the installed build rejects --proxy-listener-fd", func(t *testing.T) {
		binary := buildMarasiVersion(t, "old-build")
		next := buildMarasiVersion(t, "legacy-build")
		cli := copyBuild(t, binary)
		configDir := serviceConfigDir(t)
		t.Cleanup(func() { runMarasi(cli, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		// The fallback frees both addresses before the successor binds them
		// again, so a port the kernel picked could go to another socket on
		// the host in between.
		controlPort := freePortOutsideEphemeralRange(t, "127.0.0.1")
		startControlAddressInstanceWith(t, binary, configDir, "work", net.JoinHostPort("127.0.0.1", controlPort),
			[]string{"MARASI_PASSWORD=" + testControlPassword}, "--address", "127.0.0.1", "--port", freePortOutsideEphemeralRange(t, "127.0.0.1"))
		socketPath := filepath.Join(configDir, "instances", "work.sock")
		before := readInstanceStatus(t, socketPath)
		controlAddress := *controlAddressOf(t, cli, configDir, "work")

		// Stand in for an older marasi binary that predates --proxy-listener-fd
		// and --control-listener-fd: reject them like Cobra, otherwise exec next.
		wrapper := filepath.Join(t.TempDir(), "legacy-marasi")
		script := "#!/bin/sh\n" +
			"for arg in \"$@\"; do\n" +
			"  case \"$arg\" in\n" +
			"    --proxy-listener-fd|--control-listener-fd)\n" +
			"      printf 'Error: unknown flag: %s\\n' \"$arg\" >&2\n" +
			"      exit 1\n" +
			"      ;;\n" +
			"  esac\n" +
			"done\n" +
			"exec \"" + next + "\" \"$@\"\n"
		writeExecutable(t, wrapper, script)
		installBuild(t, wrapper, binary)

		stdout, stderr, err := runMarasi(cli, "--json", "--config-dir", configDir, "--instance", "work", "service", "restart")
		if err != nil || stderr != "" {
			t.Fatalf("\nwanted:\nsuccessful fallback restart\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		after := readInstanceStatus(t, socketPath)
		if after.Version != "legacy-build" || after.Project != before.Project || after.ProxyListener == nil || *after.ProxyListener != *before.ProxyListener {
			t.Fatalf("\nwanted:\nlegacy-build serving %s at %s\ngot:\n%+v", before.Project, *before.ProxyListener, after)
		}
		if got := controlAddressOf(t, cli, configDir, "work"); got == nil || *got != controlAddress {
			t.Fatalf("\nwanted:\ncontrol listener network address %s\ngot:\n%v", controlAddress, got)
		}
		getViaProxy(t, *before.ProxyListener, "http://127.0.0.1:1/")
	})

	t.Run("should report pre-startup validation and flag errors from a service child over stdout instead of EOF", func(t *testing.T) {
		binary := buildMarasi(t)
		configDir := serviceConfigDir(t)
		project := filepath.Join(configDir, "child-error.marasi")
		missingProject := filepath.Join(configDir, "missing", "child-error.marasi")
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{
				name: "non-loopback control address without password or --no-password",
				args: []string{"--config-dir", configDir, "--instance", "work", "service", "start", "--project", project, "--service-child", "--address", "127.0.0.1", "--port", "0", "--control-address", "0.0.0.0:0"},
				want: "is beyond loopback: set a control password with --password, or pass --no-password to run without one",
			},
			{
				name: "pre-run project path resolution error",
				args: []string{"--config-dir", configDir, "--instance", "work", "service", "start", "--project", missingProject, "--service-child", "--address", "127.0.0.1", "--port", "0"},
				want: "resolving project parent directory",
			},
			{
				name: "unknown flag",
				args: []string{"--config-dir", configDir, "--instance", "work", "service", "start", "--project", project, "--service-child", "--unknown-child-flag"},
				want: "unknown flag: --unknown-child-flag",
			},
		} {
			stdout, _, err := runMarasiEnv(binary, nil, tc.args...)
			if exitCode(err) != 1 {
				t.Fatalf("\n%s:\nwanted:\nexit 1\ngot:\n%v", tc.name, err)
			}
			if !strings.HasPrefix(stdout, string(startupError)) || !strings.Contains(stdout[1:], tc.want) {
				t.Fatalf("\n%s:\nwanted:\nstdout starting with %q containing %q\ngot:\n%q", tc.name, string(startupError), tc.want, stdout)
			}
		}
	})
}
