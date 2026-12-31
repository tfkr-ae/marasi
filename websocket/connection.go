package websocket

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// ErrConnectionClosed is returned when operating on a closed connection.
var ErrConnectionClosed = errors.New("websocket connection is closed")

// errForwarding marks a failure to write a relayed frame to its peer.
var errForwarding = errors.New("forwarding websocket frame")

const (
	// DirectionFromClient marks a message originating from the client.
	DirectionFromClient = "client"
	// DirectionFromServer marks a message originating from the server.
	DirectionFromServer = "server"
	// CloseHandshakeTimeout bounds the local close handshake.
	CloseHandshakeTimeout = time.Second
	// RelayedCloseTimeout bounds how long the peers may stay silent during a
	// close handshake between them. It runs from the first relayed close
	// frame; the peers normally finish by dropping TCP well before then. It
	// pauses while any message is in process, held in Checkpoint or running
	// in an extension, and restarts in full when processing ends, so time
	// Marasi spends on a message never counts against the peers. A message
	// held forever keeps the connection open.
	RelayedCloseTimeout = 5 * time.Second
)

// ProcessFunc processes a live message before it is forwarded.
type ProcessFunc func(*Message) error

// HijackedConn adapts a hijacked net.Conn and its buffered reader/writer so
// WebSocket frame I/O uses the TLS-aware buffered stream.
type HijackedConn struct {
	net.Conn
	// ReadWriter is the buffered stream returned by session hijacking.
	ReadWriter *bufio.ReadWriter
}

// Read reads from the buffered reader.
func (c *HijackedConn) Read(p []byte) (int, error) {
	return c.ReadWriter.Read(p)
}

// Write writes to the buffered writer and flushes.
func (c *HijackedConn) Write(p []byte) (int, error) {
	n, err := c.ReadWriter.Write(p)
	if err != nil {
		return n, err
	}
	if err := c.ReadWriter.Flush(); err != nil {
		return n, err
	}
	return n, nil
}

// Connection is a live bidirectional WebSocket relay between client and upstream.
type Connection struct {
	// ID uniquely identifies the live connection.
	ID uuid.UUID
	// RequestID is the HTTP upgrade request that opened the connection.
	RequestID uuid.UUID

	clientReader io.Reader
	client       io.ReadWriteCloser
	upstream     io.ReadWriteCloser

	clientLeg   *leg
	upstreamLeg *leg

	closeOnce    sync.Once
	closeErr     error
	done         chan struct{}
	closedRecord chan domain.WebSocketConnection
	closing      atomic.Bool
	running      atomic.Bool
	messageCount atomic.Int64
	// started is set when Run begins and stays set. The setters configure
	// fields the relay goroutines read without locks, so they must run
	// before it.
	started atomic.Bool
	// closeRelayed is set once a peer's close frame has been relayed. The
	// relay then keeps both directions open so the reply close reaches the
	// other peer, and tears down when a peer drops TCP or when the peers
	// stay silent for relayedCloseTimeout with no message in process.
	closeRelayed        atomic.Bool
	relayedCloseTimeout time.Duration
	// inProcess counts the messages in c.process, so relayedCloseTimeout
	// pauses while Marasi itself holds one.
	inProcess processCount

	mu          sync.RWMutex
	closeCode   int
	closeReason string
	// closeOwned is set once the proxy starts the close itself. The close
	// details are then the proxy's, and no peer's close replaces them.
	closeOwned bool

	process    ProcessFunc
	onShutdown func(uuid.UUID)

	maxMessageSize int64
	// inflaters decompress each peer's compressed messages, by the
	// direction they come from. They are nil without permessage-deflate.
	inflaters  map[string]*inflater
	onProgress func(domain.WebSocketMessageProgress)
	onTooBig   func(MessageTooBig)
	onInflate  func(InflateFailure)
}

// NewConnection creates a connection that relays between client and upstream.
// clientReader may differ from client when buffered data must be consumed first.
func NewConnection(
	id uuid.UUID,
	requestID uuid.UUID,
	clientReader io.Reader,
	client io.ReadWriteCloser,
	upstream io.ReadWriteCloser,
	process ProcessFunc,
) *Connection {
	return &Connection{
		ID:           id,
		RequestID:    requestID,
		clientReader: clientReader,
		client:       client,
		upstream:     upstream,
		clientLeg:    &leg{w: client, errPrefix: "writing websocket frame to client"},
		upstreamLeg:  &leg{w: upstream, mask: true, errPrefix: "writing websocket frame upstream"},
		process:      process,
		done:         make(chan struct{}),
		closedRecord: make(chan domain.WebSocketConnection, 1),

		relayedCloseTimeout: RelayedCloseTimeout,
		maxMessageSize:      DefaultMaxMessageSize,
	}
}

