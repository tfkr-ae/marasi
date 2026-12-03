package conformance

import (
	"testing"

	"github.com/tfkr-ae/marasi/stream"
)

func TestResolverEditBody(t *testing.T) {
	t.Run("should send a stream message's payload back as its edit", func(t *testing.T) {
		body := editBody(heldItem{ID: "x", Type: "stream", Payload: []byte{0x08, 0x96, 0x01}})
		if want := `{"payload":"CJYB"}`; string(body) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, body)
		}
	})

	t.Run("should send a trailer block back as its raw edit", func(t *testing.T) {
		body := editBody(heldItem{ID: "x", Type: "trailer", Raw: []byte("grpc-status: 0\r\n")})
		if want := `{"raw":"Z3JwYy1zdGF0dXM6IDANCg=="}`; string(body) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, body)
		}
	})

	t.Run("should send a named message back as its named form with the whitespace changed", func(t *testing.T) {
		text, form := "id: 150", stream.FormNamed
		body := namedEditBody(heldItem{ID: "x", Type: "stream", Payload: []byte{0x08, 0x96, 0x01}, Text: &text, Form: &form})
		if want := `{"text":"id: 150\n","form":"named"}`; string(body) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, body)
		}
	})

	t.Run("should send a message that fell back to protoscope back in protoscope", func(t *testing.T) {
		text, form := "1: 150", stream.FormProtoscope
		body := namedEditBody(heldItem{ID: "x", Type: "stream", Payload: []byte{0x08, 0x96, 0x01}, Text: &text, Form: &form})
		if want := `{"text":"1: 150\n","form":"protoscope"}`; string(body) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, body)
		}
	})

	t.Run("should send a JSON message back as its payload", func(t *testing.T) {
		text := `{"id":150}`
		body := namedEditBody(heldItem{ID: "x", Type: "stream", Payload: []byte(text), Text: &text})
		if want := `{"payload":"eyJpZCI6MTUwfQ=="}`; string(body) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, body)
		}
	})

	t.Run("should hold stream messages with the stream-intercept switch", func(t *testing.T) {
		if flag, ok := CheckpointStream.flag(); !ok || flag != "stream-intercept" {
			t.Fatalf("\nwanted:\nstream-intercept\ngot:\n%q %t", flag, ok)
		}
	})
}
