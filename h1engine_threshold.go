package marasi

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tfkr-ae/marasi/internal/h1"
)

// An HTTP/1.1 body read up to the body threshold (body_threshold.go). A
// body is read whole, unless its head declares a length over the
// threshold, the bytes read pass it, or it stalls for bodyStallWait after
// some arrived: then it is h1Passing, and the engine forwards what arrived
// and the rest as it comes, with its framing exactly as on the wire.

// h1Passing is a body forwarded as it arrives.
type h1Passing struct {
	// arrived are the wire bytes read before the body passed.
	arrived []byte
	// declared is set when the head declared a length over the threshold:
	// Marasi then sent no 100 Continue, so the origin's goes to the client.
	declared bool
	// rest gives the body's remaining wire bytes as they arrive, then
	// io.EOF, or the error that cut the body short.
	rest *wirePump
	// sent is closed once a request's rest went to the origin, or failed
	// to; sentAll is set before when all of it went. nil until it goes.
	sent    chan struct{}
	sentAll bool
}

// sendRest forwards the rest of a passing request body to the origin on
// its own goroutine, while the origin's answer is read. A body that does
// not all go closes the origin connection.
func (p *h1Passing) sendRest(origin *originConn) {
	p.sent = make(chan struct{})
	go func() {
		defer close(p.sent)
		if p.sentAll = p.forward(origin.bw); !p.sentAll {
			origin.conn.Close()
		}
	}()
}

// unfinished reports whether the rest of the body was not all read, so the
// connection it comes on cannot carry another message. It stops the read.
func (p *h1Passing) unfinished() bool {
	if p == nil {
		return false
	}
	if p.rest.ended.Load() {
		if p.sent == nil {
			// Nothing takes the last bytes, so the pump waits to hand
			// them on. Once the rest is being sent, sendRest takes them.
			p.rest.close()
		}
		return false
	}
	p.rest.close()
	return true
}

// wirePump reads a body's wire bytes on its own goroutine, so the engine
// can forward a body that passed the threshold or stalled while it arrives.
type wirePump struct {
	chunks chan []byte
	stop   chan struct{}
	once   sync.Once
	// err is why the read ended, set before chunks closes.
	err  error
	left []byte
	// ended is set once the last of the body was read, before it is
	// handed on, so a peer answering it cannot overtake it.
	ended atomic.Bool
}

func startWirePump(r *h1.WireReader) *wirePump {
	p := &wirePump{chunks: make(chan []byte), stop: make(chan struct{})}
	go func() {
		defer close(p.chunks)
		for {
			buf := make([]byte, bodyChunkSize)
			n, err := r.Read(buf)
			if r.Ended() {
				p.ended.Store(true)
			}
			if n > 0 {
				select {
				case p.chunks <- buf[:n]:
				case <-p.stop:
					p.err = errors.New("the body's read was stopped")
					return
				}
			}
			if err != nil {
				p.err = err
				return
			}
		}
	}()
	return p
}

// Read gives the pumped bytes, then io.EOF or the error that ended them.
func (p *wirePump) Read(b []byte) (int, error) {
	if len(p.left) == 0 {
		chunk, ok := <-p.chunks
		if !ok {
			return 0, p.err
		}
		p.left = chunk
	}
	n := copy(b, p.left)
	p.left = p.left[n:]
	return n, nil
}

// close stops the pump. The goroutine ends once its read returns, which
// closing the connection it reads makes happen.
func (p *wirePump) close() { p.once.Do(func() { close(p.stop) }) }

