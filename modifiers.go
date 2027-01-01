package marasi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/internal/contentcoding"
	"github.com/tfkr-ae/marasi/scope"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

var (
	// ErrMetadataNotFound is returned when metadata is invalid or missing
	ErrMetadataNotFound = errors.New("invalid or missing metadata")

	// ErrExtensionNotFound is returned when extension is invalid or missing
	ErrExtensionNotFound = errors.New("invalid or missing extension")

	// ErrRequestIDNotFound is returned when requestID is not found
	ErrRequestIDNotFound = errors.New("invalid or missing requestID")

	// ErrRebuildRequest is returned when the request is malformed and cannot be rebuilt
	ErrRebuildRequest = errors.New("cannot rebuild request")

	// ErrRebuildResponse is returned when the response is malformed and cannot be rebuilt
	ErrRebuildResponse = errors.New("cannot rebuild response")

	// ErrRequestHandlerUndefined is no longer returned: a proxy with no request handler still captures.
	ErrRequestHandlerUndefined = errors.New("no request handler defined")

	// ErrResponseHandlerUndefined is no longer returned: a proxy with no response handler still captures.
	ErrResponseHandlerUndefined = errors.New("no response handler defined")

	// ErrProxyRequest is returned when ProxyRequest cannot be created
	ErrProxyRequest = errors.New("failed to create proxyrequest")

	// ErrProxyResponse is returned when ProxyResponse cannot be created
	ErrProxyResponse = errors.New("failed to create proxyresponse")

	// ErrReadBody is returned when there is an error with reading the response body
	ErrReadBody = errors.New("failed to read the body")

	// ErrWebSocketUpstreamUnavailable is returned when an upgrade response does not expose a bidirectional upstream stream.
	ErrWebSocketUpstreamUnavailable = errors.New("websocket upstream stream unavailable")
)

// extensionIDHeader is the internal field naming the extension that sent a request.
const extensionIDHeader = "x-extension-id"

// metadataHeader is the internal field carrying metadata to preload on a pair, as JSON.
const metadataHeader = "x-marasi-metadata"

// pairCorrelationHeader is the internal per-request token header sent only by
// proxy.Client's selfClientTransport to correlate RequestBuilder responses back
// to their stored pair UUID in memory. It is always stripped before scope,
// hooks, capture, or upstream forwarding.
const pairCorrelationHeader = "x-marasi-pair-token"

// armoryRunID returns the Armory run ID carried by an internal request
// header, when it names a run the Armory has live. Any other value is
// ignored, as a launch id naming no pending launch is, so a client cannot
// exempt its request from scope by sending a made-up run id.
func (proxy *Proxy) armoryRunID(req *http.Request) (uuid.UUID, bool) {
	runID, err := uuid.Parse(req.Header.Get(armoryRunIDHeader))
	if err != nil || proxy.Armory == nil || !slices.Contains(proxy.Armory.ActiveRunIDs(), runID) {
		return uuid.Nil, false
	}
	return runID, true
}

// getHostPort will return a host:port string based on the request
// It will fall back to 443 or 80 depending on the scheme or req.TLS
func getHostPort(req *http.Request) string {
	hostPort := req.URL.Host
	if hostPort == "" {
		hostPort = req.Host
	}

	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		// If port is missing, use default
		host = unbracketHost(hostPort)
		if req.URL.Scheme == "https" || req.TLS != nil {
			port = "443"
		} else {
			port = "80"
		}
	}

	return net.JoinHostPort(host, port)
}

// hookShouldFailClosed reports whether a failed hook should drop the pair or
// message. Amending 2026-10-09-interrupted-hooks-fail-closed.md, timeout or
// context interruption fails open when holding only hooks:read and fails closed
// when holding hooks:write; ordinary Lua runtime errors fail open.
func hookShouldFailClosed(err error) bool {
	var interrupted *extensions.HookInterruptedError
	if errors.As(err, &interrupted) {
		return interrupted.FailClosed
	}
	return false
}

// checkpointLogOptions attaches the pair's request_id in log context without an
// extension_id, because Checkpoint is not an Extension.
func checkpointLogOptions(requestID uuid.UUID) []func(*domain.Log) error {
	if requestID == uuid.Nil {
		return nil
	}
	return []func(*domain.Log) error{core.LogWithContext(map[string]any{"request_id": requestID.String()})}
}

// hookRequest returns the `req` a Lua hook receives for pair.
func hookRequest(pair *Pair) *extensions.Request {
	return &extensions.Request{
		Request:        pair.Request,
		ID:             pair.ID,
		Metadata:       pair.Metadata,
		ExtensionChain: pair.effectiveExtensionChain(),
	}
}

