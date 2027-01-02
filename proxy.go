// Package marasi provides an HTTP/HTTPS proxy server with extension support, request/response interception,
// and SQLite database storage. It is designed to be decoupled from GUI implementations and provides
// methods to load handlers for building security testing tools, traffic analysis, and HTTP manipulation applications.
//
// The core functionality includes:
//   - HTTP/HTTPS proxy server with TLS certificate management
//   - Lua-based extension system for request/response processing
//   - Request/response interception and modification
//   - SQLite database storage for traffic analysis
//   - Scope-based filtering system
//   - Chrome browser integration for testing
//   - Launchpad system for organizing test requests
package marasi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/listener"
	"github.com/tfkr-ae/marasi/rawhttp"
	"github.com/tfkr-ae/marasi/scope"
	marasiws "github.com/tfkr-ae/marasi/websocket"
	"github.com/tfkr-ae/marasi/wordlist"
)

var (
	// ErrConfigDirNotSet is returned when the configuration directory is not set.
	ErrConfigDirNotSet = errors.New("config dir not set")
	// ErrScopeNotFound is returned when the scope is not found in the proxy.
	ErrScopeNotFound = errors.New("scope field is not found")
	// ErrClientNotFound is returned when the HTTP client is not found in the proxy.
	ErrClientNotFound = errors.New("http client field not found")
	// ErrExtensionRepoNotFound is returned when the extension repository is not found.
	ErrExtensionRepoNotFound = errors.New("extension repo not found")
	// ErrLaunchpadRepoNotFound is returned when the launchpad repository is not found.
	ErrLaunchpadRepoNotFound = errors.New("launchpad repo not found")
	// ErrWaypointRepoNotFound is returned when the waypoint repository is not found.
	ErrWaypointRepoNotFound = errors.New("waypoint repo not found")
	// ErrReportingRepoNotFound is returned when the reporting repository is not found.
	ErrReportingRepoNotFound = errors.New("reporting repo not found")
	// ErrArmoryRepoNotFound is returned when the Armory repository is not found.
	ErrArmoryRepoNotFound = errors.New("armory repo not found")
	// ErrConfigRepoNotFound is returned when the config repository is not found.
	ErrConfigRepoNotFound = errors.New("config repo not found")
	// ErrDocumentRepoNotFound is returned when the document repository is not found.
	ErrDocumentRepoNotFound = errors.New("document repo not found")
	// ErrProjectRepoNotFound is returned when the project repository is not found.
	ErrProjectRepoNotFound = errors.New("project repo not found")
	// ErrCheckpointRepoNotFound is returned when the Checkpoint repository is not found.
	ErrCheckpointRepoNotFound = errors.New("checkpoint repo not found")
	// ErrWorkshopRepoNotFound is returned when the Workshop repository is not found.
	ErrWorkshopRepoNotFound = errors.New("workshop repo not found")
	// ErrStatsRepoNotFound is returned when the stats repository is not found.
	ErrStatsRepoNotFound = errors.New("stats repo not found")
	// ErrArmoryNotFound is returned when the Armory service is not found.
	ErrArmoryNotFound = errors.New("armory service not found")
	// ErrWordlistManagerNotSet is returned when the wordlist manager is not set.
	ErrWordlistManagerNotSet = errors.New("wordlist manager not set")
	// ErrWebSocketConnectionNotFound is returned when a live WebSocket cannot be located.
	ErrWebSocketConnectionNotFound = errors.New("websocket connection not found or closed")
	// ErrWebSocketRepositoryNotSet is returned when WebSocket persistence is unavailable.
	ErrWebSocketRepositoryNotSet = errors.New("websocket repository not set")
	// ErrStreamRepositoryNotSet is returned when stream message persistence is unavailable.
	ErrStreamRepositoryNotSet = errors.New("stream repository not set")
	// ErrWebSocketDirection is returned when an inject direction is not client or server.
	ErrWebSocketDirection = errors.New("websocket direction must be client or server")
)

const (
	certFile = "marasi_cert.pem" // Certificate File Name
	keyFile  = "marasi_key.pem"  // Private Key File Name
)

