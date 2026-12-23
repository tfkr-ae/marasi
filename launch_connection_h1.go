package marasi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
	"github.com/tfkr-ae/marasi/rawhttp"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// errLaunchConnectionRedirected is returned when a Lua hook, Go modifier,
// Checkpoint edit, or absolute-form request tries to redirect a normal launch
// away from its pinned launch connection.
var errLaunchConnectionRedirected = errors.New("launch connection refused redirect away from pinned origin")

// startNormalConnectionLaunch validates and starts a normal launch pinned to
// an already-open launch connection. Default (TCP/TLS) connections carry
// HTTP/1.1 requests through the full HTTP/1.1 proxy pipeline and refuse HTTP/2
// text with domain.ErrLaunchConnectionProtocolMismatch.
func (proxy *Proxy) startNormalConnectionLaunch(options domain.LaunchOptions) (*launchEntry, error) {
	if rawhttp.IsHTTP2Text(string(options.Raw)) {
		lc, err := proxy.acquireLaunchConnection(*options.ConnectionID, domain.LaunchConnectionProtocolH2)
		if err != nil {
			return nil, err
		}
		lc.release("")
		return nil, domain.ErrLaunchConnectionProtocolMismatch
	}

	lc, err := proxy.acquireLaunchConnection(*options.ConnectionID, domain.LaunchConnectionProtocolDefault)
	if err != nil {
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
	encoded, err := json.Marshal(headerMetadata)
	if err != nil {
		proxy.removeLaunch(entry.launch.ID)
		cancel()
		lc.release("")
		return nil, fmt.Errorf("encoding launch metadata: %w", err)
	}

	credentials := "Basic " + base64.StdEncoding.EncodeToString([]byte("marasi:"+proxy.clientWorkToken))
	internal := [][2]string{
		{"Proxy-Authorization", credentials},
		{"x-marasi-metadata", string(encoded)},
		{launchIDHeader, entry.launch.ID.String()},
	}

	if proxy.OnLaunchStarted != nil {
		proxy.OnLaunchStarted(entry.launch)
	}
	go proxy.runNormalH1ConnectionLaunch(ctx, entry.launch, request, internal, lc)
	return entry, nil
}

// launchHeaderMetadata returns the connection, target, waypoint, and origin
// TLS metadata that every pair sent on lc records.
func (lc *launchConnection) launchHeaderMetadata() map[string]any {
	meta := map[string]any{
		"connection_id": lc.meta.ID.String(),
		"target":        lc.meta.Target.Metadata(),
	}
	if lc.waypointOverride != "" {
		meta["original_host"] = lc.waypointOriginal
		meta["override_host"] = lc.waypointOverride
	}
	if lc.conn != nil {
		if certErr := lc.conn.certificateError(); certErr != nil {
			meta[originCertificateErrorMetadataKey] = certErr.Error()
		}
		if version := lc.conn.outdatedTLS(); version != "" {
			meta[originOutdatedTLSMetadataKey] = version
		}
	}
	return meta
}

func launchedRequestWithMetadata(request *rawRequest, launch domain.Launch, extra map[string]any) (*domain.ProxyRequest, error) {
	metadata := make(map[string]any, len(extra)+3)
	setLaunchMetadata(metadata, launch)
	if request.target != nil {
		metadata["target"] = request.target.Metadata()
	}
	maps.Copy(metadata, extra)
	launched, err := NewProxyRequest(&Pair{
		Request:     request.view,
		requestWire: request.wire(),
		ID:          launch.ID,
		Metadata:    metadata,
		Timing:      PairTiming{Requested: time.Now()},
	})
	if err != nil {
		return nil, fmt.Errorf("recording launched request: %w", err)
	}
	return launched, nil
}

// runNormalH1ConnectionLaunch runs one normal HTTP/1.1 launch through the full
// h1Engine modifier pipeline over an in-memory pipe pinned to lc's live origin
// connection, keeping lc open when keep-alive allows and closing it on cancel,
// origin close, or route swap.
func (proxy *Proxy) runNormalH1ConnectionLaunch(ctx context.Context, launch domain.Launch, request *rawRequest, internal [][2]string, lc *launchConnection) {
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

	cancelConnReason := func() domain.LaunchConnectionCloseReason {
		if proxy.isLaunchInterrupted(launch.ID) {
			return domain.LaunchConnectionReasonInterrupted
		}
		return domain.LaunchConnectionReasonCancelled
	}

	clientPipe, serverPipe := net.Pipe()
	c := newPinnedH1Conn(ctx, proxy.engine, serverPipe, lc)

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

	res, err := sendPinnedH1Request(clientPipe, request, internal)
	if err != nil || res == nil || res.upgrade == nil {
		_ = clientPipe.Close()
	}

	outcome := <-serverDone

	switch {
	case ctx.Err() != nil:
		releaseConn(cancelConnReason())
	case outcome.detached:
		// A 101 Switching Protocols upgrade transferred ownership of lc.conn
		// to the upgrade handler; retire the launch connection record without
		// closing the live upgraded socket.
		lc.mu.Lock()
		lc.conn = nil
		lc.busy = false
		lc.mu.Unlock()
		released = true
		lc.close(domain.LaunchConnectionReasonOriginClosed, false)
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
func newPinnedH1Conn(parentCtx context.Context, engine *h1Engine, pipe net.Conn, lc *launchConnection) *h1Conn {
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

// sendPinnedH1Request writes request and internal headers to the client end of
// a pinned pipe and reads the single HTTP/1.1 response back. Writing runs in a
// goroutine so an early response (such as 100 Continue or 400 refusal) never
// deadlocks on the unbuffered pipe.
func sendPinnedH1Request(pipe net.Conn, r *rawRequest, internal [][2]string) (*rawResponse, error) {
	var out bytes.Buffer
	out.Write(r.head.Lead)
	out.Write(r.head.Line)
	for _, field := range r.head.Header.Fields {
		out.Write(field.Raw)
	}
	eol := lineEnd(&r.head.Header)
	for _, field := range internal {
		out.WriteString(field[0] + ": " + field[1] + eol)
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
