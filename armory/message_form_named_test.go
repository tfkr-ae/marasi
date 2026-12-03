package armory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoschema"
	"github.com/tfkr-ae/marasi/stream"
)

// echoProto defines two methods whose request types differ, so a payload
// in the path picks the type a message is encoded against.
const echoProto = `
syntax = "proto3";
package test;
message Ping { string name = 1; int32 count = 2; }
message Other { string label = 1; }
service Echo {
  rpc Say(Ping) returns (Ping);
  rpc Tag(Other) returns (Other);
}
`

// echoSchemas is echoProto compiled and indexed as one protobuf schema.
func echoSchemas(t *testing.T) stream.ProtoSchemas {
	t.Helper()
	set, err := protoschema.CompileProtoFiles(context.Background(), map[string]string{"echo.proto": echoProto})
	if err != nil {
		t.Fatal(err)
	}
	schema, err := protoschema.Compile(domain.ProtoSchema{Name: "echo", Kind: domain.ProtoSchemaFromProto, DescriptorSet: set, AddedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return protoschema.NewIndex([]*protoschema.Schema{schema})
}

// namedHead is grpcHead with path as its request target.
func namedHead(path string) string {
	return strings.Replace(grpcHead, "/test.Echo/Say", path, 1)
}

func TestManager_NamedMessages(t *testing.T) {
	schemas := echoSchemas(t)

	t.Run("should encode each request's named message against the schema for its rendered path, and record one with no schema or a field the type lacks", func(t *testing.T) {
		raw := namedHead("/test.Echo/@@Say@@") + "--- message named ---\nname: \"x\"\n"

		sent, failed := runWithSchemas(t, raw, "grpc", domain.ArmoryAttackHarpoon, map[string][]string{"methods": {"Say", "Tag", "Nope"}}, schemas)

		if len(sent) != 1 {
			t.Fatalf("sent requests\nwanted:\n1\ngot:\n%d %q", len(sent), sent)
		}
		if messages := envelopes(t, bodyOf(t, sent[0])); len(messages) != 1 || string(messages[0]) != "\x0a\x01x" {
			t.Fatalf("the sent message\nwanted:\n0a 01 78\ngot:\n% x", messages)
		}
		if len(failed) != 2 {
			t.Fatalf("failed attempts\nwanted:\n2\ngot:\n%d", len(failed))
		}
		errs := map[string]string{}
		for _, attempt := range failed {
			errs[attempt.Payloads[0].Value] = attempt.Error
		}
		if got := errs["Tag"]; !strings.Contains(got, "message 1: line 7 column 1") {
			t.Fatalf("the Tag attempt's error\nwanted:\nnaming message 1, line 7 column 1\ngot:\n%q", got)
		}
		if got := errs["Nope"]; !strings.Contains(got, "message 1 (line 6 column 1)") || !strings.Contains(got, "no protobuf schema") || !strings.Contains(got, "/test.Echo/Nope") {
			t.Fatalf("the Nope attempt's error\nwanted:\nnaming message 1, line 6 column 1, no schema and the path\ngot:\n%q", got)
		}
	})

	t.Run("should insert a payload in a bare numeric field as is", func(t *testing.T) {
		raw := grpcHead + "--- message named ---\ncount: @@1@@\n"

		sent, failed := runWithSchemas(t, raw, "grpc", domain.ArmoryAttackHarpoon, map[string][]string{"numbers": {"5", "-1", "five"}}, schemas)

		if len(sent) != 2 || len(failed) != 1 {
			t.Fatalf("sent and failed\nwanted:\n2 1\ngot:\n%d %d", len(sent), len(failed))
		}
		for i, want := range []string{"\x10\x05", "\x10\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01"} {
			if messages := envelopes(t, bodyOf(t, sent[i])); len(messages) != 1 || string(messages[0]) != want {
				t.Fatalf("request %d message\nwanted:\n% x\ngot:\n% x", i, want, messages)
			}
		}
		if !strings.Contains(failed[0].Error, "line 7 column 8") {
			t.Fatalf("the failed attempt's error\nwanted:\nnaming line 7 column 8\ngot:\n%q", failed[0].Error)
		}
	})

	quoting := []struct {
		name, message, value, want string
	}{
		{name: "inside a double-quoted string as a text-format string", message: `name: "@@x@@"`, value: "a\"b\\c'd\n\x00é", want: "a\"b\\c'd\n\x00é"},
		{name: "inside a single-quoted string as a text-format string", message: `name: '@@x@@'`, value: "a\"b\\c'd\n\x00é", want: "a\"b\\c'd\n\x00é"},
		{name: "inside a string as written when its chain ends in raw", message: `name: "@@x@@.raw()"`, value: `x\x41\'`, want: "xA'"},
	}
	for _, tt := range quoting {
		t.Run("should put a payload "+tt.name, func(t *testing.T) {
			want := tt.want
			raw := grpcHead + "--- message named ---\n" + tt.message + "\n"

			sent, failed := runWithSchemas(t, raw, "grpc", domain.ArmoryAttackHarpoon, map[string][]string{"words": {tt.value}}, schemas)

			if len(sent) != 1 || len(failed) != 0 {
				t.Fatalf("sent and failed\nwanted:\n1 0\ngot:\n%d %+v", len(sent), failed)
			}
			messages := envelopes(t, bodyOf(t, sent[0]))
			if len(messages) != 1 {
				t.Fatalf("messages\nwanted:\n1\ngot:\n%d", len(messages))
			}
			if got := stringField(t, messages[0]); got != want {
				t.Fatalf("field name\nwanted:\n%q\ngot:\n%q", want, got)
			}
		})
	}

	t.Run("should render a fallback written with text-format escapes to the bytes they spell", func(t *testing.T) {
		raw := grpcHead + "--- message named ---\nname: '@@a\\\\'b\\\\u00e9\"@@'\n"

		rendered, err := Render(raw, "grpc", schemas)
		if err != nil {
			t.Fatal(err)
		}
		if got := stringField(t, envelopes(t, bodyOf(t, rendered))[0]); got != "a'bé\"" {
			t.Fatalf("field name\nwanted:\n%q\ngot:\n%q", "a'bé\"", got)
		}
	})

	t.Run("should keep a protoscope separator in the protobuf text form when a schema matches", func(t *testing.T) {
		raw := grpcHead + "--- message ---\n1:LEN {\"@@x@@\"}\n--- message named compressed ---\ncount: 3\n"
		raw = strings.Replace(raw, "te: trailers", "grpc-encoding: gzip\r\nte: trailers", 1)

		sent, failed := runWithSchemas(t, raw, "grpc", domain.ArmoryAttackHarpoon, map[string][]string{"words": {"q"}}, schemas)

		if len(sent) != 1 || len(failed) != 0 {
			t.Fatalf("sent and failed\nwanted:\n1 0\ngot:\n%d %+v", len(sent), failed)
		}
		got := flaggedEnvelopes(t, bodyOf(t, sent[0]))
		if len(got) != 2 || string(got[0].payload) != "\x0a\x01q" || got[0].flags != 0 || got[1].flags != 1 {
			t.Fatalf("the messages\nwanted:\n0a 01 71, then one compressed\ngot:\n%+v", got)
		}
	})
}

func TestManager_ValidateNamedTemplate(t *testing.T) {
	raw := grpcHead + "--- message named ---\nname: \"@@x@@\"\n"

	t.Run("should accept a named message that encodes against the schema with its fallbacks", func(t *testing.T) {
		manager := &Manager{}
		manager.SetProtoSchemas(echoSchemas(t))
		if err := manager.ValidateTemplate(&domain.ArmoryTemplate{RawTemplate: raw, Framing: "grpc"}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("should refuse a named message whose method no schema defines", func(t *testing.T) {
		err := (&Manager{}).ValidateTemplate(&domain.ArmoryTemplate{RawTemplate: raw, Framing: "grpc"})
		if err == nil || !strings.Contains(err.Error(), "no protobuf schema") {
			t.Fatalf("\nwanted:\nno protobuf schema\ngot:\n%v", err)
		}
	})

	t.Run("should refuse a named message naming a field the type does not have, with its line and column", func(t *testing.T) {
		manager := &Manager{}
		manager.SetProtoSchemas(echoSchemas(t))
		err := manager.ValidateTemplate(&domain.ArmoryTemplate{RawTemplate: raw + "label: \"x\"\n", Framing: "grpc"})
		if err == nil || !strings.Contains(err.Error(), "line 8 column 1") {
			t.Fatalf("\nwanted:\nline 8 column 1\ngot:\n%v", err)
		}
	})
}

func TestMessageFormTemplate_Named(t *testing.T) {
	schemas := echoSchemas(t)
	// name "a\"b@" then the unknown field 99.
	payload := []byte{0x0a, 0x04, 'a', '"', 'b', '@', 0x98, 0x06, 0x05}

	t.Run("should write a message in its named form when a schema matches, and render back to its bytes", func(t *testing.T) {
		raw, ok := MessageFormTemplate(grpcHead, []TemplateMessage{{Payload: payload}}, schemas, "")
		if !ok {
			t.Fatal("no template")
		}
		want := grpcHead + "--- message named ---\nname: \"a\\\\\"b\\@\"\n99:VARINT 5\n"
		if raw != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, raw)
		}
		rendered, err := Render(raw, "grpc", schemas)
		if err != nil {
			t.Fatal(err)
		}
		if messages := envelopes(t, bodyOf(t, rendered)); len(messages) != 1 || string(messages[0]) != string(payload) {
			t.Fatalf("\nwanted:\n% x\ngot:\n% x", payload, messages)
		}
	})

	t.Run("should write the protobuf text form when forced, or when no schema matches", func(t *testing.T) {
		for _, tt := range []struct {
			schemas stream.ProtoSchemas
			form    stream.Form
		}{{schemas, stream.FormProtoscope}, {nil, ""}} {
			raw, ok := MessageFormTemplate(grpcHead, []TemplateMessage{{Payload: payload}}, tt.schemas, tt.form)
			if !ok || !strings.HasPrefix(raw, grpcHead+"--- message ---\n1:LEN") {
				t.Fatalf("\nwanted:\na protoscope message\ngot:\n%q", raw)
			}
		}
	})
}
