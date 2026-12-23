package marasi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// errLaunchConnectionRedirected is returned when a Lua extension, Checkpoint
// edit, or newly added waypoint tries to redirect a normal launch off its
// pinned launch connection.
var errLaunchConnectionRedirected = errors.New("launch connection cannot be redirected to another origin")

// openH2LaunchConnection dials an origin for an HTTP/2 launch connection,
// negotiating ALPN "h2" alone over TLS (refusing fallback) or prior-knowledge
// h2c over plain TCP, starts h2Origin immediately, registers the connection,
// and publishes OnLaunchConnectionOpened.
func (proxy *Proxy) openH2LaunchConnection(
	ctx context.Context,
	id uuid.UUID,
	name string,
	target domain.LaunchTarget,
	dialAddr, wpOrig, wpOver string,
) (domain.LaunchConnection, error) {
	dialCtx := ctx
	if target.TLS {
		dialCtx = withOriginALPN(dialCtx, []string{domain.ProtocolHTTP2})
		if target.SNI != "" {
			dialCtx = withOriginSNI(dialCtx, target.SNI)
		}
	}
	conn, err := proxy.dialOrigin(dialCtx, target.Scheme(), dialAddr)
	if err != nil {
		return domain.LaunchConnection{}, err
	}
	if target.TLS && conn.protocol() != domain.ProtocolHTTP2 {
		_ = conn.Close()
		return domain.LaunchConnection{}, errOriginNotH2
	}

	now := time.Now().UTC()
	lc := &launchConnection{
		proxy: proxy,
		meta: domain.LaunchConnection{
			ID:       id,
			Name:     name,
			Target:   target,
			Protocol: domain.LaunchConnectionProtocolH2,
			State:    domain.LaunchConnectionOpen,
			OpenedAt: now,
		},
		dialAddr:         dialAddr,
		waypointOriginal: wpOrig,
		waypointOverride: wpOver,
		route:            conn.route,
		conn:             conn,
		h2Opening:        true,
	}

	origin, err := startH2Origin(conn, dialAddr, lc.onH2OriginGoAway, lc.onH2OriginEnd, proxy.bodyThreshold())
	if err != nil {
		_ = conn.Close()
		return domain.LaunchConnection{}, err
	}

	proxy.launchConnMu.Lock()
	if current := proxy.CurrentRoute(); current != nil && conn.route != current {
		proxy.launchConnMu.Unlock()
		origin.close()
		return domain.LaunchConnection{}, errLaunchConnectionRouteSwapped
	}
	if proxy.launchConns == nil {
		proxy.launchConns = make(map[uuid.UUID]*launchConnection)
	}
	lc.mu.Lock()
	lc.h2Origin = origin
	opened := lc.meta
	lc.mu.Unlock()
	proxy.launchConns[id] = lc
	proxy.launchConnMu.Unlock()

	if proxy.OnLaunchConnectionOpened != nil {
		proxy.OnLaunchConnectionOpened(opened)
	}

	lc.mu.Lock()
	lc.h2Opening = false
	closedEarly := !lc.closed && !lc.busy && (lc.h2OriginGone || lc.h2OriginEnded)
	lc.mu.Unlock()
	if closedEarly {
		lc.close(domain.LaunchConnectionReasonOriginClosed, false)
	}
	return opened, nil
}

// onH2OriginGoAway handles a GOAWAY frame sent by the origin on an h2 launch
// connection. While busy it forwards the GOAWAY to the active h2Conn; while
// idle it immediately transitions the launch connection to closed with reason
// "origin_closed".
func (lc *launchConnection) onH2OriginGoAway(last uint32, code http2.ErrCode, debug []byte) {
	lc.mu.Lock()
	lc.h2OriginGone = true
	active := lc.activeH2
	closeNow := !lc.closed && !lc.busy && !lc.h2Opening
	lc.mu.Unlock()

	if active != nil {
		active.originGoAway(last, code, debug)
	}
	if closeNow {
		lc.close(domain.LaunchConnectionReasonOriginClosed, false)
	}
}

