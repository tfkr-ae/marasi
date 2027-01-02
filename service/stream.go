package service

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// Stream messages of a streamed pair (GLOSSARY: Streamed pair, Stream
// message): read a pair's messages a page at a time, in the order they
// arrived, or one by its ID. A message's payload is its decompressed
// payload without its envelope, or the compressed bytes when Marasi does
// not decode its encoding (metadata.encoding) or could not
// (metadata.inflate_error). One message read by its ID also carries
// its text form, when it has one (stream.TextSubject).

// streamMessageResponse is one stream message. flags is null for a framing
// without a flags byte.
type streamMessageResponse struct {
	ID         uuid.UUID      `json:"id"`
	PairID     uuid.UUID      `json:"pair_id"`
	Direction  string         `json:"direction"`
	Framing    string         `json:"framing"`
	Flags      *uint8         `json:"flags"`
	Payload    []byte         `json:"payload"`
	Compressed bool           `json:"compressed"`
	CreatedAt  time.Time      `json:"created_at"`
	Metadata   map[string]any `json:"metadata"`
}

// streamMessageWithText is one stream message with its text form, null
// when it has none.
type streamMessageWithText struct {
	streamMessageResponse
	Text *string `json:"text"`
	// Form is the form a protobuf message's text is in, named or
	// protoscope; null for a JSON codec's text or no text.
	Form *string `json:"form"`
}

type streamMessageList struct {
	Items      []streamMessageResponse `json:"items"`
	NextCursor *uuid.UUID              `json:"next_cursor"`
	Index      trafficIndex            `json:"index"`
}

func streamMessageFromDomain(message domain.StreamMessage) streamMessageResponse {
	payload := message.Payload
	if payload == nil {
		payload = []byte{}
	}
	metadata := message.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	return streamMessageResponse{
		ID: message.ID, PairID: message.PairID, Direction: message.Direction, Framing: message.Framing,
		Flags: message.Flags, Payload: payload, Compressed: message.Compressed, CreatedAt: message.CreatedAt, Metadata: metadata,
	}
}

// streamMessagesInput is the path and query of GET /stream/{pair_id}/message.
type streamMessagesInput struct {
	PairID uuid.UUID  `json:"pair_id" jsonschema:"id of the streamed pair, from traffic_list"`
	Query  string     `json:"q,omitempty" jsonschema:"AIP-160 query over the pair's messages; leave out for all of them"`
	Limit  int        `json:"limit,omitempty" jsonschema:"messages per page, 1 to 500; default 200"`
	Cursor *uuid.UUID `json:"cursor,omitempty" jsonschema:"next_cursor of the page before; leave out or null for the first page"`
	optionalProjectToken
}

var _ = declareTool(routeTool[streamMessagesInput, streamMessageList](toolSpec{
	name:   "stream_messages",
	route:  "GET /stream/{pair_id}/message",
	effect: toolReads,
	description: `Search and list the stream messages of one streamed pair, a gRPC, gRPC-Web, Connect, server-sent events (SSE) or NDJSON call: both directions together, oldest first. ` +
		`A streamed pair is one whose streamed is not null in traffic_list; its raw bodies are empty, so its content is only here. ` +
		"Narrow it with q, for example:\n" +
		`direction = "response" AND payload:"token"` + "\n" +
		`flags:* AND length > 1000` + "\n" +
		`regex(payload, "id=\\d+")` + "\n" +
		`Fields: payload, metadata, direction (request or response), framing (grpc, grpc-web, connect, sse, ndjson), flags, length, compressed, created_at. Text search needs at least 3 characters. ` +
		`payload is base64 of the message, decompressed and without its envelope. To read protobuf as text, call stream_get for the message. ` +
		`metadata.too_large marks a message that was not kept. While index.complete is false, text conditions can miss messages.`,
}))

// streamGetInput is the path and query of GET /stream/{pair_id}/message/{id}.
type streamGetInput struct {
	PairID uuid.UUID `json:"pair_id" jsonschema:"id of the streamed pair, from traffic_list"`
	ID     uuid.UUID `json:"id" jsonschema:"id of the message, from stream_messages"`
	Form   string    `json:"form,omitempty" enum:"named,protoscope" jsonschema:"form of a protobuf message's text: named has field names and needs a matching protobuf schema, protoscope has field numbers; default named when a schema matches, protoscope otherwise"`
	optionalProjectToken
}

