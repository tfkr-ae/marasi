package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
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
	Items []any `json:"items"`
	checkpointState
}

// checkpointState is the switches and the script's state in a Checkpoint list.
type checkpointState struct {
	Intercept          bool                          `json:"intercept"`
	WebsocketIntercept bool                          `json:"websocket_intercept"`
	StreamIntercept    bool                          `json:"stream_intercept"`
	Enabled            bool                          `json:"enabled"`
	ScriptStatus       domain.CheckpointScriptStatus `json:"script_status"`
	ScriptError        string                        `json:"script_error,omitempty"`
}

type checkpointScriptResponse struct {
	LuaContent   string                        `json:"lua_content"`
	Enabled      bool                          `json:"enabled"`
	ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
	ScriptError  string                        `json:"script_error,omitempty"`
	Digest       string                        `json:"digest"`
	IsDefault    bool                          `json:"is_default"`
	UpdatedAt    time.Time                     `json:"updated_at"`
}

type checkpointScriptUpdateRequest struct {
	LuaContent *string `json:"lua_content"`
}

type checkpointScriptApproveRequest struct {
	Digest string `json:"digest"`
}

type checkpointEnableRequest struct {
	Enabled *bool `json:"enabled"`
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

var _ = typeSchema[domain.CheckpointScriptStatus](enumSchema(
	domain.CheckpointScriptStatusReady, domain.CheckpointScriptStatusUntrusted, domain.CheckpointScriptStatusError,
))

// checkpointItemOutput is any of the held items, for a tool's output schema:
// one object whose type says which of the optional fields it has. A union of
// the item types would say more, but many clients render one as unknown.
type checkpointItemOutput struct {
	ID            uuid.UUID      `json:"id"`
	Type          string         `json:"type" jsonschema:"request, response, websocket, stream or trailer"`
	InterceptedAt time.Time      `json:"intercepted_at"`
	Raw           []byte         `json:"raw,omitempty" jsonschema:"request, response and trailer: the whole message or trailer block, base64"`
	Payload       []byte         `json:"payload,omitempty" jsonschema:"websocket and stream: the message, base64"`
	Direction     string         `json:"direction,omitempty" jsonschema:"websocket, stream and trailer: which way it travels"`
	Metadata      map[string]any `json:"metadata,omitempty" jsonschema:"websocket, stream and trailer"`
	Compressed    bool           `json:"compressed,omitempty" jsonschema:"websocket and stream: whether it was compressed on the wire; payload is decompressed"`
	Opcode        int            `json:"opcode,omitempty" jsonschema:"websocket: 1 is text, 2 is binary"`
	FrameCount    int            `json:"frame_count,omitempty" jsonschema:"websocket"`
	ConnectionID  uuid.UUID      `json:"connection_id,omitempty" jsonschema:"websocket"`
	RequestID     uuid.UUID      `json:"request_id,omitempty" jsonschema:"websocket: id of the upgrade request's pair"`
	PairID        uuid.UUID      `json:"pair_id,omitempty" jsonschema:"stream and trailer: id of the streamed pair"`
	Framing       string         `json:"framing,omitempty" jsonschema:"stream and trailer: such as grpc or sse"`
	Text          *string        `json:"text,omitempty" jsonschema:"stream: the message as editable text; null when it has no text form"`
	Form          *string        `json:"form,omitempty" jsonschema:"stream: form of a protobuf message's text, named or protoscope; null for other text"`
	Flags         *uint8         `json:"flags,omitempty" jsonschema:"stream: flags of the message's envelope; null when it has none"`
}

// checkpointListOutput is checkpointList for a tool's output schema.
type checkpointListOutput struct {
	Items []checkpointItemOutput `json:"items"`
	checkpointState
}

type checkpointListInput struct {
	Kind string `json:"kind,omitempty" enum:"http,websocket,stream,trailer" jsonschema:"list only these items; http is requests and responses"`
	optionalProjectToken
}

type checkpointGetInput struct {
	ID   uuid.UUID `json:"id" jsonschema:"id of the held item, from checkpoint_list"`
	Form string    `json:"form,omitempty" enum:"named,protoscope" jsonschema:"form of a protobuf stream message's text; default named when a schema matches, otherwise protoscope"`
	optionalProjectToken
}

type checkpointForwardInput struct {
	ID                uuid.UUID `json:"id" jsonschema:"id of the held item, from checkpoint_list"`
	Raw               string    `json:"raw,omitempty" jsonschema:"request, response or trailer item: the edited whole message or trailer block, base64"`
	InterceptResponse bool      `json:"intercept_response,omitempty" jsonschema:"request item: true also holds its response"`
	Payload           string    `json:"payload,omitempty" jsonschema:"websocket or stream item: the edited message, base64"`
	Opcode            int       `json:"opcode,omitempty" jsonschema:"websocket item: new opcode, 0 to 15; 1 is text, 2 is binary"`
	Text              string    `json:"text,omitempty" jsonschema:"stream item: the edited text, in the form checkpoint_get shows; not together with payload"`
	Form              string    `json:"form,omitempty" enum:"named,protoscope" jsonschema:"stream item: the form text is in, when it is not the one checkpoint_get shows by default; needs text"`
	requiredProjectToken
}

type checkpointDropInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the held item, from checkpoint_list"`
	requiredProjectToken
}

