package service

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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

// addExtensionFnRoutes registers admitted POST /extensions/{id}/fn/{name} for
// invoking exported routes in an enabled packaged extension's Routes VM.
func addExtensionFnRoutes(raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) {
	raw.HandleFunc("POST /extensions/{id}/fn/{name}", func(w http.ResponseWriter, r *http.Request) {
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
		if st, ok := projects.extensionState(id); ok {
			return st.Status, true, nil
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
		writeErrorCode(w, r, http.StatusConflict, "extension_untrusted")
	case domain.ExtensionStatusError:
		writeErrorCode(w, r, http.StatusConflict, "extension_error")
	case domain.ExtensionStatusRemoved:
		writeErrorCode(w, r, http.StatusConflict, "extension_removed")
	default:
		writeErrorCode(w, r, http.StatusConflict, "extension_disabled")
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
		return nil, "invalid_extension_request"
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
		return nil, "invalid_extension_request"
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, "invalid_extension_request"
	}
	return value, ""
}

func writeExtensionFnError(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, id uuid.UUID, routeName string, err error) {
	if errors.Is(err, extensions.ErrRouteNotFound) {
		writeErrorCode(w, r, http.StatusNotFound, "function_not_found")
		return
	}
	if errors.Is(err, extensions.ErrExtensionBusy) {
		writeErrorCode(w, r, http.StatusServiceUnavailable, "extension_busy")
		return
	}
	if routeErr, ok := errors.AsType[*extensions.RouteError](err); ok {
		writeRefusal(w, r, routeErr.Status, routeErr.Code, routeErr.Message)
		return
	}
	recordExtensionRouteProxyLog(proxy, id, routeName, err)
	writeLuaRefusal(w, r, err)
}

func recordExtensionRouteProxyLog(proxy *marasi.Proxy, id uuid.UUID, routeName string, err error) {
	if proxy == nil || proxy.LogRepo == nil {
		return
	}
	logID, idErr := uuid.NewV7()
	if idErr != nil {
		return
	}
	entry := &domain.Log{
		ID:        logID,
		Level:     "ERROR",
		Message:   fmt.Sprintf("Running route %s : %s", routeName, err.Error()),
		Timestamp: time.Now().UTC(),
	}
	_ = core.LogWithExtensionID(id)(entry)
	if insertErr := proxy.LogRepo.InsertLog(entry); insertErr != nil {
		return
	}
	if proxy.OnLog != nil {
		_ = proxy.OnLog(*entry)
	}
}

func writeExtensionFnJSON(w http.ResponseWriter, r *http.Request, value any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		fmt.Fprintf(os.Stderr, "encoding extension route response: %v\n", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("{\"error\":\"internal_server_error\"}\n"))
		return
	}
	payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(payload) > maxExtensionFnResponseBytes {
		writeErrorCode(w, r, http.StatusRequestEntityTooLarge, "response_too_large")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(buf.Bytes()); err != nil {
		fmt.Fprintf(os.Stderr, "writing extension route response: %v\n", err)
	}
}
