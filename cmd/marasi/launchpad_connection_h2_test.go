package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestLaunchpadConnectionH2CLI(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	const connID = "01938034-298e-73dc-b640-eb321b621154"

	h2Record := `{"id":"` + connID + `","name":"h2-conn","host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","protocol":"h2","state":"open","opened_at":"2026-12-24T01:00:00Z"}` + "\n"
	h2List := `{"items":[{"id":"` + connID + `","name":"h2-conn","host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","protocol":"h2","state":"open","opened_at":"2026-12-24T01:00:00Z"}]}` + "\n"

	t.Run("should encode --protocol h2 on open for both TLS and plain h2c in human and json modes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, h2Record)

		// TLS + --protocol h2 (human)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "open", "--host", "127.0.0.1", "--port", "8443", "--tls", "--sni", "front.example", "--protocol", "h2", "--name", "h2-conn")
		wantTLSBody := `{"host":"127.0.0.1","port":8443,"tls":true,"sni":"front.example","protocol":"h2","name":"h2-conn"}`
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "launch connection "+connID+" opened\n" || got.Method != http.MethodPost || got.Path != "/launch/connection" || got.Body != wantTLSBody {
			t.Fatalf("\nwanted:\nPOST /launch/connection body %q stderr %q\ngot:\n%s %s body %q stdout %q stderr %q err %v",
				wantTLSBody, "launch connection "+connID+" opened\n", got.Method, got.Path, got.Body, stdout, stderr, err)
		}

		// Plain TCP (h2c) + --protocol h2 (--json)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "open", "--host", "127.0.0.1", "--protocol", "h2", "--json")
		wantH2CBody := `{"host":"127.0.0.1","tls":false,"protocol":"h2"}`
		got = sent.snapshot()
		if err != nil || stdout != h2Record || stderr != "" || got.Body != wantH2CBody {
			t.Fatalf("\nwanted:\nbody %q stdout %q\ngot:\nbody %q stdout %q stderr %q err %v",
				wantH2CBody, h2Record, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should display protocol h2 in list and get human output", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, h2List)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "connection", "list")
		if err != nil || stderr != "" {
			t.Fatalf("list failed: stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
		for _, want := range []string{"PROTOCOL", "h2", connID} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("list output missing %q:\n%s", want, stdout)
			}
		}

		getDir := serviceConfigDir(t)
		startCannedControlAPI(t, getDir, "work", http.StatusOK, h2Record)
		stdout, stderr, err = runMarasi(binary, "--config-dir", getDir, "--instance", "work",
			"launchpad", "connection", "get", connID)
		if err != nil || stderr != "" || !strings.Contains(stdout, "protocol: h2") {
			t.Fatalf("get output missing protocol: h2: stdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should reject invalid --protocol before calling instance and document --protocol in --help", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			[]string{"launchpad", "connection", "open", "--host", "127.0.0.1", "--protocol", "http3"},
			[]string{"launchpad", "connection", "open", "--host", "127.0.0.1", "--protocol", "http/1.1"},
		))

		stdout, stderr, err := runMarasi(binary, "launchpad", "connection", "open", "--help")
		if err != nil {
			t.Fatalf("launchpad connection open --help: %v (stderr: %s)", err, stderr)
		}
		for _, want := range []string{"--protocol", "h2"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("launchpad connection open --help missing %q:\n%s", want, stdout)
			}
		}
	})
}
