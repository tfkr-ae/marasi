package service

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// echoFile is the definitions of the stream fixture's gRPC origin, whose
// path is /test.Echo/PingPong:
//
//	syntax = "proto3";
//	package test;
//	message Ping { string name = 1; }
//	message Pong { string text = 1; }
//	service Echo { rpc PingPong(stream Ping) returns (stream Pong); }
const echoFile = `
name: "echo.proto" package: "test" syntax: "proto3"
message_type { name: "Ping" field { name: "name" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "name" } }
message_type { name: "Pong" field { name: "text" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "text" } }
service { name: "Echo" method { name: "PingPong" input_type: ".test.Ping" output_type: ".test.Pong" client_streaming: true server_streaming: true } }
`

// otherEchoFile defines the same method in another file.
const otherEchoFile = `
name: "other.proto" package: "test" syntax: "proto3"
message_type { name: "Other" }
service { name: "Echo" method { name: "PingPong" input_type: ".test.Other" output_type: ".test.Other" } }
`

// descriptorSet is the files, each a FileDescriptorProto in text format,
// as a base64 serialized FileDescriptorSet.
func descriptorSet(t *testing.T, files ...string) string {
	t.Helper()
	var set descriptorpb.FileDescriptorSet
	for _, text := range files {
		file := &descriptorpb.FileDescriptorProto{}
		if err := prototext.Unmarshal([]byte(text), file); err != nil {
			t.Fatal(err)
		}
		set.File = append(set.File, file)
	}
	data, err := proto.Marshal(&set)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(data)
}

// send makes a control request and returns the status and body.
func (f *streamCheckpointFixture) send(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, f.control.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(data)
}

// capturedCall is a gRPC call through the fixture, held and forwarded so
// its message IDs are known, then stored.
type capturedCall struct {
	pair, request, response uuid.UUID
}

// capture makes one call through the fixture carrying payload, and waits
// until its request and response messages are stored.
func (f *streamCheckpointFixture) capture(t *testing.T, payload []byte) capturedCall {
	t.Helper()
	if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":true}`); status != http.StatusOK {
		t.Fatalf("turning the switch on\nwanted:\n200\ngot:\n%d %s", status, body)
	}
	body, sender := io.Pipe()
	responses := f.call(t, body, -1)
	go func() { _, _ = sender.Write(grpcFrame(payload)) }()
	request := f.held(t, 1)[0]
	f.post(t, "/checkpoint/"+request.ID.String()+"/forward", `{}`)
	f.receive(t)
	response := <-responses
	reply := f.held(t, 1)[0]
	f.post(t, "/checkpoint/"+reply.ID.String()+"/forward", `{}`)
	sender.Close()
	trailers := f.heldTrailers(t, 1)[0]
	f.post(t, "/checkpoint/"+trailers.ID.String()+"/forward", `{}`)
	_, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":false}`); status != http.StatusOK {
		t.Fatalf("turning the switch off\nwanted:\n200\ngot:\n%d %s", status, body)
	}
	call := capturedCall{pair: request.PairID, request: request.ID, response: reply.ID}
	for _, id := range []uuid.UUID{call.request, call.response} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, _ := f.send(t, http.MethodGet, "/stream/"+call.pair.String()+"/message/"+id.String(), "")
			if status == http.StatusOK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the stored message\nwanted:\n200\ngot:\n%d", status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return call
}

// textRead is the text of a stream message or held item read.
type textRead struct {
	Text *string `json:"text"`
	Form *string `json:"form"`
}

// readText gets path and returns its text and form, failing on any status
// but 200.
func (f *streamCheckpointFixture) readText(t *testing.T, path string) textRead {
	t.Helper()
	status, body := f.send(t, http.MethodGet, path, "")
	var read textRead
	if status != http.StatusOK || json.Unmarshal([]byte(body), &read) != nil {
		t.Fatalf("reading %s\nwanted:\n200\ngot:\n%d %s", path, status, body)
	}
	return read
}

func assertTextRead(t *testing.T, got textRead, wantText, wantForm string) {
	t.Helper()
	if got.Text == nil || *got.Text != wantText || got.Form == nil || *got.Form != wantForm {
		t.Fatalf("\nwanted:\n%q in %s\ngot:\n%v in %v", wantText, wantForm, deref(got.Text), deref(got.Form))
	}
}

