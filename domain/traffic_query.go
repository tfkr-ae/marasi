package domain

import (
	"errors"

	"github.com/google/uuid"
)

// ErrInvalidCursor reports a traffic list cursor that is malformed, or that
// was made under a different sort than the read that received it.
var ErrInvalidCursor = errors.New("invalid cursor")

// Direction is the way a traffic list read walks from its cursor.
type Direction int

const (
	// Forward returns the rows after the cursor, in display order.
	Forward Direction = iota
	// Backward returns the rows before the cursor, also in display order.
	Backward
)

// TrafficQuery describes one page of a traffic list read.
type TrafficQuery struct {
	// Text is an AIP-160 traffic query. Empty matches every pair.
	Text string
	// Exclusion hides pairs with these content types (see NormalizeExclusion).
	// Pairs with no content type are never hidden.
	Exclusion []string
	// SourceExclusion hides pairs sent from these sources (see
	// NormalizeSourceExclusion).
	SourceExclusion []string
	// OrderBy is an AIP-132 sort on one sortable column, ascending or
	// descending (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md). Empty means "requested_at desc".
	OrderBy string
	// Cursor is an opaque token from an earlier TrafficPage. Empty starts at
	// the first row in display order, or the last one when walking Backward.
	Cursor string
	// Direction is the way the read walks from Cursor. The default is Forward.
	Direction Direction
	// AsOf bounds the page to pairs with an id at or below it (docs/adr/2026-10-14-query-selections-stop-at-as-of.md).
	// Nil uses the newest pair id at read time; the page reports it so the
	// client can pass it back on every later page of the same results.
	AsOf *uuid.UUID
	// Limit is the largest number of items in the page.
	Limit int
}

// TrafficPage is one page of a traffic list read.
type TrafficPage struct {
	// Items are the page's pairs in display order.
	Items []*RequestResponseSummary
	// NextCursor continues Forward after the last item. Nil at the end.
	NextCursor *string
	// PrevCursor continues Backward before the first item. Nil at the start.
	PrevCursor *string
	// AsOf is the bound the page used. Nil only when the project had no pairs.
	AsOf *uuid.UUID
	// Complete reports, for each background job the answer depends on,
	// whether the job had finished. Keys are job names such as
	// JobTrafficIndex. Text conditions can miss pairs while the traffic
	// index or the annotation index is incomplete.
	Complete map[JobName]bool
}

// MaxTrafficCount is the largest count CountTraffic reports exactly. Above
// it, the count is MaxTrafficCount and reported as capped.
const MaxTrafficCount = 100_000

// TrafficCountQuery describes the pairs a traffic count counts.
type TrafficCountQuery struct {
	// Text is an AIP-160 traffic query. Empty matches every pair.
	Text string
	// Exclusion hides pairs with these content types (see NormalizeExclusion).
	// Pairs with no content type are never hidden.
	Exclusion []string
	// SourceExclusion hides pairs sent from these sources (see
	// NormalizeSourceExclusion).
	SourceExclusion []string
	// AsOf, when set, bounds the count to pairs with an id at or below it.
	AsOf *uuid.UUID
	// After, when set, bounds the count to pairs with an id above it. Set to
	// a snapshot's as_of, it counts the matches newer than the snapshot,
	// whatever the list's sort (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md).
	After *uuid.UUID
	// MatchedIn, when set, also counts, per group of MatchSources, the
	// matching pairs whose matched_in names a source in the group. A pair
	// counts once per group however many of its sources matched. At most
	// MaxMatchedInGroups groups; an unknown or empty source wraps
	// ErrInvalidMatchedIn.
	MatchedIn [][]string
}

// TrafficCount is the result of a traffic count.
type TrafficCount struct {
	// Count is the number of matching pairs, at most MaxTrafficCount.
	Count int
	// Capped is true when more than MaxTrafficCount pairs match.
	Capped bool
	// Complete reports, for each background job the answer depends on,
	// whether the job had finished. See TrafficPage.Complete.
	Complete map[JobName]bool
	// MatchedIn holds one count per requested group, in request order. It
	// is nil when no group was requested or when the query has no positive
	// content or cross-source condition, so no pair has a matched_in.
	MatchedIn []TrafficMatchedInCount
}