type checkpointBulkInput struct {
	IDs []uuid.UUID `json:"ids" jsonschema:"ids of held items, from checkpoint_list; at least one"`
	requiredProjectToken
}

type checkpointInterceptInput struct {
	Intercept bool `json:"intercept" jsonschema:"true holds every in-scope request and response; false stops holding new ones"`
	requiredProjectToken
}

type checkpointWebSocketInterceptInput struct {
	WebsocketIntercept bool `json:"websocket_intercept" jsonschema:"true holds every in-scope WebSocket message; false stops holding new ones"`
	requiredProjectToken
}

type checkpointStreamInterceptInput struct {
	StreamIntercept bool `json:"stream_intercept" jsonschema:"true holds every in-scope stream message and trailer block; false stops holding new ones"`
	requiredProjectToken
}

type checkpointScriptUpdateInput struct {
	LuaContent string `json:"lua_content" jsonschema:"the whole new Lua script"`
	requiredProjectToken
}

type checkpointScriptApproveInput struct {
	Digest string `json:"digest" jsonschema:"digest of the script you reviewed, from checkpoint_script_get; fails with checkpoint_script_changed if the script changed since"`
	requiredProjectToken
}

type checkpointEnableInput struct {
	Enabled bool `json:"enabled" jsonschema:"true lets Checkpoint hold traffic; false makes it hold nothing"`
	requiredProjectToken
}

// checkpointHoldHelp is the safety rule of every tool that starts holding
// traffic.
const checkpointHoldHelp = `A held item blocks its client until you resolve it with checkpoint_forward or checkpoint_drop, so resolve every item you hold, and restore the switch when you are done. Switching off leaves held items held. The switch holds nothing while enabled is false, see checkpoint_enable.`

var _ = declareTool(routeTool[checkpointListInput, checkpointListOutput](toolSpec{
	name:   "checkpoint_list",
	route:  "GET /checkpoint",
	effect: toolReads,
	description: `List the traffic held in Checkpoint: intercepted requests, responses, WebSocket messages, stream messages and trailers that wait to be forwarded or dropped, with their content, and which intercept switches are on. ` +
		`Every held item blocks its client, and a project switch waits for it.`,
}))

var _ = declareTool(routeTool[checkpointGetInput, checkpointItemOutput](toolSpec{
	name:   "checkpoint_get",
	route:  "GET /checkpoint/{id}",
	effect: toolReads,
	description: `Read one item held in Checkpoint, to inspect or edit it before checkpoint_forward. type says which fields it has. ` +
		`raw is the whole HTTP message, base64; a streamed pair's request and response are held with an empty body, and its messages as items of their own. form named fails with no_protobuf_schema when no schema matches.`,
}))

var _ = declareTool(routeTool[checkpointForwardInput, checkpointListOutput](toolSpec{
	name:   "checkpoint_forward",
	route:  "POST /checkpoint/{id}/forward",
	effect: toolDestroys, // the item is gone, and its traffic sent
	description: `Forward one item held in Checkpoint to where it was going, edited or not. With no edit the original bytes are sent. ` +
		`An edit replaces the whole message: decode raw from checkpoint_get, change it, and send all of it back as base64. Give only the fields for the item's type; any other is refused with invalid_checkpoint_request. ` +
		`For a stream message prefer text, which Marasi encodes and frames for you. Returns the items still held. For several unedited items use checkpoint_bulk_forward.`,
}))

