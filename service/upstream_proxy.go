package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/localstore"
)

// Upstream proxy events. Each carries the whole redacted list, and only the
// service instance that made the edit publishes it
// (docs/adr/2026-10-23-upstream-proxies-are-listed-per-machine-and-selected-per-project.md).
const (
	upstreamProxyAddedEvent   = "upstream_proxy.added"
	upstreamProxyUpdatedEvent = "upstream_proxy.updated"
	upstreamProxyRemovedEvent = "upstream_proxy.removed"
	// upstreamProxySelectedEvent carries {"name": …}, "" for none.
	upstreamProxySelectedEvent = "upstream_proxy.selected"
)

var errInvalidUpstreamProxyRequest = errors.New("invalid upstream proxy request")

// UpstreamProxy is an upstream proxy list entry as the control API shows it.
// It never holds credentials or the CA's PEM.
type UpstreamProxy struct {
	Name           string `json:"name"`
	Scheme         string `json:"scheme"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	HasCredentials bool   `json:"has_credentials"`
	HasCA          bool   `json:"has_ca"`
}

type upstreamProxyList struct {
	Items []UpstreamProxy `json:"items"`
}

// upstreamProxyListing is GET /upstream-proxy: the list plus the open
// project's selection.
type upstreamProxyListing struct {
	Items []UpstreamProxy `json:"items"`
	UpstreamProxySelection
}

// UpstreamProxySelection is the open project's selection as the control API
// and instance status show it. Selected is "" for none, and Configured is
// true then.
type UpstreamProxySelection struct {
	Selected   string `json:"selected"`
	Configured bool   `json:"configured"`
}

// UpstreamProxies edits the machine's upstream proxy list in marasi.db for one
// service instance, and the open project's selection.
type UpstreamProxies struct {
	mu         sync.Mutex
	configDir  string
	localStore *localStoreHandle
	events     *eventBroadcaster
	// proxy holds the open project and routes its traffic. It is nil in
	// tests of the list alone.
	proxy *marasi.Proxy
}

// NewUpstreamProxies creates the upstream proxy module for a process that
// embeds Marasi without a Server. It edits the list in proxy.ConfigDir's
// marasi.db and publishes no events.
func NewUpstreamProxies(proxy *marasi.Proxy) *UpstreamProxies {
	return newUpstreamProxies(proxy.ConfigDir, nil, nil, proxy)
}

// newUpstreamProxies creates the upstream proxy list module for configDir.
// events receives the list's events, and proxy routes the open project's
// traffic. Either is nil in tests of the list alone.
func newUpstreamProxies(configDir string, localStore *localStoreHandle, events *eventBroadcaster, proxy *marasi.Proxy) *UpstreamProxies {
	return &UpstreamProxies{configDir: configDir, localStore: localStore, events: events, proxy: proxy}
}

var _ = typeSchema[marasi.UpstreamProxyCheckOutcome](&jsonschema.Schema{Type: "string", Enum: []any{
	string(marasi.UpstreamProxyCheckOK), string(marasi.UpstreamProxyNotConfigured), string(marasi.UpstreamProxyInvalid),
	string(marasi.UpstreamProxyRefused), string(marasi.UpstreamProxyAuthRejected), string(marasi.UpstreamProxyTLSVerification),
	string(marasi.UpstreamProxyTimeout), string(marasi.UpstreamProxyRejected), string(marasi.UpstreamProxyFailed),
}})

type upstreamAddInput struct {
	Name string `json:"name" jsonschema:"name for the new entry"`
	URL  string `json:"url" jsonschema:"http, https or socks5://[user:pass@]host:port"`
	CA   string `json:"ca,omitempty" jsonschema:"PEM text of an extra CA certificate to trust for it, not a file path"`
}

type upstreamUpdateInput struct {
	Name string  `json:"name" jsonschema:"name of the entry, from upstream_list"`
	URL  string  `json:"url,omitempty" jsonschema:"new URL, credentials included: http, https or socks5://[user:pass@]host:port"`
	CA   *string `json:"ca,omitempty" jsonschema:"PEM text of the new CA certificate, not a file path; null removes it; leave out to keep it"`
}

type upstreamRemoveInput struct {
	Name string `json:"name" jsonschema:"name of the entry, from upstream_list"`
}

type upstreamCheckInput struct {
	Name   string `json:"name" jsonschema:"name of the entry, from upstream_list"`
	Target string `json:"target" jsonschema:"http or https URL to connect to through it, such as https://example.com"`
}

type upstreamUseInput struct {
	Name string `json:"name" jsonschema:"name of the entry, from upstream_list; an empty string connects directly"`
	requiredProjectToken
}

// upstreamListOnly is why the tools that edit the list take no project token.
const upstreamListOnly = "changes only the machine's upstream proxy list"

var _ = declareTool(routeTool[noInput, upstreamProxyListing](toolSpec{
	name:   "upstream_list",
	route:  "GET /upstream-proxy",
	effect: toolReads,
	description: `List the upstream proxies this machine knows, such as a corporate proxy or a SOCKS5 jump host, and which one the open project sends its traffic through. ` +
		`selected is empty for a direct connection. configured false means the selected one is not on this machine's list, so every request fails until you change it with upstream_use. Credentials and certificates are never shown.`,
}))

