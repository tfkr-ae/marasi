package marasi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
)

// Raw launches dial the origin directly through proxy.dialOrigin without
// transiting the proxy listener or running HTTP hooks, Checkpoint, Marasi
// pages, or WebSocket hijacking
// (docs/adr/2026-12-24-raw-launches-dial-the-origin-directly-and-skip-http-hooks.md).

// rawLaunchIdleSettle is how long a raw launch waits after the last byte of a
// non-HTTP reply arrives before treating the reply as complete.
const rawLaunchIdleSettle = 2 * time.Second

// rawLaunchReadChunkSize is the read buffer size used when draining non-HTTP
// bytes from a raw launch connection.
const rawLaunchReadChunkSize = 32 * 1024

// rawResponseTimedOutMetadataKey is set to true on a raw launch's pair
// metadata when a positive read_timeout elapsed with zero response bytes.
const rawResponseTimedOutMetadataKey = "raw_response_timed_out"

// rawExchangeResult describes the outcome of writing a raw launch payload and
// reading its response on a connection. Launch connections reuse this helper,
// relying on keepAlive and trailing bytes remaining unread in the connection's
// bufio.Reader.
type rawExchangeResult struct {
	hasResponse bool
	skippedRead bool
	timedOut    bool
	keepAlive   bool
	cutShort    bool
	httpHead    *h1.ResponseHead
	httpBody    *h1.Body
	rawBytes    []byte
}

// startRawLaunch validates raw launch options, acquires any specified launch
// connection, registers the launch in the registry, and runs the direct origin
// exchange in a background goroutine.
func (proxy *Proxy) startRawLaunch(options domain.LaunchOptions) (*launchEntry, error) {
	var readTimeout *time.Duration
	if options.ReadTimeout != nil {
		if *options.ReadTimeout < 0 {
			return nil, errors.New("read_timeout must be non-negative")
		}
		d := *options.ReadTimeout
		readTimeout = &d
	}

	var (
		target        domain.LaunchTarget
		lc            *launchConnection
		fallbackExtra map[string]any
		err           error
	)
	if options.ConnectionID != nil {
		lc, err = proxy.acquireLaunchConnection(*options.ConnectionID, domain.LaunchConnectionProtocolDefault)
		if err != nil {
			return nil, err
		}
		target = lc.meta.Target
		fallbackExtra = map[string]any{
			"connection_id": lc.meta.ID.String(),
		}
		if lc.waypointOverride != "" {
			fallbackExtra["original_host"] = lc.waypointOriginal
			fallbackExtra["override_host"] = lc.waypointOverride
		}
	} else {
		if options.Target == nil {
			return nil, fmt.Errorf("%w: target or connection_id is required for raw launch", domain.ErrInvalidLaunchTarget)
		}
		target, err = options.Target.Normalize()
		if err != nil {
			return nil, err
		}
	}

	if options.ExtensionID != uuid.Nil {
		if fallbackExtra == nil {
			fallbackExtra = make(map[string]any)
		}
		fallbackExtra["marasi_rig_id"] = options.ExtensionID.String()
	}

	payload := bytes.Clone(options.Raw)
	ctx, cancel := context.WithCancel(context.Background())
	entry, err := proxy.registerLaunch(options.LaunchpadID, cancel)
	if err != nil {
		cancel()
		if lc != nil {
			lc.release("")
		}
		return nil, err
	}

	fallbackReq := buildRawProxyRequest(entry.launch, target, payload, time.Now(), fallbackExtra)
	proxy.launchMu.Lock()
	entry.launched = fallbackReq
	proxy.launchMu.Unlock()

	if proxy.OnLaunchStarted != nil {
		proxy.OnLaunchStarted(entry.launch)
	}
	go proxy.runRawLaunch(ctx, entry.launch, target, payload, readTimeout, lc, options.ExtensionID, options.ExtensionChain)
	return entry, nil
}

