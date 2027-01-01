package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

var errInvalidMetadataRequest = errors.New("invalid metadata request")

// trafficPage is the GET /traffic response body. Items are the page in
// reverse display order, so oldest first under the default requested_at
// desc sort. NextCursor continues along the display order (toward older
// pairs by default) and PrevCursor back against it; each is null at its end. AsOf is the newest pair id the
// page could include; clients pass it back on every later page of the same
// results.
type trafficPage struct {
	Items      []trafficSummary `json:"items"`
	NextCursor *string          `json:"next_cursor"`
	PrevCursor *string          `json:"prev_cursor"`
	AsOf       *uuid.UUID       `json:"as_of"`
	Index      trafficIndex     `json:"index"`
	// Sitemap is set when the query has a sitemap condition.
	Sitemap *jobCompleteness `json:"sitemap,omitempty"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
}

// trafficCount is the GET /traffic/count response body. Count is exact up to
// 100,000; above it, Count is 100,000 and Capped is true.
type trafficCount struct {
	Count  int          `json:"count"`
	Capped bool         `json:"capped"`
	Index  trafficIndex `json:"index"`
	// Sitemap is set when the query has a sitemap condition.
	Sitemap *jobCompleteness `json:"sitemap,omitempty"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
	// MatchedIn holds one count per requested matched_in group, in request
	// order. It is left out when no group was requested or when the query
	// has no positive content or cross-source condition.
	MatchedIn []trafficMatchedInCount `json:"matched_in,omitempty"`
}

// trafficMatchedInCount counts the matching pairs whose matched_in names a
// source of Sources, under the same cap as the count itself.
type trafficMatchedInCount struct {
	Sources []string `json:"sources"`
	Count   int      `json:"count"`
	Capped  bool     `json:"capped"`
}

// trafficFieldCounts is the GET /traffic/count/by-field response body.
// Items hold every value of the field, uncapped, most pairs first; a pair
// with no value counts under "". AsOf is the newest pair id the counts could
// include, null when there is no pair.
type trafficFieldCounts struct {
	Items []trafficFieldCount `json:"items"`
	AsOf  *uuid.UUID          `json:"as_of"`
	Index trafficIndex        `json:"index"`
	// Sitemap is set when the query has a sitemap condition.
	Sitemap *jobCompleteness `json:"sitemap,omitempty"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
}

// trafficFieldCount is one value of the counted field and its pairs.
type trafficFieldCount struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// trafficPathCounts is the GET /traffic/count/by-path response body. Items
// hold every origin and path, uncapped, most pairs first. AsOf is the newest
// pair id the counts could include, null when there is no pair.
type trafficPathCounts struct {
	Items []trafficPathCount `json:"items"`
	AsOf  *uuid.UUID         `json:"as_of"`
	Index trafficIndex       `json:"index"`
	// Sitemap is set when the query has a sitemap condition.
	Sitemap *jobCompleteness `json:"sitemap,omitempty"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
}

// trafficPathCount is one origin and path, without its query, and its pairs.
type trafficPathCount struct {
	Origin string `json:"origin"`
	Path   string `json:"path"`
	Count  int    `json:"count"`
}

// trafficList is the body of a traffic list paged by UUID, such as an
// Armory run's traffic.
type trafficList struct {
	Items      []trafficSummary `json:"items"`
	NextCursor *uuid.UUID       `json:"next_cursor"` // oldest item id when an older page exists
	Index      *trafficIndex    `json:"index,omitempty"`
}

// trafficIndex reports the state of the traffic index (docs/adr/2026-10-09-traffic-index-builds-in-the-background.md).
type trafficIndex struct {
	// Complete is false while the background build is still indexing pairs.
	// Text conditions in a query can miss pairs until it is true.
	Complete bool `json:"complete"`
}

// searchComplete reports whether every search index job in complete had
// finished, which is when text conditions can miss no pair. Completeness
// that names no search index job is incomplete.
func searchComplete(complete map[domain.JobName]bool) bool {
	_, found := complete[domain.JobTrafficIndex]
	for _, name := range domain.SearchIndexJobs {
		if done, ok := complete[name]; ok && !done {
			return false
		}
	}
	return found
}

// jobCompletenessOf returns job's completeness when complete names it, and
// nil otherwise. A read names the sitemap job when its query has a sitemap
// condition, and the traffic_source job when it leaves out a source.
func jobCompletenessOf(complete map[domain.JobName]bool, job domain.JobName) *jobCompleteness {
	done, ok := complete[job]
	if !ok {
		return nil
	}
	return &jobCompleteness{Complete: done}
}

// jobCompleteness reports whether a background job a read depends on had
// finished. While the sitemap job runs, pairs it has not reached are missing
// from the sitemap's counts and from sitemap query conditions. While the
// traffic_source job runs, a source exclusion does not leave out the pairs it
// has not reached.
type jobCompleteness struct {
	Complete bool `json:"complete"`
}

// sitemapPage is the body of GET /traffic/sitemap.
type sitemapPage struct {
	Items      []domain.SitemapChild `json:"items"`
	NextCursor *string               `json:"next_cursor"`
	Sitemap    jobCompleteness       `json:"sitemap"`
	// Index is set in query mode when the query has a text term.
	Index *trafficIndex `json:"index,omitempty"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
}

// sitemapLevelsRequest is the body of POST /traffic/sitemap/levels.
type sitemapLevelsRequest struct {
	Nodes           []string            `json:"nodes"`
	Scope           domain.SitemapScope `json:"scope"`
	Exclusion       []string            `json:"exclusion"`
	SourceExclusion []string            `json:"source_exclusion"`
	Selection       *struct {
		Query           string     `json:"query"`
		Exclusion       []string   `json:"exclusion"`
		SourceExclusion []string   `json:"source_exclusion"`
		AsOf            *uuid.UUID `json:"as_of"`
	} `json:"selection"`
	Cursors map[string]string `json:"cursors"`
	Limit   *int              `json:"limit"`
}

// sitemapLevelsPage is the response of POST /traffic/sitemap/levels.
type sitemapLevelsPage struct {
	Levels  []sitemapLevel  `json:"levels"`
	Sitemap jobCompleteness `json:"sitemap"`
	// Index is set when the selection has a text term.
	Index *trafficIndex `json:"index,omitempty"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
}

// sitemapLevel is one node's page in a sitemapLevelsPage.
type sitemapLevel struct {
	Node       string                     `json:"node"`
	Items      []domain.SitemapLevelChild `json:"items"`
	NextCursor *string                    `json:"next_cursor"`
	Missing    bool                       `json:"missing"`
}

