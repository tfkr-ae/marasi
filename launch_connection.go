package marasi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// maxClosedLaunchConnections bounds how many recently closed launch connections
// the proxy keeps in memory so clients can inspect why a connection closed.
const maxClosedLaunchConnections = 1024

// errLaunchConnectionRouteSwapped is returned when the upstream proxy route
// changed while a launch connection was being dialed.
var errLaunchConnectionRouteSwapped = errors.New("upstream proxy route changed while opening launch connection")

// errLaunchConnectionRedirected is returned when a Lua hook, Go modifier,
// Checkpoint edit, or absolute-form request tries to redirect a normal launch
// away from its pinned launch connection.
var errLaunchConnectionRedirected = errors.New("launch connection refused redirect away from pinned origin")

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
	h2Origin      *h2Origin
	activeH2      *h2Conn
	h2Opening     bool
	h2OriginGone  bool
	h2OriginEnded bool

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
	switch normalized.Protocol {
	case domain.LaunchConnectionProtocolDefault, domain.LaunchConnectionProtocolH2:
	default:
		return domain.LaunchConnection{}, fmt.Errorf("%w: unsupported protocol %q", domain.ErrInvalidLaunchConnection, normalized.Protocol)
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

	if normalized.Protocol == domain.LaunchConnectionProtocolH2 {
		return proxy.openH2LaunchConnection(ctx, id, name, target, dialAddr, wpOrig, wpOver)
	}

	dialCtx := ctx
	if target.TLS && target.SNI != "" {
		dialCtx = withOriginSNI(dialCtx, target.SNI)
	}
	conn, err := proxy.dialOrigin(dialCtx, target.Scheme(), dialAddr)
	if err != nil {
		return domain.LaunchConnection{}, err
	}

	now := time.Now().UTC()
	lc := &launchConnection{
		proxy: proxy,
		meta: domain.LaunchConnection{
			ID:       id,
			Name:     name,
			Target:   target,
			Protocol: normalized.Protocol,
			State:    domain.LaunchConnectionOpen,
			OpenedAt: now,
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
		items = append(items, lc.snapshot())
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
// the given reason (used on project switch and service stop).
func (proxy *Proxy) CloseLaunchConnections(reason domain.LaunchConnectionCloseReason) {
	proxy.launchConnMu.Lock()
	conns := make([]*launchConnection, 0, len(proxy.launchConns))
	for _, lc := range proxy.launchConns {
		conns = append(conns, lc)
	}
	proxy.launchConnMu.Unlock()

	for _, lc := range conns {
		lc.close(reason, true)
	}
}

// launchConnectionsRouteSwapped closes idle connections on an old route
// immediately with reason "route_swapped" and marks busy ones to retire once
// their in-flight launch finishes.
func (proxy *Proxy) launchConnectionsRouteSwapped(newRoute *Route) {
	proxy.launchConnMu.Lock()
	var toClose []*launchConnection
	for _, lc := range proxy.launchConns {
		if lc.route == newRoute {
			continue
		}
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
		lc.mu.Unlock()
		toClose = append(toClose, lc)
	}
	proxy.launchConnMu.Unlock()

	for _, lc := range toClose {
		lc.close(domain.LaunchConnectionReasonRouteSwapped, true)
	}
}

// acquireLaunchConnection looks up id, verifies protocol compatibility, and
// borrows the connection exclusively for one launch. It pauses the idle
// watcher before returning.
func (proxy *Proxy) acquireLaunchConnection(id uuid.UUID, expectedProtocol domain.LaunchConnectionProtocol) (*launchConnection, error) {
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
	lc.mu.Unlock()
	return nil
}

// release returns lc to the idle pool after a launch finishes, or closes it if
// closeReason is non-empty or a route swap retired it while busy.
func (lc *launchConnection) release(closeReason domain.LaunchConnectionCloseReason) {
	if closeReason != "" {
		lc.mu.Lock()
		lc.busy = false
		lc.mu.Unlock()
		lc.close(closeReason, false)
		return
	}

	lc.mu.Lock()
	lc.busy = false
	if lc.closed {
		lc.mu.Unlock()
		return
	}
	if lc.h2OriginGone || lc.h2OriginEnded {
		lc.mu.Unlock()
		lc.close(domain.LaunchConnectionReasonOriginClosed, false)
		return
	}
	retired := lc.retireAfterLaunch || (lc.proxy.CurrentRoute() != nil && lc.route != lc.proxy.CurrentRoute())
	if retired {
		lc.mu.Unlock()
		lc.close(domain.LaunchConnectionReasonRouteSwapped, false)
		return
	}
	lc.startWatchLocked()
	lc.mu.Unlock()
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

// close transitions lc to closed exactly once, closes the underlying socket,
// moves the record to the proxy's bounded closed history, and emits
// OnLaunchConnectionClosed. It returns the closed record and whether this call
// performed the transition.
func (lc *launchConnection) close(reason domain.LaunchConnectionCloseReason, waitWatch bool) (domain.LaunchConnection, bool) {
	lc.mu.Lock()
	if lc.closed {
		record := lc.meta
		lc.mu.Unlock()
		return record, false
	}
	lc.closed = true
	now := time.Now().UTC()
	lc.meta.State = domain.LaunchConnectionClosed
	lc.meta.Reason = reason
	lc.meta.ClosedAt = &now
	record := lc.meta
	watchDone := lc.watchDone
	conn := lc.conn
	h2Origin := lc.h2Origin
	lc.mu.Unlock()

	if h2Origin != nil {
		h2Origin.close()
	} else if conn != nil {
		_ = conn.Close()
	}
	if waitWatch && watchDone != nil {
		<-watchDone
	}

	lc.proxy.retireLaunchConnection(record)
	if lc.proxy.OnLaunchConnectionClosed != nil {
		lc.proxy.OnLaunchConnectionClosed(record)
	}
	return record, true
}

func (proxy *Proxy) retireLaunchConnection(record domain.LaunchConnection) {
	proxy.launchConnMu.Lock()
	defer proxy.launchConnMu.Unlock()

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

// recordMetadata copies connection, target, waypoint, and origin TLS/route
// metadata from lc onto pair.
func (lc *launchConnection) recordMetadata(pair *Pair) {
	if pair.Metadata != nil {
		pair.Metadata["connection_id"] = lc.meta.ID.String()
		pair.Metadata["target"] = lc.meta.Target.Metadata()
		if lc.waypointOverride != "" {
			pair.Metadata["original_host"] = lc.waypointOriginal
			pair.Metadata["override_host"] = lc.waypointOverride
		}
	}
	if lc.conn != nil {
		recordOriginConn(pair, lc.conn)
	}
}
