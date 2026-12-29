package service

import (
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type proxyLogList struct {
	Items      []proxyLogResponse `json:"items"`
	NextCursor *uuid.UUID         `json:"next_cursor"`
}

type proxyLogResponse struct {
	ID          uuid.UUID      `json:"id"`
	Timestamp   string         `json:"timestamp"`
	Level       string         `json:"level"`
	Message     string         `json:"message"`
	Context     map[string]any `json:"context"`
	RequestID   *uuid.UUID     `json:"request_id"`
	ExtensionID *uuid.UUID     `json:"rig_id"`
}

// logsInput is the query of GET /logs.
type logsInput struct {
	Limit  int        `json:"limit,omitempty" jsonschema:"entries to return, 1 to 500; default 200"`
	Cursor *uuid.UUID `json:"cursor,omitempty" jsonschema:"next_cursor of the page before, for older entries; leave out or null for the newest page"`
	optionalProjectToken
}

var _ = declareTool(routeTool[logsInput, proxyLogList](toolSpec{
	name:   "logs",
	route:  "GET /logs",
	effect: toolReads,
	description: `Read the proxy logs of the open project, newest first: errors, warnings and messages from Marasi and its rigs. Look here when a request failed or was not captured, or a rig misbehaves. ` +
		`request_id names the pair an entry is about and rig_id the rig; either can be null. These are Marasi's own logs, not captured traffic, which traffic_list searches.`,
}))

func addLogRoutes(mux routeMux, proxy *marasi.Proxy) {
	mux.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		limit, cursor, err := parseNewestFirstPage(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		if proxy.LogRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		logs, nextCursor, err := proxy.LogRepo.ListLogs(cursor, limit)
		if err != nil {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		items := make([]proxyLogResponse, len(logs))
		for i, entry := range logs {
			items[i] = proxyLogFromDomain(entry)
		}
		writeJSON(w, r, http.StatusOK, proxyLogList{Items: items, NextCursor: nextCursor})
	})
}

func proxyLogFromDomain(entry *domain.Log) proxyLogResponse {
	context := entry.Context
	if context == nil {
		context = map[string]any{}
	}
	return proxyLogResponse{
		ID:          entry.ID,
		Timestamp:   entry.Timestamp.Format(time.RFC3339),
		Level:       entry.Level,
		Message:     entry.Message,
		Context:     context,
		RequestID:   entry.RequestID,
		ExtensionID: entry.ExtensionID,
	}
}
