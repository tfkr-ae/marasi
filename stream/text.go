package stream

import (
	"bytes"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/protonamed"
	"github.com/tfkr-ae/marasi/protoscope"
)

// TextSubject is what decides a stream message's text form: the pair's
// request path, the message's direction, the content type of the
// direction's head, which names the framing and the codec, and the
// message's envelope flags. It is the one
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
	// Flags is the message's envelope flags byte. A Connect end-of-stream
	// message (IsEndOfStream) is JSON whatever codec ContentType names,
	// so its text is its JSON.
	Flags byte
	// ProtoSchemas are the open project's protobuf schemas. A protobuf
	// message's text is in the protobuf named form when one defines the
	// method Path names; nil reads as no schemas.
	ProtoSchemas ProtoSchemas
}

// ProtoSchemas finds the protobuf message type of a direction ("request" or
// "response") of the method a request path names, with the types that
// resolve its extensions (protoschema.Index).
type ProtoSchemas interface {
	MessageType(path, direction string) (protoreflect.MessageDescriptor, *dynamicpb.Types, bool)
}

// Form is which text form a protobuf message's text is in.
type Form string

const (
	// FormNamed is the protobuf named form (GLOSSARY).
	FormNamed Form = "named"
	// FormProtoscope is the protobuf text form (GLOSSARY).
	FormProtoscope Form = "protoscope"
)

// ErrForm is returned for a form that is neither named nor protoscope.
var ErrForm = errors.New("the form is neither named nor protoscope")

// ParseForm reads a form, "" for none given.
func ParseForm(s string) (Form, error) {
	switch form := Form(s); form {
	case "", FormNamed, FormProtoscope:
		return form, nil
	}
	return "", fmt.Errorf("%w: %q", ErrForm, s)
}

// ErrNoSchema is returned for the named form of a message whose pair's
// method no protobuf schema defines.
var ErrNoSchema = errors.New("no protobuf schema defines the pair's method")

// Text is payload in its text form. A gRPC, gRPC-Web or Connect message
// whose codec is protobuf, named +proto or not named, is in the protobuf
// text form (GLOSSARY), protoscope text; one whose codec is JSON is its
// UTF-8 text. It reports false for any other message, which is read as its
// payload.
//
// The text form is computed on read and never stored
// (docs/adr/2026-11-20-protobuf-is-decoded-for-display-and-re-encoded-only-when-edited.md).
func (s TextSubject) Text(payload []byte) (string, bool) {
	text, _, ok, _ := s.TextIn(payload, "")
	return text, ok
}

// TextIn is payload in its text form, the form it is in, and whether it
// has one. A protobuf message is in the protobuf named form when a schema
// defines the method Path names and payload parses against its type for
// Direction, and in the protobuf text form otherwise or when want is
// FormProtoscope. want FormNamed for a message no schema matches is refused
// with ErrNoSchema. A JSON codec's text ignores want and has no form ("").
func (s TextSubject) TextIn(payload []byte, want Form) (string, Form, bool, error) {
	switch s.codec() {
	case codecProto:
		md, types, matched := s.messageType()
		switch {
		case want == FormNamed && !matched:
			return "", "", false, ErrNoSchema
		case matched && want != FormProtoscope:
			// Bytes that do not parse against the type fall back to the
			// protobuf text form, so a wrong schema never hides them.
			if text, err := protonamed.DecodeWith(payload, md, types); err == nil {
				return text, FormNamed, true, nil
			}
		}
		return protoscope.Decode(payload), FormProtoscope, true, nil
	case codecJSON:
		if utf8.Valid(payload) {
			return string(payload), "", true, nil
		}
	}
	return "", "", false, nil
}

// messageType is the protobuf message type of the subject's messages, when
// a schema defines the method Path names.
func (s TextSubject) messageType() (protoreflect.MessageDescriptor, *dynamicpb.Types, bool) {
	if s.ProtoSchemas == nil {
		return nil, nil, false
	}
	return s.ProtoSchemas.MessageType(s.Path, s.Direction)
}

// ErrNoTextForm is returned for a text form given for a message whose
// framing and codec have none: it can be edited only as its payload.
var ErrNoTextForm = errors.New("the message has no text form")

// Payload is the payload text in form gives, the inverse of TextIn. A
// protobuf message's text is in the protobuf named form when form is
// FormNamed, or is "" and a schema defines the method Path names, and is
// re-encoded from the schema's type for Direction; otherwise it is the
// protobuf text form, encoded so every length inside it follows the edit.
// FormNamed for a message no schema matches is refused with ErrNoSchema.
// A JSON codec's text is the payload as it is, whatever form says. Text
// that does not parse, or names a field or enum value the type does not
// define, is refused with an error wrapping protoscope.ErrSyntax that
// names its line and column; text for a message with no text form with
// ErrNoTextForm.
func (s TextSubject) Payload(text string, form Form) ([]byte, error) {
	switch s.codec() {
	case codecProto:
		md, types, matched := s.messageType()
		switch {
		case form == FormNamed && !matched:
			return nil, ErrNoSchema
		case matched && form != FormProtoscope:
			return protonamed.EncodeWith(text, md, types)
		}
		return protoscope.Encode(text)
	case codecJSON:
		return []byte(text), nil
	}
	return nil, ErrNoTextForm
}

// Edit is the payload an edit of original's text gives: text in form,
// encoded as Payload encodes it. form "" means the form original's text
// is read in now, so text read from a message is taken back in the form
// it was shown in. Text equal to original's text in that form is no edit,
// and gives original itself, so a message whose text is submitted
// unchanged goes out as the bytes it came in although its named form
// would re-encode differently.
func (s TextSubject) Edit(original []byte, text string, form Form) ([]byte, error) {
	current, currentForm, ok, err := s.TextIn(original, form)
	if err != nil {
		return nil, err
	}
	if ok && text == current && (form == "" || currentForm == "" || form == currentForm) {
		return original, nil
	}
	if form == "" {
		form = currentForm
	}
	return s.Payload(text, form)
}

// Protoscope reports whether the subject's text form is protoscope text,
// that is, a gRPC, gRPC-Web or Connect message whose codec is protobuf.
func (s TextSubject) Protoscope() bool {
	return s.codec() == codecProto
}

// codec is the codec the subject's message is encoded with: the one its
// content type names, except that a Connect end-of-stream message is JSON
// by the Connect protocol whatever the content type names.
func (s TextSubject) codec() codec {
	if IsEndOfStream(FramingOf(s.ContentType, false), s.Flags) {
		return codecJSON
	}
	return codecOf(s.ContentType)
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