// SetMaxMessageSize sets the per-message size limit in bytes. A value of zero
// or less keeps the current limit. Call it before Run; it panics after.
func (c *Connection) SetMaxMessageSize(limit int64) {
	c.mustNotHaveStarted("SetMaxMessageSize")
	if limit > 0 {
		c.maxMessageSize = limit
	}
}

// SetDeflate makes the proxy the permessage-deflate endpoint on both legs
// with the negotiated params (docs/adr/2026-10-11-proxy-terminates-permessage-deflate-per-leg.md). Each direction gets its own
// inflater and deflater: the client's parameters govern messages from the
// client, inflated from the client and deflated toward the upstream, and the
// server's govern messages from the server. A nil params means no deflate.
// Call it before Run; it panics after.
func (c *Connection) SetDeflate(params *domain.WebSocketDeflate) {
	c.mustNotHaveStarted("SetDeflate")
	if params == nil {
		c.inflaters = nil
		c.upstreamLeg.deflater = nil
		c.clientLeg.deflater = nil
		return
	}
	c.inflaters = map[string]*inflater{
		DirectionFromClient: newInflater(params.ClientNoContextTakeover),
		DirectionFromServer: newInflater(params.ServerNoContextTakeover),
	}
	c.upstreamLeg.deflater = newDeflater(params.ClientNoContextTakeover, params.ClientMaxWindowBits)
	c.clientLeg.deflater = newDeflater(params.ServerNoContextTakeover, params.ServerMaxWindowBits)
}

// SetProgressHandler registers a callback for messages whose frames are still
// arriving. It runs on the relay goroutine and must not block. Call it before
// Run; it panics after.
func (c *Connection) SetProgressHandler(handler func(domain.WebSocketMessageProgress)) {
	c.mustNotHaveStarted("SetProgressHandler")
	c.onProgress = handler
}

// SetMessageTooBigHandler registers a callback invoked when a message goes
// over the size limit, after the close frames are sent. Call it before Run;
// it panics after.
func (c *Connection) SetMessageTooBigHandler(handler func(MessageTooBig)) {
	c.mustNotHaveStarted("SetMessageTooBigHandler")
	c.onTooBig = handler
}

// SetInflateFailureHandler registers a callback invoked when a compressed
// message cannot be inflated, after the message is processed and the close
// frames are sent. Call it before Run; it panics after.
func (c *Connection) SetInflateFailureHandler(handler func(InflateFailure)) {
	c.mustNotHaveStarted("SetInflateFailureHandler")
	c.onInflate = handler
}

// mustNotHaveStarted panics when Run has begun: setter configures what the
// relay goroutines read without synchronisation.
func (c *Connection) mustNotHaveStarted(setter string) {
	if c.started.Load() {
		panic("websocket: Connection." + setter + " called after Run")
	}
}

// ClosedRecord receives the final in-memory connection state after the relay ends.
func (c *Connection) ClosedRecord() <-chan domain.WebSocketConnection {
	return c.closedRecord
}

// PublishClosedRecord makes the final state available before persistence starts.
func (c *Connection) PublishClosedRecord(record domain.WebSocketConnection) {
	c.closedRecord <- record
}

// MessageCount returns how many messages have been processed on this connection.
func (c *Connection) MessageCount() int64 {
	return c.messageCount.Load()
}

func (c *Connection) handleFrame(
	frame Frame,
	source string,
	out frameSink,
) (stop bool, err error) {
	message, err := NewMessage(c.ID, c.RequestID, source, frame)
	if err != nil {
		return false, fmt.Errorf("creating websocket message: %w", err)
	}

	if frame.Opcode == OpClose {
		// An invalid close payload is relayed unchanged so the receiving
		// endpoint judges it; the relay only records what it saw.
		if _, _, err := ParseClosePayload(frame.Payload); err != nil {
			message.Metadata["close_error"] = err.Error()
		}
	}

	return c.handleMessage(message, out)
}

