package stream

import (
	"bytes"
	"errors"
	"mime"
	"strings"
	"unicode/utf8"

	"github.com/tfkr-ae/marasi/protoscope"
)

// TextForm is a stream message's payload in its protobuf text form (GLOSSARY), for the
// direction whose head has contentType. A gRPC, gRPC-Web or Connect
// message whose codec is protobuf, named +proto or not named, is in the
// protoscope text form; one whose codec is JSON is its UTF-8 text. It
// reports false for any other message, which is read as its payload.
//
// The text form is computed on read and never stored
// (docs/adr/2026-11-20-protobuf-is-decoded-for-display-and-re-encoded-only-when-edited.md).
// The control API, Checkpoint and Lua all call this, so they show the same
// text for the same message.
func TextForm(contentType string, payload []byte) (string, bool) {
	switch codecOf(contentType) {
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

// FromText is the payload text gives, the inverse of TextForm for the
// direction whose head has contentType: the protoscope text form of a
// protobuf message encoded, so every length inside it follows the edit,
// or a JSON codec's text as it is. Text that does not parse is refused
// with an error wrapping protoscope.ErrSyntax that names its line and
// column; text for a message with no text form with ErrNoTextForm.
func FromText(contentType, text string) ([]byte, error) {
	switch codecOf(contentType) {
	case codecProto:
		return protoscope.Encode(text)
	case codecJSON:
		return []byte(text), nil
	}
	return nil, ErrNoTextForm
}

// HasProtoscopeText reports whether a message for the direction whose head
// has contentType has the protoscope text form, that is, a gRPC, gRPC-Web
// or Connect message whose codec is protobuf.
func HasProtoscopeText(contentType string) bool {
	return codecOf(contentType) == codecProto
}

// HeadContentType returns the Content-Type of the parent pair's head in the
// given direction. When response is true, it prefers responseContentType and
// responseRaw's Content-Type header, falling back to requestRaw's Content-Type
// while the streamed response is not yet stored.
func HeadContentType(requestRaw, responseRaw []byte, responseContentType string, response bool) string {
	if response {
		if responseContentType != "" {
			return responseContentType
		}
		if ct := headHeaderValue(responseRaw, "content-type"); ct != "" {
			return ct
		}
	}
	return headHeaderValue(requestRaw, "content-type")
}

// headHeaderValue returns the first header value matching name
// (case-insensitive) in raw's HTTP head, skipping HTTP/2 pseudo-headers.
func headHeaderValue(raw []byte, name string) string {
	if len(raw) == 0 {
		return ""
	}
	head := raw
	for _, sep := range [][]byte{[]byte("\r\n\r\n"), []byte("\n\n")} {
		if i := bytes.Index(raw, sep); i >= 0 {
			head = raw[:i]
			break
		}
	}
	for _, line := range bytes.Split(head, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if bytes.HasPrefix(line, []byte(":")) {
			continue
		}
		fieldName, value, ok := strings.Cut(string(line), ":")
		if ok && len(fieldName) > 0 && strings.EqualFold(strings.TrimSpace(fieldName), name) {
			return strings.TrimSpace(value)
		}
	}
	return ""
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
