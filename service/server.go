package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/migrationbackup"
	"github.com/tfkr-ae/marasi/internal/update"
	"github.com/tfkr-ae/marasi/localstore"
)

const eventHeartbeatInterval = 15 * time.Second

// processRunID identifies this process: it is drawn once when the process
// starts, so it stays the same for the process's life and differs after any
// start, including a restart after a crash. It is a UUID, so it has no '.'.
var processRunID = uuid.NewString()

// Server serves a service instance's control API.
type Server struct {
	mux               *http.ServeMux    // control API routes
	events            *eventBroadcaster // live traffic event fan-out
	heartbeatInterval time.Duration     // idle SSE comment interval
	proxy             *marasi.Proxy
	listener          ListenerLifecycle
	projects          *ProjectLifecycle
	chrome            *Chrome
	upstreamProxies   *UpstreamProxies
	machineSettings   *MachineSettings
	localStore        *localStoreHandle
	ownsLocalStore    bool
	version           string
	updates           *Updates
	installer         *updateInstaller
	// announced is the update last announced in update.available.
	announcedMu sync.Mutex
	announced   string
	instance    string
	project     string
	// exit closes event streams and stops the instance.
	exit func()
	// restartMu guards restart and restarting.
	restartMu  sync.Mutex
	restart    SuccessorStart
	restarting bool
	// control is the control listener's network address, nil until
	// EnableControlAddress.
	control *ControlAddress
	// interfaces reads the instance machine's network interfaces.
	interfaces func() ([]hostInterface, error)
	// runID identifies the process serving this instance; see RunID.
	runID string
	// exportTempDir overrides os.TempDir for project export staging files in tests.
	exportTempDir string
	// mounts are the muxes that mux hands requests on to.
	mounts []mountedMux
}

// mountedMux is a mux behind the control API's own. prefix is what is taken
// off a path before mux sees it. The coverage test reads every route the
// control API serves from these.
type mountedMux struct {
	prefix string
	mux    *http.ServeMux
}

// mount serves prefix from mux, which sees paths without it.
func (s *Server) mount(prefix string, mux *http.ServeMux) {
	s.mounts = append(s.mounts, mountedMux{prefix: prefix, mux: mux})
	s.mux.Handle(prefix+"/", http.StripPrefix(prefix, mux))
}

// RunID identifies the process serving this instance. Every Server in one
// process returns the same value, and a new process returns a new one, so a
// client that sees it change knows the instance restarted.
func (s *Server) RunID() string {
	return s.runID
}

