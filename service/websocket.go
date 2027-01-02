package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// webSocketMessageEventPayloadLimit is the largest websocket_payload_prefix a
// GET /events subscriber can ask for, matching streamMessageEventPayloadLimit.
const webSocketMessageEventPayloadLimit = 64 << 10

type webSocketConnectionResponse struct {
	ID          uuid.UUID  `json:"id"`
	RequestID   uuid.UUID  `json:"request_id"`
	State       string     `json:"state"`
	Transport   string     `json:"transport"`
	Host        string     `json:"host"`
	Path        string     `json:"path"`
	StartedAt   time.Time  `json:"started_at"`
	ClosedAt    *time.Time `json:"closed_at"`
	CloseCode   int        `json:"close_code"`
	CloseReason string     `json:"close_reason"`
	// Deflate is null when the connection does not use permessage-deflate.
	Deflate           *webSocketDeflateResponse `json:"deflate"`
	RemovedExtensions []string                  `json:"removed_extensions"`
	MessageCount      int64                     `json:"message_count"`
}

// webSocketDeflateResponse is the negotiated permessage-deflate configuration (RFC 7692).
type webSocketDeflateResponse struct {
	ServerNoContextTakeover bool `json:"server_no_context_takeover"`
	ClientNoContextTakeover bool `json:"client_no_context_takeover"`
	ServerMaxWindowBits     int  `json:"server_max_window_bits"`
	ClientMaxWindowBits     int  `json:"client_max_window_bits"`
}

type webSocketConnectionList struct {
	Items      []webSocketConnectionResponse `json:"items"`
	NextCursor *uuid.UUID                    `json:"next_cursor"`
}

type webSocketMessageResponse struct {
	ID               uuid.UUID      `json:"id"`
	ConnectionID     uuid.UUID      `json:"connection_id"`
	RequestID        uuid.UUID      `json:"request_id"`
	Direction        string         `json:"direction"`
	Opcode           int            `json:"opcode"`
	FrameCount       int            `json:"frame_count"`
	Compressed       bool           `json:"compressed"`
	Payload          []byte         `json:"payload"`
	PayloadSize      *int64         `json:"payload_size,omitempty"`
	PayloadTruncated *bool          `json:"payload_truncated,omitempty"`
	IsBinary         bool           `json:"is_binary"`
	CreatedAt        time.Time      `json:"created_at"`
	Metadata         map[string]any `json:"metadata"`
}

// webSocketMessageEventData is the immutable websocket.message snapshot kept in
// the event stream and replay buffer so subscribers that opt into
// websocket_payload_prefix get a capped prefix without breaking older clients
// that expect full payloads.
type webSocketMessageEventData struct {
	ID               uuid.UUID       `json:"id"`
	ConnectionID     uuid.UUID       `json:"connection_id"`
	RequestID        uuid.UUID       `json:"request_id"`
	Direction        string          `json:"direction"`
	Opcode           int             `json:"opcode"`
	FrameCount       int             `json:"frame_count"`
	Compressed       bool            `json:"compressed"`
	Payload          []byte          `json:"payload"`
	PayloadSize      *int64          `json:"payload_size,omitempty"`
	PayloadTruncated *bool           `json:"payload_truncated,omitempty"`
	IsBinary         bool            `json:"is_binary"`
	CreatedAt        time.Time       `json:"created_at"`
	Metadata         json.RawMessage `json:"metadata"`
}

func (d *webSocketMessageEventData) marshal(prefix *int) []byte {
	view := *d
	if prefix != nil {
		size := int64(len(view.Payload))
		truncated := size > int64(*prefix)
		if truncated {
			view.Payload = view.Payload[:*prefix]
		}
		if view.Payload == nil {
			view.Payload = []byte{}
		}
		view.PayloadSize = &size
		view.PayloadTruncated = &truncated
	}
	data, err := marshalEventJSON(view)
	if err != nil {
		fmt.Fprintf(os.Stderr, "encoding websocket.message event: %v\n", err)
		return []byte("{}")
	}
	return data
}