// decodeSitemapLevelsQuery reads a POST /traffic/sitemap/levels body. It
// reports false for malformed JSON, an unknown field, a selection without
// as_of, or a limit outside 1 to domain.MaxSitemapPage. The limit defaults
// to 100, as GET /traffic/sitemap's does.
func decodeSitemapLevelsQuery(r *http.Request) (domain.SitemapLevelsQuery, bool) {
	var body sitemapLevelsRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return domain.SitemapLevelsQuery{}, false
	}
	q := domain.SitemapLevelsQuery{Nodes: body.Nodes, Scope: body.Scope, Exclusion: body.Exclusion, SourceExclusion: body.SourceExclusion, Cursors: body.Cursors, Limit: 100}
	if body.Limit != nil {
		if *body.Limit < 1 || *body.Limit > domain.MaxSitemapPage {
			return domain.SitemapLevelsQuery{}, false
		}
		q.Limit = *body.Limit
	}
	if body.Selection != nil {
		if body.Selection.AsOf == nil {
			return domain.SitemapLevelsQuery{}, false
		}
		q.Selection = &domain.SelectionQuery{Text: body.Selection.Query, Exclusion: body.Selection.Exclusion, SourceExclusion: body.Selection.SourceExclusion, AsOf: *body.Selection.AsOf}
	}
	return q, true
}

// contentTypeCounts is the body of GET /traffic/content-types.
type contentTypeCounts struct {
	Items   []contentTypeCount `json:"items"`
	Sitemap jobCompleteness    `json:"sitemap"`
	// Source is set when the read leaves out a source.
	Source *jobCompleteness `json:"source,omitempty"`
}

// contentTypeCount is the number of pairs with one response content type;
// "" when the pair has none.
type contentTypeCount struct {
	ContentType string `json:"content_type"`
	Count       int    `json:"count"`
}

// trafficSummary is one request/response pair in a traffic list page.
type trafficSummary struct {
	ID          uuid.UUID      `json:"id"`           // request UUID
	Number      int64          `json:"number"`       // pair number in capture order (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md)
	Scheme      string         `json:"scheme"`       // http or https
	Method      string         `json:"method"`       // HTTP method
	Host        string         `json:"host"`         // request host
	Path        string         `json:"path"`         // path including query
	Status      string         `json:"status"`       // HTTP status text
	StatusCode  int            `json:"status_code"`  // HTTP status code
	ContentType string         `json:"content_type"` // response content type
	Length      string         `json:"length"`       // content length
	Metadata    map[string]any `json:"metadata"`     // request metadata
	RequestedAt time.Time      `json:"requested_at"` // when the request was made
	RespondedAt *time.Time     `json:"responded_at"` // when the response arrived; nil if none
	Highlight   *int           `json:"highlight"`    // highlight from 1 to 8; nil if none
	// UpstreamProxy is the route that carried the pair, as in
	// trafficDetail.
	UpstreamProxy *trafficRoute `json:"upstream_proxy"`
	// ClientProtocol and OriginProtocol are as in trafficDetail.
	ClientProtocol string `json:"client_protocol"`
	OriginProtocol string `json:"origin_protocol"`
	// Streamed is as in trafficDetail.
	Streamed *streamedState `json:"streamed"`
	// GRPCStatus is as in trafficDetail.
	GRPCStatus *int `json:"grpc_status,omitempty"`
	// IndexCut is as in trafficDetail.
	IndexCut trafficIndexCut `json:"index_cut"`
	// MatchedIn names the canonical sources that matched a positive content or
	// cross-source condition in the query; omitted when the query had none.
	MatchedIn []string `json:"matched_in,omitempty"`
}

// trafficDetail is the GET /traffic/{id} response body.
type trafficDetail struct {
	ID        uuid.UUID       `json:"id"`        // request UUID
	Number    int64           `json:"number"`    // pair number in capture order (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md)
	Note      string          `json:"note"`      // user note, empty if none
	Metadata  map[string]any  `json:"metadata"`  // combined metadata
	Highlight *int            `json:"highlight"` // highlight from 1 to 8; nil if none
	Request   trafficRequest  `json:"request"`   // captured request
	Response  trafficResponse `json:"response"`  // captured response; StatusCode is -1 if none yet
	// UpstreamProxy is the route that carried the pair, written with its
	// response. It is null before the response or for a pair captured
	// before route snapshots existed.
	UpstreamProxy *trafficRoute `json:"upstream_proxy"`
	// ClientProtocol and OriginProtocol are the pair's protocol on each
	// leg (GLOSSARY Protocol), "http/1.1" or "h2". They differ only when
	// Marasi translated the pair between versions.
	ClientProtocol string `json:"client_protocol"`
	OriginProtocol string `json:"origin_protocol"`
	// Streamed is the pair's streamed state when it is a streamed pair
	// (GLOSSARY), null otherwise. It is set from the moment the pair's
	// head is stored, while the pair is live, and read-only.
	Streamed *streamedState `json:"streamed"`
	// GRPCStatus is the grpc-status a gRPC pair's response ended with,
	// from its trailers or a trailers-only head. It is left out for a
	// pair that is not gRPC, and for pairs stored before it was recorded.
	GRPCStatus *int `json:"grpc_status,omitempty"`
	// IndexCut reports which of the pair's bodies text search reads only
	// in part.
	IndexCut trafficIndexCut `json:"index_cut"`
}

// trafficIndexCut reports which of a pair's bodies the search index holds
// cut to its first 256 KB of text (docs/adr/2026-12-01-indexed-body-text-is-capped.md).
// Text and regex search do not find text past the cut. Both are false for a
// pair not yet indexed.
type trafficIndexCut struct {
	RequestBody  bool `json:"request_body"`
	ResponseBody bool `json:"response_body"`
}

// trafficIndexCutFromDomain maps a pair's index cut to its response form.
func trafficIndexCutFromDomain(cut domain.IndexCut) trafficIndexCut {
	return trafficIndexCut{RequestBody: cut.RequestBody, ResponseBody: cut.ResponseBody}
}

// streamedState is a streamed pair's message framing per streamed
// direction, and each direction's ending once the pair ended. A direction
// is null when it is not streamed, or not yet known to be: a response
// direction is known once its head is admitted.
type streamedState struct {
	Request  *streamedDirectionState `json:"request"`
	Response *streamedDirectionState `json:"response"`
}

// streamedDirectionState is one streamed direction of a streamedState.
type streamedDirectionState struct {
	// Framing is grpc, grpc-web, connect, sse or ndjson.
	Framing string `json:"framing"`
	// Ending is complete, cancelled, reset or cut short once the pair
	// ended, as in metadata.streamed; null while the pair is live, or for
	// a pair whose instance stopped before it ended.
	Ending *string `json:"ending"`
}

// streamedStateFromDomain returns state's JSON shape, nil for a pair that is
// not streamed.
func streamedStateFromDomain(state *domain.StreamedState) *streamedState {
	if state == nil || (state.Request == nil && state.Response == nil) {
		return nil
	}
	direction := func(d *domain.StreamedDirectionState) *streamedDirectionState {
		if d == nil {
			return nil
		}
		out := &streamedDirectionState{Framing: d.Framing}
		if d.Ending != "" {
			ending := d.Ending
			out.Ending = &ending
		}
		return out
	}
	return &streamedState{Request: direction(state.Request), Response: direction(state.Response)}
}

// streamedStateFromFramings is the streamed state of a live pair whose
// directions have framings, nil when there are none.
func streamedStateFromFramings(framings map[string]string) *streamedState {
	var state domain.StreamedState
	for name, framing := range framings {
		d := &domain.StreamedDirectionState{Framing: framing}
		switch name {
		case domain.StreamDirectionRequest:
			state.Request = d
		case domain.StreamDirectionResponse:
			state.Response = d
		}
	}
	return streamedStateFromDomain(&state)
}