// NewServer creates a control API server for proxy.
// stop runs after a POST /service/stop, once event streams have been closed.
func NewServer(proxy *marasi.Proxy, listener ListenerLifecycle, projects *ProjectLifecycle, stop func(), version, instance, project string) *Server {
	mux := http.NewServeMux()
	events := newEventBroadcaster()
	chromeLog := io.Writer(io.Discard)
	if listener != nil {
		if broadcaster, logWriter := listener.controlEvents(); broadcaster != nil {
			events = broadcaster
			if logWriter != nil {
				chromeLog = logWriter
			}
		}
	}
	var configDir string
	if proxy != nil {
		configDir = proxy.ConfigDir
	}
	var (
		localStore     *localStoreHandle
		ownsLocalStore bool
	)
	if projects != nil {
		localStore = projects.localStore
	} else {
		localStore = newLocalStoreHandle(configDir)
		ownsLocalStore = true
		if proxy != nil && strings.TrimSpace(configDir) != "" {
			proxy.SetLocalStoreProvider(localStore.get)
		}
	}
	chrome := NewChrome(proxy, listener, chromeLog)
	chrome.events = events
	chrome.localStore = localStore
	upstreamProxies := newUpstreamProxies(configDir, localStore, events, proxy)
	machineSettings := newMachineSettings(configDir, localStore, proxy, events)
	server := &Server{
		mux:               mux,
		events:            events,
		heartbeatInterval: eventHeartbeatInterval,
		proxy:             proxy,
		listener:          listener,
		projects:          projects,
		chrome:            chrome,
		upstreamProxies:   upstreamProxies,
		machineSettings:   machineSettings,
		localStore:        localStore,
		ownsLocalStore:    ownsLocalStore,
		installer:         newUpdateInstaller(),
		version:           version,
		instance:          instance,
		project:           project,
		interfaces:        readHostInterfaces,
		runID:             processRunID,
	}
	if proxy != nil {
		proxy.SetControlListenerAddressProvider(func() string {
			if addr := server.controlListenerAddress(); addr != nil {
				return *addr
			}
			return ""
		})
	}
	if projects != nil {
		projects.opening = func(path string) {
			events.publish("project.opening", struct {
				Project string `json:"project"`
			}{Project: path})
		}
		projects.backingUp = func(path string) {
			events.publish("project.backing_up", struct {
				Project string `json:"project"`
			}{Project: path})
		}
		projects.upgrading = func(path string, step db.MigrationStep) {
			events.publish("project.upgrading", struct {
				Project   string `json:"project"`
				Migration string `json:"migration"`
				Applied   int    `json:"applied"`
				Total     int    `json:"total"`
			}{Project: path, Migration: step.Migration, Applied: step.Applied, Total: step.Total})
		}
		projects.openingFailed = func(path string, err error) {
			events.publish("project.opening_failed", struct {
				Project string `json:"project"`
				Error   string `json:"error"`
			}{Project: path, Error: err.Error()})
		}
		// A listener that bound the project did this before its first open.
		if projects.opened == nil {
			bindProjectEvents(projects, events)
		}
		projects.waiting = func(target string, waits []ProjectWait) {
			events.publish("project.waiting", struct {
				Project    string        `json:"project"`
				WaitingFor []ProjectWait `json:"waiting_for"`
			}{Project: target, WaitingFor: waits})
		}
		projects.jobEvents.install(jobPublisher{
			progress: func(path string, job db.JobState) {
				events.publish("job.progress", struct {
					Name    domain.JobName `json:"name"`
					Project string         `json:"project"`
					Done    int64          `json:"done"`
					Total   int64          `json:"total"`
				}{Name: job.Name, Project: path, Done: job.Done, Total: job.Total})
			},
			complete: func(path string, name domain.JobName, searchIndexComplete bool) {
				events.publish("job.complete", struct {
					Name    domain.JobName `json:"name"`
					Project string         `json:"project"`
				}{Name: name, Project: path})
				// Announced for one more release, for clients that do not
				// read job.complete yet (docs/adr/2026-10-14-background-jobs-save-their-state.md), once traffic reads
				// report index.complete true.
				if searchIndexComplete {
					events.publish("traffic.index_complete", struct {
						Project string `json:"project"`
					}{Project: path})
				}
			},
		})
	}
	server.exit = func() {
		server.dropPendingCheckpoint()
		server.Close()
		stop()
	}
	serviceMux := http.NewServeMux()
	addServiceRoutes(serviceMux, server.serveStatus, server.serveRestart, server.exit)
	addMachineSettingsRoutes(serviceMux, server.machineSettings)
	server.mount("/service", serviceMux)
	addRoutes(mux, projects, server.RunID, proxy, chrome, events, localStore)
	listenerMux := http.NewServeMux()
	listenerMux.HandleFunc("/status", server.serveListenerStatus)
	listenerMux.HandleFunc("/start", server.serveListenerStart)
	listenerMux.HandleFunc("/stop", server.serveListenerStop)
	listenerMux.HandleFunc("/update", server.serveListenerUpdate)
	listenerMux.HandleFunc("/interfaces", server.serveListenerInterfaces)
	server.mount("/listener", listenerMux)
	projectMux := http.NewServeMux()
	projectMux.HandleFunc("/open", server.serveProjectOpen)
	projectMux.HandleFunc("/list", server.serveProjectList)
	projectMux.HandleFunc("/rename", server.serveProjectRename)
	projectMux.HandleFunc("/duplicate", server.serveProjectDuplicate)
	projectMux.HandleFunc("/delete", server.serveProjectDelete)
	admittingMux{ServeMux: projectMux, projects: projects, runID: server.RunID}.HandleFunc("/export", server.serveProjectExport)
	admittingMux{ServeMux: projectMux, projects: projects, runID: server.RunID}.HandleFunc("GET /bootstrap", server.serveProjectBootstrap)
	server.mount("/project", projectMux)
	mux.HandleFunc("/events", server.serveEvents)
	addUpdateRoutes(mux, server)
	addUpstreamProxyRoutes(mux, admittingMux{ServeMux: mux, projects: projects, runID: server.RunID}, upstreamProxies)
	// Partition /rigs into disjoint sub-muxes so wildcard installation
	// routes like GET /rigs/{id}/assets/{path...} never conflict in
	// http.ServeMux with static subtrees (/rigs/library/*, /rigs/trust/*,
	// /rigs/contract, /rigs/validate).
	extInstallMux := http.NewServeMux()
	addExtensionPackageRoutes(admittingMux{ServeMux: extInstallMux, projects: projects, runID: server.RunID}, extInstallMux, projects, server.RunID, proxy, events)
	extLibraryMux := http.NewServeMux()
	addExtensionLibraryRoutes(extLibraryMux, localStore, projects, server.RunID, proxy, events)
	extTrustMux := http.NewServeMux()
	addExtensionTrustRoutes(extTrustMux, localStore, projects, server.RunID, events)
	extAuthoringMux := http.NewServeMux()
	addExtensionAuthoringRoutes(extAuthoringMux)
	for _, rigMux := range []*http.ServeMux{extInstallMux, extLibraryMux, extTrustMux, extAuthoringMux} {
		server.mounts = append(server.mounts, mountedMux{mux: rigMux})
	}
	mux.Handle("/rigs", extInstallMux)
	mux.Handle("/rigs/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rigs/library" || strings.HasPrefix(r.URL.Path, "/rigs/library/"):
			extLibraryMux.ServeHTTP(w, r)
		case r.URL.Path == "/rigs/trust" || strings.HasPrefix(r.URL.Path, "/rigs/trust/"):
			extTrustMux.ServeHTTP(w, r)
		case r.URL.Path == "/rigs/contract" || r.URL.Path == "/rigs/validate":
			extAuthoringMux.ServeHTTP(w, r)
		default:
			extInstallMux.ServeHTTP(w, r)
		}
	}))
	mux.Handle(mcpPath, server.mcpHandler(builtMCPTools))
	return server
}