var _ = declareTool(routeTool[streamGetInput, streamMessageWithText](toolSpec{
	name:   "stream_get",
	route:  "GET /stream/{pair_id}/message/{id}",
	effect: toolReads,
	description: `Read one stream message, such as a gRPC message, with its protobuf payload decoded to text. ` +
		`text is the named form (name: "hi") when a protobuf schema defines the call's method, protoscope (1:LEN {"hi"}) otherwise, and plain JSON for a JSON codec; form says which, and is null for JSON. ` +
		`text is null for server-sent events, NDJSON and messages Marasi could not decompress: decode payload, which is base64, instead. ` +
		`Asking for named with no matching schema is refused with no_protobuf_schema; add one with proto_add or proto_fetch.`,
}))

// streamInjectInput is the path and body of POST /stream/{pair_id}/inject.
type streamInjectInput struct {
	PairID    uuid.UUID `json:"pair_id" jsonschema:"id of a streamed pair that is still running, from traffic_list"`
	Direction string    `json:"direction" enum:"request,response" jsonschema:"request sends toward the origin, response toward the client"`
	Payload   *string   `json:"payload,omitempty" jsonschema:"base64 of the message without its envelope; an empty string sends an empty message. Give either payload or text"`
	Text      *string   `json:"text,omitempty" jsonschema:"the message as text, which Marasi encodes: protobuf text, or JSON for a JSON codec. Give either payload or text"`
	Form      *string   `json:"form,omitempty" enum:"named,protoscope" jsonschema:"form text is written in, only with text; default named when a protobuf schema matches the method, protoscope otherwise"`
	Compress  *string   `json:"compress,omitempty" enum:"auto,never" jsonschema:"auto (default) compresses the message as its direction does, never sends it uncompressed"`
	requiredProjectToken
}

var _ = declareTool(routeTool[streamInjectInput, streamMessageResponse](toolSpec{
	name:   "stream_inject",
	route:  "POST /stream/{pair_id}/inject",
	effect: toolDestroys, // what it sends can change the target
	description: `Inject a new message into a running gRPC, gRPC-Web, Connect, server-sent events or NDJSON stream, toward the origin or the client, and return it as stored. ` +
		`It works only while the call is open; an ended one is refused with stream_not_open. To replay a finished call, launch it from a launchpad instead. ` +
		`Set form to protoscope whenever text is protoscope: once a schema matches, text without a form is read as named and refused. ` +
		`End a server-sent event with a blank line, and an NDJSON message with a newline. ` +
		`Rigs and Checkpoint see the message like any other. While Checkpoint holds it, this call waits, so a script that also resolves it must not wait for this call first. metadata.dropped is true if it was dropped and not sent.`,
}))