// onH2OriginEnd handles the underlying HTTP/2 origin connection closing. While
// busy it informs the active h2Conn so the in-flight stream ends; while idle it
// immediately transitions the launch connection to closed with reason
// "origin_closed".
func (lc *launchConnection) onH2OriginEnd() {
	lc.mu.Lock()
	lc.h2OriginEnded = true
	active := lc.activeH2
	closeNow := !lc.closed && !lc.busy && !lc.h2Opening
	lc.mu.Unlock()

	if active != nil {
		active.originGone()
	}
	if closeNow {
		lc.close(domain.LaunchConnectionReasonOriginClosed, false)
	}
}

// startH2LaunchOnConnection validates and launches a normal HTTP/2 request on
// an open h2 launch connection through the full HTTP/2 proxy pipeline.
func (proxy *Proxy) startH2LaunchOnConnection(options domain.LaunchOptions) (*launchEntry, error) {
	lc, err := proxy.acquireLaunchConnection(*options.ConnectionID, domain.LaunchConnectionProtocolH2)
	if err != nil {
		return nil, err
	}

	target := lc.meta.Target
	request, err := readRawRequestWithTarget(string(options.Raw), target.TLS, &target)
	if err != nil {
		lc.release("")
		return nil, err
	}
	if request.h2 == nil {
		lc.release("")
		return nil, domain.ErrLaunchConnectionProtocolMismatch
	}

	ctx, cancel := context.WithCancel(context.Background())
	entry, err := proxy.registerLaunch(options.LaunchpadID, cancel)
	if err != nil {
		cancel()
		lc.release("")
		return nil, err
	}

	launched, err := launchedRequest(request, entry.launch)
	if err != nil {
		proxy.removeLaunch(entry.launch.ID)
		cancel()
		lc.release("")
		return nil, err
	}
	if launched.Metadata == nil {
		launched.Metadata = make(map[string]any)
	}
	launched.Metadata["connection_id"] = lc.meta.ID.String()
	if lc.waypointOverride != "" {
		launched.Metadata["original_host"] = lc.waypointOriginal
		launched.Metadata["override_host"] = lc.waypointOverride
	}
	proxy.launchMu.Lock()
	entry.launched = launched
	proxy.launchMu.Unlock()

	credentials := "Basic " + base64.StdEncoding.EncodeToString([]byte("marasi:"+proxy.clientWorkToken))
	headerMetadata := map[string]any{
		"connection_id": lc.meta.ID.String(),
		"target":        target.Metadata(),
	}
	if lc.waypointOverride != "" {
		headerMetadata["original_host"] = lc.waypointOriginal
		headerMetadata["override_host"] = lc.waypointOverride
	}
	encodedMeta, err := json.Marshal(headerMetadata)
	if err != nil {
		proxy.removeLaunch(entry.launch.ID)
		cancel()
		lc.release("")
		return nil, fmt.Errorf("encoding launch metadata: %w", err)
	}
	internal := [][2]string{
		{"Proxy-Authorization", credentials},
		{"x-marasi-metadata", string(encodedMeta)},
		{launchIDHeader, entry.launch.ID.String()},
	}

	if proxy.OnLaunchStarted != nil {
		proxy.OnLaunchStarted(entry.launch)
	}
	go proxy.runH2LaunchOnConnection(ctx, entry.launch.ID, request, internal, lc)
	return entry, nil
}

// launchConnectionProtocol returns the protocol of an open launch connection if
// present, along with whether it exists in the open or closed registry.
func (proxy *Proxy) launchConnectionProtocol(id uuid.UUID) (domain.LaunchConnectionProtocol, error) {
	proxy.launchConnMu.Lock()
	if lc, ok := proxy.launchConns[id]; ok {
		proto := lc.meta.Protocol
		proxy.launchConnMu.Unlock()
		return proto, nil
	}
	_, wasClosed := proxy.closedLaunchConns[id]
	proxy.launchConnMu.Unlock()
	if wasClosed {
		return "", domain.ErrLaunchConnectionClosed
	}
	return "", domain.ErrLaunchConnectionNotFound
}

