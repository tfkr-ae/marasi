package armory

import (
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"strconv"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
	"github.com/tfkr-ae/marasi/rawhttp"
	"github.com/tfkr-ae/marasi/stream"
)

// messageSeparator is the plain message-form body separator, named in
// errors about a body that does not start with one.
const messageSeparator = "--- message ---"

// separator is what a message-form body separator line says about the
// message under it (GLOSSARY: Message-form body).
type separator struct {
	// form is the message's text form: protoscope, the protobuf text form,
	// or named, the protobuf named form.
	form stream.Form
	// compressed reports that the message is sent compressed.
	compressed bool
}

// separators are the message-form body separators, each a whole line. A
// separator that names no form keeps meaning the protobuf text form, as it
// did before the named form, so older templates keep their meaning.
var separators = map[string]separator{
	messageSeparator:                   {form: stream.FormProtoscope},
	"--- message compressed ---":       {form: stream.FormProtoscope, compressed: true},
	"--- message named ---":            {form: stream.FormNamed},
	"--- message named compressed ---": {form: stream.FormNamed, compressed: true},
}

// separatorLine is the separator line, without its line ending, is, and
// false when it is none.
func separatorLine(line string) (separator, bool) {
	s, ok := separators[strings.TrimSuffix(line, "\r")]
	return s, ok
}

// separatorLines is separators turned around: the line that says each
// separator. Every separator has one line, so the order the map is read in
// does not matter.
var separatorLines = func() map[separator]string {
	lines := make(map[separator]string, len(separators))
	for line, s := range separators {
		lines[s] = line
	}
	return lines
}()

// separatorFor is the separator line for a message in form, compressed or
// not. Any form but named is the protobuf text form.
func separatorFor(form stream.Form, compressed bool) string {
	if form != stream.FormNamed {
		form = stream.FormProtoscope
	}
	return separatorLines[separator{form: form, compressed: compressed}]
}

// formMessage is one message of a rendered message-form body.
type formMessage struct {
	// text is the message's text form.
	text string
	// line is the 1-based line of the request the text starts on.
	line int
	// separator is what the message's separator line says.
	separator
}

// validateFraming reports whether Marasi can send a template that names framing.
func validateFraming(framing stream.Framing) error {
	switch framing {
	case stream.FramingNone, stream.FramingGRPC, stream.FramingGRPCWeb, stream.FramingConnect:
		return nil
	}
	return fmt.Errorf("armory template framing %q is not supported", framing)
}

// splitHead cuts a rendered request into its head, the blank line ending it
// and its body, as splitH2Text and the HTTP/1.1 reader do.
func splitHead(raw string) (head, blank, body string) {
	crlf := strings.Index(raw, "\r\n\r\n")
	lf := strings.Index(raw, "\n\n")
	switch {
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return raw[:crlf], "\r\n\r\n", raw[crlf+4:]
	case lf >= 0:
		return raw[:lf], "\n\n", raw[lf+2:]
	}
	return raw, "", ""
}

// headField is the value of the first field named name in head, read in
// either the HTTP/1.1 form or the HTTP/2 text form. Pseudo-header fields
// are skipped.
func headField(head, name string) (string, bool) {
	lines := strings.Split(head, "\n")
	for _, line := range lines[1:] {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, ":") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(key), name) {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// splitMessages cuts a message-form body into its messages. firstLine is
// the request line the body starts on. The body must start with a separator.
func splitMessages(body string, firstLine int) ([]formMessage, error) {
	var messages []formMessage
	var current *formMessage
	var text strings.Builder
	line := firstLine
	for rest := body; rest != ""; line++ {
		content, after, newline := strings.Cut(rest, "\n")
		whole := content
		if newline {
			whole += "\n"
		}
		rest = after
		if separator, ok := separatorLine(content); ok {
			if current != nil {
				current.text = text.String()
				messages = append(messages, *current)
			}
			current = &formMessage{line: line + 1, separator: separator}
			text.Reset()
			continue
		}
		if current == nil {
			return nil, fmt.Errorf("line %d: a message-form body must start with a %q line", line, messageSeparator)
		}
		text.WriteString(whole)
	}
	if current == nil {
		return nil, fmt.Errorf("line %d: a message-form body must start with a %q line", firstLine, messageSeparator)
	}
	current.text = text.String()
	return append(messages, *current), nil
}

// connectUnaryCodec is the codec a Connect unary content type names,
// application/proto or application/json, and false for any other type.
// A Connect unary request's body is its one message, with no envelope.
func connectUnaryCodec(contentType string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType, _, _ = strings.Cut(contentType, ";")
	}
	switch mediaType = strings.ToLower(strings.TrimSpace(mediaType)); mediaType {
	case "application/proto", "application/json":
		return strings.TrimPrefix(mediaType, "application/"), true
	}
	return "", false
}

