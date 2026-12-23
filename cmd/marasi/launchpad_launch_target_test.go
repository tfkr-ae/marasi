package main

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchpadLaunchTargetCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	raw := []byte("GET /vhost HTTP/1.1\r\nHost: spoofed.internal\r\n\r\n")
	rawFile := filepath.Join(t.TempDir(), "request.raw")
	if err := os.WriteFile(rawFile, raw, 0o600); err != nil {
		t.Fatalf("writing raw request: %v", err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	const (
		launchpadID = "01938032-1b17-7243-b035-e6a9f4645904"
		launchID    = "01938034-298e-73dc-b640-eb321b621154"
	)
	started := `{"launch_id":"` + launchID + `","status":"pending"}` + "\n"

	t.Run("should encode explicit plain target without scheme", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, started)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--port", "8080", "--raw-file", rawFile, "--detach")
		wantBody := `{"raw":"` + encoded + `","target":{"host":"127.0.0.1","port":8080,"tls":false}}`
		got := sent.snapshot()
		if err != nil || stdout != "" || stderr != "launch "+launchID+" pending\n" || got.Method != http.MethodPost || got.Path != "/launchpad/"+launchpadID+"/launch" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nPOST %s body %q\ngot:\n%s %s body %q, stdout %q, stderr %q, err %v",
				"/launchpad/"+launchpadID+"/launch", wantBody, got.Method, got.Path, got.Body, stdout, stderr, err)
		}
	})

	t.Run("should encode explicit TLS target with SNI and omit unset port", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, started)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--tls", "--sni", "front.example", "--raw-file", rawFile, "--detach", "--json")
		wantBody := `{"raw":"` + encoded + `","target":{"host":"127.0.0.1","tls":true,"sni":"front.example"}}`
		got := sent.snapshot()
		if err != nil || stdout != started || stderr != "" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nstdout %q body %q\ngot:\nstdout %q stderr %q body %q err %v",
				started, wantBody, stdout, stderr, got.Body, err)
		}
	})

	t.Run("should encode target with agreeing scheme", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, started)

		_, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"launchpad", "launch", launchpadID, "--scheme", "https", "--host", "127.0.0.1", "--port", "8443", "--tls", "--raw-file", rawFile, "--detach")
		wantBody := `{"raw":"` + encoded + `","scheme":"https","target":{"host":"127.0.0.1","port":8443,"tls":true}}`
		if got := sent.snapshot(); err != nil || got.Body != wantBody {
			t.Fatalf("\nwanted:\nbody %q\ngot:\nbody %q, err %v", wantBody, got.Body, err)
		}
	})

	t.Run("should reject invalid target flag combinations before calling the instance", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			[]string{"launchpad", "launch", launchpadID, "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--port", "8080", "--scheme", "http", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--tls", "--scheme", "https", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--sni", "front.example", "--scheme", "https", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--sni", "front.example", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--port", "0", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--port", "70000", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--scheme", "https", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--tls", "--scheme", "http", "--raw-file", rawFile},
			[]string{"launchpad", "launch", launchpadID, "--host", "127.0.0.1", "--scheme", "ftp", "--raw-file", rawFile},
		))
	})

	t.Run("should document target flags in help output", func(t *testing.T) {
		stdout, stderr, err := runMarasi(binary, "launchpad", "launch", "--help")
		if err != nil {
			t.Fatalf("launchpad launch --help failed: %v (stderr: %s)", err, stderr)
		}
		for _, want := range []string{"--host", "--port", "--tls", "--sni", "--scheme"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("launchpad launch --help missing %q:\n%s", want, stdout)
			}
		}
	})
}