// handleMessage processes a whole message and forwards it unless it was
// dropped or only recorded (Passthrough). A message other than a close that
// goes to a peer the relay already sent a close is processed and recorded
// with metadata dropped_after_close, and not forwarded
// (docs/adr/2026-11-17-the-relay-forwards-nothing-after-a-close.md). It
// reports whether the message is a close.
func (c *Connection) handleMessage(message *Message, out frameSink) (isClose bool, err error) {
	received := message.Opcode
	if !message.Passthrough {
		message.toward = out
		message.noteDroppedAfterClose()
	}

	if c.process != nil {
		if err := c.runProcess(message); err != nil {
			return false, fmt.Errorf("processing websocket message: %w", err)
		}
	}

	isClose = received == OpClose || message.Opcode == OpClose
	if isClose {
		code, reason := closeDetailsSeen(message.Payload)
		c.setCloseDetails(code, reason)
	}

	if message.Passthrough || message.Dropped {
		return isClose, nil
	}
	if isClose && !c.closing.Load() {
		// Mark the handshake before the close goes out: the receiving peer
		// may drop TCP as soon as it reads it, and the other direction must
		// then see a clean end, not a read error.
		c.noteCloseRelayed()
	}
	// The peer may have been sent a close while this message was in
	// process, such as held in Checkpoint. The leg decides, in the order
	// frames go out.
	sent, err := out.forward(message.outgoing()...)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errForwarding, err)
	}
	message.forwarded(sent)

	return isClose, nil
}

// noteCloseRelayed marks the peers' close handshake as started and, while the
// relay runs, bounds how long it may take.
func (c *Connection) noteCloseRelayed() {
	if !c.closeRelayed.CompareAndSwap(false, true) || !c.running.Load() {
		return
	}
	go func() {
		if c.awaitPeerSilence() {
			_ = c.shutdown()
		}
	}()
}

// runProcess runs c.process on message and counts the message as in process
// meanwhile.
func (c *Connection) runProcess(message *Message) error {
	c.inProcess.begin()
	defer c.inProcess.end()
	err := c.process(message)
	if err == nil {
		c.messageCount.Add(1)
	}
	return err
}

// awaitPeerSilence waits until relayedCloseTimeout passes with no message in
// process and reports true, or reports false once the connection shuts down.
// Processing that begins stops the wait, which restarts in full when no
// message is in process again.
func (c *Connection) awaitPeerSilence() bool {
	for {
		busy, changed := c.inProcess.state()
		if busy {
			select {
			case <-c.done:
				return false
			case <-changed:
				continue
			}
		}
		timer := time.NewTimer(c.relayedCloseTimeout)
		select {
		case <-c.done:
			timer.Stop()
			return false
		case <-changed:
			timer.Stop()
		case <-timer.C:
			// Processing may have begun as the timer fired.
			if busy, _ := c.inProcess.state(); !busy {
				return true
			}
		}
	}
}

// peerSilence returns a channel that is closed when awaitPeerSilence reports
// silence. Its goroutine ends when the connection shuts down.
func (c *Connection) peerSilence() <-chan struct{} {
	silent := make(chan struct{})
	go func() {
		if c.awaitPeerSilence() {
			close(silent)
		}
	}()
	return silent
}

// processCount counts the messages in process and signals each change
// between none and some.
type processCount struct {
	mu sync.Mutex
	n  int
	// changed is closed, and replaced, when n moves between zero and
	// non-zero.
	changed chan struct{}
}

func (p *processCount) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	if p.n == 1 {
		p.signalLocked()
	}
}

func (p *processCount) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n--
	if p.n == 0 {
		p.signalLocked()
	}
}

func (p *processCount) signalLocked() {
	if p.changed != nil {
		close(p.changed)
	}
	p.changed = make(chan struct{})
}

// state reports whether any message is in process, and a channel that is
// closed when that next changes.
func (p *processCount) state() (busy bool, changed <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.changed == nil {
		p.changed = make(chan struct{})
	}
	return p.n > 0, p.changed
}

func (c *Connection) shutdown() error {
	c.closeOnce.Do(func() {
		if c.onShutdown != nil {
			c.onShutdown(c.ID)
		}
		close(c.done)

		clientErr := c.client.Close()
		upstreamErr := c.upstream.Close()

		c.closeErr = errors.Join(clientErr, upstreamErr)
	})

	return c.closeErr
}