// PreventLoopModifier answers a request made to marasi's active listener
// address and port with a 502 proxy error response, so it never loops back
// through the proxy. It normalises localhost and 127.0.0.1 when it checks the
// host and port. Like a refused request, the pair is set up, stored whatever
// the scope and its cause logged
// (docs/adr/2026-11-17-go-modifier-errors-fail-closed-and-proxy-error-responses-never-go-upstream.md).
func PreventLoopModifier(proxy *Proxy, pair *Pair) error {
	if !proxy.targetsListener(pair.Request) {
		return nil
	}
	if err := SetupRequestModifier(proxy, pair); err != nil {
		return err
	}
	if pair.Dropped() {
		// A second claim of the same launch.
		return nil
	}
	proxy.respondWithProxyError(pair, http.StatusBadGateway, errLoop)
	if err := WriteRequestModifier(proxy, pair); err != nil {
		log.Printf("capturing a request that loops back: %v", err)
	}
	proxy.logProxyError(pair, errLoop)
	return nil
}

// SetupRequestModifier sets up the pair: its UUID, request time, metadata and route record.
// It also captures internal Launchpad and Armory correlation IDs and the extension that sent
// the request. A claimed launch's id becomes the pair's UUID, and a second claim of the same
// launch is dropped. It runs before the scope decision and removes Marasi's own fields
// (x-armory-run-id, x-marasi-metadata, x-extension-id), so no pair, in scope or out, takes
// them upstream.
func SetupRequestModifier(proxy *Proxy, pair *Pair) error {
	req := pair.Request
	requested := time.Now()
	metadata := make(map[string]any)
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generating uuid for request: %w", err)
	}

	// An internal request naming a pending, unclaimed launch becomes that
	// launch's pair. Any other launch id is ignored and the request is ordinary traffic.
	if launchID := pair.requestedLaunch; launchID != uuid.Nil {
		launch, claim := proxy.claimLaunch(launchID)
		switch claim {
		case launchClaimed:
			id = launch.ID
			setLaunchMetadata(metadata, launch)
			pair.LaunchpadID = launch.LaunchpadID
		case launchAlreadyClaimed:
			proxy.WriteLog("WARN", fmt.Sprintf("Dropped a second claim of launch %s", launchID))
			pair.Drop()
			return nil
		}
	}

	if runID, exists := proxy.armoryRunID(req); exists {
		metadata["armory_run_id"] = runID
		pair.ArmoryRunID = runID
	}
	req.Header.Del(armoryRunIDHeader)

	// Only the proxy's own client may name the sending extension, its sender
	// chain, or preload metadata: from any other client the fields are only removed.
	if isSelfClient(pair) {
		// The extension that sent the request and its causal sender chain: hooks
		// of every extension in the chain are skipped on this pair.
		extID, _ := uuid.Parse(req.Header.Get(extensionIDHeader))
		pair.ExtensionID, pair.ExtensionChain = core.NormalizeExtensionChain(extID, core.ParseExtensionChain(req.Header.Get(core.ExtensionChainHeader)))

		var headerMetadata map[string]any
		if err := json.Unmarshal([]byte(req.Header.Get(metadataHeader)), &headerMetadata); err == nil {
			maps.Copy(metadata, headerMetadata)
		}

		if corrToken := req.Header.Get(pairCorrelationHeader); corrToken != "" {
			pair.correlationToken = corrToken
		}
	}
	req.Header.Del(extensionIDHeader)
	req.Header.Del(core.ExtensionChainHeader)
	req.Header.Del(metadataHeader)
	req.Header.Del(pairCorrelationHeader)
	if pinned, ok := pinnedLaunchFromContext(req.Context()); ok {
		maps.Copy(metadata, pinned.metadata)
		extID := pair.ExtensionID
		if pinned.extensionID != uuid.Nil {
			extID = pinned.extensionID
		}
		extChain := pair.ExtensionChain
		if len(pinned.extensionChain) > 0 {
			extChain = pinned.extensionChain
		}
		pair.ExtensionID, pair.ExtensionChain = core.NormalizeExtensionChain(extID, extChain)
	}

	if marasiws.IsUpgradeRequest(req) {
		metadata["protocol"] = "websocket"
		metadata["websocket.transport"] = marasiws.TransportFromRequest(req)
		metadata["websocket.state"] = "pending"
	}

	pair.ID = id
	pair.Metadata = metadata
	if pair.RequestBodyEnding == BodyTooLarge {
		markPassedThrough(pair, "request")
	}
	pair.Timing.Requested = requested
	// The transport records the route the request goes out on, and the
	// response writes it as the pair's route snapshot.
	pair.Route = &core.RouteRecord{}

	if len(pair.ExtensionChain) > core.MaxExtensionChainDepth {
		proxy.respondWithProxyError(pair, http.StatusBadGateway, errExtensionChainDepth)
		proxy.logProxyError(pair, errExtensionChainDepth)
		return nil
	}
	return nil
}