// messageContentType is the content type a message of a request whose head
// has contentType is read and written with (requestSubject): a Connect
// unary type is read as its Connect streaming type, which names the same
// codec.
func messageContentType(contentType string) string {
	if codec, ok := connectUnaryCodec(contentType); ok {
		return "application/connect+" + codec
	}
	return contentType
}

// requestSubject is what decides the text form of the messages of a
// request whose head is head: its request target's path, the request
// direction, its content type as messageContentType reads it, and the
// protobuf schemas a named message is encoded against.
func requestSubject(head string, schemas stream.ProtoSchemas) stream.TextSubject {
	contentType, _ := headField(head, "content-type")
	line, _, _ := strings.Cut(head, "\n")
	var target string
	if fields := strings.Fields(line); len(fields) == 3 {
		target = fields[1]
	}
	return stream.TextSubject{
		Path:         stream.RequestPath(target),
		Direction:    domain.StreamDirectionRequest,
		ContentType:  messageContentType(contentType),
		ProtoSchemas: schemas,
	}
}

// namesFraming reports whether contentType names framing, a Connect unary
// type naming connect.
func namesFraming(contentType string, framing stream.Framing) bool {
	if _, unary := connectUnaryCodec(contentType); unary {
		return framing == stream.FramingConnect
	}
	return stream.FramingOf(contentType, false) == framing
}

// EncodeMessageForm is raw, a request whose body is a message-form body
// written as is rather than as an Armory template, encoded for framing
// into the request to send (encodeMessageForm), as a Launchpad launch
// that names a framing is sent. An empty framing, or one Marasi does not
// encode, is an error.
func EncodeMessageForm(raw string, framing stream.Framing, schemas stream.ProtoSchemas) (string, error) {
	if framing == stream.FramingNone || validateFraming(framing) != nil {
		return "", fmt.Errorf("a message-form request's framing must be grpc, grpc-web or connect, not %q", framing)
	}
	return encodeMessageForm(raw, framing, schemas)
}

