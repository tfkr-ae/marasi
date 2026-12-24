package marasi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// Launch connections are explicit in-memory routed origin handles owned by the
// service instance for the open project, global across launchpads, that fail
// closed on busy, closed, cancelled, interrupted, or route-swapped states
// (docs/adr/2026-12-24-launch-connections-are-explicit-global-handles-that-fail-closed.md).

// maxClosedLaunchConnections bounds how many recently closed launch connections
// the proxy keeps in memory so clients can inspect why a connection closed.
const maxClosedLaunchConnections = 1024

// errLaunchConnectionRouteSwapped is returned when the upstream proxy route
// changed while a launch connection was being dialed.
var errLaunchConnectionRouteSwapped = errors.New("upstream proxy route changed while opening launch connection")

// errLaunchConnectionInterrupted is returned when a project switch or service
// shutdown interrupted a launch connection while it was being dialed.
var errLaunchConnectionInterrupted = errors.New("launch connection interrupted while opening")

// errLaunchConnectionRedirected is returned when a Lua hook, Go modifier,
// Checkpoint edit, or absolute-form request tries to redirect a normal launch
// away from its pinned launch connection.
var errLaunchConnectionRedirected = errors.New("launch connection refused redirect away from pinned origin")

// negotiatedALPNMetadataKey is the metadata field that names the protocol the
// origin chose for a pair launched with a launch target's ALPN list, empty when
// it chose none. Any other pair has no such field.
const negotiatedALPNMetadataKey = "negotiated_alpn"

// negotiatedALPN is the protocol the origin chose on conn from target's ALPN
// list, empty when it chose none, and nil when target has no list.
func negotiatedALPN(target domain.LaunchTarget, conn *routedConn) *string {
	if target.ALPN == nil {
		return nil
	}
	protocol := conn.protocol()
	return &protocol
}

// carriesHTTP1 fails with ErrLaunchConnectionProtocolMismatch when the origin
// chose a protocol other than HTTP/1.x from the connection's ALPN list, since a
// normal launch would write HTTP/1.1 into it. An origin that chose none is
// taken to speak HTTP/1.1, as TLS without ALPN always was.
func (lc *launchConnection) carriesHTTP1() error {
	if lc.meta.NegotiatedALPN == nil {
		return nil
	}
	switch protocol := *lc.meta.NegotiatedALPN; protocol {
	case "", domain.ProtocolHTTP1, "http/1.0":
		return nil
	default:
		return fmt.Errorf("%w: the origin chose %q, which carries raw launches only", domain.ErrLaunchConnectionProtocolMismatch, protocol)
	}
}

type pinnedLaunchKey struct{}

// pinnedLaunchMeta carries trusted launch identity and connection metadata on
// an in-memory pipe pinned to a launch connection, bypassing header smuggling
// so user-supplied Proxy-Authorization or X-Marasi-Metadata headers cannot
// interfere with internal launch auth or reachability.
type pinnedLaunchMeta struct {
	launchID uuid.UUID
	metadata map[string]any
	// webSocket is set before the 101 is written when the WebSocket relay
	// takes the connection over. Any other upgrade leaves it false.
	webSocket bool
}

func withPinnedLaunch(ctx context.Context, meta *pinnedLaunchMeta) context.Context {
	return context.WithValue(ctx, pinnedLaunchKey{}, meta)
}

func pinnedLaunchFromContext(ctx context.Context) (*pinnedLaunchMeta, bool) {
	meta, ok := ctx.Value(pinnedLaunchKey{}).(*pinnedLaunchMeta)
	return meta, ok && meta != nil
}

// launchConnectionClosePlan holds the resources captured while transitioning a
// launchConnection to closed under lc.mu so socket closing and callbacks run
// after locks are released.
type launchConnectionClosePlan struct {
	record    domain.LaunchConnection
	watchDone chan struct{}
	conn      *routedConn
	h2Origin  *h2Origin
	retired   bool
}

