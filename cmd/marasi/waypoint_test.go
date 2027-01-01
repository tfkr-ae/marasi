package main

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWaypointCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	for _, test := range []struct {
		name       string
		instance   string
		args       []string
		response   string
		method     string
		wantPath   string
		body       string
		wantStdout string
		wantStderr string
	}{
		{
			name:       "should list waypoints as blocks",
			instance:   "list",
			args:       []string{"waypoint", "list"},
			response:   `{"items":[{"hostname":"a.example:80","override":"127.0.0.1:8080"},{"hostname":"z.example:443","override":"[::1]:9000"}],"text":"127.0.0.1:8080 a.example:80\n[::1]:9000 z.example:443\n"}` + "\n",
			method:     http.MethodGet,
			wantPath:   "/waypoint",
			wantStdout: "hostname: a.example:80\noverride: 127.0.0.1:8080\n\nhostname: z.example:443\noverride: [::1]:9000\n",
		},
		{
			name:       "should show stored hosts text verbatim",
			instance:   "show",
			args:       []string{"waypoint", "show"},
			response:   `{"items":[{"hostname":"app.internal","override":"10.0.0.5"}],"text":"# lab\n10.0.0.5 app.internal\n"}` + "\n",
			method:     http.MethodGet,
			wantPath:   "/waypoint",
			wantStdout: "# lab\n10.0.0.5 app.internal\n",
		},
		{
			name:       "should add a host-only waypoint",
			instance:   "add",
			args:       []string{"waypoint", "add", "--hostname", "example.com", "--override", "10.0.0.5"},
			response:   `{"items":[{"hostname":"example.com","override":"10.0.0.5"}],"text":"10.0.0.5 example.com"}` + "\n",
			method:     http.MethodPost,
			wantPath:   "/waypoint",
			body:       `{"hostname":"example.com","override":"10.0.0.5"}`,
			wantStderr: "waypoint example.com added\n",
		},
		{
			name:       "should update a waypoint",
			instance:   "update",
			args:       []string{"waypoint", "update", "--hostname", "example.com:443", "--override", "127.0.0.1:9000"},
			response:   `{"items":[{"hostname":"example.com:443","override":"127.0.0.1:9000"}],"text":"127.0.0.1:9000 example.com:443"}` + "\n",
			method:     http.MethodPost,
			wantPath:   "/waypoint/update",
			body:       `{"hostname":"example.com:443","override":"127.0.0.1:9000"}`,
			wantStderr: "waypoint example.com:443 updated\n",
		},
		{
			name:       "should remove a waypoint",
			instance:   "remove",
			args:       []string{"waypoint", "remove", "--hostname", "example.com"},
			response:   `{"items":[],"text":""}` + "\n",
			method:     http.MethodDelete,
			wantPath:   "/waypoint",
			body:       `{"hostname":"example.com"}`,
			wantStderr: "waypoint example.com removed\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, test.instance, http.StatusOK, test.response)
			args := append([]string{"--config-dir", configDir, "--instance", test.instance}, test.args...)

			stdout, stderr, err := runMarasi(binary, args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			got := sent.snapshot()
			if got.Method != test.method || got.Path != test.wantPath || got.Body != test.body || got.ContentType != requestContentType(test.body) {
				t.Fatalf("\nwanted:\n%s %s body %q content type %q\ngot:\n%s %s body %q content type %q", test.method, test.wantPath, test.body, requestContentType(test.body), got.Method, got.Path, got.Body, got.ContentType)
			}
			if stdout != test.wantStdout || stderr != test.wantStderr {
				t.Fatalf("\nwanted:\nstdout %q, stderr %q\ngot:\nstdout %q, stderr %q", test.wantStdout, test.wantStderr, stdout, stderr)
			}
		})
	}

	t.Run("should set hosts text from --file and from stdin", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "setfile", http.StatusOK, `{"items":[{"hostname":"app.internal","override":"10.0.0.5"}],"text":"# lab\n10.0.0.5 app.internal\n"}`+"\n")
		hostsFile := filepath.Join(t.TempDir(), "hosts")
		if err := os.WriteFile(hostsFile, []byte("# lab\n10.0.0.5 app.internal\n"), 0o600); err != nil {
			t.Fatalf("writing hosts file: %v", err)
		}
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "setfile", "waypoint", "set", "--file", hostsFile)
		if err != nil || stdout != "" || stderr != "waypoints updated\n" {
			t.Fatalf("\nwanted:\nstderr confirmation\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
		got := sent.snapshot()
		wantBody := `{"text":"# lab\n10.0.0.5 app.internal\n"}`
		if got.Method != http.MethodPut || got.Path != "/waypoint/text" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nPUT /waypoint/text %s\ngot:\n%s %s %s", wantBody, got.Method, got.Path, got.Body)
		}

		// Stdin mode.
		sentStdin := startCannedControlAPI(t, configDir, "setstdin", http.StatusOK, `{"items":[],"text":""}`+"\n")
		cmd := exec.Command(binary, "--config-dir", configDir, "--instance", "setstdin", "waypoint", "set")
		cmd.Stdin = strings.NewReader("10.0.0.5 piped.internal\n")
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("waypoint set stdin: %v (stderr: %s)", err, errBuf.String())
		}
		gotStdin := sentStdin.snapshot()
		if gotStdin.Method != http.MethodPut || gotStdin.Path != "/waypoint/text" || gotStdin.Body != `{"text":"10.0.0.5 piped.internal\n"}` {
			t.Fatalf("\nwanted:\nPUT /waypoint/text with stdin\ngot:\n%s %s %s", gotStdin.Method, gotStdin.Path, gotStdin.Body)
		}
	})
}