// OverrideWaypointsModifier checks if a Waypoint matches the pair's destination.
// When a Waypoint matches, it records "original_host" and the final resolved
// "override_host" in pair.Metadata and sets pair.dialAddr so the engine dials
// the override destination while keeping req.Host, :authority, req.URL.Host,
// and TLS SNI untouched
// (docs/adr/2027-01-01-waypoints-are-hosts-text-and-only-override-dial-destination.md).
// If the resolved dial address targets Marasi's own proxy listener, the pair
// is answered with a 502 loop error.
// If the pair has no metadata the modifier returns ErrMetadataNotFound.
func OverrideWaypointsModifier(proxy *Proxy, pair *Pair) error {
	if pair.Metadata == nil {
		return ErrMetadataNotFound
	}
	if pair.pinnedConnection {
		// Launch connections apply waypoints when opened and preserve the
		// typed Host/:authority header unchanged.
		return nil
	}
	origHostPort := getHostPort(pair.Request)
	if override, ok := proxy.waypointOverride(origHostPort); ok {
		pair.Metadata["original_host"] = origHostPort
		pair.Metadata["override_host"] = override
		if proxy.targetsListenerAddr(override) {
			// Match PreventLoopModifier: store both request and 502 loop error
			// response regardless of scope so out-of-scope requests never leave
			// an orphaned request row without a response.
			pair.OutOfScope = false
			proxy.respondWithProxyError(pair, http.StatusBadGateway, errLoop)
			if err := WriteRequestModifier(proxy, pair); err != nil {
				log.Printf("capturing a waypoint request that loops back: %v", err)
			}
			proxy.logProxyError(pair, errLoop)
			return nil
		}
		pair.waypointTarget = origHostPort
		pair.dialAddr = override
	}
	return nil
}

// ScopeRequestModifier decides once, when the request arrives, whether the
// pair is in scope (GLOSSARY Scope, Out of scope). It runs right after
// SetupRequestModifier, so a claimed launch and an Armory request, which are
// always in scope, are known. An out-of-scope pair goes upstream as if
// Marasi's hooks were absent: its waypoint is applied, then the chain stops,
// so no extension, Checkpoint or capture runs on it, and the response and
// any stream messages follow the same decision (pair.OutOfScope).
func ScopeRequestModifier(proxy *Proxy, pair *Pair) error {
	if proxy.Scope == nil || proxy.isLaunch(pair) || pair.ArmoryRunID != uuid.Nil {
		return nil
	}
	if proxy.Scope.Decide(scope.PartsOfRequest(pair.Request)).InScope {
		return nil
	}
	pair.OutOfScope = true
	if err := OverrideWaypointsModifier(proxy, pair); err != nil {
		return err
	}
	if !pair.ended() {
		pair.Stop()
	}
	return nil
}

func runRequestHook(proxy *Proxy, pair *Pair, ext *extensions.Runtime, isWorkshop bool) bool {
	if ext == nil || ext.Data == nil || !ext.MetadataSnapshot().Enabled || pair.hasExtensionInChain(ext.Data.ID) || !ext.HasVM() {
		return false
	}
	hookReq := hookRequest(pair)
	err := ext.CallRequestHandler(hookReq)
	if hookReq.HighlightSet {
		pair.RequestHighlightSet = true
		if hookReq.Highlight != nil {
			v := *hookReq.Highlight
			pair.RequestHighlight = &v
		} else {
			pair.RequestHighlight = nil
		}
	}
	pair.OutOfScope = pair.OutOfScope || hookReq.Skip
	if err != nil {
		if isWorkshop {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running workshop request : %s", err.Error()))
		} else {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running request : %s", err.Error()), core.LogWithExtensionID(ext.Data.ID))
		}
		if hookShouldFailClosed(err) {
			pair.Drop()
			return true
		}
	}
	if pair.OutOfScope {
		pair.Stop()
		return true
	}
	if hookReq.Drop {
		pair.Drop()
		return true
	}
	return false
}

// ExtensionsRequestModifier runs the exported `request` hook in hooks.lua for all enabled packaged extensions,
// but not in the extension that sent the request, which SetupRequestModifier recorded on the pair.
// After request hooks run, it checks if the request is passed through (nil), stopped (Stop), or dropped (Drop).
func ExtensionsRequestModifier(proxy *Proxy, pair *Pair) error {
	req := pair.Request
	if pair.RequestBodyEnding == BodyTooLarge {
		defer proxy.keepPassedBody(pair, &req.Body, "request")()
	}
	for _, ext := range proxy.LoadedExtensions() {
		if runRequestHook(proxy, pair, ext, false) {
			return nil
		}
	}
	runRequestHook(proxy, pair, proxy.WorkshopHookRuntime(), true)
	return nil
}