// instanceOnly is why the tools that run the instance itself take no
// project_token.
const instanceOnly = "changes the service instance, not the open project"

// listenerAddressInput is the body of POST /listener/start and
// /listener/update.
type listenerAddressInput struct {
	Address string `json:"address" jsonschema:"hostname or IP address on the instance machine, without a port: 127.0.0.1 for clients on that machine, or one from listener_interfaces"`
	Port    uint16 `json:"port" jsonschema:"TCP port; 0 picks a free one"`
}

var _ = declareTool(routeTool[noInput, ListenerStatus](toolSpec{
	name:   "listener_status",
	route:  "GET /listener/status",
	effect: toolReads,
	description: `Status and address of the proxy listener, where browsers and other clients send the traffic Marasi captures. ` +
		`proxy_listener is null while it is stopped, and then nothing is captured. service_status has the same address.`,
}))

var _ = declareTool(routeTool[listenerAddressInput, ListenerStatus](toolSpec{
	name:           "listener_start",
	route:          "POST /listener/start",
	effect:         toolChanges,
	noProjectToken: instanceOnly,
	description: `Start the proxy listener, to capture traffic from clients that use it as their proxy. Read the bound address from proxy_listener in the result. ` +
		`An address beyond loopback lets other machines use the proxy, with no password. ` +
		`Fails with listener_already_active when it runs (move it with listener_update), and with listener_unavailable when the port is taken or the address is not on the instance machine.`,
}))