// encodeMessageForm turns a rendered request whose body is in message form
// into the request to send: the head as rendered and each message encoded
// for the head's content type, in a new envelope, the whole body in base64
// for gRPC-Web text, or a Connect unary request's one message as the body.
// Every length is computed here, so payloads of any length give
// well-formed messages, and an HTTP/1.1 head's Content-Length is set to
// the body's length. A message under a named separator is encoded against
// the schema in schemas that defines the method the head's path names,
// looked up now; with none, it is refused with ErrNoSchema.
func encodeMessageForm(raw string, framing stream.Framing, schemas stream.ProtoSchemas) (string, error) {
	head, blank, body := splitHead(raw)
	if blank == "" {
		return "", errors.New("a message-form request needs a blank line after its head")
	}
	contentType, _ := headField(head, "content-type")
	if !namesFraming(contentType, framing) {
		return "", fmt.Errorf("the content type %q does not name the template's framing %s", contentType, framing)
	}
	bodyLine := strings.Count(head, "\n") + strings.Count(blank, "\n") + 1
	messages, err := splitMessages(body, bodyLine)
	if err != nil {
		return "", err
	}
	_, unary := connectUnaryCodec(contentType)
	if unary && len(messages) != 1 {
		return "", fmt.Errorf("a Connect unary body must hold exactly one message, not %d", len(messages))
	}
	subject := requestSubject(head, schemas)
	protoscopeText := subject.Protoscope()
	var encoded []byte
	for i, message := range messages {
		text := message.text
		if !protoscopeText {
			// The line ending before the next separator, or ending the
			// body, is the separator's, not the JSON text's.
			text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
		}
		payload, err := subject.Payload(text, message.form)
		if errors.Is(err, protoscope.ErrSyntax) {
			// Encoding again behind the lines before it numbers the error's
			// line in the whole request; whitespace encodes to nothing.
			_, err = subject.Payload(strings.Repeat("\n", message.line-1)+text, message.form)
		}
		if errors.Is(err, stream.ErrNoSchema) {
			return "", fmt.Errorf("message %d (line %d column 1): %w: %s", i+1, message.line-1, err, subject.Path)
		}
		if err != nil {
			return "", fmt.Errorf("message %d: %w", i+1, err)
		}
		if unary {
			if message.compressed {
				return "", fmt.Errorf("message %d (line %d): a Connect unary message is compressed by the request's Content-Encoding, not under a compressed separator", i+1, message.line-1)
			}
			encoded = payload
			break
		}
		var flags byte
		if message.compressed {
			if payload, err = compressMessage(head, framing, payload); err != nil {
				return "", fmt.Errorf("message %d (line %d): %w", i+1, message.line-1, err)
			}
			flags = stream.CompressedFlags(flags)
		}
		encoded = append(encoded, stream.Envelope(flags, payload)...)
	}
	if stream.IsGRPCWebText(contentType) {
		encoded = []byte(base64.StdEncoding.EncodeToString(encoded))
	}
	return withContentLength(head, blank, len(encoded)) + blank + string(encoded), nil
}

// withContentLength is an HTTP/1.1 head with every Content-Length value set
// to n, and one added when it has none and n is not 0, with the line ends of
// blank, the blank line after the head. A head that uses
// Transfer-Encoding is returned unchanged. An HTTP/2 head carries no length,
// so it loses any content-length field it was captured with: the h2 engine
// sends fields as written, and a captured length would not fit a payload of
// another length.
func withContentLength(head, blank string, n int) string {
	if rawhttp.IsHTTP2Text(head) {
		return withoutContentLength(head)
	}
	if _, chunked := headField(head, "transfer-encoding"); chunked {
		return head
	}
	lines := strings.Split(head, "\n")
	found := false
	for i, line := range lines[1:] {
		name, ok := contentLengthLine(line)
		if !ok {
			continue
		}
		found = true
		eol := ""
		if strings.HasSuffix(line, "\r") {
			eol = "\r"
		}
		lines[i+1] = name + ": " + strconv.Itoa(n) + eol
	}
	if !found && n > 0 {
		// The head's last line has no line end: the blank line after the
		// head carries it.
		if strings.HasPrefix(blank, "\r") {
			lines[len(lines)-1] += "\r"
		}
		lines = append(lines, "Content-Length: "+strconv.Itoa(n))
	}
	return strings.Join(lines, "\n")
}

