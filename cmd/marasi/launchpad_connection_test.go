package main

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchpadConnectionCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	const (
		launchpadID = "01938032-1b17-7243-b035-e6a9f4645904"
		connID      = "01938034-298e-73dc-b640-eb321b621154"
		launchID    = "01938035-398e-73dc-b640-eb321b621155"
	)

	openRecord := `{"id":"` + connID + `","name":"edge-conn","host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","state":"open","opened_at":"2026-12-24T01:00:00Z"}` + "\n"
	closedRecord := `{"id":"` + connID + `","name":"edge-conn","host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","state":"closed","reason":"user","opened_at":"2026-12-24T01:00:00Z","closed_at":"2026-12-24T01:05:00Z"}` + "\n"
	listRecord := `{"items":[{"id":"` + connID + `","name":"edge-conn","host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","state":"open","opened_at":"2026-12-24T01:00:00Z"}]}` + "\n"

	t.Run("should open a launch connection in human and json modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, openRecord)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "open", "--host", "127.0.0.1", "--port", "8443", "--tls", "--sni", "front.example", "--name", "edge-conn")
		wantBody := `{"host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","name":"edge-conn"}`
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "launch connection "+connID+" opened\n" || got.Method != http.MethodPost || got.Path != "/launch/connection" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nPOST /launch/connection body %q stderr %q\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				wantBody, "launch connection "+connID+" opened\n", got.Method, got.Path, got.Body, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "open", "--host", "127.0.0.1", "--json")
		wantPlainBody := `{"host":"127.0.0.1","tls":false}`
		got = sent.snapshot()
		if err != nil || stdout != openRecord || stderr != "" || got.Body != wantPlainBody {
			t.Fatalf("\nwanted:\nbody %q stdout %q\ngot:\nbody %q stdout %q stderr %q err %v",
				wantPlainBody, openRecord, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should surface 502 upstream_error and cause message in human mode on open failure", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadGateway,
			`{"error":"upstream_error","message":"dial tcp 127.0.0.1:9: connect: connection refused"}`)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "open", "--host", "127.0.0.1", "--port", "9")
		if err == nil || stdout != "" || !strings.Contains(stderr, "upstream_error") || !strings.Contains(stderr, "connection refused") {
			t.Fatalf("\nwanted:\nnon-zero error with upstream_error and cause\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should list open launch connections in human table and json modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, listRecord)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "list")
		got := sent.snapshot()
		if err != nil || stderr != "" || got.Method != http.MethodGet || got.Path != "/launch/connection" {
			t.Fatalf("list human failed: %s %s stdout=%q stderr=%q err=%v", got.Method, got.Path, stdout, stderr, err)
		}
		for _, want := range []string{"ID", "NAME", "HOST", "PORT", "TLS", "SNI", "STATE", connID, "edge-conn", "127.0.0.1", "8443", "true", "front.example", "open"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("list output missing %q:\n%s", want, stdout)
			}
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "list", "--json")
		if err != nil || stdout != listRecord || stderr != "" {
			t.Fatalf("list --json: stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should get an open or closed launch connection in human and json modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, closedRecord)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "get", connID)
		got := sent.snapshot()
		if err != nil || stderr != "" || got.Method != http.MethodGet || got.Path != "/launch/connection/"+connID {
			t.Fatalf("get human failed: %s %s stdout=%q stderr=%q err=%v", got.Method, got.Path, stdout, stderr, err)
		}
		for _, want := range []string{
			"id: " + connID,
			"name: edge-conn",
			"host: 127.0.0.1",
			"port: 8443",
			"tls: true",
			"sni: front.example",
			"state: closed",
			"reason: user",
			"opened_at: 2026-12-24T01:00:00Z",
			"closed_at: 2026-12-24T01:05:00Z",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("get output missing %q:\n%s", want, stdout)
			}
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "get", connID, "--json")
		if err != nil || stdout != closedRecord || stderr != "" {
			t.Fatalf("get --json: stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should close a launch connection and surface connection_closed and not_found errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, closedRecord)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "close", connID)
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "launch connection "+connID+" closed\n" || got.Method != http.MethodPost || got.Path != "/launch/connection/"+connID+"/close" {
			t.Fatalf("close human failed: %s %s stdout=%q stderr=%q err=%v", got.Method, got.Path, stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "close", connID, "--json")
		if err != nil || stdout != closedRecord || stderr != "" {
			t.Fatalf("close --json: stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}

		// 409 connection_closed
		conflictDir := serviceConfigDir(t)
		startCannedControlAPI(t, conflictDir, "work", http.StatusConflict, `{"error":"connection_closed","id":"`+connID+`","state":"closed","reason":"origin_closed"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", conflictDir, "--instance", "work",
			"launchpad", "connection", "close", connID)
		if err == nil || stdout != "" || !strings.Contains(stderr, "connection_closed") {
			t.Fatalf("expected connection_closed error, got stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}

		// 404 not_found
		nfDir := serviceConfigDir(t)
		startCannedControlAPI(t, nfDir, "work", http.StatusNotFound, `{"error":"not_found"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", nfDir, "--instance", "work",
			"launchpad", "connection", "get", connID)
		if err == nil || stdout != "" || !strings.Contains(stderr, "not_found") {
			t.Fatalf("expected not_found error, got stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should encode --connection on launchpad launch (including 0-byte stdin) and surface busy/closed errors", func(t *testing.T) {
		raw := []byte("GET /reuse HTTP/1.1\r\nHost: x\r\n\r\n")
		rawFile := filepath.Join(t.TempDir(), "raw.bin")
		if err := os.WriteFile(rawFile, raw, 0o600); err != nil {
			t.Fatalf("writing raw file: %v", err)
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		started := `{"launch_id":"` + launchID + `","status":"pending"}` + "\n"

		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, started)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--raw-file", rawFile, "--detach")
		wantBody := `{"raw":"` + encoded + `","mode":"raw","connection_id":"` + connID + `"}`
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "launch "+launchID+" pending\n" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nbody %q\ngot:\nbody %q stdout %q stderr %q err %v", wantBody, got.Body, stdout, stderr, err)
		}

		// No --raw-file, and stdin is /dev/null, a character device: nothing is read.
		stdout, stderr, err = runMarasiWithStdin(binary, "", "--config-dir", configDir, "--instance", "work",
			"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--read-timeout", "0s", "--detach", "--json")
		wantEmptyBody := `{"raw":"","mode":"raw","connection_id":"` + connID + `","read_timeout_ms":0}`
		got = sent.snapshot()
		if err != nil || stdout != started || stderr != "" || got.Body != wantEmptyBody {
			t.Fatalf("\nwanted:\nbody %q\ngot:\nbody %q stdout %q stderr %q err %v", wantEmptyBody, got.Body, stdout, stderr, err)
		}

		// 409 connection_busy on launch.
		busyDir := serviceConfigDir(t)
		startCannedControlAPI(t, busyDir, "work", http.StatusConflict, `{"error":"connection_busy"}`)
		stdout, stderr, err = runMarasiWithStdin(binary, "", "--config-dir", busyDir, "--instance", "work",
			"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--detach")
		if err == nil || stdout != "" || !strings.Contains(stderr, "connection_busy") {
			t.Fatalf("expected connection_busy error, got stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should reject invalid connection flags before calling instance", func(t *testing.T) {
		rawFile := filepath.Join(t.TempDir(), "raw.bin")
		_ = os.WriteFile(rawFile, []byte("GET / HTTP/1.1\r\n\r\n"), 0o600)

		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			[]string{"launchpad", "connection", "open"},
			[]string{"launchpad", "connection", "open", "--host", "127.0.0.1", "--sni", "front.example"},
			[]string{"launchpad", "connection", "open", "--host", "127.0.0.1", "--port", "70000"},
			[]string{"launchpad", "connection", "open", "--host", "127.0.0.1", "--port", "0"},
			[]string{"launchpad", "connection", "get"},
			[]string{"launchpad", "connection", "get", "not-a-uuid"},
			[]string{"launchpad", "connection", "close"},
			[]string{"launchpad", "connection", "close", "not-a-uuid"},
			[]string{"launchpad", "launch", launchpadID, "--raw", "--connection", "not-a-uuid", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--host", "127.0.0.1", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--scheme", "http", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--tls", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--port", "80", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--raw", "--connection", connID, "--sni", "x.test", "--raw-file", rawFile},
		))
	})

	t.Run("should document connection subcommands and --connection in help output", func(t *testing.T) {
		stdout, stderr, err := runMarasi(binary, "launchpad", "connection", "--help")
		if err != nil {
			t.Fatalf("launchpad connection --help: %v (stderr: %s)", err, stderr)
		}
		for _, want := range []string{"open", "list", "get", "close"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("launchpad connection --help missing %q:\n%s", want, stdout)
			}
		}

		stdout, stderr, err = runMarasi(binary, "launchpad", "launch", "--help")
		if err != nil {
			t.Fatalf("launchpad launch --help: %v (stderr: %s)", err, stderr)
		}
		if !strings.Contains(stdout, "--connection") {
			t.Fatalf("launchpad launch --help missing --connection:\n%s", stdout)
		}
	})
}
