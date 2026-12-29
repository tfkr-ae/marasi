package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// ListenerState is an externally visible proxy-listener state.
type ListenerState string

const (
	ListenerActive   ListenerState = "active"
	ListenerInactive ListenerState = "inactive"
)

var (
	ErrListenerAlreadyActive = errors.New("listener already active")
	ErrListenerInactive      = errors.New("listener inactive")
	ErrListenerUnavailable   = errors.New("listener unavailable")
	errListenerClosed        = errors.New("listener lifecycle closed")
)

// ListenerSettings contains a complete proxy-listener endpoint.
type ListenerSettings struct {
	Address *string
	Port    *uint16
}

// ListenerStatus is the last completed proxy-listener state.
type ListenerStatus struct {
	Status        ListenerState `json:"status"`
	ProxyListener *string       `json:"proxy_listener"`
}

type listenerProxy interface {
	// Listen binds the TCP socket a proxy listener serves from.
	Listen(string, string) (net.Listener, error)
	// WrapListener makes a bound TCP socket the proxy listener.
	WrapListener(net.Listener) net.Listener
	Serve(net.Listener) error
	CloseWebSockets(int, string) error
	CloseTransportContext(context.Context) error
	ForceCloseTransport()
}

var _ listenerProxy = (*marasi.Proxy)(nil)

type listenerOperation uint8

const (
	startListener listenerOperation = iota
	startListenerOn
	stopListener
	handOverListener
	updateListener
	shutdownListener
)

type listenerRequest struct {
	ctx       context.Context
	operation listenerOperation
	settings  ListenerSettings
	socket    net.Listener // bound TCP socket that startListenerOn serves
	result    chan listenerResult
}

type listenerResult struct {
	status ListenerStatus
	file   *os.File // socket that handOverListener kept bound
	err    error
}

type listenerServeResult struct {
	run *listenerRun
	err error
}

type listenerRun struct {
	socket   net.Listener // the bound TCP socket beneath listener
	listener net.Listener
	started  chan struct{}
	finished chan struct{}
	state    atomic.Uint32
	serveErr error
}

const (
	listenerRunServing uint32 = iota
	listenerRunExpectedClose
	listenerRunUnexpectedEnd
)

// ListenerLifecycle starts, stops, updates, and reports one proxy listener.
type ListenerLifecycle interface {
	Status() ListenerStatus
	Start(context.Context, ListenerSettings) (ListenerStatus, error)
	// StartOn serves the proxy listener from socket, a bound TCP socket,
	// instead of binding one. It closes socket if it cannot serve it.
	StartOn(context.Context, net.Listener) (ListenerStatus, error)
	Stop(context.Context) (ListenerStatus, error)
	// StopForHandover stops the proxy listener like Stop but keeps its
	// socket bound, and returns a duplicate of it for a successor to serve
	// from. The caller closes the file. It returns nil, with the socket
	// closed, when the listener was inactive or the platform cannot hand a
	// socket over (docs/adr/2026-10-18-restart-hands-over-and-rolls-back.md).
	StopForHandover(context.Context) (*os.File, error)
	Update(context.Context, ListenerSettings) (ListenerStatus, error)
	Shutdown() error
	controlEvents() (*eventBroadcaster, io.Writer)
}

type listenerLifecycle struct {
	cancelProjectExecution func()
	proxy                  listenerProxy
	logWriter              io.Writer
	events                 *eventBroadcaster
	requests               chan listenerRequest
	serveEnded             chan listenerServeResult
	done                   chan struct{}
	statusMu               sync.RWMutex
	status                 ListenerStatus
}

// NewListenerLifecycle creates an inactive proxy-listener lifecycle.
func NewListenerLifecycle(proxy *marasi.Proxy, logWriter io.Writer) *listenerLifecycle {
	return newListenerLifecycle(proxy, logWriter)
}

func newListenerLifecycle(proxy listenerProxy, logWriter io.Writer) *listenerLifecycle {
	if logWriter == nil {
		logWriter = io.Discard
	}
	lifecycle := &listenerLifecycle{
		proxy:      proxy,
		logWriter:  logWriter,
		events:     newEventBroadcaster(),
		requests:   make(chan listenerRequest),
		serveEnded: make(chan listenerServeResult, 1),
		done:       make(chan struct{}),
		status:     ListenerStatus{Status: ListenerInactive},
	}
	go lifecycle.run()
	return lifecycle
}

// Status returns the last completed listener state.
func (l *listenerLifecycle) Status() ListenerStatus {
	l.statusMu.RLock()
	defer l.statusMu.RUnlock()
	return cloneListenerStatus(l.status)
}

