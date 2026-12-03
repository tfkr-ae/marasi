package stream

import (
	"errors"
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/tfkr-ae/marasi/protoscope"
)

// TextSubject is what decides a stream message's text form: the pair's
// request path, the message's direction, and the content type of the
// direction's head, which names the framing and the codec. It is the one
// place that decides it. The control API, Checkpoint, stream inject, Lua
// and Armory read and encode a stream message's text form through a
// TextSubject, so they show and take the same text for the same message,
// and what the path names can change the text form here alone.
type TextSubject struct {
	// Path is the pair's request path, without its query (RequestPath).
	Path string
	// Direction is "request" or "response".
	Direction string
	// ContentType is the content type of the direction's head.
	ContentType string
}

// Text is payload in its text form. A gRPC, gRPC-Web or Connect message
// whose codec is protobuf, named +proto or not named, is in the protobuf
// text form (GLOSSARY), protoscope text; one whose codec is JSON is its
// UTF-8 text. It reports false for any other message, which is read as its
// payload.
//
// The text form is computed on read and never stored
// (docs/adr/2026-11-20-protobuf-is-decoded-for-display-and-re-encoded-only-when-edited.md).
func (s TextSubject) Text(payload []byte) (string, bool) {
	switch codecOf(s.ContentType) {
	case codecProto:
		return protoscope.Decode(payload), true
	case codecJSON:
		if utf8.Valid(payload) {
			return string(payload), true
		}
	}
	return "", false
}

// ErrNoTextForm is returned for a text form given for a message whose
// framing and codec have none: it can be edited only as its payload.
var ErrNoTextForm = errors.New("the message has no text form")

// Payload is the payload text gives, the inverse of Text: the protoscope
// text form of a protobuf message encoded, so every length inside it
// follows the edit, or a JSON codec's text as it is. Text that does not
// parse is refused with an error wrapping protoscope.ErrSyntax that names
// its line and column; text for a message with no text form with
// ErrNoTextForm.
func (s TextSubject) Payload(text string) ([]byte, error) {
	switch codecOf(s.ContentType) {
	case codecProto:
		return protoscope.Encode(text)
	case codecJSON:
		return []byte(text), nil
	}
	return nil, ErrNoTextForm
}

// Protoscope reports whether the subject's text form is protoscope text,
// that is, a gRPC, gRPC-Web or Connect message whose codec is protobuf.
func (s TextSubject) Protoscope() bool {
	return codecOf(s.ContentType) == codecProto
}

// RequestPath is the path of a request target without its query: an
// origin-form target's path, or an absolute-form target's.
func RequestPath(target string) string {
	if u, err := url.Parse(target); err == nil && (u.Scheme != "" || u.Host != "") {
		return u.EscapedPath()
	}
	path, _, _ := strings.Cut(target, "?")
	return path
}

// codec is how a gRPC, gRPC-Web or Connect message's payload is encoded.
type codec string

const (
	codecNone  codec = ""
	codecProto codec = "proto"
	codecJSON  codec = "json"
)

// codecOf is the codec contentType names after its +, protobuf when it
// names none. Only the gRPC, gRPC-Web and Connect framings have one.
func codecOf(contentType string) codec {
	switch FramingOf(contentType, false) {
	case FramingGRPC, FramingGRPCWeb, FramingConnect:
	default:
		return codecNone
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType, _, _ = strings.Cut(contentType, ";")
	}
	_, suffix, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mediaType)), "+")
	switch suffix {
	case "", "proto":
		return codecProto
	case "json":
		return codecJSON
	}
	return codecNone
}