// webSocketProgressResponse announces a message whose frames are still
// arriving. message_id is the ID the message has once complete.
type webSocketProgressResponse struct {
	MessageID    uuid.UUID `json:"message_id"`
	ConnectionID uuid.UUID `json:"connection_id"`
	RequestID    uuid.UUID `json:"request_id"`
	Direction    string    `json:"direction"`
	Opcode       int       `json:"opcode"`
	Bytes        int64     `json:"bytes"`
	Frames       int       `json:"frames"`
}

type webSocketMessageList struct {
	Items      []webSocketMessageResponse `json:"items"`
	NextCursor *uuid.UUID                 `json:"next_cursor"`
	Index      trafficIndex               `json:"index"`
}

// webSocketListInput is the query of GET /websocket.
type webSocketListInput struct {
	Limit  int        `json:"limit,omitempty" jsonschema:"connections per page, 1 to 500; default 200"`
	Cursor *uuid.UUID `json:"cursor,omitempty" jsonschema:"next_cursor of the page before; leave out or null for the first page"`
	optionalProjectToken
}

var _ = declareTool(routeTool[webSocketListInput, webSocketConnectionList](toolSpec{
	name:   "websocket_list",
	route:  "GET /websocket",
	effect: toolReads,
	description: `List captured WebSocket connections, newest first, with host, path, state, close code, compression and message_count, but no messages; read those with websocket_messages. ` +
		`Only a connection whose state is open can be injected into or closed. ` +
		`request_id is the traffic pair that opened it. To go from a pair to its connection, call traffic_websocket.`,
}))

// webSocketGetInput is the path of GET /websocket/{connection_id}.
type webSocketGetInput struct {
	ConnectionID uuid.UUID `json:"connection_id" jsonschema:"id of the connection, from websocket_list or traffic_websocket"`
	optionalProjectToken
}

var _ = declareTool(routeTool[webSocketGetInput, webSocketConnectionResponse](toolSpec{
	name:   "websocket_get",
	route:  "GET /websocket/{connection_id}",
	effect: toolReads,
	description: `Read one WebSocket connection: state (open, closed or error), host, path, close code and reason, negotiated compression, and message_count. ` +
		`It takes the connection's id, not the pair's; for a pair, call traffic_websocket.`,
}))

// trafficWebSocketInput is the path of GET /traffic/{request_id}/websocket.
type trafficWebSocketInput struct {
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the traffic pair that upgraded to a WebSocket, from traffic_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficWebSocketInput, webSocketConnectionResponse](toolSpec{
	name:   "traffic_websocket",
	route:  "GET /traffic/{request_id}/websocket",
	effect: toolReads,
	description: `Find the WebSocket connection a traffic pair opened. The result's id is the connection_id that websocket_messages, websocket_inject and websocket_close take. ` +
		`A pair that opened no connection, such as a failed upgrade, is refused with not_found.`,
}))

// webSocketMessagesInput is the path and query of
// GET /websocket/{connection_id}/message.
type webSocketMessagesInput struct {
	ConnectionID  uuid.UUID  `json:"connection_id" jsonschema:"id of the connection, from websocket_list or traffic_websocket"`
	Query         string     `json:"q,omitempty" jsonschema:"AIP-160 query over the connection's messages; leave out for all of them"`
	Limit         int        `json:"limit,omitempty" jsonschema:"messages per page, 1 to 500; default 200"`
	Cursor        *uuid.UUID `json:"cursor,omitempty" jsonschema:"next_cursor of the page before, for older messages; leave out or null for the newest page"`
	PayloadPrefix *int       `json:"payload_prefix,omitempty" jsonschema:"at most this many leading payload bytes per message, 0 or more; leave out for full payloads. When set, each message also includes payload_size and payload_truncated"`
	optionalProjectToken
}

var _ = declareTool(routeTool[webSocketMessagesInput, webSocketMessageList](toolSpec{
	name:   "websocket_messages",
	route:  "GET /websocket/{connection_id}/message",
	effect: toolReads,
	description: `Search and list the messages of one WebSocket connection, sent by the client and by the server, newest first. ` +
		"Narrow it with q, for example:\n" +
		`direction = "client" AND opcode = "text"` + "\n" +
		`payload:"token" AND length > 100` + "\n" +
		`regex(payload, "id=\\d+")` + "\n" +
		`Fields: payload, metadata, direction (client or server), opcode (a number, or text, binary, close, ping, pong), frame_count, length, compressed, is_binary, created_at. Text search needs at least 3 characters. ` +
		`payload is base64 even for text messages, and is decompressed. Pass payload_prefix to cap each payload to a leading byte prefix (returning payload_size and payload_truncated) and read one full message with websocket_message. ` +
		`metadata.too_large marks a message that was not kept whole, and metadata.dropped one that was not sent. While index.complete is false, text conditions can miss messages.`,
}))