// Proxy is the main struct that orchestrates all proxy functionality including request/response processing,
// extension management, database operations, and TLS handling. It serves as the central coordinator
// for the Marasi proxy server.
type Proxy struct {
	engine          *h1Engine                            // serves the listener and runs the base pipeline
	ConfigDir       string                               // The configuration directory (defaults to the marasi folder under the user configuration directory)
	Config          *Config                              // The marasi proxy configuration (separate from the GUI config)
	machineSettings atomic.Pointer[MachineSettings]      // Live machine settings overrides applied via ApplyMachineSettings
	DBWriteChannel  chan any                             // DB Write Channel
	OnRequest       func(req domain.ProxyRequest) error  // Function to be ran on each request
	OnResponse      func(res domain.ProxyResponse) error // Function to be ran on each response
	// OnIntercept runs synchronously after an HTTP Checkpoint item becomes pending.
	// Its return error is ignored. A blocking callback blocks the intercepted execution.
	OnIntercept func(item domain.CheckpointItem) error
	// OnCheckpointAbandoned runs after a Checkpoint item is dropped because its
	// client left or its WebSocket connection closed (docs/adr/2026-10-13-checkpoint-hold-ends-when-its-client-leaves.md). It is not called for a
	// forward or drop that resolved the item first.
	// Its return error is ignored.
	OnCheckpointAbandoned func(item domain.CheckpointItem) error
	OnLog                 func(log domain.Log) error // Function to be ran on each log event
	// OnWebSocketOpen is called when a WebSocket connection opens.
	OnWebSocketOpen func(domain.WebSocketConnection) error
	// OnWebSocketMessage is called for each processed WebSocket message.
	OnWebSocketMessage func(domain.WebSocketMessage) error
	// OnWebSocketProgress is called while a WebSocket message's frames are
	// still arriving. It runs on the relay and must not block.
	OnWebSocketProgress func(domain.WebSocketMessageProgress) error
	// OnWebSocketClose is called when a WebSocket connection closes.
	OnWebSocketClose func(domain.WebSocketConnection) error
	// OnWebSocketIntercept is called when a WebSocket message is paused for inspection.
	OnWebSocketIntercept func(domain.WebSocketMessage) error
	// OnWebSocketHandshakeEnded is called with websocket.state failed or
	// dropped for an upgrade that will not open, once that state is stored.
	OnWebSocketHandshakeEnded func(requestID uuid.UUID, state string)
	// Streamed pairs (GLOSSARY) are announced for pairs that are stored,
	// from the goroutines that carry them; the handlers must not block.
	// OnStreamedPairStarted is called once the first head naming a
	// message framing is read.
	OnStreamedPairStarted func(domain.StreamedPairStarted)
	// OnStreamedPairUpdated is called when a direction of a started
	// streamed pair becomes known after it started, such as a gRPC call's
	// response once its head is admitted.
	OnStreamedPairUpdated func(domain.StreamedPairUpdated)
	// OnStreamMessage is called for each stream message once it is whole,
	// cut short or too large, in the order of each direction.
	OnStreamMessage func(domain.StreamMessage)
	// OnStreamMessageProgress is called while a stream message is still
	// arriving, at most once per streamProgressInterval per direction.
	OnStreamMessageProgress func(domain.StreamMessageProgress)
	// OnStreamedPairEnded is called once every streamed direction of a
	// pair ended, after its response is stored.
	OnStreamedPairEnded func(domain.StreamedPairEnded)
	// OnLaunchStarted is called once a launch is accepted, before it is sent.
	OnLaunchStarted func(domain.Launch)
	// OnLaunchFinished is called once per launch when it reaches a terminal state.
	OnLaunchFinished func(domain.Launch)
	// OnLaunchConnectionOpened is called once a launch connection opens.
	OnLaunchConnectionOpened func(domain.LaunchConnection)
	// OnLaunchConnectionClosed is called once a launch connection transitions to closed.
	OnLaunchConnectionClosed func(domain.LaunchConnection)
	Addr                     string       // IP Address of the proxy
	Port                     string       // Port of the proxy
	Client                   *http.Client // Sends through Marasi's own listener, so launches, Armory and extensions run the full pipeline and are captured
	// Extensions are the loaded extensions. Set it only before the proxy
	// starts; once it runs, read it with LoadedExtensions and change it
	// with SetProjectResources, AddExtension and RemoveExtension.
	Extensions            []*extensions.Runtime
	extensionsMu          sync.RWMutex
	WordlistManager       wordlist.Provider        // Provider for available wordlists.
	SPKIHash              string                   // SPKI Hash of the current certificate
	Cert                  *x509.Certificate        // The proxy's TLS certificate.
	MarasiClientTLSConfig *tls.Config              // TLSConfig for the proxy.Client
	Scope                 *scope.Store             // The open project's scope
	Waypoints             map[string]string        // Published waypoints. Replaced, never mutated.
	waypointSnap          *domain.WaypointSnapshot // Compiled hosts-style waypoint routing snapshot.
	waypointMu            sync.RWMutex
	// WebSocketRegistry tracks live WebSocket connections.
	WebSocketRegistry *marasiws.Registry
	// WebSocketInterceptor pauses WebSocket messages for manual inspection.
	WebSocketInterceptor *marasiws.Interceptor
	checkpoint           *checkpointState
	checkpointRuntimeMu  sync.RWMutex
	checkpointRuntime    *extensions.CheckpointRuntime
	workshopHookMu       sync.RWMutex
	workshopHookRuntime  *extensions.Runtime
	httpIntercept        atomic.Bool
	webSocketIntercept   atomic.Bool
	streamIntercept      atomic.Bool
	// streamedPairs are the streamed pairs being carried, by pair ID,
	// for injection and cancel (stream_inject.go). streamedClosing is set
	// once the proxy closes: a pair that starts afterwards is cancelled.
	streamedPairs         sync.Map
	streamedClosing       atomic.Bool
	webSocketLifecycleMu  sync.RWMutex
	webSocketSessions     sync.WaitGroup
	webSocketsClosing     bool
	opaqueRelays          sync.Map       // the *opaqueRelay of each upgrade relayed opaquely (upgrade.go)
	upgradeHandler        UpgradeHandler // takes over a pair whose response switched protocols
	requestModifiers      *ModifierGroup // the request chain
	responseModifiers     *ModifierGroup // the response chain
	connectionMu          sync.Mutex
	connectionSessions    sync.WaitGroup
	connections           map[net.Conn]struct{}
	clientConnections     map[string]*clientConnection
	connectionsClosing    bool
	transportContext      context.Context
	cancelTransport       context.CancelFunc
	route                 atomic.Pointer[Route]        // the route new connections to the origin use
	dialer                atomic.Pointer[originDialer] // the origin dialer the latest Serve built
	routes                routeResolver                // turns the upstream proxy selection into routes
	routeMu               sync.Mutex                   // serializes route swaps from the resolver
	controlListenerAddrMu sync.RWMutex
	controlListenerAddr   func() string
	originResolverMu      sync.RWMutex
	originResolver        *net.Resolver
	listenerMu            sync.Mutex
	activeListener        net.Listener
	activeServeDone       chan struct{}
	dbWriterStarted       atomic.Bool
	// dbWriterStop is closed by Close to end the writer, which closes
	// dbWriterDone once it returned. Later writes are dropped.
	dbWriterStop          chan struct{}
	dbWriterDone          chan struct{}
	dbWriterStopOnce      sync.Once
	dbWriterDoneOnce      sync.Once
	writerIdleDelay       time.Duration // quiet period before the writer refreshes statistics; 0 means dbWriterIdleDelay
	writeQueueBudget      int           // bytes of queued writes held in memory; 0 means dbWriteQueueBudget
	launchpadWSMu         sync.Mutex
	launchpadWS           map[io.Closer]struct{}
	launchMu              sync.Mutex
	launches              map[uuid.UUID]*launchEntry
	finishedLaunches      map[uuid.UUID]domain.Launch // launches that left the registry, kept across project switches
	finishedOrder         []uuid.UUID                 // finishedLaunches ids, oldest finish first
	finishedLaunchLimit   int                         // bound on finishedLaunches; 0 means maxFinishedLaunches
	newLaunchID           func() (uuid.UUID, error)
	launchConnMu          sync.Mutex
	launchConnGen         uint64
	launchConnClosing     bool
	launchConns           map[uuid.UUID]*launchConnection
	closedLaunchConns     map[uuid.UUID]domain.LaunchConnection // recently closed launch connections, bounded by closedLaunchConnLimit
	closedLaunchConnOrder []uuid.UUID                           // closedLaunchConns ids, oldest close first
	closedLaunchConnLimit int                                   // bound on closedLaunchConns; 0 means maxClosedLaunchConnections
	browserViews          browserViews                          // pending browser views (docs/adr/2026-10-20-a-browser-view-serves-the-stored-response-once-at-its-original-url.md)

	TrafficRepo   domain.TrafficRepository   // Repository for traffic data.
	LaunchpadRepo domain.LaunchpadRepository // Repository for launchpad data.
	ArmoryRepo    domain.ArmoryRepository    // Repository for Armory data.
	WaypointRepo  domain.WaypointRepository  // Repository for waypoint data.
	StatsRepo     domain.StatsRepository     // Repository for statistics data.
	ConfigRepo    domain.ConfigRepository    // Repository for configuration data.
	LogRepo       domain.LogRepository       // Repository for log data.
	ExtensionRepo domain.ExtensionRepository // Repository for extension data.
	ReportingRepo domain.ReportingRepository // Repository for reporting data.
	WebSocketRepo domain.WebSocketRepository // Repository for websocket data
	StreamRepo    domain.StreamRepository    // Repository for stream messages
	// ProtoSchemaRepo stores the open project's protobuf schemas.
	ProtoSchemaRepo domain.ProtoSchemaRepository
	// DocumentRepo stores the open project's documents and document attachments.
	DocumentRepo domain.DocumentRepository
	// ProjectRepo provides project-level identity and snapshot operations.
	ProjectRepo domain.ProjectRepository
	// CheckpointRepo stores the open project's Checkpoint script and enable switch.
	CheckpointRepo domain.CheckpointRepository
	// WorkshopRepo stores the open project's Workshop Bench snippets, runs, and hook sessions.
	WorkshopRepo domain.WorkshopRepository
	protoSchemas protoSchemas // the open project's protobuf schemas, indexed

	Armory          ArmoryService          // Provides persistence and execution operations for request fuzzing.
	ReportGenerator domain.ReportGenerator // Generator for report templates and exports.
	DBCloser        io.Closer              // Closer for the database connection.
	Logger          *slog.Logger           // Logger for Marasi
	admitWork       func(context.Context, bool) (func(), uint64, error)
	clientWorkToken string
	clientProxyAuth string
	pairCorrMu      sync.Mutex
	pairCorrs       map[string]*pairCorrelation
}

type pairCorrelation struct {
	mu     sync.Mutex
	pairID uuid.UUID
}

func (c *pairCorrelation) resolve(id uuid.UUID) {
	c.mu.Lock()
	c.pairID = id
	c.mu.Unlock()
}

func (c *pairCorrelation) load() uuid.UUID {
	c.mu.Lock()
	id := c.pairID
	c.mu.Unlock()
	return id
}

// selfClientTransport wraps proxy.Client's base Transport to correlate
// extension-originated requests to their stored pair UUID strictly in memory.
// The per-request token header is stripped by SetupRequestModifier before any
// hook, capture, or upstream round trip, and deleted from resp.Request before
// returning, so it never reaches the origin, SQLite, external clients, or Lua.
type selfClientTransport struct {
	proxy *Proxy
	base  *http.Transport
}

func (t *selfClientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.proxy == nil || !core.IsExtensionOrigin(req.Context()) {
		return t.base.RoundTrip(req)
	}
	token := uuid.NewString()
	slot := t.proxy.registerPairCorrelation(token)
	defer t.proxy.unregisterPairCorrelation(token)

	outReq := req.Clone(req.Context())
	outReq.Header.Set(pairCorrelationHeader, token)

	resp, err := t.base.RoundTrip(outReq)
	if err != nil {
		return nil, err
	}
	if resp.Request != nil {
		respReq := resp.Request.Clone(resp.Request.Context())
		respReq.Header.Del(pairCorrelationHeader)
		if pairID := slot.load(); pairID != uuid.Nil {
			t.proxy.flushDBWritesContext(req.Context())
			respReq = core.ContextWithRequestID(respReq, pairID)
		}
		resp.Request = respReq
	}
	return resp, nil
}

func (t *selfClientTransport) CloseIdleConnections() {
	if t.base != nil {
		t.base.CloseIdleConnections()
	}
}