// runRawLaunch executes a raw launch directly through proxy.dialOrigin (when lc
// is nil) or over an already-open launch connection (when lc is non-nil),
// without transiting the proxy listener or running HTTP hooks, Checkpoint,
// Marasi pages, or WebSocket hijacking.
func (proxy *Proxy) runRawLaunch(ctx context.Context, launch domain.Launch, target domain.LaunchTarget, payload []byte, readTimeout *time.Duration, lc *launchConnection, extensionID uuid.UUID, extensionChain []uuid.UUID) {
	released := false
	releaseConn := func(reason domain.LaunchConnectionCloseReason) {
		if lc == nil || released {
			return
		}
		released = true
		lc.release(reason)
	}
	defer func() {
		if lc != nil && !released {
			lc.release("")
		}
	}()

	if _, claim := proxy.claimLaunch(launch.ID); claim != launchClaimed {
		releaseConn("")
		proxy.endLaunch(launch.ID, domain.LaunchFailed, domain.LaunchReasonNetworkError)
		return
	}

	metadata := make(map[string]any)
	setLaunchMetadata(metadata, launch)
	metadata["raw"] = true
	metadata["target"] = target.Metadata()
	if extensionID != uuid.Nil {
		metadata["marasi_rig_id"] = extensionID.String()
	}

	method, reqPath, host := inspectRawRequestPayload(payload, target)

	var dialAddr string
	if lc == nil {
		dialAddr = target.HostPort()
		if override, ok := proxy.waypointOverride(dialAddr); ok {
			metadata["original_host"] = dialAddr
			metadata["override_host"] = override
			dialAddr = override
		}
	}

	reqURL := &url.URL{Scheme: target.Scheme(), Host: host, Path: reqPath}
	routeRecord := &core.RouteRecord{}
	req := (&http.Request{Method: method, URL: reqURL, Host: host}).WithContext(ctx)
	req = core.ContextWithRequestID(req, launch.ID)
	req = core.ContextWithRouteRecord(req, routeRecord)

	pair := &Pair{
		ID:             launch.ID,
		LaunchpadID:    launch.LaunchpadID,
		ExtensionID:    extensionID,
		ExtensionChain: slices.Clone(extensionChain),
		Request:        req,
		Metadata:       metadata,
		Route:          routeRecord,
		Timing:         PairTiming{Requested: time.Now()},
		originProtocol: domain.ProtocolHTTP1,
		ctx:            req.Context(),
	}

	looped := false
	if lc != nil {
		lc.recordMetadata(pair)
	} else {
		looped = proxy.targetsListenerHostPort(target.Host, strconv.Itoa(target.Port))
		if !looped {
			if dialHost, dialPort, err := net.SplitHostPort(dialAddr); err == nil {
				looped = proxy.targetsListenerHostPort(dialHost, dialPort)
			}
		}
		if looped {
			pair.Metadata[proxyErrorMetadataKey] = errLoop.Error()
		}
	}

	// Admit project work for request capture, releasing before network I/O.
	release, generation, err := proxy.admitWork(ctx, true)
	if err != nil {
		if ctx.Err() != nil {
			releaseConn(proxy.launchCancelConnReason(launch.ID))
		} else {
			releaseConn("")
		}
		proxy.endLaunch(launch.ID, domain.LaunchFailed, domain.LaunchReasonNetworkError)
		return
	}

	proxyReq := &domain.ProxyRequest{
		ID:             launch.ID,
		Scheme:         target.Scheme(),
		Method:         method,
		Host:           host,
		Path:           reqPath,
		Raw:            domain.RawField(bytes.Clone(payload)),
		Metadata:       maps.Clone(pair.Metadata),
		RequestedAt:    pair.Timing.Requested,
		Source:         domain.SourceLaunchpad,
		ClientProtocol: domain.ProtocolHTTP1,
		OriginProtocol: domain.ProtocolHTTP1,
		SitemapNode:    domain.SitemapLeaf(target.Scheme(), host, reqPath),
	}
	if proxy.TrafficRepo != nil {
		proxyReq.Number = proxy.TrafficRepo.NextPairNumber()
	}
	if proxy.DBWriteChannel != nil {
		proxy.queueDBWrite(proxyReq)
	}
	pair.requestCaptured = true
	if proxy.OnRequest != nil {
		proxy.OnRequest(*proxyReq)
	}

	if looped {
		proxy.writeRawProxyErrorResponse(pair, http.StatusBadGateway, errLoop)
		proxy.logProxyError(pair, errLoop)
		release()
		proxy.recordLaunchFailure(launch.ID, domain.LaunchReasonUpstreamError)
		proxy.endLaunch(launch.ID, domain.LaunchFailed, domain.LaunchReasonUpstreamError)
		return
	}
	release()

	var (
		conn net.Conn
		br   *bufio.Reader
		bw   *bufio.Writer
	)
	if lc != nil {
		conn = lc.conn
		br = lc.br
		bw = lc.bw
	} else {
		dialCtx := withLaunchTargetDial(pair.Context(), target, dialAddr != target.HostPort())
		if pair.isExtensionOriginated() {
			dialCtx = core.WithExtensionOrigin(dialCtx)
		}
		routed, err := proxy.dialOrigin(dialCtx, target.Scheme(), dialAddr)
		if err != nil {
			if ctx.Err() != nil {
				proxy.endLaunch(launch.ID, domain.LaunchFailed, domain.LaunchReasonNetworkError)
				return
			}
			proxy.failRawLaunch(ctx, generation, pair, err)
			return
		}
		defer routed.Close()
		recordOriginConn(pair, routed)
		if negotiated := negotiatedALPN(target, routed); negotiated != nil {
			pair.Metadata[negotiatedALPNMetadataKey] = *negotiated
		}
		conn = routed
		br = bufio.NewReader(routed)
		bw = bufio.NewWriter(routed)
	}

	originExtra := extractOriginMetadata(pair.Metadata)

	var stop func() bool
	if lc != nil {
		stop = context.AfterFunc(ctx, func() {
			lc.close(proxy.launchCancelConnReason(launch.ID), false)
		})
	} else {
		stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	}

	result, err := exchangeRawLaunch(ctx, conn, br, bw, payload, method, readTimeout, rawLaunchIdleSettle)
	// Stop the cancel hook before endLaunch, because finishLaunch cancels ctx.
	stop()

	if err != nil {
		if ctx.Err() != nil {
			releaseConn(proxy.launchCancelConnReason(launch.ID))
			proxy.setLaunchExtraMetadata(launch.ID, originExtra)
			proxy.endLaunch(launch.ID, domain.LaunchFailed, domain.LaunchReasonNetworkError)
			return
		}
		releaseConn(domain.LaunchConnectionReasonOriginClosed)
		proxy.failRawLaunch(ctx, generation, pair, err)
		return
	}

	if result.timedOut {
		releaseConn("")
		pair.Metadata[rawResponseTimedOutMetadataKey] = true
		if originExtra == nil {
			originExtra = make(map[string]any, 1)
		}
		originExtra[rawResponseTimedOutMetadataKey] = true
		proxy.setLaunchExtraMetadata(launch.ID, originExtra)
		proxy.endLaunch(launch.ID, domain.LaunchCompleted, "")
		return
	}

	if result.skippedRead || !result.hasResponse {
		if !result.keepAlive {
			releaseConn(domain.LaunchConnectionReasonOriginClosed)
		} else {
			releaseConn("")
		}
		proxy.setLaunchExtraMetadata(launch.ID, originExtra)
		proxy.endLaunch(launch.ID, domain.LaunchCompleted, "")
		return
	}

	if !result.keepAlive {
		releaseConn(domain.LaunchConnectionReasonOriginClosed)
	} else {
		releaseConn("")
	}
	proxy.captureRawLaunchResponse(ctx, generation, pair, result)
	proxy.endLaunch(launch.ID, domain.LaunchCompleted, "")
}

