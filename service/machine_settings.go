package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/localstore"
)

const (
	// machineSettingsUpdatedEvent is emitted when machine settings change.
	machineSettingsUpdatedEvent = "service.settings.updated"
	// maxMachineSettingsBodyBytes caps the JSON body accepted by PUT /service/settings.
	maxMachineSettingsBodyBytes = 64 << 10
)

var (
	errInvalidMachineSettingsRequest = errors.New("invalid machine settings request")
	errMachineSettingsNotConfigured  = errors.New("machine configuration directory is not set")
)

// MachineSettingsSnapshot is the response of GET and PUT /service/settings,
// and the payload of service.settings.updated. Configured holds the overrides
// stored in marasi.db (0 means default, or unlimited for
// documents.client_quota_bytes), Effective holds the resolved values in use,
// and Defaults holds Marasi's built-in defaults.
type MachineSettingsSnapshot struct {
	Configured marasi.MachineSettings `json:"configured"`
	Effective  marasi.MachineSettings `json:"effective"`
	Defaults   marasi.MachineSettings `json:"defaults"`
}

func machineSettingsSnapshot(configured marasi.MachineSettings) MachineSettingsSnapshot {
	return MachineSettingsSnapshot{
		Configured: configured,
		Effective:  configured.Effective(),
		Defaults:   marasi.DefaultMachineSettings(),
	}
}

// MachineSettings manages machine-level size limits and document quotas stored
// in marasi.db.
type MachineSettings struct {
	mu         sync.Mutex
	configDir  string
	localStore *localStoreHandle
	proxy      *marasi.Proxy
	events     *eventBroadcaster
}

func newMachineSettings(configDir string, localStore *localStoreHandle, proxy *marasi.Proxy, events *eventBroadcaster) *MachineSettings {
	return &MachineSettings{
		configDir:  configDir,
		localStore: localStore,
		proxy:      proxy,
		events:     events,
	}
}

// Get reads marasi.db and returns the configured, effective, and default
// machine settings without changing state.
func (m *MachineSettings) Get(ctx context.Context) (MachineSettingsSnapshot, error) {
	if m == nil || m.configDir == "" {
		return MachineSettingsSnapshot{}, errMachineSettingsNotConfigured
	}
	var snapshot MachineSettingsSnapshot
	err := withLocalStore(ctx, m.localStore, m.configDir, func(store *localstore.Store) error {
		rec, err := store.GetMachineSettings(ctx)
		if err != nil {
			return err
		}
		snapshot = machineSettingsSnapshot(marasi.MachineSettingsFromRecord(rec))
		return nil
	})
	return snapshot, err
}

