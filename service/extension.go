package service

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

type extensionSummary struct {
	ID             uuid.UUID `json:"id"`
	Name           string    `json:"name"`
	Enabled        bool      `json:"enabled"`
	Author         string    `json:"author"`
	Description    string    `json:"description"`
	SourceURL      string    `json:"source_url"`
	ExtensionToken string    `json:"extension_token,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type extensionList struct {
	Items []extensionSummary `json:"items"`
}

type extensionDetail struct {
	extensionSummary
	LuaContent string         `json:"lua_content"`
	Settings   map[string]any `json:"settings"`
	// UICode and Version are the running extension's ui_code and version
	// globals as its last Lua execution left them: the web component a client
	// renders in the extension's UI tab. Each is empty when unset.
	UICode  string `json:"ui_code"`
	Version string `json:"version"`
}

type extensionLogItem struct {
	Time time.Time `json:"time"`
	Text string    `json:"text"`
}

type extensionLogs struct {
	Items []extensionLogItem `json:"items"`
}

type extensionSettings struct {
	Settings map[string]any `json:"settings"`
}

// extensionSettingsUpdated is the data of extension.settings.updated. It names
// the extension so a client rereads only that extension's settings.
type extensionSettingsUpdated struct {
	ID       uuid.UUID      `json:"id"`
	Name     string         `json:"name"`
	Settings map[string]any `json:"settings"`
}

type extensionUpdateRequest struct {
	LuaContent *string `json:"lua_content"`
}

// extensionAddRequest is POST /extension. Name and LuaContent are required.
type extensionAddRequest struct {
	Name        *string `json:"name"`
	LuaContent  *string `json:"lua_content"`
	Description string  `json:"description"`
	Author      string  `json:"author"`
	SourceURL   string  `json:"source_url"`
}

// builtInExtensionSource is the source_url of the extensions every project
// is seeded with (docs/agents/maps/built-in-extensions.md). They cannot be
// removed, and an added extension cannot claim to be one.
const builtInExtensionSource = "marasi-internal"

type extensionSettingsRequest struct {
	Settings *map[string]any `json:"settings"`
}

type extensionCallRequest struct {
	Function *string         `json:"function"`
	Args     json.RawMessage `json:"args"`
}

type extensionEnableRequest struct {
	Enabled *bool `json:"enabled"`
}

type extensionCallResult struct {
	Status string `json:"status"`
}

var errInvalidExtensionRequest = errors.New("invalid extension request")

func addExtensionRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster, localStore *localStoreHandle) {
	mux.HandleFunc("GET /extension", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, r, http.StatusOK, extensionList{Items: listExtensionSummaries(projects, proxy)})
	})

	mux.HandleFunc("GET /extension/{id}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := parsePathID(w, r, "id"); !ok {
			return
		} else if id == domain.LegacyCheckpointExtensionID && proxy.CheckpointRuntime() != nil {
			writeJSON(w, r, http.StatusOK, checkpointLegacyDetail(proxy.CheckpointRuntime().Snapshot()))
			return
		}
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		settings, err := extensionSettingsFromRepository(proxy, runtime.Data.ID)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionDetailFromRuntime(projects, proxy, runtime, settings.Settings))
	})

	mux.HandleFunc("GET /extension/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		writeJSON(w, r, http.StatusOK, extensionLogsFromRuntime(runtime))
	})

	mux.HandleFunc("GET /extension/{id}/settings", func(w http.ResponseWriter, r *http.Request) {
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		settings, err := extensionSettingsFromRepository(proxy, runtime.Data.ID)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, settings)
	})

	mux.HandleFunc("POST /extension/{id}/settings", func(w http.ResponseWriter, r *http.Request) {
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		settings, err := decodeExtensionSettings(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
			return
		}
		repo, err := proxy.GetExtensionRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if err := repo.SetExtensionSettingsByUUID(runtime.Data.ID, settings); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := projects.refreshExtensionDataFingerprint(r.Context(), runtime.Data.ID); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		envelope, err := extensionSettingsFromRepository(proxy, runtime.Data.ID)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		data := runtime.MetadataSnapshot()
		events.publish("extension.settings.updated", extensionSettingsUpdated{ID: data.ID, Name: data.Name, Settings: envelope.Settings})
		writeJSON(w, r, http.StatusOK, envelope)
	})

	// CallFunction can send through the proxy. Keep the execution project-owned
	// until it returns; nested admits proceed so a switch cannot deadlock on it.
	raw.HandleFunc("POST /extension/{id}/call", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		if !runtime.HasVM() {
			if projects != nil {
				if st, found := projects.extensionState(runtime.Data.ID); found {
					switch st.Status {
					case domain.ExtensionStatusUntrusted:
						writeErrorCode(w, r, http.StatusConflict, "extension_untrusted")
						return
					case domain.ExtensionStatusError:
						writeErrorCode(w, r, http.StatusConflict, "extension_error")
						return
					}
				}
			}
			writeErrorCode(w, r, http.StatusConflict, "extension_disabled")
			return
		}
		name, args, err := decodeExtensionCall(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
			return
		}
		if !runtime.CheckGlobalFunction(name) {
			writeErrorCode(w, r, http.StatusNotFound, "function_not_found")
			return
		}
		if err := runtime.CallFunctionContext(r.Context(), name, args...); err != nil {
			writeLuaRefusal(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionCallResult{Status: "called"})
	})

	mux.HandleFunc("GET /extension/{id}/ui", func(w http.ResponseWriter, r *http.Request) {
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		renders, state := runtime.GUISnapshot()
		data := runtime.MetadataSnapshot()
		writeJSON(w, r, http.StatusOK, extensionUI{ID: data.ID, Name: data.Name, Renders: renders, State: state})
	})

	raw.HandleFunc("POST /extension/{id}/enable", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if id == domain.LegacyCheckpointExtensionID && proxy.CheckpointRuntime() != nil {
			enabled, err := decodeExtensionEnable(r)
			if err != nil {
				writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
				return
			}
			snap, ok := performCheckpointEnable(w, r, proxy, enabled)
			if !ok {
				return
			}
			summary := checkpointLegacySummary(snap)
			events.publish("extension.enabled", summary)
			writeJSON(w, r, http.StatusOK, summary)
			return
		}
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		enabled, err := decodeExtensionEnable(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
			return
		}
		if projects != nil {
			if _, _, err := projects.setExtensionEnabled(r.Context(), runtime.Data.ID, enabled); err != nil {
				writeExtensionError(w, r, err)
				return
			}
		} else {
			repo, err := proxy.GetExtensionRepo()
			if err != nil {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
				return
			}
			if err := runtime.SetEnabled(repo, enabled); err != nil {
				writeRepositoryError(w, r, err)
				return
			}
			if !enabled {
				runtime.UnloadVM()
			} else if !runtime.HasVM() {
				if err := runtime.Reload(r.Context(), runtime.MetadataSnapshot().LuaContent); err != nil {
					writeLuaRefusal(w, r, err)
					return
				}
			}
		}
		summary := extensionSummaryForRuntime(projects, proxy, runtime)
		events.publish("extension.enabled", summary)
		writeJSON(w, r, http.StatusOK, summary)
	})

	// Adding runs the extension's Lua, which can send through the proxy, so
	// it is project work like an update.
	raw.HandleFunc("POST /extension", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		var request extensionAddRequest
		if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Name == nil || *request.Name == "" || request.LuaContent == nil || request.SourceURL == builtInExtensionSource {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		stored := &domain.Extension{
			ID: id, Name: *request.Name, LuaContent: *request.LuaContent, Enabled: true,
			Author: request.Author, Description: request.Description, SourceURL: request.SourceURL,
			UpdatedAt: time.Now().UTC().Truncate(time.Second), Settings: map[string]any{},
		}
		runtime, err := projects.addExtension(r.Context(), stored)
		if err != nil {
			switch {
			case errors.Is(err, domain.ErrExtensionNameTaken):
				writeErrorCode(w, r, http.StatusConflict, "extension_name_taken")
			case errors.As(err, new(*extensions.LuaError)):
				writeLuaRefusal(w, r, err)
			default:
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			}
			return
		}
		events.publish("extension.added", extensionSummaryForRuntime(projects, proxy, runtime))
		writeJSON(w, r, http.StatusOK, extensionDetailFromRuntime(projects, proxy, runtime, map[string]any{}))
	})

	// Removing waits for the extension's running Lua to stop, so it is
	// project work too.
	raw.HandleFunc("DELETE /extension/{id}", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if id == domain.LegacyCheckpointExtensionID && proxy.CheckpointRuntime() != nil {
			writeErrorCode(w, r, http.StatusConflict, "extension_built_in")
			return
		}
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		snapshot := runtime.MetadataSnapshot()
		if snapshot.IsPackage() {
			writeErrorCode(w, r, http.StatusConflict, "extension_packaged")
			return
		}
		summary := extensionSummaryFromData(snapshot, "")
		if summary.SourceURL == builtInExtensionSource {
			writeErrorCode(w, r, http.StatusConflict, "extension_built_in")
			return
		}
		if err := projects.removeExtension(r.Context(), runtime); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("extension.removed", summary)
		writeJSON(w, r, http.StatusOK, summary)
	})

	// ExecuteLua can send through the proxy. Keep the execution project-owned
	// until it returns; nested admits proceed so a switch cannot deadlock on it.
	raw.HandleFunc("POST /extension/{id}", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if id == domain.LegacyCheckpointExtensionID && proxy.CheckpointRuntime() != nil {
			lua, err := decodeExtensionUpdate(r)
			if err != nil {
				writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
				return
			}
			snap, ok := performCheckpointScriptUpdate(w, r, proxy, localStore, lua)
			if !ok {
				return
			}
			events.publish("extension.updated", checkpointLegacySummary(snap))
			writeJSON(w, r, http.StatusOK, checkpointLegacyDetail(snap))
			return
		}
		runtime, ok := extensionFromPath(w, r, proxy)
		if !ok {
			return
		}
		snapshot := runtime.MetadataSnapshot()
		if snapshot.IsPackage() {
			writeErrorCode(w, r, http.StatusConflict, "extension_packaged")
			return
		}
		lua, err := decodeExtensionUpdate(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_extension_request")
			return
		}
		repo, err := proxy.GetExtensionRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		var openProj *openProject
		if projects != nil {
			openProj = projects.openProject()
			if openProj != nil {
				runtime.ConfigureService(projects.openExtensionService(openProj), projects.extensionOptions)
				if !runtime.HasVM() {
					runtime.SetParentExecutionContext(projects.executionContext)
				}
			}
		}
		// Build a fresh state before storing: source that fails here must keep
		// any previous working VM intact. For disabled extensions, syntax-check
		// without executing Lua so zero VM is allocated.
		var storeErr error
		storeFn := func() error {
			storeErr = runtime.UpdateLuaContent(repo, lua)
			return storeErr
		}
		if snapshot.Enabled {
			err = runtime.ReloadAndStore(r.Context(), lua, storeFn)
		} else {
			err = runtime.ValidateAndStore(r.Context(), nil, nil, lua, storeFn)
		}
		if err != nil {
			if storeErr == nil {
				writeLuaRefusal(w, r, err)
				return
			}
			writeRepositoryError(w, r, storeErr)
			return
		}
		if projects != nil && openProj != nil {
			updated := runtime.MetadataSnapshot()
			if _, err := projects.trustAndActivateLocalLegacyExtension(r.Context(), openProj, &updated); err != nil {
				writeExtensionError(w, r, err)
				return
			}
		}
		events.publish("extension.updated", extensionSummaryForRuntime(projects, proxy, runtime))
		settings, err := extensionSettingsFromRepository(proxy, runtime.Data.ID)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionDetailFromRuntime(projects, proxy, runtime, settings.Settings))
	})
}

func listExtensionSummaries(projects *ProjectLifecycle, proxy *marasi.Proxy) []extensionSummary {
	items := make([]extensionSummary, 0, len(proxy.LoadedExtensions())+1)
	hasLegacyCheckpoint := false
	for _, runtime := range proxy.LoadedExtensions() {
		data := runtime.MetadataSnapshot()
		if data.ID == domain.LegacyCheckpointExtensionID {
			hasLegacyCheckpoint = true
		}
		items = append(items, extensionSummaryFromData(data, resolveExtensionToken(projects, proxy, data.ID)))
	}
	if !hasLegacyCheckpoint {
		if cp := proxy.CheckpointRuntime(); cp != nil {
			items = append(items, checkpointLegacySummary(cp.Snapshot()))
		}
	}
	slices.SortFunc(items, func(a, b extensionSummary) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})
	return items
}

// checkpointLegacySummary synthesizes the temporary APILevel = 1 legacy
// /extension summary for Checkpoint backed by checkpoint_config.
func checkpointLegacySummary(snap extensions.CheckpointSnapshot) extensionSummary {
	return extensionSummary{
		ID:          domain.LegacyCheckpointExtensionID,
		Name:        "checkpoint",
		Enabled:     snap.Enabled,
		Author:      "Colms",
		Description: "Intercept Requests / Responses",
		SourceURL:   builtInExtensionSource,
		UpdatedAt:   snap.UpdatedAt,
	}
}

// checkpointLegacyDetail synthesizes the temporary APILevel = 1 legacy
// /extension/{id} detail for Checkpoint backed by checkpoint_config.
func checkpointLegacyDetail(snap extensions.CheckpointSnapshot) extensionDetail {
	return extensionDetail{
		extensionSummary: checkpointLegacySummary(snap),
		LuaContent:       snap.LuaContent,
		Settings:         map[string]any{},
		UICode:           "",
		Version:          "",
	}
}

func extensionSummaryFromData(data domain.Extension, extensionToken string) extensionSummary {
	return extensionSummary{
		ID:             data.ID,
		Name:           data.Name,
		Enabled:        data.Enabled,
		Author:         data.Author,
		Description:    data.Description,
		SourceURL:      data.SourceURL,
		ExtensionToken: extensionToken,
		UpdatedAt:      data.UpdatedAt,
	}
}

func extensionSummaryForRuntime(projects *ProjectLifecycle, proxy *marasi.Proxy, runtime *extensions.Runtime) extensionSummary {
	data := runtime.MetadataSnapshot()
	return extensionSummaryFromData(data, resolveExtensionToken(projects, proxy, data.ID))
}

func extensionDetailFromRuntime(projects *ProjectLifecycle, proxy *marasi.Proxy, runtime *extensions.Runtime, settings map[string]any) extensionDetail {
	data := runtime.MetadataSnapshot()
	component := runtime.WebComponentSnapshot()
	return extensionDetail{
		extensionSummary: extensionSummaryFromData(data, resolveExtensionToken(projects, proxy, data.ID)),
		LuaContent:       data.LuaContent,
		Settings:         settings,
		UICode:           component.UICode,
		Version:          component.Version,
	}
}

func extensionSettingsFromRepository(proxy *marasi.Proxy, id uuid.UUID) (extensionSettings, error) {
	repo, err := proxy.GetExtensionRepo()
	if err != nil {
		return extensionSettings{}, err
	}
	settings, err := repo.GetExtensionSettingsByUUID(id)
	if err != nil {
		return extensionSettings{}, err
	}
	if settings == nil {
		settings = map[string]any{}
	}
	return extensionSettings{Settings: settings}, nil
}

func extensionLogsFromRuntime(runtime *extensions.Runtime) extensionLogs {
	logs := runtime.LogSnapshot()
	items := make([]extensionLogItem, 0, len(logs))
	for _, entry := range logs {
		items = append(items, extensionLogItem{Time: entry.Time, Text: entry.Text})
	}
	return extensionLogs{Items: items}
}

func findExtensionRuntime(proxy *marasi.Proxy, id uuid.UUID) *extensions.Runtime {
	for _, runtime := range proxy.LoadedExtensions() {
		if runtime.Data.ID == id {
			return runtime
		}
	}
	return nil
}

// extensionFromPath returns the running extension the {id} path value names,
// answering 400 for a malformed id and 404 for one that is not loaded.
func extensionFromPath(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy) (*extensions.Runtime, bool) {
	id, ok := parsePathID(w, r, "id")
	if !ok {
		return nil, false
	}
	runtime := findExtensionRuntime(proxy, id)
	if runtime == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, false
	}
	return runtime, true
}

func decodeExtensionSettings(r *http.Request) (map[string]any, error) {
	var request extensionSettingsRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Settings == nil || *request.Settings == nil {
		return nil, errInvalidExtensionRequest
	}
	return *request.Settings, nil
}

func decodeExtensionCall(r *http.Request) (string, []any, error) {
	var request extensionCallRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Function == nil || *request.Function == "" {
		return "", nil, errInvalidExtensionRequest
	}
	if len(request.Args) == 0 {
		return *request.Function, nil, nil
	}
	var value any
	if err := json.Unmarshal(request.Args, &value); err != nil {
		return "", nil, errInvalidExtensionRequest
	}
	args, ok := value.([]any)
	if !ok {
		return "", nil, errInvalidExtensionRequest
	}
	return *request.Function, args, nil
}

func decodeExtensionEnable(r *http.Request) (bool, error) {
	var request extensionEnableRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Enabled == nil {
		return false, errInvalidExtensionRequest
	}
	return *request.Enabled, nil
}

func decodeExtensionUpdate(r *http.Request) (string, error) {
	var request extensionUpdateRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.LuaContent == nil {
		return "", errInvalidExtensionRequest
	}
	return *request.LuaContent, nil
}

// writeLuaRefusal refuses a failed Lua run with the message Lua raised.
func writeLuaRefusal(w http.ResponseWriter, r *http.Request, err error) {
	message := err.Error()
	if luaErr, ok := errors.AsType[*extensions.LuaError](err); ok {
		message = luaErr.Message
	}
	writeRefusal(w, r, http.StatusBadRequest, "lua_error", message)
}
