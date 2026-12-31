package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	armorymanager "github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

type launchpadSummary struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
}

// launchpadListItem is one launchpad in the GET /launchpad response body.
type launchpadListItem struct {
	launchpadSummary
	EntryCount     int      `json:"entry_count"`      // number of linked request/response pairs
	LastStatusCode *int     `json:"last_status_code"` // newest entry's status code; null if empty or in flight
	Hosts          []string `json:"hosts"`            // distinct lowercased non-empty hosts ordered by entry count desc, newest entry desc, then alphabetically
}

type launchpadList struct {
	Items []launchpadListItem `json:"items"`
}

// launchpadEntry is one entry in the GET /launchpad/{id} response body.
type launchpadEntry struct {
	trafficSummary
	Name string `json:"name"` // the entry's name in this launchpad; empty if none
}

type launchpadDetail struct {
	launchpadSummary
	Items []launchpadEntry `json:"items"`
	Index trafficIndex     `json:"index"`
	// Sitemap is set when the query has a sitemap condition.
	Sitemap *jobCompleteness `json:"sitemap,omitempty"`
}

type launchpadMutation struct {
	Name        *string
	Description *string
}

type launchpadLink struct {
	LaunchpadID uuid.UUID `json:"launchpad_id"`
	RequestID   uuid.UUID `json:"request_id"`
}

// launchpadEntryRenamed is the POST /launchpad/{id}/link/{request_id} response
// body and the launchpad.entry_renamed event data.
type launchpadEntryRenamed struct {
	launchpadLink
	Name string `json:"name"` // the stored name; empty if cleared
}

// launchpadEntriesMoved is the POST /launchpad/{id}/move response body and
// the launchpad.entries_moved event data. RequestIDs are the moved pairs in
// their new entry order.
type launchpadEntriesMoved struct {
	SourceLaunchpadID uuid.UUID   `json:"source_launchpad_id"`
	TargetLaunchpadID uuid.UUID   `json:"target_launchpad_id"`
	RequestIDs        []uuid.UUID `json:"request_ids"`
}

// launchpadDeleted is the DELETE /launchpad/{id} response body and the
// launchpad.deleted event data.
type launchpadDeleted struct {
	ID uuid.UUID `json:"id"`
}

// launchpadMatches is the GET /launchpad/search response body: the matching
// pairs of each launchpad with a match, by launchpad id.
type launchpadMatches map[string][]uuid.UUID

var errInvalidLaunchpadRequest = errors.New("invalid launchpad request")

// launchpadListInput is the input of launchpad_list.
type launchpadListInput struct {
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadListInput, launchpadList](toolSpec{
	name:   "launchpad_list",
	route:  "GET /launchpad",
	effect: toolReads,
	description: `List launchpads, the workbenches that group requests being edited and resent, oldest first, with each one's entry count and hosts. ` +
		`last_status_code is the response status of the newest entry; null means there are no entries, or the newest has no response. ` +
		`hosts lists the distinct lowercased non-empty request hosts across the launchpad's entries, ordered by entry count descending then newest entry (empty when there are none). Read the entries with launchpad_get.`,
}))

