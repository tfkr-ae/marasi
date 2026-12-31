package service

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/update"
)

// projectBootstrapResponse is the body of GET /project/bootstrap: the core
// startup snapshot needed to render Home and initialize the app shell in a
// single round trip. Each section matches its existing granular endpoint's
// JSON shape so clients can reuse their existing mappers and keep granular
// routes for individual refreshes.
type projectBootstrapResponse struct {
	// LastEventID is the current SSE event id (<run_id>.<seq>), matching
	// stream.connected, captured before reading project state so resuming
	// GET /events?last_event_id=<last_event_id> never misses an update.
	LastEventID      string                     `json:"last_event_id"`
	Service          serviceStatusBody          `json:"service"`
	Listener         ListenerStatus             `json:"listener"`
	Dashboard        dashboardCounts            `json:"dashboard"`
	StatusCodes      trafficFieldCounts         `json:"status_codes"`
	Scope            scopeBody                  `json:"scope"`
	Checkpoint       checkpointList             `json:"checkpoint"`
	Rigs             extensionInstallationList  `json:"rigs"`
	WorkshopHook     workshopHookStatusResponse `json:"workshop_hook"`
	Jobs             jobList                    `json:"jobs"`
	ActiveArmoryRuns armoryRunList              `json:"active_armory_runs"`
	// ClientSettings matches GET /client-settings/{client} when the request
	// passes ?client=<name>, and is omitted otherwise.
	ClientSettings *clientSettingList `json:"client_settings,omitempty"`
}

// projectBootstrapOutput is projectBootstrapResponse for the MCP tool's
// output schema, using checkpointListOutput in place of checkpointList's []any.
type projectBootstrapOutput struct {
	LastEventID      string                     `json:"last_event_id"`
	Service          serviceStatusBody          `json:"service"`
	Listener         ListenerStatus             `json:"listener"`
	Dashboard        dashboardCounts            `json:"dashboard"`
	StatusCodes      trafficFieldCounts         `json:"status_codes"`
	Scope            scopeBody                  `json:"scope"`
	Checkpoint       checkpointListOutput       `json:"checkpoint"`
	Rigs             extensionInstallationList  `json:"rigs"`
	WorkshopHook     workshopHookStatusResponse `json:"workshop_hook"`
	Jobs             jobList                    `json:"jobs"`
	ActiveArmoryRuns armoryRunList              `json:"active_armory_runs"`
	ClientSettings   *clientSettingList         `json:"client_settings,omitempty"`
}

// projectBootstrapInput is the query of GET /project/bootstrap.
type projectBootstrapInput struct {
	Client string `json:"client,omitempty" jsonschema:"client name whose project settings to include, such as marasi-app; omit to leave out client_settings"`
	optionalProjectToken
}

var _ = declareTool(routeTool[projectBootstrapInput, projectBootstrapOutput](toolSpec{
	name:   "project_bootstrap",
	route:  "GET /project/bootstrap",
	effect: toolReads,
	description: `Read the open project's startup snapshot in one call: service status and project_token, proxy listener status, dashboard counts, status code counts, scope, held Checkpoint items and flags, installed rigs, Workshop Bench hook status, background jobs, active Armory runs, and the current last_event_id for GET /events. ` +
		`Pass client to include that client's stored project settings. Leaves out large off-screen lists (traffic pages, Launchpad entries, full Logbook lists, Armory templates and historical runs, and proxy logs).`,
}))

// currentEventID returns the broadcaster's current SSE event id (<run_id>.<seq>),
// matching the id emitted on stream.connected.
func (b *eventBroadcaster) currentEventID() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	runID, seq := b.runID, b.seq
	b.mu.Unlock()
	return fmt.Sprintf("%s.%d", runID, seq)
}

