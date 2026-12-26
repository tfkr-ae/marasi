package rawhttp

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

func TestDump_Body(t *testing.T) {
	t.Run("should dump a request with a nil body", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://example.com/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := DumpRequest(req); err != nil || !strings.HasPrefix(string(raw), "GET / HTTP/1.1\r\n") {
			t.Fatalf("\nwanted:\nthe request\ngot:\n%q, error %v", raw, err)
		}
	})

	t.Run("should close the body it replaces", func(t *testing.T) {
		request, response := &closeRecorder{Reader: strings.NewReader("a")}, &closeRecorder{Reader: strings.NewReader("b")}
		req, err := http.NewRequest(http.MethodPost, "http://example.com/", request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DumpRequest(req); err != nil {
			t.Fatal(err)
		}
		if _, err := DumpResponse(&http.Response{StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Body: response}); err != nil {
			t.Fatal(err)
		}
		if !request.closed || !response.closed {
			t.Fatalf("\nwanted:\nboth closed\ngot:\nrequest %v, response %v", request.closed, response.closed)
		}
	})
}

func TestRecalculateContentLength_KeepsBodyBytes(t *testing.T) {
	const body = "--b\r\nA: 1\r\n\r\n\x00\r\n--b--\r\n"
	for _, blank := range []string{"\r\n", "\n"} {
		t.Run("should keep the body's own line ends", func(t *testing.T) {
			got, err := RecalculateContentLength([]byte("POST / HTTP/1.1" + blank + "Host: a" + blank + blank + body))
			want := "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 23\r\n\r\n" + body
			if err != nil || string(got) != want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q, error %v", want, got, err)
			}
		})
	}
}
