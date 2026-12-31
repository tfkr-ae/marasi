package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func runMarasiEnv(binary string, env []string, args ...string) (stdout, stderr string, err error) {
	return runCommand(marasiEnvCommand(binary, env, args...))
}

// marasiEnvCommand is the binary with env added to an environment that has no
// MARASI_ variables of its own, so the test decides every one.
func marasiEnvCommand(binary string, env []string, args ...string) *exec.Cmd {
	command := exec.Command(binary, args...)
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "MARASI_") {
			command.Env = append(command.Env, variable)
		}
	}
	command.Env = append(command.Env, env...)
	return command
}

// exitCode is the exit status of a finished command: 0 for no error, -1 for
// a command that did not run.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// remoteInstance is a real service instance reachable at a network address,
// and a CLI config dir on a stand-in for a second machine.
type remoteInstance struct {
	binary    string
	configDir string // the instance machine's config dir
	cliDir    string // the CLI's config dir, which holds no instance
	url       string // the network address as a --remote URL
	password  string // the instance's control password
}

// startRemoteInstance starts instance work with a network address on
// 127.0.0.1, guarded by testControlPassword, and reads its address through
// the socket.
func startRemoteInstance(t *testing.T, binary string) remoteInstance {
	t.Helper()
	configDir := serviceConfigDir(t)
	startControlAddressInstance(t, binary, configDir, "work", "127.0.0.1:0")
	return remoteInstance{
		binary:    binary,
		configDir: configDir,
		cliDir:    t.TempDir(),
		url:       "http://" + *controlAddressOf(t, binary, configDir, "work"),
		password:  testControlPassword,
	}
}

// local runs a command against the instance through its socket.
func (r remoteInstance) local(args ...string) (stdout, stderr string, err error) {
	return runMarasiEnv(r.binary, nil, append([]string{"--config-dir", r.configDir, "--instance", "work"}, args...)...)
}

// remote runs a command against the instance over --remote with
// MARASI_PASSWORD, from the CLI's own config dir.
func (r remoteInstance) remote(args ...string) (stdout, stderr string, err error) {
	return runMarasiEnv(r.binary, []string{"MARASI_PASSWORD=" + r.password}, append([]string{"--config-dir", r.cliDir, "--remote", r.url}, args...)...)
}

func TestRemote(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	instance := startRemoteInstance(t, binary)

	// service status adds the CLI's version and API level over --remote; see
	// TestRemoteAPILevelWarning.
	t.Run("should give the same output over --remote as over the socket", func(t *testing.T) {
		for _, args := range [][]string{
			{"traffic", "list"},
			{"traffic", "list", "--json"},
			{"listener", "status", "--json"},
			{"scope", "check", "https://example.com/", "--json"},
			{"traffic", "get", "00000000-0000-0000-0000-000000000000"},
			{"traffic", "get", "00000000-0000-0000-0000-000000000000", "--json"},
		} {
			wantOut, wantErr, wantRunErr := instance.local(args...)
			gotOut, gotErr, gotRunErr := instance.remote(args...)
			if gotOut != wantOut || gotErr != wantErr || exitCode(gotRunErr) != exitCode(wantRunErr) {
				t.Fatalf("\nwanted:\n%v: stdout %q stderr %q exit %d\ngot:\nstdout %q stderr %q exit %d", args, wantOut, wantErr, exitCode(wantRunErr), gotOut, gotErr, exitCode(gotRunErr))
			}
		}
	})
}