// SetShutdownHandler registers a callback invoked once when the connection
// shuts down. Call it before Run; it panics after.
func (c *Connection) SetShutdownHandler(handler func(uuid.UUID)) {
	c.mustNotHaveStarted("SetShutdownHandler")
	c.onShutdown = handler
}

// Run starts bidirectional frame relay and blocks until the connection closes.
func (c *Connection) Run() error {
	return c.RunAfter(nil)
}

// RunAfter marks the connection as running, runs beforeRelay if non-nil, and
// then starts bidirectional frame relay and blocks until the connection closes.
// Marking the connection running first ensures a Close called once beforeRelay
// publishes the connection lets the relay complete the close handshake instead
// of shutting both legs down immediately. If beforeRelay returns an error, the
// relay does not start and that error is returned.
func (c *Connection) RunAfter(beforeRelay func() error) error {
	c.started.Store(true)
	c.running.Store(true)
	defer c.running.Store(false)

	if beforeRelay != nil {
		if err := beforeRelay(); err != nil {
			return err
		}
	}

	results := make(chan error, 2)

	go func() {
		results <- c.relay(
			c.clientReader,
			c.upstreamLeg,
			DirectionFromClient,
		)
	}()

	go func() {
		results <- c.relay(
			c.upstream,
			c.clientLeg,
			DirectionFromServer,
		)
	}()

	firstErr := <-results
	drained := false
	if errors.Is(firstErr, errForwarding) && !c.closing.Load() && !c.closeRelayed.Load() {
		// The peer this direction wrote to is gone, but what it sent before
		// it left, often its close, may still be unread by the other
		// direction. That direction reads the gone peer, so it ends soon;
		// let it relay the close before both legs are closed. The wait
		// pauses while the close is in process, as RelayedCloseTimeout does.
		select {
		case <-results:
			drained = true
		case <-c.peerSilence():
		}
	}
	closeHandshake := c.closing.Load() || c.closeRelayed.Load()

	shutdownErr := c.shutdown()

	if !drained {
		<-results
	}
	if closeHandshake {
		return nil
	}

	return errors.Join(firstErr, shutdownErr)
}

// SendToClient sends a frame toward the client through the process path.
func (c *Connection) SendToClient(frame Frame) error {
	if c.isClosed() {
		return ErrConnectionClosed
	}

	_, err := c.handleFrame(
		frame,
		DirectionFromServer,
		c.clientLeg,
	)
	if err != nil {
		return fmt.Errorf("sending websocket frame to client: %w", err)
	}

	return nil
}

// InjectOptions controls how an injected message goes out.
type InjectOptions struct {
	// NeverCompress sends a text or binary message uncompressed even when
	// the connection negotiated permessage-deflate.
	NeverCompress bool
}

// Inject sends a message as if it originated from direction.
// Injected messages are marked with metadata["injected"] = true. On a
// connection with permessage-deflate, a text or binary message is compressed
// by the leg's compressor unless options.NeverCompress is set.
func (c *Connection) Inject(direction string, opcode int, payload []byte, options InjectOptions) (domain.WebSocketMessage, error) {
	if c.isClosed() {
		return domain.WebSocketMessage{}, ErrConnectionClosed
	}

	var out *leg
	switch direction {
	case DirectionFromClient:
		out = c.upstreamLeg
	case DirectionFromServer:
		out = c.clientLeg
	default:
		return domain.WebSocketMessage{}, fmt.Errorf("invalid websocket inject direction: %q", direction)
	}

	message, err := NewMessage(c.ID, c.RequestID, direction, Frame{
		Fin:     true,
		Opcode:  opcode,
		Payload: append([]byte(nil), payload...),
	})
	if err != nil {
		return domain.WebSocketMessage{}, fmt.Errorf("creating injected websocket message: %w", err)
	}
	message.Metadata["injected"] = true
	message.Compressed = out.deflater != nil && !options.NeverCompress && (opcode == OpText || opcode == OpBinary)
	if message.Compressed {
		message.compressTo = out.deflater
	}
	message.toward = out
	message.noteDroppedAfterClose()

	if c.process != nil {
		if err := c.runProcess(message); err != nil {
			return domain.WebSocketMessage{}, fmt.Errorf("processing injected websocket message: %w", err)
		}
	}
	if message.Dropped {
		return message.ToDomain(), nil
	}

	if message.Opcode == OpClose {
		// An injected close starts the close handshake as a relayed one
		// does (handleMessage).
		c.setCloseDetails(closeDetailsSeen(message.Payload))
		if !c.closing.Load() {
			c.noteCloseRelayed()
		}
	}
	sent, err := out.forward(message.outgoing()...)
	if err != nil {
		return domain.WebSocketMessage{}, fmt.Errorf("writing injected websocket frame: %w", err)
	}
	message.forwarded(sent)

	return message.ToDomain(), nil
}