// launchpadCreateInput is the body of POST /launchpad.
type launchpadCreateInput struct {
	Name        string `json:"name" jsonschema:"name of the launchpad; cannot be empty"`
	Description string `json:"description,omitempty" jsonschema:"what the launchpad is for"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadCreateInput, launchpadSummary](toolSpec{
	name:   "launchpad_create",
	route:  "POST /launchpad",
	effect: toolChanges,
	description: `Create an empty launchpad, a workbench for editing and resending HTTP requests. Every launch needs one. ` +
		`Group the pairs you are replaying in one launchpad, and record what you tested and found in test cases and findings instead. Then add captured pairs with launchpad_link and send requests with launchpad_launch.`,
}))

// launchpadSearchInput is the query of GET /launchpad/search.
type launchpadSearchInput struct {
	Query string `json:"q,omitempty" jsonschema:"AIP-160 query, as in traffic_list; leave out to match every entry"`
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadSearchInput, launchpadMatches](toolSpec{
	name:   "launchpad_search",
	route:  "GET /launchpad/search",
	effect: toolReads,
	description: `Search the entries of every launchpad with one traffic query, to find which launchpads hold matching requests or responses. ` +
		`The result maps each launchpad id with a match to its matching pair ids, in entry order, and is {} when nothing matches. ` +
		`A pair linked to several launchpads appears under each, and linked captured traffic counts as well as launched pairs. To search one launchpad, use launchpad_get with q.`,
}))

// launchpadGetInput is the path and query of GET /launchpad/{id}.
type launchpadGetInput struct {
	ID      uuid.UUID `json:"id" jsonschema:"id of the launchpad, from launchpad_list"`
	Query   string    `json:"q,omitempty" jsonschema:"AIP-160 query that narrows the entries, as in traffic_list; leave out for all of them"`
	Exclude []string  `json:"exclude,omitempty" jsonschema:"content types to hide, each exact (text/html) or a whole major type (image/*)"`
	OrderBy string    `json:"order_by,omitempty" jsonschema:"one field, then optionally desc, such as 'length desc'; default is the launchpad's own entry order"`
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadGetInput, launchpadDetail](toolSpec{
	name:   "launchpad_get",
	route:  "GET /launchpad/{id}",
	effect: toolReads,
	description: `Read one launchpad and its entries: the linked and launched pairs, in entry order, with method, host, path and status but no headers or bodies; read those with traffic_get. ` +
		`An entry's id is its pair's id. Its name belongs to this launchpad only, starts as the pair's path with its query, and is empty when cleared. ` +
		`Entries are not paged, so narrow a large launchpad with q. While index.complete is false, text conditions in q can miss pairs.`,
}))

// launchpadUpdateInput is the path and body of POST /launchpad/{id}.
type launchpadUpdateInput struct {
	ID          uuid.UUID `json:"id" jsonschema:"id of the launchpad, from launchpad_list"`
	Name        string    `json:"name,omitempty" jsonschema:"new name; cannot be empty; leave out to keep it"`
	Description string    `json:"description,omitempty" jsonschema:"new description; an empty one clears it; leave out to keep it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadUpdateInput, launchpadSummary](toolSpec{
	name:        "launchpad_update",
	route:       "POST /launchpad/{id}",
	effect:      toolDestroys,
	description: `Rename a launchpad or change its description. Fields you leave out keep their value. To name one entry inside a launchpad, use launchpad_rename.`,
}))

// launchpadDeleteInput is the path of DELETE /launchpad/{id}.
type launchpadDeleteInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the launchpad, from launchpad_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadDeleteInput, launchpadDeleted](toolSpec{
	name:   "launchpad_delete",
	route:  "DELETE /launchpad/{id}",
	effect: toolDestroys,
	description: `Delete a launchpad with its entry order and entry names. Its pairs stay in the captured traffic. ` +
		`Refused with launch_pending while a launch from it is pending; wait for that launch or end it with launchpad_cancel.`,
}))

// launchpadLinkInput is the path and body of POST /launchpad/{id}/link.
type launchpadLinkInput struct {
	ID        uuid.UUID `json:"id" jsonschema:"id of the launchpad, from launchpad_list"`
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the pair to add, from traffic_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadLinkInput, launchpadLink](toolSpec{
	name:   "launchpad_link",
	route:  "POST /launchpad/{id}/link",
	effect: toolChanges,
	description: `Link a captured request/response pair to a launchpad, as its last entry, to keep it beside the requests you launch. ` +
		`It sends nothing. A pair can be in several launchpads. Launched pairs join their launchpad by themselves, so linking one again is refused with already_linked.`,
}))

// launchpadEntryRenameInput is the path and body of
// POST /launchpad/{id}/link/{request_id}.
type launchpadEntryRenameInput struct {
	ID        uuid.UUID `json:"id" jsonschema:"id of the launchpad the entry is in"`
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the entry's pair, from launchpad_get"`
	Name      string    `json:"name" jsonschema:"new name, stored exactly as given; an empty one clears it, and clients then show the pair's path"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadEntryRenameInput, launchpadEntryRenamed](toolSpec{
	name:   "launchpad_rename",
	route:  "POST /launchpad/{id}/link/{request_id}",
	effect: toolDestroys,
	description: `Rename one entry of a launchpad, for example to say what a launched request tries. ` +
		`The name belongs to the entry in this launchpad, so the same pair keeps its name in any other. To rename the launchpad itself, use launchpad_update.`,
}))

// launchpadUnlinkInput is the path of DELETE /launchpad/{id}/link/{request_id}.
type launchpadUnlinkInput struct {
	ID        uuid.UUID `json:"id" jsonschema:"id of the launchpad the entry is in"`
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the entry's pair, from launchpad_get"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadUnlinkInput, launchpadLink](toolSpec{
	name:   "launchpad_unlink",
	route:  "DELETE /launchpad/{id}/link/{request_id}",
	effect: toolDestroys,
	description: `Unlink a pair from a launchpad: its entry, place and entry name go, and the pair stays in the captured traffic. ` +
		`Refused with launch_pending while the pair is a pending launch, and with not_found when it is not an entry.`,
}))

// launchpadMoveInput is the path and body of POST /launchpad/{id}/move.
type launchpadMoveInput struct {
	ID                uuid.UUID   `json:"id" jsonschema:"id of the launchpad the entries are in"`
	RequestIDs        []uuid.UUID `json:"request_ids" jsonschema:"ids of the entries' pairs, at least one, from launchpad_get"`
	TargetLaunchpadID *uuid.UUID  `json:"target_launchpad_id,omitempty" jsonschema:"launchpad to move the entries to; leave out to reorder them where they are"`
	BeforeRequestID   *uuid.UUID  `json:"before_request_id,omitempty" jsonschema:"entry of the target to place them before; leave out to place them last"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadMoveInput, launchpadEntriesMoved](toolSpec{
	name:   "launchpad_move",
	route:  "POST /launchpad/{id}/move",
	effect: toolDestroys,
	description: `Move or reorder launchpad entries, within a launchpad or to another one, which they then leave: a move never copies. ` +
		`Moved entries keep their order relative to each other, whatever the order of request_ids. ` +
		`The move is refused as a whole when a pair is not an entry of the launchpad (not_found), before_request_id is not in the target or is itself moved (invalid_placement), ` +
		`the target already holds a pair (already_linked), or a pair moving to another launchpad is a pending launch (launch_pending).`,
}))