// CheckpointRequestModifier holds requests when the global HTTP Checkpoint flag is set or interceptRequest returns true.
// A nil notify still holds until forward, drop, or drop-all. Forward rebuilds from optional raw. Drop does not rebuild.
// A Lua error in interceptRequest does not skip the global flag.
func CheckpointRequestModifier(proxy *Proxy, pair *Pair) error {
	cp := proxy.CheckpointRuntime()
	if cp != nil && !cp.Enabled() {
		return nil
	}
	req := pair.Request
	var shouldIntercept bool
	if cp != nil {
		var err error
		shouldIntercept, err = cp.ShouldInterceptRequest(hookRequest(pair))
		if err != nil {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running interceptRequest : %s", err.Error()), checkpointLogOptions(pair.ID)...)
			if errors.Is(err, extensions.ErrCheckpointInterrupted) {
				pair.Drop()
				return nil
			}
			// A Lua error does not match the rule. The global flag still holds.
		}
	}

	if (shouldIntercept || proxy.GetIntercept()) && pair.RequestBodyEnding == BodyTooLarge {
		proxy.logPassedThrough(pair, "request", "A Checkpoint hold was")
		return nil
	}
	if shouldIntercept || proxy.GetIntercept() {
		// A request read from the wire shows as it goes upstream and
		// is edited through the codec (h1engine_checkpoint.go).
		var original []byte
		var edit *checkpointEdit
		var err error
		if pair.requestWire != nil {
			original, err = dumpWireRequest(pair.requestWire, req)
			edit = wireRequestEdit(req, pair.requestWire)
		} else {
			original, err = httputil.DumpRequest(req, true)
		}
		if err != nil {
			return fmt.Errorf("getting raw request for intercept: %w", err)
		}
		if pair.ID == uuid.Nil {
			return ErrRequestIDNotFound
		}

		result, err := proxy.holdHTTPRequest(pair.ID, original, req, edit)
		if err != nil {
			return err
		}

		metadata := pair.Metadata
		if metadata == nil {
			return ErrMetadataNotFound
		}
		metadata["intercepted"] = true
		metadata["original-request"] = string(original)
		if result.dropped {
			metadata["dropped"] = true
		}

		if result.dropped {
			pair.Drop()
			return nil
		}

		if edit != nil {
			edit.apply(pair)
		} else {
			pair.Request = result.rebuiltReq
		}
		if result.interceptResponse {
			pair.InterceptResponse = true
		}

		return nil
	}
	return nil
}

// WriteRequestModifier is the final modifier in the default request pipeline.
// It will create a `ProxyRequest` struct and queue it for database insertion.
// If the `proxy.OnRequest` handler is defined, it is called with the `ProxyRequest`. A proxy with no handler still captures the request.
func WriteRequestModifier(proxy *Proxy, pair *Pair) error {
	if pair.ID == uuid.Nil {
		return ErrRequestIDNotFound
	}
	proxyRequest, err := NewProxyRequest(pair)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrProxyRequest, err)
	}
	// The number is taken here, not by the writer, so the request
	// event already carries it (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md).
	if proxy.TrafficRepo != nil {
		proxyRequest.Number = proxy.TrafficRepo.NextPairNumber()
	}
	proxy.queueDBWrite(proxyRequest)
	pair.requestCaptured = true
	if pair.correlationToken != "" {
		proxy.resolvePairCorrelation(pair.correlationToken, pair.ID)
	}
	if proxy.OnRequest != nil {
		proxy.OnRequest(*proxyRequest)
	}
	return nil
}

// ResponseFilterModifier will perform an initial filtering round on responses.
// It skips responses where the skip flag was set. It records when the response
// was read on the pair. A CONNECT never reaches the chain (see admitTunnel), and
// neither does a response to a request a request modifier answered or dropped (see WithBasePipeline).
func ResponseFilterModifier(proxy *Proxy, pair *Pair) error {
	if pair.OutOfScope {
		pair.Stop()
		return nil
	}
	pair.Timing.Responded = time.Now()
	return nil
}

// WebSocketPrepareModifier detaches the upstream stream from a successful upgrade
// response and marks the request metadata state as open.
func WebSocketPrepareModifier(proxy *Proxy, pair *Pair) error {
	res := pair.Response
	if !marasiws.IsUpgradeResponse(res) {
		return nil
	}

	upstream, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		return fmt.Errorf(
			"%w: response body has type %T",
			ErrWebSocketUpstreamUnavailable,
			res.Body,
		)
	}
	negotiation, err := negotiateWebSocketExtensions(pair)
	if err != nil {
		failWebSocketHandshake(proxy, pair, err)
		return nil
	}
	if pair.Metadata == nil {
		return ErrMetadataNotFound
	}
	metadata := maps.Clone(pair.Metadata)
	metadata["websocket.state"] = "open"
	pair.Metadata = metadata
	pair.webSocketUpstream = upstream
	pair.webSocketNegotiation = &negotiation

	res.Body = http.NoBody
	res.ContentLength = 0
	res.Header.Del("Content-Length")
	res.TransferEncoding = nil

	return nil
}

