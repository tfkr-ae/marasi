package service

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// routeMux registers control handlers. Project-bound registrars receive an
// admitting mux so each of those routes takes the project gate.
type routeMux interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

type admittingMux struct {
	*http.ServeMux
	projects *ProjectLifecycle
	runID    func() string
}

func admitProjectWork(projects *ProjectLifecycle, runID func() string, w http.ResponseWriter, r *http.Request) (func(), bool) {
	if projects == nil {
		if !checkProjectToken(r, resolveRunID(runID), 0) {
			writeProjectChanged(w, r)
			return nil, false
		}
		return func() {}, true
	}
	release, generation, err := projects.Admit(r.Context())
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return nil, false
	}
	if !checkProjectToken(r, resolveRunID(runID), generation) {
		release()
		writeProjectChanged(w, r)
		return nil, false
	}
	if extID, scoped := extensionIDFromRoute(r); scoped && !checkExtensionToken(r, projects.extensionToken(extID)) {
		release()
		writeExtensionChanged(w, r)
		return nil, false
	}
	return release, true
}

// admitToolWork is admitProjectWork for a tool call, and does nothing for any
// other client. A route of the machine's own data that can also change the
// open project uses it: such a route has never read the project token, and
// other clients may send one and still count on that.
func admitToolWork(projects *ProjectLifecycle, runID func() string, w http.ResponseWriter, r *http.Request) (func(), bool) {
	if !fromTool(r) {
		return func() {}, true
	}
	return admitProjectWork(projects, runID, w, r)
}

func (m admittingMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.ServeMux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(m.projects, m.runID, w, r)
		if !admitted {
			return
		}
		defer release()
		handler(w, r)
	})
}

// addRoutes registers control and traffic routes on mux.
func addRoutes(mux *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, chrome *Chrome, events *eventBroadcaster, localStore *localStoreHandle) {
	projectRoutes := admittingMux{ServeMux: mux, projects: projects, runID: runID}
	addScopeRoutes(projectRoutes, proxy)
	addGlobalScopeRoutes(mux, proxy, projects, runID)
	addCertificateRoutes(mux, proxy)
	addTrafficRoutes(projectRoutes, proxy, events)
	addTrafficBulkRoutes(projectRoutes, proxy, events)
	addDashboardRoutes(projectRoutes, proxy, func() string {
		if projects == nil {
			return ""
		}
		return projects.Path()
	})
	addLogRoutes(projectRoutes, proxy)
	addWebSocketRoutes(projectRoutes, mux, projects, runID, proxy)
	addStreamRoutes(projectRoutes, mux, projects, runID, proxy)
	addProtoSchemaRoutes(projectRoutes, proxy, events)
	addProtoSchemaFetchRoute(projectRoutes, proxy, events)
	addNoteRoutes(projectRoutes, proxy, events)
	// Checkpoint items live in memory, not in the open project, and a switch
	// waits for them, so forwarding or dropping one is not admitted (docs/adr/2026-10-17-project-switch-waits-for-held-checkpoint-items.md).
	// Checkpoint script and enable routes persist in checkpoint_config and are admitted.
	addCheckpointRoutes(mux, projectRoutes, projects, runID, proxy, events, localStore)
	addLaunchpadRoutes(projectRoutes, mux, projects, runID, proxy, events)
	addLaunchRoutes(mux, projects, runID, proxy)
	addLaunchConnectionRoutes(mux, projects, runID, proxy)
	addWaypointRoutes(projectRoutes, proxy, events)
	addTestCaseRoutes(projectRoutes, proxy, events)
	addFindingRoutes(projectRoutes, proxy, events)
	addArtifactRoutes(projectRoutes, proxy, events)
	addArmoryRoutes(projectRoutes, proxy, events)
	addWordlistRoutes(mux, proxy, events)
	addReportRoutes(projectRoutes, proxy, events)
	addClientSettingRoutes(projectRoutes, proxy, events)
	addDocumentRoutes(projectRoutes, projects, proxy, events)
	addDocumentAttachmentRoutes(projectRoutes, projects, proxy, events)
	addWorkshopRoutes(projectRoutes, mux, projects, runID, proxy, events, localStore)
	addChromeRoutes(mux, chrome)
	addJobRoutes(projectRoutes, mux, projects, runID, events)
}

// serviceStopResponse is the POST /service/stop response.
type serviceStopResponse struct {
	Status string `json:"status" jsonschema:"shutdown_in_progress"`
}

var _ = declareTool(routeTool[noInput, serviceStopResponse](toolSpec{
	name:           "service_stop",
	route:          "POST /service/stop",
	effect:         toolDestroys,
	noProjectToken: instanceOnly,
	description: `Stop this Marasi service instance: it closes the project, the proxy listener and the control listener, and the process ends. The project file stays on disk. ` +
		`No tool can start it again: that takes marasi service start on the instance machine. Use it only when the user asks. ` +
		`Items held in Checkpoint are dropped, running launches and Armory runs end, and the network address and control password are forgotten. ` +
		`To run a newly installed update use service_restart; to stop only the capture of traffic use listener_stop.`,
}))