// webSocketMessageGetInput is the path of
// GET /websocket/{connection_id}/message/{id}.
type webSocketMessageGetInput struct {
	ConnectionID uuid.UUID `json:"connection_id" jsonschema:"id of the connection, from websocket_list or traffic_websocket"`
	ID           uuid.UUID `json:"id" jsonschema:"id of the message, from websocket_messages"`
	optionalProjectToken
}

var _ = declareTool(routeTool[webSocketMessageGetInput, webSocketMessageResponse](toolSpec{
	name:   "websocket_message",
	route:  "GET /websocket/{connection_id}/message/{id}",
	effect: toolReads,
	description: `Read one stored WebSocket message in full, with its complete base64 payload and metadata. ` +
		`An id that belongs to another connection is refused with not_found.`,
}))

// webSocketInjectInput is the path and body of
// POST /websocket/{connection_id}/inject.
type webSocketInjectInput struct {
	ConnectionID uuid.UUID `json:"connection_id" jsonschema:"id of an open connection, from websocket_list or traffic_websocket"`
	Direction    string    `json:"direction" enum:"client,server" jsonschema:"who the message appears to come from: client sends it to the server, server sends it to the client"`
	Opcode       int       `json:"opcode" jsonschema:"message type, 0 to 15: 1 text, 2 binary, 8 close, 9 ping, 10 pong"`
	Payload      string    `json:"payload,omitempty" jsonschema:"base64 of the message, for text too; leave out for an empty message"`
	Compress     string    `json:"compress,omitempty" enum:"auto,never" jsonschema:"auto (default) compresses text and binary messages when the connection negotiated it, never sends them uncompressed"`
	requiredProjectToken
}

var _ = declareTool(routeTool[webSocketInjectInput, webSocketMessageResponse](toolSpec{
	name:  "websocket_inject",
	route: "POST /websocket/{connection_id}/inject",
	// Opcode 8 ends the connection.
	effect: toolDestroys,
	description: `Inject a message into an open WebSocket connection, as the client or as the server, and return it as stored. ` +
		`A connection that is not open is refused with websocket_not_open. Opcode 8 ends the connection; websocket_close does that properly. ` +
		`The answer to an injected message is a separate message: read it with websocket_messages. ` +
		`Rigs and Checkpoint see the message like any other. While Checkpoint holds it, this call waits, so a script that also resolves it must not wait for this call first. metadata.dropped is true if it was dropped and not sent.`,
}))

// webSocketCloseInput is the path and body of
// POST /websocket/{connection_id}/close.
type webSocketCloseInput struct {
	ConnectionID uuid.UUID `json:"connection_id" jsonschema:"id of an open connection, from websocket_list or traffic_websocket"`
	Code         int       `json:"code,omitempty" jsonschema:"close status code: 1000 to 1003, 1007 to 1014, or 3000 to 4999; default 1000, a normal closure"`
	Reason       string    `json:"reason,omitempty" jsonschema:"close reason, at most 123 bytes"`
	requiredProjectToken
}

var _ = declareTool(routeTool[webSocketCloseInput, webSocketConnectionResponse](toolSpec{
	name:   "websocket_close",
	route:  "POST /websocket/{connection_id}/close",
	effect: toolDestroys,
	description: `Close an open WebSocket connection on both the client's and the server's side, and return it closed. ` +
		`Its stored messages stay. A connection that is not open is refused with websocket_not_open.`,
}))

func addWebSocketRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) {
	mux.HandleFunc("POST /websocket/{connection_id}/close", func(w http.ResponseWriter, r *http.Request) {
		id, valid := parsePathID(w, r, "connection_id")
		if !valid {
			return
		}
		code, reason, err := decodeWebSocketClose(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_websocket_request"})
			return
		}
		var live *marasiws.Connection
		var ok bool
		if proxy.WebSocketRegistry != nil {
			live, ok = proxy.WebSocketRegistry.Get(id)
		}
		if !ok {
			if proxy.WebSocketRepo == nil {
				writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
				return
			}
			if _, err := proxy.WebSocketRepo.GetConnection(id); err != nil {
				writeRepositoryError(w, r, err)
				return
			}
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "websocket_not_open"})
			return
		}
		if err := live.StartClose(code, reason); errors.Is(err, marasiws.ErrConnectionClosed) {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "websocket_not_open"})
			return
		} else if err != nil {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		// Frame writes can fail even though the relay still produces a closed record.
		select {
		case record := <-live.ClosedRecord():
			writeJSON(w, r, http.StatusOK, webSocketConnectionFromDomain(record))
		case <-time.After(marasiws.CloseHandshakeTimeout + 100*time.Millisecond):
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
		}
	})

	// Inject can run extension callbacks that send through the proxy. Release first.
	raw.HandleFunc("POST /websocket/{connection_id}/inject", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "connection_id")
		if !ok {
			return
		}
		inject, err := decodeWebSocketInject(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_websocket_request"})
			return
		}
		if proxy.WebSocketRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		connection, err := proxy.WebSocketRepo.GetConnection(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if proxy.WebSocketRegistry == nil {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "websocket_not_open"})
			return
		}
		if _, live := proxy.WebSocketRegistry.Get(id); !live {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "websocket_not_open"})
			return
		}
		release()
		message, err := proxy.InjectWebSocketMessage(connection.RequestID, inject.direction, inject.opcode, inject.payload, inject.options)
		if errors.Is(err, marasi.ErrWebSocketConnectionNotFound) || errors.Is(err, marasiws.ErrConnectionClosed) {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "websocket_not_open"})
			return
		}
		if err != nil {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		writeJSON(w, r, http.StatusOK, webSocketMessageFromDomain(message, connection.RequestID))
	})

	mux.HandleFunc("GET /websocket", func(w http.ResponseWriter, r *http.Request) {
		limit, cursor, err := parseNewestFirstPage(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		if proxy.WebSocketRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		connections, nextCursor, err := proxy.WebSocketRepo.ListConnections(cursor, limit)
		if err != nil {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		items := make([]webSocketConnectionResponse, len(connections))
		for i, connection := range connections {
			items[i] = webSocketConnectionFromDomain(*connection)
		}
		writeJSON(w, r, http.StatusOK, webSocketConnectionList{Items: items, NextCursor: nextCursor})
	})

	mux.HandleFunc("GET /websocket/{connection_id}/message", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "connection_id")
		if !ok {
			return
		}
		limit, cursor, err := parseNewestFirstPage(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		payloadPrefix, err := parseQueryNonNegInt(r, "payload_prefix", math.MaxInt32)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		direction := r.URL.Query().Get("direction")
		if direction != "" && direction != "client" && direction != "server" {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		if proxy.WebSocketRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		connection, err := proxy.WebSocketRepo.GetConnection(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		page, err := proxy.WebSocketRepo.QueryMessagesContext(r.Context(), id, domain.WebSocketMessageQuery{
			Text:          r.URL.Query().Get("q"),
			Direction:     direction,
			Cursor:        cursor,
			Limit:         limit,
			PayloadPrefix: payloadPrefix,
		})
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		items := make([]webSocketMessageResponse, len(page.Items))
		for i, message := range page.Items {
			items[i] = webSocketMessageFromDomain(*message, connection.RequestID)
		}
		writeJSON(w, r, http.StatusOK, webSocketMessageList{
			Items:      items,
			NextCursor: page.NextCursor,
			Index:      trafficIndex{Complete: page.Complete[domain.JobMessageIndex]},
		})
	})

	mux.HandleFunc("GET /websocket/{connection_id}/message/{id}", func(w http.ResponseWriter, r *http.Request) {
		connectionID, ok := parsePathID(w, r, "connection_id")
		if !ok {
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if proxy.WebSocketRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		message, err := proxy.WebSocketRepo.GetMessage(id)
		switch {
		case errors.Is(err, domain.ErrWebSocketMessageNotFound), err == nil && message.ConnectionID != connectionID:
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		case err != nil:
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		writeJSON(w, r, http.StatusOK, webSocketMessageFromDomain(*message, message.RequestID))
	})

	mux.HandleFunc("GET /websocket/{connection_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "connection_id")
		if !ok {
			return
		}
		if proxy.WebSocketRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		connection, err := proxy.WebSocketRepo.GetConnection(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, webSocketConnectionFromDomain(*connection))
	})

	mux.HandleFunc("GET /traffic/{request_id}/websocket", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "request_id")
		if !ok {
			return
		}
		if proxy.WebSocketRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		connection, err := proxy.WebSocketRepo.GetConnectionByRequestID(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, webSocketConnectionFromDomain(*connection))
	})
}

func decodeWebSocketClose(r *http.Request) (int, string, error) {
	invalid := errors.New("invalid websocket request")
	code := marasiws.CloseNormalClosure
	var reason string
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil {
		if errors.Is(err, io.EOF) {
			return code, reason, nil
		}
		return 0, "", invalid
	}
	if fields == nil {
		return 0, "", invalid
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return 0, "", invalid
	}
	for name, raw := range fields {
		if !utf8.Valid(raw) || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return 0, "", invalid
		}
		switch name {
		case "code":
			if err := json.Unmarshal(raw, &code); err != nil {
				return 0, "", invalid
			}
		case "reason":
			if err := json.Unmarshal(raw, &reason); err != nil {
				return 0, "", invalid
			}
		default:
			return 0, "", invalid
		}
	}
	if code == 0 {
		code = marasiws.CloseNormalClosure
	}
	if _, err := marasiws.EncodeClosePayload(code, reason); err != nil {
		return 0, "", invalid
	}
	return code, reason, nil
}