// streamCancelInput is the path of POST /stream/{pair_id}/cancel.
type streamCancelInput struct {
	PairID uuid.UUID `json:"pair_id" jsonschema:"id of a streamed pair that is still running, from traffic_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[streamCancelInput, streamCancelResponse](toolSpec{
	name:   "stream_cancel",
	route:  "POST /stream/{pair_id}/cancel",
	effect: toolDestroys,
	description: `Cancel a running gRPC, server-sent events or other streamed call, on both the client's and the origin's side. ` +
		`Messages Checkpoint holds for it are abandoned; stored messages stay. A call that is not running is refused with stream_not_open.`,
}))

func addStreamRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) {
	// Inject runs the hooks and may be held in Checkpoint, which a project
	// switch waits for, so the project's admission is released first, as
	// for a WebSocket injection.
	raw.HandleFunc("POST /stream/{pair_id}/inject", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		pairID, ok := parsePathID(w, r, "pair_id")
		if !ok {
			return
		}
		inject, err := decodeStreamInject(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_stream_request"})
			return
		}
		release()
		var message domain.StreamMessage
		if inject.text != nil {
			message, err = proxy.InjectStreamText(r.Context(), pairID, inject.direction, *inject.text, inject.form, inject.options)
		} else {
			message, err = proxy.InjectStreamMessage(r.Context(), pairID, inject.direction, inject.payload, inject.options)
		}
		if err != nil {
			if errors.Is(err, marasi.ErrStreamedPairNotFound) {
				// The answer looks the pair up in the open project,
				// which a switch may be replacing.
				release, admitted := admitProjectWork(projects, runID, w, r)
				if !admitted {
					return
				}
				defer release()
			}
			writeStreamControlError(w, r, proxy, pairID, err)
			return
		}
		writeJSON(w, r, http.StatusOK, streamMessageFromDomain(message))
	})

	mux.HandleFunc("POST /stream/{pair_id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		pairID, ok := parsePathID(w, r, "pair_id")
		if !ok {
			return
		}
		if err := proxy.CancelStreamedPair(pairID); err != nil {
			writeStreamControlError(w, r, proxy, pairID, err)
			return
		}
		writeJSON(w, r, http.StatusOK, streamCancelResponse{PairID: pairID, Cancelled: true})
	})

	// The pair's messages, oldest first: cursor is the last ID of the
	// page before.
	mux.HandleFunc("GET /stream/{pair_id}/message", func(w http.ResponseWriter, r *http.Request) {
		pairID, ok := parsePathID(w, r, "pair_id")
		if !ok {
			return
		}
		limit, cursor, err := parseNewestFirstPage(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		direction := r.URL.Query().Get("direction")
		if direction != "" && direction != domain.StreamDirectionRequest && direction != domain.StreamDirectionResponse {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		if proxy.StreamRepo == nil || proxy.TrafficRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if _, err := proxy.TrafficRepo.GetMetadata(pairID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		page, err := proxy.StreamRepo.QueryStreamMessagesContext(r.Context(), pairID, domain.StreamMessageQuery{
			Text:      r.URL.Query().Get("q"),
			Direction: direction,
			Cursor:    cursor,
			Limit:     limit,
		})
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		items := make([]streamMessageResponse, len(page.Items))
		for i, message := range page.Items {
			items[i] = streamMessageFromDomain(*message)
		}
		writeJSON(w, r, http.StatusOK, streamMessageList{
			Items:      items,
			NextCursor: page.NextCursor,
			Index:      trafficIndex{Complete: page.Complete[domain.JobMessageIndex]},
		})
	})

	mux.HandleFunc("GET /stream/{pair_id}/message/{id}", func(w http.ResponseWriter, r *http.Request) {
		pairID, ok := parsePathID(w, r, "pair_id")
		if !ok {
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		want, err := parseTextForm(r)
		if err != nil {
			writeTextFormError(w, r, "invalid_stream_request", err)
			return
		}
		if proxy.StreamRepo == nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		message, err := proxy.StreamRepo.GetStreamMessage(id)
		switch {
		case errors.Is(err, domain.ErrStreamMessageNotFound), err == nil && message.PairID != pairID:
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		case err != nil:
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		item := streamMessageWithText{streamMessageResponse: streamMessageFromDomain(*message)}
		if proxy.TrafficRepo != nil && stream.PayloadDecoded(message.Compressed, message.Metadata) {
			row, err := proxy.TrafficRepo.GetRequestResponseRow(pairID)
			if err != nil {
				writeRepositoryError(w, r, err)
				return
			}
			text, form, ok, err := streamTextSubject(proxy, row, message).TextIn(message.Payload, want)
			if err != nil {
				writeTextFormError(w, r, "invalid_stream_request", err)
				return
			}
			if ok {
				item.Text, item.Form = &text, textFormOf(form)
			}
		}
		writeJSON(w, r, http.StatusOK, item)
	})
}

// streamCancelResponse answers POST /stream/{pair_id}/cancel.
type streamCancelResponse struct {
	PairID    uuid.UUID `json:"pair_id"`
	Cancelled bool      `json:"cancelled"`
}

// streamInjectRequest is a decoded inject request.
type streamInjectRequest struct {
	direction string
	payload   []byte
	// text is the payload in its text form, given instead of payload.
	text *string
	// form is the form text is in, "" for the default.
	form    stream.Form
	options marasi.StreamInjectOptions
}

// decodeStreamInject decodes an inject request: direction (request or
// response), a base64 payload or the payload in its text form as text,
// with an optional form of text ("named" or "protoscope"; left out, named
// when a schema matches and protoscope otherwise), and an optional
// compress of "auto" (the default: compress as the direction does) or
// "never".
func decodeStreamInject(r *http.Request) (streamInjectRequest, error) {
	invalid := errors.New("invalid stream request")
	var body struct {
		Direction *string `json:"direction"`
		Payload   *[]byte `json:"payload"`
		Text      *string `json:"text"`
		Form      *string `json:"form"`
		Compress  *string `json:"compress"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return streamInjectRequest{}, invalid
	}
	if body.Direction == nil || *body.Direction != domain.StreamDirectionRequest && *body.Direction != domain.StreamDirectionResponse || (body.Payload == nil) == (body.Text == nil) {
		return streamInjectRequest{}, invalid
	}
	request := streamInjectRequest{direction: *body.Direction, text: body.Text}
	if body.Form != nil {
		form, err := parseStatedForm(*body.Form)
		if err != nil || body.Text == nil {
			return streamInjectRequest{}, invalid
		}
		request.form = form
	}
	if body.Payload != nil {
		request.payload = *body.Payload
	}
	if body.Compress != nil {
		switch *body.Compress {
		case "auto":
		case "never":
			request.options.NeverCompress = true
		default:
			return streamInjectRequest{}, invalid
		}
	}
	return request, nil
}