// launchConnection is a live, in-memory routed origin connection owned by the
// proxy for the open project and shared across launchpads.
type launchConnection struct {
	proxy *Proxy

	meta             domain.LaunchConnection
	dialAddr         string
	waypointOriginal string
	waypointOverride string
	route            *Route

	// Underlying transport for default TCP/TLS launch connections (Protocol == "").
	conn *routedConn
	br   *bufio.Reader
	bw   *bufio.Writer

	// Underlying transport for HTTP/2 launch connections (Protocol == "h2").
	h2Origin         *h2Origin
	activeH2         *h2Conn
	h2Opening        bool
	h2GoAwayReceived bool
	h2OriginEnded    bool

	mu                sync.Mutex
	closed            bool
	busy              bool
	retireAfterLaunch bool
	watchDone         chan struct{}
	watchStopping     bool
}

// OpenLaunchConnection validates options, enforces loop prevention and
// waypoints, dials the origin immediately through proxy.dialOrigin, registers
// the live connection, starts its idle origin-close watcher, and emits
// OnLaunchConnectionOpened.
func (proxy *Proxy) OpenLaunchConnection(ctx context.Context, options domain.LaunchConnectionOptions) (domain.LaunchConnection, error) {
	normalized, err := options.Normalize()
	if err != nil {
		return domain.LaunchConnection{}, err
	}

	target := normalized.Target
	origHostPort := target.HostPort()
	dialAddr := origHostPort
	var wpOrig, wpOver string
	if override, ok := proxy.waypointOverride(origHostPort); ok {
		wpOrig = origHostPort
		wpOver = override
		dialAddr = override
	}

	if proxy.targetsListenerHostPort(target.Host, strconv.Itoa(target.Port)) {
		return domain.LaunchConnection{}, errLoop
	}
	if dialHost, dialPort, splitErr := net.SplitHostPort(dialAddr); splitErr == nil {
		if proxy.targetsListenerHostPort(dialHost, dialPort) {
			return domain.LaunchConnection{}, errLoop
		}
	}

	id, err := uuid.NewV7()
	if err != nil {
		return domain.LaunchConnection{}, fmt.Errorf("generating launch connection id: %w", err)
	}
	name := normalized.Name
	if name == "" {
		name = id.String()
	}

	proxy.launchConnMu.Lock()
	if proxy.launchConnClosing {
		proxy.launchConnMu.Unlock()
		return domain.LaunchConnection{}, errLaunchConnectionInterrupted
	}
	gen := proxy.launchConnGen
	proxy.launchConnMu.Unlock()

	if normalized.Protocol == domain.LaunchConnectionProtocolH2 {
		return proxy.openH2LaunchConnection(ctx, gen, id, name, target, dialAddr, wpOrig, wpOver)
	}

	conn, err := proxy.dialOrigin(withLaunchTarget(ctx, target), target.Scheme(), dialAddr)
	if err != nil {
		return domain.LaunchConnection{}, err
	}

	now := time.Now().UTC()
	lc := &launchConnection{
		proxy: proxy,
		meta: domain.LaunchConnection{
			ID:             id,
			Name:           name,
			Target:         target,
			Protocol:       normalized.Protocol,
			NegotiatedALPN: negotiatedALPN(target, conn),
			State:          domain.LaunchConnectionOpen,
			OpenedAt:       now,
		},
		dialAddr:         dialAddr,
		waypointOriginal: wpOrig,
		waypointOverride: wpOver,
		route:            conn.route,
		conn:             conn,
		br:               bufio.NewReader(conn),
		bw:               bufio.NewWriter(conn),
	}

	proxy.launchConnMu.Lock()
	if proxy.launchConnClosing || proxy.launchConnGen != gen {
		proxy.launchConnMu.Unlock()
		_ = conn.Close()
		return domain.LaunchConnection{}, errLaunchConnectionInterrupted
	}
	if current := proxy.CurrentRoute(); current != nil && conn.route != current {
		proxy.launchConnMu.Unlock()
		_ = conn.Close()
		return domain.LaunchConnection{}, errLaunchConnectionRouteSwapped
	}
	if proxy.launchConns == nil {
		proxy.launchConns = make(map[uuid.UUID]*launchConnection)
	}
	proxy.launchConns[id] = lc
	lc.mu.Lock()
	lc.startWatchLocked()
	opened := lc.meta
	lc.mu.Unlock()
	proxy.launchConnMu.Unlock()

	if proxy.OnLaunchConnectionOpened != nil {
		proxy.OnLaunchConnectionOpened(opened)
	}
	return opened, nil
}