func TestRemoteSelection(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	instance := startRemoteInstance(t, binary)
	localStatus, _, err := instance.local("service", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	wantStatus := strings.TrimSuffix(localStatus, "}\n") + `,"cli_version":"dev","cli_api":1}` + "\n"

	t.Run("should reach the instance named by MARASI_REMOTE, or by --remote over it", func(t *testing.T) {
		for _, test := range []struct {
			name string
			env  []string
			args []string
		}{
			{name: "MARASI_REMOTE", env: []string{"MARASI_REMOTE=" + instance.url, "MARASI_PASSWORD=" + instance.password}},
			{name: "--remote over MARASI_REMOTE", env: []string{"MARASI_REMOTE=http://127.0.0.1:1", "MARASI_PASSWORD=" + instance.password}, args: []string{"--remote", instance.url}},
			{name: "--password", args: []string{"--remote", instance.url, "--password", instance.password}},
			{name: "--password over MARASI_PASSWORD", env: []string{"MARASI_PASSWORD=wrong"}, args: []string{"--remote", instance.url, "--password", instance.password}},
		} {
			args := append([]string{"--config-dir", instance.cliDir}, test.args...)
			stdout, stderr, err := runMarasiEnv(binary, test.env, append(args, "service", "status", "--json")...)
			if err != nil || stdout != wantStatus || stderr != "" {
				t.Fatalf("\nwanted:\n%s: %s\ngot:\nstdout %q stderr %q error %v", test.name, wantStatus, stdout, stderr, err)
			}
		}
	})

	t.Run("should print an authentication error when the control password is wrong or missing", func(t *testing.T) {
		for _, test := range []struct {
			name string
			env  []string
			args []string
			want string
		}{
			{name: "a wrong --password", args: []string{"--password", "wrong"}, want: "control password rejected by " + instance.url + ": check --password or MARASI_PASSWORD"},
			{name: "a wrong MARASI_PASSWORD", env: []string{"MARASI_PASSWORD=wrong"}, want: "control password rejected by " + instance.url + ": check --password or MARASI_PASSWORD"},
			{name: "no password", want: "control password rejected by " + instance.url + ": the instance needs one: pass --password or set MARASI_PASSWORD"},
		} {
			args := append([]string{"--config-dir", instance.cliDir, "--remote", instance.url}, test.args...)
			for _, command := range [][]string{{"service", "status"}, {"traffic", "list"}, {"events"}, {"service", "restart"}} {
				stdout, stderr, err := runMarasiEnv(binary, test.env, append(args, command...)...)
				if exitCode(err) != 1 || stdout != "" || !strings.Contains(stderr, "Error: "+test.want+"\n") {
					t.Fatalf("\nwanted:\n%s %v: %s\ngot:\nstdout %q stderr %q error %v", test.name, command, test.want, stdout, stderr, err)
				}
				stdout, stderr, err = runMarasiEnv(binary, test.env, append(append(args, command...), "--json")...)
				assertJSONCommandError(t, stdout, stderr, err, test.want)
			}
		}
	})

	t.Run("should say no instance answers at a remote URL nothing listens on", func(t *testing.T) {
		stdout, stderr, err := runMarasiEnv(binary, []string{"MARASI_PASSWORD=" + instance.password}, "--config-dir", instance.cliDir, "--remote", "http://127.0.0.1:1", "service", "restart")
		want := "Error: no instance answers at http://127.0.0.1:1\n"
		if exitCode(err) != 1 || stdout != "" || !strings.HasSuffix(stderr, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should skip the local socket-path length check", func(t *testing.T) {
		longDir := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
		stdout, stderr, err := runMarasiEnv(binary, []string{"MARASI_PASSWORD=" + instance.password}, "--config-dir", longDir, "--remote", instance.url, "service", "status", "--json")
		if err != nil || stdout != wantStatus || stderr != "" {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q error %v", wantStatus, stdout, stderr, err)
		}
	})

	t.Run("should refuse service start and service list with --remote", func(t *testing.T) {
		for _, test := range []struct {
			env  []string
			args []string
			want string
		}{
			{args: []string{"--remote", instance.url, "service", "start"}, want: "marasi service start acts on this machine and does not accept --remote"},
			{args: []string{"--remote", instance.url, "service", "list"}, want: "marasi service list acts on this machine and does not accept --remote"},
			{env: []string{"MARASI_REMOTE=" + instance.url}, args: []string{"service", "list"}, want: "marasi service list acts on this machine and does not accept MARASI_REMOTE"},
		} {
			env := append([]string{"MARASI_PASSWORD=" + instance.password}, test.env...)
			args := append([]string{"--config-dir", instance.cliDir}, test.args...)
			stdout, stderr, err := runMarasiEnv(binary, env, args...)
			if exitCode(err) != 1 || stdout != "" || stderr != "Error: "+test.want+"\n" {
				t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q error %v", test.want, stdout, stderr, err)
			}
			stdout, stderr, err = runMarasiEnv(binary, env, append(args, "--json")...)
			assertJSONCommandError(t, stdout, stderr, err, test.want)
		}
		if _, err := os.Stat(filepath.Join(instance.cliDir, "instances")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nno local instance\ngot:\n%v", err)
		}
	})

	t.Run("should stream events over --remote", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("os.Interrupt cannot be sent to a Windows process")
		}
		stdoutReader, stdoutWriter, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stdoutReader.Close()
			stdoutWriter.Close()
		})
		command := exec.Command(binary, "--json", "--config-dir", instance.cliDir, "--remote", instance.url, "events")
		command.Env = append(os.Environ(), "MARASI_PASSWORD="+instance.password)
		command.Stdout = stdoutWriter
		var stderr bytes.Buffer
		command.Stderr = &stderr
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if command.ProcessState == nil {
				command.Process.Kill()
				command.Wait()
			}
		})
		lines := make(chan string)
		go func() {
			reader := bufio.NewReader(stdoutReader)
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					close(lines)
					return
				}
				lines <- line
			}
		}()

		// Wait for the initial stream.connected event before creating a launchpad.
		select {
		case line := <-lines:
			if !strings.HasPrefix(line, `{"event":"stream.connected","id":"`) || !strings.HasSuffix(line, `","data":{}}`+"\n") {
				t.Fatalf("\nwanted:\nstream.connected\ngot:\n%s", line)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("events over --remote did not emit stream.connected")
		}
		if _, stderr, err := instance.remote("launchpad", "create", "--name", "remote", "--json"); err != nil {
			t.Fatalf("creating launchpad: %v\n%s", err, stderr)
		}
		select {
		case line := <-lines:
			if !strings.HasPrefix(line, `{"event":"launchpad.created"`) {
				t.Fatalf("\nwanted:\nlaunchpad.created\ngot:\n%s", line)
			}
			if err := command.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := command.Wait(); err != nil || stderr.String() != "" {
				t.Fatalf("\nwanted:\nexit 0 and empty stderr\ngot:\n%v %q", err, stderr.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("events over --remote printed no launchpad.created event")
		}
	})
}