var _ = declareTool(routeTool[upstreamAddInput, upstreamProxyList](toolSpec{
	name:           "upstream_add",
	route:          "POST /upstream-proxy",
	effect:         toolChanges,
	noProjectToken: upstreamListOnly,
	description: `Add an upstream proxy (HTTP, HTTPS or SOCKS5) to this machine's list, which every instance on the same config directory shares. ` +
		`It carries no traffic until you select it: test it with upstream_check, then select it with upstream_use. Returns the list.`,
}))

var _ = declareTool(routeTool[upstreamUpdateInput, upstreamProxyList](toolSpec{
	name:           "upstream_update",
	route:          "POST /upstream-proxy/{name}",
	effect:         toolDestroys,
	noProjectToken: upstreamListOnly,
	description: `Change the URL, credentials or CA certificate of an upstream proxy on this machine's list. Give url, ca or both. ` +
		`url replaces the whole URL, so one without credentials removes them. Every project that selected it is affected. Returns the list.`,
}))

var _ = declareTool(routeTool[upstreamRemoveInput, upstreamProxyList](toolSpec{
	name:           "upstream_remove",
	route:          "DELETE /upstream-proxy/{name}",
	effect:         toolDestroys,
	noProjectToken: upstreamListOnly,
	description: `Remove an upstream proxy from this machine's list. A project that selected it keeps the selection, and its requests fail until upstream_use selects another or none. ` +
		`Its credentials cannot be read back. Returns the list.`,
}))

var _ = declareTool(routeTool[upstreamCheckInput, UpstreamProxyCheck](toolSpec{
	name:   "upstream_check",
	route:  "POST /upstream-proxy/{name}/check",
	effect: toolReads,
	description: `Test an upstream proxy with one connection to a target, before you select it with upstream_use. No request is sent, nothing is stored and the selection stays. ` +
		`The call succeeds whatever happens: read outcome, where only ok means it works, and message. An https target's certificate must verify here, though proxied traffic accepts one that does not.`,
}))

var _ = declareTool(routeTool[upstreamUseInput, UpstreamProxySelection](toolSpec{
	name:   "upstream_use",
	route:  "PUT /upstream-proxy-selection",
	effect: toolDestroys, // it replaces the earlier selection
	description: `Select the upstream proxy that all traffic of the open project leaves through, or none to connect directly. The project stores it. ` +
		`Nothing is tested here, and a broken one makes every request fail with a 502 and never falls back to a direct connection, so run upstream_check first.`,
}))

