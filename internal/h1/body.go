package h1

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
)

// ErrBodyCutShort is returned with the body that arrived when the connection
// ends before the body's framing says it is complete.
var ErrBodyCutShort = errors.New("body cut short")

// maxChunkLine caps a chunk size line with its extensions, so a peer cannot
// make the codec buffer an endless line.
const maxChunkLine = 64 << 10

// readStep is how much of a body is read at a time, so a claimed length is
// not allocated before the bytes arrive.
const readStep = 32 << 10

// Chunk is one chunk of a chunked body as it was on the wire. The last chunk,
// of size zero, is kept as a Chunk with no Data and no End.
type Chunk struct {
	// Line is the chunk size line with its extensions and line end.
	Line []byte
	// Data is the chunk's data. It is shorter than Line declares only in a
	// body cut short.
	Data []byte
	// End is the line end after the data.
	End []byte
}

// Body is a message body as it was on the wire.
type Body struct {
	Framing Framing
	// Data is the body of a LengthFramed or UntilClose message.
	Data []byte
	// Chunks are the chunks of a Chunked body, the last chunk included.
	Chunks []Chunk
	// Trailer is the trailer section of a Chunked body. Its End is nil until
	// the section's ending empty line arrives.
	Trailer Header
	// Tail holds bytes of a chunked body cut short in the middle of a chunk
	// size line or a trailer line.
	Tail []byte
}

// Payload returns the body's content with any chunked coding removed.
func (b *Body) Payload() []byte {
	if b.Framing.Kind != Chunked {
		return b.Data
	}
	// Fast path: a single non-empty chunk (or all-empty chunks) returns the
	// existing capped slice without allocating and copying.
	nonEmpty := -1
	n := 0
	for i, c := range b.Chunks {
		if len(c.Data) > 0 {
			if nonEmpty == -1 {
				nonEmpty = i
			} else {
				nonEmpty = -2
			}
			n += len(c.Data)
		}
	}
	if n == 0 {
		return nil
	}
	if nonEmpty >= 0 {
		return b.Chunks[nonEmpty].Data
	}
	p := make([]byte, 0, n)
	for _, c := range b.Chunks {
		p = append(p, c.Data...)
	}
	return p
}

// WriteTo writes the body as it was read, or as far as it was read when it
// was cut short.
func (b *Body) WriteTo(w io.Writer) (int64, error) {
	if b.Framing.Kind != Chunked {
		n, err := w.Write(b.Data)
		return int64(n), err
	}
	if isBufferedWriter(w) {
		var total int64
		for _, c := range b.Chunks {
			for _, part := range [3][]byte{c.Line, c.Data, c.End} {
				if len(part) > 0 {
					n, err := w.Write(part)
					total += int64(n)
					if err != nil {
						return total, err
					}
				}
			}
		}
		if n, err := b.Trailer.WriteTo(w); err != nil {
			return total + n, err
		} else {
			total += n
		}
		if len(b.Tail) > 0 {
			n, err := w.Write(b.Tail)
			total += int64(n)
			if err != nil {
				return total, err
			}
		}
		return total, nil
	}
	n, err := w.Write(b.chunkedBytes())
	return int64(n), err
}

func (b *Body) chunkedBytes() []byte {
	size := b.Trailer.size() + len(b.Tail)
	for _, c := range b.Chunks {
		size += len(c.Line) + len(c.Data) + len(c.End)
	}
	out := make([]byte, 0, size)
	for _, c := range b.Chunks {
		out = append(out, c.Line...)
		out = append(out, c.Data...)
		out = append(out, c.End...)
	}
	out = b.Trailer.appendTo(out)
	out = append(out, b.Tail...)
	return out
}