// failRawLaunch logs the cause, captures a 502 proxy error response if the
// project generation is still open, and fails the launch with upstream_error.
func (proxy *Proxy) failRawLaunch(ctx context.Context, generation uint64, pair *Pair, cause error) {
	var routeErr *UpstreamProxyError
	if errors.As(cause, &routeErr) {
		proxy.logUpstreamProxyFailure(pair.Request, routeErr)
	} else {
		proxy.logProxyError(pair, cause)
	}
	pair.Metadata[proxyErrorMetadataKey] = cause.Error()

	release, respGen, err := proxy.admitWork(ctx, true)
	if err == nil {
		if respGen == generation {
			proxy.writeRawProxyErrorResponse(pair, http.StatusBadGateway, cause)
		}
		release()
	}

	proxy.recordLaunchFailure(pair.ID, domain.LaunchReasonUpstreamError)
	proxy.endLaunch(pair.ID, domain.LaunchFailed, domain.LaunchReasonUpstreamError)
}

// writeRawProxyErrorResponse builds and captures a proxy error response for a
// raw launch pair. Caller must hold project admission.
func (proxy *Proxy) writeRawProxyErrorResponse(pair *Pair, status int, cause error) {
	pair.proxyError = cause.Error()
	pair.Metadata[proxyErrorMetadataKey] = cause.Error()
	res := plainTextResponse(pair.Request, status, cause.Error())
	res.Close = true
	pair.Response = res
	pair.responseWire = nil
	pair.Timing.Responded = time.Now()
	pair.control = controlRespond

	proxyRes, err := NewProxyResponse(pair)
	if err != nil {
		log.Printf("building raw launch proxy error response %s: %v", pair.ID, err)
		return
	}
	if proxy.DBWriteChannel != nil {
		proxy.queueDBWrite(proxyRes)
	}
	pair.responseCaptured = true
	if proxy.OnResponse != nil {
		proxy.OnResponse(*proxyRes)
	}
}

