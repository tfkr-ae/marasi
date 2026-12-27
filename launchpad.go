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
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/rawhttp"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// launchIDHeader carries a launch id from the proxy client to the request pipeline.
// The pipeline honors it only on internal requests and never forwards it.
const launchIDHeader = "x-marasi-launch-id"

// maxFinishedLaunches bounds how many finished launches the proxy keeps in
// memory, most recently finished first. They stay readable by id for the
// life of the process, whichever project is open.
const maxFinishedLaunches = 1024

// launchEntry is a launch held in the registry until it reaches a terminal state.
type launchEntry struct {
	launch        domain.Launch
	claimed       bool                 // the pipeline has used the id as a pair UUID
	cancel        context.CancelFunc   // cancels the proxy client's request context
	done          chan struct{}        // closed once the launch is terminal
	outcome       domain.Launch        // terminal state reported by the proxy client
	failReason    domain.LaunchReason  // failure the pipeline recorded; wins over outcome
	duplicate     bool                 // storing the pair hit an existing row
	cancelled     bool                 // CancelLaunch was called while pending; wins over everything
	interrupted   bool                 // a project switch or service stop ended it; wins over failures
	finished      bool                 // its final state is fixed and being stored; it leaves once stored
	launched      *domain.ProxyRequest // the request as launched, stored if the pipeline never wrote it
	extraMetadata map[string]any       // extra metadata merged into the pair on finish (e.g. raw timeout, origin TLS)
}

type launchClaim int

const (
	launchUnknown launchClaim = iota
	launchClaimed
	launchAlreadyClaimed
)

// launchOutcomeWrite finishes a launch from the database writer, so its
// metadata update is queued after the pair's request and response writes.
type launchOutcomeWrite struct {
	id uuid.UUID
}

// Launch sends a raw HTTP request from a launchpad through the proxy's own
// listener, as bytes on a new connection, so its header case, order and
// whitespace reach the origin as typed. Only the Content-Length value is
// recalculated. It returns the launch id once the launch is accepted. The
// launch id is the UUID of the request/response pair the launch creates.
//
// Malformed raw requests and a missing Host fail at once and create no launch.
// A normal HTTP launch completes once its response is drained. A WebSocket
// launch completes at the handshake, and the client body stays open until the
// peer closes, CloseWebSocket is used, or the proxy shuts down.
func (proxy *Proxy) Launch(raw string, launchpadID string, useHttps bool) (uuid.UUID, error) {
	launchpad, err := uuid.Parse(launchpadID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("parsing launchpad id: %w", err)
	}
	return proxy.LaunchWithOptions(domain.LaunchOptions{
		Raw:         []byte(raw),
		LaunchpadID: launchpad,
		Mode:        domain.LaunchModeNormal,
		UseHTTPS:    useHttps,
	})
}

// LaunchWithOptions starts a launch configured by options and returns the
// launch id once accepted.
func (proxy *Proxy) LaunchWithOptions(options domain.LaunchOptions) (uuid.UUID, error) {
	entry, err := proxy.startLaunch(options)
	if err != nil {
		return uuid.Nil, err
	}
	return entry.launch.ID, nil
}

// LaunchSync starts a launch like Launch and waits for it to reach a terminal
// state, then returns the final launch. When ctx is cancelled first, it
// cancels the launch and returns it once it has ended.
//
// Errors from starting the launch are returned at once, as from Launch.
func (proxy *Proxy) LaunchSync(ctx context.Context, raw string, launchpadID string, useHttps bool) (domain.Launch, error) {
	launchpad, err := uuid.Parse(launchpadID)
	if err != nil {
		return domain.Launch{}, fmt.Errorf("parsing launchpad id: %w", err)
	}
	return proxy.LaunchSyncWithOptions(ctx, domain.LaunchOptions{
		Raw:         []byte(raw),
		LaunchpadID: launchpad,
		Mode:        domain.LaunchModeNormal,
		UseHTTPS:    useHttps,
	})
}

