package stream

import (
	"bytes"
	"errors"
	"testing"

	"github.com/tfkr-ae/marasi/protoscope"
)

func TestTextSubjectText(t *testing.T) {
	proto := []byte{0x08, 0x96, 0x01}
	cases := []struct {
		name        string
		contentType string
		payload     []byte
		want        string
		wantOK      bool
	}{
		{"should decode a gRPC message with no codec suffix", "application/grpc", proto, "1:VARINT 150\n", true},
		{"should decode a gRPC message named +proto", "application/grpc+proto; charset=utf-8", proto, "1:VARINT 150\n", true},
		{"should decode a gRPC-Web message", "application/grpc-web+proto", proto, "1:VARINT 150\n", true},
		{"should decode a gRPC-Web text message", "application/grpc-web-text", proto, "1:VARINT 150\n", true},
		{"should decode a Connect streaming message", "application/connect+proto", proto, "1:VARINT 150\n", true},
		{"should show a JSON codec's message as text", "application/grpc+json", []byte(`{"a":1}`), `{"a":1}`, true},
		{"should show a Connect JSON message as text", "application/connect+json", []byte(`{"a":1}`), `{"a":1}`, true},
		{"should give no text form for JSON that is not UTF-8", "application/grpc+json", []byte{0xff}, "", false},
		{"should give no text form for another codec", "application/grpc+thrift", proto, "", false},
		{"should give no text form for server-sent events", "text/event-stream", []byte("data: x\n\n"), "", false},
		{"should give no text form for an ordinary body", "application/json", []byte(`{}`), "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := TextSubject{Path: "/pkg.Service/Call", Direction: "request", ContentType: c.contentType}.Text(c.payload)
			if got != c.want || ok != c.wantOK {
				t.Fatalf("\nwanted:\n%q %t\ngot:\n%q %t", c.want, c.wantOK, got, ok)
			}
		})
	}
}

func TestTextSubjectPayload(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		text        string
		want        []byte
		wantErr     error
	}{
		{"should encode a protobuf message's text form", "application/grpc", `1:LEN {"hi"}`, []byte{0x0a, 0x02, 'h', 'i'}, nil},
		{"should encode a Connect +proto message's text form", "application/connect+proto", "1:VARINT 150", []byte{0x08, 0x96, 0x01}, nil},
		{"should take a JSON codec's text as the payload", "application/grpc+json", `{"a":1}`, []byte(`{"a":1}`), nil},
		{"should refuse text that does not parse", "application/grpc", "1:LEN {", nil, protoscope.ErrSyntax},
		{"should refuse text for a message with no text form", "text/event-stream", "data: x", nil, ErrNoTextForm},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := TextSubject{Path: "/pkg.Service/Call", Direction: "request", ContentType: c.contentType}.Payload(c.text, "")
			if !errors.Is(err, c.wantErr) || !bytes.Equal(got, c.want) {
				t.Fatalf("\nwanted:\n%x %v\ngot:\n%x %v", c.want, c.wantErr, got, err)
			}
		})
	}
}

func TestHeadContentType(t *testing.T) {
	reqH1 := []byte("POST /pkg.Svc/Call HTTP/1.1\r\nHost: api.example.com\r\nContent-Type: application/grpc+proto\r\n\r\n")
	reqH2 := []byte(":method: POST\r\n:path: /pkg.Svc/Call\r\ncontent-type: application/grpc\r\n\r\n")
	respH1 := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/connect+proto\r\n\r\n")

	cases := []struct {
		name                string
		requestRaw          []byte
		responseRaw         []byte
		responseContentType string
		response            bool
		want                string
	}{
		{"should read request Content-Type from HTTP/1.1 head", reqH1, respH1, "text/event-stream", false, "application/grpc+proto"},
		{"should skip HTTP/2 pseudo-headers", reqH2, nil, "", false, "application/grpc"},
		{"should prefer responseContentType for response messages", reqH1, respH1, "text/event-stream", true, "text/event-stream"},
		{"should fall back to responseRaw when responseContentType is empty", reqH1, respH1, "", true, "application/connect+proto"},
		{"should fall back to requestRaw while response is still live", reqH1, nil, "", true, "application/grpc+proto"},
		{"should ignore Content-Type in the body", []byte("POST /x HTTP/1.1\r\n\r\nContent-Type: application/grpc"), nil, "", false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HeadContentType(c.requestRaw, c.responseRaw, c.responseContentType, c.response); got != c.want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", c.want, got)
			}
		})
	}
}

func TestRequestPath(t *testing.T) {
	cases := []struct {
		name   string
		target string
		want   string
	}{
		{"should keep an origin-form path", "/pkg.Service/Call", "/pkg.Service/Call"},
		{"should drop the query", "/pkg.Service/Call?x=1", "/pkg.Service/Call"},
		{"should take the path of an absolute-form target", "https://example.com/pkg.Service/Call?x=1", "/pkg.Service/Call"},
		{"should give an empty target an empty path", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := RequestPath(c.target); got != c.want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", c.want, got)
			}
		})
	}
}