// captureRawLaunchResponse admits project work, builds the stored ProxyResponse
// (decoding known HTTP Content-Encoding for storage when HTTP/1.x), queues it
// on DBWriteChannel, and fires OnResponse.
func (proxy *Proxy) captureRawLaunchResponse(ctx context.Context, generation uint64, pair *Pair, result rawExchangeResult) {
	release, respGen, err := proxy.admitWork(ctx, true)
	if err != nil {
		return
	}
	defer release()
	if respGen != generation {
		return
	}

	proxyRes, err := proxy.buildRawProxyResponse(pair, result)
	if err != nil {
		log.Printf("building raw launch response %s: %v", pair.ID, err)
		return
	}
	if proxy.DBWriteChannel != nil {
		proxy.queueDBWrite(proxyRes)
	}
	pair.responseCaptured = true
	if proxy.OnResponse != nil {
		proxy.OnResponse(*proxyRes)
	}
}

// buildRawProxyResponse converts a rawExchangeResult into a domain.ProxyResponse.
// Valid HTTP/1.x responses decode known Content-Encoding for storage and store
// Status, StatusCode, ContentType, Length, and Raw identically to normal launches.
// Non-HTTP responses store Raw verbatim with empty Status, StatusCode 0, and
// Length equal to len(rawBytes).
func (proxy *Proxy) buildRawProxyResponse(pair *Pair, result rawExchangeResult) (*domain.ProxyResponse, error) {
	pair.Timing.Responded = time.Now()
	if result.httpHead != nil {
		res := result.httpHead.Response()
		res.Request = pair.Request
		payload := result.httpBody.Payload()
		res.Body = io.NopCloser(bytes.NewReader(payload))
		pair.Response = res
		pair.responseWire = &wireResponse{head: result.httpHead, body: result.httpBody}
		if result.cutShort {
			pair.ResponseBodyEnding = BodyCutShort
			pair.Metadata["response_body_ending"] = BodyCutShort.String()
		}
		if err := CompressedResponseModifier(proxy, pair); err != nil {
			return nil, fmt.Errorf("decoding raw launch response: %w", err)
		}
		return NewProxyResponse(pair)
	}

	var route *domain.RouteSnapshot
	if pair.Route != nil {
		route = pair.Route.Snapshot()
	}
	return &domain.ProxyResponse{
		ID:             pair.ID,
		Status:         "",
		StatusCode:     0,
		ContentType:    "",
		Length:         strconv.Itoa(len(result.rawBytes)),
		Raw:            domain.RawField(result.rawBytes),
		Metadata:       maps.Clone(pair.Metadata),
		RespondedAt:    pair.Timing.Responded,
		Route:          route,
		OriginProtocol: pair.originProtocol,
	}, nil
}