// ParseBody parses wire bytes framed as f into a Body without allocating a
// bufio.Reader or copying chunk slices. Callers must not mutate wire after
// calling ParseBody.
func ParseBody(wire []byte, f Framing) (*Body, error) {
	b := &Body{Framing: f}
	switch f.Kind {
	case NoBody:
		return b, nil
	case LengthFramed:
		if int64(len(wire)) >= f.Length {
			b.Data = wire[:f.Length:f.Length]
			return b, nil
		}
		b.Data = wire
		return b, ErrBodyCutShort
	case UntilClose:
		b.Data = wire
		return b, nil
	case Chunked:
		err := parseChunkedBytes(wire, b)
		if err == io.ErrUnexpectedEOF {
			err = ErrBodyCutShort
		}
		return b, err
	default:
		return nil, fmt.Errorf("reading body: unknown framing %d", f.Kind)
	}
}

// parseChunkedBytes parses chunked wire bytes in-place into b, slicing wire
// directly so every Chunk and Trailer field shares wire with zero copies.
func parseChunkedBytes(wire []byte, b *Body) error {
	pos := 0
	for {
		lineStart := pos
		nl := bytes.IndexByte(wire[pos:], '\n')
		if nl < 0 {
			if len(wire)-pos > maxChunkLine {
				b.Tail = wire[lineStart:len(wire):len(wire)]
				return &FramingError{Cause: CauseBadChunkSize, Detail: "chunk size line too long"}
			}
			if lineStart < len(wire) {
				b.Tail = wire[lineStart:len(wire):len(wire)]
			}
			return io.ErrUnexpectedEOF
		}
		if nl+1 > maxChunkLine {
			b.Tail = wire[lineStart : pos+nl+1 : pos+nl+1]
			return &FramingError{Cause: CauseBadChunkSize, Detail: "chunk size line too long"}
		}
		lineEnd := pos + nl + 1
		pos = lineEnd
		lineBytes := wire[lineStart:lineEnd:lineEnd]
		size, ok := parseChunkLine(trimEOL(lineBytes))
		if !ok {
			b.Tail = lineBytes
			return &FramingError{Cause: CauseBadChunkSize, Detail: fmt.Sprintf("%q", trimEOL(lineBytes))}
		}
		if size == 0 {
			b.Chunks = append(b.Chunks, Chunk{Line: lineBytes})
			break
		}
		avail := int64(len(wire) - pos)
		if avail < size {
			var data []byte
			if avail > 0 {
				data = wire[pos:len(wire):len(wire)]
			}
			b.Chunks = append(b.Chunks, Chunk{Line: lineBytes, Data: data})
			return io.ErrUnexpectedEOF
		}
		dataEnd := pos + int(size)
		data := wire[pos:dataEnd:dataEnd]
		pos = dataEnd
		// Parse chunk end (LF or CRLF).
		if pos >= len(wire) {
			b.Chunks = append(b.Chunks, Chunk{Line: lineBytes, Data: data})
			return io.ErrUnexpectedEOF
		}
		endStart := pos
		c := wire[pos]
		pos++
		if c == '\n' {
			b.Chunks = append(b.Chunks, Chunk{Line: lineBytes, Data: data, End: wire[endStart:pos:pos]})
			continue
		}
		if c != '\r' {
			b.Chunks = append(b.Chunks, Chunk{Line: lineBytes, Data: data, End: wire[endStart:pos:pos]})
			return &FramingError{Cause: CauseBadChunkEnd, Detail: fmt.Sprintf("%q", c)}
		}
		if pos >= len(wire) {
			b.Chunks = append(b.Chunks, Chunk{Line: lineBytes, Data: data, End: wire[endStart:pos:pos]})
			return io.ErrUnexpectedEOF
		}
		c = wire[pos]
		pos++
		b.Chunks = append(b.Chunks, Chunk{Line: lineBytes, Data: data, End: wire[endStart:pos:pos]})
		if c != '\n' {
			return &FramingError{Cause: CauseBadChunkEnd, Detail: fmt.Sprintf("%q", c)}
		}
	}
	// Parse trailer section in-place.
	trailerStart := pos
	var fields fieldSpans
	for {
		lineStart := pos
		nl := bytes.IndexByte(wire[pos:], '\n')
		if nl < 0 {
			if len(wire)-trailerStart > MaxHeadBytes {
				fields.end, fields.stop = lineStart, lineStart
				b.Trailer = fields.header(wire)
				b.Tail = wire[lineStart:len(wire):len(wire)]
				return ErrHeadTooLarge
			}
			fields.end, fields.stop = lineStart, lineStart
			b.Trailer = fields.header(wire)
			if lineStart < len(wire) {
				b.Tail = wire[lineStart:len(wire):len(wire)]
			}
			return io.ErrUnexpectedEOF
		}
		lineEnd := pos + nl + 1
		if lineEnd-trailerStart > MaxHeadBytes {
			fields.end, fields.stop = lineStart, lineStart
			b.Trailer = fields.header(wire)
			b.Tail = wire[lineStart:lineEnd:lineEnd]
			return ErrHeadTooLarge
		}
		pos = lineEnd
		content := trimEOL(wire[lineStart:lineEnd])
		if len(content) == 0 {
			fields.end, fields.stop = lineStart, lineEnd
			b.Trailer = fields.header(wire)
			return nil
		}
		if content[0] == ' ' || content[0] == '\t' {
			if len(fields.starts) == 0 {
				fields.end, fields.stop = lineStart, lineStart
				b.Trailer = fields.header(wire)
				b.Tail = wire[lineStart:lineEnd:lineEnd]
				return fmt.Errorf("parsing field line %q: continuation without a field: %w", content, ErrMalformedHead)
			}
			if !validValue(content) {
				fields.end, fields.stop = lineStart, lineStart
				b.Trailer = fields.header(wire)
				b.Tail = wire[lineStart:lineEnd:lineEnd]
				return fmt.Errorf("parsing field line %q: %w", content, ErrMalformedHead)
			}
			continue
		}
		name, value, ok := bytes.Cut(content, []byte(":"))
		if !ok || !isToken(name) || !validValue(value) {
			fields.end, fields.stop = lineStart, lineStart
			b.Trailer = fields.header(wire)
			b.Tail = wire[lineStart:lineEnd:lineEnd]
			return fmt.Errorf("parsing field line %q: %w", content, ErrMalformedHead)
		}
		fields.starts = append(fields.starts, lineStart)
	}
}

