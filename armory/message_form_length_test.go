package armory

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/internal/h1"
	"github.com/tfkr-ae/marasi/stream"
)

func TestEncodeMessageForm_AddsContentLength(t *testing.T) {
	const form = "--- message ---\n1:LEN {\"hello\"}"
	const message = "\n\x05hello"
	for name, eol := range map[string]string{"CRLF": "\r\n", "bare LF": "\n"} {
		t.Run("should add a Content-Length line that ends as the others do to a head with "+name+" line ends", func(t *testing.T) {
			head := strings.Join([]string{"POST /test.Echo/Say HTTP/1.1", "Host: example.com", "Content-Type: application/proto"}, eol)
			got, err := EncodeMessageForm(head+eol+eol+form, stream.FramingConnect, nil)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if want := head + eol + "Content-Length: 7" + eol + eol + message; got != want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, got)
			}
			br := bufio.NewReader(strings.NewReader(got))
			if _, err := h1.ReadRequestHead(br); err != nil {
				t.Fatalf("\nwanted:\na head the codec reads\ngot:\n%v", err)
			}
			if body, _ := io.ReadAll(br); string(body) != message {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", message, body)
			}
		})
	}
}
