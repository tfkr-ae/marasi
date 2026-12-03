package main

import (
	"net/http"
	"testing"
)

func TestProtoFetchCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	response := `{"name":"api.example","source":"reflection","origin":"https://api.example","method_count":3,"added_at":"2026-12-03T10:00:00Z","services":[],"messages":[],"change":"added"}`

	for _, test := range []struct {
		name     string
		args     []string
		wantBody string
	}{
		{
			name:     "should fetch a schema from an origin",
			args:     []string{"proto", "fetch", "https://api.example"},
			wantBody: `{"origin":"https://api.example"}`,
		},
		{
			name:     "should send a name and headers",
			args:     []string{"proto", "fetch", "https://api.example", "--name", "api", "-H", "Authorization: Bearer t", "-H", "X-A: b"},
			wantBody: `{"origin":"https://api.example","name":"api","headers":["Authorization: Bearer t","X-A: b"]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "fetch", http.StatusOK, response)
			args := append([]string{"--config-dir", configDir, "--instance", "fetch"}, test.args...)
			stdout, stderr, err := runMarasi(binary, args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v %s", err, stderr)
			}
			got := sent.snapshot()
			if got.Method != http.MethodPost || got.Path != "/proto/schema/fetch" || got.Body != test.wantBody {
				t.Fatalf("\nwanted:\nPOST /proto/schema/fetch %s\ngot:\n%s %s %s", test.wantBody, got.Method, got.Path, got.Body)
			}
			const wantStderr = "protobuf schema api.example added from https://api.example (3 methods)\n"
			if stdout != "" || stderr != wantStderr {
				t.Fatalf("\nwanted:\nstderr %q\ngot:\nstdout %q, stderr %q", wantStderr, stdout, stderr)
			}
		})
	}

	t.Run("should report a refused fetch with the API's error", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "none", http.StatusUnprocessableEntity, `{"error":"no_reflection_service","message":"the origin serves no gRPC reflection service"}`)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "none", "--json", "proto", "fetch", "https://api.example")
		assertJSONCommandError(t, stdout, stderr, err, `fetching protobuf schema: no_reflection_service: the origin serves no gRPC reflection service`)
	})
}