// Close sends close frames to both peers and shuts the connection down.
func (c *Connection) Close(code int, reason string) error {
	frame, err := c.beginClose(code, reason)
	if err != nil {
		return err
	}
	return c.sendClose(frame, false)
}

// StartClose claims the close and sends its frames without blocking the caller.
func (c *Connection) StartClose(code int, reason string) error {
	frame, err := c.beginClose(code, reason)
	if err != nil {
		return err
	}
	go func() { _ = c.sendClose(frame, true) }()
	return nil
}

func (c *Connection) beginClose(code int, reason string) (Frame, error) {
	if c.isClosed() {
		return Frame{}, ErrConnectionClosed
	}

	payload, err := EncodeClosePayload(code, reason)
	if err != nil {
		return Frame{}, fmt.Errorf("encoding websocket close payload: %w", err)
	}

	frame := Frame{
		Fin:     true,
		Opcode:  OpClose,
		Payload: payload,
	}

	if !c.closing.CompareAndSwap(false, true) {
		return Frame{}, ErrConnectionClosed
	}
	c.ownCloseDetails(code, reason)
	return frame, nil
}

func (c *Connection) sendClose(frame Frame, ensureTimeout bool) error {
	return c.sendCloseFrames(frame, frame, false, ensureTimeout)
}

// sendCloseFrames sends toClient to the client and toUpstream to the upstream,
// bounding the handshake that follows. The close to the upstream is stored as
// a generated message, and so is the close to the client when storeToClient
// is set.
func (c *Connection) sendCloseFrames(toClient, toUpstream Frame, storeToClient, ensureTimeout bool) error {
	if c.running.Load() || ensureTimeout {
		go func() {
			timer := time.NewTimer(CloseHandshakeTimeout)
			defer timer.Stop()
			select {
			case <-c.done:
			case <-timer.C:
				_ = c.shutdown()
			}
		}()
	}
	var clientErr error
	if storeToClient {
		clientErr = c.sendGeneratedClose(toClient, DirectionFromServer, c.clientLeg)
	} else {
		clientErr = c.clientLeg.writeClose(toClient)
	}
	upstreamErr := c.sendGeneratedClose(toUpstream, DirectionFromClient, c.upstreamLeg)
	if c.running.Load() {
		return errors.Join(clientErr, upstreamErr)
	}
	shutdownErr := c.shutdown()

	return errors.Join(
		clientErr,
		upstreamErr,
		shutdownErr,
	)
}

func (c *Connection) sendGeneratedClose(
	frame Frame,
	direction string,
	out *leg,
) error {
	message, err := NewMessage(c.ID, c.RequestID, direction, frame)
	if err != nil {
		return fmt.Errorf("creating generated websocket close message: %w", err)
	}
	message.Metadata["generated"] = true

	if c.process != nil {
		if err := c.runProcess(message); err != nil {
			return fmt.Errorf("processing generated websocket close message: %w", err)
		}
	}

	return out.writeClose(message.outgoing()...)
}

// SendToUpstream sends a frame toward the upstream server through the process path.
func (c *Connection) SendToUpstream(frame Frame) error {
	if c.isClosed() {
		return ErrConnectionClosed
	}

	_, err := c.handleFrame(
		frame,
		DirectionFromClient,
		c.upstreamLeg,
	)
	if err != nil {
		return fmt.Errorf("sending websocket frame upstream: %w", err)
	}

	return nil
}

// CloseDetails returns the most recent close code and reason observed on the connection.
func (c *Connection) CloseDetails() (code int, reason string) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.closeCode, c.closeReason
}

// setCloseDetails records a close a peer sent, unless the proxy started the
// close itself.
func (c *Connection) setCloseDetails(code int, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closeOwned {
		return
	}
	c.closeCode = code
	c.closeReason = reason
}

// ownCloseDetails records the close the proxy starts. The peers' replies do
// not replace it.
func (c *Connection) ownCloseDetails(code int, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closeOwned = true
	c.closeCode = code
	c.closeReason = reason
}

func (c *Connection) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}