var _ = declareTool(routeTool[checkpointDropInput, checkpointListOutput](toolSpec{
	name:   "checkpoint_drop",
	route:  "POST /checkpoint/{id}/drop",
	effect: toolDestroys,
	description: `Drop one item held in Checkpoint, so it never reaches its destination. This cannot be undone. ` +
		`A stream message whose direction declared a length cannot be dropped. Returns the items still held. For several use checkpoint_bulk_drop.`,
}))

var _ = declareTool(routeTool[checkpointBulkInput, checkpointBulkResult](toolSpec{
	name:   "checkpoint_bulk_forward",
	route:  "POST /checkpoint/forward",
	effect: toolDestroys,
	description: `Forward several items held in Checkpoint in one call, in the order given and unedited. ` +
		`It succeeds even when some items do not: done counts those forwarded, gone those no longer held, and failed the rest, which are still held.`,
}))

var _ = declareTool(routeTool[checkpointBulkInput, checkpointBulkResult](toolSpec{
	name:   "checkpoint_bulk_drop",
	route:  "POST /checkpoint/drop",
	effect: toolDestroys,
	description: `Drop several items held in Checkpoint in one call, so none reaches its destination. This cannot be undone. ` +
		`It succeeds even when some items do not: done counts those dropped, gone those no longer held, and failed the rest, which are still held.`,
}))

var _ = declareTool(routeTool[checkpointInterceptInput, checkpointListOutput](toolSpec{
	name:   "checkpoint_intercept",
	route:  "POST /checkpoint/intercept",
	effect: toolChanges,
	description: `Intercept HTTP traffic: switch on or off holding every request and response in Checkpoint, to inspect, edit or drop them in flight. ` +
		checkpointHoldHelp + ` To hold only the response to one request, forward that request with intercept_response.`,
}))

var _ = declareTool(routeTool[checkpointWebSocketInterceptInput, checkpointListOutput](toolSpec{
	name:        "checkpoint_websocket_intercept",
	route:       "POST /checkpoint/websocket-intercept",
	effect:      toolChanges,
	description: `Intercept WebSocket messages: switch on or off holding every message in Checkpoint, in both directions, to inspect, edit or drop it in flight. ` + checkpointHoldHelp,
}))

var _ = declareTool(routeTool[checkpointStreamInterceptInput, checkpointListOutput](toolSpec{
	name:   "checkpoint_stream_intercept",
	route:  "POST /checkpoint/stream-intercept",
	effect: toolChanges,
	description: `Intercept gRPC, SSE and other stream messages: switch on or off holding each message and trailer block of a streamed pair in Checkpoint. ` +
		`While a message is held, the sender's later messages wait behind it, and the other direction keeps flowing. ` + checkpointHoldHelp,
}))

var _ = declareTool(routeTool[struct{ optionalProjectToken }, checkpointScriptResponse](toolSpec{
	name:   "checkpoint_script_get",
	route:  "GET /checkpoint/script",
	effect: toolReads,
	description: `Read the Checkpoint script of the open project: Lua that decides which traffic Checkpoint holds while the intercept switches are off, such as only POSTs to one path. ` +
		`script_status is ready, untrusted_script (it came with the project and nobody approved it on this machine, so it does not run) or script_error, with the reason in script_error. ` +
		`Read it before checkpoint_script_approve, which needs its digest.`,
}))

var _ = declareTool(routeTool[checkpointScriptUpdateInput, checkpointScriptResponse](toolSpec{
	name:   "checkpoint_script_update",
	route:  "PUT /checkpoint/script",
	effect: toolDestroys,
	description: `Replace the Checkpoint script of the open project, to hold only traffic that matches a condition instead of all of it. ` +
		`Send the whole script; start from checkpoint_script_get. It defines interceptRequest(request), interceptResponse(response), interceptWebSocketMessage(message) and interceptStreamMessage(message), and each returns true to hold. ` +
		`It can only read the traffic. The script is trusted on this machine and runs at once; one that does not load is refused with lua_error, and the old one stays. ` +
		`Resolve every item it holds with checkpoint_forward or checkpoint_drop.`,
}))

var _ = declareTool(routeTool[checkpointScriptApproveInput, checkpointScriptResponse](toolSpec{
	name:   "checkpoint_script_approve",
	route:  "POST /checkpoint/script/approve",
	effect: toolChanges,
	description: `Approve the Checkpoint script that came with the open project, so it runs on this machine. Needed only while script_status is untrusted_script. ` +
		`Read it with checkpoint_script_get first, pass the digest you reviewed, and approve only a script you understand; if the script changed since, the call is refused with checkpoint_script_changed and approves nothing. If it does not load, the call still succeeds with script_status script_error.`,
}))