// shouldInterceptWebSocketMessage reports whether a message should enter manual interception.
// Disabled checkpoint skips interception, including the global flag.
// An interrupted interceptWebSocketMessage drops the message.
func shouldInterceptWebSocketMessage(proxy *Proxy, message *marasiws.Message) bool {
	cp := proxy.CheckpointRuntime()
	if cp != nil && !cp.Enabled() {
		return false
	}

	if proxy.GetWebSocketIntercept() {
		return true
	}

	if cp == nil {
		return false
	}

	shouldIntercept, err := cp.ShouldInterceptWebSocketMessage(message)
	if err != nil {
		proxy.WriteLog(
			"ERROR",
			fmt.Sprintf("Running interceptWebSocketMessage : %s", err.Error()),
		)
		if errors.Is(err, extensions.ErrCheckpointInterrupted) {
			message.Dropped = true
		}
		return false
	}

	return shouldIntercept
}

// processWebSocketMessageExtensions runs enabled extensions against a live message.
// Dropped and skipped messages stop further extension processing.
// An interrupted hook drops the message.
func processWebSocketMessageExtensions(proxy *Proxy, message *marasiws.Message) {
	processWebSocketMessageExtensionsChain(context.Background(), proxy, nil, message)
}

func processWebSocketMessageExtensionsChain(ctx context.Context, proxy *Proxy, chain []uuid.UUID, message *marasiws.Message) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(chain) > 0 {
		ctx = core.WithExtensionChain(ctx, chain)
	}
	for _, extension := range proxy.LoadedExtensions() {
		if extension == nil || extension.Data == nil || !extension.MetadataSnapshot().Enabled || !extension.HasVM() {
			continue
		}
		if slices.Contains(chain, extension.Data.ID) {
			continue
		}

		if err := extension.CallWebSocketMessageHandlerContext(ctx, message); err != nil {
			proxy.WriteLog(
				"ERROR",
				fmt.Sprintf("Running ws_message : %s", err.Error()),
				core.LogWithExtensionID(extension.Data.ID),
			)
			if hookShouldFailClosed(err) {
				message.Dropped = true
			}
		}
		if message.Dropped || message.Skipped {
			return
		}
	}
	if workshopHook := proxy.WorkshopHookRuntime(); workshopHook != nil && workshopHook.Data != nil && workshopHook.HasVM() && !slices.Contains(chain, workshopHook.Data.ID) {
		if err := workshopHook.CallWebSocketMessageHandlerContext(ctx, message); err != nil {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running workshop ws_message : %s", err.Error()))
			if hookShouldFailClosed(err) {
				message.Dropped = true
			}
		}
	}
}