// ReadBody reads a body framed as f. When the connection ends early it
// returns the bytes that arrived with ErrBodyCutShort. Any other read error
// also comes with what arrived. A malformed chunked body gives a
// *FramingError.
func ReadBody(br *bufio.Reader, f Framing) (*Body, error) {
	b := &Body{Framing: f}
	var err error
	switch f.Kind {
	case NoBody:
	case LengthFramed:
		b.Data, err = readN(br, nil, f.Length)
	case UntilClose:
		b.Data, err = io.ReadAll(br)
	case Chunked:
		err = readChunked(br, b)
	default:
		return nil, fmt.Errorf("reading body: unknown framing %d", f.Kind)
	}
	if err == io.ErrUnexpectedEOF {
		err = ErrBodyCutShort
	}
	return b, err
}

// readN appends up to n bytes to buf. It returns io.ErrUnexpectedEOF with
// what arrived when the input ends first.
func readN(br *bufio.Reader, buf []byte, n int64) ([]byte, error) {
	for n > 0 {
		step := int(min(n, readStep))
		start := len(buf)
		buf = slices.Grow(buf, step)[:start+step]
		got, err := io.ReadFull(br, buf[start:])
		buf = buf[:start+got]
		n -= int64(got)
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return buf, err
		}
	}
	return buf, nil
}

