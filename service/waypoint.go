package service

import (
	"errors"
	"net/http"
	"strings"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type waypointSummary struct {
	Hostname string `json:"hostname"`
	Override string `json:"override"`
}

type waypointList struct {
	Items []waypointSummary `json:"items"`
	Text  string            `json:"text"`
}

type waypointRequest struct {
	Hostname *string `json:"hostname"`
	Override *string `json:"override"`
}

type waypointRemoveRequest struct {
	Hostname *string `json:"hostname"`
}

type waypointTextRequest struct {
	Text *string `json:"text"`
}

type invalidWaypointResponse struct {
	Error   string                     `json:"error"`
	Message string                     `json:"message,omitempty"`
	Errors  []domain.WaypointLineError `json:"errors,omitempty"`
}

var errInvalidWaypointRequest = errors.New("invalid waypoint request")

type waypointSetInput struct {
	Hostname string `json:"hostname" jsonschema:"host or host:port to match, such as app.internal or api.example.com:443"`
	Override string `json:"override" jsonschema:"host, IP, or host:port to dial instead, such as 10.0.0.5 or 127.0.0.1:8443"`
	requiredProjectToken
}

type waypointRemoveInput struct {
	Hostname string `json:"hostname" in:"body" jsonschema:"host or host:port of the waypoint to remove, from waypoint_list"`
	requiredProjectToken
}

type waypointSetTextInput struct {
	Text string `json:"text" jsonschema:"full hosts-style waypoints text (lines of '<override> <hostname> [hostname...]', optional # comments and blank lines; empty string clears all waypoints)"`
	requiredProjectToken
}

var _ = declareTool(routeTool[struct{ optionalProjectToken }, waypointList](toolSpec{
	name:        "waypoint_list",
	route:       "GET /waypoint",
	effect:      toolReads,
	description: `List the open project's hosts-style waypoints: returns both the parsed items and the raw hosts text.`,
}))

var _ = declareTool(routeTool[waypointSetInput, waypointList](toolSpec{
	name:   "waypoint_add",
	route:  "POST /waypoint",
	effect: toolChanges,
	description: `Redirect a host without DNS: connect to another host, IP, or host:port whenever traffic goes to this one, preserving the original Host/:authority header and TLS SNI. ` +
		`:port is optional on both sides (omitting it on override preserves the request's port; exact host:port beats host-only; aliases can chain). ` +
		`Appends surgically to the project's hosts text, preserving comments and blank lines. A duplicate match key is refused with waypoint_already_exists; use waypoint_update. Returns all items and the updated text.`,
}))

var _ = declareTool(routeTool[waypointSetInput, waypointList](toolSpec{
	name:   "waypoint_update",
	route:  "POST /waypoint/update",
	effect: toolDestroys,
	description: `Change where a waypoint redirects its host or host:port (case-insensitive match). ` +
		`Edits the project's hosts text surgically, preserving comments and splitting the hostname off a multi-host line when needed. Returns all items and the updated text.`,
}))

var _ = declareTool(routeTool[waypointRemoveInput, waypointList](toolSpec{
	name:        "waypoint_remove",
	route:       "DELETE /waypoint",
	effect:      toolDestroys,
	description: `Remove a waypoint (host or host:port) surgically from the project's hosts text while preserving comments and sibling hosts. Returns the remaining items and text.`,
}))

var _ = declareTool(routeTool[waypointSetTextInput, waypointList](toolSpec{
	name:   "waypoint_set_text",
	route:  "PUT /waypoint/text",
	effect: toolDestroys,
	description: `Replace the open project's hosts-style waypoints text atomically. Each active line maps an override host or host:port to one or more hostnames or host:ports (like /etc/hosts), supporting # comments, blank lines, optional :port, IPv6, and multi-hop alias chaining. ` +
		`Only the dial destination changes; Host/:authority and TLS SNI stay intact. Invalid syntax, duplicates, or cycles fail with line-numbered errors and leave waypoints unchanged. Returns the resulting items and text.`,
}))

func addWaypointRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /waypoint", func(w http.ResponseWriter, r *http.Request) {
		repo, err := proxy.GetWaypointRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		response, err := getWaypointList(repo)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("PUT /waypoint/text", func(w http.ResponseWriter, r *http.Request) {
		text, err := decodeWaypointTextRequest(r)
		if err != nil {
			writeWaypointValidationError(w, r, err)
			return
		}
		repo, err := proxy.GetWaypointRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		changed, err := proxy.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
			return repo.SetWaypointText(text)
		})
		if err != nil {
			writeWaypointRepositoryError(w, r, err)
			return
		}
		response, err := getWaypointList(repo)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if changed {
			events.publish("waypoint.updated", response)
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /waypoint", func(w http.ResponseWriter, r *http.Request) {
		waypoint, err := decodeWaypointRequest(r)
		if err != nil {
			writeWaypointValidationError(w, r, err)
			return
		}
		repo, err := proxy.GetWaypointRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := proxy.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
			return true, repo.CreateWaypoint(waypoint.Hostname, waypoint.Override)
		}); err != nil {
			writeWaypointRepositoryError(w, r, err)
			return
		}
		response, err := getWaypointList(repo)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("waypoint.added", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /waypoint/update", func(w http.ResponseWriter, r *http.Request) {
		waypoint, err := decodeWaypointRequest(r)
		if err != nil {
			writeWaypointValidationError(w, r, err)
			return
		}
		repo, err := proxy.GetWaypointRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		changed, err := proxy.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
			return repo.UpdateWaypoint(waypoint.Hostname, waypoint.Override)
		})
		if err != nil {
			writeWaypointRepositoryError(w, r, err)
			return
		}
		response, err := getWaypointList(repo)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if changed {
			events.publish("waypoint.updated", response)
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /waypoint", func(w http.ResponseWriter, r *http.Request) {
		hostname, err := decodeWaypointRemoveRequest(r)
		if err != nil {
			writeWaypointValidationError(w, r, err)
			return
		}
		repo, err := proxy.GetWaypointRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := proxy.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
			return true, repo.DeleteWaypoint(hostname)
		}); err != nil {
			writeWaypointRepositoryError(w, r, err)
			return
		}
		response, err := getWaypointList(repo)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("waypoint.removed", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func decodeWaypointRequest(r *http.Request) (waypointSummary, error) {
	var request waypointRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Hostname == nil || request.Override == nil {
		return waypointSummary{}, errInvalidWaypointRequest
	}
	hostname := strings.TrimSpace(*request.Hostname)
	override := strings.TrimSpace(*request.Override)
	if _, err := domain.ValidateWaypointEndpoint("hostname", hostname); err != nil {
		return waypointSummary{}, err
	}
	if _, err := domain.ValidateWaypointEndpoint("override", override); err != nil {
		return waypointSummary{}, err
	}
	return waypointSummary{Hostname: hostname, Override: override}, nil
}

func decodeWaypointRemoveRequest(r *http.Request) (string, error) {
	var request waypointRemoveRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Hostname == nil {
		return "", errInvalidWaypointRequest
	}
	hostname := strings.TrimSpace(*request.Hostname)
	if _, err := domain.ValidateWaypointEndpoint("hostname", hostname); err != nil {
		return "", err
	}
	return hostname, nil
}

func decodeWaypointTextRequest(r *http.Request) (string, error) {
	var request waypointTextRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Text == nil {
		return "", errInvalidWaypointRequest
	}
	return *request.Text, nil
}

func waypointListFromSnapshot(snap *domain.WaypointSnapshot) waypointList {
	if snap == nil {
		return waypointList{Items: []waypointSummary{}, Text: ""}
	}
	waypoints := snap.Items()
	items := make([]waypointSummary, 0, len(waypoints))
	for _, waypoint := range waypoints {
		items = append(items, waypointSummary{Hostname: waypoint.Hostname, Override: waypoint.Override})
	}
	return waypointList{Items: items, Text: snap.Text()}
}

func getWaypointList(repo domain.WaypointRepository) (waypointList, error) {
	text, err := repo.GetWaypointText()
	if err != nil {
		return waypointList{}, err
	}
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		return waypointList{}, err
	}
	return waypointListFromSnapshot(snap), nil
}

func writeWaypointValidationError(w http.ResponseWriter, r *http.Request, err error) {
	var valErr *domain.WaypointValidationError
	if errors.As(err, &valErr) {
		writeJSON(w, r, http.StatusBadRequest, invalidWaypointResponse{
			Error:   "invalid_waypoint_request",
			Message: valErr.Error(),
			Errors:  valErr.Errors,
		})
		return
	}
	writeErrorCode(w, r, http.StatusBadRequest, "invalid_waypoint_request")
}

func writeWaypointRepositoryError(w http.ResponseWriter, r *http.Request, err error) {
	var valErr *domain.WaypointValidationError
	switch {
	case errors.As(err, &valErr):
		writeWaypointValidationError(w, r, valErr)
	case errors.Is(err, domain.ErrWaypointAlreadyExists):
		writeErrorCode(w, r, http.StatusConflict, "waypoint_already_exists")
	case errors.Is(err, domain.ErrNoWaypointForHostname):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