// LaunchSyncWithOptions starts a launch configured by options and waits for it
// to reach a terminal state, cancelling the launch if ctx is cancelled first.
func (proxy *Proxy) LaunchSyncWithOptions(ctx context.Context, options domain.LaunchOptions) (domain.Launch, error) {
	entry, err := proxy.startLaunch(options)
	if err != nil {
		return domain.Launch{}, err
	}
	select {
	case <-entry.done:
	case <-ctx.Done():
		// A launch that finished meanwhile keeps its own outcome.
		_, _ = proxy.CancelLaunch(entry.launch.ID)
		<-entry.done
	}
	return entry.final(), nil
}

// startLaunch accepts a launch, sends it in the background, and returns its
// registry entry, which stays readable after the launch leaves the registry.
func (proxy *Proxy) startLaunch(options domain.LaunchOptions) (*launchEntry, error) {
	if options.LaunchpadID == uuid.Nil {
		return nil, errors.New("parsing launchpad id: launchpad id is required")
	}
	extChain := slices.Clone(options.ExtensionChain)
	if options.ExtensionID != uuid.Nil && !slices.Contains(extChain, options.ExtensionID) {
		extChain = append(extChain, options.ExtensionID)
	}
	if len(extChain) > core.MaxExtensionChainDepth {
		return nil, errExtensionChainDepth
	}
	options.ExtensionChain = extChain
	if options.ExtensionID == uuid.Nil && len(extChain) > 0 {
		options.ExtensionID = extChain[len(extChain)-1]
	}
	mode := options.Mode
	if mode == "" {
		mode = domain.LaunchModeNormal
	}
	if options.ConnectionID != nil && options.Target != nil {
		return nil, fmt.Errorf("%w: connection_id cannot be combined with target", domain.ErrInvalidLaunchTarget)
	}
	switch mode {
	case domain.LaunchModeNormal:
		if options.ReadTimeout != nil {
			return nil, errors.New("read_timeout is only valid for raw launches")
		}
		if options.Target != nil && options.Target.ALPN != nil {
			return nil, fmt.Errorf("%w: alpn is only valid for raw launches", domain.ErrInvalidLaunchALPN)
		}
		if options.ConnectionID != nil {
			if rawhttp.IsHTTP2Text(string(options.Raw)) {
				return proxy.startH2LaunchOnConnection(options)
			}
			return proxy.startNormalConnectionLaunch(options)
		}
	case domain.LaunchModeRaw:
		return proxy.startRawLaunch(options)
	default:
		return nil, fmt.Errorf("unsupported launch mode %q", mode)
	}

	request, err := readRawRequestWithTarget(string(options.Raw), options.UseHTTPS, options.Target)
	if err != nil {
		return nil, err
	}

	var extraMetadata map[string]any
	if options.ExtensionID != uuid.Nil {
		extraMetadata = map[string]any{"marasi_extension_id": options.ExtensionID.String()}
	}
	ctx, entry, err := proxy.registerLaunchedRequest(options.LaunchpadID, request, extraMetadata)
	if err != nil {
		return nil, err
	}

	var internal [][2]string
	headerMetadata := make(map[string]any)
	if marasiws.IsUpgradeRequest(request.view) {
		headerMetadata["websocket.held_by"] = "launchpad"
	}
	if request.target != nil {
		headerMetadata["target"] = request.target.Metadata()
	}
	if options.ExtensionID != uuid.Nil {
		headerMetadata["marasi_extension_id"] = options.ExtensionID.String()
		internal = append(internal, [2]string{extensionIDHeader, options.ExtensionID.String()})
	}
	if formatted := core.FormatExtensionChain(options.ExtensionChain); formatted != "" {
		internal = append(internal, [2]string{core.ExtensionChainHeader, formatted})
	}
	if len(headerMetadata) > 0 {
		encoded, err := json.Marshal(headerMetadata)
		if err != nil {
			proxy.removeLaunch(entry.launch.ID)
			entry.cancel()
			return nil, fmt.Errorf("encoding launch metadata: %w", err)
		}
		internal = append(internal, [2]string{metadataHeader, string(encoded)})
	}
	internal = append(internal, [2]string{launchIDHeader, entry.launch.ID.String()})

	if proxy.OnLaunchStarted != nil {
		proxy.OnLaunchStarted(entry.launch)
	}
	go proxy.runLaunch(ctx, entry.launch.ID, request, internal)
	return entry, nil
}