// serveProjectBootstrap serves GET /project/bootstrap (admitted, read-only),
// returning the core project startup snapshot in one round trip.
func (s *Server) serveProjectBootstrap(w http.ResponseWriter, r *http.Request) {
	// Capture the event cursor before reading project state so any event
	// published while assembling the snapshot is replayed when a client
	// resumes GET /events?last_event_id=<last_event_id>.
	lastEventID := s.events.currentEventID()

	if s.proxy == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	statsRepo, err := s.proxy.GetStatsRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	trafficRepo, err := s.proxy.GetTrafficRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	if s.proxy.Scope == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}

	var clientSettings *clientSettingList
	if clientValues, hasClient := r.URL.Query()["client"]; hasClient {
		if len(clientValues) != 1 {
			writeClientSettingError(w, r, domain.ErrInvalidClientSetting)
			return
		}
		configRepo, err := s.proxy.GetConfigRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		settings, err := configRepo.ListClientSettings(clientValues[0], "")
		if err != nil {
			writeClientSettingError(w, r, err)
			return
		}
		if settings == nil {
			settings = []domain.ClientSetting{}
		}
		clientSettings = &clientSettingList{Items: settings}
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

	listenerStatus := ListenerStatus{Status: ListenerInactive}
	if s.listener != nil {
		listenerStatus = s.listener.Status()
	}
	selection := UpstreamProxySelection{Configured: true}
	if s.upstreamProxies != nil {
		selection = s.upstreamProxies.Selection()
	}
	var channel *update.Channel
	if s.updates != nil && s.updates.BuildChannel() != "" {
		buildChannel := s.updates.BuildChannel()
		channel = &buildChannel
	}
	serviceStatus := serviceStatusBody{
		Status:                  "running",
		Version:                 s.version,
		API:                     APILevel,
		Channel:                 channel,
		Instance:                s.instance,
		Project:                 project,
		ProxyListener:           listenerStatus.ProxyListener,
		RestartRequired:         s.updates != nil && s.updates.RestartRequired(),
		UpstreamProxy:           selection.Selected,
		UpstreamProxyConfigured: selection.Configured,
		ControlListener:         s.controlListenerAddress(),
		OS:                      runtime.GOOS,
		RunID:                   s.runID,
		ProjectToken:            formatProjectToken(s.runID, generation),
		OpenWebSockets:          s.proxy.OpenWebSockets(),
	}

	counts, err := statsRepo.DashboardCounts()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}
	dashboard := dashboardCounts{
		Pairs:            counts.Pairs,
		Notes:            counts.Notes,
		Launchpads:       counts.Launchpads,
		Intercepted:      counts.Intercepted,
		InterceptedCount: jobCompleteness{Complete: counts.Complete[domain.JobInterceptedCount]},
	}
	if s.projects != nil {
		if size, err := projectBytes(s.projects.Path()); err == nil {
			dashboard.ProjectBytes = &size
		}
	}

	fieldCounts, err := trafficRepo.CountTrafficByFieldContext(r.Context(), domain.TrafficFieldCountQuery{Field: "status_code"})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		writeQueryError(w, r, err)
		return
	}
	statusCodes := trafficFieldCounts{
		Items:   make([]trafficFieldCount, len(fieldCounts.Counts)),
		AsOf:    fieldCounts.AsOf,
		Index:   trafficIndex{Complete: searchComplete(fieldCounts.Complete)},
		Sitemap: jobCompletenessOf(fieldCounts.Complete, domain.JobSitemap),
		Source:  jobCompletenessOf(fieldCounts.Complete, domain.JobTrafficSource),
	}
	for i, count := range fieldCounts.Counts {
		statusCodes.Items[i] = trafficFieldCount{Value: count.Value, Count: count.Count}
	}

	rigItems, err := listExtensionInstallations(r.Context(), s.projects, s.proxy)
	if err != nil {
		writeExtensionError(w, r, err)
		return
	}

	workshopHook := workshopHookStatusResponse{Status: domain.WorkshopHookStatusDetached}
	if s.projects != nil {
		if open := s.projects.openProject(); open != nil && open.workshopHook != nil {
			workshopHook = open.workshopHook.statusSnapshot()
		}
	}

	jobs := jobList{Items: []job{}}
	if s.projects != nil {
		states, err := s.projects.ListJobs()
		if errors.Is(err, ErrNoOpenProject) {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		jobs.Items = make([]job, len(states))
		for i, state := range states {
			jobs.Items[i] = jobFromState(state)
		}
	}

	activeArmoryRuns := armoryRunList{Items: []armoryRun{}}
	if svc, ok := armoryService(s.proxy); ok && svc.Repo() != nil {
		if activeIDs := svc.ActiveRunIDs(); len(activeIDs) > 0 {
			repo := svc.Repo()
			for _, id := range activeIDs {
				run, err := repo.GetArmoryRun(id)
				if errors.Is(err, domain.ErrArmoryRunNotFound) || (err == nil && run == nil) {
					continue
				}
				if err != nil {
					writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
					return
				}
				if run.Status.Active() {
					activeArmoryRuns.Items = append(activeArmoryRuns.Items, armoryRunFromDomain(run))
				}
			}
			slices.SortFunc(activeArmoryRuns.Items, func(a, b armoryRun) int {
				return cmp.Compare(a.ID.String(), b.ID.String())
			})
		}
	}

	writeJSON(w, r, http.StatusOK, projectBootstrapResponse{
		LastEventID:      lastEventID,
		Service:          serviceStatus,
		Listener:         listenerStatus,
		Dashboard:        dashboard,
		StatusCodes:      statusCodes,
		Scope:            scopeBodyFromState(s.proxy.Scope.State()),
		Checkpoint:       getCheckpointList(s.proxy, ""),
		Rigs:             extensionInstallationList{Items: rigItems},
		WorkshopHook:     workshopHook,
		Jobs:             jobs,
		ActiveArmoryRuns: activeArmoryRuns,
		ClientSettings:   clientSettings,
	})
}
