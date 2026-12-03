package main

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

const protoSchemaDetailBody = `{"name":"echo","source":"descriptor-set","method_count":1,"added_at":"2026-12-03T10:00:00Z",` +
	`"services":[{"name":"test.Echo","methods":[{"name":"PingPong","path":"/test.Echo/PingPong","input":"test.Ping","output":"test.Pong","client_streaming":true,"server_streaming":false}]}],` +
	`"messages":["test.Ping","test.Pong"]`

func TestProtoCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	set := []byte{0x0a, 0x00}
	setFile := filepath.Join(t.TempDir(), "echo.pb")
	if err := os.WriteFile(setFile, set, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name       string
		args       []string
		response   string
		wantMethod string
		wantPath   string
		wantBody   string
		wantStdout string
		wantStderr string
	}{
		{
			name:       "should list schemas with their source and method count",
			args:       []string{"proto", "list"},
			response:   `{"items":[{"name":"echo","source":"descriptor-set","method_count":1,"added_at":"2026-12-03T10:00:00Z"},{"name":"api.example","source":"reflection","origin":"https://api.example","method_count":12,"added_at":"2026-12-03T11:00:00Z"}]}`,
			wantMethod: http.MethodGet,
			wantPath:   "/proto/schema",
			wantStdout: "NAME         SOURCE                          METHODS  ADDED AT\n" +
				"echo         descriptor-set                  1        2026-12-03T10:00:00Z\n" +
				"api.example  reflection https://api.example  12       2026-12-03T11:00:00Z\n" +
				"NAME         SOURCE                          METHODS  ADDED AT\n",
		},
		{
			name:       "should get a schema's services, methods and message types",
			args:       []string{"proto", "get", "echo"},
			response:   protoSchemaDetailBody + "}",
			wantMethod: http.MethodGet,
			wantPath:   "/proto/schema/echo",
			wantStdout: "name: echo\nsource: descriptor-set\nadded_at: 2026-12-03T10:00:00Z\nservices:\n" +
				"  test.Echo\n    PingPong(stream test.Ping) returns (test.Pong)  /test.Echo/PingPong\n" +
				"messages:\n  test.Ping\n  test.Pong\n",
		},
		{
			name:       "should add a schema from a descriptor set",
			args:       []string{"proto", "add", "echo", "--descriptor-set", setFile},
			response:   protoSchemaDetailBody + `,"change":"added"}`,
			wantMethod: http.MethodPost,
			wantPath:   "/proto/schema",
			wantBody:   `{"name":"echo","descriptor_set":"` + base64.StdEncoding.EncodeToString(set) + `"}`,
			wantStderr: "protobuf schema echo added (1 method)\n",
		},
		{
			name:       "should say when an add replaced a schema",
			args:       []string{"proto", "add", "echo", "--descriptor-set", setFile},
			response:   protoSchemaDetailBody + `,"change":"replaced"}`,
			wantMethod: http.MethodPost,
			wantPath:   "/proto/schema",
			wantBody:   `{"name":"echo","descriptor_set":"` + base64.StdEncoding.EncodeToString(set) + `"}`,
			wantStderr: "protobuf schema echo replaced (1 method)\n",
		},
		{
			name:       "should remove a schema",
			args:       []string{"proto", "remove", "a b"},
			response:   `{"name":"a b","change":"removed"}`,
			wantMethod: http.MethodDelete,
			wantPath:   "/proto/schema/a b",
			wantStderr: "protobuf schema a b removed\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "proto", http.StatusOK, test.response)
			args := append([]string{"--config-dir", configDir, "--instance", "proto"}, test.args...)
			stdout, stderr, err := runMarasi(binary, args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v %s", err, stderr)
			}
			got := sent.snapshot()
			if got.Method != test.wantMethod || got.Path != test.wantPath || got.Body != test.wantBody {
				t.Fatalf("\nwanted:\n%s %s %s\ngot:\n%s %s %s", test.wantMethod, test.wantPath, test.wantBody, got.Method, got.Path, got.Body)
			}
			if stdout != test.wantStdout || stderr != test.wantStderr {
				t.Fatalf("\nwanted:\nstdout %q, stderr %q\ngot:\nstdout %q, stderr %q", test.wantStdout, test.wantStderr, stdout, stderr)
			}
		})
	}

	t.Run("should pass the response through in JSON mode", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		body := `{"items":[]}` + "\n"
		startCannedControlAPI(t, configDir, "json", http.StatusOK, body)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "json", "--json", "proto", "list")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q\ngot:\nstdout %q, stderr %q, %v", body, stdout, stderr, err)
		}
	})

	t.Run("should report a refused add with the API's error", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "clash", http.StatusConflict, `{"error":"proto_schema_clash","message":"schema \"echo\" already defines /test.Echo/PingPong"}`)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "clash", "--json", "proto", "add", "other", "--descriptor-set", setFile)
		assertJSONCommandError(t, stdout, stderr, err, `adding protobuf schema: proto_schema_clash: schema "echo" already defines /test.Echo/PingPong`)
	})

	t.Run("should need a descriptor set to add", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		if _, _, err := runMarasi(binary, "--config-dir", configDir, "proto", "add", "echo"); err == nil {
			t.Fatalf("\nwanted:\nan error\ngot:\nnil")
		}
	})
}