// addServiceRoutes registers the service status, restart, and stop routes.
// They are not admitted: a restart releases the project itself (docs/adr/2026-10-18-restart-hands-over-and-rolls-back.md).
func addServiceRoutes(mux *http.ServeMux, status, restart http.HandlerFunc, stop func()) {
	var stopOnce sync.Once
	mux.HandleFunc("/status", status)
	mux.HandleFunc("POST /restart", restart)
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		stopOnce.Do(stop)
		writeJSON(w, r, http.StatusAccepted, serviceStopResponse{Status: "shutdown_in_progress"})
	})
}

// writeJSON buffers JSON encoding in memory before calling WriteHeader so an
// encoding failure returns a clean 500 refusal instead of a truncated response
// with the caller's status code.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	writeJSONWithLimit(w, r, status, value, 0, "")
}

// writeJSONWithLimit buffers JSON encoding in memory and optionally enforces a
// maximum payload byte limit (excluding the trailing newline), returning 413
// with limitCode when exceeded.
func writeJSONWithLimit(w http.ResponseWriter, r *http.Request, status int, value any, maxBytes int, limitCode string) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	// The control API serves JSON, never HTML, so <, > and & need no
	// escaping. Escaped, each costs six bytes, which tripled the size of a
	// stored HTML or JavaScript body in a pair read.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		fmt.Fprintf(os.Stderr, "encoding response: %v\n", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("{\"error\":\"internal_server_error\"}\n"))
		return
	}
	if maxBytes > 0 {
		payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
		if len(payload) > maxBytes {
			writeErrorCode(w, r, http.StatusRequestEntityTooLarge, limitCode)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(buf.Bytes()); err != nil {
		fmt.Fprintf(os.Stderr, "writing response: %v\n", err)
	}
}

// writeErrorCode writes a refusal that carries only its machine-readable code.
func writeErrorCode(w http.ResponseWriter, r *http.Request, status int, code string) {
	writeJSON(w, r, status, struct {
		Error string `json:"error"`
	}{Error: code})
}

// writeRepositoryError writes the refusal for a failed repository call: 404
// not_found for a missing row or link, 409 already_linked for a repeated
// link, and 500 for anything else.
func writeRepositoryError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrReportingAlreadyLinked):
		writeErrorCode(w, r, http.StatusConflict, "already_linked")
	case errors.Is(err, domain.ErrReportingNotLinked), errors.Is(err, sql.ErrNoRows):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}

// writeQueryError writes the refusal for a failed query route: 400 for a
// query or cursor the caller must fix, and 500 for anything else.
func writeQueryError(w http.ResponseWriter, r *http.Request, err error) {
	var queryErr *domain.QueryError
	switch {
	case errors.As(err, &queryErr):
		writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_query", Message: queryErr.Message, Position: queryErr.Position})
	case errors.Is(err, domain.ErrInvalidCursor):
		writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_cursor", Message: err.Error()})
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}

// allowMethod answers 405 with an Allow header unless r uses method.
func allowMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	w.WriteHeader(http.StatusMethodNotAllowed)
	return false
}

// parsePathID reads the UUID path value name, answering 400 bad_request when
// it is not one.
func parsePathID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
		return uuid.Nil, false
	}
	return id, true
}

// parsePageQuery reads limit and cursor. Unlike parseNewestFirstPage it takes
// an empty limit or cursor as absent.
func parsePageQuery(r *http.Request) (int, *uuid.UUID, bool) {
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 500 {
			return 0, nil, false
		}
		limit = parsed
	}
	var cursor *uuid.UUID
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return 0, nil, false
		}
		cursor = &parsed
	}
	return limit, cursor, true
}

func parseNewestFirstPage(r *http.Request) (int, *uuid.UUID, error) {
	var pageFields []string
	for _, field := range strings.Split(r.URL.RawQuery, "&") {
		name, _, _ := strings.Cut(field, "=")
		key, err := url.QueryUnescape(name)
		if err == nil && (key == "limit" || key == "cursor") {
			pageFields = append(pageFields, field)
		}
	}
	query, err := url.ParseQuery(strings.Join(pageFields, "&"))
	if err != nil {
		return 0, nil, err
	}
	limit := 200
	if values, present := query["limit"]; present {
		parsed, err := strconv.Atoi(values[0])
		if err != nil || parsed < 1 || parsed > 500 {
			return 0, nil, errors.New("invalid limit")
		}
		limit = parsed
	}
	var cursor *uuid.UUID
	if values, present := query["cursor"]; present {
		parsed, err := uuid.Parse(values[0])
		if err != nil {
			return 0, nil, err
		}
		cursor = &parsed
	}
	return limit, cursor, nil
}