// Start binds and serves the endpoint specified by settings.
// Both Address and Port are required. Port zero requests an allocated port.
func (l *listenerLifecycle) Start(ctx context.Context, settings ListenerSettings) (ListenerStatus, error) {
	return l.mutate(ctx, startListener, settings)
}

// StartOn serves socket, a bound TCP socket, as the proxy listener.
func (l *listenerLifecycle) StartOn(ctx context.Context, socket net.Listener) (ListenerStatus, error) {
	response, err := l.request(ctx, listenerRequest{operation: startListenerOn, socket: socket})
	if err != nil {
		_ = socket.Close()
		return response.status, err
	}
	return response.status, response.err
}

// Stop closes the proxy listener and active WebSockets without closing the proxy.
func (l *listenerLifecycle) Stop(ctx context.Context) (ListenerStatus, error) {
	return l.mutate(ctx, stopListener, ListenerSettings{})
}

// StopForHandover stops the proxy listener and returns its socket, still
// bound, so connections that arrive before a successor serves it wait in the
// socket's backlog instead of being refused or meeting another socket.
func (l *listenerLifecycle) StopForHandover(ctx context.Context) (*os.File, error) {
	response, err := l.request(ctx, listenerRequest{operation: handOverListener})
	if err != nil {
		return nil, err
	}
	return response.file, response.err
}

// Update replaces an active proxy listener after first binding its replacement.
func (l *listenerLifecycle) Update(ctx context.Context, settings ListenerSettings) (ListenerStatus, error) {
	return l.mutate(ctx, updateListener, settings)
}

func (l *listenerLifecycle) controlEvents() (*eventBroadcaster, io.Writer) {
	if l == nil {
		return nil, nil
	}
	return l.events, l.logWriter
}

// BindProject installs project event callbacks before the first Open.
// The manager created by Open then publishes through those callbacks.
func (l *listenerLifecycle) BindProject(projects *ProjectLifecycle) {
	if l == nil || projects == nil {
		return
	}
	l.cancelProjectExecution = projects.cancelExecution
	bindProjectEvents(projects, l.events)
}

// bindProjectEvents makes projects publish its changes to events.
func bindProjectEvents(projects *ProjectLifecycle, events *eventBroadcaster) {
	projects.opened = func(path string, generation uint64) {
		events.publish("project.opened", struct {
			Project      string `json:"project"`
			ProjectToken string `json:"project_token"`
		}{Project: path, ProjectToken: formatProjectToken(events.runID, generation)})
	}
	projects.logAdded = func(entry *domain.Log) {
		events.publish("log.added", proxyLogFromDomain(entry))
	}
	projects.scopeChanged = func(state scope.State) {
		events.publish("scope.updated", scopeBodyFromState(state))
	}
	projects.globalScope.changed = func(rules []marasi.GlobalScopeRuleConfig) {
		events.publish("scope.globals.updated", globalScopeListFromConfig(rules))
	}
	projects.armoryRunUpdated = func(run *domain.ArmoryRun) {
		publishArmoryRunUpdated(events, run)
	}
	projects.armoryFailedAttemptRecorded = func(attempt *domain.ArmoryFailedAttempt) {
		publishArmoryFailedAttempt(events, attempt)
	}
	projects.publishEvent = func(name string, payload any) {
		events.publish(name, payload)
	}
	projects.publishLiveEvent = func(id uuid.UUID, name string, payload any) {
		events.publishExtensionLive(id, name, payload)
	}
}

// Shutdown closes the proxy through its established full-service cleanup path.
func (l *listenerLifecycle) Shutdown() error {
	return l.ShutdownContext(context.Background())
}

// ShutdownContext bounds graceful network draining, then joins forced cleanup.
func (l *listenerLifecycle) ShutdownContext(ctx context.Context) error {
	// The lifecycle actor may be draining an earlier stop/update. Enforce the
	// deadline even before it can receive the shutdown request.
	stopForceClose := context.AfterFunc(ctx, l.proxy.ForceCloseTransport)
	defer stopForceClose()
	if l.cancelProjectExecution != nil {
		l.cancelProjectExecution()
	}
	result := make(chan listenerResult, 1)
	request := listenerRequest{ctx: ctx, operation: shutdownListener, result: result}
	select {
	case l.requests <- request:
		return (<-result).err
	case <-l.done:
		return nil
	}
}

func (l *listenerLifecycle) mutate(ctx context.Context, operation listenerOperation, settings ListenerSettings) (ListenerStatus, error) {
	response, err := l.request(ctx, listenerRequest{operation: operation, settings: settings})
	if err != nil {
		return response.status, err
	}
	return response.status, response.err
}