// joinedRequest is the GET /traffic/{id}/request/joined response body.
type joinedRequest struct {
	ID uuid.UUID `json:"id"`
	// Raw is the request head and body, ready to launch.
	Raw []byte `json:"raw"`
	// Streamed reports that the body was joined from the request's
	// stream messages; false leaves raw as stored.
	Streamed bool `json:"streamed"`
	// Messages is how many request messages the body joins; Omitted how
	// many stored ones it leaves out (dropped, too large, cut short or not
	// decoded).
	Messages int `json:"messages"`
	Omitted  int `json:"omitted"`
	// Framing is the framing a message-form raw is launched with, set
	// only when the request asked for a form and raw is a message-form
	// body.
	Framing stream.Framing `json:"framing,omitempty"`
}

// trafficRoute is a pair's route snapshot: the upstream proxy that carried
// it, or tried to, by name and address without credentials. Direct is an
// empty name and address. It is read-only and never part of metadata.
type trafficRoute struct {
	Name    string `json:"name"`    // upstream proxy name, "" for direct
	Address string `json:"address"` // scheme://host:port, "" for direct
}

// trafficRouteFromDomain returns route's JSON shape, or nil when the pair
// has no snapshot.
func trafficRouteFromDomain(route *domain.RouteSnapshot) *trafficRoute {
	if route == nil {
		return nil
	}
	return &trafficRoute{Name: route.Name, Address: route.Address}
}

// trafficRequest is the request half of a traffic detail.
type trafficRequest struct {
	Scheme      string    `json:"scheme"`       // http or https
	Method      string    `json:"method"`       // HTTP method
	Host        string    `json:"host"`         // request host
	Path        string    `json:"path"`         // path including query
	Raw         []byte    `json:"raw"`          // complete raw HTTP request
	RequestedAt time.Time `json:"requested_at"` // when the request was made
}

// trafficResponse is the response half of a traffic detail.
type trafficResponse struct {
	Status      string     `json:"status"`       // HTTP status text
	StatusCode  int        `json:"status_code"`  // HTTP status code; -1 if none yet
	ContentType string     `json:"content_type"` // response content type
	Length      string     `json:"length"`       // content length
	Raw         []byte     `json:"raw"`          // complete raw HTTP response
	RespondedAt *time.Time `json:"responded_at"` // when the response arrived; nil if none
}

// trafficListInput is the query of GET /traffic.
type trafficListInput struct {
	Query         string                 `json:"q,omitempty" jsonschema:"AIP-160 query; leave out for all traffic"`
	Exclude       []string               `json:"exclude,omitempty" jsonschema:"content types to hide, each exact (text/html) or a whole major type (image/*)"`
	ExcludeSource []domain.TrafficSource `json:"exclude_source,omitempty" jsonschema:"sources to leave out by how the pair was sent: armory (an Armory run), launchpad (a launch) and rig (a rig or Workshop RequestBuilder)"`
	OrderBy       string                 `json:"order_by,omitempty" jsonschema:"one field, then optionally desc, such as 'length desc'; default 'requested_at desc', the newest first"`
	Limit         int                    `json:"limit,omitempty" jsonschema:"pairs per page, 1 to 500; default 200"`
	Cursor        string                 `json:"cursor,omitempty" jsonschema:"next_cursor or prev_cursor of an earlier page"`
	Direction     string                 `json:"direction,omitempty" enum:"forward,backward" jsonschema:"which way to go from cursor: forward with next_cursor (default), backward with prev_cursor"`
	AsOf          string                 `json:"as_of,omitempty" jsonschema:"as_of of the first page; pass it on every later page so new traffic does not shift the results"`
	optionalProjectToken
}

var _ = typeSchema[domain.TrafficSource](enumSchema(domain.SourceArmory, domain.SourceLaunchpad, domain.SourceRig))

var _ = declareTool(routeTool[trafficListInput, trafficPage](toolSpec{
	name:       "traffic_list",
	route:      "GET /traffic",
	effect:     toolReads,
	alwaysLoad: true,
	description: `Search and list captured HTTP traffic: request/response pairs with method, host, path, status and size, but no headers or bodies; read those with traffic_get. ` +
		"Narrow it with q, for example:\n" +
		`host = "*.example.com" AND status_code >= 400` + "\n" +
		`method = "POST" AND path = "/api/*"` + "\n" +
		`response_body:"token" OR request_head:"authorization"` + "\n" +
		`regex(path, "^/v\\d+/users/")` + "\n" +
		`= matches a whole value with * at either end, and : searches text, for terms of at least 3 characters. OR binds tighter than AND. ` +
		`A page holds its pairs in reverse display order, so by default the newest is last. For the next page pass next_cursor as cursor, with the same q, exclude, exclude_source and order_by and the first page's as_of. ` +
		`While index.complete is false, text conditions can miss pairs. While source.complete is false, exclude_source can leave older pairs in.`,
}))

// trafficGetInput is the path and query of GET /traffic/{id}.
type trafficGetInput struct {
	ID  uuid.UUID `json:"id" jsonschema:"id of the pair, from traffic_list"`
	Raw *bool     `json:"raw,omitempty" jsonschema:"false leaves out the raw request and response, which can be large; default true"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficGetInput, trafficDetail](toolSpec{
	name:       "traffic_get",
	route:      "GET /traffic/{id}",
	effect:     toolReads,
	alwaysLoad: true,
	description: `Read one captured HTTP request and response in full: headers, bodies, note, metadata and highlight. ` +
		`request.raw and response.raw are base64 of the whole HTTP message, start line and headers included; decode them to read or edit it. ` +
		`response.status_code is -1 while there is no response. A streamed pair, such as a gRPC call, keeps its messages apart from the raw body, so streamed is not null and the body is empty.`,
}))

// trafficCountInput is the query of GET /traffic/count.
type trafficCountInput struct {
	Query         string                 `json:"q,omitempty" jsonschema:"AIP-160 query, as traffic_list takes it; leave out for all traffic"`
	Exclude       []string               `json:"exclude,omitempty" jsonschema:"content types to leave out, each exact (text/html) or a whole major type (image/*)"`
	ExcludeSource []domain.TrafficSource `json:"exclude_source,omitempty" jsonschema:"sources to leave out by how the pair was sent: armory (an Armory run), launchpad (a launch) and rig (a rig or Workshop RequestBuilder)"`
	AsOf          string                 `json:"as_of,omitempty" jsonschema:"count only pairs with an id at or below this one, such as a traffic_list page's as_of"`
	After         string                 `json:"after,omitempty" jsonschema:"count only pairs with an id above this one; pass a page's as_of to count what was captured since"`
	MatchedIn     []string               `json:"matched_in,omitempty" jsonschema:"up to 10 groups to count apart, each one or more sources joined with commas, such as 'request_head,request_body'. Sources: finding, metadata, note, request_body, request_head, response_body, response_head, stream_message, test_case, websocket_message"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficCountInput, trafficCount](toolSpec{
	name:   "traffic_count",
	route:  "GET /traffic/count",
	effect: toolReads,
	description: `Count captured traffic: how many request/response pairs match a query, without listing them. ` +
		`The count is exact up to 100,000; above that capped is true. While index.complete is false, text conditions can miss pairs, so 0 proves nothing. ` +
		`With matched_in, the result also counts the pairs whose match was in each group of sources, such as the request or the response; it is missing when the query has no condition that searches text. ` +
		`For totals per status code use traffic_count_by_field, per endpoint traffic_count_by_path, and per content type traffic_types.`,
}))

