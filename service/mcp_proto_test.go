package service

import (
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
)

func TestMCPProtoTools(t *testing.T) {
	t.Parallel()

	const echoProto = `syntax = "proto3";
package test;
message Ping { string name = 1; }
message Pong { string text = 1; }
service Echo { rpc PingPong(stream Ping) returns (stream Pong); }
`

	t.Run("should add a schema, read captured messages by name with it, and remove it", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		call := f.capture(t, []byte{0x0a, 0x02, 'h', 'i'})
		client, token := connectMCPTo(t, f.control)
		message := map[string]any{"pair_id": call.pair, "id": call.request, "form": "named"}
		client.refuse(t, "stream_get", message, "no_protobuf_schema")

		added := mcpCall[protoSchemaAdded](t, client, "proto_add", map[string]any{
			"name": "echo", "files": []map[string]any{{"path": "echo.proto", "content": echoProto}}, "project_token": token,
		})
		if added.Name != "echo" || added.Source != "proto" || added.Change != marasi.ProtoSchemaAdded || len(added.Services) != 1 {
			t.Fatalf("\nwanted:\necho added from proto with 1 service\ngot:\n%+v", added)
		}
		read := mcpCall[streamMessageWithText](t, client, "stream_get", message)
		if deref(read.Text) != "name: \"hi\"\n" || deref(read.Form) != "named" {
			t.Fatalf("\nwanted:\n%q in named\ngot:\n%q in %s", "name: \"hi\"\n", deref(read.Text), deref(read.Form))
		}

		list := mcpCall[protoSchemaList](t, client, "proto_list", nil)
		if len(list.Items) != 1 || list.Items[0].Name != "echo" || list.Items[0].MethodCount != 1 {
			t.Fatalf("\nwanted:\nonly echo, with 1 method\ngot:\n%+v", list)
		}
		schema := mcpCall[protoSchemaDetail](t, client, "proto_get", map[string]any{"name": "echo"})
		if len(schema.Services) != 1 || schema.Services[0].Methods[0].Path != "/test.Echo/PingPong" || len(schema.Messages) != 2 {
			t.Fatalf("\nwanted:\n/test.Echo/PingPong and 2 messages\ngot:\n%+v", schema)
		}

		removed := mcpCall[protoSchemaChangedEvent](t, client, "proto_remove", map[string]any{"name": "echo", "project_token": token})
		if removed.Name != "echo" || removed.Change != marasi.ProtoSchemaRemoved {
			t.Fatalf("\nwanted:\necho removed\ngot:\n%+v", removed)
		}
	})

	t.Run("should replace a schema with a descriptor set, and refuse a clash or a bad schema", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		client, token := connectMCPTo(t, f.control)
		add := func(name string, fields map[string]any) map[string]any {
			arguments := map[string]any{"name": name, "project_token": token}
			for field, value := range fields {
				arguments[field] = value
			}
			return arguments
		}
		client.call(t, "proto_add", add("a/b", map[string]any{"descriptor_set": descriptorSet(t, echoFile)}))
		replaced := mcpCall[protoSchemaAdded](t, client, "proto_add", add("a/b", map[string]any{"descriptor_set": descriptorSet(t, otherEchoFile)}))
		if replaced.Change != marasi.ProtoSchemaReplaced || replaced.Source != "descriptor-set" {
			t.Fatalf("\nwanted:\nreplaced from descriptor-set\ngot:\n%+v", replaced)
		}
		if schema := mcpCall[protoSchemaDetail](t, client, "proto_get", map[string]any{"name": "a/b"}); schema.Name != "a/b" {
			t.Fatalf("\nwanted:\na/b\ngot:\n%s", schema.Name)
		}

		client.refuse(t, "proto_add", add("other", map[string]any{"descriptor_set": descriptorSet(t, echoFile)}), "proto_schema_clash")
		client.refuse(t, "proto_add", add("other", nil), "invalid_proto_schema")
		message := client.refuse(t, "proto_add", add("other", map[string]any{"files": []map[string]any{{"path": "bad.proto", "content": "message {"}}}), "invalid_proto_schema")
		if !strings.Contains(message, "bad.proto:1:") {
			t.Fatalf("\nwanted:\nthe file and line of the error\ngot:\n%s", message)
		}
		client.refuse(t, "proto_get", map[string]any{"name": "missing"}, "not_found")
		client.refuse(t, "proto_remove", map[string]any{"name": "missing", "project_token": token}, "not_found")
	})

	t.Run("should fetch a schema by reflection, and refuse a bad or silent origin", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		client, token := connectMCPTo(t, f.control)
		origin := newReflectionOrigin(t, "v1")
		fetched := mcpCall[protoSchemaAdded](t, client, "proto_fetch", map[string]any{
			"origin": origin.URL, "name": "echo", "headers": []string{"Authorization: Bearer token"}, "project_token": token,
		})
		if fetched.Name != "echo" || fetched.Source != "reflection" || fetched.Origin != origin.URL || fetched.MethodCount != 1 {
			t.Fatalf("\nwanted:\necho from reflection of %s\ngot:\n%+v", origin.URL, fetched)
		}
		origin.mu.Lock()
		headers := origin.headers
		origin.mu.Unlock()
		if len(headers) != 1 || headers[0].Get("Authorization") != "Bearer token" {
			t.Fatalf("\nwanted:\n1 call with Authorization: Bearer token\ngot:\n%v", headers)
		}
		client.refuse(t, "proto_fetch", map[string]any{"origin": "ftp://example.com", "project_token": token}, "invalid_proto_fetch")
		client.refuse(t, "proto_fetch", map[string]any{"origin": newReflectionOrigin(t).URL, "project_token": token}, "no_reflection_service")
	})

	t.Run("should refuse a missing or stale project token", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		client, _ := connectMCPTo(t, f.control)
		for name, arguments := range map[string]map[string]any{
			"proto_add":    {"name": "echo", "descriptor_set": descriptorSet(t, echoFile)},
			"proto_fetch":  {"origin": "http://127.0.0.1:1"},
			"proto_remove": {"name": "echo"},
		} {
			client.refuse(t, name, arguments, "invalid_arguments")
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		}
		client.refuse(t, "proto_list", map[string]any{"project_token": "stale.0"}, "project_changed")
		client.refuse(t, "proto_get", map[string]any{"name": "echo", "project_token": "stale.0"}, "project_changed")
	})
}
