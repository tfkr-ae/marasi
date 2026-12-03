package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

type checkpointHTTPItem struct {
	ID            uuid.UUID `json:"id"`
	Type          string    `json:"type"`
	Raw           []byte    `json:"raw"`
	InterceptedAt time.Time `json:"intercepted_at"`
}

type checkpointWebSocketItem struct {
	ID            uuid.UUID      `json:"id"`
	Type          string         `json:"type"`
	Payload       []byte         `json:"payload"`
	Opcode        int            `json:"opcode"`
	Direction     string         `json:"direction"`
	ConnectionID  uuid.UUID      `json:"connection_id"`
	RequestID     uuid.UUID      `json:"request_id"`
	FrameCount    int            `json:"frame_count"`
	Compressed    bool           `json:"compressed"`
	Metadata      map[string]any `json:"metadata"`
	InterceptedAt time.Time      `json:"intercepted_at"`
}

// checkpointStreamItem is a held stream message. Text is its text form
// (stream.TextSubject), null when its framing and codec have none.
type checkpointStreamItem struct {
	ID      uuid.UUID `json:"id"`
	Type    string    `json:"type"`
	Payload []byte    `json:"payload"`
	Text    *string   `json:"text"`
	// Form is the form a protobuf message's text is in, named or
	// protoscope; null for a JSON codec's text or no text.
	Form          *string        `json:"form"`
	Direction     string         `json:"direction"`
	Framing       string         `json:"framing"`
	PairID        uuid.UUID      `json:"pair_id"`
	Flags         *uint8         `json:"flags"`
	Compressed    bool           `json:"compressed"`
	Metadata      map[string]any `json:"metadata"`
	InterceptedAt time.Time      `json:"intercepted_at"`
}

// checkpointTrailerItem is a held trailer block of a streamed pair's
// direction, edited through raw.
type checkpointTrailerItem struct {
	ID            uuid.UUID      `json:"id"`
	Type          string         `json:"type"`
	Raw           []byte         `json:"raw"`
	Direction     string         `json:"direction"`
	Framing       string         `json:"framing"`
	PairID        uuid.UUID      `json:"pair_id"`
	Metadata      map[string]any `json:"metadata"`
	InterceptedAt time.Time      `json:"intercepted_at"`
}

type checkpointList struct {
	Items              []any `json:"items"`
	Intercept          bool  `json:"intercept"`
	WebsocketIntercept bool  `json:"websocket_intercept"`
	StreamIntercept    bool  `json:"stream_intercept"`
}

// checkpointResolvedEvent is the data of checkpoint.forwarded and checkpoint.dropped.
// RequestID is the upgrade request of a WebSocket item, the pair of a stream
// item, and null for an HTTP item.
type checkpointResolvedEvent struct {
	ID        uuid.UUID            `json:"id"`
	Type      string               `json:"type"`
	RequestID *uuid.UUID           `json:"request_id"`
	Reason    checkpointResolution `json:"reason"`
}

// checkpointResolution says how a Checkpoint item left Checkpoint, so a client
// can tell a user's drop from a hold whose client left
// (docs/adr/2026-10-13-checkpoint-hold-ends-when-its-client-leaves.md).
type checkpointResolution string

const (
	checkpointForwarded checkpointResolution = "forwarded"
	checkpointDropped   checkpointResolution = "dropped"
	checkpointAbandoned checkpointResolution = "abandoned"
	checkpointShutdown  checkpointResolution = "shutdown"
)

type checkpointFlags struct {
	Intercept          bool `json:"intercept"`
	WebsocketIntercept bool `json:"websocket_intercept"`
	StreamIntercept    bool `json:"stream_intercept"`
}

var errInvalidCheckpointRequest = errors.New("invalid checkpoint request")

func addCheckpointRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /checkpoint", func(w http.ResponseWriter, r *http.Request) {
		kind, err := parseCheckpointKind(r)
		if err != nil {
			writeCheckpointError(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		writeJSON(w, r, http.StatusOK, getCheckpointList(proxy, kind))
	})

	mux.HandleFunc("GET /checkpoint/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseCheckpointID(w, r)
		if !ok {
			return
		}
		want, err := parseTextForm(r)
		if err != nil {
			writeTextFormError(w, r, "invalid_checkpoint_request", err)
			return
		}
		item, found := proxy.GetCheckpoint(id)
		if !found {
			writeCheckpointError(w, r, http.StatusNotFound, "not_found")
			return
		}
		if item.Type == domain.CheckpointTypeStream && want != "" {
			text, form, ok, err := proxy.CheckpointStreamText(id, want)
			switch {
			case errors.Is(err, marasi.ErrCheckpointNotFound):
				writeCheckpointError(w, r, http.StatusNotFound, "not_found")
				return
			case err != nil:
				writeTextFormError(w, r, "invalid_checkpoint_request", err)
				return
			}
			item.Text, item.HasText, item.TextForm = text, ok, string(form)
		}
		writeJSON(w, r, http.StatusOK, checkpointItemFromDomain(item))
	})

	mux.HandleFunc("POST /checkpoint/{id}/forward", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseCheckpointID(w, r)
		if !ok {
			return
		}
		item, found := proxy.GetCheckpoint(id)
		if !found {
			writeCheckpointError(w, r, http.StatusNotFound, "not_found")
			return
		}
		fwd, err := decodeCheckpointForward(r, item.Type)
		if err != nil {
			writeCheckpointError(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		if err := proxy.ForwardCheckpoint(id, fwd); err != nil {
			writeCheckpointForwardError(w, r, err)
			return
		}
		events.publish("checkpoint.forwarded", checkpointResolvedEventFromDomain(item, checkpointForwarded))
		writeJSON(w, r, http.StatusOK, getCheckpointList(proxy, ""))
	})

	mux.HandleFunc("POST /checkpoint/{id}/drop", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseCheckpointID(w, r)
		if !ok {
			return
		}
		item, found := proxy.GetCheckpoint(id)
		if !found {
			writeCheckpointError(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := decodeCheckpointDrop(r); err != nil {
			writeCheckpointError(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		if err := proxy.DropCheckpoint(id); err != nil {
			if errors.Is(err, marasi.ErrCheckpointNotFound) {
				writeCheckpointError(w, r, http.StatusNotFound, "not_found")
				return
			}
			if errors.Is(err, marasi.ErrStreamLengthDeclared) {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_checkpoint_request", err.Error())
				return
			}
			writeCheckpointError(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("checkpoint.dropped", checkpointResolvedEventFromDomain(item, checkpointDropped))
		writeJSON(w, r, http.StatusOK, getCheckpointList(proxy, ""))
	})

	mux.HandleFunc("POST /checkpoint/forward", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointBulk(w, r, proxy, events, "checkpoint.forwarded", checkpointForwarded, func(id uuid.UUID) error {
			return proxy.ForwardCheckpoint(id, marasi.CheckpointForward{})
		})
	})

	mux.HandleFunc("POST /checkpoint/drop", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointBulk(w, r, proxy, events, "checkpoint.dropped", checkpointDropped, proxy.DropCheckpoint)
	})

	mux.HandleFunc("POST /checkpoint/intercept", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointFlag(w, r, proxy, events, "intercept", proxy.GetIntercept, proxy.SetIntercept)
	})

	mux.HandleFunc("POST /checkpoint/websocket-intercept", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointFlag(w, r, proxy, events, "websocket_intercept", proxy.GetWebSocketIntercept, proxy.SetWebSocketIntercept)
	})

	mux.HandleFunc("POST /checkpoint/stream-intercept", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointFlag(w, r, proxy, events, "stream_intercept", proxy.GetStreamIntercept, proxy.SetStreamIntercept)
	})
}

// checkpointBulkResult answers a bulk forward or drop. Gone counts ids that
// were not held when their turn came: already resolved, never held, or not a
// Checkpoint item at all.
type checkpointBulkResult struct {
	Done   int `json:"done"`
	Gone   int `json:"gone"`
	Failed int `json:"failed"`
}

