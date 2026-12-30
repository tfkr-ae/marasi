package marasi

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// opaqueRelay is the two connections of an upgrade being relayed opaquely.
// For a WebSocket upgrade (out of scope), it follows the frame headers in each
// direction while copying bytes unchanged so a proxy-initiated close can finish
// an in-progress frame and write a close frame before closing the sockets.
// For any other protocol (such as h2c), it relays raw bytes and closes the
// sockets without a close frame.
type opaqueRelay struct {
	client, upstream io.ReadWriteCloser
	isWebSocket      bool
	closeTimeout     time.Duration

	closeSocketsOnce sync.Once
	closeSocketsErr  error

	startCloseOnce sync.Once
	closing        atomic.Bool
	invalid        atomic.Bool
	closeFinished  chan struct{}
	toUpstream     *opaqueWSDir
	toClient       *opaqueWSDir
}

func newOpaqueRelay(client, upstream io.ReadWriteCloser, isWebSocket bool) *opaqueRelay {
	relay := &opaqueRelay{
		client:        client,
		upstream:      upstream,
		isWebSocket:   isWebSocket,
		closeFinished: make(chan struct{}),
	}
	if isWebSocket {
		relay.toUpstream = &opaqueWSDir{
			relay:       relay,
			src:         client,
			dst:         upstream,
			wantMasked:  true,
			maskClose:   true,
			closeDoneCh: make(chan struct{}),
		}
		relay.toClient = &opaqueWSDir{
			relay:       relay,
			src:         upstream,
			dst:         client,
			wantMasked:  false,
			maskClose:   false,
			closeDoneCh: make(chan struct{}),
		}
	}
	return relay
}

func (r *opaqueRelay) closeSockets() error {
	r.closeSocketsOnce.Do(func() {
		r.closeSocketsErr = errors.Join(r.client.Close(), r.upstream.Close())
	})
	return r.closeSocketsErr
}

// startClose begins closing the relay without blocking the caller.
// For a WebSocket opaque relay whose framing is still valid, each direction
// finishes any in-progress frame, writes a close frame with closePayload (unless
// a close frame already passed in that direction), and then closes both sockets,
// bounded by closeTimeout. Other upgrades close their sockets immediately.
func (r *opaqueRelay) startClose(closePayload []byte) {
	r.startCloseOnce.Do(func() {
		r.closing.Store(true)
		if !r.isWebSocket || r.invalid.Load() {
			_ = r.closeSockets()
			close(r.closeFinished)
			return
		}
		frame := marasiws.Frame{
			Fin:     true,
			Opcode:  marasiws.OpClose,
			Payload: closePayload,
		}
		go r.closeWebSocket(frame)
	})
}

func (r *opaqueRelay) closeWebSocket(frame marasiws.Frame) {
	defer close(r.closeFinished)

	closeDir := func(d *opaqueWSDir) {
		d.mu.Lock()
		d.closing = true
		d.closeFrame = frame
		if d.exited {
			d.finishCloseLocked()
			d.mu.Unlock()
			return
		}
		if d.inFrame {
			// d.run() owns finishing the frame, writing the close frame, and
			// closing d.closeDoneCh.
			d.mu.Unlock()
			return
		}
		// d.run() is at a frame boundary and will see d.closing before writing
		// anything else to d.dst. Take ownership of the close write and signal.
		d.ownerClose = true
		shouldWrite := !d.closeSent && !r.invalid.Load()
		if shouldWrite {
			d.closeSent = true
		}
		d.mu.Unlock()

		if shouldWrite {
			_ = marasiws.WriteFrame(d.dst, frame, d.maskClose)
		}

		d.mu.Lock()
		d.finishCloseLocked()
		d.mu.Unlock()
	}

	go closeDir(r.toUpstream)
	go closeDir(r.toClient)

	timeout := r.closeTimeout
	if timeout <= 0 {
		timeout = marasiws.CloseHandshakeTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	wait := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-timer.C:
			return false
		}
	}

	if !wait(r.toUpstream.closeDoneCh) || !wait(r.toClient.closeDoneCh) {
		for _, d := range []*opaqueWSDir{r.toUpstream, r.toClient} {
			d.mu.Lock()
			d.timedOut = true
			d.mu.Unlock()
		}
	}

	_ = r.closeSockets()
	<-r.toUpstream.closeDoneCh
	<-r.toClient.closeDoneCh
}