// withoutContentLength is head with every Content-Length field line removed.
func withoutContentLength(head string) string {
	lines := strings.Split(head, "\n")
	kept := lines[:1]
	for _, line := range lines[1:] {
		if _, ok := contentLengthLine(line); !ok {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// contentLengthLine reports whether line is a Content-Length field line,
// and the field name as written.
func contentLengthLine(line string) (string, bool) {
	name, _, ok := strings.Cut(line, ":")
	return name, ok && strings.EqualFold(strings.TrimSpace(name), "Content-Length")
}

// compressMessage compresses payload, a message under a compressed
// separator, with the per-message encoding head names for framing:
// grpc-encoding, or connect-content-encoding for Connect streaming. A head
// that names no encoding, identity, or one Marasi does not encode is an
// error.
func compressMessage(head string, framing stream.Framing, payload []byte) ([]byte, error) {
	field := stream.EncodingHeader(framing)
	encoding, _ := headField(head, field)
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return nil, fmt.Errorf("a compressed message needs a %s the request names, and it names none", field)
	}
	if !stream.Decodable(encoding) {
		return nil, fmt.Errorf("a compressed message cannot be compressed with the %s %q: Marasi compresses gzip and deflate", field, encoding)
	}
	return stream.Compress(encoding, payload)
}

// TemplateMessage is one message MessageFormTemplate puts in a
// message-form body.
type TemplateMessage struct {
	// Payload is the message's uncompressed payload.
	Payload []byte
	// Compressed reports that the message was sent compressed, so it goes
	// under a "--- message compressed ---" separator and is compressed
	// again when the template renders.
	Compressed bool
}

// MessageFormTemplate is MessageFormBody escaped as an Armory template
// (EscapeTemplate), so the template renders back to head and the
// payloads' bytes.
func MessageFormTemplate(head string, messages []TemplateMessage, schemas stream.ProtoSchemas, form stream.Form) (string, bool) {
	body, ok := MessageFormBody(head, messages, schemas, form)
	if !ok {
		return "", false
	}
	return EscapeTemplate(body), true
}

// MessageFormBody is head followed by messages as a message-form body,
// unescaped: each message's payload in its text form for the head's
// content type under a separator naming that form, in order. A protobuf
// message is in its protobuf named form when a schema in schemas defines
// the method head's path names and the payload parses against it, unless
// form is protoscope, and in the protobuf text form otherwise. A named
// form re-encodes from the schema, so it encodes to bytes that decode
// equal, not always the same bytes. A compressed message goes under a
// compressed separator. It reports false when the content type gives the
// messages no text form. An HTTP/2 head loses its content-length field,
// which encoding would drop (withContentLength).
func MessageFormBody(head string, messages []TemplateMessage, schemas stream.ProtoSchemas, form stream.Form) (string, bool) {
	if rawhttp.IsHTTP2Text(head) {
		head = withoutContentLength(head)
	}
	headText, _, _ := splitHead(head)
	subject := requestSubject(headText, schemas)
	protoscopeText := subject.Protoscope()
	if form != stream.FormProtoscope {
		// Named is a preference here: a message no schema matches is
		// written in the protobuf text form.
		form = ""
	}
	var body strings.Builder
	for _, message := range messages {
		text, textForm, ok, _ := subject.TextIn(message.Payload, form)
		if !ok {
			return "", false
		}
		body.WriteString(separatorFor(textForm, message.Compressed) + "\n")
		body.WriteString(text)
		// A JSON message's text always gets the line ending encoding
		// takes off again, so the message encodes byte for byte.
		if text != "" && (!protoscopeText || !strings.HasSuffix(text, "\n")) {
			body.WriteString("\n")
		}
	}
	return head + body.String(), true
}

// ConnectUnaryTemplate is ConnectUnaryBody escaped as an Armory template
// (EscapeTemplate), for the framing connect.
func ConnectUnaryTemplate(raw string, schemas stream.ProtoSchemas, form stream.Form) (string, bool) {
	body, ok := ConnectUnaryBody(raw, schemas, form)
	if !ok {
		return "", false
	}
	return EscapeTemplate(body), true
}

// ConnectUnaryBody is the captured Connect unary request raw as an
// unescaped message-form body for the framing connect: its head and its
// body as one message under a separator (MessageFormBody, with schemas and
// form). It reports false for any other request. A request is Connect
// unary when its content type is application/proto, or application/json
// with a Connect-Protocol-Version field, which an ordinary JSON API does
// not send. A body with a Content-Encoding or Transfer-Encoding is not
// read.
func ConnectUnaryBody(raw string, schemas stream.ProtoSchemas, form stream.Form) (string, bool) {
	head, blank, body := splitHead(raw)
	if blank == "" {
		return "", false
	}
	contentType, _ := headField(head, "content-type")
	codec, unary := connectUnaryCodec(contentType)
	if !unary {
		return "", false
	}
	if _, versioned := headField(head, "connect-protocol-version"); codec == "json" && !versioned {
		return "", false
	}
	for _, field := range []string{"content-encoding", "transfer-encoding"} {
		if value, ok := headField(head, field); ok && !strings.EqualFold(value, "identity") {
			return "", false
		}
	}
	return MessageFormBody(head+blank, []TemplateMessage{{Payload: []byte(body)}}, schemas, form)
}