// TrafficMatchedInCount is the number of matching pairs whose matched_in
// names at least one source of a group.
type TrafficMatchedInCount struct {
	// Sources is the group's sources, deduplicated, in MatchSources order.
	Sources []string
	// Count is the number of such pairs, at most MaxTrafficCount.
	Count int
	// Capped is true when more than MaxTrafficCount such pairs match.
	Capped bool
}

// MatchSources are the sources a traffic item's matched_in can name, sorted.
var MatchSources = []string{
	"finding", "metadata", "note", "request_body", "request_head",
	"response_body", "response_head", "stream_message", "test_case", "websocket_message",
}

// MaxMatchedInGroups is the most matched_in groups one traffic count takes:
// one per source.
const MaxMatchedInGroups = 10

// ErrInvalidMatchedIn reports a matched_in group a traffic count cannot
// count: an unknown or empty source, or too many groups.
var ErrInvalidMatchedIn = errors.New("invalid matched_in")

// ErrInvalidCountField reports a count by field for a field it cannot count
// by. The fields are the ones in CountFields.
var ErrInvalidCountField = errors.New("invalid count field")

// CountFields are the fields CountTrafficByField counts by.
var CountFields = []string{"grpc_status", "length", "status_code"}

// TrafficFieldCountQuery describes the pairs a count by field counts, and
// the field it counts them by.
type TrafficFieldCountQuery struct {
	// Text is an AIP-160 traffic query. Empty matches every pair.
	Text string
	// Exclusion hides pairs with these content types (see NormalizeExclusion).
	// Pairs with no content type are never hidden.
	Exclusion []string
	// SourceExclusion hides pairs sent from these sources (see
	// NormalizeSourceExclusion).
	SourceExclusion []string
	// AsOf, when set, bounds the count to pairs with an id at or below it.
	AsOf *uuid.UUID
	// Field is the field to count by, one of CountFields.
	Field string
}

// TrafficFieldCount is the number of matching pairs with one value of the
// counted field.
type TrafficFieldCount struct {
	// Value is the field's value as a query writes it, such as "404", or ""
	// for pairs with no value, such as pairs with no response yet.
	Value string
	Count int
}

// TrafficFieldCounts is the result of a count by field.
type TrafficFieldCounts struct {
	// Counts holds every distinct value with its exact count, by count
	// descending and then by value ascending, with "" last among equal
	// counts. The counts add up to the number of matching pairs.
	Counts []*TrafficFieldCount
	// AsOf is the newest pair id the count could include: the query's AsOf,
	// or the newest pair at read time when it is nil. It is nil when there
	// is no pair.
	AsOf *uuid.UUID
	// Complete reports, for each background job the answer depends on,
	// whether the job had finished. See TrafficPage.Complete.
	Complete map[JobName]bool
}

// TrafficPathCountQuery describes the pairs a count by path counts.
type TrafficPathCountQuery struct {
	// Text is an AIP-160 traffic query. Empty matches every pair.
	Text string
	// Exclusion hides pairs with these content types (see NormalizeExclusion).
	// Pairs with no content type are never hidden.
	Exclusion []string
	// SourceExclusion hides pairs sent from these sources (see
	// NormalizeSourceExclusion).
	SourceExclusion []string
	// AsOf, when set, bounds the count to pairs with an id at or below it.
	AsOf *uuid.UUID
}

// TrafficPathCount is the number of matching pairs with one origin and one
// path.
type TrafficPathCount struct {
	// Origin is the pair's scheme and host, as in "https://api.example".
	Origin string
	// Path is the pair's path without its query, the path a protobuf schema
	// matches a gRPC method by.
	Path  string
	Count int
}

// TrafficPathCounts is the result of a count by path.
type TrafficPathCounts struct {
	// Counts holds every distinct origin and path with its exact count, by
	// count descending and then by origin and path ascending. The counts
	// add up to the number of matching pairs.
	Counts []*TrafficPathCount
	// AsOf is the newest pair id the count could include: the query's AsOf,
	// or the newest pair at read time when it is nil. It is nil when there
	// is no pair.
	AsOf *uuid.UUID
	// Complete reports, for each background job the answer depends on,
	// whether the job had finished. See TrafficPage.Complete.
	Complete map[JobName]bool
}