// ProjectResources is the complete set of dependencies owned by one open project.
type ProjectResources struct {
	Repository       RepositoryProvider
	Extensions       []*extensions.Runtime
	Checkpoint       *extensions.CheckpointRuntime
	WorkshopHook     *extensions.Runtime
	Scope            *scope.Store
	Waypoints        map[string]string
	WaypointSnapshot *domain.WaypointSnapshot
	Armory           ArmoryService
	ReportGenerator  domain.ReportGenerator
	// UpstreamProxy is the project's upstream proxy selection, or "" for a
	// direct connection.
	UpstreamProxy string
}

type dbWriteBarrier struct {
	done chan struct{}
}

// GetConfigDir returns the configuration directory path.
// It returns an error if the configuration directory is not set.
func (proxy *Proxy) GetConfigDir() (string, error) {
	if proxy.ConfigDir == "" {
		return "", ErrConfigDirNotSet
	}
	return proxy.ConfigDir, nil
}

// GetWordlistManager returns the proxy's wordlist provider.
// It returns an error if the provider is not set.
func (proxy *Proxy) GetWordlistManager() (wordlist.Provider, error) {
	if proxy.WordlistManager == nil {
		return nil, ErrWordlistManagerNotSet
	}
	return proxy.WordlistManager, nil
}

// GetScope returns the current scope configuration.
// It returns an error if the scope is not set.
func (proxy *Proxy) GetScope() (*scope.Store, error) {
	if proxy.Scope == nil {
		return nil, ErrScopeNotFound
	}
	return proxy.Scope, nil
}

// GetClient returns the proxy's HTTP client.
// It returns an error if the client is not set.
func (proxy *Proxy) GetClient() (*http.Client, error) {
	if proxy.Client == nil {
		return nil, ErrClientNotFound
	}
	return proxy.Client, nil
}

// GetExtensionRepo returns the extension repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetExtensionRepo() (domain.ExtensionRepository, error) {
	if proxy.ExtensionRepo == nil {
		return nil, ErrExtensionRepoNotFound
	}
	return proxy.ExtensionRepo, nil
}

// GetTrafficRepo returns the traffic repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetTrafficRepo() (domain.TrafficRepository, error) {
	if proxy.TrafficRepo == nil {
		return nil, ErrExtensionRepoNotFound
	}
	return proxy.TrafficRepo, nil
}

// GetWebSocketRepo returns the WebSocket repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetWebSocketRepo() (domain.WebSocketRepository, error) {
	if proxy.WebSocketRepo == nil {
		return nil, ErrWebSocketRepositoryNotSet
	}
	return proxy.WebSocketRepo, nil
}

// GetStreamRepo returns the stream message repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetStreamRepo() (domain.StreamRepository, error) {
	if proxy.StreamRepo == nil {
		return nil, ErrStreamRepositoryNotSet
	}
	return proxy.StreamRepo, nil
}

// GetLaunchpadRepo returns the launchpad repository.
func (proxy *Proxy) GetLaunchpadRepo() (domain.LaunchpadRepository, error) {
	if proxy.LaunchpadRepo == nil {
		return nil, ErrLaunchpadRepoNotFound
	}
	return proxy.LaunchpadRepo, nil
}

// GetWaypointRepo returns the waypoint repository.
func (proxy *Proxy) GetWaypointRepo() (domain.WaypointRepository, error) {
	if proxy.WaypointRepo == nil {
		return nil, ErrWaypointRepoNotFound
	}
	return proxy.WaypointRepo, nil
}

// GetReportingRepo returns the reporting repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetReportingRepo() (domain.ReportingRepository, error) {
	if proxy.ReportingRepo == nil {
		return nil, ErrReportingRepoNotFound
	}
	return proxy.ReportingRepo, nil
}

// GetArmoryRepo returns the Armory repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetArmoryRepo() (domain.ArmoryRepository, error) {
	if proxy.ArmoryRepo == nil {
		return nil, ErrArmoryRepoNotFound
	}
	return proxy.ArmoryRepo, nil
}

// GetConfigRepo returns the config repository, which holds client settings.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetConfigRepo() (domain.ConfigRepository, error) {
	if proxy.ConfigRepo == nil {
		return nil, ErrConfigRepoNotFound
	}
	return proxy.ConfigRepo, nil
}

// GetDocumentRepo returns the document repository, which holds project documents.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetDocumentRepo() (domain.DocumentRepository, error) {
	if proxy.DocumentRepo == nil {
		return nil, ErrDocumentRepoNotFound
	}
	return proxy.DocumentRepo, nil
}

// GetProjectRepo returns the project repository for project identity and snapshot operations.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetProjectRepo() (domain.ProjectRepository, error) {
	if proxy.ProjectRepo == nil {
		return nil, ErrProjectRepoNotFound
	}
	return proxy.ProjectRepo, nil
}

// GetCheckpointRepo returns the Checkpoint configuration repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetCheckpointRepo() (domain.CheckpointRepository, error) {
	if proxy.CheckpointRepo == nil {
		return nil, ErrCheckpointRepoNotFound
	}
	return proxy.CheckpointRepo, nil
}

// GetWorkshopRepo returns the Workshop Bench repository.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetWorkshopRepo() (domain.WorkshopRepository, error) {
	if proxy.WorkshopRepo == nil {
		return nil, ErrWorkshopRepoNotFound
	}
	return proxy.WorkshopRepo, nil
}

// WorkshopHookRuntime returns the open project's active Bench hook runtime, or nil.
func (proxy *Proxy) WorkshopHookRuntime() *extensions.Runtime {
	proxy.workshopHookMu.RLock()
	defer proxy.workshopHookMu.RUnlock()
	return proxy.workshopHookRuntime
}

// SetWorkshopHookRuntime replaces the open project's active Bench hook runtime.
func (proxy *Proxy) SetWorkshopHookRuntime(rt *extensions.Runtime) {
	proxy.workshopHookMu.Lock()
	proxy.workshopHookRuntime = rt
	proxy.workshopHookMu.Unlock()
}

// CheckpointRuntime returns the open project's isolated Checkpoint predicate
// runtime, or nil when none is attached.
func (proxy *Proxy) CheckpointRuntime() *extensions.CheckpointRuntime {
	proxy.checkpointRuntimeMu.RLock()
	defer proxy.checkpointRuntimeMu.RUnlock()
	return proxy.checkpointRuntime
}

// SetCheckpointRuntime replaces the proxy's isolated Checkpoint predicate runtime.
func (proxy *Proxy) SetCheckpointRuntime(rt *extensions.CheckpointRuntime) {
	proxy.checkpointRuntimeMu.Lock()
	proxy.checkpointRuntime = rt
	proxy.checkpointRuntimeMu.Unlock()
}

// GetStatsRepo returns the stats repository, which holds the dashboard counts.
// It returns an error if the repository is not set.
func (proxy *Proxy) GetStatsRepo() (domain.StatsRepository, error) {
	if proxy.StatsRepo == nil {
		return nil, ErrStatsRepoNotFound
	}
	return proxy.StatsRepo, nil
}

// GetArmory returns the Armory service.
// It returns an error if the service is not set.
func (proxy *Proxy) GetArmory() (ArmoryService, error) {
	if proxy.Armory == nil {
		return nil, ErrArmoryNotFound
	}
	return proxy.Armory, nil
}

// New creates a new Proxy instance with default configuration and applies any provided options.
// Without options the request and response chains, waypoints and scope are empty,
// and traffic goes directly to its origin.
func New(options ...func(*Proxy) error) (*Proxy, error) {
	transportContext, cancelTransport := context.WithCancel(context.Background())
	clientToken := uuid.NewString()
	proxy := &Proxy{
		transportContext:     transportContext,
		cancelTransport:      cancelTransport,
		connections:          make(map[net.Conn]struct{}),
		clientConnections:    make(map[string]*clientConnection),
		requestModifiers:     NewModifierGroup(),
		responseModifiers:    NewModifierGroup(),
		DBWriteChannel:       make(chan any, 10),
		dbWriterStop:         make(chan struct{}),
		dbWriterDone:         make(chan struct{}),
		Extensions:           make([]*extensions.Runtime, 0),
		Client:               &http.Client{},
		Scope:                scope.NewMemory(),
		Waypoints:            make(map[string]string),
		Logger:               slog.Default(),
		WebSocketRegistry:    marasiws.NewRegistry(),
		WebSocketInterceptor: marasiws.NewInterceptor(),
		checkpoint:           newCheckpointState(),
		launchpadWS:          make(map[io.Closer]struct{}),
		clientWorkToken:      clientToken,
		clientProxyAuth:      "Basic " + base64.StdEncoding.EncodeToString([]byte("marasi:"+clientToken)),
		pairCorrs:            make(map[string]*pairCorrelation),
		admitWork: func(context.Context, bool) (func(), uint64, error) {
			return func() {}, 0, nil
		},
	}
	proxy.engine = newH1Engine(proxy)
	proxy.route.Store(DirectRoute())
	proxy.dialer.Store(proxy.newOriginDialer())
	err := proxy.WithOptions(options...)
	if err != nil {
		return nil, err
	}
	return proxy, nil
}