// addUpstreamProxyRoutes registers the machine list on mux and the
// selection, which writes the open project, on projectRoutes.
func addUpstreamProxyRoutes(mux *http.ServeMux, projectRoutes routeMux, proxies *UpstreamProxies) {
	mux.HandleFunc("GET /upstream-proxy", func(w http.ResponseWriter, r *http.Request) {
		items, err := proxies.List(r.Context())
		if err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, upstreamProxyListing{Items: items, UpstreamProxySelection: proxies.Selection()})
	})
	projectRoutes.HandleFunc("PUT /upstream-proxy-selection", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name *string `json:"name"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Name == nil {
			writeUpstreamProxyError(w, r, errInvalidUpstreamProxyRequest)
			return
		}
		if err := proxies.Use(r.Context(), *body.Name); err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, proxies.Selection())
	})
	mux.HandleFunc("POST /upstream-proxy", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name *string `json:"name"`
			URL  *string `json:"url"`
			CA   *string `json:"ca"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Name == nil || body.URL == nil {
			writeUpstreamProxyError(w, r, errInvalidUpstreamProxyRequest)
			return
		}
		entry := marasi.UpstreamProxyConfig{Name: *body.Name, URL: *body.URL}
		if body.CA != nil {
			if *body.CA == "" {
				writeUpstreamProxyError(w, r, errInvalidUpstreamProxyRequest)
				return
			}
			entry.CA = *body.CA
		}
		items, err := proxies.Add(r.Context(), entry)
		if err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, upstreamProxyList{Items: items})
	})
	mux.HandleFunc("POST /upstream-proxy/{name}", func(w http.ResponseWriter, r *http.Request) {
		update, err := decodeUpstreamProxyUpdate(r)
		if err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		items, err := proxies.Update(r.Context(), r.PathValue("name"), update)
		if err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, upstreamProxyList{Items: items})
	})
	mux.HandleFunc("POST /upstream-proxy/{name}/check", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Target *string `json:"target"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Target == nil {
			writeUpstreamProxyError(w, r, errInvalidUpstreamProxyRequest)
			return
		}
		result, err := proxies.Check(r.Context(), r.PathValue("name"), *body.Target)
		if err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, result)
	})
	mux.HandleFunc("DELETE /upstream-proxy/{name}", func(w http.ResponseWriter, r *http.Request) {
		if !emptyRequestBody(r) {
			writeUpstreamProxyError(w, r, errInvalidUpstreamProxyRequest)
			return
		}
		items, err := proxies.Remove(r.Context(), r.PathValue("name"))
		if err != nil {
			writeUpstreamProxyError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, upstreamProxyList{Items: items})
	})
}

// decodeUpstreamProxyUpdate reads {"url"?: string, "ca"?: string|null} with
// at least one field. A null CA removes it.
func decodeUpstreamProxyUpdate(r *http.Request) (marasi.UpstreamProxyUpdate, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || len(fields) == 0 {
		return marasi.UpstreamProxyUpdate{}, errInvalidUpstreamProxyRequest
	}
	var update marasi.UpstreamProxyUpdate
	for name, raw := range fields {
		isNull := bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
		var value string
		if !isNull && json.Unmarshal(raw, &value) != nil {
			return marasi.UpstreamProxyUpdate{}, errInvalidUpstreamProxyRequest
		}
		switch {
		case name == "url" && !isNull:
			update.URL = &value
		case name == "ca" && isNull:
			update.CA = &value
		case name == "ca" && value != "":
			update.CA = &value
		default:
			return marasi.UpstreamProxyUpdate{}, errInvalidUpstreamProxyRequest
		}
	}
	return update, nil
}

func writeUpstreamProxyError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := http.StatusInternalServerError, "internal_server_error", ""
	switch {
	case errors.Is(err, errInvalidUpstreamProxyRequest):
		status, code = http.StatusBadRequest, "invalid_upstream_proxy"
	case errors.Is(err, marasi.ErrInvalidUpstreamProxy):
		// The message names the field at fault and never quotes the URL.
		status, code, message = http.StatusBadRequest, "invalid_upstream_proxy", err.Error()
	case errors.Is(err, marasi.ErrInvalidUpstreamProxyTarget):
		status, code, message = http.StatusBadRequest, "invalid_target", err.Error()
	case errors.Is(err, marasi.ErrUpstreamProxyExists):
		status, code = http.StatusConflict, "upstream_proxy_already_exists"
	case errors.Is(err, marasi.ErrUpstreamProxyNotFound):
		status, code = http.StatusNotFound, "not_found"
	}
	writeJSON(w, r, status, struct {
		Error   string `json:"error"`
		Message string `json:"message,omitempty"`
	}{Error: code, Message: message})
}

// List returns the redacted upstream proxy list in insertion order.
func (u *UpstreamProxies) List(ctx context.Context) ([]UpstreamProxy, error) {
	var items []UpstreamProxy
	err := withLocalStore(ctx, u.localStore, u.configDir, func(store *localstore.Store) error {
		entries, err := store.ListUpstreamProxies(ctx)
		if err != nil {
			return err
		}
		items = redactUpstreamProxyRecords(entries)
		return nil
	})
	return items, err
}

// Add appends entry to the list and returns the redacted list.
func (u *UpstreamProxies) Add(ctx context.Context, entry marasi.UpstreamProxyConfig) ([]UpstreamProxy, error) {
	if err := marasi.ValidateUpstreamProxy(entry); err != nil {
		return nil, err
	}
	return u.edit(ctx, upstreamProxyAddedEvent, func(store *localstore.Store) ([]localstore.UpstreamProxyRecord, error) {
		entries, err := store.AddUpstreamProxy(ctx, localstore.UpstreamProxyRecord{
			Name: entry.Name,
			URL:  entry.URL,
			CA:   entry.CA,
		})
		if errors.Is(err, localstore.ErrAlreadyExists) {
			return nil, fmt.Errorf("%w: %s", marasi.ErrUpstreamProxyExists, entry.Name)
		}
		return entries, err
	})
}

// Update changes the named entry and returns the redacted list.
func (u *UpstreamProxies) Update(ctx context.Context, name string, update marasi.UpstreamProxyUpdate) ([]UpstreamProxy, error) {
	return u.edit(ctx, upstreamProxyUpdatedEvent, func(store *localstore.Store) ([]localstore.UpstreamProxyRecord, error) {
		entries, err := store.UpdateUpstreamProxy(ctx, name, func(existing localstore.UpstreamProxyRecord) (localstore.UpstreamProxyRecord, error) {
			next := marasi.UpstreamProxyConfig{Name: existing.Name, URL: existing.URL, CA: existing.CA}
			if update.URL != nil {
				next.URL = *update.URL
			}
			if update.CA != nil {
				next.CA = *update.CA
			}
			if err := marasi.ValidateUpstreamProxy(next); err != nil {
				return localstore.UpstreamProxyRecord{}, err
			}
			return localstore.UpstreamProxyRecord{Name: next.Name, URL: next.URL, CA: next.CA}, nil
		})
		if errors.Is(err, localstore.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", marasi.ErrUpstreamProxyNotFound, name)
		}
		return entries, err
	})
}

// Remove removes the named entry and returns the redacted list.
func (u *UpstreamProxies) Remove(ctx context.Context, name string) ([]UpstreamProxy, error) {
	return u.edit(ctx, upstreamProxyRemovedEvent, func(store *localstore.Store) ([]localstore.UpstreamProxyRecord, error) {
		entries, err := store.DeleteUpstreamProxy(ctx, name)
		if errors.Is(err, localstore.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", marasi.ErrUpstreamProxyNotFound, name)
		}
		return entries, err
	})
}

// Use stores name as the open project's selection, or clears it when name
// is "", and routes new connections by it. It dials nothing. A name missing
// from this machine's list is not found.
func (u *UpstreamProxies) Use(ctx context.Context, name string) error {
	repository, err := u.proxy.GetConfigRepo()
	if err != nil {
		return err
	}
	u.mu.Lock()
	err = withLocalStore(ctx, u.localStore, u.configDir, func(store *localstore.Store) error {
		if name != "" {
			if _, err := store.GetUpstreamProxy(ctx, name); errors.Is(err, localstore.ErrNotFound) {
				return fmt.Errorf("%w: %s", marasi.ErrUpstreamProxyNotFound, name)
			} else if err != nil {
				return err
			}
		}
		return marasi.StoreUpstreamProxySelection(repository, name)
	})
	u.mu.Unlock()
	if err != nil {
		return err
	}
	u.proxy.SelectUpstreamProxy(name)
	if u.events != nil {
		u.events.publish(upstreamProxySelectedEvent, struct {
			Name string `json:"name"`
		}{Name: name})
	}
	return nil
}

// UpstreamProxyCheck is the result of POST /upstream-proxy/{name}/check.
// Outcome is "ok" or the failure, such as "refused", "auth_rejected",
// "tls_verification" or "timeout".
type UpstreamProxyCheck struct {
	Name    string                           `json:"name"`
	Address string                           `json:"address"`
	Target  string                           `json:"target"`
	Outcome marasi.UpstreamProxyCheckOutcome `json:"outcome"`
	Message string                           `json:"message"`
}

// Check makes one test connection to target through the named upstream
// proxy, selected or not. It publishes nothing, stores nothing and leaves
// the selection alone.
func (u *UpstreamProxies) Check(ctx context.Context, name, target string) (UpstreamProxyCheck, error) {
	result, err := u.proxy.CheckUpstreamProxy(ctx, name, target)
	if err != nil {
		return UpstreamProxyCheck{}, err
	}
	return UpstreamProxyCheck(result), nil
}

// Selection returns the open project's selection.
func (u *UpstreamProxies) Selection() UpstreamProxySelection {
	if u.proxy == nil {
		return UpstreamProxySelection{Configured: true}
	}
	status := u.proxy.UpstreamProxyStatus()
	return UpstreamProxySelection{Selected: status.Name, Configured: status.Configured}
}

// edit runs change and publishes event under u.mu so events leave in the order
// the edits were written.
func (u *UpstreamProxies) edit(ctx context.Context, event string, change func(*localstore.Store) ([]localstore.UpstreamProxyRecord, error)) ([]UpstreamProxy, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var items []UpstreamProxy
	err := withLocalStore(ctx, u.localStore, u.configDir, func(store *localstore.Store) error {
		entries, err := change(store)
		if err != nil {
			return err
		}
		items = redactUpstreamProxyRecords(entries)
		if u.events != nil {
			u.events.publish(event, upstreamProxyList{Items: items})
		}
		return nil
	})
	return items, err
}

// redactUpstreamProxyRecords drops credentials and PEMs. An entry whose URL a
// legacy edit broke is listed with only its name and CA flag.
func redactUpstreamProxyRecords(entries []localstore.UpstreamProxyRecord) []UpstreamProxy {
	items := make([]UpstreamProxy, len(entries))
	for i, entry := range entries {
		items[i] = UpstreamProxy{Name: entry.Name, HasCA: entry.CA != ""}
		if _, address, err := marasi.ParseUpstreamProxyURL(entry.URL); err == nil {
			items[i].Scheme = string(address.Scheme)
			items[i].Host = address.Host
			items[i].Port = address.Port
			items[i].HasCredentials = address.HasCredentials
		}
	}
	return items
}