// registerLaunchedRequest registers a launch of request and records the
// request on its entry, with extra added to its metadata. It returns the
// context the entry's cancel ends.
func (proxy *Proxy) registerLaunchedRequest(launchpadID uuid.UUID, request *rawRequest, extra map[string]any) (context.Context, *launchEntry, error) {
	ctx, cancel := context.WithCancel(context.Background())
	entry, err := proxy.registerLaunch(launchpadID, cancel)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	launched, err := launchedRequest(request, entry.launch, extra)
	if err != nil {
		proxy.removeLaunch(entry.launch.ID)
		cancel()
		return nil, nil, err
	}
	proxy.launchMu.Lock()
	entry.launched = launched
	proxy.launchMu.Unlock()
	return ctx, entry, nil
}

// launchedRequest records a launch's request as it was typed, with its
// Content-Length recalculated and before any internal field is added, under
// the launch id. The request keeps the host it was typed with, whatever
// waypoint extra records.
func launchedRequest(request *rawRequest, launch domain.Launch, extra map[string]any) (*domain.ProxyRequest, error) {
	metadata := make(map[string]any)
	setLaunchMetadata(metadata, launch)
	if request.target != nil {
		metadata["target"] = request.target.Metadata()
	}
	maps.Copy(metadata, extra)
	launched, err := NewProxyRequest(&Pair{
		Request:      request.view,
		requestWire:  request.wire(),
		ID:           launch.ID,
		Metadata:     metadata,
		Timing:       PairTiming{Requested: time.Now()},
		requestState: requestState{pinnedConnection: true},
	})
	if err != nil {
		return nil, fmt.Errorf("recording launched request: %w", err)
	}
	return launched, nil
}

// setLaunchMetadata marks a launch's pair as launched from its launchpad.
func setLaunchMetadata(metadata map[string]any, launch domain.Launch) {
	metadata["launchpad"] = true
	metadata["launchpad_id"] = launch.LaunchpadID
}

