package service

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const projectTokenHeader = "X-Marasi-Project-Token"

// errProjectTokenChanged means a request's X-Marasi-Project-Token does not
// match the open project's (run_id, generation).
var errProjectTokenChanged = errors.New("open project does not match X-Marasi-Project-Token")

// formatProjectToken formats the opaque project token reported in service
// status and project.opened events as <run_id>.<generation>.
func formatProjectToken(runID string, generation uint64) string {
	return fmt.Sprintf("%s.%d", runID, generation)
}

func resolveRunID(runID func() string) string {
	if runID != nil {
		return runID()
	}
	return processRunID
}

// hasProjectTokenHeader reports whether r carries any X-Marasi-Project-Token
// header value (including an empty one).
func hasProjectTokenHeader(r *http.Request) bool {
	return len(r.Header.Values(projectTokenHeader)) > 0
}

// checkProjectToken validates an optional X-Marasi-Project-Token header against
// (runID, generation). Requests that omit the header pass unchanged.
func checkProjectToken(r *http.Request, runID string, generation uint64) bool {
	values := r.Header.Values(projectTokenHeader)
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	token := strings.TrimSpace(values[0])
	if token == "" {
		return false
	}
	return token == formatProjectToken(runID, generation)
}

func writeProjectChanged(w http.ResponseWriter, r *http.Request) {
	writeRefusal(w, r, http.StatusConflict, "project_changed", errProjectTokenChanged.Error())
}

// checkOpenProjectToken validates an optional X-Marasi-Project-Token header
// non-blockingly against the open project's current (run_id, generation).
func checkOpenProjectToken(projects *ProjectLifecycle, runID func() string, w http.ResponseWriter, r *http.Request) bool {
	var generation uint64
	if projects != nil {
		generation = projects.Generation()
	}
	if !checkProjectToken(r, resolveRunID(runID), generation) {
		writeProjectChanged(w, r)
		return false
	}
	return true
}
