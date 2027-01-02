package h1

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

// WireReader reads a body framed as f and gives its bytes exactly as they
// were on the wire, chunk lines and trailers included, ending with io.EOF
// where the framing ends and reading nothing past it. It stops where
// ReadBody would, with the same errors: ErrBodyCutShort when the connection
// ends first, a *FramingError for a malformed chunked body. ReadBody of the
// bytes it gave returns the Body ReadBody would have read.
//
// Read is resumable across transient os.ErrDeadlineExceeded errors from the
// underlying reader: any bytes already consumed from br are retained in
// partial so the next Read continues cleanly once the deadline is cleared.
//
// It is how a body too large to read whole is forwarded as it arrives.
type WireReader struct {
	br      *bufio.Reader
	chunked bool
	// state is what comes next; left is the data still to read of a
	// length-framed body or the current chunk.
	state      wireState
	left       int64
	pending    []byte
	partial    []byte // incomplete line/chunk-end bytes preserved across read deadlines
	trailerLen int    // total trailer bytes validated so far, capped at MaxHeadBytes
	hasTrailer bool   // whether at least one trailer field has been read (for obsolete folds)
	err        error
}

type wireState int

const (
	wireData wireState = iota
	wireUntilClose
	wireChunkLine
	wireChunkEnd
	wireTrailers
	wireDone
)

// NewWireReader reads the body framed as f from br.
func NewWireReader(br *bufio.Reader, f Framing) *WireReader {
	r := &WireReader{br: br}
	switch f.Kind {
	case LengthFramed:
		r.state, r.left = wireData, f.Length
	case UntilClose:
		r.state = wireUntilClose
	case Chunked:
		r.state, r.chunked = wireChunkLine, true
	default:
		r.state = wireDone
	}
	if r.state == wireData && r.left == 0 {
		r.state = wireDone
	}
	return r
}

// Ended reports whether every byte of the body was read, so the next Read
// gives what is left of it and then io.EOF. A body that failed never ended:
// the connection is not at the start of another message.
func (r *WireReader) Ended() bool {
	return r.state == wireDone
}

// HasPending reports whether Read can deliver bytes or a terminal error
// without reading from the underlying bufio.Reader.
func (r *WireReader) HasPending() bool {
	return len(r.pending) > 0 || r.err != nil || r.state == wireDone
}

func (r *WireReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 && r.err == nil {
		if r.state == wireData || r.state == wireUntilClose {
			return r.readData(p)
		}
		if timeoutErr := r.step(); timeoutErr != nil {
			return 0, timeoutErr
		}
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	return 0, r.err
}

// readData reads body data: the rest of a length-framed body or chunk, or
// a body that runs until close.
func (r *WireReader) readData(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.state == wireData && int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.br.Read(p)
	if r.state == wireUntilClose {
		if err == io.EOF {
			r.state, r.err = wireDone, io.EOF
		} else if errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		} else if err != nil {
			r.err = err
		}
		return n, nil
	}
	r.left -= int64(n)
	switch {
	case r.left == 0 && r.chunked:
		r.state = wireChunkEnd
	case r.left == 0:
		r.state, r.err = wireDone, io.EOF
	case errors.Is(err, os.ErrDeadlineExceeded):
		return n, err
	case err == io.EOF || err == io.ErrUnexpectedEOF:
		r.err = ErrBodyCutShort
	case err != nil:
		r.err = err
	}
	return n, nil
}

// step reads the framing bytes that come next into pending. A non-nil return
// value is a transient os.ErrDeadlineExceeded that did not latch r.err.
func (r *WireReader) step() error {
	var err error
	switch r.state {
	case wireChunkLine:
		r.partial, err = readLine(r.br, r.partial, maxChunkLine)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		line := r.partial
		r.partial = nil
		if err == ErrHeadTooLarge {
			r.err = &FramingError{Cause: CauseBadChunkSize, Detail: "chunk size line too long"}
			return nil
		}
		r.pending = line
		if err == nil {
			size, ok := parseChunkLine(trimEOL(r.pending))
			switch {
			case !ok:
				r.err = &FramingError{Cause: CauseBadChunkSize, Detail: fmt.Sprintf("%q", trimEOL(r.pending))}
				return nil
			case size == 0:
				r.state = wireTrailers
			default:
				r.state, r.left = wireData, size
			}
		}
	case wireChunkEnd:
		r.partial, err = readChunkEndResumable(r.br, r.partial)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		r.pending = r.partial
		r.partial = nil
		r.state = wireChunkLine
	case wireTrailers:
		r.partial, err = readLine(r.br, r.partial, MaxHeadBytes-r.trailerLen)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		line := r.partial
		r.partial = nil
		if err == nil {
			r.trailerLen += len(line)
			content := trimEOL(line)
			switch {
			case len(content) == 0:
				r.pending = line
				r.state = wireDone
				return nil
			case content[0] == ' ' || content[0] == '\t':
				if !r.hasTrailer {
					r.err = fmt.Errorf("parsing field line %q: continuation without a field: %w", content, ErrMalformedHead)
					return nil
				}
				if !validValue(content) {
					r.err = fmt.Errorf("parsing field line %q: %w", content, ErrMalformedHead)
					return nil
				}
				r.pending = line
				return nil
			default:
				name, value, ok := bytes.Cut(content, []byte(":"))
				if !ok || !isToken(name) || !validValue(value) {
					r.err = fmt.Errorf("parsing field line %q: %w", content, ErrMalformedHead)
					return nil
				}
				r.hasTrailer = true
				r.pending = line
				return nil
			}
		}
		r.pending = line
	case wireDone:
		r.err = io.EOF
		return nil
	}
	switch err {
	case nil:
	case io.EOF, io.ErrUnexpectedEOF:
		r.err = ErrBodyCutShort
	default:
		r.err = err
	}
	return nil
}

// readChunkEndResumable appends the chunk-end line ending (LF or CRLF) to wire,
// resuming cleanly if a read deadline interrupted between CR and LF.
func readChunkEndResumable(br *bufio.Reader, wire []byte) ([]byte, error) {
	if len(wire) == 0 {
		c, err := br.ReadByte()
		if err != nil {
			return wire, err
		}
		wire = append(wire, c)
		if c == '\n' {
			return wire, nil
		}
		if c != '\r' {
			return wire, &FramingError{Cause: CauseBadChunkEnd, Detail: fmt.Sprintf("%q", c)}
		}
	}
	c, err := br.ReadByte()
	if err != nil {
		return wire, err
	}
	wire = append(wire, c)
	if c != '\n' {
		return wire, &FramingError{Cause: CauseBadChunkEnd, Detail: fmt.Sprintf("%q", c)}
	}
	return wire, nil
}