func deref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

func TestProtoSchemas(t *testing.T) {
	t.Parallel()

	// name: "hi" as a test.Ping.
	ping := []byte{0x0a, 0x02, 'h', 'i'}

	t.Run("should decode a pair captured before the schema was added by name, each direction by its type", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		call := f.capture(t, ping)
		requestPath := "/stream/" + call.pair.String() + "/message/" + call.request.String()
		responsePath := "/stream/" + call.pair.String() + "/message/" + call.response.String()
		assertTextRead(t, f.readText(t, requestPath), "1:LEN {\"hi\"}\n", "protoscope")

		events, reader := connectEventStream(t, f.control.URL)
		defer events.Body.Close()
		status, body := f.send(t, http.MethodPost, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, echoFile)))
		if status != http.StatusOK {
			t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		if got := readStreamFrame(t, reader); got.name != "proto.schema.changed" || got.data != `{"name":"echo","change":"added"}` {
			t.Fatalf("the event\nwanted:\nproto.schema.changed {\"name\":\"echo\",\"change\":\"added\"}\ngot:\n%s %s", got.name, got.data)
		}

		assertTextRead(t, f.readText(t, requestPath), "name: \"hi\"\n", "named")
		// "reply" is not a test.Pong, so it falls back to its protobuf text form.
		assertTextRead(t, f.readText(t, responsePath), "`7265706c79`\n", "protoscope")
		assertTextRead(t, f.readText(t, requestPath+"?form=protoscope"), "1:LEN {\"hi\"}\n", "protoscope")
		assertTextRead(t, f.readText(t, requestPath+"?form=named"), "name: \"hi\"\n", "named")

		status, body = f.send(t, http.MethodDelete, "/proto/schema/echo", "")
		if status != http.StatusOK {
			t.Fatalf("removing the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		if got := readStreamFrame(t, reader); got.name != "proto.schema.changed" || got.data != `{"name":"echo","change":"removed"}` {
			t.Fatalf("the event\nwanted:\nproto.schema.changed {\"name\":\"echo\",\"change\":\"removed\"}\ngot:\n%s %s", got.name, got.data)
		}
		assertTextRead(t, f.readText(t, requestPath), "1:LEN {\"hi\"}\n", "protoscope")
		status, body = f.send(t, http.MethodGet, requestPath+"?form=named", "")
		if status != http.StatusBadRequest || !strings.Contains(body, `"error":"no_protobuf_schema"`) {
			t.Fatalf("asking for the named form with no schema\nwanted:\n400 no_protobuf_schema\ngot:\n%d %s", status, body)
		}
	})

	t.Run("should show a held message by name, and its protobuf text form on request", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		if status, body := f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, echoFile))); status != http.StatusOK {
			t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":true}`); status != http.StatusOK {
			t.Fatalf("turning the switch on\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		body, sender := io.Pipe()
		defer sender.Close()
		f.call(t, body, -1)
		go func() { _, _ = sender.Write(grpcFrame(ping)) }()
		item := f.held(t, 1)[0]
		if item.Text == nil || *item.Text != "name: \"hi\"\n" {
			t.Fatalf("the listed item's text\nwanted:\n%q\ngot:\n%v", "name: \"hi\"\n", item.Text)
		}
		assertTextRead(t, f.readText(t, "/checkpoint/"+item.ID.String()), "name: \"hi\"\n", "named")
		assertTextRead(t, f.readText(t, "/checkpoint/"+item.ID.String()+"?form=protoscope"), "1:LEN {\"hi\"}\n", "protoscope")
		f.post(t, "/checkpoint/"+item.ID.String()+"/forward", `{}`)
	})

	t.Run("should list, get, replace and refuse a clashing schema", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		echo := descriptorSet(t, echoFile)
		if status, body := f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, echo)); status != http.StatusOK {
			t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}

		status, body := f.send(t, http.MethodGet, "/proto/schema", "")
		var list struct {
			Items []struct {
				Name        string `json:"name"`
				Source      string `json:"source"`
				MethodCount int    `json:"method_count"`
				AddedAt     string `json:"added_at"`
			} `json:"items"`
		}
		if status != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list.Items) != 1 ||
			list.Items[0].Name != "echo" || list.Items[0].Source != "descriptor-set" || list.Items[0].MethodCount != 1 || list.Items[0].AddedAt == "" {
			t.Fatalf("the list\nwanted:\necho, descriptor-set, 1 method\ngot:\n%d %s", status, body)
		}

		status, body = f.send(t, http.MethodGet, "/proto/schema/echo", "")
		const wantServices = `"services":[{"name":"test.Echo","methods":[{"name":"PingPong","path":"/test.Echo/PingPong","input":"test.Ping","output":"test.Pong","client_streaming":true,"server_streaming":true}]}],"messages":["test.Ping","test.Pong"]`
		if status != http.StatusOK || !strings.Contains(body, wantServices) {
			t.Fatalf("the schema\nwanted:\n200 with %s\ngot:\n%d %s", wantServices, status, body)
		}

		status, body = f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"other","descriptor_set":%q}`, descriptorSet(t, otherEchoFile)))
		const wantClash = `{"error":"proto_schema_clash","message":"schema \"echo\" already defines /test.Echo/PingPong"}`
		if status != http.StatusConflict || strings.TrimSpace(body) != wantClash {
			t.Fatalf("a clashing schema\nwanted:\n409 %s\ngot:\n%d %s", wantClash, status, body)
		}

		events, reader := connectEventStream(t, f.control.URL)
		defer events.Body.Close()
		status, body = f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, otherEchoFile)))
		if status != http.StatusOK || !strings.Contains(body, `"change":"replaced"`) || !strings.Contains(body, `"input":"test.Other"`) {
			t.Fatalf("replacing the schema\nwanted:\n200, replaced with test.Other\ngot:\n%d %s", status, body)
		}
		if got := readStreamFrame(t, reader); got.name != "proto.schema.changed" || got.data != `{"name":"echo","change":"replaced"}` {
			t.Fatalf("the event\nwanted:\nproto.schema.changed replaced\ngot:\n%s %s", got.name, got.data)
		}

		if status, body := f.send(t, http.MethodGet, "/proto/schema/missing", ""); status != http.StatusNotFound || !strings.Contains(body, `"error":"not_found"`) {
			t.Fatalf("an unknown schema\nwanted:\n404 not_found\ngot:\n%d %s", status, body)
		}
		if status, body := f.send(t, http.MethodDelete, "/proto/schema/missing", ""); status != http.StatusNotFound || !strings.Contains(body, `"error":"not_found"`) {
			t.Fatalf("removing an unknown schema\nwanted:\n404 not_found\ngot:\n%d %s", status, body)
		}
		for _, bad := range []string{
			`{"name":"x","descriptor_set":"not base64!"}`,
			`{"name":"x","descriptor_set":"` + base64.StdEncoding.EncodeToString([]byte{0xff}) + `"}`,
			`{"name":"","descriptor_set":"` + echo + `"}`,
			`{"name":"x"}`,
		} {
			if status, body := f.post(t, "/proto/schema", bad); status != http.StatusBadRequest || !strings.Contains(body, `"error":"invalid_proto_schema"`) {
				t.Fatalf("adding %s\nwanted:\n400 invalid_proto_schema\ngot:\n%d %s", bad, status, body)
			}
		}
	})

	t.Run("should leave a JSON codec's message as it is", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		if status, body := f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, echoFile))); status != http.StatusOK {
			t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":true}`); status != http.StatusOK {
			t.Fatalf("turning the switch on\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		request, err := http.NewRequest(http.MethodPost, f.origin+"/test.Echo/PingPong", strings.NewReader(string(grpcFrame([]byte(`{"name":"hi"}`)))))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/grpc+json")
		go func() {
			if response, err := f.client.Do(request); err == nil {
				_, _ = io.Copy(io.Discard, bufio.NewReader(response.Body))
				response.Body.Close()
			}
		}()
		item := f.held(t, 1)[0]
		read := f.readText(t, "/checkpoint/"+item.ID.String())
		if read.Text == nil || *read.Text != `{"name":"hi"}` || read.Form != nil {
			t.Fatalf("the JSON message\nwanted:\n%q with no form\ngot:\n%v in %v", `{"name":"hi"}`, deref(read.Text), deref(read.Form))
		}
		f.post(t, "/checkpoint/"+item.ID.String()+"/forward", `{}`)
	})
}