var _ = declareTool(routeTool[listenerAddressInput, ListenerStatus](toolSpec{
	name:           "listener_update",
	route:          "POST /listener/update",
	effect:         toolDestroys, // live WebSocket connections close
	noProjectToken: instanceOnly,
	description: `Move the running proxy listener to another address or port. Give both, also the one that stays. Live WebSocket connections through it close, and clients must be pointed at the new address. ` +
		`When the new address cannot be bound it fails with listener_unavailable, and the old one keeps running. Fails with listener_inactive when it is stopped: use listener_start.`,
}))

var _ = declareTool(routeTool[noInput, ListenerStatus](toolSpec{
	name:           "listener_stop",
	route:          "POST /listener/stop",
	effect:         toolDestroys,
	noProjectToken: instanceOnly,
	description: `Stop the proxy listener, so Marasi captures no more traffic. Clients that still use it as their proxy lose their connection, live WebSockets close, and launches fail until listener_start. ` +
		`The project and the instance stay open. Stopping a stopped one succeeds.`,
}))

func (s *Server) serveListenerStatus(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, r, http.StatusOK, s.listener.Status())
}

func (s *Server) serveListenerStart(w http.ResponseWriter, r *http.Request) {
	serveListenerChange(w, r, s.listener.Start)
}

// serveListenerChange decodes listener settings and answers with the status
// change leaves the proxy listener in.
func serveListenerChange(w http.ResponseWriter, r *http.Request, change func(context.Context, ListenerSettings) (ListenerStatus, error)) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	settings, err := decodeListenerSettings(r)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	status, err := change(r.Context(), settings)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, status)
}

func (s *Server) serveListenerStop(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	if !emptyRequestBody(r) {
		writeListenerError(w, r, errInvalidListenerRequest)
		return
	}
	status, err := s.listener.Stop(r.Context())
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, status)
}

func (s *Server) serveListenerUpdate(w http.ResponseWriter, r *http.Request) {
	serveListenerChange(w, r, s.listener.Update)
}

var errInvalidListenerRequest = errors.New("invalid listener request")

func decodeListenerSettings(r *http.Request) (ListenerSettings, error) {
	fields, err := decodeListenerFields(r)
	if err != nil {
		return ListenerSettings{}, err
	}
	return listenerSettingsFrom(fields)
}

// decodeListenerFields decodes a listener request body, a single JSON
// object, into its fields.
func decodeListenerFields(r *http.Request) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return nil, errInvalidListenerRequest
	}
	return fields, nil
}

// listenerSettingsFrom reads the address and port of a listener request,
// which must be its only fields.
func listenerSettingsFrom(fields map[string]json.RawMessage) (ListenerSettings, error) {
	if len(fields) != 2 {
		return ListenerSettings{}, errInvalidListenerRequest
	}
	var settings ListenerSettings
	for name, raw := range fields {
		switch name {
		case "address":
			var address string
			if err := json.Unmarshal(raw, &address); err != nil || address == "" {
				return ListenerSettings{}, errInvalidListenerRequest
			}
			settings.Address = &address
		case "port":
			var port int
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return ListenerSettings{}, errInvalidListenerRequest
			}
			if err := json.Unmarshal(raw, &port); err != nil || port < 0 || port > 65535 {
				return ListenerSettings{}, errInvalidListenerRequest
			}
			value := uint16(port)
			settings.Port = &value
		default:
			return ListenerSettings{}, errInvalidListenerRequest
		}
	}
	if settings.Address == nil || settings.Port == nil {
		return ListenerSettings{}, errInvalidListenerRequest
	}
	return settings, nil
}

func writeListenerError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	code := "internal_server_error"
	switch {
	case errors.Is(err, errInvalidListenerRequest):
		status, code = http.StatusBadRequest, "invalid_listener_request"
	case errors.Is(err, ErrListenerAlreadyActive):
		status, code = http.StatusConflict, "listener_already_active"
	case errors.Is(err, ErrListenerInactive):
		status, code = http.StatusConflict, "listener_inactive"
	case errors.Is(err, ErrListenerUnavailable):
		status, code = http.StatusConflict, "listener_unavailable"
	}
	writeErrorCode(w, r, status, code)
}

