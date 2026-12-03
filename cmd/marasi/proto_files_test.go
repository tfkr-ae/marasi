package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestProtoAddFilesCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	work := t.TempDir()
	for path, content := range map[string]string{
		"api/echo.proto":         "import \"sub/m.proto\";",
		"api/sub/m.proto":        "message M {}",
		"api/README.md":          "not a proto file",
		"lone/test/single.proto": "message S {}",
	} {
		full := filepath.Join(work, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Mkdir(filepath.Join(work, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name     string
		dir      string
		args     []string
		wantBody string
	}{
		{
			name: "should upload a directory's .proto files by their path inside it",
			dir:  work,
			args: []string{"api"},
			wantBody: `{"name":"echo","files":[{"path":"echo.proto","content":"import \"sub/m.proto\";"},` +
				`{"path":"sub/m.proto","content":"message M {}"}]}`,
		},
		{
			name:     "should upload a file by its path from the working directory",
			dir:      filepath.Join(work, "lone"),
			args:     []string{"test/single.proto"},
			wantBody: `{"name":"echo","files":[{"path":"test/single.proto","content":"message S {}"}]}`,
		},
		{
			name: "should upload a file outside the working directory by its name, alongside a directory",
			dir:  filepath.Join(work, "api"),
			args: []string{".", filepath.Join(work, "lone", "test", "single.proto")},
			wantBody: `{"name":"echo","files":[{"path":"echo.proto","content":"import \"sub/m.proto\";"},` +
				`{"path":"sub/m.proto","content":"message M {}"},{"path":"single.proto","content":"message S {}"}]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "proto", http.StatusOK, protoSchemaDetailBody+`,"change":"added"}`)
			args := append([]string{"--config-dir", configDir, "--instance", "proto", "proto", "add", "echo"}, test.args...)
			_, stderr, err := runMarasiInDir(binary, test.dir, args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v %s", err, stderr)
			}
			got := sent.snapshot()
			if got.Method != http.MethodPost || got.Path != "/proto/schema" || got.Body != test.wantBody {
				t.Fatalf("\nwanted:\nPOST /proto/schema %s\ngot:\n%s %s %s", test.wantBody, got.Method, got.Path, got.Body)
			}
			if want := "protobuf schema echo added (1 method)\n"; stderr != want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, stderr)
			}
		})
	}

	for _, test := range []struct {
		name string
		args []string
	}{
		{name: "should refuse files with a descriptor set", args: []string{"api", "--descriptor-set", filepath.Join(work, "api", "echo.proto")}},
		{name: "should refuse a directory with no .proto files", args: []string{"empty"}},
		{name: "should refuse a missing file", args: []string{"api/missing.proto"}},
		{name: "should refuse two files with the same path", args: []string{"api/echo.proto", filepath.Join(work, "api", "echo.proto")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "proto", http.StatusOK, "{}")
			args := append([]string{"--config-dir", configDir, "--instance", "proto", "proto", "add", "echo"}, test.args...)
			if _, _, err := runMarasiInDir(binary, work, args...); err == nil {
				t.Fatalf("\nwanted:\nan error\ngot:\nnil")
			}
			if got := sent.snapshot(); got.Method != "" {
				t.Fatalf("\nwanted:\nno request\ngot:\n%s %s", got.Method, got.Path)
			}
		})
	}
}