// SetProjectResources replaces every project-owned dependency. Callers must
// block project work before calling it. Pending launches are interrupted
// first, so their outcomes are written to the project they were launched in.
func (proxy *Proxy) SetProjectResources(resources ProjectResources) {
	proxy.InterruptLaunches()
	proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
	proxy.browserViews.clear()
	proxy.TrafficRepo = resources.Repository
	proxy.LaunchpadRepo = resources.Repository
	proxy.ArmoryRepo = resources.Repository
	proxy.WaypointRepo = resources.Repository
	proxy.StatsRepo = resources.Repository
	proxy.ConfigRepo = resources.Repository
	proxy.LogRepo = resources.Repository
	proxy.ExtensionRepo = resources.Repository
	proxy.ReportingRepo = resources.Repository
	proxy.WebSocketRepo = resources.Repository
	proxy.StreamRepo = resources.Repository
	proxy.ProtoSchemaRepo = resources.Repository
	proxy.DocumentRepo = resources.Repository
	proxy.ProjectRepo = resources.Repository
	proxy.CheckpointRepo = resources.Repository
	proxy.WorkshopRepo = resources.Repository
	proxy.loadProtoSchemas(resources.Repository)
	proxy.DBCloser = resources.Repository
	proxy.extensionsMu.Lock()
	proxy.Extensions = resources.Extensions
	proxy.extensionsMu.Unlock()
	proxy.SetCheckpointRuntime(resources.Checkpoint)
	proxy.SetWorkshopHookRuntime(resources.WorkshopHook)
	proxy.Scope = resources.Scope
	proxy.waypointMu.Lock()
	switch {
	case resources.WaypointSnapshot != nil:
		proxy.waypointSnap = resources.WaypointSnapshot
		proxy.Waypoints = resources.WaypointSnapshot.Map()
	case len(resources.Waypoints) > 0:
		proxy.Waypoints = maps.Clone(resources.Waypoints)
		proxy.waypointSnap = compileWaypointsMap(resources.Waypoints)
	default:
		proxy.waypointSnap = domain.EmptyWaypointSnapshot()
		proxy.Waypoints = make(map[string]string)
	}
	proxy.waypointMu.Unlock()
	proxy.Armory = resources.Armory
	proxy.ReportGenerator = resources.ReportGenerator
	proxy.SelectUpstreamProxy(resources.UpstreamProxy)
}

// ApplyWaypointChange persists a waypoint change and publishes the resulting
// routes as one snapshot. change reports whether that snapshot should replace
// the live routes. change must not call back into the proxy.
func (proxy *Proxy) ApplyWaypointChange(change func(domain.WaypointRepository) (publish bool, err error)) (bool, error) {
	proxy.waypointMu.Lock()
	defer proxy.waypointMu.Unlock()
	if proxy.WaypointRepo == nil {
		return false, fmt.Errorf("WaypointRepository not set")
	}
	publish, err := change(proxy.WaypointRepo)
	if err != nil || !publish {
		return false, err
	}
	return true, proxy.publishWaypointSnapshot()
}

// SyncWaypoints reloads waypoints and publishes them as the live routing snapshot.
func (proxy *Proxy) SyncWaypoints() error {
	proxy.waypointMu.Lock()
	defer proxy.waypointMu.Unlock()
	return proxy.publishWaypointSnapshot()
}

// publishWaypointSnapshot reloads waypoints and replaces the live snapshot.
// The caller holds waypointMu.
func (proxy *Proxy) publishWaypointSnapshot() error {
	if proxy.WaypointRepo == nil {
		return fmt.Errorf("WaypointRepository not set")
	}
	text, err := proxy.WaypointRepo.GetWaypointText()
	if err != nil {
		log.Printf("syncing waypoints: %v", err)
		return err
	}
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		log.Printf("compiling waypoints: %v", err)
		return err
	}
	proxy.waypointSnap = snap
	proxy.Waypoints = snap.Map()
	return nil
}

var _ extensions.WaypointsProvider = (*Proxy)(nil)

// WaypointSnapshot returns the live compiled hosts-style waypoints snapshot.
func (proxy *Proxy) WaypointSnapshot() *domain.WaypointSnapshot {
	proxy.waypointMu.RLock()
	snap := proxy.waypointSnap
	legacy := proxy.Waypoints
	proxy.waypointMu.RUnlock()
	if snap != nil {
		return snap
	}
	if len(legacy) > 0 {
		return compileWaypointsMap(legacy)
	}
	return domain.EmptyWaypointSnapshot()
}

// SetWaypointsText compiles hosts-style text and publishes it as the live
// in-memory waypoint snapshot without writing to a repository.
func (proxy *Proxy) SetWaypointsText(text string) error {
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		return err
	}
	proxy.waypointMu.Lock()
	proxy.waypointSnap = snap
	proxy.Waypoints = snap.Map()
	proxy.waypointMu.Unlock()
	return nil
}

func compileWaypointsMap(entries map[string]string) *domain.WaypointSnapshot {
	if len(entries) == 0 {
		return domain.EmptyWaypointSnapshot()
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, entries[k]+" "+k)
	}
	snap, err := domain.CompileWaypoints(strings.Join(lines, "\n"))
	if err != nil {
		return domain.EmptyWaypointSnapshot()
	}
	return snap
}

func (proxy *Proxy) waypointOverride(hostport string) (string, bool) {
	return proxy.WaypointSnapshot().Resolve(hostport)
}

func (proxy *Proxy) targetsListenerAddr(addr string) bool {
	dialHost, dialPort, err := net.SplitHostPort(addr)
	return err == nil && proxy.targetsListenerHostPort(dialHost, dialPort)
}

// LoadedExtensions is the loaded extensions, in load order. The slice is
// never changed in place, so a caller may range over it while extensions are
// added or removed.
func (proxy *Proxy) LoadedExtensions() []*extensions.Runtime {
	proxy.extensionsMu.RLock()
	defer proxy.extensionsMu.RUnlock()
	return proxy.Extensions
}

// AddExtension loads runtime after the loaded extensions. Its hooks run on
// the next pair.
func (proxy *Proxy) AddExtension(runtime *extensions.Runtime) {
	proxy.extensionsMu.Lock()
	defer proxy.extensionsMu.Unlock()
	proxy.Extensions = append(slices.Clip(proxy.Extensions), runtime)
}

// RemoveExtension unloads runtime, reporting whether it was loaded. A pair
// that already took the list may still call its hooks.
func (proxy *Proxy) RemoveExtension(runtime *extensions.Runtime) bool {
	proxy.extensionsMu.Lock()
	defer proxy.extensionsMu.Unlock()
	i := slices.Index(proxy.Extensions, runtime)
	if i < 0 {
		return false
	}
	proxy.Extensions = slices.Delete(slices.Clone(proxy.Extensions), i, i+1)
	return true
}

// GetExtension retrieves a loaded extension by its name.
// It returns the extension and true if found, otherwise nil and false.
func (proxy *Proxy) GetExtension(name string) (*extensions.Runtime, bool) {
	for _, ext := range proxy.LoadedExtensions() {
		if ext.MetadataSnapshot().Name == name {
			return ext, true
		}
	}
	return nil, false
}

