package domain

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// RawField type is used for the request and response raw fields
//
// By default []byte MarshallJSON will encode the []byte value to base64
// MarshalJson is implemented for RawField to directly marshall the "string" bytes
// TODO: Invalid UTF-8 strings need to be handled, the headers and the body should be split
type RawField []byte

// MarshalJSON implements the json.Marshaler interface. It marshals the raw bytes
// as a JSON string, bypassing the default base64 encoding for []byte.
func (r RawField) MarshalJSON() ([]byte, error) {
	if r == nil {
		return []byte("null"), nil
	}

	return json.Marshal(string(r))
}

// ErrPairNotFound means no request/response pair has the id a write names,
// as when a response arrives for a pair that was deleted while in flight.
var ErrPairNotFound = errors.New("request/response pair not found")

// TrafficRepository is the interface that holds all the traffic related repository methods in Marasi
type TrafficRepository interface {
	// NextPairNumber takes the next pair number (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md). The capture
	// path stores it on the ProxyRequest before the request event fires.
	// A number taken for a pair whose insert fails leaves a gap.
	NextPairNumber() int64

	// InsertRequest will insert the ProxyRequest in the DB. A request with
	// no Number takes NextPairNumber, and req.Number is set to it.
	InsertRequest(req *ProxyRequest) error

	// InsertResponse will update the row with the response data
	// It will use res.ID to find the row ID. When no pair has that ID, as
	// when the pair was deleted in flight, it writes nothing and returns an
	// error wrapping ErrPairNotFound.
	InsertResponse(res *ProxyResponse) error

	// GetRequestResponseRow will return the entire request - response data for a row given from the ID
	// If the row doesn't exist it will return an error
	// If there is a note on that request ID it will fetch the note contents as well.
	// If the request does not have response data its Response has the default fields from the DB:
	/*
		ID:         reqID,
		Status:     "N/A",
		StatusCode: -1,
		Length:     "0",
		Metadata:   make(map[string]any),
		Raw:        nil,
	*/
	GetRequestResponseRow(id uuid.UUID) (*RequestResponseRow, error)
	// GetRequestResponseRows will return the entire request - response data for a slice of IDs.
	GetRequestResponseRows(ids []uuid.UUID) ([]*RequestResponseRow, error)

	//GetRequestResponseSummary will return the request-response data without the raw fields
	GetRequestResponseSummary() ([]*RequestResponseSummary, error)

	// ListTraffic returns one page of the pairs that match q, in display
	// order, with cursors for both directions, the as_of bound it used, and
	// the completeness of each background job the answer depends on. An
	// invalid query, exclusion or sort returns a *QueryError; a malformed
	// cursor, or one made under another sort, wraps ErrInvalidCursor.
	ListTraffic(q TrafficQuery) (TrafficPage, error)

	// ListTrafficContext is ListTraffic for a read that stops when ctx
	// ends.
	ListTrafficContext(ctx context.Context, q TrafficQuery) (TrafficPage, error)

	// CountTraffic counts the pairs that match q, exactly up to
	// MaxTrafficCount and capped above it, with the completeness of each
	// background job the answer depends on. An invalid query or exclusion
	// returns a *QueryError.
	CountTraffic(q TrafficCountQuery) (TrafficCount, error)

	// CountTrafficContext is CountTraffic for a count that stops when ctx
	// ends.
	CountTrafficContext(ctx context.Context, q TrafficCountQuery) (TrafficCount, error)

	// CountTrafficByField counts the pairs that match q by the value of
	// q.Field, exactly, with the completeness of each background job the
	// answer depends on. Pairs with no value are counted under "". A field
	// not in CountFields wraps ErrInvalidCountField; an invalid query or
	// exclusion returns a *QueryError.
	CountTrafficByField(q TrafficFieldCountQuery) (TrafficFieldCounts, error)

	// CountTrafficByFieldContext is CountTrafficByField for a count that
	// stops when ctx ends.
	CountTrafficByFieldContext(ctx context.Context, q TrafficFieldCountQuery) (TrafficFieldCounts, error)

	// CountTrafficByPath counts the pairs that match q by origin and by
	// path without its query, exactly, with the completeness of each
	// background job the answer depends on. An invalid query or exclusion
	// returns a *QueryError.
	CountTrafficByPath(q TrafficPathCountQuery) (TrafficPathCounts, error)

	// CountTrafficByPathContext is CountTrafficByPath for a count that
	// stops when ctx ends.
	CountTrafficByPathContext(ctx context.Context, q TrafficPathCountQuery) (TrafficPathCounts, error)

	// ListSitemapChildren returns one page of the children of the sitemap
	// node q.Node, or of the origins when it is empty, by pair count,
	// highest first, over all traffic or, in query mode, over q.Query. The
	// read stops when ctx ends. An unknown node returns
	// ErrSitemapNodeNotFound, an invalid query or exclusion a *QueryError,
	// and a malformed cursor wraps ErrInvalidCursor.
	ListSitemapChildren(ctx context.Context, q SitemapQuery) (SitemapPage, error)

	// ListSitemapLevels returns one page of children for each node in
	// q.Nodes, with all-traffic counts and, with q.Selection, matching
	// counts, resolving the selection once for the whole call. A node that
	// does not exist comes back Missing. An invalid query or exclusion
	// returns a *QueryError, a malformed cursor wraps ErrInvalidCursor, and
	// a malformed read wraps ErrInvalidSitemapLevels.
	ListSitemapLevels(ctx context.Context, q SitemapLevelsQuery) (SitemapLevels, error)

	// GetMetadata returns the metadata map for a specific request ID.
	GetMetadata(id uuid.UUID) (metadata map[string]any, err error)

	// UpdateMetadata updates the metadata for one or more requests.
	UpdateMetadata(metadata map[string]any, ids ...uuid.UUID) error

	// GetNote retrieves the user-created note for a specific request ID.
	// It returns an error if no note is found.
	GetNote(requestID uuid.UUID) (string, error)

	// UpdateNote creates or updates the user-created note for a specific request ID.
	UpdateNote(requestID uuid.UUID, note string) error

	// DeleteNote removes the note row for a request ID.
	// It returns an error if no note is found.
	DeleteNote(requestID uuid.UUID) error

	// ListNotes returns a newest-first page of summaries that have a non-empty note.
	// A nil cursor starts at the newest row. nextCursor is the last returned
	// item's id when another older page exists, otherwise nil.
	ListNotes(cursor *uuid.UUID, limit int) (items []*RequestResponseSummary, nextCursor *uuid.UUID, err error)

	// SearchByMetadata retrieves requests where the value at the specified JSON path matches the provided value.
	SearchByMetadata(path string, value any) ([]*RequestResponseSummary, error)

	// CountContentTypes returns every distinct response content type with its
	// row count, ordered by count descending and then content type ascending.
	// Pairs with no content type, including in-flight requests, are counted
	// under ContentType "". The counts come from the stored sitemap's
	// buckets, or from the pairs themselves while the sitemap job is
	// incomplete (docs/adr/2026-10-14-sitemap-is-stored-by-node-and-content-type.md).
	CountContentTypes(sourceExclusion []string) (ContentTypeCounts, error)

	// CountContentTypesContext is CountContentTypes for a read that stops
	// when ctx ends.
	CountContentTypesContext(ctx context.Context, sourceExclusion []string) (ContentTypeCounts, error)

	// LinkTraffic links every pair in sel to target in one transaction and
	// returns the number of pairs it newly linked; pairs already linked are
	// not counted. Unknown ids in an id selection are ignored. A missing
	// target returns ErrLinkTargetNotFound; an invalid query selection
	// returns a *QueryError.
	LinkTraffic(sel Selection, target LinkTarget) (int, error)

	// UnlinkTraffic removes the links between every pair in sel and target
	// in one transaction and returns the number of pairs that were linked.
	// It returns the same errors as LinkTraffic. It does not check for
	// pending launches; Proxy.UnlinkTraffic does (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
	UnlinkTraffic(sel Selection, target LinkTarget) (int, error)

	// SelectionIncludes returns the ids among ids that are pairs in sel, in
	// the order of ids, resolving sel as the bulk operations do. It returns
	// the same selection errors they do.
	SelectionIncludes(sel Selection, ids []uuid.UUID) ([]uuid.UUID, error)

	// SetHighlight gives every pair in sel the highlight h, from MinHighlight
	// to MaxHighlight, in one transaction, and returns the number of pairs
	// whose highlight changed. It never writes the request row or the search
	// indexes. An h out of range wraps ErrInvalidHighlight; an invalid query
	// selection returns a *QueryError.
	SetHighlight(sel Selection, h int) (int, error)

	// ClearHighlight removes the highlight of every pair in sel in one
	// transaction and returns the number of pairs that had one.
	ClearHighlight(sel Selection) (int, error)

	// SetMetadataKey sets the metadata key at path to the JSON value on every
	// pair in sel, in one transaction, and returns the number of pairs whose
	// metadata changed. path is dotted, as in a query: "a.b" is key b inside
	// key a. Every other key is left as it was. An invalid or reserved path
	// wraps ErrInvalidMetadataKey; an invalid query selection returns a
	// *QueryError.
	SetMetadataKey(sel Selection, path string, value json.RawMessage) (int, error)

	// ClearMetadataKey removes the metadata key at path from every pair in
	// sel, in one transaction, and returns the number of pairs that had it.
	// It returns the same errors as SetMetadataKey.
	ClearMetadataKey(sel Selection, path string) (int, error)

	// AppendNote gives every pair in sel with no note the note text, and
	// adds a blank line and text to every note that exists. Large selections
	// may commit in per-pair-consistent batches so concurrent captures do not
	// stall. It returns the number of notes written. An empty text returns
	// ErrEmptyNote; an invalid query selection returns a *QueryError.
	AppendNote(sel Selection, text string) (int, error)

	// ClearNotes deletes the note of every pair in sel and returns the number
	// of notes deleted. Large selections may commit in per-pair-consistent
	// batches so concurrent captures do not stall.
	ClearNotes(sel Selection) (int, error)

	// DeleteTraffic deletes every pair in sel in one transaction, with
	// everything each one owns: its note, its launchpad, finding, test case
	// and Armory links, its WebSocket connection and messages, its proxy
	// logs, its search index rows, its highlight and its sitemap counts
	// (docs/adr/2026-10-14-deleting-a-pair-deletes-everything-it-owns.md). It returns the number of pairs deleted.
	// Unknown ids in an id selection are ignored; an invalid query selection
	// returns a *QueryError. It does not check for pending launches;
	// Proxy.DeleteTraffic does (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
	DeleteTraffic(sel Selection) (int, error)
}