// trafficCountSelection chooses the pairs a count by field or path covers.
type trafficCountSelection struct {
	Query         string                 `json:"q,omitempty" jsonschema:"AIP-160 query, as traffic_list takes it; leave out for all traffic"`
	Exclude       []string               `json:"exclude,omitempty" jsonschema:"content types to leave out, each exact (text/html) or a whole major type (image/*)"`
	ExcludeSource []domain.TrafficSource `json:"exclude_source,omitempty" jsonschema:"sources to leave out by how the pair was sent: armory (an Armory run), launchpad (a launch) and rig (a rig or Workshop RequestBuilder)"`
	AsOf          string                 `json:"as_of,omitempty" jsonschema:"count only pairs with an id at or below this one; pass back the as_of of an earlier result to count the same pairs again"`
}

// trafficFieldCountInput is the query of GET /traffic/count/by-field.
type trafficFieldCountInput struct {
	Field string `json:"field" enum:"grpc_status,length,status_code" jsonschema:"field to count by: grpc_status, length or status_code"`
	trafficCountSelection
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficFieldCountInput, trafficFieldCounts](toolSpec{
	name:   "traffic_count_by_field",
	route:  "GET /traffic/count/by-field",
	effect: toolReads,
	description: `Count traffic per status code, response length or gRPC status: every value with its number of pairs, most first, with no cap. ` +
		`Use it to spot the odd response out, for example in an Armory run with q metadata.armory_run_id = "<run id>". ` +
		`Values are text. The value "" counts pairs with none, such as one with no response, or one that is not gRPC under grpc_status.`,
}))

// trafficPathCountInput is the query of GET /traffic/count/by-path.
type trafficPathCountInput struct {
	trafficCountSelection
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficPathCountInput, trafficPathCounts](toolSpec{
	name:   "traffic_count_by_path",
	route:  "GET /traffic/count/by-path",
	effect: toolReads,
	description: `Count traffic per endpoint: every origin (scheme://host) and path, without its query string, with its number of pairs, most first. ` +
		`Use it to list the endpoints or gRPC methods that were called. It returns every path with no paging, so narrow it with q on a large project. ` +
		`Paths are kept as sent, so /users/1 and /users/2 count apart; traffic_sitemap groups such ids together.`,
}))

