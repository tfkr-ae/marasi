package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/update"
	"github.com/tfkr-ae/marasi/scope"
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
	chrome := NewChrome(proxy, listener, chromeLog)
	chrome.events = events
	var configDir string
	if proxy != nil {
		configDir = proxy.ConfigDir
	}
	upstreamProxies := newUpstreamProxies(configDir, events, proxy)
	server := &Server{
		mux:               mux,
		events:            events,
		heartbeatInterval: eventHeartbeatInterval,
		proxy:             proxy,
		listener:          listener,
		projects:          projects,
		chrome:            chrome,
		upstreamProxies:   upstreamProxies,
		installer:         newUpdateInstaller(),
		version:           version,
		instance:          instance,
		project:           project,
		interfaces:        readHostInterfaces,
		runID:             processRunID,
	}
	if projects != nil {
		projects.opening = func(path string) {
			events.publish("project.opening", struct {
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
		projects.opened = func(path string) {
			events.publish("project.opened", struct {
				Project string `json:"project"`
			}{Project: path})
		}
		projects.waiting = func(target string, waits []ProjectWait) {
			events.publish("project.waiting", struct {
				Project    string        `json:"project"`
				WaitingFor []ProjectWait `json:"waiting_for"`
			}{Project: target, WaitingFor: waits})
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
	addRoutes(mux, projects, proxy, chrome, events, server.serveStatus, server.serveRestart, server.exit)
	listenerMux := http.NewServeMux()
	listenerMux.HandleFunc("/status", server.serveListenerStatus)
	listenerMux.HandleFunc("/start", server.serveListenerStart)
	listenerMux.HandleFunc("/stop", server.serveListenerStop)
	listenerMux.HandleFunc("/update", server.serveListenerUpdate)
	listenerMux.HandleFunc("/interfaces", server.serveListenerInterfaces)
	mux.Handle("/listener/", http.StripPrefix("/listener", listenerMux))
	projectMux := http.NewServeMux()
	projectMux.HandleFunc("/open", server.serveProjectOpen)
	projectMux.HandleFunc("/list", server.serveProjectList)
	projectMux.HandleFunc("/rename", server.serveProjectRename)
	projectMux.HandleFunc("/duplicate", server.serveProjectDuplicate)
	projectMux.HandleFunc("/delete", server.serveProjectDelete)
	mux.Handle("/project/", http.StripPrefix("/project", projectMux))
	mux.HandleFunc("/events", server.serveEvents)
	addUpdateRoutes(mux, server)
	addUpstreamProxyRoutes(mux, admittingMux{ServeMux: mux, projects: projects}, upstreamProxies)
	return server
}

func (s *Server) serveListenerStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, r, http.StatusOK, s.listener.Status())
}

func (s *Server) serveListenerStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	settings, err := decodeListenerSettings(r)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	status, err := s.listener.Start(r.Context(), settings)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, status)
}

func (s *Server) serveListenerStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(body) != 0 {
			writeListenerError(w, r, errInvalidListenerRequest)
			return
		}
	}
	status, err := s.listener.Stop(r.Context())
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, status)
}

func (s *Server) serveListenerUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	settings, err := decodeListenerSettings(r)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	status, err := s.listener.Update(r.Context(), settings)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, status)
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
	if r.Body == nil {
		return nil, errInvalidListenerRequest
	}
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil {
		return nil, errInvalidListenerRequest
	}
	if fields == nil {
		return nil, errInvalidListenerRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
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
	writeJSON(w, r, status, struct {
		Error string `json:"error"`
	}{Error: code})
}

func (s *Server) serveProjectOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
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
	writeJSON(w, r, http.StatusOK, struct {
		Project string `json:"project"`
	}{Project: path})
}

// serveProjectList lists the named projects in the instance's config dir,
// with the same rows as the CLI's local project list.
func (s *Server) serveProjectList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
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
	if r.Body == nil {
		return "", "", errInvalidProjectRequest
	}
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil {
		return "", "", errInvalidProjectRequest
	}
	if fields == nil {
		return "", "", errInvalidProjectRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", "", errInvalidProjectRequest
	}
	if len(fields) != 1 {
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
	case errors.Is(err, ErrProjectCleanup):
		status, code = http.StatusInternalServerError, "project_cleanup_failed"
	}
	writeJSON(w, r, status, struct {
		Error string `json:"error"`
	}{Error: code})
}

func (s *Server) serveStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	project := s.project
	if s.projects != nil {
		project = s.projects.Path()
	}
	if project == "" {
		writeJSON(w, r, http.StatusInternalServerError, struct {
			Error string `json:"error"`
		}{Error: "internal_server_error"})
		return
	}

	proxyListener := s.listener.Status().ProxyListener
	selection := s.upstreamProxies.Selection()
	var channel *update.Channel
	if s.updates != nil && s.updates.BuildChannel() != "" {
		buildChannel := s.updates.BuildChannel()
		channel = &buildChannel
	}
	writeJSON(w, r, http.StatusOK, struct {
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
	}{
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
	})
}

// SetUpdates sets the instance's updates component, which the update routes
// serve, and publishes update.available from its checks. Call it before
// serving and before updates.Run.
func (s *Server) SetUpdates(updates *Updates) {
	s.updates = updates
	onCheck := updates.onCheck
	updates.onCheck = func(status UpdateStatus) {
		if onCheck != nil {
			onCheck(status)
		}
		s.announceAvailable(status)
	}
}

// ServeHTTP serves the instance control API.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if (r.Method == http.MethodGet || r.Method == http.MethodDelete) && invalidWordlistPath(r.URL.Path) {
		writeWordlistError(w, r, http.StatusBadRequest, "invalid_wordlist_request")
		return
	}
	if r.Method == http.MethodDelete && invalidReportTemplatePath(r.URL.Path) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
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

// Close cancels an install that has not reached its swap, waits for it to
// end, and closes active event streams.
func (s *Server) Close() {
	s.installer.close()
	s.events.close()
}

// serveEvents handles GET /events as a Server-Sent Events stream of service events.
// It writes a connected comment before events and heartbeat comments while idle.
// A Last-Event-ID header, or else a last_event_id query parameter, resumes the
// stream after that event: missed events are replayed before live ones, or a
// stream.reset comes first when the id cannot be resumed from.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	subscriber, resume := s.events.resume(lastEventID(r))
	defer s.events.unsubscribe(subscriber)

	w.Header().Set("Content-Type", "text/event-stream")
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	runID := s.events.runID
	if resume.reset != "" {
		reset := serviceEvent{name: "stream.reset", data: []byte(`{"reason":"` + resume.reset + `"}`), seq: resume.resetSeq}
		if writeServiceEvent(w, runID, reset, true) != nil {
			return
		}
	}
	for _, event := range resume.replay {
		if writeServiceEvent(w, runID, event, false) != nil {
			return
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
			if writeServiceEvent(w, runID, event, false) != nil {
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
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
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

// writeServiceEvent writes one SSE frame. An event with seq 0 has no id line
// unless withID is set, as for stream.reset before anything was published.
func writeServiceEvent(w io.Writer, runID string, event serviceEvent, withID bool) error {
	var err error
	if event.seq != 0 || withID {
		_, err = fmt.Fprintf(w, "id: %s.%d\nevent: %s\ndata: %s\n\n", runID, event.seq, event.name, event.data)
	} else {
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
	}
	return err
}