// ProxyRequest represents the data captured from an HTTP request.
type ProxyRequest struct {
	ID uuid.UUID // Unique identifier for the request
	// Number is the pair's number in its project's capture order, from 1
	// (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md). It never changes and is never reused. The capture path
	// sets it before the request event fires; 0 means not yet assigned.
	Number      int64
	Scheme      string         // URL scheme (http or https)
	Method      string         // HTTP method (GET, POST, etc.)
	Host        string         // Request host
	Path        string         // Request path including query parameters
	Raw         RawField       // Complete raw HTTP request
	Metadata    map[string]any // Additional metadata and extension data
	RequestedAt time.Time      // Timestamp when request was made
	// Source is where the pair was sent from. It is stored with the pair
	// and never changes.
	Source TrafficSource
	// ClientProtocol and OriginProtocol are the pair's protocol on each leg
	// (GLOSSARY Protocol): ProtocolHTTP1 or ProtocolHTTP2. They differ only
	// when Marasi translated the pair between versions. Empty is stored as
	// ProtocolHTTP1.
	ClientProtocol string
	OriginProtocol string
	// SitemapNode names the pair's leaf node in the sitemap, from
	// SitemapLeaf. It is not stored: the repository computes the leaf from
	// Scheme, Host and Path.
	SitemapNode string
	// Highlight is an optional highlight (1..8) set by a request hook during
	// capture; persisted atomically into pair_highlight inside InsertRequest.
	Highlight *int
	// HighlightSet distinguishes an explicit hook clear (Highlight == nil)
	// from no capture-time highlight change.
	HighlightSet bool
}