func TestWaypointCommandContract(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	hostsFile := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsFile, []byte("10.0.0.5 app.internal\n"), 0o600); err != nil {
		t.Fatalf("writing hosts file: %v", err)
	}

	t.Run("should pass successful responses through byte for byte in JSON mode", func(t *testing.T) {
		assertJSONPassthrough(t, binary, [][]string{
			{"waypoint", "list"},
			{"waypoint", "show"},
			{"waypoint", "set", "--file", hostsFile},
			{"waypoint", "add", "--hostname", "example.com:443", "--override", "127.0.0.1:8080"},
			{"waypoint", "update", "--hostname", "example.com:443", "--override", "127.0.0.1:9000"},
			{"waypoint", "remove", "--hostname", "example.com:443"},
		}...)
	})

	t.Run("should normalize unavailable instances and API errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "missing", "waypoint", "list", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "instance missing is not running")

		for _, test := range []struct {
			args      []string
			operation string
		}{
			{[]string{"waypoint", "list"}, "listing waypoints"},
			{[]string{"waypoint", "show"}, "showing waypoints"},
			{[]string{"waypoint", "set", "--file", hostsFile}, "setting waypoints"},
			{[]string{"waypoint", "add", "--hostname", "example.com:443", "--override", "127.0.0.1:8080"}, "adding waypoint"},
			{[]string{"waypoint", "update", "--hostname", "example.com:443", "--override", "127.0.0.1:9000"}, "updating waypoint"},
			{[]string{"waypoint", "remove", "--hostname", "example.com:443"}, "removing waypoint"},
		} {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "api", http.StatusConflict, `{"error":"waypoint_already_exists"}`)
			args := append([]string{"--config-dir", configDir, "--instance", "api", "--json"}, test.args...)
			stdout, stderr, err := runMarasi(binary, args...)
			assertJSONCommandError(t, stdout, stderr, err, test.operation+": waypoint_already_exists")
		}
	})

	t.Run("should surface line-numbered validation errors on waypoint set", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "bad", http.StatusBadRequest, `{"error":"invalid_waypoint_request","message":"line 2: duplicate waypoint \"app.internal\" (first defined on line 1)","errors":[{"line":2,"message":"duplicate waypoint \"app.internal\" (first defined on line 1)"}]}`)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "bad", "waypoint", "set", "--file", hostsFile)
		if err == nil || !strings.Contains(stderr, "line 2: duplicate waypoint") {
			t.Fatalf("\nwanted:\nerror with line 2 duplicate message\ngot:\nstderr=%q err=%v", stderr, err)
		}
	})

	t.Run("should leave an empty list and empty show silent", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "empty", http.StatusOK, `{"items":[],"text":""}`+"\n")
		for _, sub := range []string{"list", "show"} {
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "empty", "waypoint", sub)
			if err != nil || stdout != "" || stderr != "" {
				t.Fatalf("%s:\nwanted:\nempty streams, nil error\ngot:\nstdout %q, stderr %q, error %v", sub, stdout, stderr, err)
			}
		}
	})
}