// WebSocketUpgradeHandler is the upgrade handler for WebSocket: it relays the
// session between the client and the origin and records it. The proxy has
// already written the 101 to the client.
func WebSocketUpgradeHandler(proxy *Proxy, pair *Pair, client, upstream io.ReadWriteCloser) error {
	defer client.Close()
	defer upstream.Close()
	req := pair.Request

	requestID := pair.ID
	if requestID == uuid.Nil {
		return ErrRequestIDNotFound
	}

	connectionID, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("creating websocket connection ID: %w", err)
	}

	deflate, removedExtensions := webSocketNegotiated(pair)

	// Both peers are read through a watch, above TLS and buffering, so a watch reads
	// frames and can tell a peer that closes after its close frame from one that leaves.
	watchedClient := marasiws.NewWatchedStream(client)
	watchedUpstream := marasiws.NewWatchedStream(upstream)
	var connection *marasiws.Connection
	var ended atomic.Bool
	extensionChain := pair.effectiveExtensionChain()
	process := func(message *marasiws.Message) error {
		generated, _ := message.Metadata["generated"].(bool)
		// A passthrough message is only recorded: the relay cannot forward
		// it as processed, so no hook may hold or change it.
		if !generated && !message.Passthrough {
			processWebSocketMessageExtensionsChain(context.Background(), proxy, extensionChain, message)

			if !message.Dropped && shouldInterceptWebSocketMessage(proxy, message) {
				if proxy.WebSocketInterceptor == nil {
					return errors.New("websocket interceptor not configured")
				}
				err := proxy.WebSocketInterceptor.Intercept(message, func(snapshot domain.WebSocketMessage) {
					proxy.noteWebSocketHold(message)
					// The connection cancels its held messages once, as it ends: a message
					// held after that has to be abandoned here, or its relay never returns.
					defer func() {
						if ended.Load() {
							proxy.abandonWebSocketCheckpoint(connectionID)
						}
					}()
					// Nothing reads the sender while its message is held, so watch it: a
					// client or origin that leaves abandons the hold (docs/adr/2026-10-13-checkpoint-hold-ends-when-its-client-leaves.md). The other
					// side is still read, so its close ends the connection. A sender that
					// closes after its close frame has not left (see WatchedStream).
					//
					// A held close frame is not watched: its sender closes the socket next
					// as part of closing (RFC 6455 7.1.1, 7.1.7), and abandoning would drop
					// the close frame the other side needs. The other side's close still
					// ends that hold.
					abandon := func() { proxy.abandonWebSocketCheckpoint(connectionID) }
					switch {
					case snapshot.Opcode == marasiws.OpClose:
					case message.Direction == marasiws.DirectionFromClient:
						watchedClient.Watch(abandon)
					case message.Direction == marasiws.DirectionFromServer:
						watchedUpstream.Watch(abandon)
					}
					if proxy.OnWebSocketIntercept == nil {
						return
					}
					if err := proxy.OnWebSocketIntercept(snapshot); err != nil {
						_ = proxy.ResolveWebSocketInterception(snapshot.ID, marasiws.InterceptionDecision{
							Resume:  true,
							Opcode:  snapshot.Opcode,
							Payload: snapshot.Payload,
						})
					}
				})
				if err != nil {
					return fmt.Errorf("intercepting websocket message: %w", err)
				}
			}
		}
		if message.Dropped {
			if message.Metadata == nil {
				message.Metadata = make(map[string]any)
			}
			message.Metadata["dropped"] = true
		}

		snapshot := message.ToDomain()
		proxy.queueDBWrite(&snapshot)
		if proxy.OnWebSocketMessage != nil {
			_ = proxy.OnWebSocketMessage(snapshot)
		}
		return nil
	}

	connection = marasiws.NewConnection(
		connectionID,
		requestID,
		watchedClient,
		watchedClient,
		watchedUpstream,
		process,
	)
	connection.SetDeflate(deflate)
	if proxy.WebSocketInterceptor != nil {
		connection.SetShutdownHandler(func(id uuid.UUID) {
			ended.Store(true)
			proxy.abandonWebSocketCheckpoint(id)
		})
	}
	if limit := proxy.webSocketMaxMessageSize(); limit > 0 {
		connection.SetMaxMessageSize(limit)
	}
	if proxy.OnWebSocketProgress != nil {
		connection.SetProgressHandler(func(progress domain.WebSocketMessageProgress) {
			_ = proxy.OnWebSocketProgress(progress)
		})
	}
	connection.SetMessageTooBigHandler(func(tooBig marasiws.MessageTooBig) {
		message := fmt.Sprintf("a %s message of %d bytes is over", tooBig.Direction, tooBig.Size)
		if tooBig.Inflated {
			message = fmt.Sprintf("a compressed %s message inflates to over", tooBig.Direction)
		}
		_ = proxy.WriteLog("WARN", fmt.Sprintf(
			"WebSocket %s closed: %s the %d-byte limit. Sent 1009 to the sender and 1001 to the receiver.",
			connectionID, message, tooBig.Limit,
		), core.LogWithReqResID(requestID))
	})
	connection.SetInflateFailureHandler(func(failure marasiws.InflateFailure) {
		_ = proxy.WriteLog("WARN", fmt.Sprintf(
			"WebSocket %s closed: a compressed %s message cannot be inflated (%v). Sent 1007 to the sender and 1001 to the receiver.",
			connectionID, failure.Direction, failure.Err,
		), core.LogWithReqResID(requestID))
	})

	path := req.URL.Path
	if req.URL.RawQuery != "" {
		path += "?" + req.URL.RawQuery
	}

	record := domain.WebSocketConnection{
		ID:        connectionID,
		RequestID: requestID,
		State:     "open",
		Transport: marasiws.TransportFromRequest(req),
		Host:      req.Host,
		Path:      path,
		StartedAt: time.Now(),

		Deflate:           deflate,
		RemovedExtensions: removedExtensions,
	}

	return proxy.runWebSocketSessionWithRelease(connection, record, pair.release)
}

// CompressedResponseModifier decodes a response whose content codings are
// all ones Marasi undoes (gzip, x-gzip, deflate, br and zstd, in any case,
// one or several, on one field line or several), so the rest of the chain,
// Checkpoint and storage see the body decoded with Content-Encoding removed
// and Content-Length set to the decoded length (when the response is not
// chunked). A response with any other coding is left as received. The pair's
// metadata records the codings in decoded_content_encoding, lower case and in
// the order they were applied ("gzip" or "gzip, br"), and the length of the
// encoded body in wire_content_length.
//
// The client still receives the origin's encoded bytes unless the chain
// changed the decoded body
// (docs/adr/2026-11-17-compressed-responses-are-transparent-on-the-wire-and-decoded-in-storage.md).
// A body that does not decode is not something that broke: it is left as
// received, so the client and storage get the origin's coded bytes, and
// metadata.content_decoding_error holds why it did not decode. A body that
// decodes to more than the body threshold is left coded the same way, and
// named in a proxy log.
func CompressedResponseModifier(proxy *Proxy, pair *Pair) error {
	res := pair.Response
	values := res.Header.Values("Content-Encoding")
	// A passed body is only what arrived before it passed: it goes to
	// the client and storage as the origin coded it.
	if pair.ResponseBodyEnding == BodyTooLarge {
		return nil
	}
	codings := contentcoding.Parse(values)
	if len(codings) == 0 || !contentcoding.Known(codings) {
		return nil
	}
	if res.Body == nil || res.Body == http.NoBody {
		return nil
	}
	coded, err := io.ReadAll(res.Body)
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(coded))
	if err != nil {
		return fmt.Errorf("reading the coded body: %w", err)
	}
	if len(coded) == 0 {
		return nil
	}
	if pair.Metadata == nil {
		pair.Metadata = make(map[string]any)
	}
	coding := strings.Join(codings, ", ")
	limit := proxy.bodyThreshold()
	decoded, err := decodeContent(codings, coded, limit)
	if err != nil {
		pair.Metadata[contentDecodingErrorMetadataKey] = err.Error()
		if errors.Is(err, ErrDecodedContentTooLarge) {
			proxy.logDecodedContentTooLarge(pair, coding, limit)
		}
		return nil
	}
	pair.decoded = &decodedResponse{
		coded:   coded,
		decoded: decoded,
		framing: http.Header{"Content-Encoding": values, "Content-Length": res.Header.Values("Content-Length")},
	}
	res.Body = io.NopCloser(bytes.NewReader(decoded))
	res.ContentLength = int64(len(decoded))
	if res.Header.Get("Transfer-Encoding") == "" {
		res.Header.Set("Content-Length", strconv.Itoa(len(decoded)))
	}
	res.Header.Del("Content-Encoding")
	pair.Metadata["decoded_content_encoding"] = coding
	pair.Metadata["wire_content_length"] = len(coded)
	return nil
}