// ProxyResponse represents the data captured from an HTTP response.
type ProxyResponse struct {
	ID          uuid.UUID      // Unique identifier matching the associated request
	Status      string         // HTTP status text (e.g., "200 OK")
	StatusCode  int            // HTTP status code (e.g., 200, 404)
	ContentType string         // Response content type
	Length      string         // Content length
	Raw         RawField       // Complete raw HTTP response
	Metadata    map[string]any // Additional metadata and extension data
	RespondedAt time.Time      // Timestamp when response was received
	// Route is the route that carried the request, or the one tried when
	// the round trip failed reaching it. It is nil when unknown.
	Route *RouteSnapshot
	// OriginProtocol is the protocol the request went to the origin in. It
	// replaces the one stored with the request; empty leaves that as it is,
	// as for a pair that never reached the origin.
	OriginProtocol string
	// Streamed is a streamed pair's final state, for the response's
	// announcement; nil for any other pair. InsertResponse does not store
	// it: StreamRepository.RecordStreamedPair does.
	Streamed *StreamedState
	// GRPCStatus is the grpc-status of a gRPC pair's response, read from
	// its trailers or from a trailers-only response head; nil for a pair
	// that is not gRPC or ended without one.
	GRPCStatus *int
	// Highlight is an optional highlight (1..8) set by a response hook during
	// capture; persisted atomically into pair_highlight inside InsertResponse.
	Highlight *int
	// HighlightSet distinguishes an explicit hook clear (Highlight == nil)
	// from no capture-time highlight change.
	HighlightSet bool
}