// writeStreamControlError answers an inject or cancel that failed: not
// found for a pair that was never stored, conflict with the reason for one
// that is not being carried, or a direction that cannot take an injection.
// The caller holds the project's admission for ErrStreamedPairNotFound.
func writeStreamControlError(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, pairID uuid.UUID, err error) {
	switch {
	case errors.Is(err, marasi.ErrStreamedPairNotFound):
		if proxy.TrafficRepo != nil {
			if _, err := proxy.TrafficRepo.GetMetadata(pairID); err != nil {
				writeRepositoryError(w, r, err)
				return
			}
			writeRefusal(w, r, http.StatusConflict, "stream_not_open", "the pair is not a streamed pair being carried")
			return
		}
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
	case errors.Is(err, marasi.ErrStreamDirectionNotStreamed),
		errors.Is(err, marasi.ErrStreamDirectionEnded):
		writeRefusal(w, r, http.StatusConflict, "stream_not_open", err.Error())
	case errors.Is(err, marasi.ErrStreamLengthDeclared):
		writeRefusal(w, r, http.StatusConflict, "stream_inject_refused", err.Error())
	case errors.Is(err, stream.ErrNoSchema), errors.Is(err, marasi.ErrStreamText):
		writeTextFormError(w, r, "invalid_stream_request", err)
	case errors.Is(err, r.Context().Err()):
		// The caller left while the injection waited for its turn.
	default:
		writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
	}
}

// streamTextSubject is what decides the text form of message, stored in
// the pair row: the pair's request path, the message's direction and
// envelope flags, and the content type of the pair's head in that
// direction, read with the open project's protobuf schemas.
func streamTextSubject(proxy *marasi.Proxy, row *domain.RequestResponseRow, message *domain.StreamMessage) stream.TextSubject {
	var flags byte
	if message.Flags != nil {
		flags = *message.Flags
	}
	return stream.TextSubject{
		Path:         stream.RequestPath(row.Request.Path),
		Direction:    message.Direction,
		ContentType:  streamContentType(row, message.Direction),
		Flags:        flags,
		ProtoSchemas: proxy.ProtoSchemas(),
	}
}

// parseTextForm reads the form query parameter of a text form read, ""
// when it is absent.
func parseTextForm(r *http.Request) (stream.Form, error) {
	return stream.ParseForm(r.URL.Query().Get("form"))
}

// parseStatedForm reads a form field a request body gives: one given must
// name a form, so "" is refused with stream.ErrForm like any other value.
func parseStatedForm(value string) (stream.Form, error) {
	form, err := stream.ParseForm(value)
	if err == nil && form == "" {
		err = fmt.Errorf("%w: %q", stream.ErrForm, value)
	}
	return form, err
}

// textFormOf is form as a read carries it, null for a text with no form.
func textFormOf(form stream.Form) *string {
	if form == "" {
		return nil
	}
	value := string(form)
	return &value
}

// writeTextFormError refuses a text form read or edit: no_protobuf_schema
// for the named form of a message no schema matches, and code for anything
// else, such as a form that is neither named nor protoscope or text that
// does not encode.
func writeTextFormError(w http.ResponseWriter, r *http.Request, code string, err error) {
	if errors.Is(err, stream.ErrNoSchema) {
		writeRefusal(w, r, http.StatusBadRequest, "no_protobuf_schema", err.Error())
		return
	}
	writeRefusal(w, r, http.StatusBadRequest, code, err.Error())
}

// streamContentType is the content type of the pair's head in direction.
func streamContentType(row *domain.RequestResponseRow, direction string) string {
	return stream.HeadContentType(row.Request.Raw, row.Response.Raw, row.Response.ContentType, direction == domain.StreamDirectionResponse)
}

// Streamed pair events (spec: Control API, CLI and events). The stream.
// prefix names the event stream itself, so these use streamed_pair. and
// stream_message.

// streamMessageEventPayloadLimit is the largest payload a stream_message
// event carries. A larger one is left out, with payload_truncated, and is
// read from GET /stream/{pair_id}/message/{id}.
const streamMessageEventPayloadLimit = 64 << 10

