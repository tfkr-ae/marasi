package service

import (
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// launchRecord is the control API shape of a launch.
type launchRecord struct {
	LaunchID    uuid.UUID `json:"launch_id"`
	LaunchpadID uuid.UUID `json:"launchpad_id"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
}

type launchList struct {
	Items []launchRecord `json:"items"`
}

// launchStarted is the response to starting a launch.
type launchStarted struct {
	LaunchID uuid.UUID `json:"launch_id"`
	Status   string    `json:"status"`
}

// launchpadPendingInput is the input of launchpad_pending.
type launchpadPendingInput struct {
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadPendingInput, launchList](toolSpec{
	name:   "launchpad_pending",
	route:  "GET /launch",
	effect: toolReads,
	description: `List pending launches, the launched requests still in flight, oldest first, from every launchpad and client. ` +
		`A finished launch is not listed; read it with launchpad_status. A launch can stay pending because Checkpoint holds it.`,
}))

// launchpadStatusInput is the path of GET /launch/{id}.
type launchpadStatusInput struct {
	ID uuid.UUID `json:"id" jsonschema:"launch_id from launchpad_launch or launchpad_pending"`
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadStatusInput, launchRecord](toolSpec{
	name:   "launchpad_status",
	route:  "GET /launch/{id}",
	effect: toolReads,
	description: `Status of one launch: pending, completed, cancelled or failed. ` +
		`reason says why a failed one failed: upstream_error (the origin could not be reached or did not answer), network_error (the launch could not go through the proxy, for example because the proxy listener is stopped), ` +
		`dropped (by a rig or Checkpoint), interrupted (a project switch or service stop) or duplicate_id. ` +
		`completed says that a response arrived, not that it was a success; read its status code and body with traffic_get and the same id.`,
}))

// launchpadCancelInput is the path of POST /launch/{id}/cancel.
type launchpadCancelInput struct {
	ID uuid.UUID `json:"id" jsonschema:"launch_id from launchpad_launch or launchpad_pending"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadCancelInput, launchRecord](toolSpec{
	name:   "launchpad_cancel",
	route:  "POST /launch/{id}/cancel",
	effect: toolDestroys,
	description: `Cancel a pending launch, whoever started it. The origin may already have received the request. ` +
		`Its pair stays, marked cancelled, and a launch connection it was using closes. A launch that has already ended is refused with launch_finished, and the refusal holds its final status.`,
}))

// addLaunchRoutes registers launch reads and cancel. The registry lives in memory on the
// proxy, so these routes need no project admission.
func addLaunchRoutes(raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) {
	raw.HandleFunc("GET /launch", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		launches := proxy.Launches()
		items := make([]launchRecord, 0, len(launches))
		for _, launch := range launches {
			items = append(items, launchRecordFromDomain(launch))
		}
		writeJSON(w, r, http.StatusOK, launchList{Items: items})
	})

	raw.HandleFunc("GET /launch/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		launch, err := proxy.GetLaunch(id)
		if errors.Is(err, domain.ErrLaunchNotFound) {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, launchRecordFromDomain(launch))
	})

	// Cancel stays off the project gate: a project switch may be waiting for
	// the very launch this request would free.
	raw.HandleFunc("POST /launch/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		launch, err := proxy.CancelLaunch(id)
		switch {
		case errors.Is(err, domain.ErrLaunchNotFound):
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
		case errors.Is(err, domain.ErrLaunchFinished):
			writeJSON(w, r, http.StatusConflict, launchFinished{Error: "launch_finished", launchRecord: launchRecordFromDomain(launch)})
		case err != nil:
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		default:
			writeJSON(w, r, http.StatusOK, launchRecordFromDomain(launch))
		}
	})
}

// launchFinished is the conflict response to cancelling a finished launch.
// It carries the launch's final record next to the error code.
type launchFinished struct {
	Error string `json:"error"`
	launchRecord
}

func launchRecordFromDomain(launch domain.Launch) launchRecord {
	return launchRecord{
		LaunchID:    launch.ID,
		LaunchpadID: launch.LaunchpadID,
		Status:      string(launch.Status),
		Reason:      string(launch.Reason),
	}
}

// HandleLaunchStarted publishes launch.started once a launch is accepted.
func (s *Server) HandleLaunchStarted(launch domain.Launch) {
	s.events.publish("launch.started", launchRecordFromDomain(launch))
}

// HandleLaunchFinished publishes launch.<status> when a launch reaches a terminal state.
func (s *Server) HandleLaunchFinished(launch domain.Launch) {
	s.events.publish("launch."+string(launch.Status), launchRecordFromDomain(launch))
}
