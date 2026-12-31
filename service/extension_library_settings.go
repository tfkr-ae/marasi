package service

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

type extensionLibrarySettingsSetRequest struct {
	Settings map[string]any `json:"settings"`
}

// rigLibrarySettingsUpdatedEvent is the metadata-only payload published on
// GET /events when a library package's global settings change or are reset.
// Setting values are never included on the event stream.
type rigLibrarySettingsUpdatedEvent struct {
	PackageID     string    `json:"package_id"`
	SettingsToken string    `json:"settings_token"`
	OverrideCount int       `json:"override_count"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func publishLibrarySettingsUpdated(events *eventBroadcaster, settings localstore.LibrarySettings) {
	if events == nil {
		return
	}
	updatedAt := time.Now().UTC()
	if settings.UpdatedAt != nil {
		updatedAt = *settings.UpdatedAt
	}
	events.publish(eventRigLibrarySettingsUpdated, rigLibrarySettingsUpdatedEvent{
		PackageID:     settings.PackageID,
		SettingsToken: settings.SettingsToken,
		OverrideCount: len(settings.Overrides),
		UpdatedAt:     updatedAt,
	})
}

func setLibrarySettingsETag(w http.ResponseWriter, token string) {
	if token != "" {
		w.Header().Set("ETag", strconv.Quote(token))
	}
}

func parseLibrarySettingsIfMatch(r *http.Request) (*string, bool) {
	values := r.Header.Values("If-Match")
	if len(values) == 0 {
		return nil, true
	}
	if len(values) > 1 {
		return nil, false
	}
	token, err := localstore.ParseLibrarySettingsIfMatch(values[0])
	if err != nil {
		return nil, false
	}
	return &token, true
}

var _ = declareTool(routeTool[rigPackageInput, localstore.LibrarySettings](toolSpec{
	name:   "rig_library_settings_get",
	route:  "GET /rigs/library/{author}/{slug}/settings",
	effect: toolReads,
	description: `Read a rig library package's global settings on the instance machine: effective values for every declared setting (settings), only the explicitly saved global overrides (overrides), and settings_token for concurrent edits. ` +
		`Global settings are copied once into new projects and fresh installs; changing them never alters rigs already installed in projects.`,
}))

type rigLibrarySettingsSetInput struct {
	rigPackageInput
	Settings map[string]any `json:"settings" jsonschema:"global override values to save, by key; replaces the saved global overrides (omit a key to inherit the package default, or pass {} to clear all)"`
	IfMatch  string         `json:"if_match,omitempty" jsonschema:"settings_token from rig_library_settings_get; fails with rig_settings_changed if the saved global settings changed since"`
}

var _ = declareTool(routeTool[rigLibrarySettingsSetInput, localstore.LibrarySettings](toolSpec{
	name:           "rig_library_settings_set",
	route:          "PUT /rigs/library/{author}/{slug}/settings",
	effect:         toolDestroys, // replaces saved global overrides
	noProjectToken: machineLibraryOnly,
	description: `Replace a rig library package's saved global setting overrides on the instance machine. Only keys present in settings are stored as global overrides; omitted keys inherit the package default. ` +
		`Every key and value is validated against the library package's manifest (rig_library_get). Pass if_match from rig_library_settings_get to refuse concurrent edits with rig_settings_changed. ` +
		`Changes apply only to new projects and future fresh installs, never to rigs already installed in projects.`,
}))

type rigLibrarySettingsResetInput struct {
	rigPackageInput
	IfMatch string `json:"if_match,omitempty" jsonschema:"settings_token from rig_library_settings_get; fails with rig_settings_changed if the saved global settings changed since"`
}

var _ = declareTool(routeTool[rigLibrarySettingsResetInput, localstore.LibrarySettings](toolSpec{
	name:           "rig_library_settings_reset",
	route:          "DELETE /rigs/library/{author}/{slug}/settings",
	effect:         toolDestroys,
	noProjectToken: machineLibraryOnly,
	description: `Reset all saved global setting overrides for a rig library package back to its package defaults on the instance machine. ` +
		`Pass if_match from rig_library_settings_get to guard against concurrent edits. Existing project installations are not changed.`,
}))

type rigLibrarySettingsResetKeyInput struct {
	rigPackageInput
	Key     string `json:"key" jsonschema:"declared setting key to reset to its package default"`
	IfMatch string `json:"if_match,omitempty" jsonschema:"settings_token from rig_library_settings_get; fails with rig_settings_changed if the saved global settings changed since"`
}

var _ = declareTool(routeTool[rigLibrarySettingsResetKeyInput, localstore.LibrarySettings](toolSpec{
	name:           "rig_library_settings_reset_key",
	route:          "DELETE /rigs/library/{author}/{slug}/settings/{key}",
	effect:         toolDestroys,
	noProjectToken: machineLibraryOnly,
	description: `Reset one saved global setting override for a rig library package back to its package default on the instance machine, keeping all other saved global overrides. ` +
		`Pass if_match from rig_library_settings_get to guard against concurrent edits. Existing project installations are not changed.`,
}))

func addExtensionLibrarySettingsRoutes(mux *http.ServeMux, storeHandle *localStoreHandle, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /rigs/library/{author}/{slug}/settings", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		settings, err := store.GetLibrarySettings(r.Context(), packageID)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		setLibrarySettingsETag(w, settings.SettingsToken)
		writeJSON(w, r, http.StatusOK, settings)
	})

	mux.HandleFunc("PUT /rigs/library/{author}/{slug}/settings", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		expectedToken, ok := parseLibrarySettingsIfMatch(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		maxBody := domain.DefaultDocumentLimits().MaxBodyBytes
		if proxy != nil {
			maxBody = proxy.DocumentLimits().MaxBodyBytes
		}
		var req extensionLibrarySettingsSetRequest
		if err := decodeStrictBoundedJSON(w, r, documentRequestMaxBytes(maxBody), &req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeRefusal(w, r, http.StatusRequestEntityTooLarge, "document_too_large", "library settings request exceeds maximum size")
				return
			}
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		if req.Settings == nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		settings, changed, err := store.SetLibrarySettings(r.Context(), packageID, req.Settings, expectedToken, maxBody)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if changed {
			publishLibrarySettingsUpdated(events, settings)
		}
		setLibrarySettingsETag(w, settings.SettingsToken)
		writeJSON(w, r, http.StatusOK, settings)
	})

	mux.HandleFunc("DELETE /rigs/library/{author}/{slug}/settings", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		expectedToken, ok := parseLibrarySettingsIfMatch(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		if !emptyRequestBody(r) {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		settings, changed, err := store.ResetLibrarySettings(r.Context(), packageID, expectedToken)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if changed {
			publishLibrarySettingsUpdated(events, settings)
		}
		setLibrarySettingsETag(w, settings.SettingsToken)
		writeJSON(w, r, http.StatusOK, settings)
	})

	mux.HandleFunc("DELETE /rigs/library/{author}/{slug}/settings/{key}", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		expectedToken, ok := parseLibrarySettingsIfMatch(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		if !emptyRequestBody(r) {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		key := r.PathValue("key")
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		settings, changed, err := store.ResetLibrarySettingKey(r.Context(), packageID, key, expectedToken)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if changed {
			publishLibrarySettingsUpdated(events, settings)
		}
		setLibrarySettingsETag(w, settings.SettingsToken)
		writeJSON(w, r, http.StatusOK, settings)
	})
}