// Update validates and saves the fields in update to marasi.db, applies them
// immediately to the running proxy, and publishes service.settings.updated in
// write order.
func (m *MachineSettings) Update(ctx context.Context, update marasi.MachineSettingsUpdate) (MachineSettingsSnapshot, error) {
	if m == nil || m.configDir == "" {
		return MachineSettingsSnapshot{}, errMachineSettingsNotConfigured
	}
	if err := validateMachineSettingsUpdate(update); err != nil {
		return MachineSettingsSnapshot{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var snapshot MachineSettingsSnapshot
	err := withLocalStore(ctx, m.localStore, m.configDir, func(store *localstore.Store) error {
		rec, err := store.UpdateMachineSettings(ctx, marasi.MachineSettingsUpdateToRecord(update))
		if err != nil {
			return err
		}
		configured := marasi.MachineSettingsFromRecord(rec)
		if m.proxy != nil {
			m.proxy.ApplyMachineSettings(configured)
		}
		snapshot = machineSettingsSnapshot(configured)
		if m.events != nil {
			m.events.publish(machineSettingsUpdatedEvent, snapshot)
		}
		return nil
	})
	return snapshot, err
}

// machineSettingsOnly is why service_settings_set takes no project_token.
const machineSettingsOnly = "changes machine settings in the config directory, not the open project"

type machineDocumentSettingsInput struct {
	MaxBodyBytes       int64 `json:"max_body_bytes,omitempty" jsonschema:"maximum project document body size in bytes; 0 restores the 5 MiB default; leave out to keep it"`
	MaxAttachmentBytes int64 `json:"max_attachment_bytes,omitempty" jsonschema:"maximum project document attachment size in bytes; 0 restores the 20 MiB default; leave out to keep it"`
	RigQuotaBytes      int64 `json:"rig_quota_bytes,omitempty" jsonschema:"maximum aggregate document and attachment bytes per rig in a project; 0 restores the 50 MiB default; leave out to keep it"`
	RigMaxCount        int64 `json:"rig_max_count,omitempty" jsonschema:"maximum number of documents per rig in a project; 0 restores the 1000 default; leave out to keep it"`
	ClientQuotaBytes   int64 `json:"client_quota_bytes,omitempty" jsonschema:"maximum aggregate document and attachment bytes per client in a project; 0 means unlimited (the default); leave out to keep it"`
}

type machineSettingsSetInput struct {
	BodyThreshold           int64                        `json:"body_threshold,omitempty" jsonschema:"size in bytes past which an HTTP request or response body is forwarded as it arrives instead of buffered; 0 restores the 64 MiB default; leave out to keep it"`
	WebSocketMaxMessageSize int64                        `json:"websocket_max_message_size,omitempty" jsonschema:"maximum WebSocket message size in bytes for new connections; 0 restores the 64 MiB default; leave out to keep it"`
	StreamMaxMessageSize    int64                        `json:"stream_max_message_size,omitempty" jsonschema:"maximum stream message size in bytes for new streamed pairs; 0 restores the 64 MiB default; leave out to keep it"`
	Documents               machineDocumentSettingsInput `json:"documents,omitempty" jsonschema:"project document size limits and per-owner storage quotas; leave out to keep them"`
}

var _ = declareTool(routeTool[noInput, MachineSettingsSnapshot](toolSpec{
	name:   "service_settings_get",
	route:  "GET /service/settings",
	effect: toolReads,
	description: `Read machine-level service settings from the machine config store (marasi.db): configured overrides (0 means default, or unlimited for documents.client_quota_bytes), effective values, and built-in defaults for body_threshold, websocket_max_message_size, stream_max_message_size, and documents limits/quotas. ` +
		`These apply to every service instance sharing the config directory. For project-level client settings use settings_get.`,
}))

var _ = declareTool(routeTool[machineSettingsSetInput, MachineSettingsSnapshot](toolSpec{
	name:           "service_settings_set",
	route:          "PUT /service/settings",
	effect:         toolDestroys,
	noProjectToken: machineSettingsOnly,
	description: `Update machine-level service settings in the machine config store (marasi.db) for every instance sharing the config directory. ` +
		`Give at least one setting; omitted fields stay as they are, 0 restores a setting to its built-in default (or unlimited for documents.client_quota_bytes), and negative values are refused with invalid_settings. ` +
		`Changes take effect immediately on this instance for new HTTP pairs, new WebSocket connections, new streamed pairs, and document operations, and publish service.settings.updated. ` +
		`For project-level client settings use settings_set.`,
}))

// addMachineSettingsRoutes registers GET and PUT /settings on the /service
// sub-mux. They are not admitted because machine settings live in marasi.db
// rather than the open project.
func addMachineSettingsRoutes(mux *http.ServeMux, settings *MachineSettings) {
	mux.HandleFunc("GET /settings", func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := settings.Get(r.Context())
		if err != nil {
			writeMachineSettingsError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, snapshot)
	})
	mux.HandleFunc("PUT /settings", func(w http.ResponseWriter, r *http.Request) {
		update, err := decodeMachineSettingsUpdate(r)
		if err != nil {
			writeMachineSettingsError(w, r, err)
			return
		}
		snapshot, err := settings.Update(r.Context(), update)
		if err != nil {
			writeMachineSettingsError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, snapshot)
	})
}

func writeMachineSettingsError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errInvalidMachineSettingsRequest), errors.Is(err, marasi.ErrInvalidMachineSettings):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_settings", err.Error())
	case errors.Is(err, errMachineSettingsNotConfigured):
		writeRefusal(w, r, http.StatusNotFound, "not_found", err.Error())
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}

