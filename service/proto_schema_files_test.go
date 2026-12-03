package service

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// protoFilesAdd is an add request for a schema named name from files, each
// a relative path and its contents.
func protoFilesAdd(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	type protoFile struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	request := struct {
		Name  string      `json:"name"`
		Files []protoFile `json:"files"`
	}{Name: name}
	for path, content := range files {
		request.Files = append(request.Files, protoFile{Path: path, Content: content})
	}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestProtoSchemaFromProtoFiles(t *testing.T) {
	t.Parallel()

	// name: "hi" as a test.Ping.
	ping := []byte{0x0a, 0x02, 'h', 'i'}

	t.Run("should compile files that import each other and the well-known types, and decode by name", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		call := f.capture(t, ping)
		status, body := f.post(t, "/proto/schema", protoFilesAdd(t, "echo", map[string]string{
			"test/echo.proto": `syntax = "proto3";
package test;
import "test/messages.proto";
service Echo { rpc PingPong(stream Ping) returns (stream Pong); }
`,
			"test/messages.proto": `syntax = "proto3";
package test;
import "google/protobuf/timestamp.proto";
message Ping { string name = 1; google.protobuf.Timestamp at = 2; }
message Pong { string text = 1; }
`,
		}))
		const wantServices = `"services":[{"name":"test.Echo","methods":[{"name":"PingPong","path":"/test.Echo/PingPong","input":"test.Ping","output":"test.Pong","client_streaming":true,"server_streaming":true}]}]`
		if status != http.StatusOK || !strings.Contains(body, `"source":"proto"`) || !strings.Contains(body, wantServices) || !strings.Contains(body, `"change":"added"`) {
			t.Fatalf("adding the schema\nwanted:\n200, proto, with %s\ngot:\n%d %s", wantServices, status, body)
		}
		assertTextRead(t, f.readText(t, "/stream/"+call.pair.String()+"/message/"+call.request.String()), "name: \"hi\"\n", "named")
	})

	t.Run("should refuse a clash with another schema", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		if status, body := f.post(t, "/proto/schema", protoFilesAdd(t, "echo", map[string]string{"echo.proto": echoProto})); status != http.StatusOK {
			t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		status, body := f.post(t, "/proto/schema", protoFilesAdd(t, "other", map[string]string{"other.proto": echoProto}))
		const wantClash = `{"error":"proto_schema_clash","message":"schema \"echo\" already defines /test.Echo/PingPong"}`
		if status != http.StatusConflict || strings.TrimSpace(body) != wantClash {
			t.Fatalf("a clashing schema\nwanted:\n409 %s\ngot:\n%d %s", wantClash, status, body)
		}
	})

	for _, test := range []struct {
		name        string
		request     string
		wantMessage string
	}{
		{
			name:        "should refuse a compile error with its file, line and column",
			request:     protoFilesAdd(t, "bad", map[string]string{"dir/bad.proto": "syntax = \"proto3\";\nmessage Ping {\n  strin name = 1;\n}\n"}),
			wantMessage: "dir/bad.proto:3:3: ",
		},
		{
			name:        "should refuse a missing import and name it",
			request:     protoFilesAdd(t, "bad", map[string]string{"a.proto": "syntax = \"proto3\";\nimport \"missing/b.proto\";\n"}),
			wantMessage: `a.proto:2:8: could not resolve path "missing/b.proto"`,
		},
		{
			name:        "should refuse both files and a descriptor set",
			request:     `{"name":"x","files":[{"path":"a.proto","content":""}],"descriptor_set":""}`,
			wantMessage: "a schema needs either files or a descriptor_set",
		},
		{
			name:        "should refuse an empty set of files",
			request:     `{"name":"x","files":[]}`,
			wantMessage: "a schema needs either files or a descriptor_set",
		},
		{
			name:        "should refuse a file with no path",
			request:     `{"name":"x","files":[{"path":"","content":"syntax = \"proto3\";"}]}`,
			wantMessage: "each file needs a path",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newStreamCheckpointFixture(t)
			status, body := f.post(t, "/proto/schema", test.request)
			var refusal struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if status != http.StatusBadRequest || json.Unmarshal([]byte(body), &refusal) != nil ||
				refusal.Error != "invalid_proto_schema" || !strings.Contains(refusal.Message, test.wantMessage) {
				t.Fatalf("\nwanted:\n400 invalid_proto_schema containing %q\ngot:\n%d %s", test.wantMessage, status, body)
			}
		})
	}
}

// echoProto is echoFile as .proto source.
const echoProto = `syntax = "proto3";
package test;
message Ping { string name = 1; }
message Pong { string text = 1; }
service Echo { rpc PingPong(stream Ping) returns (stream Pong); }
`