// startCannedRemoteAPI serves a canned control API at a network address and
// returns its URL and the requests it received.
func startCannedRemoteAPI(t *testing.T) (string, *cannedControlRequest) {
	t.Helper()
	return startCannedRemoteAPIHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	})
}

// startCannedRemoteAPIHandler serves handle at a network address and returns
// its URL and the requests it received.
func startCannedRemoteAPIHandler(t *testing.T, handle http.HandlerFunc) (string, *cannedControlRequest) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := &cannedControlRequest{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestBody, _ := io.ReadAll(r.Body)
		got.mu.Lock()
		got.Method, got.Path, got.Body = r.Method, r.URL.Path, string(requestBody)
		got.history = append(got.history, got.controlRequest)
		got.mu.Unlock()
		handle(w, r)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return "http://" + listener.Addr().String(), got
}

func TestRemoteUsageErrors(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	remote, sent := startCannedRemoteAPI(t)

	t.Run("should fail before any request on --instance with a remote or an invalid remote URL", func(t *testing.T) {
		for _, test := range []struct {
			env  []string
			args []string
			want string
		}{
			{env: []string{"MARASI_PASSWORD=secret"}, args: []string{"--remote", remote, "--instance", "work", "service", "status"}, want: "--remote and --instance cannot be used together"},
			{env: []string{"MARASI_PASSWORD=secret"}, args: []string{"--remote", "ftp://" + strings.TrimPrefix(remote, "http://"), "service", "status"}, want: "must start with http:// or https://"},
			{env: []string{"MARASI_PASSWORD=secret"}, args: []string{"--remote", remote + "?password=secret", "service", "status"}, want: "must not have a user, query, or fragment"},
		} {
			args := append([]string{"--config-dir", t.TempDir()}, test.args...)
			stdout, stderr, err := runMarasiEnv(binary, test.env, args...)
			if exitCode(err) != 1 || stdout != "" || !strings.Contains(stderr, test.want) {
				t.Fatalf("\nwanted:\nusage error %q for %v\ngot:\nstdout %q stderr %q error %v", test.want, test.args, stdout, stderr, err)
			}
			stdout, stderr, err = runMarasiEnv(binary, test.env, append(args, "--json")...)
			assertJSONCommandError(t, stdout, stderr, err, test.want)
			if got := sent.requests(); len(got) != 0 {
				t.Fatalf("\nwanted:\nno request for %v\ngot:\n%v", test.args, got)
			}
		}
	})

	t.Run("should send the remote URL's host and the control password as a bearer from --password or MARASI_PASSWORD, and none without one", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		requests := make(chan *http.Request, 1)
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- r
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"items":[],"next_cursor":null}`)
		})}
		go server.Serve(listener)
		t.Cleanup(func() { server.Close() })
		address := listener.Addr().String()

		for _, test := range []struct {
			name string
			env  []string
			args []string
			want string
		}{
			{name: "MARASI_PASSWORD", env: []string{"MARASI_PASSWORD=env secret"}, want: "Bearer env secret"},
			{name: "--password", args: []string{"--password", "flag secret"}, want: "Bearer flag secret"},
			{name: "--password over MARASI_PASSWORD", env: []string{"MARASI_PASSWORD=env secret"}, args: []string{"--password", "flag secret"}, want: "Bearer flag secret"},
			{name: "no password", want: ""},
		} {
			args := append([]string{"--config-dir", t.TempDir(), "--remote", "http://" + address + "/prefix/"}, test.args...)
			_, stderr, err := runMarasiEnv(binary, test.env, append(args, "traffic", "list", "--json", "--limit", "5")...)
			if err != nil {
				t.Fatalf("traffic list with %s: %v\n%s", test.name, err, stderr)
			}
			got := <-requests
			_, hasAuthorization := got.Header["Authorization"]
			if got.Host != address || got.URL.Path != "/prefix/traffic" || got.URL.Query().Get("limit") != "5" || got.Header.Get("Authorization") != test.want || hasAuthorization != (test.want != "") {
				t.Fatalf("\nwanted:\n%s: Host %s, /prefix/traffic?limit=5, %q\ngot:\nHost %s, %s?%s, %q", test.name, address, test.want, got.Host, got.URL.Path, got.URL.RawQuery, got.Header.Get("Authorization"))
			}
		}
	})
}

func TestRemoteStop(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should stop the instance and return once its network address refuses connections", func(t *testing.T) {
		instance := startRemoteInstance(t, binary)
		address := strings.TrimPrefix(instance.url, "http://")

		stdout, stderr, err := instance.remote("service", "stop")
		if want := "instance work stopped successfully\n"; err != nil || stdout != "" || stderr != want {
			t.Fatalf("\nwanted:\nstderr %q\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
		if conn, err := net.Dial("tcp", address); err == nil {
			conn.Close()
			t.Fatalf("\nwanted:\n%s refuses connections\ngot:\na connection", address)
		}
		want := "Error: instance work is not running\n"
		if _, stderr, err := instance.local("service", "status"); exitCode(err) != 1 || !strings.HasSuffix(stderr, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\nstderr %q error %v", want, stderr, err)
		}
	})

	t.Run("should return once the instance has released its lock", func(t *testing.T) {
		instance := startRemoteInstance(t, binary)
		if _, stderr, err := instance.remote("service", "stop"); err != nil {
			t.Fatalf("service stop: %v\n%s", err, stderr)
		}
		lock, err := acquireInstanceLock(filepath.Join(instance.configDir, "instances", "work.lock"))
		if err != nil {
			t.Fatalf("\nwanted:\nthe instance lock free\ngot:\n%v", err)
		}
		lock.Close()
	})

	t.Run("should keep waiting while a stopping instance briefly answers 500 internal_server_error", func(t *testing.T) {
		var phase atomic.Int32 // 0=running, 1=shutting down (500), 2=stopped (502)
		var statusCalls atomic.Int32
		remote, _ := startCannedRemoteAPIHandler(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/service/stop":
				phase.Store(1)
				w.WriteHeader(http.StatusAccepted)
			case phase.Load() == 1:
				if statusCalls.Add(1) >= 2 {
					phase.Store(2)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"error":"internal_server_error"}`)
			case phase.Load() == 2:
				w.WriteHeader(http.StatusBadGateway)
			default:
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"status":"running","instance":"work"}`)
			}
		})
		stdout, stderr, err := runMarasi(binary, "--remote", remote, "service", "stop")
		if want := "instance work stopped successfully\n"; err != nil || stdout != "" || stderr != want || statusCalls.Load() < 2 {
			t.Fatalf("\nwanted:\nstderr %q after polling past 500s\ngot:\nstdout %q stderr %q calls %d error %v", want, stdout, stderr, statusCalls.Load(), err)
		}
	})

	t.Run("should return when a reverse proxy in front of the instance answers 502", func(t *testing.T) {
		var stopped atomic.Bool
		remote, _ := startCannedRemoteAPIHandler(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case stopped.Load():
				w.WriteHeader(http.StatusBadGateway)
			case r.URL.Path == "/service/stop":
				stopped.Store(true)
				w.WriteHeader(http.StatusAccepted)
			default:
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"status":"running","instance":"work"}`)
			}
		})
		done := make(chan struct{})
		var stdout, stderr string
		var err error
		go func() {
			defer close(done)
			stdout, stderr, err = runMarasiEnv(binary, []string{"MARASI_PASSWORD=secret"}, "--config-dir", t.TempDir(), "--remote", remote, "service", "stop")
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("\nwanted:\nservice stop returns\ngot:\nstill waiting after 10s")
		}
		if want := "instance work stopped successfully\n"; err != nil || stdout != "" || stderr != want {
			t.Fatalf("\nwanted:\nstderr %q\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should print the stopped instance as JSON", func(t *testing.T) {
		instance := startRemoteInstance(t, binary)
		stdout, stderr, err := instance.remote("service", "stop", "--json")
		if want := `{"instance":"work","status":"stopped"}` + "\n"; err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should say no instance answers when nothing listens at the remote URL", func(t *testing.T) {
		stdout, stderr, err := runMarasiEnv(binary, []string{"MARASI_PASSWORD=secret"}, "--config-dir", t.TempDir(), "--remote", "http://127.0.0.1:1", "service", "stop")
		if want := "Error: no instance answers at http://127.0.0.1:1\n"; exitCode(err) != 1 || stdout != "" || stderr != want {
			t.Fatalf("\nwanted:\n%q\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})
}

func TestRemoteAPILevelWarning(t *testing.T) {
	t.Parallel()

	instance := startRemoteInstance(t, sharedBuild(t, "old-build"))
	cli := sharedBuild(t, "new-build")
	localStatus, _, err := instance.local("service", "status")
	if err != nil {
		t.Fatal(err)
	}
	localJSON, _, err := instance.local("service", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	remote := func(binary string, args ...string) (string, string, error) {
		return runMarasiEnv(binary, []string{"MARASI_PASSWORD=" + instance.password}, append([]string{"--config-dir", instance.cliDir, "--remote", instance.url, "service", "status"}, args...)...)
	}

	t.Run("should show both versions and levels and not warn when only the versions differ", func(t *testing.T) {
		stdout, stderr, err := remote(cli)
		wantOut := localStatus + "cli version: new-build\ncli api: 1\n"
		if err != nil || stdout != wantOut || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q, empty stderr\ngot:\nstdout %q stderr %q error %v", wantOut, stdout, stderr, err)
		}
		if !strings.Contains(localStatus, "\napi: 1\n") {
			t.Fatalf("\nwanted:\nlocal status with api: 1\ngot:\n%s", localStatus)
		}
	})

	t.Run("should put both versions and levels in the --json body with no warning", func(t *testing.T) {
		stdout, stderr, err := remote(cli, "--json")
		want := strings.TrimSuffix(localJSON, "}\n") + `,"cli_version":"new-build","cli_api":1}` + "\n"
		if err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
		if !strings.Contains(localJSON, `"version":"old-build","api":1,`) {
			t.Fatalf("\nwanted:\nlocal status with api 1\ngot:\n%s", localJSON)
		}
	})

	t.Run("should show both versions and levels and no warning when they match", func(t *testing.T) {
		stdout, stderr, err := remote(instance.binary)
		if want := localStatus + "cli version: old-build\ncli api: 1\n"; err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\n%q\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
		stdout, stderr, err = remote(instance.binary, "--json")
		if want := strings.TrimSuffix(localJSON, "}\n") + `,"cli_version":"old-build","cli_api":1}` + "\n"; err != nil || stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})
}

func TestRemoteChromePathOS(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	// An instance machine whose operating system is not this one, so the
	// default cannot come from the CLI's own machine.
	instanceOS := "linux"
	if runtime.GOOS == "linux" {
		instanceOS = "windows"
	}
	remote, sent := startCannedRemoteAPIHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/service/status" {
			io.WriteString(w, `{"status":"running","os":"`+instanceOS+`"}`)
			return
		}
		io.WriteString(w, "{}")
	})

	t.Run("should default --os to the instance's operating system over --remote", func(t *testing.T) {
		for _, command := range []string{"add", "remove"} {
			sent.reset()
			_, stderr, err := runMarasiEnv(binary, []string{"MARASI_PASSWORD=secret"}, "--config-dir", t.TempDir(), "--remote", remote, "chrome", "path", command, "--path", "/opt/chrome")
			if err != nil {
				t.Fatalf("chrome path %s: %v\n%s", command, err, stderr)
			}
			want := `{"os":"` + instanceOS + `","path":"/opt/chrome"}`
			if got := sent.snapshot(); got.Path != "/chrome/path" || got.Body != want {
				t.Fatalf("\nwanted:\n/chrome/path %s\ngot:\n%s %s", want, got.Path, got.Body)
			}
		}
	})

	t.Run("should send an explicit --os over --remote without reading the status", func(t *testing.T) {
		sent.reset()
		_, stderr, err := runMarasiEnv(binary, []string{"MARASI_PASSWORD=secret"}, "--config-dir", t.TempDir(), "--remote", remote, "chrome", "path", "add", "--os", "darwin", "--path", "/opt/chrome")
		if err != nil {
			t.Fatalf("chrome path add: %v\n%s", err, stderr)
		}
		want := []controlRequest{{Method: http.MethodPost, Path: "/chrome/path", Body: `{"os":"darwin","path":"/opt/chrome"}`}}
		if got := sent.requests(); !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should refuse a default --os when the instance reports no operating system", func(t *testing.T) {
		older, _ := startCannedRemoteAPIHandler(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"status":"running"}`)
		})
		want := "the instance does not report its operating system: pass --os"
		stdout, stderr, err := runMarasiEnv(binary, []string{"MARASI_PASSWORD=secret"}, "--config-dir", t.TempDir(), "--remote", older, "chrome", "path", "add", "--path", "/opt/chrome")
		if exitCode(err) != 1 || stdout != "" || stderr != "Error: "+want+"\n" {
			t.Fatalf("\nwanted:\n%s\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})
}

// listenerAddresses are the addresses an instance's listeners are bound to.
type listenerAddresses struct {
	ProxyListener   string `json:"proxy_listener"`
	ControlListener string `json:"control_listener"`
}

// restartListeners reads the addresses of instance's listeners over its
// socket, and fails unless both are active.
func restartListeners(t *testing.T, instance remoteInstance) listenerAddresses {
	t.Helper()
	stdout, stderr, err := instance.local("service", "status", "--json")
	if err != nil {
		t.Fatalf("reading service status: %v\n%s", err, stderr)
	}
	var addresses listenerAddresses
	if err := json.Unmarshal([]byte(stdout), &addresses); err != nil || addresses.ProxyListener == "" || addresses.ControlListener == "" {
		t.Fatalf("\nwanted:\nproxy and control listeners active\ngot:\n%s %v", stdout, err)
	}
	return addresses
}

func TestRemoteRestart(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("restart fixture renames over a running executable")
	}

	t.Run("should restart the instance onto its installed build over --remote", func(t *testing.T) {
		binary := buildMarasiVersion(t, "old-build")
		next := buildMarasiVersion(t, "new-build")
		instance := startRemoteInstance(t, binary)
		installBuild(t, next, binary)
		before := restartListeners(t, instance)

		stdout, stderr, err := instance.remote("--json", "service", "restart")
		if err != nil || stderr != "" {
			t.Fatalf("restart: stdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		var result struct {
			Instance      string  `json:"instance"`
			Status        string  `json:"status"`
			Version       string  `json:"version"`
			ProxyListener *string `json:"proxy_listener"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil || result.Instance != "work" || result.Status != "restarted" || result.Version != "new-build" {
			t.Fatalf("\nwanted:\nwork restarted on new-build\ngot:\n%s %v", stdout, err)
		}
		if result.ProxyListener == nil || *result.ProxyListener != before.ProxyListener {
			t.Fatalf("\nwanted:\nsuccessor on proxy listener %s\ngot:\n%s", before.ProxyListener, stdout)
		}
		stdout, stderr, err = instance.remote("--json", "service", "status")
		if err != nil || !strings.Contains(stdout, `"version":"new-build"`) {
			t.Fatalf("\nwanted:\nnew-build at the same address and password\ngot:\nstdout %q stderr %q error %v", stdout, stderr, err)
		}
		if after := restartListeners(t, instance); after != before {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", before, after)
		}

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "origin") }))
		defer origin.Close()
		proxyURL, err := url.Parse("http://" + before.ProxyListener)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableCompression: true}}
		proxied, err := client.Get(origin.URL)
		if err != nil {
			t.Fatalf("\nwanted:\nthe successor's proxy listener on %s answers\ngot:\n%v", before.ProxyListener, err)
		}
		body, _ := io.ReadAll(proxied.Body)
		proxied.Body.Close()
		if proxied.StatusCode != http.StatusOK || string(body) != "origin" {
			t.Fatalf("\nwanted:\n200 origin\ngot:\n%d %q", proxied.StatusCode, body)
		}
	})
}