// NewProxyRequest creates a new domain.ProxyRequest from the request of pair,
// with the pair's UUID, metadata and request time, and dumps the raw request.
func NewProxyRequest(pair *Pair) (*domain.ProxyRequest, error) {
	req, requestId := pair.Request, pair.ID
	if metadata := pair.Metadata; metadata != nil {
		requestTime := pair.Timing.Requested
		if requestTime.IsZero() {
			return nil, fmt.Errorf("request time not set")
		}

		path := req.URL.Path
		if req.URL.RawQuery != "" {
			path = fmt.Sprintf("%s?%s", path, req.URL.RawQuery)
		}

		currentHost := req.Host
		currentURLHost := req.URL.Host
		originalHost := ""

		if host, ok := metadata["original_host_header"].(string); ok && host != "" { // Lua heading override
			originalHost = host
		}

		if originalHost != "" {
			if originalHost != currentHost {
				req.Host = originalHost
			}
			if currentURLHost != "" && currentURLHost != originalHost {
				req.URL.Host = originalHost
			}
		}

		proxyRequest := &domain.ProxyRequest{
			ID:          requestId,
			Scheme:      req.URL.Scheme,
			Method:      req.Method,
			Host:        req.Host,
			Path:        path,
			RequestedAt: requestTime,
			Source:      pair.source(),

			ClientProtocol: pair.clientProtocol(),
			// The request is stored before it goes out, so the origin
			// protocol is the client's until the response names the one
			// that carried it.
			OriginProtocol: cmp.Or(pair.originProtocol, pair.clientProtocol()),
		}
		proxyRequest.SitemapNode = domain.SitemapLeaf(proxyRequest.Scheme, proxyRequest.Host, proxyRequest.Path)

		// The raw text is the request as it goes upstream: the wire form,
		// or a dump of the view for a pair built outside the engine.
		var rawReq []byte
		var err error
		if pair.requestWire != nil {
			rawReq, err = dumpWireRequest(pair.requestWire, req)
		} else {
			rawReq, err = rawhttp.DumpRequest(req)
		}

		req.Host = currentHost
		req.URL.Host = currentURLHost

		if err != nil {
			return nil, fmt.Errorf("dumping request %s body: %w", requestId, err)
		}

		proxyRequest.Raw = domain.RawField(rawReq)
		// The response pipeline goes on changing the request's metadata while
		// the database writer stores this request, so the request gets its own copy.
		proxyRequest.Metadata = maps.Clone(metadata)
		if pair.RequestHighlightSet {
			proxyRequest.HighlightSet = true
			if pair.RequestHighlight != nil {
				v := *pair.RequestHighlight
				proxyRequest.Highlight = &v
			}
		}
		return proxyRequest, nil
	}
	return nil, fmt.Errorf("metadata not set")
}

// NewProxyResponse creates a new domain.ProxyResponse from the pair's response.
// It takes the ID, response time, metadata and route from the pair and dumps
// the raw response.
func NewProxyResponse(pair *Pair) (*domain.ProxyResponse, error) {
	res := pair.Response
	requestId := pair.ID
	if requestId == uuid.Nil {
		return nil, fmt.Errorf("pair has no request id")
	}

	responseTime := pair.Timing.Responded
	if responseTime.IsZero() {
		return nil, fmt.Errorf("pair has no response time")
	}

	var rawRes []byte
	var err error
	// Length is the stored body's length. A response from the origin may
	// have no Content-Length (chunked, or read until close), so it is the
	// payload's length, which is what a Content-Length would say. A response
	// Marasi made carries its length in ContentLength, not in the header, and
	// the dump writes it out.
	length := res.Header.Get("Content-Length")
	if pair.responseWire != nil && !pair.FromMarasi() {
		var payload int
		rawRes, payload, err = dumpWireResponse(pair.responseWire, res)
		length = strconv.Itoa(payload)
	} else {
		rawRes, err = rawhttp.DumpResponse(res)
		if length == "" && res.ContentLength >= 0 {
			length = strconv.FormatInt(res.ContentLength, 10)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("dumping response %s: %w", requestId, err)
	}

	// Default content type when the response has no valid Content-Type header:
	// text/plain for 3xx responses, application/octet-stream otherwise.
	contentType := "application/octet-stream"
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		contentType = "text/plain"
	}
	if ct := res.Header.Get("Content-Type"); ct != "" {
		if isSimpleLowerMediaType(ct) {
			contentType = ct
		} else if parsedType, _, err := mime.ParseMediaType(ct); err == nil {
			contentType = parsedType
		} else {
			log.Printf("warning: parsing content type '%s': %v, using default", ct, err)
		}
	}

	// A failed response chain records its proxy error in the pair's metadata
	// while the database writer may be storing this response, so the
	// response gets its own copy, as the request does.
	metadata := maps.Clone(pair.Metadata)
	if metadata == nil {
		metadata = make(map[string]any)
	}

	var route *domain.RouteSnapshot
	if pair.Route != nil {
		route = pair.Route.Snapshot()
	}

	proxyResponse := &domain.ProxyResponse{
		ID:          requestId,
		Status:      res.Status,
		StatusCode:  res.StatusCode,
		ContentType: contentType,
		Length:      length,
		Raw:         domain.RawField(rawRes),
		Metadata:    metadata,
		RespondedAt: responseTime,
		Route:       route,
		// Empty for a pair that never reached the origin, which keeps the
		// origin protocol stored with the request.
		OriginProtocol: pair.originProtocol,
		GRPCStatus:     responseGRPCStatus(res, dumpedBody(rawRes)),
	}
	if pair.ResponseHighlightSet {
		proxyResponse.HighlightSet = true
		if pair.ResponseHighlight != nil {
			v := *pair.ResponseHighlight
			proxyResponse.Highlight = &v
		}
	}
	return proxyResponse, nil
}