// LaunchConnections returns all currently open launch connections, oldest first.
func (proxy *Proxy) LaunchConnections() []domain.LaunchConnection {
	proxy.launchConnMu.Lock()
	defer proxy.launchConnMu.Unlock()

	items := make([]domain.LaunchConnection, 0, len(proxy.launchConns))
	for _, lc := range proxy.launchConns {
		snap := lc.snapshot()
		if snap.State == domain.LaunchConnectionClosed {
			continue
		}
		items = append(items, snap)
	}
	slices.SortFunc(items, func(a, b domain.LaunchConnection) int {
		if cmp := a.OpenedAt.Compare(b.OpenedAt); cmp != 0 {
			return cmp
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	return items
}

// GetLaunchConnection returns an open launch connection or a recently closed
// one from the bounded in-memory closed history, or ErrLaunchConnectionNotFound.
func (proxy *Proxy) GetLaunchConnection(id uuid.UUID) (domain.LaunchConnection, error) {
	proxy.launchConnMu.Lock()
	if lc, ok := proxy.launchConns[id]; ok {
		proxy.launchConnMu.Unlock()
		return lc.snapshot(), nil
	}
	if closed, ok := proxy.closedLaunchConns[id]; ok {
		proxy.launchConnMu.Unlock()
		return closed, nil
	}
	proxy.launchConnMu.Unlock()
	return domain.LaunchConnection{}, domain.ErrLaunchConnectionNotFound
}

// CloseLaunchConnection explicitly closes an open launch connection with
// reason "user". If it is already closed, it returns the closed record with
// domain.ErrLaunchConnectionClosed. If unknown, it returns
// domain.ErrLaunchConnectionNotFound.
func (proxy *Proxy) CloseLaunchConnection(id uuid.UUID) (domain.LaunchConnection, error) {
	proxy.launchConnMu.Lock()
	lc, ok := proxy.launchConns[id]
	if !ok {
		closed, wasClosed := proxy.closedLaunchConns[id]
		proxy.launchConnMu.Unlock()
		if wasClosed {
			return closed, domain.ErrLaunchConnectionClosed
		}
		return domain.LaunchConnection{}, domain.ErrLaunchConnectionNotFound
	}
	proxy.launchConnMu.Unlock()

	record, transitioned := lc.close(domain.LaunchConnectionReasonUser, true)
	if !transitioned {
		return record, domain.ErrLaunchConnectionClosed
	}
	return record, nil
}

// CloseLaunchConnections closes every currently open launch connection with
// the given reason (used on project switch and service stop) in deterministic
// oldest-first order, and advances launchConnGen so in-flight dials cannot
// register afterwards.
func (proxy *Proxy) CloseLaunchConnections(reason domain.LaunchConnectionCloseReason) {
	type pendingClose struct {
		lc   *launchConnection
		plan launchConnectionClosePlan
	}

	proxy.launchConnMu.Lock()
	proxy.launchConnGen++
	conns := make([]*launchConnection, 0, len(proxy.launchConns))
	for _, lc := range proxy.launchConns {
		conns = append(conns, lc)
	}
	sortLaunchConnections(conns)

	toClose := make([]pendingClose, 0, len(conns))
	for _, lc := range conns {
		lc.mu.Lock()
		plan, transitioned := lc.markClosedLocked(reason)
		lc.mu.Unlock()
		if transitioned {
			proxy.retireLaunchConnectionLocked(plan.record)
			plan.retired = true
			toClose = append(toClose, pendingClose{lc: lc, plan: plan})
		}
	}
	proxy.launchConnMu.Unlock()

	for _, item := range toClose {
		item.lc.finishClose(item.plan, true)
	}
}

// launchConnectionsRouteSwapped closes idle connections on an old route
// immediately with reason "route_swapped" in oldest-first order and marks busy
// ones to retire once their in-flight launch finishes.
func (proxy *Proxy) launchConnectionsRouteSwapped(newRoute *Route) {
	type pendingClose struct {
		lc   *launchConnection
		plan launchConnectionClosePlan
	}

	proxy.launchConnMu.Lock()
	conns := make([]*launchConnection, 0, len(proxy.launchConns))
	for _, lc := range proxy.launchConns {
		if lc.route != newRoute {
			conns = append(conns, lc)
		}
	}
	sortLaunchConnections(conns)

	var toClose []pendingClose
	for _, lc := range conns {
		lc.mu.Lock()
		if lc.closed {
			lc.mu.Unlock()
			continue
		}
		if lc.busy {
			lc.retireAfterLaunch = true
			lc.mu.Unlock()
			continue
		}
		plan, transitioned := lc.markClosedLocked(domain.LaunchConnectionReasonRouteSwapped)
		lc.mu.Unlock()
		if transitioned {
			proxy.retireLaunchConnectionLocked(plan.record)
			plan.retired = true
			toClose = append(toClose, pendingClose{lc: lc, plan: plan})
		}
	}
	proxy.launchConnMu.Unlock()

	for _, item := range toClose {
		item.lc.finishClose(item.plan, true)
	}
}

// sortLaunchConnections orders conns oldest-first by (OpenedAt, ID).
// Both fields are immutable once constructed.
func sortLaunchConnections(conns []*launchConnection) {
	slices.SortFunc(conns, func(a, b *launchConnection) int {
		if cmp := a.meta.OpenedAt.Compare(b.meta.OpenedAt); cmp != 0 {
			return cmp
		}
		return bytes.Compare(a.meta.ID[:], b.meta.ID[:])
	})
}

// launchCancelConnReason maps a cancelled launch on a launch connection to the
// connection's close reason: "interrupted" for project switch or service stop,
// and "cancelled" for an explicit cancel.
func (proxy *Proxy) launchCancelConnReason(id uuid.UUID) domain.LaunchConnectionCloseReason {
	if proxy.isLaunchInterrupted(id) {
		return domain.LaunchConnectionReasonInterrupted
	}
	return domain.LaunchConnectionReasonCancelled
}

// acquireLaunchConnection resolves any pending route change, looks up id,
// verifies protocol compatibility, and borrows the connection exclusively for
// one launch. It pauses the idle watcher before returning.
func (proxy *Proxy) acquireLaunchConnection(id uuid.UUID, expectedProtocol domain.LaunchConnectionProtocol) (*launchConnection, error) {
	// Resolve route before taking launchConnMu so edits to marasi_config.yaml
	// retire old-route connections before a launch can borrow one.
	proxy.resolveRoute()

	proxy.launchConnMu.Lock()
	lc, ok := proxy.launchConns[id]
	if !ok {
		_, wasClosed := proxy.closedLaunchConns[id]
		proxy.launchConnMu.Unlock()
		if wasClosed {
			return nil, domain.ErrLaunchConnectionClosed
		}
		return nil, domain.ErrLaunchConnectionNotFound
	}
	proxy.launchConnMu.Unlock()

	if lc.meta.Protocol != expectedProtocol {
		return nil, domain.ErrLaunchConnectionProtocolMismatch
	}
	if err := lc.acquire(); err != nil {
		return nil, err
	}
	return lc, nil
}

// acquire marks lc busy and pauses its idle origin-close watcher so the caller
// owns lc.conn, lc.br, and lc.bw exclusively until release.
func (lc *launchConnection) acquire() error {
	lc.mu.Lock()
	if lc.closed {
		lc.mu.Unlock()
		return domain.ErrLaunchConnectionClosed
	}
	if lc.busy {
		lc.mu.Unlock()
		return domain.ErrLaunchConnectionBusy
	}
	if current := lc.proxy.CurrentRoute(); lc.retireAfterLaunch || (current != nil && lc.route != current) {
		plan, transitioned := lc.markClosedLocked(domain.LaunchConnectionReasonRouteSwapped)
		lc.mu.Unlock()
		if transitioned {
			lc.finishClose(plan, true)
		}
		return domain.ErrLaunchConnectionClosed
	}
	lc.busy = true
	watchDone := lc.watchDone
	if watchDone != nil {
		lc.watchStopping = true
	}
	lc.mu.Unlock()

	if watchDone != nil {
		_ = lc.conn.SetReadDeadline(aLongTimeAgo)
		<-watchDone
		_ = lc.conn.SetReadDeadline(time.Time{})
	}

	lc.mu.Lock()
	lc.watchStopping = false
	if lc.closed {
		lc.busy = false
		lc.mu.Unlock()
		return domain.ErrLaunchConnectionClosed
	}
	if current := lc.proxy.CurrentRoute(); lc.retireAfterLaunch || (current != nil && lc.route != current) {
		lc.busy = false
		plan, transitioned := lc.markClosedLocked(domain.LaunchConnectionReasonRouteSwapped)
		lc.mu.Unlock()
		if transitioned {
			lc.finishClose(plan, false)
		}
		return domain.ErrLaunchConnectionClosed
	}
	lc.mu.Unlock()
	return nil
}

// release returns lc to the idle state after a launch finishes, or atomically
// closes it if closeReason is non-empty, the origin ended, or a route swap
// retired it while busy.
func (lc *launchConnection) release(closeReason domain.LaunchConnectionCloseReason) {
	lc.mu.Lock()
	lc.busy = false
	if lc.closed {
		lc.mu.Unlock()
		return
	}
	var reason domain.LaunchConnectionCloseReason
	switch {
	case closeReason != "":
		reason = closeReason
	case lc.h2GoAwayReceived || lc.h2OriginEnded:
		reason = domain.LaunchConnectionReasonOriginClosed
	case lc.retireAfterLaunch || (lc.proxy.CurrentRoute() != nil && lc.route != lc.proxy.CurrentRoute()):
		reason = domain.LaunchConnectionReasonRouteSwapped
	}
	if reason != "" {
		plan, transitioned := lc.markClosedLocked(reason)
		lc.mu.Unlock()
		if transitioned {
			lc.finishClose(plan, false)
		}
		return
	}
	lc.startWatchLocked()
	lc.mu.Unlock()
}

// detachAndClose atomically detaches lc.conn (for a 101 Switching Protocols
// upgrade whose socket now belongs to the upgrade handler) and transitions lc
// to closed under lc.mu without closing the detached socket.
func (lc *launchConnection) detachAndClose(reason domain.LaunchConnectionCloseReason) {
	lc.mu.Lock()
	lc.conn = nil
	lc.busy = false
	plan, transitioned := lc.markClosedLocked(reason)
	lc.mu.Unlock()
	if transitioned {
		lc.finishClose(plan, false)
	}
}

// startWatchLocked starts the idle origin-close watcher when no unread bytes
// are already buffered in lc.br. Calling Peek(1) detects an immediate origin
// close (EOF/reset) without consuming unsolicited or delayed bytes; if bytes
// arrive while idle, the watcher exits leaving them intact in lc.br.
// Caller must hold lc.mu.
func (lc *launchConnection) startWatchLocked() {
	if lc.closed || lc.busy || lc.h2Origin != nil || lc.conn == nil || lc.br == nil || lc.watchDone != nil {
		return
	}
	if lc.br.Buffered() > 0 {
		return
	}
	done := make(chan struct{})
	lc.watchDone = done
	go lc.watchLoop(done)
}

func (lc *launchConnection) watchLoop(done chan struct{}) {
	defer close(done)
	_, err := lc.br.Peek(1)
	if err == nil {
		// Unsolicited or delayed bytes arrived while idle. Keep them buffered
		// in lc.br for the next launch without closing the connection.
		lc.mu.Lock()
		if lc.watchDone == done {
			lc.watchDone = nil
		}
		lc.mu.Unlock()
		return
	}
	lc.mu.Lock()
	stopping := lc.watchStopping
	alreadyClosed := lc.closed
	if lc.watchDone == done {
		lc.watchDone = nil
	}
	lc.mu.Unlock()
	if alreadyClosed || (stopping && isNetTimeout(err)) {
		return
	}
	lc.close(domain.LaunchConnectionReasonOriginClosed, false)
}

// markClosedLocked transitions lc to closed under lc.mu and returns the plan
// needed to finish closing outside the lock. Caller must hold lc.mu.
func (lc *launchConnection) markClosedLocked(reason domain.LaunchConnectionCloseReason) (launchConnectionClosePlan, bool) {
	if lc.closed {
		return launchConnectionClosePlan{record: lc.meta}, false
	}
	lc.closed = true
	now := time.Now().UTC()
	lc.meta.State = domain.LaunchConnectionClosed
	lc.meta.Reason = reason
	lc.meta.ClosedAt = &now
	return launchConnectionClosePlan{
		record:    lc.meta,
		watchDone: lc.watchDone,
		conn:      lc.conn,
		h2Origin:  lc.h2Origin,
	}, true
}

// finishClose closes the underlying transport, optionally waits for the idle
// watcher, retires the record into closed history if not already retired, and
// emits OnLaunchConnectionClosed. Caller must not hold lc.mu or launchConnMu.
func (lc *launchConnection) finishClose(plan launchConnectionClosePlan, waitWatch bool) {
	if plan.h2Origin != nil {
		plan.h2Origin.close()
	} else if plan.conn != nil {
		_ = plan.conn.Close()
	}
	if waitWatch && plan.watchDone != nil {
		<-plan.watchDone
	}
	if !plan.retired {
		lc.proxy.retireLaunchConnection(plan.record)
	}
	if lc.proxy.OnLaunchConnectionClosed != nil {
		lc.proxy.OnLaunchConnectionClosed(plan.record)
	}
}

// close transitions lc to closed exactly once, closes the underlying socket,
// moves the record to the proxy's bounded closed history, and emits
// OnLaunchConnectionClosed. It returns the closed record and whether this call
// performed the transition.
func (lc *launchConnection) close(reason domain.LaunchConnectionCloseReason, waitWatch bool) (domain.LaunchConnection, bool) {
	lc.mu.Lock()
	plan, transitioned := lc.markClosedLocked(reason)
	lc.mu.Unlock()
	if !transitioned {
		return plan.record, false
	}
	lc.finishClose(plan, waitWatch)
	return plan.record, true
}

func (proxy *Proxy) retireLaunchConnection(record domain.LaunchConnection) {
	proxy.launchConnMu.Lock()
	defer proxy.launchConnMu.Unlock()
	proxy.retireLaunchConnectionLocked(record)
}

func (proxy *Proxy) retireLaunchConnectionLocked(record domain.LaunchConnection) {
	delete(proxy.launchConns, record.ID)
	if proxy.closedLaunchConns == nil {
		proxy.closedLaunchConns = make(map[uuid.UUID]domain.LaunchConnection)
	}
	if _, kept := proxy.closedLaunchConns[record.ID]; kept {
		proxy.closedLaunchConnOrder = slices.DeleteFunc(proxy.closedLaunchConnOrder, func(id uuid.UUID) bool {
			return id == record.ID
		})
	}
	proxy.closedLaunchConns[record.ID] = record
	proxy.closedLaunchConnOrder = append(proxy.closedLaunchConnOrder, record.ID)
	limit := proxy.closedLaunchConnLimit
	if limit <= 0 {
		limit = maxClosedLaunchConnections
	}
	for len(proxy.closedLaunchConnOrder) > limit {
		delete(proxy.closedLaunchConns, proxy.closedLaunchConnOrder[0])
		proxy.closedLaunchConnOrder = proxy.closedLaunchConnOrder[1:]
	}
}

func (lc *launchConnection) snapshot() domain.LaunchConnection {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return lc.meta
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
	if lc.meta.NegotiatedALPN != nil {
		meta[negotiatedALPNMetadataKey] = *lc.meta.NegotiatedALPN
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

// recordMetadata copies connection, target, waypoint, and origin TLS/route
// metadata from lc onto pair.
func (lc *launchConnection) recordMetadata(pair *Pair) {
	if pair.Metadata != nil {
		pair.Metadata["connection_id"] = lc.meta.ID.String()
		pair.Metadata["target"] = lc.meta.Target.Metadata()
		if lc.meta.NegotiatedALPN != nil {
			pair.Metadata[negotiatedALPNMetadataKey] = *lc.meta.NegotiatedALPN
		}
		if lc.waypointOverride != "" {
			pair.Metadata["original_host"] = lc.waypointOriginal
			pair.Metadata["override_host"] = lc.waypointOverride
		}
	}
	if lc.conn != nil {
		recordOriginConn(pair, lc.conn)
	}
}