func decodeMachineSettingsUpdate(r *http.Request) (marasi.MachineSettingsUpdate, error) {
	if r.Body == nil {
		return marasi.MachineSettingsUpdate{}, fmt.Errorf("%w: request body must be a JSON object with at least one setting", errInvalidMachineSettingsRequest)
	}
	limited := io.LimitReader(r.Body, maxMachineSettingsBodyBytes+1)
	bodyBytes, err := io.ReadAll(limited)
	if err != nil {
		return marasi.MachineSettingsUpdate{}, fmt.Errorf("%w: reading request body", errInvalidMachineSettingsRequest)
	}
	if int64(len(bodyBytes)) > maxMachineSettingsBodyBytes {
		return marasi.MachineSettingsUpdate{}, fmt.Errorf("%w: request body is too large", errInvalidMachineSettingsRequest)
	}
	var fields map[string]json.RawMessage
	if !decodeStrictJSON(bytes.NewReader(bodyBytes), &fields) || len(fields) == 0 {
		return marasi.MachineSettingsUpdate{}, fmt.Errorf("%w: request body must be a JSON object with at least one setting", errInvalidMachineSettingsRequest)
	}

	var unknown []string
	for key := range fields {
		switch key {
		case "body_threshold", "websocket_max_message_size", "stream_max_message_size", "documents":
		default:
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return marasi.MachineSettingsUpdate{}, fmt.Errorf("%w: unknown field %q", errInvalidMachineSettingsRequest, unknown[0])
	}

	var update marasi.MachineSettingsUpdate
	if raw, ok := fields["body_threshold"]; ok {
		v, err := decodeSettingsInt64("body_threshold", raw)
		if err != nil {
			return marasi.MachineSettingsUpdate{}, err
		}
		update.BodyThreshold = &v
	}
	if raw, ok := fields["websocket_max_message_size"]; ok {
		v, err := decodeSettingsInt64("websocket_max_message_size", raw)
		if err != nil {
			return marasi.MachineSettingsUpdate{}, err
		}
		update.WebSocketMaxMessageSize = &v
	}
	if raw, ok := fields["stream_max_message_size"]; ok {
		v, err := decodeSettingsInt64("stream_max_message_size", raw)
		if err != nil {
			return marasi.MachineSettingsUpdate{}, err
		}
		update.StreamMaxMessageSize = &v
	}
	if raw, ok := fields["documents"]; ok {
		docs, err := decodeDocumentsSettingsUpdate(raw)
		if err != nil {
			return marasi.MachineSettingsUpdate{}, err
		}
		update.Documents = docs
	}
	if err := validateMachineSettingsUpdate(update); err != nil {
		return marasi.MachineSettingsUpdate{}, err
	}
	return update, nil
}

func decodeDocumentsSettingsUpdate(raw json.RawMessage) (*marasi.DocumentsConfigUpdate, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%w: documents must be a JSON object with at least one setting", errInvalidMachineSettingsRequest)
	}
	var fields map[string]json.RawMessage
	if !decodeStrictJSON(bytes.NewReader(trimmed), &fields) || len(fields) == 0 {
		return nil, fmt.Errorf("%w: documents must be a JSON object with at least one setting", errInvalidMachineSettingsRequest)
	}

	var unknown []string
	for key := range fields {
		switch key {
		case "max_body_bytes", "max_attachment_bytes", "rig_quota_bytes", "rig_max_count", "client_quota_bytes":
		default:
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, fmt.Errorf("%w: unknown field %q", errInvalidMachineSettingsRequest, "documents."+unknown[0])
	}

	docs := &marasi.DocumentsConfigUpdate{}
	if vRaw, ok := fields["max_body_bytes"]; ok {
		v, err := decodeSettingsInt64("documents.max_body_bytes", vRaw)
		if err != nil {
			return nil, err
		}
		docs.MaxBodyBytes = &v
	}
	if vRaw, ok := fields["max_attachment_bytes"]; ok {
		v, err := decodeSettingsInt64("documents.max_attachment_bytes", vRaw)
		if err != nil {
			return nil, err
		}
		docs.MaxAttachmentBytes = &v
	}
	if vRaw, ok := fields["rig_quota_bytes"]; ok {
		v, err := decodeSettingsInt64("documents.rig_quota_bytes", vRaw)
		if err != nil {
			return nil, err
		}
		docs.ExtensionQuotaBytes = &v
	}
	if vRaw, ok := fields["rig_max_count"]; ok {
		v, err := decodeSettingsInt64("documents.rig_max_count", vRaw)
		if err != nil {
			return nil, err
		}
		docs.ExtensionMaxCount = &v
	}
	if vRaw, ok := fields["client_quota_bytes"]; ok {
		v, err := decodeSettingsInt64("documents.client_quota_bytes", vRaw)
		if err != nil {
			return nil, err
		}
		docs.ClientQuotaBytes = &v
	}
	return docs, nil
}

func decodeSettingsInt64(field string, raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, fmt.Errorf("%w: %s must be an integer, not null", errInvalidMachineSettingsRequest, field)
	}
	var value int64
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return 0, fmt.Errorf("%w: %s must be an integer", errInvalidMachineSettingsRequest, field)
	}
	return value, nil
}

func validateMachineSettingsUpdate(update marasi.MachineSettingsUpdate) error {
	var check marasi.MachineSettings
	hasAny := false
	if update.BodyThreshold != nil {
		check.BodyThreshold = *update.BodyThreshold
		hasAny = true
	}
	if update.WebSocketMaxMessageSize != nil {
		check.WebSocketMaxMessageSize = *update.WebSocketMaxMessageSize
		hasAny = true
	}
	if update.StreamMaxMessageSize != nil {
		check.StreamMaxMessageSize = *update.StreamMaxMessageSize
		hasAny = true
	}
	if update.Documents != nil {
		docHasAny := false
		if update.Documents.MaxBodyBytes != nil {
			check.Documents.MaxBodyBytes = *update.Documents.MaxBodyBytes
			docHasAny = true
		}
		if update.Documents.MaxAttachmentBytes != nil {
			check.Documents.MaxAttachmentBytes = *update.Documents.MaxAttachmentBytes
			docHasAny = true
		}
		if update.Documents.ExtensionQuotaBytes != nil {
			check.Documents.ExtensionQuotaBytes = *update.Documents.ExtensionQuotaBytes
			docHasAny = true
		}
		if update.Documents.ExtensionMaxCount != nil {
			check.Documents.ExtensionMaxCount = *update.Documents.ExtensionMaxCount
			docHasAny = true
		}
		if update.Documents.ClientQuotaBytes != nil {
			check.Documents.ClientQuotaBytes = *update.Documents.ClientQuotaBytes
			docHasAny = true
		}
		if !docHasAny {
			return fmt.Errorf("%w: documents must specify at least one setting", errInvalidMachineSettingsRequest)
		}
		hasAny = true
	}
	if !hasAny {
		return fmt.Errorf("%w: specify at least one setting to update", errInvalidMachineSettingsRequest)
	}
	return check.Validate()
}