// injectRequest is a decoded inject request.
type injectRequest struct {
	direction string
	opcode    int
	payload   []byte
	options   marasiws.InjectOptions
}

// decodeWebSocketInject decodes an inject request: direction, opcode, an
// optional base64 payload, and an optional compress of "auto" (the default:
// compress by the leg's rules) or "never".
func decodeWebSocketInject(r *http.Request) (injectRequest, error) {
	invalid := errors.New("invalid websocket request")
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || len(fields) < 2 || len(fields) > 4 {
		return injectRequest{}, invalid
	}
	var request injectRequest
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return injectRequest{}, invalid
		}
		switch name {
		case "direction":
			if err := json.Unmarshal(raw, &request.direction); err != nil || request.direction != "client" && request.direction != "server" {
				return injectRequest{}, invalid
			}
		case "opcode":
			if err := json.Unmarshal(raw, &request.opcode); err != nil || request.opcode < 0 || request.opcode > 15 {
				return injectRequest{}, invalid
			}
		case "payload":
			var encoded string
			if err := json.Unmarshal(raw, &encoded); err != nil {
				return injectRequest{}, invalid
			}
			var err error
			request.payload, err = base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return injectRequest{}, invalid
			}
		case "compress":
			var compress string
			if err := json.Unmarshal(raw, &compress); err != nil || compress != "auto" && compress != "never" {
				return injectRequest{}, invalid
			}
			request.options.NeverCompress = compress == "never"
		default:
			return injectRequest{}, invalid
		}
	}
	if _, ok := fields["direction"]; !ok {
		return injectRequest{}, invalid
	}
	if _, ok := fields["opcode"]; !ok {
		return injectRequest{}, invalid
	}
	return request, nil
}

