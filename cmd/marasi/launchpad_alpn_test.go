package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchpadALPNFlag(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	rawFile := filepath.Join(t.TempDir(), "raw.bin")
	if err := os.WriteFile(rawFile, []byte("PRI"), 0o600); err != nil {
		t.Fatalf("writing raw request: %v", err)
	}
	const (
		launchpadID = "01938032-1b17-7243-b035-e6a9f4645904"
		connID      = "01938034-298e-73dc-b640-eb321b621154"
	)
	record := func(fields string) string {
		return `{"id":"` + connID + `","name":"c","host":"127.0.0.1","port":443,"tls":true,` + fields + `"state":"open","opened_at":"2026-12-24T01:00:00Z"}` + "\n"
	}

	t.Run("should encode --alpn in the raw launch target", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"launch_id":"`+connID+`","status":"pending"}`+"\n")
		for _, tc := range []struct{ flag, want string }{
			{"--alpn=h2,http/1.1", `"alpn":["h2","http/1.1"]`},
			{"--alpn=", `"alpn":[]`},
		} {
			_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
				"launchpad", "launch", launchpadID, "--raw", "--host", "127.0.0.1", "--tls", tc.flag, "--raw-file", rawFile, "--detach")
			want := `{"raw":"UFJJ","mode":"raw","target":{"host":"127.0.0.1","tls":true,` + tc.want + `}}`
			if got := sent.snapshot(); err != nil || got.Body != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s stderr %q err %v", want, got.Body, stderr, err)
			}
		}
	})

	t.Run("should encode --alpn on open and print the origin's choice on get", func(t *testing.T) {
		for _, tc := range []struct{ flag, request, response, want string }{
			{"--alpn=h2", `"alpn":["h2"]`, `"alpn":["h2"],"negotiated_alpn":"h2",`, "alpn: h2\nnegotiated_alpn: h2\n"},
			{"--alpn=", `"alpn":[]`, `"alpn":[],"negotiated_alpn":"",`, "alpn: -\nnegotiated_alpn: -\n"},
		} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, record(tc.response))
			_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
				"launchpad", "connection", "open", "--host", "127.0.0.1", "--tls", tc.flag)
			want := `{"host":"127.0.0.1","tls":true,` + tc.request + `}`
			if got := sent.snapshot(); err != nil || got.Body != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s stderr %q err %v", want, got.Body, stderr, err)
			}
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "launchpad", "connection", "get", connID)
			if err != nil || !strings.Contains(stdout, tc.want) {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s stderr %q err %v", tc.want, stdout, stderr, err)
			}
		}
	})

	t.Run("should refuse --alpn where it cannot apply before calling the instance", func(t *testing.T) {
		launch := []string{"launchpad", "launch", launchpadID, "--raw-file", rawFile, "--alpn", "h2"}
		open := []string{"launchpad", "connection", "open", "--host", "127.0.0.1"}
		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			append(launch[:len(launch):len(launch)], "--host", "127.0.0.1", "--tls"),
			append(launch[:len(launch):len(launch)], "--scheme", "https"),
			append(launch[:len(launch):len(launch)], "--raw", "--host", "127.0.0.1"),
			append(launch[:len(launch):len(launch)], "--raw", "--connection", connID),
			append(launch[:len(launch):len(launch)], "--raw", "--host", "127.0.0.1", "--tls", "--alpn", " h2"),
			append(open[:len(open):len(open)], "--alpn", "h2"),
			append(open[:len(open):len(open)], "--tls", "--protocol", "h2", "--alpn", "h2"),
		))
	})
}
