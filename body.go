package marasi

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// BodyEnding is how the proxy's read of a body ended. The proxy reads each
// body whole before the chains run, so a modifier always sees what arrived.
type BodyEnding int

const (
	// BodyUnread means the proxy did not read the body: there is no
	// response yet, it is the proxy's own answer, or it is an upgrade's
	// connection.
	BodyUnread BodyEnding = iota
	// BodyComplete means the body arrived whole, or there was none.
	BodyComplete
	// BodyCutShort means the peer stopped sending, or the read failed,
	// before the body was whole.
	BodyCutShort
	// BodyTooLarge means the body passed the body threshold, so it was
	// forwarded as it arrived and only what came before is kept
	// (body_threshold.go).
	BodyTooLarge
)

// String returns the ending in words.
func (ending BodyEnding) String() string {
	switch ending {
	case BodyUnread:
		return "unread"
	case BodyComplete:
		return "complete"
	case BodyCutShort:
		return "cut short"
	case BodyTooLarge:
		return "too large"
	}
	return "BodyEnding(" + strconv.Itoa(int(ending)) + ")"
}

// bytesBody is an io.ReadCloser backed by an immutable byte slice, so repeated
// internal reads (readBody, readViewBody) recover the remaining bytes without
// copying through io.ReadAll.
type bytesBody struct {
	data []byte
	pos  int
}

func newBytesBody(data []byte) io.ReadCloser {
	return &bytesBody{data: data}
}

func (b *bytesBody) Read(p []byte) (int, error) {
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func (b *bytesBody) Close() error { return nil }

func (b *bytesBody) remaining() []byte {
	if b.pos >= len(b.data) {
		return nil
	}
	return b.data[b.pos:]
}

// readBody reads body whole and closes it. On a cut-short body it returns the
// bytes that arrived and why the read stopped.
func readBody(body io.ReadCloser) ([]byte, BodyEnding, error) {
	defer body.Close()
	if passed, ok := body.(passedBody); ok {
		return passed.remaining(), BodyTooLarge, nil
	}
	if bb, ok := body.(*bytesBody); ok {
		return bb.remaining(), BodyComplete, nil
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return data, BodyCutShort, err
	}
	return data, BodyComplete, nil
}

// cutShortBody gives back the bytes that arrived and then the error that cut
// the body short, so whoever reads it next fails as the original read did.
func cutShortBody(data []byte, err error) io.ReadCloser {
	return io.NopCloser(io.MultiReader(bytes.NewReader(data), errorReader{err}))
}

// errorReader fails every read with err.
type errorReader struct{ err error }

func (reader errorReader) Read([]byte) (int, error) { return 0, reader.err }

// readRequestBody reads req's body whole before the request chain runs and
// returns how it ended. The request keeps its framing, so it goes upstream as
// it arrived.
func readRequestBody(req *http.Request) BodyEnding {
	if req.Body == nil || req.Body == http.NoBody {
		return BodyComplete
	}
	data, ending, err := readBody(req.Body)
	if err != nil {
		req.Body = cutShortBody(data, err)
		return ending
	}
	req.Body = newBytesBody(data)
	return ending
}

// readResponseBody reads the pair's response body whole before the response
// chain runs and records how it ended. The view keeps the wire framing: the
// engine writes the body as it was framed unless a modifier changed it. A
// 101's body is the connection and is left unread, whatever the protocol, and so is a proxy
// error response, which Marasi made whole.
func readResponseBody(pair *Pair) error {
	res := pair.Response
	if res.StatusCode == http.StatusSwitchingProtocols || pair.FromMarasi() {
		return nil
	}
	data, ending, err := readBody(res.Body)
	pair.ResponseBodyEnding = ending
	if err != nil {
		res.Body = cutShortBody(data, err)
		return fmt.Errorf("%w: %w", ErrReadBody, err)
	}
	res.Body = newBytesBody(data)
	return nil
}