// readBodyOrPass reads a body framed as framing from br whole, or up to the
// point it passes threshold or stalls for bodyStallWait after bytes began to
// arrive. On the common fast path (conn != nil and the body completes within
// threshold without stalling), reading runs directly on the caller's goroutine
// with conn's native read deadline for stall detection, avoiding a per-body
// pump goroutine, 32 KiB scratch buffers, timers, and double parsing.
func readBodyOrPass(conn net.Conn, br *bufio.Reader, framing h1.Framing, threshold int64) (*h1.Body, *h1Passing, error) {
	if framing.Kind == h1.NoBody {
		return &h1.Body{Framing: framing}, nil, nil
	}
	if h1DeclaresOver(framing, threshold) {
		pump := startWirePump(h1.NewWireReader(br, framing))
		return &h1.Body{Framing: framing}, &h1Passing{rest: pump, declared: true}, nil
	}
	if conn != nil {
		if framing.Kind == h1.LengthFramed {
			return readLengthFramedDirect(conn, br, framing)
		}
		return readWireDirect(conn, br, framing, threshold)
	}
	return readBodyViaPump(br, framing, threshold)
}

// readLengthFramedDirect reads a Content-Length body directly into one buffer
// on the caller's goroutine. When bytes are already buffered in br (the usual
// case for small bodies), it completes without setting any deadline or making
// any syscall. Only if a subsequent read stalls past bodyStallWait does it
// hand the remaining length off to a wirePump.
func readLengthFramedDirect(conn net.Conn, br *bufio.Reader, framing h1.Framing) (*h1.Body, *h1Passing, error) {
	if framing.Length == 0 {
		return &h1.Body{Framing: framing}, nil, nil
	}
	initialCap := int(min(framing.Length, bodyChunkSize))
	buf := make([]byte, 0, initialCap)
	deadlineSet := false
	defer func() {
		if deadlineSet {
			_ = conn.SetReadDeadline(time.Time{})
		}
	}()
	for int64(len(buf)) < framing.Length {
		rem := framing.Length - int64(len(buf))
		step := int(min(rem, bodyChunkSize))
		if len(buf) > 0 && br.Buffered() == 0 {
			_ = conn.SetReadDeadline(time.Now().Add(bodyStallWait))
			deadlineSet = true
		}
		start := len(buf)
		buf = slices.Grow(buf, step)[:start+step]
		n, err := br.Read(buf[start:])
		buf = buf[:start+n]
		if err == nil {
			continue
		}
		if deadlineSet && errors.Is(err, os.ErrDeadlineExceeded) {
			_ = conn.SetReadDeadline(time.Time{})
			deadlineSet = false
			remaining := framing.Length - int64(len(buf))
			pump := startWirePump(h1.NewWireReader(br, h1.Framing{Kind: h1.LengthFramed, Length: remaining}))
			return &h1.Body{Framing: framing, Data: buf}, &h1Passing{arrived: buf, rest: pump}, nil
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			err = h1.ErrBodyCutShort
		}
		return &h1.Body{Framing: framing, Data: buf}, nil, err
	}
	return &h1.Body{Framing: framing, Data: buf}, nil, nil
}

// readWireDirect reads a Chunked or UntilClose body directly on the caller's
// goroutine via h1.WireReader, handing the live WireReader off to a wirePump
// only if the body exceeds threshold or stalls for bodyStallWait.
func readWireDirect(conn net.Conn, br *bufio.Reader, framing h1.Framing, threshold int64) (*h1.Body, *h1Passing, error) {
	wr := h1.NewWireReader(br, framing)
	initialCap := 512
	if buffered := br.Buffered(); buffered > initialCap {
		initialCap = min(buffered, bodyChunkSize)
	}
	arrived := make([]byte, 0, initialCap)
	deadlineSet := false
	defer func() {
		if deadlineSet {
			_ = conn.SetReadDeadline(time.Time{})
		}
	}()
	for {
		if len(arrived) > 0 && br.Buffered() == 0 && !wr.HasPending() {
			_ = conn.SetReadDeadline(time.Now().Add(bodyStallWait))
			deadlineSet = true
		}
		start := len(arrived)
		avail := cap(arrived) - start
		if avail == 0 {
			grow := min(max(cap(arrived), 512), bodyChunkSize)
			arrived = slices.Grow(arrived, grow)
			avail = cap(arrived) - start
		}
		step := min(avail, bodyChunkSize)
		n, err := wr.Read(arrived[start : start+step])
		arrived = arrived[:start+n]
		if n > 0 && int64(len(arrived)) > threshold {
			if deadlineSet {
				_ = conn.SetReadDeadline(time.Time{})
				deadlineSet = false
			}
			return passedWire(arrived, framing, startWirePump(wr))
		}
		if err == nil {
			continue
		}
		if deadlineSet && errors.Is(err, os.ErrDeadlineExceeded) {
			_ = conn.SetReadDeadline(time.Time{})
			deadlineSet = false
			return passedWire(arrived, framing, startWirePump(wr))
		}
		body, parseErr := h1.ParseBody(arrived, framing)
		if parseErr == nil && err != io.EOF {
			parseErr = err
		}
		return body, nil, parseErr
	}
}