// contentDecodingErrorMetadataKey is the metadata field that holds why a
// coded body did not decode, so a stored pair whose body is still coded says
// so.
const contentDecodingErrorMetadataKey = "content_decoding_error"

// decodedResponse is a response body CompressedResponseModifier decoded.
type decodedResponse struct {
	coded   []byte
	decoded []byte
	// framing holds the Content-Encoding and Content-Length values as the
	// origin sent them.
	framing http.Header
}

// ErrDecodedContentTooLarge means a coded body decodes to more than the body
// threshold. Such a body is left coded, as one that does not decode is, so a
// small compressed body cannot expand into gigabytes of memory.
var ErrDecodedContentTooLarge = errors.New("decoded content is larger than the body threshold")

// decodeContent undoes codings, applied in order, reading at most limit
// decoded bytes: a body that decodes to more fails with
// ErrDecodedContentTooLarge.
func decodeContent(codings []string, coded []byte, limit int64) ([]byte, error) {
	decoded, err := contentcoding.Decode(codings, coded, limit)
	if errors.Is(err, contentcoding.ErrTooLarge) {
		return nil, ErrDecodedContentTooLarge
	}
	return decoded, err
}

// logDecodedContentTooLarge names in a proxy log a response left coded
// because it decodes to more than limit bytes.
func (proxy *Proxy) logDecodedContentTooLarge(pair *Pair, coding string, limit int64) {
	target := "a response"
	if req := pair.Request; req != nil && req.URL != nil {
		target = fmt.Sprintf("the response to %s %s", req.Method, req.URL.Redacted())
	}
	message := fmt.Sprintf("Left %s coded with %s: it decodes to more than the %d-byte body threshold", target, coding, limit)
	if pair.ID != uuid.Nil {
		_ = proxy.WriteLog("WARN", message, core.LogWithReqResID(pair.ID))
		return
	}
	_ = proxy.WriteLog("WARN", message)
}

// responseHookMarks are the marks a Lua response hook set.
type responseHookMarks struct {
	dropped bool
	skipped bool
}

// callResponseHook runs hook on the pair's response as the Lua API sees it:
// its request carries the pair's ID and metadata in its context, where the
// extensions package reads them. The pair keeps the hook's metadata edits, and
// the response keeps its request. It returns the drop and skip marks set.
func callResponseHook(pair *Pair, hook func(*http.Response) error) (responseHookMarks, error) {
	res := pair.Response
	request := res.Request
	// A copy, so the API's writes never reach the pair's request.
	view := pair.Request.WithContext(pair.Request.Context())
	if pair.ID != uuid.Nil {
		view = core.ContextWithRequestID(view, pair.ID)
	}
	if pair.Metadata != nil {
		view = core.ContextWithMetadata(view, pair.Metadata)
	}
	if chain := pair.effectiveExtensionChain(); len(chain) > 0 {
		view = core.ContextWithExtensionChain(view, chain)
	}
	res.Request = view
	err := hook(res)
	ctx := res.Request.Context()
	res.Request = request

	if metadata, ok := core.MetadataFromContext(ctx); ok {
		pair.Metadata = metadata
	}
	if highlight, changed := core.HighlightFromContext(ctx); changed {
		pair.ResponseHighlightSet = true
		pair.ResponseHighlight = highlight
	}
	var marks responseHookMarks
	marks.dropped, _ = core.DroppedFlagFromContext(ctx)
	marks.skipped, _ = core.SkipFlagFromContext(ctx)
	return marks, err
}

