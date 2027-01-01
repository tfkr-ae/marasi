package service

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// errInvalidBulkRequest reports a bulk body that is not valid JSON, has an
// unknown or missing field, or names the wrong number of targets.
var errInvalidBulkRequest = errors.New("invalid bulk request")

// bulkChange is the kind of change a bulk route makes, as named in its
// traffic.changed event.
type bulkChange string

const (
	changeHighlight bulkChange = "highlight"
	changeMetadata  bulkChange = "metadata"
	changeNote      bulkChange = "note"
	changeLink      bulkChange = "link"
	changeUnlink    bulkChange = "unlink"
	changeDelete    bulkChange = "delete"
)

// trafficChanged is the JSON body of a traffic.changed SSE event, which every
// bulk route publishes once. Selection is the selection as received;
// encoding/json compacts its whitespace.
type trafficChanged struct {
	Change    bulkChange      `json:"change"`
	Count     int             `json:"count"` // number of pairs changed
	Selection json.RawMessage `json:"selection"`
	// Target names the launchpad, finding or test case of a link or unlink,
	// so a client rereads only that one. Other changes omit it.
	Target *trafficChangeTarget `json:"target,omitempty"`
}

// trafficChangeTarget is the target of a link or unlink in traffic.changed.
type trafficChangeTarget struct {
	Kind string    `json:"kind"` // launchpad, finding or test_case
	ID   uuid.UUID `json:"id"`
}

// bulkResult is the JSON body of a successful bulk route.
type bulkResult struct {
	Count int `json:"count"`
}

// bulkSelection is the selection field every bulk body carries. Embed it in
// an operation's body struct so decodeBulkBody can read it.
type bulkSelection struct {
	Selection json.RawMessage `json:"selection"`
	// target is set by a link or unlink once its body names one, for
	// serveBulk to put in traffic.changed.
	target *domain.LinkTarget
}

func (b *bulkSelection) rawSelection() *bulkSelection { return b }

// bulkBody is a decoded bulk body: an operation struct embedding
// bulkSelection.
type bulkBody interface {
	rawSelection() *bulkSelection
}

// decodeBulkBody decodes r's body strictly into body and parses its
// selection. A malformed body, an unknown field, or a missing selection
// returns errInvalidBulkRequest; an invalid selection wraps
// domain.ErrInvalidSelection.
func decodeBulkBody(r *http.Request, body bulkBody) (domain.Selection, error) {
	if r.Body == nil || !decodeStrictJSON(r.Body, body) {
		return domain.Selection{}, errInvalidBulkRequest
	}
	raw := body.rawSelection().Selection
	if raw == nil {
		return domain.Selection{}, errInvalidBulkRequest
	}
	var sel domain.Selection
	if err := json.Unmarshal(raw, &sel); err != nil {
		return domain.Selection{}, err
	}
	return sel, nil
}

// decodeStrictJSON decodes exactly one JSON value from body into v. It
// reports false for malformed JSON, an unknown struct field, or anything
// after the value.
func decodeStrictJSON(body io.Reader, v any) bool {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return false
	}
	return errors.Is(decoder.Decode(&struct{}{}), io.EOF)
}

// serveBulk runs one bulk operation: it decodes r into body, calls apply with
// the traffic repository and the selection, writes {"count": n}, and
// publishes one traffic.changed event with change. apply may return
// errInvalidBulkRequest for operation fields it rejects. Failures are written as
// JSON errors and publish nothing: a bad body or selection or query is 400,
// a missing target is 404, and a selection holding a pending launch's pair
// is 409 launch_pending. It reports whether the operation ran.
func serveBulk(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, events *eventBroadcaster, change bulkChange, body bulkBody, apply func(repo domain.TrafficRepository, sel domain.Selection) (int, error)) bool {
	sel, err := decodeBulkBody(r, body)
	if err != nil {
		writeBulkError(w, r, err)
		return false
	}
	repo, err := proxy.GetTrafficRepo()
	if err != nil {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
		return false
	}
	count, err := apply(repo, sel)
	if err != nil {
		writeBulkError(w, r, err)
		return false
	}
	event := trafficChanged{Change: change, Count: count, Selection: body.rawSelection().Selection}
	if target := body.rawSelection().target; target != nil {
		event.Target = &trafficChangeTarget{Kind: target.Kind.String(), ID: target.ID}
	}
	events.publish("traffic.changed", event)
	writeJSON(w, r, http.StatusOK, bulkResult{Count: count})
	return true
}