// runH2LaunchOnConnection carries one normal HTTP/2 launch through a pinned
// h2Conn backed by lc.h2Origin, reusing the single origin HTTP/2 connection
// across sequential streams (1, 3, 5...).
func (proxy *Proxy) runH2LaunchOnConnection(
	ctx context.Context,
	id uuid.UUID,
	request *rawRequest,
	internal [][2]string,
	lc *launchConnection,
) {
	clientConn, serverConn := newH2LaunchPipe()

	c := newH1Conn(proxy.engine, serverConn)
	c.tunnel = lc.meta.Target.HostPort()
	if lc.meta.Target.TLS {
		c.protocol = domain.ProtocolHTTP2
	} else {
		c.protocol = protocolH2C
	}

	origin := lc.h2Origin
	h := &h2Conn{
		c:            c,
		engine:       proxy.engine,
		conn:         serverConn,
		br:           c.br,
		flow:         newH2Flow(),
		decoder:      hpack.NewDecoder(4096, nil),
		streams:      make(map[uint32]*h2Stream),
		sent:         make(map[uint32]uint32),
		origin:       origin,
		originAddr:   lc.dialAddr,
		pinnedOrigin: true,
		pinnedTarget: lc.meta.Target.HostPort(),
	}
	h.framer = http2.NewFramer(c.bw, c.br)
	h.framer.AllowIllegalWrites = true
	h.w = newH2Writer(c.bw, h.framer)

	if origin != nil {
		origin.mu.Lock()
		h.maxStreams, h.maxStreamsSet = origin.maxStreams, origin.maxStreamsSet
		origin.mu.Unlock()
	}

	lc.mu.Lock()
	lc.activeH2 = h
	originAlreadyEnded := lc.h2OriginEnded
	lc.mu.Unlock()
	if originAlreadyEnded {
		h.originGone()
	}

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		defer c.cancel()
		defer serverConn.Close()
		h.serve()
	}()

	var cancelStream atomic.Pointer[func()]
	stop := context.AfterFunc(ctx, func() {
		if reset := cancelStream.Load(); reset != nil {
			(*reset)()
		}
		_ = clientConn.Close()
	})

	_, err := sendH2Raw(clientConn, request, internal, func(reset func()) {
		cancelStream.Store(&reset)
	})
	stop()
	_ = clientConn.Close()
	<-serverDone

	lc.mu.Lock()
	lc.activeH2 = nil
	originFailed := lc.h2OriginGone || lc.h2OriginEnded
	lc.mu.Unlock()

	var closeReason domain.LaunchConnectionCloseReason
	switch {
	case ctx.Err() != nil:
		if proxy.isLaunchInterrupted(id) {
			closeReason = domain.LaunchConnectionReasonInterrupted
		} else {
			closeReason = domain.LaunchConnectionReasonCancelled
		}
	case originFailed:
		closeReason = domain.LaunchConnectionReasonOriginClosed
	}
	lc.release(closeReason)

	if ctx.Err() != nil || err != nil {
		if err != nil {
			log.Printf("launch %s : %v", id, err)
		}
		proxy.endLaunch(id, domain.LaunchFailed, domain.LaunchReasonNetworkError)
		return
	}
	proxy.endLaunch(id, domain.LaunchCompleted, "")
}

// h2LaunchPipeBufferSize bounds each direction's in-memory buffer between
// sendH2Raw and the pinned h2Conn so bidirectional HTTP/2 control frames
// (preface, SETTINGS, WINDOW_UPDATE, RST_STREAM) never deadlock.
const h2LaunchPipeBufferSize = 256 * 1024

// newH2LaunchPipe returns a connected pair of buffered in-memory net.Conns
// that support deadlines and CloseWrite.
func newH2LaunchPipe() (net.Conn, net.Conn) {
	aToB := newMemPipeBuf(h2LaunchPipeBufferSize)
	bToA := newMemPipeBuf(h2LaunchPipeBufferSize)
	return &memPipeConn{r: bToA, w: aToB, local: memPipeAddr("h2-launch-client"), remote: memPipeAddr("h2-launch-server")},
		&memPipeConn{r: aToB, w: bToA, local: memPipeAddr("h2-launch-server"), remote: memPipeAddr("h2-launch-client")}
}