var _ = typeSchema[domain.LaunchMode](enumSchema(domain.LaunchModeNormal, domain.LaunchModeRaw))

// launchpadLaunchInput is the path and body of POST /launchpad/{id}/launch.
type launchpadLaunchInput struct {
	ID            uuid.UUID            `json:"id" jsonschema:"id of the launchpad to launch from, from launchpad_list or launchpad_create"`
	Raw           string               `json:"raw" jsonschema:"base64 of the whole request: start line, headers, blank line and body, with CRLF line ends. Empty is valid only for a raw launch on a connection, where it reads the next response without sending anything"`
	Scheme        *string              `json:"scheme,omitempty" enum:"http,https" jsonschema:"how to reach the host the request names; required without target or connection_id, must agree with target.tls, and cannot be used with connection_id"`
	Target        *launchTargetRequest `json:"target,omitempty" jsonschema:"origin to connect to, when it differs from the request's Host or :authority; required by a raw launch without connection_id. Its alpn is for raw launches only"`
	ConnectionID  *uuid.UUID           `json:"connection_id,omitempty" jsonschema:"open launch connection to send on, from launchpad_connection_open; cannot be combined with scheme or target"`
	Mode          *domain.LaunchMode   `json:"mode,omitempty" jsonschema:"normal (default) sends an HTTP request through the proxy; raw sends the exact bytes, unparsed"`
	ReadTimeoutMS *int                 `json:"read_timeout_ms,omitempty" jsonschema:"raw launches only: longest time to read the response, in milliseconds; 0 only writes"`
	Framing       string               `json:"framing,omitempty" enum:"grpc,grpc-web,connect" jsonschema:"set it when the body in raw is a message-form body, to encode each message for this framing; normal launches only. Leave out to send the bytes as given"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadLaunchInput, launchStarted](toolSpec{
	name:   "launchpad_launch",
	route:  "POST /launchpad/{id}/launch",
	effect: toolDestroys, // what it sends can change the target
	description: `Launch (send, replay, resend) an edited HTTP request to its origin from a launchpad, and store it as a new request/response pair. ` +
		"A normal launch needs scheme, http or https, unless you give target or connection_id: raw names the host but not whether to use TLS, and Marasi does not guess.\n" +
		`It returns at once with status pending, before there is a response. The launch_id is also the new pair's id. ` +
		`To wait, take events_cursor before you launch, then call events_wait for launch.completed, launch.failed and launch.cancelled and match launch_id; or poll launchpad_status. ` +
		"Then read the response with traffic_get.\n" +
		`To replay a captured pair, take request.raw from traffic_get, decode it, edit it, and encode it again. For a streamed pair, such as a gRPC call, that body is empty: use traffic_request instead, and set framing if you edit its message form.` + "\n" +
		`A normal launch needs the proxy listener running. It goes through rigs and Checkpoint, which can hold or drop it, and recalculates an HTTP/1.1 Content-Length. A request line ending in HTTP/2 goes over HTTP/2 and never falls back. ` +
		`Use mode raw with a target or connection_id for malformed framing, a wrong Content-Length or bytes that are not HTTP: it skips rigs and Checkpoint. To send hand-written HTTP/2 frames, give target.alpn ['h2'], and check metadata.negotiated_alpn on the pair, since the bytes are sent whatever the origin chose.` + "\n" +
		`invalid_launchpad_request without a message means the inputs do not go together, most often a normal launch with no scheme, target or connection_id, or that raw is not base64 of a request with a Host.`,
}))

func addLaunchpadRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /launchpad", func(w http.ResponseWriter, r *http.Request) {
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		launchpads, err := repo.GetLaunchpads()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		items := make([]launchpadListItem, 0, len(launchpads))
		for _, launchpad := range launchpads {
			hosts := launchpad.Hosts
			if hosts == nil {
				hosts = []string{}
			}
			items = append(items, launchpadListItem{
				launchpadSummary: launchpadSummaryFromDomain(launchpad),
				EntryCount:       launchpad.EntryCount,
				LastStatusCode:   launchpad.LastStatusCode,
				Hosts:            hosts,
			})
		}
		writeJSON(w, r, http.StatusOK, launchpadList{Items: items})
	})

	mux.HandleFunc("POST /launchpad", func(w http.ResponseWriter, r *http.Request) {
		mutation, err := decodeLaunchpadMutation(r, true)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		description := ""
		if mutation.Description != nil {
			description = *mutation.Description
		}
		id, err := repo.CreateLaunchpad(*mutation.Name, description)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := launchpadSummary{ID: id, Name: *mutation.Name, Description: description}
		events.publish("launchpad.created", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	// GET /launchpad/search runs q over every launchpad's entries and returns
	// {launchpad_id: [request_id…]}, entries in launchpad order, for each
	// launchpad with a match. A pair linked to several launchpads appears
	// under each; linked originals count, though they carry no launchpad_id.
	// Registered before GET /launchpad/{id} so the literal segment reads first.
	mux.HandleFunc("GET /launchpad/search", func(w http.ResponseWriter, r *http.Request) {
		launchpadRepo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		matches, err := searchLaunchpads(r.Context(), launchpadRepo, r.URL.Query().Get("q"))
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, matches)
	})

	mux.HandleFunc("GET /launchpad/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		launchpad, err := repo.GetLaunchpad(id)
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		members, complete, err := repo.GetLaunchpadRequestsContext(r.Context(), id, r.URL.Query().Get("q"), r.URL.Query()["exclude"], r.URL.Query().Get("order_by"))
		if r.Context().Err() != nil {
			return // the client went away; nobody reads the answer
		}
		var queryErr *domain.QueryError
		if errors.As(err, &queryErr) {
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_query", Message: queryErr.Message, Position: queryErr.Position})
			return
		}
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		entries := make([]launchpadEntry, 0, len(members))
		for _, member := range members {
			entries = append(entries, launchpadEntry{trafficSummary: trafficSummaryFromDomain(member), Name: member.EntryName})
		}
		writeJSON(w, r, http.StatusOK, launchpadDetail{
			launchpadSummary: launchpadSummaryFromDomain(launchpad),
			Items:            entries,
			Index:            trafficIndex{Complete: searchComplete(complete)},
			Sitemap:          jobCompletenessOf(complete, domain.JobSitemap),
		})
	})

	mux.HandleFunc("POST /launchpad/{id}/link", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, err := decodeLaunchpadLink(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		trafficRepo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := trafficRepo.GetRequestResponseRow(requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.LinkRequestToLaunchpad(requestID, id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadLink{LaunchpadID: id, RequestID: requestID}
		events.publish("launchpad.linked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /launchpad/{id}/link/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, ok := parsePathID(w, r, "request_id")
		if !ok {
			return
		}
		name, err := decodeLaunchpadEntryName(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := repo.RenameLaunchpadEntry(id, requestID, name); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadEntryRenamed{launchpadLink: launchpadLink{LaunchpadID: id, RequestID: requestID}, Name: name}
		events.publish("launchpad.entry_renamed", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /launchpad/{id}/link/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, ok := parsePathID(w, r, "request_id")
		if !ok {
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		if err := proxy.UnlinkRequestFromLaunchpad(requestID, id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadLink{LaunchpadID: id, RequestID: requestID}
		events.publish("launchpad.unlinked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /launchpad/{id}/move", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		move, err := decodeLaunchpadMove(r, id)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		moved, err := proxy.MoveLaunchpadEntries(move)
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadEntriesMoved{SourceLaunchpadID: move.SourceID, TargetLaunchpadID: move.TargetID, RequestIDs: moved}
		events.publish("launchpad.entries_moved", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	// Launch runs its proxy exchange in a background goroutine, which admits on
	// its own. When X-Marasi-Project-Token is provided we admit before decoding
	// so stale tokens wait through a switch and fail with 409 project_changed;
	// otherwise we validate the request shape first, then admit before touching
	// project state or starting the launch.
	raw.HandleFunc("POST /launchpad/{id}/launch", func(w http.ResponseWriter, r *http.Request) {
		var release func()
		if hasProjectTokenHeader(r) {
			var admitted bool
			release, admitted = admitProjectWork(projects, runID, w, r)
			if !admitted {
				return
			}
			defer release()
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		decoded, err := decodeLaunchpadLaunch(r)
		if errors.Is(err, domain.ErrInvalidLaunchALPN) {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_launchpad_request", err.Error())
			return
		}
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		if release == nil {
			var admitted bool
			release, admitted = admitProjectWork(projects, runID, w, r)
			if !admitted {
				return
			}
			defer release()
		}
		if decoded.framing != "" {
			// A message-form body is encoded before anything is sent, so
			// one that does not encode sends nothing.
			encoded, err := armorymanager.EncodeMessageForm(string(decoded.raw), decoded.framing, proxy.ProtoSchemas())
			if err != nil {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_launchpad_request", err.Error())
				return
			}
			decoded.raw = []byte(encoded)
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		launchID, err := proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          decoded.raw,
			LaunchpadID:  id,
			Mode:         decoded.mode,
			UseHTTPS:     decoded.useHTTPS,
			Target:       decoded.target,
			ConnectionID: decoded.connectionID,
			ReadTimeout:  decoded.readTimeout,
		})
		if err != nil {
			switch {
			case errors.Is(err, domain.ErrLaunchConnectionNotFound):
				writeRefusal(w, r, http.StatusNotFound, "not_found", err.Error())
			case errors.Is(err, domain.ErrLaunchConnectionBusy):
				writeRefusal(w, r, http.StatusConflict, "connection_busy", err.Error())
			case errors.Is(err, domain.ErrLaunchConnectionClosed):
				writeRefusal(w, r, http.StatusConflict, "connection_closed", err.Error())
			case errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch), errors.Is(err, domain.ErrInvalidLaunchALPN):
				writeRefusal(w, r, http.StatusBadRequest, "invalid_launchpad_request", err.Error())
			default:
				writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			}
			return
		}
		writeJSON(w, r, http.StatusOK, launchStarted{LaunchID: launchID, Status: string(domain.LaunchPending)})
	})

	mux.HandleFunc("POST /launchpad/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		mutation, err := decodeLaunchpadMutation(r, false)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := repo.UpdateLaunchpad(id, mutation.Name, mutation.Description); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		launchpad, err := repo.GetLaunchpad(id)
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadSummaryFromDomain(launchpad)
		events.publish("launchpad.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /launchpad/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		// The repository's delete has no not-found sentinel, so the 404 comes
		// from this read, as on the link routes.
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		if err := proxy.DeleteLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadDeleted{ID: id}
		events.publish("launchpad.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func launchpadSummaryFromDomain(launchpad *domain.Launchpad) launchpadSummary {
	return launchpadSummary{ID: launchpad.ID, Name: launchpad.Name, Description: launchpad.Description}
}

func decodeLaunchpadMutation(r *http.Request, requireName bool) (launchpadMutation, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return launchpadMutation{}, errInvalidLaunchpadRequest
	}
	var mutation launchpadMutation
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return launchpadMutation{}, errInvalidLaunchpadRequest
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return launchpadMutation{}, errInvalidLaunchpadRequest
		}
		switch name {
		case "name":
			mutation.Name = &value
		case "description":
			mutation.Description = &value
		default:
			return launchpadMutation{}, errInvalidLaunchpadRequest
		}
	}
	if requireName && mutation.Name == nil || mutation.Name != nil && *mutation.Name == "" {
		return launchpadMutation{}, errInvalidLaunchpadRequest
	}
	return mutation, nil
}

func decodeLaunchpadLink(r *http.Request) (uuid.UUID, error) {
	var body struct {
		RequestID string `json:"request_id"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return uuid.Nil, errInvalidLaunchpadRequest
	}
	requestID, err := uuid.Parse(body.RequestID)
	if err != nil {
		return uuid.Nil, errInvalidLaunchpadRequest
	}
	return requestID, nil
}

// decodeLaunchpadEntryName reads an entry's new name. The name is required, so
// a body that leaves it out does not clear it; an empty one does.
func decodeLaunchpadEntryName(r *http.Request) (string, error) {
	var body struct {
		Name *string `json:"name"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Name == nil {
		return "", errInvalidLaunchpadRequest
	}
	return *body.Name, nil
}

// decodeLaunchpadMove reads a move of entries out of launchpad sourceID. The
// target defaults to the source and the entry to place them before to none,
// the end.
func decodeLaunchpadMove(r *http.Request, sourceID uuid.UUID) (domain.LaunchpadMove, error) {
	var body struct {
		RequestIDs        []uuid.UUID `json:"request_ids"`
		TargetLaunchpadID *uuid.UUID  `json:"target_launchpad_id"`
		BeforeRequestID   *uuid.UUID  `json:"before_request_id"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return domain.LaunchpadMove{}, errInvalidLaunchpadRequest
	}
	if len(body.RequestIDs) == 0 {
		return domain.LaunchpadMove{}, errInvalidLaunchpadRequest
	}
	move := domain.LaunchpadMove{SourceID: sourceID, TargetID: sourceID, RequestIDs: body.RequestIDs}
	if body.TargetLaunchpadID != nil {
		move.TargetID = *body.TargetLaunchpadID
	}
	if body.BeforeRequestID != nil {
		move.BeforeID = *body.BeforeRequestID
	}
	return move, nil
}

// launchTargetRequest is the origin a launch or a launch connection reaches,
// as the routes and their tools take it.
type launchTargetRequest struct {
	Host string `json:"host" jsonschema:"host name or IP address to connect to, with no scheme or port"`
	Port *int   `json:"port,omitempty" jsonschema:"1 to 65535; default 443 with tls and 80 without"`
	TLS  bool   `json:"tls,omitempty" jsonschema:"connect over TLS; default false, even for port 443"`
	SNI  string `json:"sni,omitempty" jsonschema:"server name to send in the TLS handshake instead of host; needs tls"`
	// ALPN is nil when omitted and empty when the client sends [].
	ALPN []string `json:"alpn,omitempty" jsonschema:"protocols the TLS handshake offers, in order, such as ['h2']; an empty list sends no ALPN extension; leave out (or null) to offer http/1.1. Needs tls"`
}

func (req *launchTargetRequest) toDomain() (domain.LaunchTarget, error) {
	port := 0
	if req.Port != nil {
		if *req.Port < 1 || *req.Port > 65535 {
			return domain.LaunchTarget{}, domain.ErrInvalidLaunchTarget
		}
		port = *req.Port
	}
	return (domain.LaunchTarget{
		Host: req.Host,
		Port: port,
		TLS:  req.TLS,
		SNI:  req.SNI,
		ALPN: req.ALPN,
	}).Normalize()
}

type decodedLaunchRequest struct {
	raw          []byte
	mode         domain.LaunchMode
	useHTTPS     bool
	framing      stream.Framing
	target       *domain.LaunchTarget
	connectionID *uuid.UUID
	readTimeout  *time.Duration
}

// decodeLaunchpadLaunch reads a launch body: the raw request, optional mode
// ("normal" default or "raw"), whether its scheme is https, an optional
// explicit launch target or launch connection id, optional read_timeout_ms
// (raw launches only), and the framing of a message-form body (normal launches
// only, empty for raw bytes).
func decodeLaunchpadLaunch(r *http.Request) (decodedLaunchRequest, error) {
	var body struct {
		Raw           string               `json:"raw"`
		Mode          *string              `json:"mode"`
		Scheme        *string              `json:"scheme"`
		Framing       stream.Framing       `json:"framing"`
		Target        *launchTargetRequest `json:"target"`
		ConnectionID  *string              `json:"connection_id"`
		ReadTimeoutMS *int                 `json:"read_timeout_ms"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return decodedLaunchRequest{}, errInvalidLaunchpadRequest
	}

	decoded := decodedLaunchRequest{mode: domain.LaunchModeNormal}
	if body.Mode != nil {
		switch *body.Mode {
		case string(domain.LaunchModeNormal):
			decoded.mode = domain.LaunchModeNormal
		case string(domain.LaunchModeRaw):
			decoded.mode = domain.LaunchModeRaw
		default:
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
	}

	if body.ConnectionID != nil {
		parsed, err := uuid.Parse(*body.ConnectionID)
		if err != nil {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		if body.Target != nil && body.Target.ALPN != nil {
			return decodedLaunchRequest{}, fmt.Errorf("%w: alpn cannot be combined with connection_id; it is chosen when the connection opens", domain.ErrInvalidLaunchALPN)
		}
		if body.Target != nil || body.Scheme != nil {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		decoded.connectionID = &parsed
	}

	if decoded.mode == domain.LaunchModeRaw {
		if body.Target == nil && decoded.connectionID == nil {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		if body.Framing != "" {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		if body.ReadTimeoutMS != nil {
			if *body.ReadTimeoutMS < 0 {
				return decodedLaunchRequest{}, errInvalidLaunchpadRequest
			}
			d := time.Duration(*body.ReadTimeoutMS) * time.Millisecond
			decoded.readTimeout = &d
		}
	} else if body.ReadTimeoutMS != nil {
		return decodedLaunchRequest{}, errInvalidLaunchpadRequest
	}

	if decoded.connectionID == nil {
		if body.Target != nil {
			target, err := body.Target.toDomain()
			if errors.Is(err, domain.ErrInvalidLaunchALPN) {
				return decodedLaunchRequest{}, err
			}
			if err != nil {
				return decodedLaunchRequest{}, errInvalidLaunchpadRequest
			}
			decoded.target = &target
			decoded.useHTTPS = target.TLS
			if body.Scheme != nil {
				if *body.Scheme != "http" && *body.Scheme != "https" {
					return decodedLaunchRequest{}, errInvalidLaunchpadRequest
				}
				if (*body.Scheme == "https") != target.TLS {
					return decodedLaunchRequest{}, errInvalidLaunchpadRequest
				}
			}
		} else {
			if body.Scheme == nil || (*body.Scheme != "http" && *body.Scheme != "https") {
				return decodedLaunchRequest{}, errInvalidLaunchpadRequest
			}
			decoded.useHTTPS = *body.Scheme == "https"
		}
	}

	raw, err := base64.StdEncoding.DecodeString(body.Raw)
	if err != nil {
		return decodedLaunchRequest{}, errInvalidLaunchpadRequest
	}
	decoded.raw = raw
	decoded.framing = body.Framing
	return decoded, nil
}

func writeLaunchpadRepositoryError(w http.ResponseWriter, r *http.Request, err error) {
	var pending *domain.LaunchPendingError
	if errors.As(err, &pending) {
		writeLaunchPending(w, r, pending)
		return
	}
	if errors.Is(err, domain.ErrLaunchpadNotFound) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	if errors.Is(err, domain.ErrLaunchpadNotLinked) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	if errors.Is(err, domain.ErrLaunchpadAlreadyLinked) {
		writeErrorCode(w, r, http.StatusConflict, "already_linked")
		return
	}
	if errors.Is(err, domain.ErrInvalidPlacement) {
		writeErrorCode(w, r, http.StatusBadRequest, "invalid_placement")
		return
	}
	writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
}