// projectOpenInput is the body of POST /project/open.
type projectOpenInput struct {
	Name string `json:"name,omitempty" jsonschema:"name of a project in the instance's projects folder, from project_list; pass either name or path"`
	Path string `json:"path,omitempty" jsonschema:"absolute path on the instance machine, ending in .marasi, of a project kept elsewhere; its folder must exist"`
}

// projectOpenResult is the body of POST /project/open: the canonical path of
// the project now open.
type projectOpenResult struct {
	Project string `json:"project"`
}

var _ = declareTool(routeTool[projectOpenInput, projectOpenResult](toolSpec{
	name:           "project_open",
	route:          "POST /project/open",
	effect:         toolDestroys, // it ends the open project's connections and launches
	noProjectToken: "chooses which project is open, whichever was before",
	description: `Open or create a project, and switch this instance to it. A project that does not exist is created, so check the spelling against project_list to open one you have. ` +
		`Traffic is captured into the new project from then on, and every project_token from before is stale: call service_status for the new one. Opening the project that is already open changes nothing. ` +
		`The switch closes the old project's WebSockets and other upgraded connections, cancels its streamed calls and interrupts its launches and Workshop runs. ` +
		`It waits, without a limit, while Checkpoint holds traffic: forward or drop that first (checkpoint_list). ` +
		`project_busy means an Armory run is active; project_already_open means another Marasi instance has the project; newer_marasi_required means a newer Marasi has used the project, so this one must be updated to open it; project_upgrade_failed means a schema upgrade failed (the message says whether the pre-upgrade copy was restored).`,
}))

func (s *Server) serveProjectOpen(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	path, name, err := decodeProjectOpen(r)
	if err != nil {
		writeProjectError(w, r, err)
		return
	}
	if s.projects == nil {
		writeProjectError(w, r, errors.New("project open not configured"))
		return
	}
	if name != "" {
		// A name means a project in this instance's config dir, so a remote
		// CLI gets the same project a local one on the instance machine would.
		if path, err = ResolveNamedProjectPath(s.projects.configDir, name); err != nil {
			writeProjectError(w, r, err)
			return
		}
	}
	if err := s.projects.Open(r.Context(), path); err != nil {
		writeProjectError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, projectOpenResult{Project: path})
}

var _ = declareTool(routeTool[noInput, ProjectList](toolSpec{
	name:   "project_list",
	route:  "GET /project/list",
	effect: toolReads,
	description: `List the named projects on the instance machine: name, path, when each was last modified, its size on disk and its number of pairs. ` +
		`Only projects in the instance's own projects folder are listed; service_status says which project is open, wherever it is. ` +
		`project_bytes and pairs are null when they cannot be read, such as while another Marasi writes to the project.`,
}))

// serveProjectList lists the named projects in the instance's config dir,
// with the same rows as the CLI's local project list.
func (s *Server) serveProjectList(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	if s.projects == nil {
		writeProjectError(w, r, errors.New("project list not configured"))
		return
	}
	items, err := ListProjects(s.projects.configDir)
	if err != nil {
		writeJSON(w, r, http.StatusInternalServerError, controlRefusalBody{Error: "project_list_failed", Message: err.Error()})
		return
	}
	writeJSON(w, r, http.StatusOK, ProjectList{Items: items})
}

var errInvalidProjectRequest = errors.New("invalid project request")