// buildRawProxyRequest constructs a domain.ProxyRequest for fallback storage if
// a raw launch ends before runRawLaunch writes its pair.
func buildRawProxyRequest(launch domain.Launch, target domain.LaunchTarget, payload []byte, requestedAt time.Time, extra map[string]any) *domain.ProxyRequest {
	metadata := make(map[string]any)
	setLaunchMetadata(metadata, launch)
	metadata["raw"] = true
	metadata["target"] = target.Metadata()
	for k, v := range extra {
		metadata[k] = v
	}
	method, reqPath, host := inspectRawRequestPayload(payload, target)
	return &domain.ProxyRequest{
		ID:             launch.ID,
		Scheme:         target.Scheme(),
		Method:         method,
		Host:           host,
		Path:           reqPath,
		Raw:            domain.RawField(bytes.Clone(payload)),
		Metadata:       metadata,
		RequestedAt:    requestedAt,
		Source:         domain.SourceLaunchpad,
		ClientProtocol: domain.ProtocolHTTP1,
		OriginProtocol: domain.ProtocolHTTP1,
		SitemapNode:    domain.SitemapLeaf(target.Scheme(), host, reqPath),
	}
}

func extractOriginMetadata(metadata map[string]any) map[string]any {
	var extra map[string]any
	for _, key := range []string{originCertificateErrorMetadataKey, originOutdatedTLSMetadataKey, negotiatedALPNMetadataKey} {
		if v, ok := metadata[key]; ok {
			if extra == nil {
				extra = make(map[string]any, 3)
			}
			extra[key] = v
		}
	}
	return extra
}