type streamedPairStartedEvent struct {
	PairID   uuid.UUID         `json:"pair_id"`
	Framings map[string]string `json:"framings"`
	// Streamed is the pair's streamed state as traffic list items show
	// it, so a client patches the pair's row with it.
	Streamed *streamedState `json:"streamed"`
}

// streamedPairUpdatedEvent is streamed_pair.updated: a direction of a
// started pair became known, such as a gRPC call's response once its head
// was admitted. Framings and Streamed are as in streamed_pair.started,
// with every direction known so far.
type streamedPairUpdatedEvent = streamedPairStartedEvent

type streamMessageEvent struct {
	streamMessageResponse
	PayloadTruncated bool `json:"payload_truncated"`
}

type streamMessageProgressEvent struct {
	PairID    uuid.UUID `json:"pair_id"`
	Direction string    `json:"direction"`
	Framing   string    `json:"framing"`
	Bytes     int64     `json:"bytes"`
}

type streamTrailerResponse struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// streamedDirectionResponse has the shape of a direction in the response's
// metadata.streamed.
type streamedDirectionResponse struct {
	Framing   string                  `json:"framing"`
	Messages  int                     `json:"messages"`
	Ending    string                  `json:"ending"`
	ResetCode string                  `json:"reset_code,omitempty"`
	Trailers  []streamTrailerResponse `json:"trailers,omitempty"`
}

type streamedPairEndedEvent struct {
	PairID     uuid.UUID                            `json:"pair_id"`
	Directions map[string]streamedDirectionResponse `json:"directions"`
	// Streamed is the pair's final streamed state, as traffic list items
	// show it.
	Streamed *streamedState `json:"streamed"`
}

// HandleStreamedPairStarted publishes streamed_pair.started.
func (s *Server) HandleStreamedPairStarted(started domain.StreamedPairStarted) {
	framings := started.Framings
	if framings == nil {
		framings = map[string]string{}
	}
	s.events.publish("streamed_pair.started", streamedPairStartedEvent{PairID: started.PairID, Framings: framings, Streamed: streamedStateFromFramings(framings)})
}

// HandleStreamedPairUpdated publishes streamed_pair.updated.
func (s *Server) HandleStreamedPairUpdated(updated domain.StreamedPairUpdated) {
	framings := updated.Framings
	if framings == nil {
		framings = map[string]string{}
	}
	s.events.publish("streamed_pair.updated", streamedPairUpdatedEvent{PairID: updated.PairID, Framings: framings, Streamed: streamedStateFromFramings(framings)})
}

// HandleStreamMessage publishes stream_message, without a payload over
// streamMessageEventPayloadLimit.
func (s *Server) HandleStreamMessage(message domain.StreamMessage) {
	event := streamMessageEvent{streamMessageResponse: streamMessageFromDomain(message)}
	if len(message.Payload) > streamMessageEventPayloadLimit {
		event.Payload = nil
		event.PayloadTruncated = true
	}
	s.events.publish("stream_message", event)
}

// HandleStreamMessageProgress publishes stream_message.progress.
func (s *Server) HandleStreamMessageProgress(progress domain.StreamMessageProgress) {
	s.events.publish("stream_message.progress", streamMessageProgressEvent{
		PairID: progress.PairID, Direction: progress.Direction, Framing: progress.Framing, Bytes: progress.Bytes,
	})
}

// HandleStreamedPairEnded publishes streamed_pair.ended.
func (s *Server) HandleStreamedPairEnded(ended domain.StreamedPairEnded) {
	directions := make(map[string]streamedDirectionResponse, len(ended.Directions))
	var state domain.StreamedState
	for name, d := range ended.Directions {
		entry := &domain.StreamedDirectionState{Framing: d.Framing, Ending: d.Ending}
		switch name {
		case domain.StreamDirectionRequest:
			state.Request = entry
		case domain.StreamDirectionResponse:
			state.Response = entry
		}
		direction := streamedDirectionResponse{Framing: d.Framing, Messages: d.Messages, Ending: d.Ending, ResetCode: d.ResetCode}
		for _, trailer := range d.Trailers {
			direction.Trailers = append(direction.Trailers, streamTrailerResponse(trailer))
		}
		directions[name] = direction
	}
	s.events.publish("streamed_pair.ended", streamedPairEndedEvent{PairID: ended.PairID, Directions: directions, Streamed: streamedStateFromDomain(&state)})
}