// writeBulkError writes the response for a failed bulk operation.
func writeBulkError(w http.ResponseWriter, r *http.Request, err error) {
	var queryErr *domain.QueryError
	var incomplete *domain.SelectionIncompleteError
	var pending *domain.LaunchPendingError
	switch {
	case errors.As(err, &pending):
		writeLaunchPending(w, r, pending)
	case errors.As(err, &incomplete):
		writeJSON(w, r, http.StatusConflict, selectionIncomplete{Error: "selection_incomplete", Message: incomplete.Error(), Jobs: incomplete.Jobs})
	case errors.Is(err, errInvalidBulkRequest):
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_bulk_request"})
	case errors.Is(err, domain.ErrEmptyNote), errors.Is(err, domain.ErrInvalidHighlight):
		writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_bulk_request", Message: err.Error()})
	case errors.Is(err, domain.ErrInvalidSelection):
		writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_selection", Message: err.Error()})
	case errors.As(err, &queryErr):
		writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_query", Message: queryErr.Message, Position: queryErr.Position})
	case errors.Is(err, domain.ErrInvalidMetadataKey):
		writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_metadata_key", Message: err.Error()})
	case errors.Is(err, domain.ErrLinkTargetNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
	default:
		writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
	}
}

// launchPending is the 409 body of an operation refused because it would
// take a pending launch's pair out of its launchpad, delete that pair, or
// delete the launchpad a launch is pending from (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md). RequestIDs are
// the pending launches' pair ids.
type launchPending struct {
	Error      string      `json:"error"`
	Message    string      `json:"message"`
	RequestIDs []uuid.UUID `json:"request_ids"`
}

// writeLaunchPending writes the 409 launch_pending response for err.
func writeLaunchPending(w http.ResponseWriter, r *http.Request, err *domain.LaunchPendingError) {
	writeJSON(w, r, http.StatusConflict, launchPending{Error: "launch_pending", Message: err.Error(), RequestIDs: err.IDs})
}

// selectionIncomplete is the 409 body of a bulk operation that refused a
// query selection because a background job its query depends on has not
// finished. Jobs names those jobs; GET /jobs shows their progress.
type selectionIncomplete struct {
	Error   string           `json:"error"`
	Message string           `json:"message"`
	Jobs    []domain.JobName `json:"jobs"`
}

// bulkLinkBody is the body of POST /traffic/bulk/link and /unlink: a
// selection and exactly one target id.
type bulkLinkBody struct {
	bulkSelection
	LaunchpadID *uuid.UUID `json:"launchpad_id"`
	FindingID   *uuid.UUID `json:"finding_id"`
	TestCaseID  *uuid.UUID `json:"test_case_id"`
}

// linkTarget returns the one target the body names, or errInvalidBulkRequest.
func (b *bulkLinkBody) linkTarget() (domain.LinkTarget, error) {
	var targets []domain.LinkTarget
	for kind, id := range map[domain.LinkKind]*uuid.UUID{
		domain.LinkLaunchpad: b.LaunchpadID,
		domain.LinkFinding:   b.FindingID,
		domain.LinkTestCase:  b.TestCaseID,
	} {
		if id != nil {
			targets = append(targets, domain.LinkTarget{Kind: kind, ID: *id})
		}
	}
	if len(targets) != 1 {
		return domain.LinkTarget{}, errInvalidBulkRequest
	}
	return targets[0], nil
}

// bulkHighlightBody is the body of POST /traffic/bulk/highlight: a selection
// and a highlight from 1 to 8, or null to clear it. The highlight key is
// required, so it is kept raw to tell null from absent.
type bulkHighlightBody struct {
	bulkSelection
	Highlight json.RawMessage `json:"highlight"`
}

// apply sets or clears the body's highlight on sel. The repository checks
// the highlight's range, so an out-of-range one returns
// domain.ErrInvalidHighlight with a message.
func (b *bulkHighlightBody) apply(repo domain.TrafficRepository, sel domain.Selection) (int, error) {
	if b.Highlight == nil {
		return 0, errInvalidBulkRequest
	}
	if string(b.Highlight) == "null" {
		return repo.ClearHighlight(sel)
	}
	var h int
	if err := json.Unmarshal(b.Highlight, &h); err != nil {
		return 0, errInvalidBulkRequest
	}
	return repo.SetHighlight(sel, h)
}

// bulkMetadataBody is the body of POST /traffic/bulk/metadata: a selection,
// a dotted key, and either a JSON value to set or clear: true.
type bulkMetadataBody struct {
	bulkSelection
	Key   *string         `json:"key"`
	Value json.RawMessage `json:"value"` // a JSON null arrives as "null", not nil
	Clear bool            `json:"clear"`
}

// apply sets or clears the body's key on sel. A missing key, both or neither
// of value and clear, or clear: false without a value returns
// errInvalidBulkRequest.
func (b *bulkMetadataBody) apply(repo domain.TrafficRepository, sel domain.Selection) (int, error) {
	if b.Key == nil || b.Clear == (b.Value != nil) {
		return 0, errInvalidBulkRequest
	}
	if b.Clear {
		return repo.ClearMetadataKey(sel, *b.Key)
	}
	return repo.SetMetadataKey(sel, *b.Key, b.Value)
}

// selectionInput is a domain.Selection as a tool takes it.
type selectionInput struct {
	IDs             []uuid.UUID            `json:"ids,omitempty" jsonschema:"ids of the pairs, 1 to 100,000; give either ids or query, not both. Ids that do not exist are ignored"`
	Query           *string                `json:"query,omitempty" jsonschema:"select every pair that matches this AIP-160 query, as traffic_list takes it; needs as_of. An empty query matches every pair"`
	AsOf            *uuid.UUID             `json:"as_of,omitempty" jsonschema:"only with query: leave out pairs with an id above this one; pass the as_of of the traffic_list page you looked at"`
	Exclusion       []string               `json:"exclusion,omitempty" jsonschema:"only with query: content types to leave out, each exact (text/html) or a whole major type (image/*)"`
	SourceExclusion []domain.TrafficSource `json:"source_exclusion,omitempty" jsonschema:"only with query: sources to leave out by how the pair was sent: armory (an Armory run), launchpad (a launch) and rig (a rig or Workshop RequestBuilder); pass what you passed traffic_list as exclude_source"`
}

// bulkSelectionInput is embedded in the input of every bulk tool.
type bulkSelectionInput struct {
	Selection selectionInput `json:"selection" jsonschema:"the pairs to change: either {ids}, or {query, as_of}"`
}

// bulkSelectionNote ends the description of every bulk tool.
const bulkSelectionNote = "\n" + `Select the pairs with selection.ids, or with selection.query and as_of; check a query with traffic_count and the same as_of first. ` +
	`count is how many pairs changed, not how many were selected. selection_incomplete means a background job the query depends on has not finished, so it could miss pairs; try again later or select by ids.`

// bulkDeleteInput is the body of POST /traffic/bulk/delete.
type bulkDeleteInput struct {
	bulkSelectionInput
	requiredProjectToken
}

var _ = declareTool(routeTool[bulkDeleteInput, bulkResult](toolSpec{
	name:   "traffic_bulk_delete",
	route:  "POST /traffic/bulk/delete",
	effect: toolDestroys,
	description: `Delete captured traffic for good: request/response pairs and everything they own, which is notes, highlights, WebSocket connections and messages, proxy logs, and links to launchpads, findings, test cases and Armory runs. ` +
		`It cannot be undone and does not ask first. Pairs that are evidence for a finding are deleted too, so leave those out with q AND NOT finding:*. ` +
		`launch_pending means a selected pair is a launch that has not finished, and nothing was deleted.` + bulkSelectionNote,
}))

// bulkHighlightInput is the body of POST /traffic/bulk/highlight.
type bulkHighlightInput struct {
	bulkSelectionInput
	Highlight *int `json:"highlight" jsonschema:"highlight color from 1 to 8, or null to clear it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[bulkHighlightInput, bulkResult](toolSpec{
	name:   "traffic_bulk_highlight",
	route:  "POST /traffic/bulk/highlight",
	effect: toolDestroys,
	description: `Highlight (color, mark) captured pairs so they stand out in the traffic list, or clear their highlight. Use it for one pair or many. ` +
		`It replaces the highlight a pair already has.` + bulkSelectionNote,
}))

// bulkLinkInput is the body of POST /traffic/bulk/link and /unlink.
type bulkLinkInput struct {
	bulkSelectionInput
	LaunchpadID *uuid.UUID `json:"launchpad_id,omitempty" jsonschema:"id of the launchpad, from launchpad_list"`
	FindingID   *uuid.UUID `json:"finding_id,omitempty" jsonschema:"id of the finding, from finding_list"`
	TestCaseID  *uuid.UUID `json:"test_case_id,omitempty" jsonschema:"id of the test case, from test_case_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[bulkLinkInput, bulkResult](toolSpec{
	name:   "traffic_bulk_link",
	route:  "POST /traffic/bulk/link",
	effect: toolChanges,
	description: `Link many captured pairs at once to a launchpad, or to a finding or test case as evidence. ` +
		`Give exactly one of launchpad_id, finding_id and test_case_id, or it fails with invalid_bulk_request. Pairs already linked are left as they are and not counted.` + bulkSelectionNote,
}))