// readBodyViaPump is the fallback path when no net.Conn is available to enforce
// bodyStallWait via SetReadDeadline.
func readBodyViaPump(br *bufio.Reader, framing h1.Framing, threshold int64) (*h1.Body, *h1Passing, error) {
	pump := startWirePump(h1.NewWireReader(br, framing))
	var arrived []byte
	var stall bodyStall
	stalled := make(chan struct{}, 1)
	defer stall.stop()
	for {
		select {
		case chunk, ok := <-pump.chunks:
			if !ok {
				body, err := h1.ParseBody(arrived, framing)
				if err == nil && pump.err != io.EOF {
					err = pump.err
				}
				return body, nil, err
			}
			arrived = append(arrived, chunk...)
			if int64(len(arrived)) > threshold {
				return passedWire(arrived, framing, pump)
			}
			// A wait that ended as these bytes came is not a stall.
			select {
			case <-stalled:
			default:
			}
			stall.arrived(func() {
				select {
				case stalled <- struct{}{}:
				default:
				}
			})
		case <-stalled:
			return passedWire(arrived, framing, pump)
		}
	}
}

// passedWire is the body of the bytes that arrived before it passed, and
// its h1Passing.
func passedWire(arrived []byte, framing h1.Framing, pump *wirePump) (*h1.Body, *h1Passing, error) {
	body, _ := h1.ParseBody(arrived, framing)
	return body, &h1Passing{arrived: arrived, rest: pump}, nil
}

// forward writes the rest of the passing body to w as it arrives, flushing
// each piece, and reports whether all of it went.
func (p *h1Passing) forward(w *bufio.Writer) bool {
	buf := make([]byte, bodyChunkSize)
	for {
		n, err := p.rest.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil || w.Flush() != nil {
				p.rest.close()
				return false
			}
		}
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
	}
}

// endOriginAfterResponse ends the origin connection after a response that
// does not keep it. While the rest of a passed request body is still being
// sent on it, it stays open as it would going direct: the origin decides
// when it ends, and the client connection stays open until then (linger).
func (c *h1Conn) endOriginAfterResponse(passing *h1Passing) {
	if passing == nil || passing.sent == nil || c.origin == nil {
		c.closeOrigin()
		return
	}
	c.lingering, c.origin = c.origin, nil
}

// linger waits until the origin closes the lingering connection or the
// rest of the request body went, then closes it.
func (p *h1Passing) linger(origin *originConn) {
	if p != nil && p.sent != nil {
		closed := make(chan struct{})
		go func() {
			io.Copy(io.Discard, origin.br)
			close(closed)
		}()
		select {
		case <-p.sent:
		case <-closed:
		}
	}
	origin.conn.Close()
}

// h1DeclaresOver reports whether a head declares a body longer than
// threshold, which goes as it arrives from the start.
func h1DeclaresOver(framing h1.Framing, threshold int64) bool {
	return framing.Kind == h1.LengthFramed && framing.Length > threshold
}