type memPipeAddr string

func (a memPipeAddr) Network() string { return "pipe" }
func (a memPipeAddr) String() string  { return string(a) }

type memPipeBuf struct {
	mu            sync.Mutex
	buf           []byte
	max           int
	closedW       bool
	closedR       bool
	notify        chan struct{}
	readDeadline  time.Time
	writeDeadline time.Time
}

func newMemPipeBuf(max int) *memPipeBuf {
	return &memPipeBuf{max: max, notify: make(chan struct{})}
}

func (b *memPipeBuf) broadcastLocked() {
	close(b.notify)
	b.notify = make(chan struct{})
}

func (b *memPipeBuf) read(p []byte) (int, error) {
	for {
		b.mu.Lock()
		if b.closedR {
			b.mu.Unlock()
			return 0, net.ErrClosed
		}
		if len(b.buf) > 0 {
			n := copy(p, b.buf)
			b.buf = b.buf[n:]
			if len(b.buf) == 0 {
				b.buf = nil
			} else if cap(b.buf) > 2*b.max {
				b.buf = append([]byte(nil), b.buf...)
			}
			b.broadcastLocked()
			b.mu.Unlock()
			return n, nil
		}
		if b.closedW {
			b.mu.Unlock()
			return 0, io.EOF
		}
		deadline := b.readDeadline
		ch := b.notify
		b.mu.Unlock()

		if !deadline.IsZero() {
			d := time.Until(deadline)
			if d <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(d)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
				return 0, os.ErrDeadlineExceeded
			}
		} else {
			<-ch
		}
	}
}

func (b *memPipeBuf) write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		b.mu.Lock()
		if b.closedW || b.closedR {
			b.mu.Unlock()
			return written, io.ErrClosedPipe
		}
		if len(b.buf) < b.max {
			space := b.max - len(b.buf)
			chunk := p
			if len(chunk) > space {
				chunk = p[:space]
			}
			b.buf = append(b.buf, chunk...)
			written += len(chunk)
			p = p[len(chunk):]
			b.broadcastLocked()
			b.mu.Unlock()
			continue
		}
		deadline := b.writeDeadline
		ch := b.notify
		b.mu.Unlock()

		if !deadline.IsZero() {
			d := time.Until(deadline)
			if d <= 0 {
				return written, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(d)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
				return written, os.ErrDeadlineExceeded
			}
		} else {
			<-ch
		}
	}
	return written, nil
}

type memPipeConn struct {
	r, w          *memPipeBuf
	local, remote memPipeAddr
}

func (c *memPipeConn) Read(p []byte) (int, error)  { return c.r.read(p) }
func (c *memPipeConn) Write(p []byte) (int, error) { return c.w.write(p) }

func (c *memPipeConn) Close() error {
	c.r.mu.Lock()
	c.r.closedR = true
	c.r.broadcastLocked()
	c.r.mu.Unlock()

	c.w.mu.Lock()
	c.w.closedW = true
	c.w.broadcastLocked()
	c.w.mu.Unlock()
	return nil
}

func (c *memPipeConn) CloseWrite() error {
	c.w.mu.Lock()
	c.w.closedW = true
	c.w.broadcastLocked()
	c.w.mu.Unlock()
	return nil
}

func (c *memPipeConn) LocalAddr() net.Addr  { return c.local }
func (c *memPipeConn) RemoteAddr() net.Addr { return c.remote }

func (c *memPipeConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	_ = c.SetWriteDeadline(t)
	return nil
}

func (c *memPipeConn) SetReadDeadline(t time.Time) error {
	c.r.mu.Lock()
	c.r.readDeadline = t
	c.r.broadcastLocked()
	c.r.mu.Unlock()
	return nil
}

func (c *memPipeConn) SetWriteDeadline(t time.Time) error {
	c.w.mu.Lock()
	c.w.writeDeadline = t
	c.w.broadcastLocked()
	c.w.mu.Unlock()
	return nil
}