var _ = declareTool(routeTool[bulkLinkInput, bulkResult](toolSpec{
	name:   "traffic_bulk_unlink",
	route:  "POST /traffic/bulk/unlink",
	effect: toolDestroys,
	description: `Unlink many captured pairs at once from a launchpad, finding or test case. The pairs stay in the project. ` +
		`Give exactly one of launchpad_id, finding_id and test_case_id, or it fails with invalid_bulk_request. ` +
		`launch_pending means a selected pair is a launch of that launchpad that has not finished, and nothing was unlinked.` + bulkSelectionNote,
}))

// bulkMetadataInput is the body of POST /traffic/bulk/metadata.
type bulkMetadataInput struct {
	bulkSelectionInput
	Key   string          `json:"key" jsonschema:"dotted path of the key, such as triage.state"`
	Value json.RawMessage `json:"value,omitempty" jsonschema:"any JSON value to set, null included; give either value or clear"`
	Clear bool            `json:"clear,omitempty" jsonschema:"true removes the key; give either value or clear"`
	requiredProjectToken
}

var _ = declareTool(routeTool[bulkMetadataInput, bulkResult](toolSpec{
	name:   "traffic_bulk_metadata",
	route:  "POST /traffic/bulk/metadata",
	effect: toolDestroys,
	description: `Set or remove one metadata key on captured pairs, one or many, and leave the rest of their metadata alone. ` +
		`Use it to tag or triage traffic; find the pairs again with traffic_list and q metadata.triage.state = "seen". ` +
		`The value replaces whatever is at that path. has_note is written only by Marasi and is refused.` + bulkSelectionNote,
}))

func addTrafficBulkRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("POST /traffic/bulk/metadata", func(w http.ResponseWriter, r *http.Request) {
		var body bulkMetadataBody
		serveBulk(w, r, proxy, events, changeMetadata, &body, body.apply)
	})
	addTrafficBulkNoteRoute(mux, proxy, events)
	mux.HandleFunc("POST /traffic/bulk/highlight", func(w http.ResponseWriter, r *http.Request) {
		var body bulkHighlightBody
		serveBulk(w, r, proxy, events, changeHighlight, &body, body.apply)
	})
	mux.HandleFunc("POST /traffic/bulk/delete", func(w http.ResponseWriter, r *http.Request) {
		// Deleted pairs leave the sitemap counts, so clients re-read the
		// nodes they have expanded.
		deleteTraffic := func(_ domain.TrafficRepository, sel domain.Selection) (int, error) { return proxy.DeleteTraffic(sel) }
		if serveBulk(w, r, proxy, events, changeDelete, &bulkSelection{}, deleteTraffic) {
			events.publishSitemapChanged("delete")
		}
	})
	// Delete and unlink go through the proxy, which refuses to take a
	// pending launch's pair out of its launchpad (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
	unlinkTraffic := func(_ domain.TrafficRepository, sel domain.Selection, target domain.LinkTarget) (int, error) {
		return proxy.UnlinkTraffic(sel, target)
	}
	for change, run := range map[bulkChange]func(domain.TrafficRepository, domain.Selection, domain.LinkTarget) (int, error){
		changeLink:   domain.TrafficRepository.LinkTraffic,
		changeUnlink: unlinkTraffic,
	} {
		mux.HandleFunc("POST /traffic/bulk/"+string(change), func(w http.ResponseWriter, r *http.Request) {
			var body bulkLinkBody
			serveBulk(w, r, proxy, events, change, &body, func(repo domain.TrafficRepository, sel domain.Selection) (int, error) {
				target, err := body.linkTarget()
				if err != nil {
					return 0, err
				}
				body.target = &target
				return run(repo, sel, target)
			})
		})
	}
}