// exchangeRawLaunch writes payload (when non-empty) to bw and reads one HTTP/1.x
// response or a non-HTTP raw reply from br, preserving any bytes read during an
// HTTP head-parse attempt if it falls back to non-HTTP and leaving any trailing
// pipelined bytes unread in br.
func exchangeRawLaunch(
	ctx context.Context,
	conn net.Conn,
	br *bufio.Reader,
	bw *bufio.Writer,
	payload []byte,
	bestEffortMethod string,
	readTimeout *time.Duration,
	idleSettle time.Duration,
) (rawExchangeResult, error) {
	if len(payload) > 0 {
		if _, err := bw.Write(payload); err != nil {
			return rawExchangeResult{}, fmt.Errorf("writing raw launch payload: %w", err)
		}
		if err := bw.Flush(); err != nil {
			return rawExchangeResult{}, fmt.Errorf("flushing raw launch payload: %w", err)
		}
	}
	if readTimeout != nil && *readTimeout == 0 {
		return rawExchangeResult{skippedRead: true, keepAlive: true}, nil
	}

	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	var overallDeadline time.Time
	if readTimeout != nil && *readTimeout > 0 {
		overallDeadline = time.Now().Add(*readTimeout)
	}

	if err := conn.SetReadDeadline(overallDeadline); err != nil && ctx.Err() == nil {
		return rawExchangeResult{}, fmt.Errorf("setting initial read deadline: %w", err)
	}
	if _, err := br.Peek(1); err != nil {
		if ctx.Err() != nil {
			return rawExchangeResult{}, ctx.Err()
		}
		if readTimeout != nil && isNetTimeout(err) {
			return rawExchangeResult{timedOut: true, keepAlive: true}, nil
		}
		if errors.Is(err, io.EOF) {
			return rawExchangeResult{hasResponse: false, keepAlive: false}, nil
		}
		return rawExchangeResult{}, fmt.Errorf("reading raw launch response: %w", err)
	}

	// At least 1 byte has arrived. Check whether the reply starts with "HTTP/1."
	// without losing any bytes consumed during detection or head parsing.
	var recorded []byte
	for {
		matched, prefix, prefixErr := readHTTP1Prefix(ctx, conn, br, overallDeadline, idleSettle)
		recorded = append(recorded, prefix...)
		if prefixErr != nil {
			return classifyRawReadErr(ctx, prefixErr, recorded, "reading raw launch response")
		}
		if !matched {
			return readNonHTTP(ctx, conn, br, recorded, overallDeadline, idleSettle)
		}

		section, complete, secErr := readRawHeadSection(ctx, conn, br, prefix, overallDeadline, idleSettle)
		// section starts with prefix, which was already appended to recorded.
		if len(section) > len(prefix) {
			recorded = append(recorded, section[len(prefix):]...)
		}
		if secErr != nil {
			if ctx.Err() == nil && errors.Is(secErr, h1.ErrHeadTooLarge) {
				return readNonHTTP(ctx, conn, br, recorded, overallDeadline, idleSettle)
			}
			return classifyRawReadErr(ctx, secErr, recorded, "reading raw launch response head")
		}
		if !complete {
			return readNonHTTP(ctx, conn, br, recorded, overallDeadline, idleSettle)
		}

		head, err := h1.ReadResponseHead(bufio.NewReader(bytes.NewReader(section)))
		if err != nil {
			return readNonHTTP(ctx, conn, br, recorded, overallDeadline, idleSettle)
		}
		if head.Interim() {
			// Wait for the next response head (1xx interim responses have no body).
			if err := conn.SetReadDeadline(overallDeadline); err != nil && ctx.Err() == nil {
				return rawExchangeResult{}, fmt.Errorf("setting interim read deadline: %w", err)
			}
			if _, err := br.Peek(1); err != nil {
				return classifyRawReadErr(ctx, err, recorded, "reading raw launch response")
			}
			continue
		}

		framing, err := h1.ResponseFraming(head, bestEffortMethod)
		var framingErr *h1.FramingError
		if err != nil && !(errors.As(err, &framingErr) && framingErr.Cause == h1.CauseLengthAndTransferEncoding) {
			return readNonHTTP(ctx, conn, br, recorded, overallDeadline, idleSettle)
		}

		// Valid HTTP/1.x head: clear the short non-HTTP idle settle deadline so
		// slow valid HTTP bodies are bounded only by readTimeout (if set).
		if err := conn.SetReadDeadline(overallDeadline); err != nil && ctx.Err() == nil {
			return rawExchangeResult{}, fmt.Errorf("setting body read deadline: %w", err)
		}
		body, bodyErr := h1.ReadBody(br, framing)
		keep := framing.Kind != h1.UntilClose && keepAlive(head.Proto, &head.Header)
		if bodyErr != nil {
			if ctx.Err() != nil {
				return rawExchangeResult{}, ctx.Err()
			}
			if errors.Is(bodyErr, h1.ErrBodyCutShort) {
				return rawExchangeResult{
					hasResponse: true,
					httpHead:    head,
					httpBody:    body,
					keepAlive:   false,
					cutShort:    true,
				}, nil
			}
			if isNetTimeout(bodyErr) {
				return rawExchangeResult{
					hasResponse: true,
					httpHead:    head,
					httpBody:    body,
					keepAlive:   true,
				}, nil
			}
			if errors.As(bodyErr, &framingErr) || errors.Is(bodyErr, h1.ErrMalformedHead) || errors.Is(bodyErr, h1.ErrHeadTooLarge) {
				// Malformed chunked response body: preserve head + every byte
				// consumed during body parsing and drain remaining raw bytes verbatim.
				var partial bytes.Buffer
				if body != nil {
					_, _ = body.WriteTo(&partial)
				}
				recorded = append(recorded, partial.Bytes()...)
				return readNonHTTP(ctx, conn, br, recorded, overallDeadline, idleSettle)
			}
			if body != nil && len(body.Payload()) > 0 {
				return rawExchangeResult{
					hasResponse: true,
					httpHead:    head,
					httpBody:    body,
					keepAlive:   false,
					cutShort:    true,
				}, nil
			}
			return rawExchangeResult{}, fmt.Errorf("reading raw launch response body: %w", bodyErr)
		}
		return rawExchangeResult{
			hasResponse: true,
			httpHead:    head,
			httpBody:    body,
			keepAlive:   keep,
		}, nil
	}
}

var http1ResponsePrefix = []byte("HTTP/1.")