// decodeProjectOpen decodes a project open request, which holds exactly one
// of an absolute "path", returned canonical, or a project "name", returned
// cleaned for the caller to resolve in the instance's config dir.
func decodeProjectOpen(r *http.Request) (path, name string, err error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || len(fields) != 1 {
		return "", "", errInvalidProjectRequest
	}
	if raw, ok := fields["name"]; ok {
		if err := json.Unmarshal(raw, &name); err != nil {
			return "", "", errInvalidProjectRequest
		}
		name, err := CleanProjectName(name)
		if err != nil {
			return "", "", errInvalidProjectRequest
		}
		return "", name, nil
	}
	raw, ok := fields["path"]
	if !ok {
		return "", "", errInvalidProjectRequest
	}
	if err := json.Unmarshal(raw, &path); err != nil || path == "" {
		return "", "", errInvalidProjectRequest
	}
	if !filepath.IsAbs(path) || !strings.HasSuffix(path, ".marasi") {
		return "", "", errInvalidProjectRequest
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil || !parent.IsDir() {
		return "", "", errInvalidProjectRequest
	}
	canonical, err := ResolveProjectPath(path)
	if err != nil {
		return "", "", errInvalidProjectRequest
	}
	return canonical, "", nil
}

func writeProjectError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	code := "internal_server_error"
	switch {
	case errors.Is(err, errInvalidProjectRequest):
		status, code = http.StatusBadRequest, "invalid_project_request"
	case errors.Is(err, ErrProjectAlreadyOpen):
		status, code = http.StatusConflict, "project_already_open"
	case errors.Is(err, ErrProjectBusy):
		status, code = http.StatusConflict, "project_busy"
	case errors.Is(err, domain.ErrNewerMarasi):
		writeRefusal(w, r, http.StatusConflict, "newer_marasi_required", err.Error())
		return
	case errors.Is(err, migrationbackup.ErrUpgradeFailed):
		writeRefusal(w, r, http.StatusInternalServerError, "project_upgrade_failed", err.Error())
		return
	case errors.Is(err, ErrProjectCleanup):
		status, code = http.StatusInternalServerError, "project_cleanup_failed"
	}
	writeErrorCode(w, r, status, code)
}

// serviceStatusBody is the GET /service/status response body.
type serviceStatusBody struct {
	Status          string          `json:"status"`
	Version         string          `json:"version"`
	API             int             `json:"api"` // control API level; see APILevel
	Channel         *update.Channel `json:"channel"`
	Instance        string          `json:"instance"`
	Project         string          `json:"project"`
	ProxyListener   *string         `json:"proxy_listener"`
	RestartRequired bool            `json:"restart_required"`
	// UpstreamProxy is the open project's selection, "" for none, and
	// UpstreamProxyConfigured whether this machine lists it.
	UpstreamProxy           string `json:"upstream_proxy"`
	UpstreamProxyConfigured bool   `json:"upstream_proxy_configured"`
	// ControlListener is the control listener's network address, null
	// when it has none. The control password is never part of the status.
	ControlListener *string `json:"control_listener"`
	// OS is the instance machine's operating system, as runtime.GOOS
	// names it, so a client on another machine can tag paths for it.
	OS string `json:"os"`
	// RunID identifies this process and changes on every start.
	RunID string `json:"run_id"`
	// ProjectToken identifies this process and the open project's generation.
	ProjectToken string `json:"project_token"`
	// OpenWebSockets is the number of open recorded WebSocket connections on
	// the open project. Out-of-scope WebSockets and other opaque upgrades are
	// not counted.
	OpenWebSockets int `json:"open_websockets"`
}

var _ = declareTool(routeTool[noInput, serviceStatusBody](toolSpec{
	name:       "service_status",
	route:      "GET /service/status",
	effect:     toolReads,
	alwaysLoad: true,
	description: `Status of this Marasi service instance: the open project and its project_token, the proxy listener's address, the control listener's network address, the selected upstream proxy, the version, the machine's operating system, and open_websockets (the number of open recorded WebSocket connections; out-of-scope WebSockets and other opaque upgrades are not counted). ` +
		`Call it first. Every tool that changes the open project needs project_token, which changes when another project opens or the instance restarts. ` +
		`proxy_listener is null when no traffic is being captured.`,
}))

