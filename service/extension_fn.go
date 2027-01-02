package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

const (
	maxExtensionFnRequestBytes  = 4 << 20  // 4 MiB request cap
	maxExtensionFnResponseBytes = 16 << 20 // 16 MiB response cap
)

type rigCallInput struct {
	rigInput
	Name  string `json:"name" jsonschema:"name of the exported route, from index.routes in rig_get, or an action's route from manifest.actions"`
	Input any    `json:"input,omitempty" in:"whole-body" jsonschema:"any JSON value to pass to the route; {} when left out"`
	requiredProjectToken
}

type rigCallOutput struct {
	Result json.RawMessage `json:"result"`
}

var _ = declareTool(routeTool[rigCallInput, rigCallOutput](toolSpec{
	name:        "rig_call",
	route:       "POST /rigs/{id}/fn/{name}",
	effect:      toolDestroys, // a route does whatever its rig was allowed to
	resultField: "result",
	description: `Call a route (function) that an enabled rig exports from routes.lua, or run one of its actions, and return what it returned in result. ` +
		`For an action, take its route and the rig_token from rig_get, and pass the input that rig_api describes under actions, such as ids for an action on pairs. If the action has confirm set, ask the user first. ` +
		`The route can do anything the rig's permissions allow, such as change the project or send requests; index.routes says which are readonly. ` +
		`An error in its Lua is refused with lua_error and the message Lua raised. A rig can also refuse with codes of its own.`,
}))

// addExtensionFnRoutes registers admitted POST /rigs/{id}/fn/{name} for
// invoking exported routes in an enabled packaged rig's Routes VM.
func addExtensionFnRoutes(raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) {
	raw.HandleFunc("POST /rigs/{id}/fn/{name}", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()

		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if projects == nil && !checkRequestExtensionToken(nil, proxy, id, w, r) {
			return
		}
		routeName := r.PathValue("name")
		if routeName == "" {
			writeErrorCode(w, r, http.StatusNotFound, "function_not_found")
			return
		}

		// Verify installation exists and is enabled.
		status, exists, err := resolveExtensionStatusForFn(projects, proxy, id)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if !exists {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if status != domain.ExtensionStatusEnabled {
			writeNonEnabledExtensionStatus(w, r, status)
			return
		}

		rt := findExtensionRuntime(proxy, id)
		if rt == nil || !rt.HasRoutesVM() || !rt.HasRoute(routeName) {
			writeErrorCode(w, r, http.StatusNotFound, "function_not_found")
			return
		}

		input, errCode := decodeExtensionFnBody(r)
		if errCode != "" {
			if errCode == "request_too_large" {
				writeErrorCode(w, r, http.StatusRequestEntityTooLarge, errCode)
			} else {
				writeErrorCode(w, r, http.StatusBadRequest, errCode)
			}
			return
		}

		result, err := rt.CallRoute(r.Context(), routeName, input)
		if err != nil {
			writeExtensionFnError(w, r, proxy, id, routeName, err)
			return
		}

		writeExtensionFnJSON(w, r, result)
	})
}

func resolveExtensionStatusForFn(projects *ProjectLifecycle, proxy *marasi.Proxy, id uuid.UUID) (domain.ExtensionStatus, bool, error) {
	if projects != nil {
		if status, ok := projects.extensionStatus(id); ok {
			return status, true, nil
		}
		// Double-check repository for dormant/removed rows or not-found.
		if proxy != nil {
			if repo, err := proxy.GetExtensionRepo(); err == nil {
				ext, err := repo.GetExtensionByUUID(id)
				if errors.Is(err, sql.ErrNoRows) {
					return "", false, nil
				}
				if err != nil {
					return "", false, err
				}
				if ext.State == domain.ExtensionStateRemoved {
					return domain.ExtensionStatusRemoved, true, nil
				}
				return resolveExtensionState(projects, proxy, ext).Status, true, nil
			}
		}
		return "", false, nil
	}
	if proxy == nil {
		return "", false, nil
	}
	rt := findExtensionRuntime(proxy, id)
	if rt == nil {
		return "", false, nil
	}
	data := rt.MetadataSnapshot()
	return fallbackExtensionState(&data, rt.HasVM()).Status, true, nil
}

func writeNonEnabledExtensionStatus(w http.ResponseWriter, r *http.Request, status domain.ExtensionStatus) {
	switch status {
	case domain.ExtensionStatusUntrusted:
		writeErrorCode(w, r, http.StatusConflict, "rig_untrusted")
	case domain.ExtensionStatusError:
		writeErrorCode(w, r, http.StatusConflict, "rig_error")
	case domain.ExtensionStatusRemoved:
		writeErrorCode(w, r, http.StatusConflict, "rig_removed")
	default:
		writeErrorCode(w, r, http.StatusConflict, "rig_disabled")
	}
}

// decodeExtensionFnBody reads up to 4 MiB of JSON request body. An empty (or
// whitespace-only) body is treated as {}.
func decodeExtensionFnBody(r *http.Request) (any, string) {
	if r.Body == nil {
		return map[string]any{}, ""
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxExtensionFnRequestBytes+1))
	if err != nil {
		return nil, "invalid_rig_request"
	}
	if len(raw) > maxExtensionFnRequestBytes {
		return nil, "request_too_large"
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, ""
	}

	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&value); err != nil {
		return nil, "invalid_rig_request"
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, "invalid_rig_request"
	}
	return value, ""
}

func writeExtensionFnError(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, id uuid.UUID, routeName string, err error) {
	if errors.Is(err, extensions.ErrRouteNotFound) {
		writeErrorCode(w, r, http.StatusNotFound, "function_not_found")
		return
	}
	if errors.Is(err, extensions.ErrExtensionBusy) {
		writeErrorCode(w, r, http.StatusServiceUnavailable, "rig_busy")
		return
	}
	if routeErr, ok := errors.AsType[*extensions.RouteError](err); ok {
		writeRefusal(w, r, routeErr.Status, routeErr.Code, routeErr.Message)
		return
	}
	if !(errors.Is(err, context.Canceled) && r.Context().Err() != nil) {
		recordExtensionRouteProxyLog(proxy, id, routeName, err)
	}
	writeLuaRefusal(w, r, err)
}

func recordExtensionRouteProxyLog(proxy *marasi.Proxy, id uuid.UUID, routeName string, err error) {
	if proxy == nil {
		return
	}
	msg := fmt.Sprintf("Running route %s : %s", routeName, err.Error())
	if proxy.DBWriterRunning() {
		_ = proxy.WriteLog("ERROR", msg, core.LogWithExtensionID(id))
		return
	}
	if proxy.LogRepo == nil {
		return
	}
	logID, idErr := uuid.NewV7()
	if idErr != nil {
		return
	}
	entry := &domain.Log{
		ID:        logID,
		Level:     "ERROR",
		Message:   msg,
		Timestamp: time.Now().UTC(),
	}
	_ = core.LogWithExtensionID(id)(entry)
	_ = proxy.LogRepo.InsertLog(entry)
}

func writeExtensionFnJSON(w http.ResponseWriter, r *http.Request, value any) {
	writeJSONWithLimit(w, r, http.StatusOK, value, maxExtensionFnResponseBytes, "response_too_large")
}