// parseQueryNonNegInt reads an optional non-negative integer query parameter
// named key in [0, maxVal]. Unrelated query parameters are ignored even when
// malformed, matching parseNewestFirstPage.
func parseQueryNonNegInt(r *http.Request, key string, maxVal int) (*int, error) {
	var fields []string
	for _, field := range strings.Split(r.URL.RawQuery, "&") {
		name, _, _ := strings.Cut(field, "=")
		decoded, err := url.QueryUnescape(name)
		if err == nil && decoded == key {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		return nil, nil
	}
	query, err := url.ParseQuery(strings.Join(fields, "&"))
	if err != nil {
		return nil, err
	}
	values, present := query[key]
	if !present || len(values) == 0 {
		return nil, nil
	}
	parsed, err := strconv.Atoi(values[0])
	if err != nil || parsed < 0 || parsed > maxVal {
		return nil, errors.New("invalid " + key)
	}
	return &parsed, nil
}

func webSocketMessageFromDomain(message domain.WebSocketMessage, requestID uuid.UUID) webSocketMessageResponse {
	payload := message.Payload
	if payload == nil {
		payload = []byte{}
	}
	metadata := message.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	return webSocketMessageResponse{
		ID: message.ID, ConnectionID: message.ConnectionID, RequestID: requestID,
		Direction: message.Direction, Opcode: message.Opcode, FrameCount: message.FrameCount,
		Compressed:  message.Compressed,
		Payload:     payload,
		PayloadSize: message.PayloadSize, PayloadTruncated: message.PayloadTruncated,
		IsBinary: message.IsBinary, CreatedAt: message.CreatedAt, Metadata: metadata,
	}
}

func webSocketConnectionFromDomain(connection domain.WebSocketConnection) webSocketConnectionResponse {
	var deflate *webSocketDeflateResponse
	if connection.Deflate != nil {
		params := webSocketDeflateResponse(*connection.Deflate)
		deflate = &params
	}
	removed := connection.RemovedExtensions
	if removed == nil {
		removed = []string{}
	}
	return webSocketConnectionResponse{
		Deflate:           deflate,
		RemovedExtensions: removed,
		MessageCount:      connection.MessageCount,
		ID:                connection.ID,
		RequestID:         connection.RequestID,
		State:             connection.State,
		Transport:         connection.Transport,
		Host:              connection.Host,
		Path:              connection.Path,
		StartedAt:         connection.StartedAt,
		ClosedAt:          connection.ClosedAt,
		CloseCode:         connection.CloseCode,
		CloseReason:       connection.CloseReason,
	}
}

// HandleWebSocketOpen publishes a newly opened WebSocket connection.
func (s *Server) HandleWebSocketOpen(connection domain.WebSocketConnection) error {
	s.events.publish("websocket.opened", webSocketConnectionFromDomain(connection))
	return nil
}

// HandleWebSocketClose publishes a closed WebSocket connection.
func (s *Server) HandleWebSocketClose(connection domain.WebSocketConnection) error {
	s.events.publish("websocket.closed", webSocketConnectionFromDomain(connection))
	return nil
}

// webSocketHandshakeEndedEvent announces an upgrade that will not open.
type webSocketHandshakeEndedEvent struct {
	RequestID uuid.UUID `json:"request_id"`
	State     string    `json:"state"` // failed or dropped
}

// HandleWebSocketHandshakeEnded publishes websocket.handshake_ended after a
// failed or dropped upgrade's websocket.state is stored.
func (s *Server) HandleWebSocketHandshakeEnded(requestID uuid.UUID, state string) {
	s.events.publish("websocket.handshake_ended", webSocketHandshakeEndedEvent{RequestID: requestID, State: state})
}

// HandleWebSocketProgress publishes a message whose frames are still arriving.
func (s *Server) HandleWebSocketProgress(progress domain.WebSocketMessageProgress) error {
	s.events.publish("websocket.progress", webSocketProgressResponse{
		MessageID:    progress.MessageID,
		ConnectionID: progress.ConnectionID,
		RequestID:    progress.RequestID,
		Direction:    progress.Direction,
		Opcode:       progress.Opcode,
		Bytes:        progress.Bytes,
		Frames:       progress.Frames,
	})
	return nil
}

// HandleWebSocketMessage publishes a websocket.message event after it has been
// resolved for storage. Subscribers that connect to GET /events with
// websocket_payload_prefix=N (0..65536) receive at most N leading payload bytes
// with payload_size and payload_truncated (fetching the full message via
// GET /websocket/{connection_id}/message/{id}); subscribers that omit it, such
// as older marasi-app builds, continue to receive the full payload unchanged.
func (s *Server) HandleWebSocketMessage(message domain.WebSocketMessage) error {
	s.events.publishWebSocketMessage(webSocketMessageFromDomain(message, message.RequestID))
	return nil
}