// trafficTypesInput is the input of the tool for GET /traffic/content-types.
type trafficTypesInput struct {
	ExcludeSource []domain.TrafficSource `json:"exclude_source,omitempty" jsonschema:"sources to leave out by how the pair was sent: armory (an Armory run), launchpad (a launch) and rig (a rig or Workshop RequestBuilder)"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficTypesInput, contentTypeCounts](toolSpec{
	name:   "traffic_types",
	route:  "GET /traffic/content-types",
	effect: toolReads,
	description: `List the content types of captured responses, such as application/json, with the number of pairs of each, most first. ` +
		`Use it to choose what to pass as exclude to traffic_list, such as image/*. The type "" counts pairs with none, such as one with no response.`,
}))

// trafficSitemapInput is the query of GET /traffic/sitemap.
type trafficSitemapInput struct {
	Node          string                 `json:"node,omitempty" jsonschema:"name of the node whose children to list, exactly as an earlier result gave it, such as 'https://api.example.com/users/{int}'; leave out for the origins"`
	Query         string                 `json:"q,omitempty" jsonschema:"count only the pairs that match this AIP-160 query, as traffic_list takes it; needs as_of. An empty query matches every pair"`
	AsOf          string                 `json:"as_of,omitempty" jsonschema:"count only pairs with an id at or below this one, such as a traffic_list page's as_of; only with q"`
	Exclude       []string               `json:"exclude,omitempty" jsonschema:"content types to leave out of the counts, each exact (text/html) or a whole major type (image/*)"`
	ExcludeSource []domain.TrafficSource `json:"exclude_source,omitempty" jsonschema:"sources to leave out by how the pair was sent: armory (an Armory run), launchpad (a launch) and rig (a rig or Workshop RequestBuilder)"`
	Limit         int                    `json:"limit,omitempty" jsonschema:"children per page, 1 to 500; default 100"`
	Cursor        string                 `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page, with the same other inputs"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficSitemapInput, sitemapPage](toolSpec{
	name:   "traffic_sitemap",
	route:  "GET /traffic/sitemap",
	effect: toolReads,
	description: `Browse the sitemap of captured traffic, the tree of origins and paths that were visited: list one node's children, most pairs first. ` +
		`Use it to map an application's endpoints. Without node it lists the origins, such as https://api.example.com; pass a child's name back as node to go deeper. ` +
		`Path segments that are numbers, UUIDs or hashes are grouped as {int}, {uuid} and {hash}. ` +
		`pairs and errors count the whole subtree, errors being 5xx responses. bad_request usually means q without as_of, or as_of without q. ` +
		`To read several nodes at once, use traffic_sitemap_levels. While sitemap.complete is false, older pairs can be missing.`,
}))

// sitemapSelectionInput is the selection of a sitemap levels read as a tool
// takes it.
type sitemapSelectionInput struct {
	Query           string                 `json:"query,omitempty" jsonschema:"AIP-160 query, as traffic_list takes it; empty matches every pair"`
	Exclusion       []string               `json:"exclusion,omitempty" jsonschema:"content types to leave out of the matching counts, each exact (text/html) or a whole major type (image/*)"`
	SourceExclusion []domain.TrafficSource `json:"source_exclusion,omitempty" jsonschema:"sources to leave out of the matching counts: armory, launchpad and rig"`
	AsOf            uuid.UUID              `json:"as_of" jsonschema:"match only pairs with an id at or below this one, such as a traffic_list page's as_of"`
}

var _ = typeSchema[domain.SitemapScope](enumSchema(domain.SitemapScopeAll, domain.SitemapScopeMatching))

// trafficSitemapLevelsInput is the body of POST /traffic/sitemap/levels. It
// does not embed sitemapLevelsRequest, whose as_of can be null so that the
// route can tell a missing one, which a tool's schema refuses.
// TestMCPSitemapLevelsInput keeps the fields the same.
type trafficSitemapLevelsInput struct {
	Nodes           []string               `json:"nodes" jsonschema:"1 to 64 names of nodes whose children to list, as an earlier result gave them; an empty string is the list of origins"`
	Scope           domain.SitemapScope    `json:"scope,omitempty" jsonschema:"all (default) lists every child; matching lists only children with pairs that selection matches, and needs selection"`
	Selection       *sitemapSelectionInput `json:"selection,omitempty" jsonschema:"query whose matching pairs to count beside all traffic, in matching and matching_errors"`
	Exclusion       []string               `json:"exclusion,omitempty" jsonschema:"content types to leave out of the all-traffic counts, pairs and errors"`
	SourceExclusion []domain.TrafficSource `json:"source_exclusion,omitempty" jsonschema:"sources to leave out of the all-traffic counts: armory, launchpad and rig"`
	Cursors         map[string]string      `json:"cursors,omitempty" jsonschema:"next_cursor of each level to continue, by node name; keep the same scope"`
	Limit           *int                   `json:"limit,omitempty" jsonschema:"children per level, 1 to 500; default 100"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficSitemapLevelsInput, sitemapLevelsPage](toolSpec{
	name:   "traffic_sitemap_levels",
	route:  "POST /traffic/sitemap/levels",
	effect: toolReads,
	description: `Read several levels of the sitemap in one call: the children of each node in nodes, with counts over all traffic and, with a selection, over the pairs that match a query. ` +
		`Use it instead of repeating traffic_sitemap, or to see which endpoints are in scope: in_scope judges the node's own URL under the scope as it is now, taking a placeholder such as {int} as literal text. ` +
		`Levels come back in the order of nodes. A node that does not exist has missing true and is not an error. matching and matching_errors are null without a selection.`,
}))

// trafficValidateInput is the query of GET /traffic/query.
type trafficValidateInput struct {
	Query         string                 `json:"q,omitempty" jsonschema:"AIP-160 query to check"`
	Scope         string                 `json:"scope,omitempty" enum:"traffic,websocket_message,stream_message" jsonschema:"what the query searches: traffic (default) for traffic_list, websocket_message for websocket_messages, stream_message for stream_messages"`
	Exclude       []string               `json:"exclude,omitempty" jsonschema:"content types to check, as traffic_list takes them; scope traffic only"`
	ExcludeSource []domain.TrafficSource `json:"exclude_source,omitempty" jsonschema:"sources to check, as traffic_list takes them; scope traffic only"`
	OrderBy       string                 `json:"order_by,omitempty" jsonschema:"sort to check, as traffic_list takes it; scope traffic only"`
}

var _ = declareTool(routeTool[trafficValidateInput, struct{}](toolSpec{
	name:   "traffic_validate",
	route:  "GET /traffic/query",
	effect: toolReads,
	description: `Check (validate) a search query for traffic, WebSocket messages or stream messages without running it. ` +
		`A valid query returns an empty object. An invalid one fails with invalid_query, a message, and the position of the problem in q, counted from 1. ` +
		`Use it before a bulk change by query. It checks the syntax and field names, not whether anything matches, and needs no open project.`,
}))

// trafficRequestInput is the path and query of GET /traffic/{id}/request/joined.
type trafficRequestInput struct {
	ID   uuid.UUID `json:"id" jsonschema:"id of the pair, from traffic_list"`
	Form string    `json:"form,omitempty" enum:"named,protoscope" jsonschema:"write a gRPC, gRPC-Web or Connect request as an editable message-form body: named has field names where a protobuf schema matches the method and field numbers otherwise, protoscope always has field numbers; leave out for the bytes as sent"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficRequestInput, joinedRequest](toolSpec{
	name:   "traffic_request",
	route:  "GET /traffic/{id}/request/joined",
	effect: toolReads,
	description: `Get a captured request ready to replay with launchpad_launch, above all a streamed one such as a gRPC call, whose body traffic_get shows as empty. ` +
		`raw is base64 of the whole request, with the pair's request messages joined into the body in their envelopes; any other pair's request comes back as stored. ` +
		"messages is how many were joined, and omitted how many were left out because they were dropped, too large, cut short or not decoded.\n" +
		`To edit protobuf messages, pass form: each message is then text under a separator line. Decode raw, edit it, encode it again, and launch it with the framing this returns, which rebuilds every envelope and length. ` +
		`No framing in the result means the request has no message form, so launch it without one. ` +
		`stream_request_open means the client is still sending; try again once the request ends.`,
}))

// trafficResponseJoinedInput is the path of GET /traffic/{id}/response/joined.
type trafficResponseJoinedInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the pair, from traffic_list"`
	saveToInput
	optionalProjectToken
}

var _ = declareTool(downloadTool[trafficResponseJoinedInput](toolSpec{
	name:  "traffic_response_joined",
	route: "GET /traffic/{id}/response/joined",
	description: `Get a whole server-sent event (SSE, text/event-stream) response as one file: the response head, then every event that reached the client, in order. ` +
		`Use it to read or keep a finished event stream, such as a streamed chat answer, whose body traffic_get shows as empty. Use save_to for a long stream. To search or page through single events, use stream_messages.` + "\n" +
		`The file can be cut off without an error: if reading the stored events fails partway, it ends early and still looks complete. When completeness matters, compare its last events with the last page of stream_messages. ` +
		`Events that were dropped, too large, cut short or not decoded are left out. ` +
		`stream_response_open means the stream has not ended, and response_not_sse that the pair has no event stream.`,
}, "response.http"))

// trafficMetadata is the body of GET and PUT /traffic/{id}/metadata: the
// pair's metadata, a free-form object.
type trafficMetadata map[string]any

// trafficMetadataGetInput is the path of GET /traffic/{id}/metadata.
type trafficMetadataGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the pair, from traffic_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficMetadataGetInput, trafficMetadata](toolSpec{
	name:   "traffic_metadata_get",
	route:  "GET /traffic/{id}/metadata",
	effect: toolReads,
	description: `Read the metadata of a captured pair: the free-form JSON object that Marasi, rigs and clients keep on it, such as launch status or Armory run id. ` +
		`The result is the object itself. traffic_list and traffic_get return it too, so use this to read it again before traffic_metadata_update.`,
}))

// trafficMetadataUpdateInput is the path and body of PUT /traffic/{id}/metadata.
type trafficMetadataUpdateInput struct {
	ID       uuid.UUID      `json:"id" jsonschema:"id of the pair, from traffic_list"`
	Metadata map[string]any `json:"metadata" in:"whole-body" jsonschema:"the whole new metadata object; any key it leaves out is removed"`
	requiredProjectToken
}

var _ = declareTool(routeTool[trafficMetadataUpdateInput, trafficMetadata](toolSpec{
	name:   "traffic_metadata_update",
	route:  "PUT /traffic/{id}/metadata",
	effect: toolDestroys,
	description: `Replace all metadata of a captured pair, and return what was stored. ` +
		`It does not merge: read the object with traffic_metadata_get, change it, and send all of it back, or keys that Marasi wrote, such as launch, are lost. ` +
		`To set or remove one key and keep the rest, use traffic_bulk_metadata, for a single pair too. ` +
		`has_note is set by Marasi, whatever you send. For a remark in your own words, use notes_set.`,
}))

// addTrafficRoutes registers traffic and metadata control routes.
func addTrafficRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /traffic", func(w http.ResponseWriter, r *http.Request) {
		query, ok := parseTrafficQuery(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		page, err := repo.ListTrafficContext(r.Context(), query)
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		slices.Reverse(page.Items)
		body := trafficPage{
			Items:      trafficSummariesFromDomain(page.Items),
			NextCursor: page.NextCursor,
			PrevCursor: page.PrevCursor,
			AsOf:       page.AsOf,
			Index:      trafficIndex{Complete: searchComplete(page.Complete)},
			Sitemap:    jobCompletenessOf(page.Complete, domain.JobSitemap),
			Source:     jobCompletenessOf(page.Complete, domain.JobTrafficSource),
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	mux.HandleFunc("GET /traffic/sitemap", func(w http.ResponseWriter, r *http.Request) {
		sitemapQuery, ok := parseSitemapQuery(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		page, err := repo.ListSitemapChildren(r.Context(), sitemapQuery)
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case errors.Is(err, domain.ErrSitemapNodeNotFound):
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		body := sitemapPage{
			Items:      page.Children,
			NextCursor: page.NextCursor,
			Sitemap:    jobCompleteness{Complete: page.Complete[domain.JobSitemap]},
			Source:     jobCompletenessOf(page.Complete, domain.JobTrafficSource),
		}
		if _, ok := page.Complete[domain.JobTrafficIndex]; ok {
			body.Index = &trafficIndex{Complete: searchComplete(page.Complete)}
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	mux.HandleFunc("POST /traffic/sitemap/levels", func(w http.ResponseWriter, r *http.Request) {
		levelsQuery, ok := decodeSitemapLevelsQuery(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		levels, err := repo.ListSitemapLevels(r.Context(), levelsQuery)
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case errors.Is(err, domain.ErrInvalidSitemapLevels):
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "bad_request", Message: err.Error()})
			return
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		body := sitemapLevelsPage{
			Levels:  make([]sitemapLevel, len(levels.Levels)),
			Sitemap: jobCompleteness{Complete: levels.Complete[domain.JobSitemap]},
			Source:  jobCompletenessOf(levels.Complete, domain.JobTrafficSource),
		}
		for i, level := range levels.Levels {
			for j := range level.Children {
				level.Children[j].InScope = proxy.Scope == nil || proxy.Scope.NodeInScope(level.Children[j].Name)
			}
			body.Levels[i] = sitemapLevel{Node: level.Node, Items: level.Children, NextCursor: level.NextCursor, Missing: level.Missing}
		}
		if _, ok := levels.Complete[domain.JobTrafficIndex]; ok {
			body.Index = &trafficIndex{Complete: searchComplete(levels.Complete)}
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	mux.HandleFunc("GET /traffic/content-types", func(w http.ResponseWriter, r *http.Request) {
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		counts, err := repo.CountContentTypesContext(r.Context(), r.URL.Query()["exclude_source"])
		if r.Context().Err() != nil {
			return // the client went away; nobody reads the answer
		}
		if err != nil {
			writeQueryError(w, r, err)
			return
		}
		body := contentTypeCounts{Items: make([]contentTypeCount, len(counts.Counts)), Sitemap: jobCompleteness{Complete: counts.Complete[domain.JobSitemap]}, Source: jobCompletenessOf(counts.Complete, domain.JobTrafficSource)}
		for i, count := range counts.Counts {
			body.Items[i] = contentTypeCount{ContentType: count.ContentType, Count: count.Count}
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	mux.HandleFunc("GET /traffic/count", func(w http.ResponseWriter, r *http.Request) {
		query, ok := parseTrafficCountQuery(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		count, err := repo.CountTrafficContext(r.Context(), query)
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case errors.Is(err, domain.ErrInvalidMatchedIn):
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_matched_in", Message: err.Error()})
			return
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		body := trafficCount{
			Count:   count.Count,
			Capped:  count.Capped,
			Index:   trafficIndex{Complete: searchComplete(count.Complete)},
			Sitemap: jobCompletenessOf(count.Complete, domain.JobSitemap),
			Source:  jobCompletenessOf(count.Complete, domain.JobTrafficSource),
		}
		for _, group := range count.MatchedIn {
			body.MatchedIn = append(body.MatchedIn, trafficMatchedInCount{Sources: group.Sources, Count: group.Count, Capped: group.Capped})
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	// GET /traffic/count/by-field reads as_of in the same transaction as the
	// counts when the request omits it, so a client can pass the bound back
	// and count the same pairs again (docs/adr/2026-10-14-query-selections-stop-at-as-of.md).
	mux.HandleFunc("GET /traffic/count/by-field", func(w http.ResponseWriter, r *http.Request) {
		query, ok := parseTrafficFieldCountQuery(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		counts, err := repo.CountTrafficByFieldContext(r.Context(), query)
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case errors.Is(err, domain.ErrInvalidCountField):
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_count_field", Message: err.Error()})
			return
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		body := trafficFieldCounts{
			Items:   make([]trafficFieldCount, len(counts.Counts)),
			AsOf:    counts.AsOf,
			Index:   trafficIndex{Complete: searchComplete(counts.Complete)},
			Sitemap: jobCompletenessOf(counts.Complete, domain.JobSitemap),
			Source:  jobCompletenessOf(counts.Complete, domain.JobTrafficSource),
		}
		for i, count := range counts.Counts {
			body.Items[i] = trafficFieldCount{Value: count.Value, Count: count.Count}
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	// GET /traffic/count/by-path counts the matching pairs by origin and
	// by path without its query, the key a protobuf schema matches a gRPC
	// method by (docs/adr/2026-12-05-traffic-counts-count-by-path.md). It
	// reads as_of as GET /traffic/count/by-field does.
	mux.HandleFunc("GET /traffic/count/by-path", func(w http.ResponseWriter, r *http.Request) {
		fieldQuery, ok := parseTrafficFieldCountQuery(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		query := domain.TrafficPathCountQuery{Text: fieldQuery.Text, Exclusion: fieldQuery.Exclusion, SourceExclusion: fieldQuery.SourceExclusion, AsOf: fieldQuery.AsOf}
		counts, err := repo.CountTrafficByPathContext(r.Context(), query)
		switch {
		case r.Context().Err() != nil:
			return // the client went away; nobody reads the answer
		case err != nil:
			writeQueryError(w, r, err)
			return
		}
		body := trafficPathCounts{
			Items:   make([]trafficPathCount, len(counts.Counts)),
			AsOf:    counts.AsOf,
			Index:   trafficIndex{Complete: searchComplete(counts.Complete)},
			Sitemap: jobCompletenessOf(counts.Complete, domain.JobSitemap),
			Source:  jobCompletenessOf(counts.Complete, domain.JobTrafficSource),
		}
		for i, count := range counts.Counts {
			body.Items[i] = trafficPathCount{Origin: count.Origin, Path: count.Path, Count: count.Count}
		}
		writeJSON(w, r, http.StatusOK, body)
	})
	// GET /traffic/query checks q (and exclude/exclude_source/order_by for scope traffic)
	// without running them, so it needs no open project. It returns 204, or the
	// invalid_query body the matching list route would return.
	mux.HandleFunc("GET /traffic/query", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		rawScope := query.Get("scope")
		scope := queryScope(rawScope)
		if scope == "" {
			scope = queryScopeTraffic
		}
		var err error
		switch scope {
		case queryScopeTraffic:
			err = db.ValidateTrafficQuery(query.Get("q"), query["exclude"], query["exclude_source"], query.Get("order_by"))
		case queryScopeWebSocketMessage, queryScopeStreamMessage:
			if query.Has("exclude") || query.Has("exclude_source") || query.Has("order_by") {
				writeJSON(w, r, http.StatusBadRequest, invalidQuery{
					Error:   "bad_request",
					Message: "exclude, exclude_source and order_by are only supported for scope traffic",
				})
				return
			}
			if scope == queryScopeWebSocketMessage {
				err = db.ValidateWebSocketMessageQuery(query.Get("q"))
			} else {
				err = db.ValidateStreamMessageQuery(query.Get("q"))
			}
		default:
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{
				Error:   "bad_request",
				Message: fmt.Sprintf("unknown scope %q; use traffic, websocket_message, or stream_message", rawScope),
			})
			return
		}
		if err != nil {
			writeQueryError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /traffic/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		parts, ok := parsePairParts(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad_request"})
			return
		}
		row, err := repo.GetRequestResponseRow(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, parts.apply(trafficDetailFromRow(row)))
	})
	addTrafficReadRoutes(mux, proxy)
	// GET /traffic/{id}/request/joined is the pair's raw request ready to
	// launch: a streamed pair's request messages joined into its body in
	// their envelopes (marasi.Proxy.JoinedRequest), any other pair's raw
	// request as stored. With ?form=named or ?form=protoscope, a request
	// that can be held in a message-form body is printed as one, unescaped,
	// with the framing to launch it with (JoinedRequest.MessageForm).
	mux.HandleFunc("GET /traffic/{id}/request/joined", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		form, err := parseTextForm(r)
		if err != nil {
			writeTextFormError(w, r, "invalid_traffic_request", err)
			return
		}
		joined, err := proxy.JoinedRequest(id)
		switch {
		case errors.Is(err, marasi.ErrStreamedRequestOpen):
			writeRefusal(w, r, http.StatusConflict, "stream_request_open", "the streamed pair's request direction is still being carried; join it once the request ends")
			return
		case errors.Is(err, domain.ErrPairNotFound), errors.Is(err, marasi.ErrExtensionRepoNotFound):
			// GetTrafficRepo reports no open project as ErrExtensionRepoNotFound.
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		case err != nil:
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		response := joinedRequest{ID: joined.ID, Raw: joined.Raw, Streamed: joined.Streamed, Messages: joined.Messages, Omitted: joined.Omitted}
		if form != "" {
			if body, framing, ok := joined.MessageForm(proxy.ProtoSchemas(), form); ok {
				response.Raw, response.Framing = []byte(body), framing
			}
		}
		writeJSON(w, r, http.StatusOK, response)
	})
	// GET /traffic/{id}/response/joined streams an ended SSE response: the
	// stored response head followed by its forwarded decoded SSE events in
	// stream order (marasi.Proxy.OpenJoinedSSEResponse).
	mux.HandleFunc("GET /traffic/{id}/response/joined", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		joined, err := proxy.OpenJoinedSSEResponse(id)
		switch {
		case errors.Is(err, marasi.ErrStreamedResponseOpen):
			writeRefusal(w, r, http.StatusConflict, "stream_response_open", "the streamed pair's SSE response direction is still being carried; join it once the response ends")
			return
		case errors.Is(err, marasi.ErrResponseNotSSE):
			writeRefusal(w, r, http.StatusNotFound, "response_not_sse", "the pair has no SSE response")
			return
		case errors.Is(err, domain.ErrPairNotFound), errors.Is(err, marasi.ErrExtensionRepoNotFound):
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		case err != nil:
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if _, err := joined.WriteToContext(r.Context(), w); err != nil && r.Context().Err() == nil {
			fmt.Fprintf(os.Stderr, "streaming joined SSE response %s: %v\n", id, err)
		}
	})
	mux.HandleFunc("GET /traffic/{id}/metadata", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		metadata, err := repo.GetMetadata(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, nonNilMetadata(metadata))
	})
	mux.HandleFunc("PUT /traffic/{id}/metadata", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		body, err := decodeMetadataBody(r)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_metadata_request"})
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if _, err := repo.GetMetadata(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		note, noteErr := repo.GetNote(id)
		if noteErr != nil && !errors.Is(noteErr, sql.ErrNoRows) {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		stored := stripManagedMetadata(body)
		if err := repo.UpdateMetadata(stored, id); err != nil {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		wire := overlayMetadata(stored, noteErr == nil && note != "")
		events.publish("metadata.updated", struct {
			ID       uuid.UUID      `json:"id"`
			Metadata map[string]any `json:"metadata"`
		}{ID: id, Metadata: wire})
		writeJSON(w, r, http.StatusOK, wire)
	})
}

// decodeMetadataBody reads one JSON object and rejects extra values.
func decodeMetadataBody(r *http.Request) (map[string]any, error) {
	var body map[string]any
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body == nil {
		return nil, errInvalidMetadataRequest
	}
	return body, nil
}

// queryScope names the AIP-160 query grammar GET /traffic/query validates.
type queryScope string

const (
	queryScopeTraffic          queryScope = "traffic"
	queryScopeWebSocketMessage queryScope = "websocket_message"
	queryScopeStreamMessage    queryScope = "stream_message"
)

// invalidQuery is the 400 body for an invalid traffic query. Position is the
// 1-based character offset of the problem in q, omitted when the problem is
// not in q.
type invalidQuery struct {
	Error    string `json:"error"`
	Message  string `json:"message"`
	Position int    `json:"position,omitempty"`
}

// parseTrafficQuery reads a GET /traffic request's q, exclude,
// exclude_source, limit, cursor, direction and as_of parameters. The cursor and exclusions are
// passed through for the repository to check.
func parseTrafficQuery(r *http.Request) (domain.TrafficQuery, bool) {
	query := r.URL.Query()
	q := domain.TrafficQuery{
		Text:      query.Get("q"),
		Exclusion: query["exclude"], SourceExclusion: query["exclude_source"],
		OrderBy: query.Get("order_by"),
		Cursor:  query.Get("cursor"),
		Limit:   200,
	}
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 500 {
			return domain.TrafficQuery{}, false
		}
		q.Limit = parsed
	}
	switch direction := query["direction"]; {
	case len(direction) == 0 || (len(direction) == 1 && direction[0] == "forward"):
	case len(direction) == 1 && direction[0] == "backward":
		q.Direction = domain.Backward
	default:
		return domain.TrafficQuery{}, false
	}
	if raw := query.Get("as_of"); raw != "" {
		asOf, err := uuid.Parse(raw)
		if err != nil {
			return domain.TrafficQuery{}, false
		}
		q.AsOf = &asOf
	}
	return q, true
}

// parseSitemapQuery reads a GET /traffic/sitemap request's node, q, exclude,
// exclude_source, as_of, cursor and limit parameters. A q parameter, even an empty one,
// selects query mode, which needs as_of; as_of without q, a malformed id or
// an out-of-range limit reports false.
func parseSitemapQuery(r *http.Request) (domain.SitemapQuery, bool) {
	query := r.URL.Query()
	q := domain.SitemapQuery{Node: query.Get("node"), Cursor: query.Get("cursor"), Limit: 100}
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > domain.MaxSitemapPage {
			return domain.SitemapQuery{}, false
		}
		q.Limit = parsed
	}
	if !query.Has("q") {
		q.Exclusion, q.SourceExclusion = query["exclude"], query["exclude_source"]
		return q, !query.Has("as_of")
	}
	asOf, err := uuid.Parse(query.Get("as_of"))
	if err != nil {
		return domain.SitemapQuery{}, false
	}
	q.Query = &domain.SelectionQuery{Text: query.Get("q"), Exclusion: query["exclude"], SourceExclusion: query["exclude_source"], AsOf: asOf}
	return q, true
}

// parseTrafficCountQuery reads q, exclude, exclude_source, as_of, after and matched_in from
// a GET /traffic/count request. Each matched_in value is one group, its
// sources joined with commas; the repository checks them. It reports false
// for a malformed id.
func parseTrafficCountQuery(r *http.Request) (domain.TrafficCountQuery, bool) {
	query := r.URL.Query()
	q := domain.TrafficCountQuery{Text: query.Get("q"), Exclusion: query["exclude"], SourceExclusion: query["exclude_source"]}
	for _, group := range query["matched_in"] {
		var sources []string
		if group != "" {
			sources = strings.Split(group, ",")
		}
		q.MatchedIn = append(q.MatchedIn, sources)
	}
	for name, bound := range map[string]**uuid.UUID{"as_of": &q.AsOf, "after": &q.After} {
		raw := query.Get(name)
		if raw == "" {
			continue
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			return domain.TrafficCountQuery{}, false
		}
		*bound = &id
	}
	return q, true
}

// parseTrafficFieldCountQuery reads field, q, exclude, exclude_source and as_of from a
// GET /traffic/count/by-field or GET /traffic/count/by-path request. It reports false for a malformed
// as_of; the repository checks the field.
func parseTrafficFieldCountQuery(r *http.Request) (domain.TrafficFieldCountQuery, bool) {
	query := r.URL.Query()
	q := domain.TrafficFieldCountQuery{Text: query.Get("q"), Exclusion: query["exclude"], SourceExclusion: query["exclude_source"], Field: query.Get("field")}
	if raw := query.Get("as_of"); raw != "" {
		asOf, err := uuid.Parse(raw)
		if err != nil {
			return domain.TrafficFieldCountQuery{}, false
		}
		q.AsOf = &asOf
	}
	return q, true
}

// trafficSummaryFromDomain maps a repository summary to a list item.
func trafficSummaryFromDomain(item *domain.RequestResponseSummary) trafficSummary {
	summary := trafficSummary{
		ID:            item.ID,
		Number:        item.Number,
		Scheme:        item.Scheme,
		Method:        item.Method,
		Host:          item.Host,
		Path:          item.Path,
		Status:        item.Status,
		StatusCode:    item.StatusCode,
		ContentType:   item.ContentType,
		Length:        item.Length,
		Metadata:      nonNilMetadata(item.Metadata),
		RequestedAt:   item.RequestedAt,
		RespondedAt:   respondedAt(item.RespondedAt),
		Highlight:     item.Highlight,
		UpstreamProxy: trafficRouteFromDomain(item.Route),

		ClientProtocol: item.ClientProtocol,
		OriginProtocol: item.OriginProtocol,
		Streamed:       streamedStateFromDomain(item.Streamed),
		GRPCStatus:     item.GRPCStatus,
		IndexCut:       trafficIndexCutFromDomain(item.IndexCut),
		MatchedIn:      item.MatchedIn,
	}
	return summary
}

// respondedAt returns the response time, or nil when the pair has no response.
func respondedAt(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// trafficDetailFromRow maps a repository row to a detail response.
func trafficDetailFromRow(row *domain.RequestResponseRow) trafficDetail {
	metadata := nonNilMetadata(row.Metadata)
	return trafficDetail{
		ID:        row.Request.ID,
		Number:    row.Request.Number,
		Note:      row.Note,
		Metadata:  metadata,
		Highlight: row.Highlight,
		Request: trafficRequest{
			Scheme:      row.Request.Scheme,
			Method:      row.Request.Method,
			Host:        row.Request.Host,
			Path:        row.Request.Path,
			Raw:         row.Request.Raw,
			RequestedAt: row.Request.RequestedAt,
		},
		Response: trafficResponse{
			Status:      row.Response.Status,
			StatusCode:  row.Response.StatusCode,
			ContentType: row.Response.ContentType,
			Length:      row.Response.Length,
			Raw:         row.Response.Raw,
			RespondedAt: respondedAt(row.Response.RespondedAt),
		},
		UpstreamProxy: trafficRouteFromDomain(row.Route),

		ClientProtocol: row.Request.ClientProtocol,
		OriginProtocol: row.Request.OriginProtocol,
		Streamed:       streamedStateFromDomain(row.Streamed),
		GRPCStatus:     row.Response.GRPCStatus,
		IndexCut:       trafficIndexCutFromDomain(row.IndexCut),
	}
}

// pairParts are the large parts of a pair read a client asked for. A pair
// with a large body is mostly its raw messages, so a client that does not need
// them can leave them out.
type pairParts struct {
	raw bool
}

// parsePairParts reads the raw query parameter of GET /traffic/{id}. It
// defaults to true; otherwise it must parse as a bool.
func parsePairParts(r *http.Request) (pairParts, bool) {
	parts := pairParts{raw: true}
	query := r.URL.Query()
	if !query.Has("raw") {
		return parts, true
	}
	value, err := strconv.ParseBool(query.Get("raw"))
	if err != nil {
		return pairParts{}, false
	}
	parts.raw = value
	return parts, true
}

// apply sets the parts the client left out to null.
func (p pairParts) apply(detail trafficDetail) trafficDetail {
	if !p.raw {
		detail.Request.Raw, detail.Response.Raw = nil, nil
	}
	return detail
}

// stripManagedMetadata returns a copy of client with Marasi-managed keys
// removed so they are never persisted into request.metadata.
func stripManagedMetadata(client map[string]any) map[string]any {
	stored := make(map[string]any, len(client))
	for key, value := range client {
		if key == "has_note" {
			continue
		}
		stored[key] = value
	}
	return stored
}

// overlayMetadata returns the wire metadata document for a pair: client-owned
// keys plus has_note derived from the notes table
// (docs/adr/2026-10-06-metadata-replace-with-overlay.md).
func overlayMetadata(client map[string]any, hasNote bool) map[string]any {
	wire := stripManagedMetadata(client)
	if hasNote {
		wire["has_note"] = float64(1)
	}
	return wire
}

// nonNilMetadata returns metadata, or an empty map when it is nil so JSON
// encodes {} rather than null.
func nonNilMetadata(metadata map[string]any) map[string]any {
	if metadata == nil {
		return map[string]any{}
	}
	return metadata
}