// readHTTP1Prefix reads up to len("HTTP/1.") bytes from br to determine whether
// an incoming response starts with an HTTP/1.x status line. Every byte consumed
// from br is returned in out even on mismatch or error.
func readHTTP1Prefix(ctx context.Context, conn net.Conn, br *bufio.Reader, overallDeadline time.Time, idleSettle time.Duration) (matched bool, out []byte, err error) {
	out = make([]byte, 0, len(http1ResponsePrefix))
	for len(out) < len(http1ResponsePrefix) {
		if br.Buffered() == 0 {
			if err := conn.SetReadDeadline(nextRawDeadline(overallDeadline, idleSettle)); err != nil && ctx.Err() == nil {
				return false, out, err
			}
		}
		b, readErr := br.ReadByte()
		if readErr != nil {
			return false, out, readErr
		}
		out = append(out, b)
		if b != http1ResponsePrefix[len(out)-1] {
			return false, out, nil
		}
	}
	return true, out, nil
}

// readRawHeadSection reads lines from br starting after prefix until the blank
// line that terminates an HTTP/1.x header section, without reading past that
// blank line. All consumed bytes (including prefix) are returned in out.
func readRawHeadSection(ctx context.Context, conn net.Conn, br *bufio.Reader, prefix []byte, overallDeadline time.Time, idleSettle time.Duration) (out []byte, complete bool, err error) {
	out = make([]byte, len(prefix), max(len(prefix), 256))
	copy(out, prefix)

	// Read the rest of the status line.
	var lineEnd int
	out, lineEnd, err = appendRawLine(ctx, conn, br, out, overallDeadline, idleSettle)
	if err != nil {
		return out, false, err
	}
	// Quick sanity check on status line before reading more lines so non-HTTP
	// payloads starting with "HTTP/1." don't wait for a blank line.
	statusLine := bytes.TrimSuffix(bytes.TrimSuffix(out[:lineEnd], []byte("\n")), []byte("\r"))
	if !looksLikeHTTP1StatusLine(statusLine) {
		return out, false, nil
	}

	// Read header lines until an empty line (\r\n or \n).
	for {
		start := len(out)
		out, lineEnd, err = appendRawLine(ctx, conn, br, out, overallDeadline, idleSettle)
		if err != nil {
			return out, false, err
		}
		trimmed := bytes.TrimSuffix(bytes.TrimSuffix(out[start:lineEnd], []byte("\n")), []byte("\r"))
		if len(trimmed) == 0 {
			return out, true, nil
		}
	}
}

func appendRawLine(ctx context.Context, conn net.Conn, br *bufio.Reader, buf []byte, overallDeadline time.Time, idleSettle time.Duration) ([]byte, int, error) {
	for {
		// ReadSlice reads the connection unless the line's end is buffered.
		if buffered, _ := br.Peek(br.Buffered()); bytes.IndexByte(buffered, '\n') < 0 {
			if err := conn.SetReadDeadline(nextRawDeadline(overallDeadline, idleSettle)); err != nil && ctx.Err() == nil {
				return buf, len(buf), err
			}
		}
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > h1.MaxHeadBytes {
			buf = append(buf, chunk...)
			return buf, len(buf), h1.ErrHeadTooLarge
		}
		buf = append(buf, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, len(buf), err
	}
}

func looksLikeHTTP1StatusLine(line []byte) bool {
	// Expected form: "HTTP/1.X NNN" or "HTTP/1.X NNN reason"
	if len(line) < 12 || !bytes.HasPrefix(line, http1ResponsePrefix) {
		return false
	}
	if line[7] < '0' || line[7] > '9' || line[8] != ' ' {
		return false
	}
	for i := 9; i < 12; i++ {
		if line[i] < '0' || line[i] > '9' {
			return false
		}
	}
	if line[9] == '0' {
		return false
	}
	return len(line) == 12 || line[12] == ' '
}

// classifyRawReadErr turns a read error during a raw launch exchange into a
// completed raw result when bytes already arrived or the peer closed / timed
// out, or a wrapped error when the launch was cancelled or nothing arrived.
func classifyRawReadErr(ctx context.Context, err error, recorded []byte, op string) (rawExchangeResult, error) {
	if ctx.Err() != nil {
		return rawExchangeResult{}, ctx.Err()
	}
	if errors.Is(err, io.EOF) {
		return rawExchangeResult{hasResponse: len(recorded) > 0, rawBytes: recorded, keepAlive: false}, nil
	}
	if isNetTimeout(err) {
		return rawExchangeResult{hasResponse: len(recorded) > 0, rawBytes: recorded, keepAlive: true}, nil
	}
	if len(recorded) > 0 {
		return rawExchangeResult{hasResponse: true, rawBytes: recorded, keepAlive: false}, nil
	}
	return rawExchangeResult{}, fmt.Errorf("%s: %w", op, err)
}

func readNonHTTP(ctx context.Context, conn net.Conn, br *bufio.Reader, buf []byte, overallDeadline time.Time, idleSettle time.Duration) (rawExchangeResult, error) {
	chunk := make([]byte, rawLaunchReadChunkSize)
	for {
		if br.Buffered() == 0 {
			if err := conn.SetReadDeadline(nextRawDeadline(overallDeadline, idleSettle)); err != nil && ctx.Err() == nil {
				return rawExchangeResult{}, fmt.Errorf("setting raw read deadline: %w", err)
			}
		}
		n, err := br.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
		}
		if err != nil {
			return classifyRawReadErr(ctx, err, buf, "reading raw launch response")
		}
	}
}