// isSimpleLowerMediaType reports whether s is a plain lowercase MIME
// "type/subtype" with no parameters or whitespace, so mime.ParseMediaType
// would return s unchanged without allocating a parameter map.
func isSimpleLowerMediaType(s string) bool {
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash == len(s)-1 {
		return false
	}
	for i := range len(s) {
		if i == slash {
			continue
		}
		c := s[i]
		if ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') || c == '-' || c == '.' || c == '+' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// dumpedBody is the body of a dumped message: what follows the blank line
// that ends its head, which every dump (HTTP/1.1 or the HTTP/2 text form)
// ends with CRLF CRLF.
func dumpedBody(raw []byte) []byte {
	_, body, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	return body
}

// dbWriterIdleDelay is how long the database writer must go without an item
// before it refreshes the planner statistics that captures have marked due
// (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md). A refresh holds the writer while
// captures queue behind it, so the refresh waits for a pause in traffic.
const dbWriterIdleDelay = 2 * time.Second

// statisticsRefresher is a traffic repository that refreshes its planner
// statistics when captures have marked them due.
type statisticsRefresher interface {
	RefreshStatisticsIfDue()
}

// Every project's repository is a statisticsRefresher.
var _ statisticsRefresher = RepositoryProvider(nil)

// captureBatchWriter is a repository that writes a FIFO slice of captured
// items in one database transaction.
type captureBatchWriter interface {
	WriteCaptureBatch(items []any) (droppedResponses []uuid.UUID, err error)
}

// Every project's repository is a captureBatchWriter.
var _ captureBatchWriter = RepositoryProvider(nil)

// maxDBWriteBatchItems and maxDBWriteBatchBytes bound one coalesced capture
// transaction drained from dbWriteQueue (only items already queued are taken;
// the writer never sleeps to form a batch).
const (
	maxDBWriteBatchItems = 256
	maxDBWriteBatchBytes = 4 << 20
)

// WriteToDB reads from the DBWriteChannel and writes items to their respective repositories.
// It handles proxy traffic, websocket traffic, and log items, in the order they were sent.
// Items are taken off the channel as they arrive and queued in memory up to
// dbWriteQueueBudget, so a sender does not wait for the database while it is slow.
// Once the queue has been empty for dbWriterIdleDelay, it refreshes the traffic
// repository's planner statistics. It returns once the channel is closed, or
// Close stops it, and every item sent before is written.
func (proxy *Proxy) WriteToDB() {
	proxy.dbWriterStarted.Store(true)
	defer proxy.dbWriterDoneOnce.Do(func() {
		if proxy.dbWriterStop != nil {
			proxy.dbWriterStopOnce.Do(func() { close(proxy.dbWriterStop) })
		}
		if proxy.dbWriterDone != nil {
			close(proxy.dbWriterDone)
		}
	})
	budget := proxy.writeQueueBudget
	if budget == 0 {
		budget = dbWriteQueueBudget
	}
	queue := newDBWriteQueue(budget)
	go func() {
		defer queue.close()
		for {
			select {
			case item, ok := <-proxy.DBWriteChannel:
				if !ok {
					return
				}
				queue.push(item)
			case <-proxy.dbWriterStop:
				for {
					select {
					case item, ok := <-proxy.DBWriteChannel:
						if !ok {
							return
						}
						queue.push(item)
					default:
						return
					}
				}
			}
		}
	}()

	delay := proxy.writerIdleDelay
	if delay == 0 {
		delay = dbWriterIdleDelay
	}
	idle := time.NewTimer(delay)
	defer idle.Stop()
	// refresher is the traffic repository as of the last item. A project
	// switch replaces proxy.TrafficRepo once a barrier item is written, so
	// the writer reads it only before writing an item, and the idle branch
	// refreshes the repository last written to.
	var refresher statisticsRefresher
	batchBuf := make([]any, 0, maxDBWriteBatchItems)
	batchBytes := min(maxDBWriteBatchBytes, max(budget/2, 1))
	batchLimit := func() (int, int) {
		if _, ok := proxy.TrafficRepo.(captureBatchWriter); ok {
			return maxDBWriteBatchItems, batchBytes
		}
		return 1, batchBytes
	}
	for {
		items, closed := queue.popBatch(batchBuf, batchLimit)
		if len(items) > 0 {
			refresher, _ = proxy.TrafficRepo.(statisticsRefresher)
			proxy.writeItems(items)
			clear(items)
			batchBuf = items[:0]
			idle.Reset(delay)
			continue
		}
		if closed {
			return
		}
		select {
		case <-queue.ready:
		case <-idle.C:
			// The timer is not reset until the next item, so one idle
			// period refreshes once.
			if refresher != nil {
				refresher.RefreshStatisticsIfDue()
			}
		}
	}
}

// writeItems writes a drained FIFO slice of items in exact order, coalescing
// consecutive pure capture writes into a single transaction when the active
// repository supports WriteCaptureBatch.
func (proxy *Proxy) writeItems(items []any) {
	if len(items) == 1 {
		proxy.writeItem(items[0])
		return
	}
	batcher, ok := proxy.TrafficRepo.(captureBatchWriter)
	if !ok {
		for _, item := range items {
			proxy.writeItem(item)
		}
		return
	}
	sameWS := any(proxy.WebSocketRepo) == any(proxy.TrafficRepo)
	sameStream := any(proxy.StreamRepo) == any(proxy.TrafficRepo)

	i := 0
	for i < len(items) {
		start := i
		for i < len(items) && proxy.canBatchCaptureItem(items[i], sameWS, sameStream) {
			i++
		}
		if i-start >= 2 {
			run := items[start:i]
			dropped, err := batcher.WriteCaptureBatch(run)
			if err != nil {
				// Isolate the failing item by falling back to one-by-one writes.
				for _, item := range run {
					proxy.writeItem(item)
				}
			} else if len(dropped) > 0 && proxy.Logger != nil {
				for _, id := range dropped {
					proxy.Logger.Debug("dropping the response of a deleted pair", "id", id)
				}
			}
			continue
		}
		if i > start {
			proxy.writeItem(items[start])
			continue
		}
		// Non-batchable item (control barrier, launch/Armory request, log, etc.).
		// A barrier may swap proxy.TrafficRepo, so re-resolve batcher afterward.
		proxy.writeItem(items[i])
		i++
		batcher, ok = proxy.TrafficRepo.(captureBatchWriter)
		if !ok {
			for ; i < len(items); i++ {
				proxy.writeItem(items[i])
			}
			return
		}
		sameWS = any(proxy.WebSocketRepo) == any(proxy.TrafficRepo)
		sameStream = any(proxy.StreamRepo) == any(proxy.TrafficRepo)
	}
}

func (proxy *Proxy) canBatchCaptureItem(item any, sameWS, sameStream bool) bool {
	switch cast := item.(type) {
	case *domain.ProxyRequest:
		if _, hasLaunchpad := cast.Metadata["launchpad_id"].(uuid.UUID); hasLaunchpad {
			return false
		}
		if _, hasArmory := cast.Metadata["armory_run_id"].(uuid.UUID); hasArmory {
			return false
		}
		return !proxy.launchIs(cast.ID, func(entry *launchEntry) bool { return entry.claimed })
	case *domain.ProxyResponse:
		return !proxy.launchIs(cast.ID, func(entry *launchEntry) bool { return entry.duplicate })
	case *domain.WebSocketMessage:
		return sameWS
	case *domain.StreamMessage, *domain.StreamedPairRecord:
		return sameStream
	default:
		return false
	}
}

// writeItem writes one DBWriteChannel item to its repository.
func (proxy *Proxy) writeItem(proxyItem any) {
	switch castItem := proxyItem.(type) {
	case *domain.ProxyRequest:
		proxy.writeRequest(castItem)
	case *domain.ProxyResponse:
		// A launch whose pair collided with an existing row must not write over that row.
		if proxy.launchIs(castItem.ID, func(entry *launchEntry) bool { return entry.duplicate }) {
			return
		}
		proxy.writeResponse(castItem)
	case *domain.WebSocketConnection:
		err := proxy.WebSocketRepo.InsertConnection(castItem)
		if err != nil {
			log.Println(err)
		}
	case *domain.WebSocketConnectionUpdate:
		err := proxy.WebSocketRepo.UpdateConnection(&castItem.Connection)
		if err != nil {
			log.Println(err)
		}
	case *domain.WebSocketMessage:
		err := proxy.WebSocketRepo.InsertMessage(castItem)
		if err != nil {
			log.Println(err)
		}
	case *domain.StreamMessage:
		if err := proxy.StreamRepo.InsertStreamMessage(castItem); err != nil {
			log.Println(err)
		}
	case *domain.StreamedPairRecord:
		if err := proxy.StreamRepo.RecordStreamedPair(castItem); err != nil {
			log.Println(err)
		}
	case *domain.Log:
		err := proxy.LogRepo.InsertLog(castItem)
		if err != nil {
			log.Print(err)
		}
		if proxy.OnLog != nil {
			proxy.OnLog(*castItem)
		}
	case *webSocketRequestState:
		// Logged by the waiting caller: a log sent from here could block
		// this writer on its own full channel.
		castItem.err = proxy.applyWebSocketRequestState(castItem.requestID, castItem.state)
		close(castItem.done)
	case *launchOutcomeWrite:
		proxy.finishLaunch(castItem.id)
	case *dbWriteBarrier:
		close(castItem.done)
	default:
		log.Print(castItem)
	}
}

// writeResponse stores a response. The response of a pair deleted while in
// flight, or while Checkpoint held it, is dropped (docs/adr/2026-10-14-deleting-a-pair-deletes-everything-it-owns.md): that is not an
// error, so it is logged at debug only.
func (proxy *Proxy) writeResponse(response *domain.ProxyResponse) {
	err := proxy.TrafficRepo.InsertResponse(response)
	switch {
	case errors.Is(err, domain.ErrPairNotFound):
		if proxy.Logger != nil {
			proxy.Logger.Debug("dropping the response of a deleted pair", "id", response.ID)
		}
	case err != nil:
		log.Println(err)
	}
}

// writeRequest stores a request and links it to its launchpad and Armory run.
// It runs on the database writer.
func (proxy *Proxy) writeRequest(request *domain.ProxyRequest) {
	if err := proxy.insertRequestAndLinkLaunch(request); err != nil {
		log.Println(err)
		if proxy.launchIs(request.ID, func(entry *launchEntry) bool { return entry.claimed }) {
			if _, getErr := proxy.TrafficRepo.GetMetadata(request.ID); getErr == nil {
				// The UUID is taken. A launch must not write over that pair.
				proxy.recordLaunchFailure(request.ID, domain.LaunchReasonDuplicateID)
			}
		}
		return
	}

	if runID, ok := request.Metadata["armory_run_id"].(uuid.UUID); ok {
		if proxy.Armory == nil {
			log.Printf("linking request to armory run: armory service is not configured")
		} else if repo := proxy.Armory.Repo(); repo == nil {
			log.Printf("linking request to armory run: armory repository is not configured")
		} else {
			if err := repo.CreateArmoryEntry(&domain.ArmoryEntry{RunID: runID, RequestID: request.ID}); err != nil {
				log.Printf("linking request to armory run: %v", err)
			}
		}
	}
}

// insertRequestAndLinkLaunch stores a request and, for a launch, links it
// to its launchpad. A launch's pair is written and linked under launchMu, so
// it cannot join a selection between a guarded operation's pending-launch
// check and its repository call (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md). A failed link is logged; a failed
// insert is returned.
func (proxy *Proxy) insertRequestAndLinkLaunch(request *domain.ProxyRequest) error {
	launchpadID, launch := request.Metadata["launchpad_id"].(uuid.UUID)
	if !launch {
		return proxy.TrafficRepo.InsertRequest(request)
	}
	proxy.launchMu.Lock()
	defer proxy.launchMu.Unlock()
	if err := proxy.TrafficRepo.InsertRequest(request); err != nil {
		return err
	}
	if err := proxy.LaunchpadRepo.LinkRequestToLaunchpad(request.ID, launchpadID); err != nil {
		log.Printf("linking request to launchpad: %v", err)
	}
	return nil
}

func (proxy *Proxy) registerPairCorrelation(token string) *pairCorrelation {
	slot := &pairCorrelation{}
	proxy.pairCorrMu.Lock()
	if proxy.pairCorrs == nil {
		proxy.pairCorrs = make(map[string]*pairCorrelation)
	}
	proxy.pairCorrs[token] = slot
	proxy.pairCorrMu.Unlock()
	return slot
}

func (proxy *Proxy) resolvePairCorrelation(token string, id uuid.UUID) {
	if token == "" || id == uuid.Nil {
		return
	}
	proxy.pairCorrMu.Lock()
	slot := proxy.pairCorrs[token]
	proxy.pairCorrMu.Unlock()
	if slot != nil {
		slot.resolve(id)
	}
}

func (proxy *Proxy) unregisterPairCorrelation(token string) {
	proxy.pairCorrMu.Lock()
	delete(proxy.pairCorrs, token)
	proxy.pairCorrMu.Unlock()
}

func (proxy *Proxy) flushDBWrites() {
	if !proxy.dbWriterStarted.Load() || proxy.DBWriteChannel == nil {
		return
	}

	barrier := &dbWriteBarrier{done: make(chan struct{})}
	if proxy.queueDBWrite(barrier) {
		proxy.awaitDBWrite(barrier.done)
	}
}

func (proxy *Proxy) flushDBWritesContext(ctx context.Context) {
	if !proxy.dbWriterStarted.Load() || proxy.DBWriteChannel == nil {
		return
	}
	barrier := &dbWriteBarrier{done: make(chan struct{})}
	if !proxy.queueDBWrite(barrier) {
		return
	}
	select {
	case <-barrier.done:
	case <-proxy.dbWriterDone:
	case <-ctx.Done():
	}
}

// queueDBWrite sends item to the database writer. It reports false, and drops
// item, once Close stopped the writer: the project is closed.
func (proxy *Proxy) queueDBWrite(item any) bool {
	select {
	case <-proxy.dbWriterStop:
		return false
	default:
	}
	select {
	case proxy.DBWriteChannel <- item:
		return true
	case <-proxy.dbWriterStop:
		return false
	}
}

// awaitDBWrite waits for the writer to close done, and reports false when it
// stopped without doing so.
func (proxy *Proxy) awaitDBWrite(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-proxy.dbWriterDone:
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// stopDBWriter ends the database writer after what it was sent is written,
// and waits for it.
func (proxy *Proxy) stopDBWriter() {
	if proxy.dbWriterStop == nil || !proxy.dbWriterStarted.Load() {
		return
	}
	proxy.dbWriterStopOnce.Do(func() { close(proxy.dbWriterStop) })
	<-proxy.dbWriterDone
}

// DBWriterRunning reports whether the background WriteToDB loop is active.
func (proxy *Proxy) DBWriterRunning() bool {
	if proxy == nil || !proxy.dbWriterStarted.Load() {
		return false
	}
	if proxy.dbWriterStop != nil {
		select {
		case <-proxy.dbWriterStop:
			return false
		default:
		}
	}
	return true
}

// WriteLog creates a new log entry and sends it to the DBWriteChannel.
// It accepts a level, a message, and optional functions to modify the log entry.
func (proxy *Proxy) WriteLog(level string, message string, options ...func(log *domain.Log) error) error {
	switch level {
	case "DEBUG":
	case "INFO":
	case "WARN":
	case "ERROR":
	case "FATAL":
	default:
		return fmt.Errorf("level should be either: debug, info, warn, error, fatal")
	}
	uuid, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generating new uuid: %w", err)
	}
	log := domain.Log{
		ID:        uuid,
		Level:     level,
		Message:   message,
		Timestamp: time.Now(),
	}
	for _, option := range options {
		err := option(&log)
		if err != nil {
			return fmt.Errorf("applying log option: %w", err)
		}
	}
	proxy.queueDBWrite(&log)
	return nil
}

// GetListener binds address:port and wraps the socket with WrapListener.
func (proxy *Proxy) GetListener(address string, port string) (net.Listener, error) {
	rawListener, err := proxy.Listen(address, port)
	if err != nil {
		return nil, err
	}
	return proxy.WrapListener(rawListener), nil
}

// Listen binds the TCP socket a proxy listener serves from.
func (proxy *Proxy) Listen(address string, port string) (net.Listener, error) {
	rawListener, err := net.Listen("tcp", net.JoinHostPort(address, port))
	if err != nil {
		return nil, fmt.Errorf("setting up listener on address:port %s:%s: %w", address, port, err)
	}
	return rawListener, nil
}

// WrapListener makes rawListener, a bound TCP socket, the proxy listener:
// it stacks the listener wrappers and points proxy.Client at its address.
// The socket may come from Listen or from another process.
func (proxy *Proxy) WrapListener(rawListener net.Listener) net.Listener {
	addr := rawListener.Addr().(*net.TCPAddr)

	if addr.IP.IsUnspecified() {
		proxy.Addr = "127.0.0.1"
	} else {
		proxy.Addr = addr.IP.String()
	}
	proxy.Port = fmt.Sprintf("%d", addr.Port)

	muxListener := listener.NewProtocolMuxListener(rawListener, nil)
	muxListener.WrapConn = func(conn net.Conn) net.Conn { return proxy.trackConnection(conn, true) }
	marasiListener := listener.NewMarasiListener(muxListener)

	proxy.WriteLog("INFO", fmt.Sprintf("Marasi Service Started on %s", rawListener.Addr().String()))

	hostPort := net.JoinHostPort(proxy.Addr, proxy.Port)
	parsedURL, err := url.Parse(fmt.Sprintf("http://%s", hostPort))
	if err != nil {
		log.Fatal(fmt.Errorf("error parsing proxy URL: %w", err))
	}

	proxy.Logger.Info("Proxy Client Configured", "url", parsedURL.String())
	parsedURL.User = url.UserPassword("marasi", proxy.clientWorkToken)

	// Compression stays off so launch and Armory requests gain no Accept-Encoding.
	transport := &http.Transport{
		Proxy:              http.ProxyURL(parsedURL),
		TLSClientConfig:    proxy.MarasiClientTLSConfig,
		DisableCompression: true,
		GetProxyConnectHeader: func(ctx context.Context, _ *url.URL, _ string) (http.Header, error) {
			if core.IsExtensionOrigin(ctx) {
				return http.Header{core.ExtensionOriginHeader: {"1"}}, nil
			}
			return nil, nil
		},
	}
	proxy.Client.Transport = &selfClientTransport{
		proxy: proxy,
		base:  transport,
	}
	return marasiListener
}

// ActiveListenerAddress returns the bound address of the listener currently
// served by the proxy.
func (proxy *Proxy) ActiveListenerAddress() (string, bool) {
	proxy.listenerMu.Lock()
	defer proxy.listenerMu.Unlock()
	if proxy.activeListener == nil {
		return "", false
	}
	return proxy.activeListener.Addr().String(), true
}

// Serve starts the proxy and begins accepting connections on the provided listener.
// It also starts the database writer goroutine.
func (proxy *Proxy) Serve(activeListener net.Listener) error {
	if proxy.dbWriterStarted.CompareAndSwap(false, true) {
		go proxy.WriteToDB()
	}
	// Binding queues "Marasi Service Started" before the writer runs. Publish
	// it before the listener reports ready, or a subscriber can see it late.
	proxy.flushDBWrites()
	proxy.dialer.Store(proxy.newOriginDialer())
	proxy.listenerMu.Lock()
	// Close marks the engine closing before it takes listenerMu to close
	// the active listener. A Serve that gets here after that would serve a
	// listener Close never sees, so it closes it and stops instead.
	if proxy.engine.closing.Load() {
		proxy.listenerMu.Unlock()
		if err := activeListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return err
		}
		return nil
	}
	proxy.activeListener = activeListener
	serveDone := make(chan struct{})
	proxy.activeServeDone = serveDone
	proxy.listenerMu.Unlock()
	defer func() {
		proxy.listenerMu.Lock()
		close(serveDone)
		if proxy.activeListener == activeListener {
			proxy.activeListener = nil
		}
		proxy.listenerMu.Unlock()
	}()

	return proxy.engine.serve(activeListener)
}

// Close shuts down the proxy and closes the database connection.
func (proxy *Proxy) Close() error {
	return proxy.close(context.Background(), true)
}

// CloseTransport stops listeners and live connections without closing the
// open project's database. The service project lifecycle closes that resource.
func (proxy *Proxy) CloseTransport() error {
	return proxy.CloseTransportContext(context.Background())
}

// CloseTransportContext allows traffic to finish until ctx expires, then
// interrupts network work and joins its handlers before flushing persistence.
func (proxy *Proxy) CloseTransportContext(ctx context.Context) error {
	return proxy.close(ctx, false)
}

func (proxy *Proxy) close(ctx context.Context, closeDatabase bool) error {
	stopForceClose := context.AfterFunc(ctx, proxy.ForceCloseTransport)
	defer stopForceClose()
	// A stop interrupts pending launches instead of waiting for them, and
	// records their outcomes while the project and its writer are still open.
	proxy.InterruptLaunches()
	proxy.launchConnMu.Lock()
	proxy.launchConnClosing = true
	proxy.launchConnMu.Unlock()
	proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
	proxy.webSocketLifecycleMu.Lock()
	proxy.webSocketsClosing = true
	proxy.webSocketLifecycleMu.Unlock()

	proxy.engine.startClose()

	var listenerErr error
	proxy.listenerMu.Lock()
	serveDone := proxy.activeServeDone
	if proxy.activeListener != nil {
		listenerErr = proxy.activeListener.Close()
		if errors.Is(listenerErr, net.ErrClosed) {
			listenerErr = nil
		}
	}
	proxy.listenerMu.Unlock()

	proxy.closeLaunchpadWebSockets()
	proxy.DropAllCheckpoint()
	// A streamed pair, as an SSE or gRPC stream, can go on for as long as
	// its peers keep it open; it is cancelled, so the engine's close does
	// not wait on it.
	proxy.streamedClosing.Store(true)
	webSocketErr := proxy.CloseLiveTrafficAndFlush()
	if proxy.Armory != nil {
		proxy.Armory.Shutdown()
	}
	if serveDone != nil {
		<-serveDone
	}
	proxy.engine.waitClosed()
	// Join accepted sockets too, including not-yet-scheduled handlers.
	proxy.connectionSessions.Wait()
	proxy.ForceCloseTransport()
	proxy.flushDBWrites()
	var databaseErr error
	if closeDatabase {
		// Before the database closes: an idle writer refreshes statistics.
		proxy.stopDBWriter()
	}
	if closeDatabase && proxy.DBCloser != nil {
		if proxy.Logger != nil {
			proxy.Logger.Info("Closing database connection")
		}
		databaseErr = proxy.DBCloser.Close()
	}

	return errors.Join(listenerErr, webSocketErr, databaseErr)
}

// Track sockets before protocol inspection or TLS handshakes so forced shutdown
// also interrupts clients and upstreams that have not sent HTTP headers yet.
// Inbound sockets are watched and indexed by client address so a client disconnect can cancel its request.
func (proxy *Proxy) trackConnection(conn net.Conn, inbound bool) net.Conn {
	var client *clientConnection
	clientAddress := canonicalClientAddr(conn.RemoteAddr().String())
	if inbound {
		client = &clientConnection{
			WatchedConn: listener.NewWatchedConnection(conn),
			served:      make(chan struct{}),
		}
		conn = client.WatchedConn
	}
	proxy.connectionMu.Lock()
	if inbound {
		proxy.connectionSessions.Add(1)
		proxy.clientConnections[clientAddress] = client
	}
	proxy.connections[conn] = struct{}{}
	closing := proxy.connectionsClosing
	proxy.connectionMu.Unlock()
	if closing {
		conn.Close()
	}
	return listener.NewTrackedConnection(conn, func() {
		proxy.connectionMu.Lock()
		delete(proxy.connections, conn)
		unclaimed := inbound && !client.serving
		if unclaimed && proxy.clientConnections[clientAddress] == client {
			delete(proxy.clientConnections, clientAddress)
		}
		proxy.connectionMu.Unlock()
		if unclaimed {
			client.markServed()
		}
		if inbound {
			proxy.connectionSessions.Done()
		}
	})
}

// watchClient cancels the request context when its client disconnects while the request
// is in flight, which interrupts its hooks. The proxy has read the body whole by now, so
// the watch never takes body bytes. A body cut short is not watched: what is left on the
// socket is not a request, and the round trip fails on the body's read error instead.
func (proxy *Proxy) watchClient(req *http.Request, ending BodyEnding) {
	// The HTTP/2 engine reads its client connection all along, and ends a
	// stream's context when the stream or the connection ends.
	// A body forwarded as it arrives is still being read from the client.
	if ending == BodyCutShort || ending == BodyTooLarge || req.ProtoMajor == 2 {
		return
	}
	conn := proxy.clientConnection(req.RemoteAddr)
	if conn == nil {
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	*req = *req.WithContext(ctx)
	conn.Watch(cancel)
}

// clientConnection returns the client connection for remoteAddr, or nil when the
// client did not come through the proxy listener.
func (proxy *Proxy) clientConnection(remoteAddr string) *clientConnection {
	proxy.connectionMu.Lock()
	defer proxy.connectionMu.Unlock()
	return proxy.clientConnections[canonicalClientAddr(remoteAddr)]
}

// claimClientConnection hands ownership of the tracked client connection at
// remoteAddr to the engine's connection handler, so it stays indexed and its
// served channel stays open until the handler returns.
func (proxy *Proxy) claimClientConnection(remoteAddr string) *clientConnection {
	proxy.connectionMu.Lock()
	defer proxy.connectionMu.Unlock()
	client := proxy.clientConnections[canonicalClientAddr(remoteAddr)]
	if client != nil {
		client.serving = true
	}
	return client
}

// finishClientConnection removes a claimed client connection from the index
// and signals that its engine handler has returned, after every stream and
// streamed pair on it has finished and queued its capture.
func (proxy *Proxy) finishClientConnection(remoteAddr string, client *clientConnection) {
	if client == nil {
		return
	}
	clientAddress := canonicalClientAddr(remoteAddr)
	proxy.connectionMu.Lock()
	if proxy.clientConnections[clientAddress] == client {
		delete(proxy.clientConnections, clientAddress)
	}
	proxy.connectionMu.Unlock()
	client.markServed()
}

func (proxy *Proxy) dialTransport(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(proxy.transportContext, cancel)
	defer stop()
	defer cancel()
	dialer := &net.Dialer{
		Resolver: proxy.getOriginResolver(),
	}
	var (
		blockedMu  sync.Mutex
		blockedErr error
	)
	if core.IsExtensionOrigin(ctx) {
		if controlAddr := proxy.activeControlListenerAddress(); controlAddr != "" {
			dialer.Control = func(_, resolvedAddr string, _ syscall.RawConn) error {
				err := checkPeerNotControlListener(resolvedAddr, controlAddr, localInterfaceIPs)
				if err != nil {
					blockedMu.Lock()
					if blockedErr == nil {
						blockedErr = err
					}
					blockedMu.Unlock()
				}
				return err
			}
		}
	}
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		blockedMu.Lock()
		bErr := blockedErr
		blockedMu.Unlock()
		if bErr != nil {
			return nil, bErr
		}
		return nil, err
	}
	return proxy.trackConnection(conn, false), nil
}

// ForceCloseTransport interrupts network work without releasing handler ownership.
// Full shutdown still joins those handlers before closing persistence.
func (proxy *Proxy) ForceCloseTransport() {
	proxy.cancelTransport()
	proxy.connectionMu.Lock()
	proxy.connectionsClosing = true
	connections := make([]net.Conn, 0, len(proxy.connections))
	for conn := range proxy.connections {
		connections = append(connections, conn)
	}
	proxy.connectionMu.Unlock()
	for _, conn := range connections {
		// Interrupt I/O without releasing the handler's wait count.
		conn.Close()
	}
}