func (s *Server) serveStatus(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	project := s.project
	var generation uint64
	if s.projects != nil {
		project = s.projects.Path()
		generation = s.projects.Generation()
	}
	if project == "" {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}

	proxyListener := s.listener.Status().ProxyListener
	selection := s.upstreamProxies.Selection()
	var channel *update.Channel
	if s.updates != nil && s.updates.BuildChannel() != "" {
		buildChannel := s.updates.BuildChannel()
		channel = &buildChannel
	}
	writeJSON(w, r, http.StatusOK, serviceStatusBody{
		Status:                  "running",
		Version:                 s.version,
		API:                     APILevel,
		Channel:                 channel,
		Instance:                s.instance,
		Project:                 project,
		ProxyListener:           proxyListener,
		RestartRequired:         s.updates != nil && s.updates.RestartRequired(),
		UpstreamProxy:           selection.Selected,
		UpstreamProxyConfigured: selection.Configured,
		ControlListener:         s.controlListenerAddress(),
		OS:                      runtime.GOOS,
		RunID:                   s.runID,
		ProjectToken:            formatProjectToken(s.runID, generation),
		OpenWebSockets:          s.proxy.OpenWebSockets(),
	})
}

// SetUpdates sets the instance's updates component, which the update routes
// serve, and publishes update.available from its checks. Call it before
// serving and before updates.Run.
func (s *Server) SetUpdates(updates *Updates) {
	s.updates = updates
	if updates != nil {
		if updates.localStore == nil && s.localStore != nil && updates.configDir != "" && updates.configDir == s.localStore.configDir {
			updates.localStore = s.localStore
		}
		updates.onCheck = s.announceAvailable
	}
}

// ServeHTTP serves the instance control API.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if (r.Method == http.MethodGet || r.Method == http.MethodDelete) && invalidWordlistPath(r.URL.Path) {
		writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
		return
	}
	if r.Method == http.MethodDelete && invalidReportTemplatePath(r.URL.Path) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
		return
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && invalidExtensionAssetPath(r) {
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
		return
	}
	s.mux.ServeHTTP(w, r)
}

// HandleRequest publishes a traffic.request event. It always returns nil so
// streaming failures cannot fail proxied traffic.
func (s *Server) HandleRequest(request domain.ProxyRequest) error {
	s.events.publishRequest(request)
	return nil
}

// HandleResponse publishes a traffic.response event. It always returns nil so
// streaming failures cannot fail proxied traffic.
func (s *Server) HandleResponse(response domain.ProxyResponse) error {
	s.events.publishResponse(response)
	return nil
}

// HandleIntercept publishes checkpoint.held after an item is pending. It always
// returns nil so notify cannot drop the hold or wait for subscribers.
func (s *Server) HandleIntercept(item domain.CheckpointItem) error {
	s.events.publish("checkpoint.held", checkpointItemFromDomain(item))
	return nil
}

// HandleCheckpointAbandoned publishes checkpoint.dropped with reason abandoned after
// a Checkpoint item is dropped because its client left or its WebSocket connection
// closed. It always returns nil.
func (s *Server) HandleCheckpointAbandoned(item domain.CheckpointItem) error {
	s.events.publish("checkpoint.dropped", checkpointResolvedEventFromDomain(item, checkpointAbandoned))
	return nil
}

// HandleWebSocketIntercept publishes checkpoint.held after a WebSocket item is
// pending. It always returns nil so notify cannot drop the hold or wait for subscribers.
func (s *Server) HandleWebSocketIntercept(message domain.WebSocketMessage) error {
	s.events.publish("checkpoint.held", checkpointItemFromDomain(marasi.CheckpointItemFromWebSocket(message)))
	return nil
}

func (s *Server) dropPendingCheckpoint() {
	if s.proxy == nil {
		return
	}
	for _, item := range s.proxy.DropAllCheckpoint() {
		s.events.publish("checkpoint.dropped", checkpointResolvedEventFromDomain(item, checkpointShutdown))
	}
}

// LocalStore returns the instance machine's local SQLite store (configDir/marasi.db),
// opening it on first use.
func (s *Server) LocalStore(ctx context.Context) (*localstore.Store, error) {
	return s.localStore.get(ctx)
}

// Close cancels an install that has not reached its swap, waits for it to
// end, closes active event streams, and closes a server-owned local store.
func (s *Server) Close() {
	s.installer.close()
	s.events.close()
	if s.ownsLocalStore {
		_ = s.localStore.close()
	}
}

