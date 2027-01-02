package service

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

const extensionTokenHeader = "X-Marasi-Rig-Token"

// errExtensionTokenChanged means a request's X-Marasi-Rig-Token does not
// match the rig installation's current token.
var errExtensionTokenChanged = errors.New("rig state does not match X-Marasi-Rig-Token")

// checkExtensionToken validates an optional X-Marasi-Extension-Token header
// against currentToken. Requests that omit the header pass unchanged. An empty
// currentToken (for untrusted, disabled, error, removed, or missing
// installations) never matches any supplied header value.
func checkExtensionToken(r *http.Request, currentToken string) bool {
	values := r.Header.Values(extensionTokenHeader)
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	token := strings.TrimSpace(values[0])
	if token == "" || currentToken == "" {
		return false
	}
	return token == currentToken
}

func writeExtensionChanged(w http.ResponseWriter, r *http.Request) {
	writeRefusal(w, r, http.StatusConflict, "rig_changed", errExtensionTokenChanged.Error())
}

// extensionIDFromRoute extracts the installation UUID from an admitted
// rig-scoped route (/rigs/{id}/*). Malformed IDs return false so
// the route's own path parser answers 400 bad_request.
func extensionIDFromRoute(r *http.Request) (uuid.UUID, bool) {
	if !strings.HasPrefix(r.URL.Path, "/rigs/") {
		return uuid.Nil, false
	}
	rawID := r.PathValue("id")
	if rawID == "" {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// extensionToken returns the current precondition token for installation id in
// the open project, or "" unless the installation is approved and enabled.
func (lifecycle *ProjectLifecycle) extensionToken(id uuid.UUID) string {
	if lifecycle == nil {
		return ""
	}
	project := lifecycle.openProject()
	if project == nil {
		return ""
	}
	project.extensionsMu.Lock()
	st := project.extStates[id]
	if st == nil || st.Status != domain.ExtensionStatusEnabled {
		project.extensionsMu.Unlock()
		return ""
	}
	token := st.ExtensionToken
	project.extensionsMu.Unlock()
	return token
}

// resolveExtensionToken returns the current precondition token for installation
// id, falling back to loaded runtimes only in lightweight tests where projects
// is nil.
func resolveExtensionToken(projects *ProjectLifecycle, proxy *marasi.Proxy, id uuid.UUID) string {
	if projects != nil {
		return projects.extensionToken(id)
	}
	if proxy == nil {
		return ""
	}
	rt := findExtensionRuntime(proxy, id)
	if rt == nil {
		return ""
	}
	data := rt.MetadataSnapshot()
	st := fallbackExtensionState(&data, rt.HasVM())
	if st.Status != domain.ExtensionStatusEnabled {
		return ""
	}
	return st.ExtensionToken
}

// checkRequestExtensionToken validates an optional X-Marasi-Extension-Token
// header for installation id, writing 409 extension_changed on mismatch.
func checkRequestExtensionToken(projects *ProjectLifecycle, proxy *marasi.Proxy, id uuid.UUID, w http.ResponseWriter, r *http.Request) bool {
	if !checkExtensionToken(r, resolveExtensionToken(projects, proxy, id)) {
		writeExtensionChanged(w, r)
		return false
	}
	return true
}