// serveCheckpointBulk resolves each id in {"ids": [...]} in order, counting a
// repeated id once, and publishes event for each item it resolved, as the
// single-item route does. A bulk forward sends each item's original bytes.
func serveCheckpointBulk(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, events *eventBroadcaster, event string, reason checkpointResolution, resolve func(uuid.UUID) error) {
	var body struct {
		IDs []uuid.UUID `json:"ids"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) || len(body.IDs) == 0 {
		writeRefusal(w, r, http.StatusBadRequest, "invalid_checkpoint_request", `send {"ids": [...]} with at least one Checkpoint item UUID`)
		return
	}
	var result checkpointBulkResult
	seen := make(map[uuid.UUID]bool, len(body.IDs))
	for _, id := range body.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		item, found := proxy.GetCheckpoint(id)
		if !found {
			result.Gone++
			continue
		}
		switch err := resolve(id); {
		case err == nil:
			result.Done++
			events.publish(event, checkpointResolvedEventFromDomain(item, reason))
		case errors.Is(err, marasi.ErrCheckpointNotFound):
			result.Gone++
		default:
			result.Failed++
		}
	}
	writeJSON(w, r, http.StatusOK, result)
}

func serveCheckpointFlag(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, events *eventBroadcaster, field string, get func() bool, set func(bool)) {
	value, err := decodeCheckpointFlag(r, field)
	if err != nil {
		writeCheckpointError(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
		return
	}
	changed := get() != value
	set(value)
	response := getCheckpointList(proxy, "")
	if changed {
		events.publish("checkpoint.updated", checkpointFlags{
			Intercept:          response.Intercept,
			WebsocketIntercept: response.WebsocketIntercept,
			StreamIntercept:    response.StreamIntercept,
		})
	}
	writeJSON(w, r, http.StatusOK, response)
}

func parseCheckpointKind(r *http.Request) (string, error) {
	kind := r.URL.Query().Get("kind")
	switch kind {
	case "", "http", "websocket", "stream", "trailer":
		return kind, nil
	default:
		return "", errInvalidCheckpointRequest
	}
}

func parseCheckpointID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeCheckpointError(w, r, http.StatusBadRequest, "bad_request")
		return uuid.Nil, false
	}
	return id, true
}

func getCheckpointList(proxy *marasi.Proxy, kind string) checkpointList {
	items := make([]any, 0)
	for _, item := range proxy.CheckpointItems() {
		switch kind {
		case "http":
			if item.Type != domain.CheckpointTypeRequest && item.Type != domain.CheckpointTypeResponse {
				continue
			}
		case "websocket", "stream", "trailer":
			if item.Type != kind {
				continue
			}
		}
		items = append(items, checkpointItemFromDomain(item))
	}
	return checkpointList{
		Items:              items,
		Intercept:          proxy.GetIntercept(),
		WebsocketIntercept: proxy.GetWebSocketIntercept(),
		StreamIntercept:    proxy.GetStreamIntercept(),
	}
}

func checkpointItemFromDomain(item domain.CheckpointItem) any {
	if item.Type == domain.CheckpointTypeTrailer {
		metadata := item.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		return checkpointTrailerItem{
			ID:            item.ID,
			Type:          item.Type,
			Raw:           item.Raw,
			Direction:     item.Direction,
			Framing:       item.Framing,
			PairID:        item.PairID,
			Metadata:      metadata,
			InterceptedAt: item.InterceptedAt,
		}
	}
	if item.Type == domain.CheckpointTypeStream {
		metadata := item.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		streamItem := checkpointStreamItem{
			ID:            item.ID,
			Type:          item.Type,
			Payload:       item.Payload,
			Direction:     item.Direction,
			Framing:       item.Framing,
			PairID:        item.PairID,
			Flags:         item.Flags,
			Compressed:    item.Compressed,
			Metadata:      metadata,
			InterceptedAt: item.InterceptedAt,
		}
		if item.HasText {
			text := item.Text
			streamItem.Text = &text
			streamItem.Form = textFormOf(stream.Form(item.TextForm))
		}
		return streamItem
	}
	if item.Type == domain.CheckpointTypeWebSocket {
		metadata := item.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		return checkpointWebSocketItem{
			ID:            item.ID,
			Type:          item.Type,
			Payload:       item.Payload,
			Opcode:        item.Opcode,
			Direction:     item.Direction,
			ConnectionID:  item.ConnectionID,
			RequestID:     item.RequestID,
			FrameCount:    item.FrameCount,
			Compressed:    item.Compressed,
			Metadata:      metadata,
			InterceptedAt: item.InterceptedAt,
		}
	}
	return checkpointHTTPItem{
		ID:            item.ID,
		Type:          item.Type,
		Raw:           item.Raw,
		InterceptedAt: item.InterceptedAt,
	}
}

func checkpointResolvedEventFromDomain(item domain.CheckpointItem, reason checkpointResolution) checkpointResolvedEvent {
	event := checkpointResolvedEvent{ID: item.ID, Type: item.Type, Reason: reason}
	switch item.Type {
	case domain.CheckpointTypeWebSocket:
		event.RequestID = &item.RequestID
	case domain.CheckpointTypeStream, domain.CheckpointTypeTrailer:
		event.RequestID = &item.PairID
	}
	return event
}

func decodeCheckpointForward(r *http.Request, itemType string) (marasi.CheckpointForward, error) {
	if r.Body == nil {
		return marasi.CheckpointForward{}, errInvalidCheckpointRequest
	}
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return marasi.CheckpointForward{}, errInvalidCheckpointRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return marasi.CheckpointForward{}, errInvalidCheckpointRequest
	}
	var fwd marasi.CheckpointForward
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return marasi.CheckpointForward{}, errInvalidCheckpointRequest
		}
		switch itemType {
		case domain.CheckpointTypeRequest, domain.CheckpointTypeResponse:
			switch name {
			case "raw":
				value, err := decodeCheckpointBytes(raw)
				if err != nil {
					return marasi.CheckpointForward{}, err
				}
				fwd.Raw = &value
			case "intercept_response":
				if itemType != domain.CheckpointTypeRequest {
					return marasi.CheckpointForward{}, errInvalidCheckpointRequest
				}
				var value bool
				if err := json.Unmarshal(raw, &value); err != nil {
					return marasi.CheckpointForward{}, errInvalidCheckpointRequest
				}
				fwd.InterceptResponse = value
			default:
				return marasi.CheckpointForward{}, errInvalidCheckpointRequest
			}
		case domain.CheckpointTypeTrailer:
			if name != "raw" {
				return marasi.CheckpointForward{}, errInvalidCheckpointRequest
			}
			value, err := decodeCheckpointBytes(raw)
			if err != nil {
				return marasi.CheckpointForward{}, err
			}
			fwd.Raw = &value
		case domain.CheckpointTypeStream:
			switch name {
			case "payload":
				value, err := decodeCheckpointBytes(raw)
				if err != nil {
					return marasi.CheckpointForward{}, err
				}
				fwd.Payload = &value
			case "text":
				var value string
				if err := json.Unmarshal(raw, &value); err != nil {
					return marasi.CheckpointForward{}, errInvalidCheckpointRequest
				}
				fwd.Text = &value
			case "form":
				var value string
				if err := json.Unmarshal(raw, &value); err != nil {
					return marasi.CheckpointForward{}, errInvalidCheckpointRequest
				}
				form, err := stream.ParseForm(value)
				if err != nil || form == "" {
					return marasi.CheckpointForward{}, errInvalidCheckpointRequest
				}
				fwd.Form = form
			default:
				return marasi.CheckpointForward{}, errInvalidCheckpointRequest
			}
		case domain.CheckpointTypeWebSocket:
			switch name {
			case "payload":
				value, err := decodeCheckpointBytes(raw)
				if err != nil {
					return marasi.CheckpointForward{}, err
				}
				fwd.Payload = &value
			case "opcode":
				var value int
				if err := json.Unmarshal(raw, &value); err != nil || value < 0 || value > 15 {
					return marasi.CheckpointForward{}, errInvalidCheckpointRequest
				}
				fwd.Opcode = &value
			default:
				return marasi.CheckpointForward{}, errInvalidCheckpointRequest
			}
		default:
			return marasi.CheckpointForward{}, errInvalidCheckpointRequest
		}
	}
	if fwd.Payload != nil && fwd.Text != nil || fwd.Form != "" && fwd.Text == nil {
		return marasi.CheckpointForward{}, errInvalidCheckpointRequest
	}
	return fwd, nil
}

func decodeCheckpointBytes(raw json.RawMessage) ([]byte, error) {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, errInvalidCheckpointRequest
	}
	value, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errInvalidCheckpointRequest
	}
	return value, nil
}

func decodeCheckpointDrop(r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	err := decoder.Decode(&fields)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil || fields == nil {
		return errInvalidCheckpointRequest
	}
	if len(fields) != 0 {
		return errInvalidCheckpointRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errInvalidCheckpointRequest
	}
	return nil
}

func decodeCheckpointFlag(r *http.Request, field string) (bool, error) {
	if r.Body == nil {
		return false, errInvalidCheckpointRequest
	}
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return false, errInvalidCheckpointRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return false, errInvalidCheckpointRequest
	}
	if len(fields) != 1 {
		return false, errInvalidCheckpointRequest
	}
	raw, ok := fields[field]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false, errInvalidCheckpointRequest
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, errInvalidCheckpointRequest
	}
	return value, nil
}

func writeCheckpointForwardError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, marasi.ErrCheckpointNotFound):
		writeCheckpointError(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, stream.ErrNoSchema):
		writeRefusal(w, r, http.StatusBadRequest, "no_protobuf_schema", err.Error())
	case errors.Is(err, marasi.ErrInterceptResponseNotAllowed),
		errors.Is(err, marasi.ErrRebuildRequest),
		errors.Is(err, marasi.ErrRebuildResponse),
		errors.Is(err, marasi.ErrStreamLengthDeclared),
		errors.Is(err, marasi.ErrStreamReadOnly),
		errors.Is(err, marasi.ErrStreamText),
		errors.Is(err, marasi.ErrTrailerEdit):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_checkpoint_request", err.Error())
	default:
		writeCheckpointError(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}

func writeCheckpointError(w http.ResponseWriter, r *http.Request, status int, code string) {
	writeJSON(w, r, status, struct {
		Error string `json:"error"`
	}{Error: code})
}