func runResponseHook(proxy *Proxy, pair *Pair, ext *extensions.Runtime, isWorkshop bool) bool {
	if ext == nil || ext.Data == nil || !ext.MetadataSnapshot().Enabled || pair.hasExtensionInChain(ext.Data.ID) || !ext.HasVM() {
		return false
	}
	marks, err := callResponseHook(pair, ext.CallResponseHandler)
	if err != nil {
		if isWorkshop {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running workshop response : %s", err.Error()))
		} else {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running response : %s", err.Error()), core.LogWithExtensionID(ext.Data.ID))
		}
		if hookShouldFailClosed(err) {
			pair.Drop()
			return true
		}
	}
	if marks.skipped {
		pair.Stop()
		return true
	}
	if marks.dropped {
		pair.Drop()
		return true
	}
	return false
}

// ExtensionsResponseModifier will run the `processResponse` function (if it is defined) for all the loaded extensions.
// The modifier will check if the extension ID in request context matches the current extension and skip execution if it does.
// After `processResponse`, it will check if the request is passed through (nil), stopped (Stop), or dropped (Drop).
func ExtensionsResponseModifier(proxy *Proxy, pair *Pair) error {
	// Marasi made the response, so there is nothing for a hook to judge or edit.
	if pair.FromMarasi() {
		return nil
	}
	if pair.ResponseBodyEnding == BodyTooLarge {
		defer proxy.keepPassedBody(pair, &pair.Response.Body, "response")()
	}
	for _, ext := range proxy.LoadedExtensions() {
		if runResponseHook(proxy, pair, ext, false) {
			return nil
		}
	}
	runResponseHook(proxy, pair, proxy.WorkshopHookRuntime(), true)
	return nil
}

// CheckpointResponseModifier holds responses when the global HTTP Checkpoint flag is set, interceptResponse returns true,
// or the matching request was forwarded with intercept-response. A nil notify still holds until forward, drop, or drop-all.
// A Lua error in interceptResponse does not skip either flag.
func CheckpointResponseModifier(proxy *Proxy, pair *Pair) error {
	// Marasi made the response, so there is nothing for a hook to judge or edit.
	if pair.FromMarasi() {
		return nil
	}
	cp := proxy.CheckpointRuntime()
	if cp != nil && !cp.Enabled() {
		return nil
	}
	var shouldIntercept bool
	if cp != nil {
		_, err := callResponseHook(pair, func(res *http.Response) error {
			var err error
			shouldIntercept, err = cp.ShouldInterceptResponse(res)
			return err
		})
		if err != nil {
			proxy.WriteLog("ERROR", fmt.Sprintf("Running interceptResponse : %s", err.Error()), checkpointLogOptions(pair.ID)...)
			if errors.Is(err, extensions.ErrCheckpointInterrupted) {
				pair.Drop()
				return nil
			}
			// A Lua error does not match the rule. The global and per-request flags still hold.
		}
	}

	if (pair.InterceptResponse || shouldIntercept || proxy.GetIntercept()) && pair.ResponseBodyEnding == BodyTooLarge {
		proxy.logPassedThrough(pair, "response", "A Checkpoint hold was")
		return nil
	}
	if pair.InterceptResponse || shouldIntercept || proxy.GetIntercept() {
		// A response read from the wire shows as it goes to the
		// client and is edited through the codec (h1engine_checkpoint.go).
		var original []byte
		var edit *checkpointEdit
		var err error
		if pair.responseWire != nil {
			original, _, err = dumpWireResponse(pair.responseWire, pair.Response)
			edit = wireResponseEdit(pair.Response, pair.responseWire)
		} else {
			original, err = httputil.DumpResponse(pair.Response, true)
		}
		if err != nil {
			return fmt.Errorf("getting raw response for intercept: %w", err)
		}
		if pair.ID == uuid.Nil {
			return ErrRequestIDNotFound
		}

		result, err := proxy.holdHTTPResponse(pair.ID, original, pair.Response, edit)
		if err != nil {
			return err
		}

		if pair.Metadata == nil {
			return ErrMetadataNotFound
		}
		pair.Metadata["intercepted"] = true
		pair.Metadata["original-response"] = string(original)
		if result.dropped {
			pair.Metadata["dropped"] = true
		}

		if result.dropped {
			pair.Drop()
			return nil
		}

		if edit != nil {
			edit.apply(pair)
		} else {
			*pair.Response = *result.rebuiltRes
		}
		return nil
	}
	return nil
}

// WriteResponseModifier is the final modifier in the default response pipeline.
// It will create a `ProxyResponse` struct and queue it for database insertion.
// If the `proxy.OnResponse` handler is defined, it is called with the `ProxyResponse`. A proxy with no handler still captures the response.
func WriteResponseModifier(proxy *Proxy, pair *Pair) error {
	proxyResponse, err := NewProxyResponse(pair)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrProxyResponse, err)
	}
	pair.responseCaptured = true
	if pair.deferResponse(proxyResponse) {
		// A streamed pair's response is stored once its directions end,
		// with their endings and trailers (streamedPair.finish).
		return nil
	}
	proxy.queueDBWrite(proxyResponse)
	if proxy.OnResponse != nil {
		proxy.OnResponse(*proxyResponse)
	}
	return nil
}