// Launches returns the pending launches, oldest first.
func (proxy *Proxy) Launches() []domain.Launch {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	launches := make([]domain.Launch, 0, len(proxy.launches))
	for _, entry := range proxy.launches {
		if !entry.finished {
			launches = append(launches, entry.launch)
		}
	}
	slices.SortFunc(launches, func(a, b domain.Launch) int {
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	return launches
}

// GetLaunch returns a launch by id. A launch is read from the registry until
// its final state is stored, then from the finished launches kept in memory
// (see maxFinishedLaunches), whichever project is open, and after that from
// its stored pair's metadata in the open project, so a launch id stays valid
// for good. It returns domain.ErrLaunchNotFound when the id is none of these.
func (proxy *Proxy) GetLaunch(id uuid.UUID) (domain.Launch, error) {
	proxy.launchMu.Lock()
	entry, ok := proxy.launches[id]
	if ok {
		launch := entry.launch
		if entry.finished {
			launch = entry.final()
		}
		proxy.launchMu.Unlock()
		return launch, nil
	}
	finished, ok := proxy.finishedLaunches[id]
	proxy.launchMu.Unlock()
	if ok {
		return finished, nil
	}
	return proxy.storedLaunch(id)
}

// CancelLaunch cancels a pending launch by cancelling the proxy client's
// request context, and returns the launch as it will end: cancelled.
//
// A launch that has already reached a terminal state is returned with its
// final state and domain.ErrLaunchFinished. An id that names no launch
// returns domain.ErrLaunchNotFound.
func (proxy *Proxy) CancelLaunch(id uuid.UUID) (domain.Launch, error) {
	proxy.launchMu.Lock()
	entry, ok := proxy.launches[id]
	if ok {
		if entry.outcome.Status != "" || entry.interrupted {
			final := entry.final()
			proxy.launchMu.Unlock()
			return final, domain.ErrLaunchFinished
		}
		entry.cancelled = true
		launch := entry.launch
		proxy.launchMu.Unlock()
		entry.cancel()
		launch.Status = domain.LaunchCancelled
		return launch, nil
	}
	finished, ok := proxy.finishedLaunches[id]
	proxy.launchMu.Unlock()
	if ok {
		return finished, domain.ErrLaunchFinished
	}

	stored, err := proxy.storedLaunch(id)
	if err != nil {
		return domain.Launch{}, err
	}
	return stored, domain.ErrLaunchFinished
}

// InterruptLaunches ends every pending launch as failed with reason
// interrupted, because the open project is being switched or the service is
// stopping. It cancels each launch and returns once all of them have ended,
// so their outcomes are written to the project they were launched in, and
// once any Checkpoint hold of theirs has ended, so a held launch does not
// leave the project busy.
//
// A launch already cancelled stays cancelled, and one that already reached a
// terminal state keeps it. Both are still waited for.
func (proxy *Proxy) InterruptLaunches() {
	proxy.launchMu.Lock()
	entries := make([]*launchEntry, 0, len(proxy.launches))
	for _, entry := range proxy.launches {
		if entry.outcome.Status == "" && !entry.cancelled {
			entry.interrupted = true
		}
		entries = append(entries, entry)
	}
	proxy.launchMu.Unlock()

	for _, entry := range entries {
		entry.cancel()
	}
	ids := make([]uuid.UUID, len(entries))
	for i, entry := range entries {
		<-entry.done
		ids[i] = entry.launch.ID
	}
	// The launch ends when its proxy client gives up, but its hold ends only
	// once the proxy sees the client's connection close.
	proxy.waitHTTPHoldsEnded(ids)
}

// final returns the launch's terminal state. A cancel wins over everything,
// an interruption wins over failures it caused, and a failure the pipeline
// recorded wins over the proxy client's outcome.
// It must be called with launchMu held, or after the entry left the registry.
func (entry *launchEntry) final() domain.Launch {
	final := entry.outcome
	final.ID, final.LaunchpadID = entry.launch.ID, entry.launch.LaunchpadID
	switch {
	case entry.cancelled:
		final.Status, final.Reason = domain.LaunchCancelled, ""
	case entry.interrupted:
		final.Status, final.Reason = domain.LaunchFailed, domain.LaunchReasonInterrupted
	case entry.failReason != "":
		final.Status, final.Reason = domain.LaunchFailed, entry.failReason
	}
	return final
}

// storedLaunch reads a finished launch from its stored pair's metadata.
// It returns domain.ErrLaunchNotFound when the pair is missing or did not
// come from a finished launch.
func (proxy *Proxy) storedLaunch(id uuid.UUID) (domain.Launch, error) {
	if proxy.TrafficRepo == nil {
		return domain.Launch{}, domain.ErrLaunchNotFound
	}
	metadata, err := proxy.TrafficRepo.GetMetadata(id)
	if err != nil {
		return domain.Launch{}, domain.ErrLaunchNotFound
	}
	outcome, ok := metadata["launch"].(map[string]any)
	if !ok {
		return domain.Launch{}, domain.ErrLaunchNotFound
	}
	status, _ := outcome["status"].(string)
	if status == "" {
		return domain.Launch{}, domain.ErrLaunchNotFound
	}
	reason, _ := outcome["reason"].(string)
	launchpadID, _ := metadata["launchpad_id"].(string)
	launchpad, _ := uuid.Parse(launchpadID)
	return domain.Launch{ID: id, LaunchpadID: launchpad, Status: domain.LaunchStatus(status), Reason: domain.LaunchReason(reason)}, nil
}

// registerLaunch adds a pending launch under an id the registry does not already hold.
func (proxy *Proxy) registerLaunch(launchpadID uuid.UUID, cancel context.CancelFunc) (*launchEntry, error) {
	newID := proxy.newLaunchID
	if newID == nil {
		newID = uuid.NewV7
	}
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	if proxy.launches == nil {
		proxy.launches = make(map[uuid.UUID]*launchEntry)
	}
	for {
		id, err := newID()
		if err != nil {
			return nil, fmt.Errorf("generating launch id: %w", err)
		}
		if _, held := proxy.launches[id]; held {
			continue
		}
		entry := &launchEntry{
			launch: domain.Launch{ID: id, LaunchpadID: launchpadID, Status: domain.LaunchPending},
			cancel: cancel,
			done:   make(chan struct{}),
		}
		proxy.launches[id] = entry
		return entry, nil
	}
}

// removeLaunch takes a launch out of the registry.
func (proxy *Proxy) removeLaunch(id uuid.UUID) {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	delete(proxy.launches, id)
}

// retireLaunch moves a finished launch from the registry to the finished
// launches kept in memory, in one step so it is never unreadable in between.
// Only the most recently finished launches are kept.
func (proxy *Proxy) retireLaunch(final domain.Launch) {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	delete(proxy.launches, final.ID)
	if proxy.finishedLaunches == nil {
		proxy.finishedLaunches = make(map[uuid.UUID]domain.Launch)
	}
	if _, kept := proxy.finishedLaunches[final.ID]; kept {
		proxy.finishedOrder = slices.DeleteFunc(proxy.finishedOrder, func(id uuid.UUID) bool { return id == final.ID })
	}
	proxy.finishedLaunches[final.ID] = final
	proxy.finishedOrder = append(proxy.finishedOrder, final.ID)
	limit := proxy.finishedLaunchLimit
	if limit <= 0 {
		limit = maxFinishedLaunches
	}
	for len(proxy.finishedOrder) > limit {
		delete(proxy.finishedLaunches, proxy.finishedOrder[0])
		proxy.finishedOrder = proxy.finishedOrder[1:]
	}
}

// claimLaunch marks a pending launch as used by the request pipeline.
// Only the first claim of an id succeeds.
func (proxy *Proxy) claimLaunch(id uuid.UUID) (domain.Launch, launchClaim) {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	entry, ok := proxy.launches[id]
	if !ok {
		return domain.Launch{}, launchUnknown
	}
	if entry.claimed {
		return entry.launch, launchAlreadyClaimed
	}
	entry.claimed = true
	return entry.launch, launchClaimed
}

// launchIs reports whether id is in the registry and its entry is in the given state.
func (proxy *Proxy) launchIs(id uuid.UUID, state func(*launchEntry) bool) bool {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	entry, ok := proxy.launches[id]
	return ok && state(entry)
}

// isLaunch reports whether pair is a launch: claimed by the pipeline, or
// naming a launch that waits for its claim, as it does before Setup runs.
func (proxy *Proxy) isLaunch(pair *Pair) bool {
	if pair.LaunchpadID != uuid.Nil {
		return true
	}
	id := pair.requestedLaunch
	return id != uuid.Nil && proxy.launchIs(id, func(entry *launchEntry) bool { return !entry.claimed })
}

// isLaunchInterrupted reports whether launch id was ended by InterruptLaunches
// (project switch or service stop) rather than an explicit user cancel.
func (proxy *Proxy) isLaunchInterrupted(id uuid.UUID) bool {
	return proxy.launchIs(id, func(entry *launchEntry) bool { return entry.interrupted })
}

// recordLaunchFailure records why the pipeline failed a claimed launch.
// It does nothing for ordinary traffic. The first recorded reason stands.
func (proxy *Proxy) recordLaunchFailure(id uuid.UUID, reason domain.LaunchReason) {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	entry, ok := proxy.launches[id]
	if !ok || !entry.claimed || entry.finished || entry.failReason != "" {
		return
	}
	entry.failReason = reason
	if reason == domain.LaunchReasonDuplicateID {
		entry.duplicate = true
	}
}

// recordLaunchDropped records that the pipeline dropped a launch.
// A launch dropped before Setup claims it, as by Marasi's own pages or the
// loop check, is claimed here. A second claim of a launch was refused by Setup, so it cannot
// claim the launch again here and cannot fail the launch it named.
func (proxy *Proxy) recordLaunchDropped(pair *Pair) {
	id := pair.ID
	if id == uuid.Nil {
		launchID := pair.requestedLaunch
		if launchID == uuid.Nil {
			return
		}
		if _, claim := proxy.claimLaunch(launchID); claim != launchClaimed {
			return
		}
		id = launchID
	}
	proxy.recordLaunchFailure(id, domain.LaunchReasonDropped)
}

// runLaunch sends a launch on a connection of its own and reports how it
// ended. The connection is closed when the launch ends, so a launch is never
// retried on a reused connection.
func (proxy *Proxy) runLaunch(ctx context.Context, id uuid.UUID, request *rawRequest, internal [][2]string) {
	res, err := proxy.sendRaw(ctx, request, internal)
	if err != nil {
		log.Printf("launch %s : %v", id, err)
		proxy.endLaunch(id, domain.LaunchFailed, domain.LaunchReasonNetworkError)
		return
	}
	if res.upgrade != nil {
		proxy.holdLaunchpadWebSocket(res.upgrade)
	}
	proxy.endLaunch(id, domain.LaunchCompleted, "")
}

// settleLaunchCompleted fixes a pending launch's outcome as completed before
// it ends, so a cancel that comes later gets domain.ErrLaunchFinished. It
// reports false, and changes nothing, when a cancel or an interruption came first.
func (proxy *Proxy) settleLaunchCompleted(id uuid.UUID) bool {
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	entry, ok := proxy.launches[id]
	if !ok || entry.cancelled || entry.interrupted {
		return false
	}
	entry.outcome = domain.Launch{ID: id, LaunchpadID: entry.launch.LaunchpadID, Status: domain.LaunchCompleted}
	return true
}

// endLaunch records the proxy client's outcome and finishes the launch.
// When the database writer runs, the launch finishes from the writer so its
// metadata update follows the pair's own writes.
func (proxy *Proxy) endLaunch(id uuid.UUID, status domain.LaunchStatus, reason domain.LaunchReason) {
	proxy.launchMu.Lock()
	entry, ok := proxy.launches[id]
	if ok {
		entry.outcome = domain.Launch{ID: id, LaunchpadID: entry.launch.LaunchpadID, Status: status, Reason: reason}
	}
	proxy.launchMu.Unlock()
	if !ok {
		return
	}
	if proxy.dbWriterStarted.Load() && proxy.DBWriteChannel != nil {
		if proxy.queueDBWrite(&launchOutcomeWrite{id: id}) {
			return
		}
	}
	proxy.finishLaunch(id)
}

// finishLaunch fixes a launch's terminal state, records it in the pair's
// metadata, and reports it. The launch stays in the registry, readable as
// finished, until its state is stored, so it is never unreadable in between.
func (proxy *Proxy) finishLaunch(id uuid.UUID) {
	proxy.launchMu.Lock()
	entry, ok := proxy.launches[id]
	var final domain.Launch
	if ok {
		entry.finished = true
		final = entry.final()
	}
	proxy.launchMu.Unlock()
	if !ok {
		return
	}

	if !entry.duplicate {
		proxy.storeLaunchedRequest(entry)
		if err := proxy.applyLaunchOutcome(final, entry.extraMetadata); err != nil {
			log.Printf("recording launch %s outcome : %v", id, err)
		}
	}
	proxy.retireLaunch(final)
	entry.cancel()
	close(entry.done)
	if proxy.OnLaunchFinished != nil {
		proxy.OnLaunchFinished(final)
	}
}

// storeLaunchedRequest stores the request as launched when the launch ended
// before the pipeline wrote its pair, so every launch leaves its request in its launchpad.
// The pair of a pending launch cannot be deleted (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md), so a pair found
// here is the launch's own.
func (proxy *Proxy) storeLaunchedRequest(entry *launchEntry) {
	if proxy.TrafficRepo == nil || entry.launched == nil {
		return
	}
	if _, err := proxy.TrafficRepo.GetMetadata(entry.launch.ID); err == nil {
		return
	}
	proxy.writeRequest(entry.launched)
}

// setLaunchExtraMetadata records additional metadata fields on a pending launch
// to be merged into the stored pair when the launch finishes, even when no
// response row is stored.
func (proxy *Proxy) setLaunchExtraMetadata(id uuid.UUID, extra map[string]any) {
	if len(extra) == 0 {
		return
	}
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	entry, ok := proxy.launches[id]
	if !ok || entry.finished {
		return
	}
	if entry.extraMetadata == nil {
		entry.extraMetadata = make(map[string]any, len(extra))
	}
	for k, v := range extra {
		entry.extraMetadata[k] = v
	}
}

// applyLaunchOutcome merges the launch's terminal state and any extra metadata
// into its pair's metadata. A launch whose pair was never stored has nothing to update.
func (proxy *Proxy) applyLaunchOutcome(launch domain.Launch, extra map[string]any) error {
	if proxy.TrafficRepo == nil {
		return nil
	}
	metadata, err := proxy.TrafficRepo.GetMetadata(launch.ID)
	if err != nil {
		return nil
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	for k, v := range extra {
		metadata[k] = v
	}
	outcome := map[string]any{"status": string(launch.Status)}
	if launch.Reason != "" {
		outcome["reason"] = launch.Reason
	}
	metadata["launch"] = outcome
	return proxy.TrafficRepo.UpdateMetadata(metadata, launch.ID)
}

// roundTripFailed records a round trip that got no response from the origin:
// a launch finishes failed, and an upstream proxy failure is logged. The
// engine calls it before answering with a proxy error response.
func (proxy *Proxy) roundTripFailed(req *http.Request, err error) {
	if id, ok := core.RequestIDFromContext(req.Context()); ok {
		proxy.recordLaunchFailure(id, domain.LaunchReasonUpstreamError)
	}
	var routeErr *UpstreamProxyError
	if errors.As(err, &routeErr) {
		proxy.logUpstreamProxyFailure(req, routeErr)
	}
}

// logUpstreamProxyFailure writes one ERROR proxy log naming req's pair, the
// upstream proxy and the cause. Nothing in it holds credentials.
func (proxy *Proxy) logUpstreamProxyFailure(req *http.Request, routeErr *UpstreamProxyError) {
	message := fmt.Sprintf("%s (request %s %s)", routeErr.Error(), req.Method, req.URL.Redacted())
	options := append(requestLogOptions(req), core.LogWithContext(map[string]any{
		"upstream_proxy": routeErr.Name,
		"address":        routeErr.Address,
		"cause":          string(routeErr.Failure),
	}))
	if err := proxy.WriteLog("ERROR", message, options...); err != nil {
		log.Printf("writing upstream proxy failure log: %v", err)
	}
}

// holdLaunchpadWebSocket keeps a Launchpad WebSocket response body alive and drains it.
func (proxy *Proxy) holdLaunchpadWebSocket(body io.ReadCloser) {
	if body == nil {
		return
	}

	proxy.launchpadWSMu.Lock()
	if proxy.launchpadWS == nil {
		proxy.launchpadWS = make(map[io.Closer]struct{})
	}
	proxy.launchpadWS[body] = struct{}{}
	proxy.launchpadWSMu.Unlock()

	go func() {
		defer func() {
			proxy.launchpadWSMu.Lock()
			delete(proxy.launchpadWS, body)
			proxy.launchpadWSMu.Unlock()
			_ = body.Close()
		}()
		_, _ = io.Copy(io.Discard, body)
	}()
}

// closeLaunchpadWebSockets closes every held Launchpad WebSocket response body.
func (proxy *Proxy) closeLaunchpadWebSockets() {
	proxy.launchpadWSMu.Lock()
	bodies := make([]io.Closer, 0, len(proxy.launchpadWS))
	for body := range proxy.launchpadWS {
		bodies = append(bodies, body)
	}
	proxy.launchpadWS = make(map[io.Closer]struct{})
	proxy.launchpadWSMu.Unlock()

	for _, body := range bodies {
		_ = body.Close()
	}
}