var _ = declareTool(routeTool[struct{ requiredProjectToken }, checkpointScriptResponse](toolSpec{
	name:        "checkpoint_script_reset",
	route:       "POST /checkpoint/script/reset",
	effect:      toolDestroys,
	description: `Reset the Checkpoint script of the open project to the default, which holds nothing. The current script is lost; read it with checkpoint_script_get first to keep it.`,
}))

var _ = declareTool(routeTool[checkpointEnableInput, checkpointScriptResponse](toolSpec{
	name:   "checkpoint_enable",
	route:  "POST /checkpoint/enable",
	effect: toolChanges,
	description: `Switch Checkpoint on or off for the open project. While it is off, nothing new is held: neither the script nor the intercept switches take effect, though both are kept. ` +
		`On by default, and on alone it holds only what the script asks for; to hold all traffic use checkpoint_intercept, checkpoint_websocket_intercept or checkpoint_stream_intercept. Items already held stay held.`,
}))

func addCheckpointRoutes(mux routeMux, projectRoutes routeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster, localStore *localStoreHandle) {
	handle := func(pattern string, handler func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !checkOpenProjectToken(projects, runID, w, r) {
				return
			}
			handler(w, r)
		})
	}
	handle("GET /checkpoint", func(w http.ResponseWriter, r *http.Request) {
		kind, err := parseCheckpointKind(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		writeJSON(w, r, http.StatusOK, getCheckpointList(proxy, kind))
	})

	handle("GET /checkpoint/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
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
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if item.Type == domain.CheckpointTypeStream && want != "" {
			text, form, ok, err := proxy.CheckpointStreamText(id, want)
			switch {
			case errors.Is(err, marasi.ErrCheckpointNotFound):
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
				return
			case err != nil:
				writeTextFormError(w, r, "invalid_checkpoint_request", err)
				return
			}
			item.Text, item.HasText, item.TextForm = text, ok, form
		}
		writeJSON(w, r, http.StatusOK, checkpointItemFromDomain(item))
	})

	handle("POST /checkpoint/{id}/forward", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		item, found := proxy.GetCheckpoint(id)
		if !found {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		fwd, err := decodeCheckpointForward(r, item.Type)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		if err := proxy.ForwardCheckpoint(id, fwd); err != nil {
			writeCheckpointForwardError(w, r, err)
			return
		}
		events.publish("checkpoint.forwarded", checkpointResolvedEventFromDomain(item, checkpointForwarded))
		writeJSON(w, r, http.StatusOK, getCheckpointList(proxy, ""))
	})

	handle("POST /checkpoint/{id}/drop", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		item, found := proxy.GetCheckpoint(id)
		if !found {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := decodeOptionalEmptyJSONObject(r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		if err := proxy.DropCheckpoint(id); err != nil {
			if errors.Is(err, marasi.ErrCheckpointNotFound) {
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
				return
			}
			if errors.Is(err, marasi.ErrStreamLengthDeclared) {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_checkpoint_request", err.Error())
				return
			}
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("checkpoint.dropped", checkpointResolvedEventFromDomain(item, checkpointDropped))
		writeJSON(w, r, http.StatusOK, getCheckpointList(proxy, ""))
	})

	handle("POST /checkpoint/forward", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointBulk(w, r, proxy, events, "checkpoint.forwarded", checkpointForwarded, func(id uuid.UUID) error {
			return proxy.ForwardCheckpoint(id, marasi.CheckpointForward{})
		})
	})

	handle("POST /checkpoint/drop", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointBulk(w, r, proxy, events, "checkpoint.dropped", checkpointDropped, proxy.DropCheckpoint)
	})

	handle("POST /checkpoint/intercept", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointFlag(w, r, proxy, events, "intercept", proxy.GetIntercept, proxy.SetIntercept)
	})

	handle("POST /checkpoint/websocket-intercept", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointFlag(w, r, proxy, events, "websocket_intercept", proxy.GetWebSocketIntercept, proxy.SetWebSocketIntercept)
	})

	handle("POST /checkpoint/stream-intercept", func(w http.ResponseWriter, r *http.Request) {
		serveCheckpointFlag(w, r, proxy, events, "stream_intercept", proxy.GetStreamIntercept, proxy.SetStreamIntercept)
	})

	projectRoutes.HandleFunc("GET /checkpoint/script", func(w http.ResponseWriter, r *http.Request) {
		cp := proxy.CheckpointRuntime()
		if cp == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		writeJSON(w, r, http.StatusOK, checkpointScriptFromSnapshot(cp.Snapshot()))
	})

	projectRoutes.HandleFunc("PUT /checkpoint/script", func(w http.ResponseWriter, r *http.Request) {
		luaContent, err := decodeCheckpointScriptUpdate(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		snap, ok := performCheckpointScriptUpdate(w, r, proxy, localStore, luaContent)
		if !ok {
			return
		}
		response := checkpointScriptFromSnapshot(snap)
		events.publish("checkpoint.script.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	projectRoutes.HandleFunc("POST /checkpoint/enable", func(w http.ResponseWriter, r *http.Request) {
		enabled, err := decodeCheckpointEnable(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		snap, ok := performCheckpointEnable(w, r, proxy, enabled)
		if !ok {
			return
		}
		response := checkpointScriptFromSnapshot(snap)
		events.publish("checkpoint.script.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	projectRoutes.HandleFunc("POST /checkpoint/script/approve", func(w http.ResponseWriter, r *http.Request) {
		digest, err := decodeCheckpointScriptApprove(r)
		if err != nil {
			if errors.Is(err, domain.ErrInvalidPackageDigest) {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_checkpoint_request", "digest must be a 64-character lowercase hex SHA-256 digest")
				return
			}
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		cp := proxy.CheckpointRuntime()
		if cp == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if projects != nil {
			if project := projects.openProject(); project != nil {
				project.packageMu.Lock()
				defer project.packageMu.Unlock()
			}
		}
		snap, compileErr, err := cp.Approve(r.Context(), digest, func(scriptDigest string) error {
			if localStore == nil {
				return nil
			}
			store, err := localStore.get(r.Context())
			if err != nil {
				if errors.Is(err, errLocalStoreUnavailable) {
					return nil
				}
				return err
			}
			if store == nil {
				return nil
			}
			_, err = store.TrustCheckpointScript(r.Context(), scriptDigest)
			return err
		})
		if err != nil {
			if errors.Is(err, extensions.ErrCheckpointScriptChanged) {
				writeRefusal(w, r, http.StatusConflict, "checkpoint_script_changed", err.Error())
				return
			}
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if compileErr != nil {
			_ = proxy.WriteLog("ERROR", "Loading Checkpoint script: "+compileErr.Error())
		}
		response := checkpointScriptFromSnapshot(snap)
		events.publish("checkpoint.script.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	projectRoutes.HandleFunc("POST /checkpoint/script/reset", func(w http.ResponseWriter, r *http.Request) {
		if err := decodeOptionalEmptyJSONObject(r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
			return
		}
		cp := proxy.CheckpointRuntime()
		if cp == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		repo, err := proxy.GetCheckpointRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		var storeErr error
		if err := cp.ReloadAndStore(r.Context(), domain.DefaultCheckpointScript, func() (*domain.CheckpointConfig, error) {
			cfg, err := repo.UpdateCheckpointLuaContent(domain.DefaultCheckpointScript)
			storeErr = err
			return cfg, err
		}); err != nil {
			if storeErr != nil {
				writeRepositoryError(w, r, storeErr)
				return
			}
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := checkpointScriptFromSnapshot(cp.Snapshot())
		events.publish("checkpoint.script.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func checkpointScriptFromSnapshot(snap extensions.CheckpointSnapshot) checkpointScriptResponse {
	return checkpointScriptResponse{
		LuaContent:   snap.LuaContent,
		Enabled:      snap.Enabled,
		ScriptStatus: snap.ScriptStatus,
		ScriptError:  snap.ScriptError,
		Digest:       snap.Digest,
		IsDefault:    snap.IsDefault,
		UpdatedAt:    snap.UpdatedAt,
	}
}

func performCheckpointScriptUpdate(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, localStore *localStoreHandle, luaContent string) (extensions.CheckpointSnapshot, bool) {
	cp := proxy.CheckpointRuntime()
	if cp == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return extensions.CheckpointSnapshot{}, false
	}
	repo, err := proxy.GetCheckpointRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return extensions.CheckpointSnapshot{}, false
	}
	var storeErr error
	var trustErr error
	if err := cp.ReloadAndStore(r.Context(), luaContent, func() (*domain.CheckpointConfig, error) {
		if luaContent != domain.DefaultCheckpointScript && localStore != nil {
			store, err := localStore.get(r.Context())
			if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
				trustErr = err
				return nil, err
			}
			if store != nil {
				if _, err := store.TrustCheckpointScript(r.Context(), domain.CheckpointScriptDigest(luaContent)); err != nil {
					trustErr = err
					return nil, err
				}
			}
		}
		cfg, err := repo.UpdateCheckpointLuaContent(luaContent)
		storeErr = err
		return cfg, err
	}); err != nil {
		switch {
		case trustErr != nil:
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		case storeErr != nil:
			writeRepositoryError(w, r, storeErr)
		default:
			writeLuaRefusal(w, r, err)
		}
		return extensions.CheckpointSnapshot{}, false
	}
	return cp.Snapshot(), true
}

func performCheckpointEnable(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, enabled bool) (extensions.CheckpointSnapshot, bool) {
	cp := proxy.CheckpointRuntime()
	if cp == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return extensions.CheckpointSnapshot{}, false
	}
	repo, err := proxy.GetCheckpointRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return extensions.CheckpointSnapshot{}, false
	}
	compileErr, storeErr := cp.SetEnabled(r.Context(), enabled, func() (*domain.CheckpointConfig, error) {
		return repo.SetCheckpointEnabled(enabled)
	})
	if storeErr != nil {
		writeRepositoryError(w, r, storeErr)
		return extensions.CheckpointSnapshot{}, false
	}
	if compileErr != nil {
		_ = proxy.WriteLog("ERROR", "Loading Checkpoint script: "+compileErr.Error())
	}
	return cp.Snapshot(), true
}

func decodeCheckpointScriptUpdate(r *http.Request) (string, error) {
	var req checkpointScriptUpdateRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &req) || req.LuaContent == nil {
		return "", errInvalidCheckpointRequest
	}
	return *req.LuaContent, nil
}

func decodeCheckpointScriptApprove(r *http.Request) (string, error) {
	var req checkpointScriptApproveRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &req) {
		return "", errInvalidCheckpointRequest
	}
	if err := domain.ValidatePackageDigest(req.Digest); err != nil {
		return "", domain.ErrInvalidPackageDigest
	}
	return req.Digest, nil
}

func decodeCheckpointEnable(r *http.Request) (bool, error) {
	var req checkpointEnableRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &req) || req.Enabled == nil {
		return false, errInvalidCheckpointRequest
	}
	return *req.Enabled, nil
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
		writeErrorCode(w, r, http.StatusBadRequest, "invalid_checkpoint_request")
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
	enabled := true
	scriptStatus := domain.CheckpointScriptStatusReady
	var scriptError string
	if cp := proxy.CheckpointRuntime(); cp != nil {
		snap := cp.Snapshot()
		enabled = snap.Enabled
		scriptStatus = snap.ScriptStatus
		scriptError = snap.ScriptError
	}
	return checkpointList{Items: items, checkpointState: checkpointState{
		Intercept:          proxy.GetIntercept(),
		WebsocketIntercept: proxy.GetWebSocketIntercept(),
		StreamIntercept:    proxy.GetStreamIntercept(),
		Enabled:            enabled,
		ScriptStatus:       scriptStatus,
		ScriptError:        scriptError,
	}}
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
			streamItem.Form = textFormOf(item.TextForm)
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
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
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
				form, err := parseStatedForm(value)
				if err != nil {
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

func decodeCheckpointFlag(r *http.Request, field string) (bool, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || len(fields) != 1 {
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
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, stream.ErrNoSchema):
		writeTextFormError(w, r, "invalid_checkpoint_request", err)
	case errors.Is(err, marasi.ErrInterceptResponseNotAllowed),
		errors.Is(err, marasi.ErrRebuildRequest),
		errors.Is(err, marasi.ErrRebuildResponse),
		errors.Is(err, marasi.ErrStreamLengthDeclared),
		errors.Is(err, marasi.ErrStreamReadOnly),
		errors.Is(err, marasi.ErrStreamText),
		errors.Is(err, marasi.ErrTrailerEdit):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_checkpoint_request", err.Error())
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
