package service

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tfkr-ae/marasi/domain"
)

// addEchoSchema adds echoFile as the schema echo.
func (f *streamCheckpointFixture) addEchoSchema(t *testing.T) {
	t.Helper()
	if status, body := f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, echoFile))); status != http.StatusOK {
		t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
	}
}

// holdRequest starts a held call through the fixture carrying payload and
// returns the held request message and the call's response.
func (f *streamCheckpointFixture) holdRequest(t *testing.T, payload []byte) (streamItem, <-chan *http.Response) {
	t.Helper()
	if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":true}`); status != http.StatusOK {
		t.Fatalf("turning the switch on\nwanted:\n200\ngot:\n%d %s", status, body)
	}
	body, sender := io.Pipe()
	t.Cleanup(func() { sender.Close() })
	responses := f.call(t, body, -1)
	go func() { _, _ = sender.Write(grpcFrame(payload)) }()
	return f.held(t, 1)[0], responses
}

// storedRequestMessages waits until the fixture's one pair has n request
// messages stored, and returns them.
func (f *streamCheckpointFixture) storedRequestMessages(t *testing.T, n int) []domain.StreamMessage {
	t.Helper()
	pair := f.pairOf(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		messages, _, err := f.proxy.StreamRepo.ListStreamMessages(pair, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		var requests []domain.StreamMessage
		for _, message := range messages {
			if message.Direction == domain.StreamDirectionRequest {
				requests = append(requests, *message)
			}
		}
		if len(requests) >= n {
			return requests
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored request messages\nwanted:\n%d\ngot:\n%d", n, len(requests))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProtoNamedEdits(t *testing.T) {
	t.Parallel()

	t.Run("should forward a held message whose named form is unchanged as the bytes it came in", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		f.addEchoSchema(t)
		// name given twice, which reads as its last value: re-encoding
		// the named form would send only that one.
		original := []byte{0x0a, 0x01, 'a', 0x0a, 0x02, 'h', 'i'}
		item, _ := f.holdRequest(t, original)
		read := f.readText(t, "/checkpoint/"+item.ID.String())
		assertTextRead(t, read, "name: \"hi\"\n", "named")

		if status, body := f.post(t, "/checkpoint/"+item.ID.String()+"/forward", fmt.Sprintf(`{"text":%q}`, *read.Text)); status != http.StatusOK {
			t.Fatalf("forwarding the named form unchanged\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		if got := f.receive(t); !bytes.Equal(got, original) {
			t.Fatalf("the origin's message\nwanted:\n%x\ngot:\n%x", original, got)
		}
	})

	t.Run("should forward an edited named form re-encoded from the schema, and a protoscope one when the form says so", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		f.addEchoSchema(t)
		item, responses := f.holdRequest(t, []byte{0x0a, 0x02, 'h', 'i'})
		path := "/checkpoint/" + item.ID.String() + "/forward"

		if status, body := f.post(t, path, `{"text":"name: \"mallory\""}`); status != http.StatusOK {
			t.Fatalf("forwarding an edited named form\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		if got, want := f.receive(t), []byte("\x0a\x07mallory"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%x\ngot:\n%x", want, got)
		}

		// The reply, "reply", does not parse as a test.Pong, so it reads
		// in the protobuf text form; a protoscope edit of it is taken as
		// that.
		reply := f.held(t, 1)[0]
		if status, body := f.post(t, "/checkpoint/"+reply.ID.String()+"/forward", `{"text":"1:LEN {\"ok\"}","form":"protoscope"}`); status != http.StatusOK {
			t.Fatalf("forwarding a protoscope edit\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		response := <-responses
		if response == nil {
			t.Fatal("the call failed")
		}
		want := grpcFrame([]byte("\x0a\x02ok"))
		got := make([]byte, len(want))
		if _, err := io.ReadFull(response.Body, got); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("the client's message\nwanted:\n%x\ngot:\n%x, %v", want, got, err)
		}
	})

	t.Run("should refuse a named form that names a field the type does not have, with its position, and keep the message held", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		f.addEchoSchema(t)
		item, _ := f.holdRequest(t, []byte{0x0a, 0x02, 'h', 'i'})
		path := "/checkpoint/" + item.ID.String() + "/forward"

		status, answer := f.post(t, path, `{"text":"name: \"hi\"\n  admin: true"}`)
		assertRefusal(t, status, answer, "invalid_checkpoint_request", "line 2 column 3")
		status, answer = f.post(t, path, `{"text":"name: \"hi\"","form":"typed"}`)
		assertRefusal(t, status, answer, "invalid_checkpoint_request", "")
		if held := f.held(t, 1); held[0].ID != item.ID {
			t.Fatalf("the held message\nwanted:\n%s\ngot:\n%+v", item.ID, held)
		}
	})

	t.Run("should refuse the named form for a message no schema matches", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		item, _ := f.holdRequest(t, []byte{0x0a, 0x02, 'h', 'i'})
		status, answer := f.post(t, "/checkpoint/"+item.ID.String()+"/forward", `{"text":"name: \"x\"","form":"named"}`)
		assertRefusal(t, status, answer, "no_protobuf_schema", "")
	})

	t.Run("should inject a message written in its named form, or in protoscope when the form says so", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		f.addEchoSchema(t)
		body, sender := io.Pipe()
		defer sender.Close()
		f.call(t, body, -1)
		go func() { _, _ = sender.Write(grpcFrame([]byte("one"))) }()
		f.receive(t)
		path := "/stream/" + f.pairOf(t).String() + "/inject"

		if status, answer := f.post(t, path, `{"direction":"request","text":"name: \"injected\""}`); status != http.StatusOK {
			t.Fatalf("injecting a named form\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		if got, want := f.receive(t), []byte("\x0a\x08injected"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%x\ngot:\n%x", want, got)
		}
		if status, answer := f.post(t, path, `{"direction":"request","text":"2:VARINT 7","form":"protoscope"}`); status != http.StatusOK {
			t.Fatalf("injecting a protoscope form\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		if got, want := f.receive(t), []byte{0x10, 0x07}; !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%x\ngot:\n%x", want, got)
		}
		status, answer := f.post(t, path, `{"direction":"request","text":"nme: \"x\""}`)
		assertRefusal(t, status, answer, "invalid_stream_request", "line 1 column 1")
	})

	t.Run("should let a Lua extension read and rewrite a message by name, or in protoscope when it asks", func(t *testing.T) {
		renamer := &domain.Extension{ID: uuid.New(), Name: "renamer", Enabled: true, LuaContent: `
			function processStreamMessage(message)
				if message:direction() ~= "request" then return end
				local named = message:text()
				local protoscope = message:text("protoscope")
				message:set_metadata({ named = named, protoscope = protoscope })
				if named == 'name: "hi"\n' then
					message:set_text('name: "admin"')
				elseif named == 'name: "raw"\n' then
					message:set_text('1:LEN {"bytes"} 99:VARINT 1', "protoscope")
				end
			end
		`}
		f := newStreamCheckpointFixture(t, renamer)
		f.addEchoSchema(t)
		body, sender := io.Pipe()
		defer sender.Close()
		f.call(t, body, -1)
		go func() {
			_, _ = sender.Write(grpcFrame([]byte{0x0a, 0x02, 'h', 'i'}))
			_, _ = sender.Write(grpcFrame([]byte{0x0a, 0x03, 'r', 'a', 'w'}))
		}()
		if got, want := f.receive(t), []byte("\x0a\x05admin"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's first message\nwanted:\n%x\ngot:\n%x", want, got)
		}
		if got, want := f.receive(t), []byte("\x0a\x05bytes\x98\x06\x01"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's second message\nwanted:\n%x\ngot:\n%x", want, got)
		}
		messages := f.storedRequestMessages(t, 2)
		lua, _ := messages[0].Metadata["renamer"].(map[string]any)
		if lua["named"] != "name: \"hi\"\n" || lua["protoscope"] != "1:LEN {\"hi\"}\n" {
			t.Fatalf("what Lua read\nwanted:\nthe named form and the protobuf text form\ngot:\n%v", lua)
		}
	})
}
