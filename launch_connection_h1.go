package marasi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// startNormalConnectionLaunch validates and starts a normal HTTP/1.1 launch
// pinned to an already-open default (TCP/TLS) launch connection through the
// full HTTP/1.1 proxy pipeline.
func (proxy *Proxy) startNormalConnectionLaunch(options domain.LaunchOptions) (*launchEntry, error) {
	lc, err := proxy.acquireLaunchConnection(*options.ConnectionID, domain.LaunchConnectionProtocolDefault)
	if err != nil {
		return nil, err
	}

	if err := lc.carriesHTTP1(); err != nil {
		lc.release("")
		return nil, err
	}

	target := lc.meta.Target
	request, err := readRawRequestWithTarget(string(options.Raw), target.TLS, &target)
	if err != nil {
		lc.release("")
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	entry, err := proxy.registerLaunch(options.LaunchpadID, cancel)
	if err != nil {
		cancel()
		lc.release("")
		return nil, err
	}

	extraMetadata := lc.launchHeaderMetadata()
	launched, err := launchedRequestWithMetadata(request, entry.launch, extraMetadata)
	if err != nil {
		proxy.removeLaunch(entry.launch.ID)
		cancel()
		lc.release("")
		return nil, err
	}
	proxy.launchMu.Lock()
	entry.launched = launched
	proxy.launchMu.Unlock()

	headerMetadata := maps.Clone(extraMetadata)
	if marasiws.IsUpgradeRequest(request.view) {
		headerMetadata["websocket.held_by"] = "launchpad"
	}
	pinned := &pinnedLaunchMeta{
		launchID: entry.launch.ID,
		metadata: headerMetadata,
	}

	if proxy.OnLaunchStarted != nil {
		proxy.OnLaunchStarted(entry.launch)
	}
	go proxy.runNormalH1ConnectionLaunch(ctx, entry.launch, request, pinned, lc)
	return entry, nil
}

// runNormalH1ConnectionLaunch runs one normal HTTP/1.1 launch through the full
// h1Engine modifier pipeline over an in-memory pipe pinned to lc's live origin
// connection, keeping lc open when keep-alive allows and closing it on cancel,
// origin close, or route swap. A WebSocket upgrade takes lc's socket, so the
// launch completes and lc closes at the handshake while the relay goes on.
func (proxy *Proxy) runNormalH1ConnectionLaunch(ctx context.Context, launch domain.Launch, request *rawRequest, pinned *pinnedLaunchMeta, lc *launchConnection) {
	released := false
	releaseConn := func(reason domain.LaunchConnectionCloseReason) {
		if released {
			return
		}
		released = true
		lc.release(reason)
	}
	defer func() {
		if !released {
			lc.release("")
		}
	}()

	clientPipe, serverPipe := net.Pipe()
	// An upgraded pair outlives its launch, whose end cancels ctx, so c is
	// cancelled only by the AfterFunc below.
	c := newPinnedH1Conn(context.WithoutCancel(ctx), proxy.engine, serverPipe, lc, pinned)

	stop := context.AfterFunc(ctx, func() {
		c.cancel()
		_ = clientPipe.Close()
	})
	defer stop()

	type serverOutcome struct {
		originClosed bool
		detached     bool
	}
	serverDone := make(chan serverOutcome, 1)
	proxy.engine.handlers.Add(1)
	go func() {
		defer proxy.engine.handlers.Done()
		originClosed, detached := c.serveSinglePinnedPair()
		serverDone <- serverOutcome{originClosed: originClosed, detached: detached}
	}()

	res, err := sendPinnedH1Request(clientPipe, request)
	if err != nil || res == nil || res.upgrade == nil {
		_ = clientPipe.Close()
	}

	// serverDone arrives only when an upgrade's relay ends, so a WebSocket
	// launch ends here instead. A launch upgraded to another protocol stays
	// pending until its relay ends: that relay holds the project's admission,
	// and ending the launch is what lets a project switch close it.
	if err == nil && res.upgrade != nil && pinned.webSocket && proxy.settleLaunchCompleted(launch.ID) {
		stop()
		released = true
		lc.detachAndClose(domain.LaunchConnectionReasonOriginClosed)
		proxy.holdLaunchpadWebSocket(res.upgrade)
		proxy.endLaunch(launch.ID, domain.LaunchCompleted, "")
		return
	}

	outcome := <-serverDone

	switch {
	case ctx.Err() != nil:
		releaseConn(proxy.launchCancelConnReason(launch.ID))
	case outcome.detached:
		// An upgrade to another protocol took lc.conn, and its relay has
		// ended.
		released = true
		lc.detachAndClose(domain.LaunchConnectionReasonOriginClosed)
	case outcome.originClosed:
		releaseConn(domain.LaunchConnectionReasonOriginClosed)
	default:
		releaseConn("")
	}

	if err != nil {
		log.Printf("launch %s : %v", launch.ID, err)
		proxy.endLaunch(launch.ID, domain.LaunchFailed, domain.LaunchReasonNetworkError)
		return
	}
	if res.upgrade != nil {
		proxy.holdLaunchpadWebSocket(res.upgrade)
	}
	proxy.endLaunch(launch.ID, domain.LaunchCompleted, "")
}

// newPinnedH1Conn builds an h1Conn that serves a single normal HTTP/1.1 pair
// pinned to lc's underlying origin connection.
func newPinnedH1Conn(parentCtx context.Context, engine *h1Engine, pipe net.Conn, lc *launchConnection, pinned *pinnedLaunchMeta) *h1Conn {
	ctx, cancel := context.WithCancel(parentCtx)
	return &h1Conn{
		engine:       engine,
		conn:         pipe,
		br:           bufio.NewReader(pipe),
		bw:           bufio.NewWriter(pipe),
		ctx:          ctx,
		cancel:       cancel,
		tunnel:       lc.meta.Target.HostPort(),
		pinnedOrigin: true,
		pinnedScheme: lc.meta.Target.Scheme(),
		pinnedTarget: lc.meta.Target.HostPort(),
		pinnedLaunch: pinned,
		origin: &originConn{
			addr:   lc.dialAddr,
			scheme: lc.meta.Target.Scheme(),
			route:  lc.route,
			conn:   lc.conn,
			br:     lc.br,
			bw:     lc.bw,
		},
	}
}

// serveSinglePinnedPair reads one HTTP/1.1 request from the pinned pipe, runs
// carryPair, and closes the pipe unless hijacked. It never closes the borrowed
// launch connection socket directly; instead it reports whether the origin
// connection ended or was detached for an upgrade.
func (c *h1Conn) serveSinglePinnedPair() (originClosed, detached bool) {
	defer func() {
		c.cancel()
		if !c.hijacked {
			_ = c.conn.Close()
		}
	}()
	head, err := h1.ReadRequestHead(c.br)
	if err != nil {
		return false, false
	}
	c.carryPair(head)
	return c.pinnedOriginClosed, c.origin == nil && !c.pinnedOriginClosed
}

// sendPinnedH1Request writes request to the client end of a pinned pipe and
// reads the single HTTP/1.1 response back. Writing runs in a goroutine so an
// early response (such as 100 Continue or 400 refusal) never deadlocks on the
// unbuffered pipe.
func sendPinnedH1Request(pipe net.Conn, r *rawRequest) (*rawResponse, error) {
	var out bytes.Buffer
	out.Write(r.head.Lead)
	out.Write(r.head.Line)
	for _, field := range r.head.Header.Fields {
		out.Write(field.Raw)
	}
	out.Write(r.head.Header.End)
	out.Write(r.body)

	writeDone := make(chan error, 1)
	go func() {
		_, err := pipe.Write(out.Bytes())
		writeDone <- err
	}()

	br := bufio.NewReader(pipe)
	for {
		head, err := h1.ReadResponseHead(br)
		if err != nil {
			_ = pipe.Close()
			<-writeDone
			return nil, fmt.Errorf("reading the response: %w", err)
		}
		if head.Interim() {
			continue
		}
		if head.StatusCode == http.StatusSwitchingProtocols {
			<-writeDone
			return &rawResponse{statusCode: head.StatusCode, upgrade: &upgradeStream{Reader: br, Closer: pipe}}, nil
		}
		framing, err := h1.ResponseFraming(head, r.head.Method)
		var framingErr *h1.FramingError
		if err != nil && !(errors.As(err, &framingErr) && framingErr.Cause == h1.CauseLengthAndTransferEncoding) {
			_ = pipe.Close()
			<-writeDone
			return nil, fmt.Errorf("reading the response: %w", err)
		}
		if _, err := h1.ReadBody(br, framing); err != nil {
			_ = pipe.Close()
			<-writeDone
			return nil, fmt.Errorf("reading the response body: %w", err)
		}
		_ = pipe.Close()
		<-writeDone
		return &rawResponse{statusCode: head.StatusCode}, nil
	}
}