// request hands request to the actor and returns its result. The error is
// set only when the actor never received the request.
func (l *listenerLifecycle) request(ctx context.Context, request listenerRequest) (listenerResult, error) {
	if err := ctx.Err(); err != nil {
		return listenerResult{status: l.Status()}, err
	}
	result := make(chan listenerResult, 1)
	request.result = result
	select {
	case l.requests <- request:
	case <-ctx.Done():
		return listenerResult{status: l.Status()}, ctx.Err()
	case <-l.done:
		return listenerResult{status: l.Status()}, errListenerClosed
	}
	return <-result, nil
}

func (l *listenerLifecycle) run() {
	var current *listenerRun
	for {
		select {
		case request := <-l.requests:
			switch request.operation {
			case startListener:
				status, run, err := l.start(current, request.settings)
				if err == nil {
					current = run
					l.setStatus(status)
					l.events.publish("listener.started", status)
				}
				request.result <- listenerResult{status: l.Status(), err: err}
			case startListenerOn:
				status, run, err := l.startOn(current, request.socket)
				if err == nil {
					current = run
					l.setStatus(status)
					l.events.publish("listener.started", status)
				}
				request.result <- listenerResult{status: l.Status(), err: err}
			case stopListener, handOverListener:
				if current == nil {
					request.result <- listenerResult{status: l.Status()}
					continue
				}
				// The duplicate is taken before the socket closes, so the
				// socket never leaves LISTEN.
				var file *os.File
				if request.operation == handOverListener {
					var err error
					file, err = listenerFile(current.socket)
					if err != nil && !errors.Is(err, errSocketHandoverUnsupported) {
						request.result <- listenerResult{status: l.Status(), err: err}
						continue
					}
				}
				l.stopRun(current)
				l.closeLiveWebSockets()
				unexpected := current.state.Load() == listenerRunUnexpectedEnd
				if unexpected {
					l.logUnexpectedServe(current.serveErr)
				}
				current = nil
				status := ListenerStatus{Status: ListenerInactive}
				l.setStatus(status)
				if unexpected {
					l.publishStopped(status, "failed")
				} else {
					l.publishStopped(status, "requested")
				}
				request.result <- listenerResult{status: l.Status(), file: file}
			case updateListener:
				status, run, changed, err := l.update(current, request.settings)
				if changed {
					unexpected := current.state.Load() == listenerRunUnexpectedEnd
					if unexpected {
						l.logUnexpectedServe(current.serveErr)
						inactive := ListenerStatus{Status: ListenerInactive}
						l.publishStopped(inactive, "failed")
					}
					current = run
					l.setStatus(status)
					if run != nil {
						l.events.publish("listener.updated", status)
					} else if !unexpected {
						l.publishStopped(status, "failed")
					}
				}
				request.result <- listenerResult{status: l.Status(), err: err}
			case shutdownListener:
				err := l.proxy.CloseTransportContext(request.ctx)
				if current != nil {
					<-current.finished
				}
				l.setStatus(ListenerStatus{Status: ListenerInactive})
				request.result <- listenerResult{status: l.Status(), err: err}
				close(l.done)
				return
			}
		case ended := <-l.serveEnded:
			if ended.run != current {
				continue
			}
			current = nil
			l.logUnexpectedServe(ended.err)
			l.closeLiveWebSockets()
			status := ListenerStatus{Status: ListenerInactive}
			l.setStatus(status)
			l.publishStopped(status, "failed")
		}
	}
}

func (l *listenerLifecycle) logUnexpectedServe(err error) {
	if err != nil {
		fmt.Fprintf(l.logWriter, "proxy listener stopped unexpectedly: %v\n", err)
	} else {
		fmt.Fprintln(l.logWriter, "proxy listener stopped unexpectedly")
	}
}

func (l *listenerLifecycle) publishStopped(status ListenerStatus, reason string) {
	l.events.publish("listener.stopped", struct {
		Status        ListenerState `json:"status"`
		ProxyListener *string       `json:"proxy_listener"`
		Reason        string        `json:"reason"`
	}{Status: status.Status, ProxyListener: status.ProxyListener, Reason: reason})
}

func (l *listenerLifecycle) start(current *listenerRun, settings ListenerSettings) (ListenerStatus, *listenerRun, error) {
	if current != nil {
		return ListenerStatus{}, nil, ErrListenerAlreadyActive
	}
	endpoint, err := listenerEndpoint(settings)
	if err != nil {
		return ListenerStatus{}, nil, err
	}
	socket, err := l.bind(endpoint)
	if err != nil {
		return ListenerStatus{}, nil, err
	}
	return l.serveSocket(socket)
}

func (l *listenerLifecycle) startOn(current *listenerRun, socket net.Listener) (ListenerStatus, *listenerRun, error) {
	if current != nil {
		_ = socket.Close()
		return ListenerStatus{}, nil, ErrListenerAlreadyActive
	}
	return l.serveSocket(socket)
}

