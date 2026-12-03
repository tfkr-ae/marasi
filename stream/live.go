package stream

import (
	"encoding/binary"

	"github.com/google/uuid"
)

// LiveMessage is a stream message on its way through the proxy, between
// being read and being forwarded: what the processStreamMessage hooks see
// and change.
type LiveMessage struct {
	// ID is the message's UUID, the one it is stored with.
	ID uuid.UUID
	// PairID is the request/response pair whose body carries the message.
	PairID uuid.UUID
	// Direction is "request" or "response".
	Direction string
	// Path is the pair's request path, without its query, which with
	// Direction and ContentType decides the text form (TextSubject).
	Path string
	// ProtoSchemas are the open project's protobuf schemas
	// (TextSubject.ProtoSchemas).
	ProtoSchemas ProtoSchemas
	// Framing is the direction's message framing.
	Framing Framing
	// ContentType is the content type of the direction's head, which
	// names the codec the text form is read with.
	ContentType string
	// Flags is the envelope's flags byte.
	Flags byte
	// Payload is the message without its envelope, decoded when it is
	// compressed with a Decodable encoding, as it is on the wire otherwise.
	Payload []byte
	// Encoding is the direction's per-message encoding, from the head
	// field EncodingHeader names; "" when the head names none.
	Encoding string
	// ReadOnly means the payload is compressed with an encoding the proxy
	// does not decode, so it is shown as it came and a change to it is
	// refused.
	ReadOnly bool
	// Metadata holds extension annotations, keyed by extension name.
	Metadata map[string]any
	// Dropped means the message is not forwarded.
	Dropped bool
	// Skipped means later extensions do not see the message.
	Skipped bool
}

// Compressed reports whether the envelope's compressed flag is set: the
// message is compressed on the wire. Payload is decoded unless ReadOnly.
func (m *LiveMessage) Compressed() bool {
	return Compressed(m.Framing, m.Flags)
}

// Compressed reports whether an envelope with flags, of framing, carries a
// compressed message.
func Compressed(framing Framing, flags byte) bool {
	return framing.Enveloped() && flags&flagCompressed != 0
}

// flagTrailers is the envelope flag bit of a gRPC-Web trailers frame.
const flagTrailers = 0x80

// IsTrailersFrame reports whether a message with flags is a gRPC-Web
// trailers frame, whose payload is the call's trailer block.
func IsTrailersFrame(framing Framing, flags byte) bool {
	return framing == FramingGRPCWeb && flags&flagTrailers != 0
}

// flagEndStream is the envelope flag bit of a Connect end-of-stream
// message.
const flagEndStream = 0x02

// IsEndOfStream reports whether a message with flags is a Connect
// end-of-stream message, whose payload is JSON (the end-of-stream error
// and trailers) whatever codec the content type names.
func IsEndOfStream(framing Framing, flags byte) bool {
	return framing == FramingConnect && flags&flagEndStream != 0
}

// Uncompressed is flags with the compressed flag cleared: the flags of an
// edited message, which goes out uncompressed.
func Uncompressed(flags byte) byte {
	return flags &^ flagCompressed
}

// TextSubject is what decides the message's text form.
func (m *LiveMessage) TextSubject() TextSubject {
	return TextSubject{Path: m.Path, Direction: m.Direction, ContentType: m.ContentType, Flags: m.Flags, ProtoSchemas: m.ProtoSchemas}
}

// Text is the payload in its text form in want, "" for the default
// (TextSubject.TextIn), and false when the framing and codec have none or
// the payload is compressed with an encoding the proxy does not decode.
// FormNamed for a message no schema matches fails with ErrNoSchema.
func (m *LiveMessage) Text(want Form) (string, bool, error) {
	if m.ReadOnly {
		return "", false, nil
	}
	text, _, ok, err := m.TextSubject().TextIn(m.Payload, want)
	return text, ok, err
}

// SetText replaces the payload with what text in form encodes to
// (TextSubject.Edit): form "" is the form Text shows by default, and text
// equal to the payload's text is no change. Text that cannot be encoded
// is refused, and the payload is unchanged.
func (m *LiveMessage) SetText(text string, form Form) error {
	payload, err := m.TextSubject().Edit(m.Payload, text, form)
	if err != nil {
		return err
	}
	m.Payload = payload
	return nil
}

// Envelope is payload in the gRPC, gRPC-Web and Connect envelope: the flags
// byte and the big-endian payload length, then the payload.
func Envelope(flags byte, payload []byte) []byte {
	raw := make([]byte, envelopeLength+len(payload))
	raw[0] = flags
	binary.BigEndian.PutUint32(raw[1:envelopeLength], uint32(len(payload)))
	copy(raw[envelopeLength:], payload)
	return raw
}