func (r *opaqueRelay) runWebSocket() error {
	done := make(chan struct{}, 2)
	go func() {
		r.toUpstream.run()
		done <- struct{}{}
	}()
	go func() {
		r.toClient.run()
		done <- struct{}{}
	}()

	<-done
	if !r.closing.Load() {
		_ = r.closeSockets()
	}
	<-done
	if r.closing.Load() {
		<-r.closeFinished
		return r.closeSockets()
	}
	return r.closeSockets()
}

type opaqueWSDir struct {
	relay      *opaqueRelay
	src        io.Reader
	dst        io.Writer
	wantMasked bool
	maskClose  bool

	mu          sync.Mutex
	inFrame     bool
	closeSent   bool
	closing     bool
	timedOut    bool
	exited      bool
	ownerClose  bool
	closeFrame  marasiws.Frame
	closeDone   bool
	closeDoneCh chan struct{}
}

func (d *opaqueWSDir) finishCloseLocked() {
	if !d.closeDone {
		d.closeDone = true
		close(d.closeDoneCh)
	}
}

func (d *opaqueWSDir) run() {
	defer func() {
		d.mu.Lock()
		d.exited = true
		if !d.ownerClose {
			d.finishCloseLocked()
		}
		d.mu.Unlock()
	}()

	tracker := wsFrameTracker{wantMasked: d.wantMasked}
	buf := make([]byte, 32*1024)

	for {
		n, readErr := d.src.Read(buf)
		p := buf[:n]
		for len(p) > 0 {
			if d.relay.invalid.Load() {
				d.mu.Lock()
				d.inFrame = false
				closing := d.closing
				d.mu.Unlock()
				if closing {
					return
				}
				if _, err := d.dst.Write(p); err != nil {
					return
				}
				p = nil
				break
			}

			if tracker.atBoundary() {
				d.mu.Lock()
				if d.closing {
					d.mu.Unlock()
					return
				}
				d.inFrame = true
				d.mu.Unlock()
			}

			consumed, frameDone, invalid := tracker.advance(p)
			if invalid {
				d.relay.invalid.Store(true)
				_, writeErr := d.dst.Write(p)
				d.mu.Lock()
				d.inFrame = false
				closing := d.closing
				d.mu.Unlock()
				if writeErr != nil || closing {
					return
				}
				p = nil
				break
			}

			if _, err := d.dst.Write(p[:consumed]); err != nil {
				d.mu.Lock()
				d.inFrame = false
				d.mu.Unlock()
				return
			}
			p = p[consumed:]

			if frameDone {
				d.mu.Lock()
				if tracker.sawClose {
					d.closeSent = true
				}
				d.inFrame = false
				if d.closing {
					shouldWrite := !d.timedOut && !d.closeSent && !d.relay.invalid.Load()
					frame := d.closeFrame
					if shouldWrite {
						d.closeSent = true
					}
					d.mu.Unlock()
					if shouldWrite {
						_ = marasiws.WriteFrame(d.dst, frame, d.maskClose)
					}
					return
				}
				d.mu.Unlock()
			}
		}
		if readErr != nil {
			return
		}
	}
}

type wsFrameStage int

const (
	wsStageByte0 wsFrameStage = iota
	wsStageByte1
	wsStageExtLen
	wsStageMaskKey
	wsStagePayload
)