// serveSocket serves socket, a bound TCP socket, as the proxy listener.
func (l *listenerLifecycle) serveSocket(socket net.Listener) (ListenerStatus, *listenerRun, error) {
	actual := socket.Addr().String()
	run, err := l.serve(socket, l.proxy.WrapListener(socket))
	if err != nil {
		return ListenerStatus{}, nil, err
	}
	return activeListenerStatus(actual), run, nil
}

func (l *listenerLifecycle) update(current *listenerRun, settings ListenerSettings) (ListenerStatus, *listenerRun, bool, error) {
	if current == nil {
		return ListenerStatus{}, nil, false, ErrListenerInactive
	}
	endpoint, err := listenerEndpoint(settings)
	if err != nil {
		return ListenerStatus{}, current, false, err
	}
	currentEndpoint := current.listener.Addr().String()
	if endpoint == currentEndpoint {
		return activeListenerStatus(currentEndpoint), current, false, nil
	}
	socket, err := l.bind(endpoint)
	if err != nil {
		return ListenerStatus{}, current, false, err
	}
	replacement := l.proxy.WrapListener(socket)
	actual := socket.Addr().String()
	l.stopRun(current)
	l.closeLiveWebSockets()
	run, serveErr := l.serve(socket, replacement)
	if serveErr != nil {
		return ListenerStatus{Status: ListenerInactive}, nil, true, serveErr
	}
	return activeListenerStatus(actual), run, true, nil
}

func (l *listenerLifecycle) bind(endpoint string) (net.Listener, error) {
	address, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, listenerFailure{kind: ErrListenerUnavailable, err: err}
	}
	listener, err := l.proxy.Listen(address, port)
	if err != nil {
		fmt.Fprintf(l.logWriter, "binding proxy listener on %s: %v\n", endpoint, err)
		return nil, listenerFailure{kind: ErrListenerUnavailable, err: err}
	}
	return listener, nil
}

// serve serves listener, the proxy listener wrapped around socket.
func (l *listenerLifecycle) serve(socket, listener net.Listener) (*listenerRun, error) {
	ready := &listenerReadyListener{Listener: listener, started: make(chan struct{})}
	run := &listenerRun{socket: socket, listener: listener, started: ready.started, finished: make(chan struct{})}
	go func() {
		err := l.proxy.Serve(ready)
		run.serveErr = err
		run.state.CompareAndSwap(listenerRunServing, listenerRunUnexpectedEnd)
		close(run.finished)
		select {
		case l.serveEnded <- listenerServeResult{run: run, err: err}:
		case <-l.done:
		}
	}()
	select {
	case <-run.started:
		return run, nil
	case <-run.finished:
		select {
		case <-run.started:
			return run, nil
		default:
		}
		listener.Close()
		err := run.serveErr
		if err == nil {
			err = errors.New("proxy serving stopped before readiness")
		}
		return run, listenerFailure{kind: ErrListenerUnavailable, err: err}
	}
}

func (l *listenerLifecycle) stopRun(run *listenerRun) {
	run.state.CompareAndSwap(listenerRunServing, listenerRunExpectedClose)
	closeErr := run.listener.Close()
	if closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		fmt.Fprintf(l.logWriter, "closing proxy listener: %v\n", closeErr)
	}
	<-run.finished
}

func (l *listenerLifecycle) closeLiveWebSockets() {
	if err := l.proxy.CloseWebSockets(marasiws.CloseGoingAway, ""); err != nil {
		fmt.Fprintf(l.logWriter, "closing WebSockets: %v\n", err)
	}
}

func listenerEndpoint(settings ListenerSettings) (string, error) {
	if settings.Address == nil || *settings.Address == "" || settings.Port == nil {
		return "", ErrListenerUnavailable
	}
	return net.JoinHostPort(*settings.Address, strconv.FormatUint(uint64(*settings.Port), 10)), nil
}

type listenerFailure struct {
	kind error
	err  error
}

func (e listenerFailure) Error() string   { return e.err.Error() }
func (e listenerFailure) Unwrap() []error { return []error{e.kind, e.err} }

func activeListenerStatus(endpoint string) ListenerStatus {
	return ListenerStatus{Status: ListenerActive, ProxyListener: &endpoint}
}

func cloneListenerStatus(status ListenerStatus) ListenerStatus {
	if status.ProxyListener == nil {
		return status
	}
	endpoint := *status.ProxyListener
	status.ProxyListener = &endpoint
	return status
}

func (l *listenerLifecycle) setStatus(status ListenerStatus) {
	l.statusMu.Lock()
	l.status = cloneListenerStatus(status)
	l.statusMu.Unlock()
}

type listenerReadyListener struct {
	net.Listener
	started chan struct{}
	once    sync.Once
}

func (l *listenerReadyListener) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.started) })
	return l.Listener.Accept()
}