func nextRawDeadline(overallDeadline time.Time, idleSettle time.Duration) time.Time {
	settle := time.Now().Add(idleSettle)
	if !overallDeadline.IsZero() && overallDeadline.Before(settle) {
		return overallDeadline
	}
	return settle
}

func isNetTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// inspectRawRequestPayload extracts Method, Path, and Host best-effort from raw
// payload bytes for traffic indexing and display, without rejecting or mutating
// the bytes. Non-HTTP payloads leave Method and Path empty, and Host falls back
// to target without its default port when absent.
func inspectRawRequestPayload(payload []byte, target domain.LaunchTarget) (method, reqPath, host string) {
	fallbackHost := withoutDefaultPort(target.HostPort(), target.Scheme())
	if len(payload) == 0 {
		return "", "", fallbackHost
	}

	// Cap inspection to MaxHeadBytes so large binary payloads are not scanned in full.
	headRegion := payload
	if len(headRegion) > h1.MaxHeadBytes {
		headRegion = headRegion[:h1.MaxHeadBytes]
	}

	firstLine, rest, hasNewline := bytes.Cut(headRegion, []byte("\n"))
	firstLine = bytes.TrimSuffix(firstLine, []byte("\r"))

	if m, t, ok := parseBestEffortRequestLine(firstLine); ok {
		method = m
		reqPath = bestEffortPath(t)
	}

	if hasNewline {
		host = scanBestEffortHostHeader(rest)
	}
	if host == "" {
		host = fallbackHost
	}
	return method, reqPath, host
}

func parseBestEffortRequestLine(line []byte) (method, target string, ok bool) {
	m, rest, ok1 := bytes.Cut(line, []byte(" "))
	t, proto, ok2 := bytes.Cut(rest, []byte(" "))
	if !ok1 || !ok2 || len(m) == 0 || len(t) == 0 || !isHTTPTokenBytes(m) {
		return "", "", false
	}
	for _, b := range t {
		if b <= ' ' || b == 0x7f {
			return "", "", false
		}
	}
	if !isHTTPProtoBytes(proto) {
		return "", "", false
	}
	return string(m), string(t), true
}

func bestEffortPath(target string) string {
	if strings.HasPrefix(target, "/") || target == "*" {
		return target
	}
	if u, err := url.ParseRequestURI(target); err == nil && u.Scheme != "" {
		return u.RequestURI()
	}
	return target
}

func scanBestEffortHostHeader(rest []byte) string {
	for len(rest) > 0 {
		var line []byte
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			return ""
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return ""
		}
		name := line[:colon]
		if !isHTTPTokenBytes(name) {
			return ""
		}
		if strings.EqualFold(string(name), "Host") {
			val := strings.TrimSpace(string(line[colon+1:]))
			if val != "" && !strings.ContainsAny(val, "\r\n\x00") {
				return val
			}
		}
	}
	return ""
}

func isHTTPProtoBytes(p []byte) bool {
	if len(p) == len("HTTP/1.1") && bytes.HasPrefix(p, []byte("HTTP/")) && p[6] == '.' &&
		p[5] >= '0' && p[5] <= '9' && p[7] >= '0' && p[7] <= '9' {
		return true
	}
	return bytes.Equal(p, []byte("HTTP/2"))
}

func isHTTPTokenBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}