// wsFrameTracker follows RFC 6455 frame headers across arbitrary read chunks
// without modifying or buffering payload bytes.
type wsFrameTracker struct {
	wantMasked bool
	stage      wsFrameStage
	fragmented bool

	opcode    int
	fin       bool
	masked    bool
	lenBuf    [8]byte
	lenNeed   int
	lenHave   int
	maskNeed  int
	remaining int64

	sawClose bool
}

func (t *wsFrameTracker) atBoundary() bool {
	return t.stage == wsStageByte0
}

func (t *wsFrameTracker) finishFrame() {
	if t.opcode == marasiws.OpClose {
		t.sawClose = true
	}
	t.stage = wsStageByte0
}

// advance steps through p until one frame finishes, invalid framing bytes are
// encountered, or p is exhausted.
func (t *wsFrameTracker) advance(p []byte) (consumed int, frameDone bool, invalid bool) {
	i := 0
	for i < len(p) {
		switch t.stage {
		case wsStageByte0:
			b := p[i]
			i++
			t.fin = b&0x80 != 0
			t.opcode = int(b & 0x0f)
			switch t.opcode {
			case marasiws.OpContinuation:
				if !t.fragmented {
					return len(p), false, true
				}
				if t.fin {
					t.fragmented = false
				}
			case marasiws.OpText, marasiws.OpBinary:
				if t.fragmented {
					return len(p), false, true
				}
				if !t.fin {
					t.fragmented = true
				}
			case marasiws.OpClose, marasiws.OpPing, marasiws.OpPong:
				if !t.fin {
					return len(p), false, true
				}
			default:
				return len(p), false, true
			}
			t.stage = wsStageByte1

		case wsStageByte1:
			b := p[i]
			i++
			t.masked = b&0x80 != 0
			if t.masked != t.wantMasked {
				return len(p), false, true
			}
			len7 := b & 0x7f
			if t.opcode >= 0x8 && len7 > 125 {
				return len(p), false, true
			}
			switch len7 {
			case 126:
				t.lenNeed = 2
				t.lenHave = 0
				t.stage = wsStageExtLen
			case 127:
				t.lenNeed = 8
				t.lenHave = 0
				t.stage = wsStageExtLen
			default:
				t.remaining = int64(len7)
				if t.masked {
					t.maskNeed = 4
					t.stage = wsStageMaskKey
				} else if t.remaining > 0 {
					t.stage = wsStagePayload
				} else {
					t.finishFrame()
					return i, true, false
				}
			}

		case wsStageExtLen:
			take := min(len(p)-i, t.lenNeed-t.lenHave)
			copy(t.lenBuf[t.lenHave:], p[i:i+take])
			t.lenHave += take
			i += take
			if t.lenHave < t.lenNeed {
				return len(p), false, false
			}
			if t.lenNeed == 2 {
				t.remaining = int64(binary.BigEndian.Uint16(t.lenBuf[:2]))
			} else {
				raw := binary.BigEndian.Uint64(t.lenBuf[:8])
				if raw > math.MaxInt64 {
					return len(p), false, true
				}
				t.remaining = int64(raw)
			}
			if t.masked {
				t.maskNeed = 4
				t.stage = wsStageMaskKey
			} else if t.remaining > 0 {
				t.stage = wsStagePayload
			} else {
				t.finishFrame()
				return i, true, false
			}

		case wsStageMaskKey:
			take := min(len(p)-i, t.maskNeed)
			t.maskNeed -= take
			i += take
			if t.maskNeed > 0 {
				return len(p), false, false
			}
			if t.remaining > 0 {
				t.stage = wsStagePayload
			} else {
				t.finishFrame()
				return i, true, false
			}

		case wsStagePayload:
			avail := int64(len(p) - i)
			if avail < t.remaining {
				t.remaining -= avail
				return len(p), false, false
			}
			i += int(t.remaining)
			t.remaining = 0
			t.finishFrame()
			return i, true, false
		}
	}
	return len(p), false, false
}