// serveEvents handles GET /events as a Server-Sent Events stream of service events.
// It writes a connected comment before events and heartbeat comments while idle.
// A fresh subscribe starts with stream.connected carrying the current event id.
// A Last-Event-ID header, or else a last_event_id query parameter, resumes the
// stream after that event: missed events are replayed before live ones, or a
// stream.reset comes first when the id cannot be resumed from.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	wsPayloadPrefix, err := parseQueryNonNegInt(r, "websocket_payload_prefix", webSocketMessageEventPayloadLimit)
	if err != nil {
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
		return
	}
	subscriber, resume := s.events.resume(lastEventID(r))
	defer s.events.unsubscribe(subscriber)

	w.Header().Set("Content-Type", "text/event-stream")
	if _, err := w.Write([]byte(": connected\n\n")); err != nil {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	runID := s.events.runID
	const replayFlushThreshold = 32 << 10
	buf := make([]byte, 0, 1024)
	if resume.connected {
		connected := serviceEvent{name: "stream.connected", data: []byte(`{}`), seq: resume.seq}
		buf = appendServiceEvent(buf[:0], runID, connected, true, wsPayloadPrefix)
		if _, err := w.Write(buf); err != nil {
			return
		}
	}
	if resume.reset != "" {
		reset := serviceEvent{name: "stream.reset", data: []byte(`{"reason":"` + resume.reset + `"}`), seq: resume.seq}
		buf = appendServiceEvent(buf[:0], runID, reset, true, wsPayloadPrefix)
		if _, err := w.Write(buf); err != nil {
			return
		}
	}
	if len(resume.replay) > 0 {
		buf = buf[:0]
		for _, event := range resume.replay {
			buf = appendServiceEvent(buf, runID, event, false, wsPayloadPrefix)
			if len(buf) >= replayFlushThreshold {
				if _, err := w.Write(buf); err != nil {
					return
				}
				buf = buf[:0]
			}
		}
		if len(buf) > 0 {
			if _, err := w.Write(buf); err != nil {
				return
			}
			buf = buf[:0]
		}
		// Release oversized replay buffer before entering the live loop.
		if cap(buf) > 64<<10 {
			buf = make([]byte, 0, 1024)
		}
	}
	flusher.Flush()

	heartbeat := time.NewTimer(s.heartbeatInterval)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, open := <-subscriber.events:
			if !open {
				return
			}
			buf = appendServiceEvent(buf[:0], runID, event, false, wsPayloadPrefix)
			if _, err := w.Write(buf); err != nil {
				return
			}
			flusher.Flush()
			if !heartbeat.Stop() {
				select {
				case <-heartbeat.C:
				default:
				}
			}
			heartbeat.Reset(s.heartbeatInterval)
		case <-heartbeat.C:
			if _, err := w.Write([]byte(": heartbeat\n\n")); err != nil {
				return
			}
			flusher.Flush()
			heartbeat.Reset(s.heartbeatInterval)
		}
	}
}

// lastEventID returns where a GET /events resumes: the Last-Event-ID header
// when the request has one, even an empty one, else the last_event_id query
// parameter. Empty means a fresh subscribe.
func lastEventID(r *http.Request) string {
	if values, ok := r.Header["Last-Event-Id"]; ok {
		if len(values) == 0 {
			return ""
		}
		return strings.TrimSpace(values[0])
	}
	return strings.TrimSpace(r.URL.Query().Get("last_event_id"))
}

// appendServiceEvent appends one formatted SSE frame to dst. An event with seq
// 0 has no id line unless withID is set, as for stream.connected or stream.reset
// before anything was published.
func appendServiceEvent(dst []byte, runID string, event serviceEvent, withID bool, wsPayloadPrefix *int) []byte {
	data := event.bytes(wsPayloadPrefix)
	if event.seq != 0 || withID {
		dst = append(dst, "id: "...)
		dst = append(dst, runID...)
		dst = append(dst, '.')
		dst = strconv.AppendUint(dst, event.seq, 10)
		dst = append(dst, '\n')
	}
	dst = append(dst, "event: "...)
	dst = append(dst, event.name...)
	dst = append(dst, "\ndata: "...)
	dst = append(dst, data...)
	dst = append(dst, '\n', '\n')
	return dst
}