// chunkSpan locates one chunk while its buffers still grow: line, end and
// stop are offsets in the wire buffer, data and dataStop in the data buffer.
type chunkSpan struct {
	line, end, stop int
	data, dataStop  int
}

// readChunked reads chunks into two buffers, one for framing bytes and one
// for data, and slices them once both stop growing, so a body of many chunks
// costs a few allocations rather than several per chunk.
func readChunked(br *bufio.Reader, b *Body) error {
	var wire, data []byte
	var spans []chunkSpan
	tail := -1
	var fields fieldSpans
	trailers := false

	err := func() error {
		for {
			sp := chunkSpan{line: len(wire)}
			var err error
			wire, err = readLine(br, wire, len(wire)+maxChunkLine)
			if err == ErrHeadTooLarge {
				tail = sp.line
				return &FramingError{Cause: CauseBadChunkSize, Detail: "chunk size line too long"}
			}
			if err != nil {
				tail = sp.line
				return err
			}
			size, ok := parseChunkLine(trimEOL(wire[sp.line:]))
			if !ok {
				tail = sp.line
				return &FramingError{Cause: CauseBadChunkSize, Detail: fmt.Sprintf("%q", trimEOL(wire[sp.line:]))}
			}
			sp.data = len(data)
			sp.end = len(wire)
			if size == 0 {
				sp.dataStop, sp.stop = sp.data, sp.end
				spans = append(spans, sp)
				break
			}
			data, err = readN(br, data, size)
			sp.dataStop = len(data)
			if err != nil {
				sp.stop = sp.end
				spans = append(spans, sp)
				return err
			}
			wire, err = readChunkEnd(br, wire)
			sp.stop = len(wire)
			spans = append(spans, sp)
			if err != nil {
				return err
			}
		}
		trailers = true
		start := len(wire)
		var err error
		wire, fields, err = readFields(br, wire, start+MaxHeadBytes)
		if err != nil {
			tail = fields.stop
		}
		return err
	}()

	if len(spans) > 0 {
		b.Chunks = make([]Chunk, len(spans))
		for i, sp := range spans {
			c := Chunk{
				Line: wire[sp.line:sp.end:sp.end],
			}
			if sp.dataStop > sp.data {
				c.Data = data[sp.data:sp.dataStop:sp.dataStop]
			}
			if sp.stop > sp.end {
				c.End = wire[sp.end:sp.stop:sp.stop]
			}
			b.Chunks[i] = c
		}
	}
	if trailers {
		b.Trailer = fields.header(wire)
	}
	if tail >= 0 && tail < len(wire) {
		b.Tail = wire[tail:len(wire):len(wire)]
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// readChunkEnd appends the line end that must follow chunk data.
func readChunkEnd(br *bufio.Reader, wire []byte) ([]byte, error) {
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
	c, err = br.ReadByte()
	if err != nil {
		return wire, err
	}
	wire = append(wire, c)
	if c != '\n' {
		return wire, &FramingError{Cause: CauseBadChunkEnd, Detail: fmt.Sprintf("%q", c)}
	}
	return wire, nil
}

// parseChunkLine parses a chunk size line without its line end: hex digits,
// then nothing or optional whitespace and ';' extensions (RFC 9112 §7.1.1).
func parseChunkLine(line []byte) (int64, bool) {
	var n int64
	i := 0
	for ; i < len(line) && isHex(line[i]); i++ {
		if n > (1<<63-1)>>4 {
			return 0, false
		}
		n = n<<4 | int64(unhex(line[i]))
	}
	if i == 0 {
		return 0, false
	}
	ext := bytes.TrimLeft(line[i:], " \t")
	if len(ext) > 0 && ext[0] != ';' {
		return 0, false
	}
	if len(ext) == 0 && len(line) > i {
		// Whitespace after the size with no extension after it.
		return 0, false
	}
	return n, validValue(ext)
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c <= 'F':
		return c - 'A' + 10
	default:
		return c - 'a' + 10
	}
}