// The protocols a pair can use on each leg, as stored and as queries name
// them: the ALPN identifiers.
const (
	ProtocolHTTP1 = "http/1.1"
	ProtocolHTTP2 = "h2"
)

// RouteSnapshot records how a pair reached its origin: the upstream proxy's
// name and its address as scheme://host:port without credentials, or an
// empty name and address for a direct connection. It is a copy, so a later
// rename or removal of the upstream proxy leaves it unchanged.
type RouteSnapshot struct {
	Name    string // upstream proxy name, or "" for direct
	Address string // scheme://host:port, or "" for direct
}

// RequestResponseRow represents a complete request-response pair with associated metadata,
// typically used when retrieving data from the database.
type RequestResponseRow struct {
	Request   ProxyRequest   // The HTTP request
	Response  ProxyResponse  // The corresponding HTTP response
	Metadata  map[string]any // Combined metadata from request and response
	Note      string         // Note contents
	Highlight *int           // Highlight from 1 to 8, or nil when the pair has none
	// Route is the route snapshot written with the response, or nil for a
	// pair with no response or one captured before snapshots existed.
	Route *RouteSnapshot
	// Streamed is the pair's streamed state, nil for a pair that is not a
	// streamed pair.
	Streamed *StreamedState
	// IndexCut reports which of the pair's bodies text search reads only
	// in part.
	IndexCut IndexCut
}

// IndexCut reports which of a pair's bodies the search index holds cut to
// its first 256 KB of text (docs/adr/2026-12-01-indexed-body-text-is-capped.md):
// text and regex search do not find text past the cut. Both are false for a
// pair not yet indexed, or indexed before the cut was recorded until the
// index_body_cut job reaches it.
type IndexCut struct {
	RequestBody  bool
	ResponseBody bool
}

// RequestResponseSummary provides a summary of a request-response pair,
// excluding raw body data
type RequestResponseSummary struct {
	ID          uuid.UUID
	Number      int64 // the pair's number in capture order (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md)
	Scheme      string
	Method      string
	Host        string
	Path        string
	Status      string
	StatusCode  int
	ContentType string
	Length      string
	Metadata    map[string]any
	RequestedAt time.Time
	RespondedAt time.Time
	Note        string
	Highlight   *int // highlight from 1 to 8, or nil when the pair has none
	// Route is the route snapshot written with the response, or nil for a
	// pair with no response or one captured before snapshots existed.
	Route *RouteSnapshot
	// ClientProtocol and OriginProtocol are as in ProxyRequest.
	ClientProtocol string
	OriginProtocol string
	// Streamed is the pair's streamed state, nil for a pair that is not a
	// streamed pair.
	Streamed *StreamedState
	// GRPCStatus is as in ProxyResponse.
	GRPCStatus *int
	// IndexCut is as in RequestResponseRow.
	IndexCut IndexCut
	// MatchedIn lists the canonical sources (sorted, deduplicated) that matched
	// a positive content or cross-source query condition, or nil when the query
	// had none.
	MatchedIn []string
	// EntryName is the pair's name as an entry of the launchpad whose entries
	// were read. It is empty when the entry has no name, and in every other
	// read.
	EntryName string
}

// ContentTypeCount is the number of request-response pairs with one response
// content type. An empty ContentType means the pair has no content type.
type ContentTypeCount struct {
	ContentType string // Response content type, or "" when absent
	Count       int    // Number of pairs with this content type
}

// ContentTypeCounts is the count of pairs per content type across the
// project.
type ContentTypeCounts struct {
	Counts []*ContentTypeCount
	// Complete reports whether the sitemap job had finished, keyed by
	// JobSitemap. The counts are exact either way.
	Complete map[JobName]bool
}
