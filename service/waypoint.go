package service

import (
	"errors"
	"net"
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
}

type waypointRequest struct {
	Hostname *string `json:"hostname"`
	Override *string `json:"override"`
}

type waypointRemoveRequest struct {
	Hostname *string `json:"hostname"`
}

var errInvalidWaypointRequest = errors.New("invalid waypoint request")

type waypointSetInput struct {
	Hostname string `json:"hostname" jsonschema:"host and port to match, such as api.example.com:443"`
	Override string `json:"override" jsonschema:"host and port to connect to instead, such as 127.0.0.1:8443"`
	requiredProjectToken
}

type waypointRemoveInput struct {
	Hostname string `json:"hostname" in:"body" jsonschema:"host and port of the waypoint, from waypoint_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[struct{ optionalProjectToken }, waypointList](toolSpec{
	name:        "waypoint_list",
	route:       "GET /waypoint",
	effect:      toolReads,
	description: `List the waypoints of the open project: which host and port is redirected to which other one.`,
}))

var _ = declareTool(routeTool[waypointSetInput, waypointList](toolSpec{
	name:   "waypoint_add",
	route:  "POST /waypoint",
	effect: toolChanges,
	description: `Redirect a host without DNS: connect to another host and port whenever traffic goes to this one, for example to reach a staging or local server under its production name. ` +
		`Both need a port. A host and port that already has a waypoint is refused with waypoint_already_exists; use waypoint_update. Returns all waypoints.`,
}))

var _ = declareTool(routeTool[waypointSetInput, waypointList](toolSpec{
	name:        "waypoint_update",
	route:       "POST /waypoint/update",
	effect:      toolDestroys,
	description: `Change where a waypoint redirects its host and port. hostname names the existing waypoint; to match another host, remove it and add a new one. Returns all waypoints.`,
}))

var _ = declareTool(routeTool[waypointRemoveInput, waypointList](toolSpec{
	name:        "waypoint_remove",
	route:       "DELETE /waypoint",
	effect:      toolDestroys,
	description: `Remove a waypoint, so traffic to its host and port goes to the real one again. Returns the waypoints left.`,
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

	mux.HandleFunc("POST /waypoint", func(w http.ResponseWriter, r *http.Request) {
		waypoint, err := decodeWaypointRequest(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_waypoint_request")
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
			if errors.Is(err, domain.ErrWaypointAlreadyExists) {
				writeErrorCode(w, r, http.StatusConflict, "waypoint_already_exists")
			} else {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			}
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
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_waypoint_request")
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
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_waypoint_request")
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
	if _, _, err := net.SplitHostPort(hostname); err != nil {
		return waypointSummary{}, errInvalidWaypointRequest
	}
	if _, _, err := net.SplitHostPort(override); err != nil {
		return waypointSummary{}, errInvalidWaypointRequest
	}
	return waypointSummary{Hostname: hostname, Override: override}, nil
}

func decodeWaypointRemoveRequest(r *http.Request) (string, error) {
	var request waypointRemoveRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Hostname == nil {
		return "", errInvalidWaypointRequest
	}
	hostname := strings.TrimSpace(*request.Hostname)
	if _, _, err := net.SplitHostPort(hostname); err != nil {
		return "", errInvalidWaypointRequest
	}
	return hostname, nil
}

func getWaypointList(repo domain.WaypointRepository) (waypointList, error) {
	waypoints, err := repo.GetWaypoints()
	if err != nil {
		return waypointList{}, err
	}
	items := make([]waypointSummary, 0, len(waypoints))
	for _, waypoint := range waypoints {
		items = append(items, waypointSummary{Hostname: waypoint.Hostname, Override: waypoint.Override})
	}
	return waypointList{Items: items}, nil
}

func writeWaypointRepositoryError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, domain.ErrNoWaypointForHostname) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
}
