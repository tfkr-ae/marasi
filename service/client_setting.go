package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	eventClientSettingUpdated = "client_setting.updated"
	eventClientSettingDeleted = "client_setting.deleted"
)

type clientSettingList struct {
	Items []domain.ClientSetting `json:"items"`
}

type clientSettingAddress struct {
	Client string `json:"client" jsonschema:"client name the setting is stored under, such as marasi-app"`
	Key    string `json:"key" jsonschema:"key of the setting, such as ledger/view"`
}

type clientSettingUpdatedEvent struct {
	Client    string    `json:"client"`
	Key       string    `json:"key"`
	UpdatedAt time.Time `json:"updated_at"`
}

var errInvalidClientSettingBody = errors.New("invalid client setting body")

type clientSettingListInput struct {
	Client string `json:"client" jsonschema:"client name the settings are stored under, such as marasi-app"`
	Prefix string `json:"prefix,omitempty" jsonschema:"list only keys that start with this"`
	optionalProjectToken
}

type clientSettingGetInput struct {
	clientSettingAddress
	optionalProjectToken
}

type clientSettingSetInput struct {
	clientSettingAddress
	Value json.RawMessage `json:"value" jsonschema:"any JSON value, at most 1 MiB; null is stored as a value"`
	requiredProjectToken
}

type clientSettingDeleteInput struct {
	clientSettingAddress
	requiredProjectToken
}

var _ = declareTool(routeTool[clientSettingListInput, clientSettingList](toolSpec{
	name:   "settings_list",
	route:  "GET /client-settings/{client}",
	effect: toolReads,
	description: `List client settings: the JSON values a client, such as marasi-app or your own agent, keeps in the open project under its client name, sorted by key. ` +
		`Values come back in full, so narrow a large list with prefix. A client with no settings gives an empty list. ` +
		`For a rig's settings read its marasi.settings document with document_list instead.`,
}))

var _ = declareTool(clientSettingTool[clientSettingGetInput, domain.ClientSetting](toolSpec{
	name:        "settings_get",
	route:       "GET /client-settings/{client}/{key...}",
	effect:      toolReads,
	description: `Read one client setting: the JSON value a client stored in the open project under a key. Fails with not_found when the client has no such key.`,
}))

var _ = declareTool(clientSettingTool[clientSettingSetInput, domain.ClientSetting](toolSpec{
	name:   "settings_set",
	route:  "PUT /client-settings/{client}/{key...}",
	effect: toolDestroys,
	description: `Store or replace a client setting: a JSON value kept in the open project under a client name and a key. ` +
		`It replaces the whole value and keeps no earlier version, so read it with settings_get first to change part of it. ` +
		`Marasi never reads its meaning. The client name marasi is reserved. Use a client name of your own rather than another client's. ` +
		`For named records with revisions use document_create.`,
}))

var _ = declareTool(clientSettingTool[clientSettingDeleteInput, clientSettingAddress](toolSpec{
	name:        "settings_delete",
	route:       "DELETE /client-settings/{client}/{key...}",
	effect:      toolDestroys,
	description: `Delete one client setting from the open project. It cannot be undone. Deleting a key that does not exist succeeds too.`,
}))

// clientSettingTool returns a tool that calls its route with the key as one
// escaped path segment. A key can hold any printable text, such as "a//b" or
// "..", which would otherwise change the path.
func clientSettingTool[In, Out any](spec toolSpec) *mcpTool {
	return customTool(spec, func(ctx context.Context, call *toolCall, _ In) (Out, error) {
		var none Out
		var key string
		if err := json.Unmarshal(call.arguments["key"], &key); err != nil {
			return none, err
		}
		call.arguments["key"] = json.RawMessage(`"key"`)
		request, err := call.request()
		if err != nil {
			return none, err
		}
		// PathEscape leaves dots, and the mux resolves "." and "..".
		request.url = strings.TrimSuffix(request.url, "key") + strings.ReplaceAll(url.PathEscape(key), ".", "%2E")
		return sendToolRequest[Out](ctx, call, request)
	})
}

