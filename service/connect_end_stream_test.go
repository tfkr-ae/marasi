package service

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// connectEndStream is the JSON of the Connect end-of-stream message
// connectOrigin ends each call with.
const connectEndStream = `{"metadata":{"x-trace":["abc"]}}`

// connectOrigin is a Connect streaming origin that answers each message it
// receives with "reply", sends it to received, and ends the call with an
// end-of-stream message (flag 0x02) holding connectEndStream.
func connectOrigin(received chan<- []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+proto")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			var prefix [5]byte
			if _, err := io.ReadFull(r.Body, prefix[:]); err != nil {
				break
			}
			payload := make([]byte, binary.BigEndian.Uint32(prefix[1:]))
			if _, err := io.ReadFull(r.Body, payload); err != nil {
				break
			}
			received <- payload
			_, _ = w.Write(stream.Envelope(0, []byte("reply")))
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write(stream.Envelope(0x02, []byte(connectEndStream)))
	}
}

// storedEndStream waits for the fixture's one pair to store its Connect
// end-of-stream message, and returns it.
func (f *streamCheckpointFixture) storedEndStream(t *testing.T) domain.StreamMessage {
	t.Helper()
	pair := f.pairOf(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		messages, _, err := f.proxy.StreamRepo.ListStreamMessages(pair, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			if message.Flags != nil && *message.Flags == 0x02 {
				return *message
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stored end-of-stream message\nwanted:\none\ngot:\n%d messages", len(messages))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// heldEndStream calls the Connect origin with stream messages held,
// forwards the request message and the reply as they are, ends the
// request, and returns the held end-of-stream message and the client's
// response.
func (f *streamCheckpointFixture) heldEndStream(t *testing.T) (streamItem, <-chan *http.Response) {
	t.Helper()
	if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":true}`); status != http.StatusOK {
		t.Fatalf("turning the switch on\nwanted:\n200\ngot:\n%d %s", status, body)
	}
	body, sender := io.Pipe()
	t.Cleanup(func() { sender.Close() })
	responses := f.call(t, body, -1)
	go func() { _, _ = sender.Write(stream.Envelope(0, []byte{0x0a, 0x02, 'h', 'i'})) }()
	for range 2 {
		item := f.held(t, 1)[0]
		if status, answer := f.post(t, "/checkpoint/"+item.ID.String()+"/forward", `{}`); status != http.StatusOK {
			t.Fatalf("forwarding\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
	}
	sender.Close()
	return f.held(t, 1)[0], responses
}

// endOfResponse is the last n bytes of the response's body.
func endOfResponse(t *testing.T, responses <-chan *http.Response, n int) []byte {
	t.Helper()
	response := <-responses
	if response == nil {
		t.Fatal("the call failed")
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < n {
		t.Fatalf("the response body\nwanted:\nat least %d bytes\ngot:\n%x", n, data)
	}
	return data[len(data)-n:]
}

func TestConnectEndOfStreamText(t *testing.T) {
	t.Parallel()

	t.Run("should read a stored Connect end-of-stream message's text as its JSON, with no form, though a schema matches", func(t *testing.T) {
		f := newStreamFixture(t, "application/connect+proto", connectOrigin)
		f.addEchoSchema(t)
		body, sender := io.Pipe()
		f.call(t, body, -1)
		_, _ = sender.Write(stream.Envelope(0, []byte{0x0a, 0x02, 'h', 'i'}))
		f.receive(t)
		sender.Close()
		message := f.storedEndStream(t)

		for _, query := range []string{"", "?form=protoscope", "?form=named"} {
			read := f.readText(t, "/stream/"+message.PairID.String()+"/message/"+message.ID.String()+query)
			if read.Text == nil || *read.Text != connectEndStream || read.Form != nil {
				t.Fatalf("reading%s\nwanted:\n%q with no form\ngot:\n%s in %s", query, connectEndStream, deref(read.Text), deref(read.Form))
			}
		}
	})

	t.Run("should forward a held end-of-stream message whose JSON is unchanged as the bytes it came in", func(t *testing.T) {
		f := newStreamFixture(t, "application/connect+proto", connectOrigin)
		f.addEchoSchema(t)
		item, responses := f.heldEndStream(t)
		read := f.readText(t, "/checkpoint/"+item.ID.String())
		if read.Text == nil || *read.Text != connectEndStream || read.Form != nil {
			t.Fatalf("the held item's text\nwanted:\n%q with no form\ngot:\n%s in %s", connectEndStream, deref(read.Text), deref(read.Form))
		}
		if status, answer := f.post(t, "/checkpoint/"+item.ID.String()+"/forward", fmt.Sprintf(`{"text":%q}`, *read.Text)); status != http.StatusOK {
			t.Fatalf("forwarding the text unchanged\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		want := stream.Envelope(0x02, []byte(connectEndStream))
		if got := endOfResponse(t, responses, len(want)); !bytes.Equal(got, want) {
			t.Fatalf("the client's end-of-stream message\nwanted:\n%x\ngot:\n%x", want, got)
		}
	})

	t.Run("should forward a held end-of-stream message edited as JSON", func(t *testing.T) {
		f := newStreamFixture(t, "application/connect+proto", connectOrigin)
		item, responses := f.heldEndStream(t)
		const edited = `{"error":{"code":"internal"}}`
		if status, answer := f.post(t, "/checkpoint/"+item.ID.String()+"/forward", fmt.Sprintf(`{"text":%q}`, edited)); status != http.StatusOK {
			t.Fatalf("forwarding the edited JSON\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		want := stream.Envelope(0x02, []byte(edited))
		if got := endOfResponse(t, responses, len(want)); !bytes.Equal(got, want) {
			t.Fatalf("the client's end-of-stream message\nwanted:\n%x\ngot:\n%x", want, got)
		}
	})

	t.Run("should give Lua an end-of-stream message's text as its JSON, whatever form it asks for", func(t *testing.T) {
		texter := &domain.Extension{ID: uuid.New(), Name: "texter", Enabled: true, LuaContent: `
			function processStreamMessage(message)
				message:set_metadata({ text = message:text(), protoscope = message:text("protoscope") })
			end
		`}
		f := newStreamFixture(t, "application/connect+proto", connectOrigin, texter)
		body, sender := io.Pipe()
		f.call(t, body, -1)
		_, _ = sender.Write(stream.Envelope(0, []byte{0x0a, 0x02, 'h', 'i'}))
		f.receive(t)
		sender.Close()
		message := f.storedEndStream(t)
		lua, _ := message.Metadata["texter"].(map[string]any)
		if lua["text"] != connectEndStream || lua["protoscope"] != connectEndStream {
			t.Fatalf("what Lua read\nwanted:\n%q twice\ngot:\n%v", connectEndStream, lua)
		}
	})
}