func TestWaypointCommandLifecycle(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })

	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "start", "--project-name", "waypoint-cli", "--port", "0"); err != nil {
		t.Fatalf("starting service: %v", err)
	}

	// Set full hosts text with comments, optional :port, and multi-host grouping via --file.
	hostsFile := filepath.Join(t.TempDir(), "waypoints.hosts")
	initialText := "# staging\n10.0.0.5 app.internal api.internal # shared\n"
	if err := os.WriteFile(hostsFile, []byte(initialText), 0o600); err != nil {
		t.Fatalf("writing hosts file: %v", err)
	}
	if _, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "set", "--file", hostsFile); err != nil || stderr != "waypoints updated\n" {
		t.Fatalf("\nwanted:\nstderr %q, nil error\ngot:\nstderr %q, err %v", "waypoints updated\n", stderr, err)
	}
	stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "show")
	if err != nil || stdout != initialText || stderr != "" {
		t.Fatalf("showing waypoints:\nwanted:\n%q\ngot:\nstdout=%q stderr=%q err=%v", initialText, stdout, stderr, err)
	}

	// Surgical add with optional :port preserves comments and existing lines.
	if _, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "add", "--hostname", "db.internal:5432", "--override", "10.0.0.9:5432"); err != nil || stderr != "waypoint db.internal:5432 added\n" {
		t.Fatalf("adding waypoint: stderr %q, error %v", stderr, err)
	}
	// Surgical update splits one host off a multi-host line.
	if _, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "update", "--hostname", "app.internal", "--override", "127.0.0.1:8443"); err != nil || stderr != "waypoint app.internal updated\n" {
		t.Fatalf("updating waypoint: stderr %q, error %v", stderr, err)
	}
	// Surgical remove keeps comments and siblings.
	if _, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "remove", "--hostname", "db.internal:5432"); err != nil || stderr != "waypoint db.internal:5432 removed\n" {
		t.Fatalf("removing waypoint: stderr %q, error %v", stderr, err)
	}
	wantText := "# staging\n10.0.0.5 api.internal # shared\n127.0.0.1:8443 app.internal\n"
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "show")
	if err != nil || stdout != wantText || stderr != "" {
		t.Fatalf("showing updated waypoints:\nwanted:\n%q\ngot:\nstdout=%q stderr=%q err=%v", wantText, stdout, stderr, err)
	}

	// Invalid hosts text via stdin fails with line-numbered error and leaves saved text untouched.
	badCmd := exec.Command(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "set")
	badCmd.Stdin = strings.NewReader("10.0.0.5 ok.internal\nb.internal a.internal\na.internal b.internal\n")
	var badOut, badErr bytes.Buffer
	badCmd.Stdout, badCmd.Stderr = &badOut, &badErr
	if err := badCmd.Run(); err == nil || !strings.Contains(badErr.String(), "line 3") {
		t.Fatalf("\nwanted:\ncycle error on line 3\ngot:\nerr=%v stderr=%q", err, badErr.String())
	}

	// Clearing via empty stdin works.
	clearCmd := exec.Command(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "set")
	clearCmd.Stdin = strings.NewReader("")
	if out, err := clearCmd.CombinedOutput(); err != nil {
		t.Fatalf("clearing waypoints via empty stdin: %v (%s)", err, out)
	}
	stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "waypoint", "list")
	if err != nil || stdout != "" || stderr != "" {
		t.Fatalf("listing cleared waypoints: stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
}