// addClientSettingRoutes registers the client setting store (docs/adr/2026-10-14-client-settings-are-opaque.md).
// Values are opaque JSON; Marasi validates only their shape and publishes
// metadata-only events naming client and key without the value.
func addClientSettingRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /client-settings/{client}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := clientSettingRepo(w, r, proxy)
		if !ok {
			return
		}
		settings, err := repo.ListClientSettings(r.PathValue("client"), r.URL.Query().Get("prefix"))
		if err != nil {
			writeClientSettingError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, clientSettingList{Items: settings})
	})
	mux.HandleFunc("GET /client-settings/{client}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := clientSettingRepo(w, r, proxy)
		if !ok {
			return
		}
		setting, err := repo.GetClientSetting(r.PathValue("client"), r.PathValue("key"))
		if err != nil {
			writeClientSettingError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, setting)
	})
	mux.HandleFunc("PUT /client-settings/{client}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := clientSettingRepo(w, r, proxy)
		if !ok {
			return
		}
		value, err := decodeClientSettingBody(w, r)
		if err != nil {
			writeClientSettingError(w, r, domain.ErrInvalidClientSetting)
			return
		}
		setting, err := repo.SetClientSetting(r.PathValue("client"), r.PathValue("key"), value)
		if err != nil {
			writeClientSettingError(w, r, err)
			return
		}
		if events != nil {
			events.publish(eventClientSettingUpdated, clientSettingUpdatedEvent{
				Client:    setting.Client,
				Key:       setting.Key,
				UpdatedAt: setting.UpdatedAt,
			})
		}
		writeJSON(w, r, http.StatusOK, setting)
	})
	mux.HandleFunc("DELETE /client-settings/{client}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := clientSettingRepo(w, r, proxy)
		if !ok {
			return
		}
		address := clientSettingAddress{Client: r.PathValue("client"), Key: r.PathValue("key")}
		deleted, err := repo.DeleteClientSettingIfPresent(address.Client, address.Key)
		if err != nil {
			writeClientSettingError(w, r, err)
			return
		}
		if deleted && events != nil {
			events.publish(eventClientSettingDeleted, address)
		}
		writeJSON(w, r, http.StatusOK, address)
	})
}

// clientSettingRepo returns the open project's store, or writes 404
// not_found when no project is open.
func clientSettingRepo(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy) (domain.ConfigRepository, bool) {
	repo, err := proxy.GetConfigRepo()
	if err != nil {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
		return nil, false
	}
	return repo, true
}

// decodeClientSettingBody reads {"value": <JSON>}. The value may be null.
func decodeClientSettingBody(w http.ResponseWriter, r *http.Request) (json.RawMessage, error) {
	if r.Body == nil {
		return nil, errInvalidClientSettingBody
	}
	// Leave room for the envelope; the store enforces the exact value limit.
	body := http.MaxBytesReader(w, r.Body, domain.MaxClientSettingValueBytes+1024)
	var fields map[string]json.RawMessage
	if !decodeStrictJSON(body, &fields) {
		return nil, errInvalidClientSettingBody
	}
	value, present := fields["value"]
	if !present || len(fields) != 1 {
		return nil, errInvalidClientSettingBody
	}
	return value, nil
}

func writeClientSettingError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := http.StatusInternalServerError, "internal_server_error"
	switch {
	case errors.Is(err, domain.ErrInvalidClientSetting):
		status, code = http.StatusBadRequest, "invalid_client_setting"
	case errors.Is(err, domain.ErrReservedClient):
		status, code = http.StatusBadRequest, "reserved_client"
	case errors.Is(err, domain.ErrClientSettingNotFound):
		status, code = http.StatusNotFound, "not_found"
	}
	writeErrorCode(w, r, status, code)
}
