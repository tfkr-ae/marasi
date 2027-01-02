// Package stream cuts a streamed pair's body into stream messages
// (GLOSSARY: Streamed pair, Stream message, Message framing). It knows
// nothing of HTTP versions: an engine reads a direction's head, asks
// FramingOf whether it names a message framing, and feeds that direction's
// body to a Splitter, which hands back each stream message whole as the
// bytes it came in.
//
// See docs/adr/2026-11-20-streamed-pairs-are-recognised-from-the-head-and-other-pairs-stay-buffered.md.
package stream

import (
	"encoding/base64"
	"fmt"
	"mime"
	"strings"
)

// Framing is a message framing: how a direction's body is cut into stream
// messages. FramingNone is an ordinary body.
type Framing string

// Message framings.
const (
	FramingNone    Framing = ""
	FramingGRPC    Framing = "grpc"
	FramingGRPCWeb Framing = "grpc-web"
	FramingConnect Framing = "connect"
	FramingSSE     Framing = "sse"
	FramingNDJSON  Framing = "ndjson"
)

// DefaultMaxMessageSize is the per-message limit when none is set: the
// WebSocket message limit.
const DefaultMaxMessageSize = 64 * 1024 * 1024

// FramingOf is the message framing a direction's head names by its content
// type, FramingNone when it names none. response is true for a response
// head: server-sent events and NDJSON are streamed only in responses. Only
// the content type decides; the path and the body never do.
func FramingOf(contentType string, response bool) Framing {
	if contentType == "" {
		return FramingNone
	}
	mediaType := contentType
	if semi := strings.IndexByte(contentType, ';'); semi >= 0 {
		mediaType = contentType[:semi]
	}
	mediaType = strings.TrimSpace(mediaType)
	if strings.IndexByte(mediaType, ' ') >= 0 || strings.IndexByte(mediaType, '\t') >= 0 {
		if parsed, _, err := mime.ParseMediaType(contentType); err == nil {
			mediaType = parsed
		}
	}
	mediaType = toLowerASCIIIfNeeded(mediaType)
	switch {
	case suffixed(mediaType, "application/grpc-web"), suffixed(mediaType, "application/grpc-web-text"):
		return FramingGRPCWeb
	case suffixed(mediaType, "application/grpc"):
		return FramingGRPC
	case strings.HasPrefix(mediaType, "application/connect+"):
		return FramingConnect
	case !response:
		return FramingNone
	case mediaType == "text/event-stream":
		return FramingSSE
	case mediaType == "application/x-ndjson", mediaType == "application/jsonl":
		return FramingNDJSON
	}
	return FramingNone
}

func toLowerASCIIIfNeeded(s string) string {
	for i := range len(s) {
		if 'A' <= s[i] && s[i] <= 'Z' || s[i] >= 0x80 {
			return strings.ToLower(s)
		}
	}
	return s
}

// Enveloped reports whether framing cuts its messages into 5-byte envelopes,
// whose flags byte each message has.
func (f Framing) Enveloped() bool {
	return f == FramingGRPC || f == FramingGRPCWeb || f == FramingConnect
}

// IsGRPCWebText reports whether contentType is gRPC-Web in base64
// (application/grpc-web-text), whose envelopes are cut only once decoded.
func IsGRPCWebText(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return suffixed(strings.ToLower(strings.TrimSpace(mediaType)), "application/grpc-web-text")
}

// suffixed reports whether mediaType is base or base+codec.
func suffixed(mediaType, base string) bool {
	rest, ok := strings.CutPrefix(mediaType, base)
	return ok && (rest == "" || rest[0] == '+')
}

// base64Quantum is the length of a group of base64 characters that decodes
// on its own: 4 characters for 3 bytes, the last group padded with "=".
const base64Quantum = 4

// DecodeGRPCWebText decodes a gRPC-Web base64 body (IsGRPCWebText). A server
// may encode each frame on its own and join the padded chunks, so the body
// is decoded one quantum at a time, padding included; a short last group is
// decoded unpadded.
func DecodeGRPCWebText(body []byte) ([]byte, error) {
	decoded := make([]byte, 0, len(body)/base64Quantum*3)
	for len(body) > 0 {
		n := min(base64Quantum, len(body))
		encoding := base64.StdEncoding
		if n < base64Quantum {
			encoding = base64.RawStdEncoding
		}
		group, err := encoding.DecodeString(string(body[:n]))
		if err != nil {
			return nil, fmt.Errorf("decoding the gRPC-Web text body: %w", err)
		}
		decoded = append(decoded, group...)
		body = body[n:]
	}
	return decoded, nil
}
