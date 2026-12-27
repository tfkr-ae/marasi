package core

import (
	"context"
	"net/http"
	"sync"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// contextKey is a custom type for context keys to avoid collisions.
type contextKey string

const (
	// RequestIDKey is the context key for the request ID (uuid.UUID). The same ID is shared between the request and response
	RequestIDKey contextKey = "RequestID"
	// LaunchpadIDKey is the context key for the launchpad ID (uuid.UUID). This is set if the request originated from a launchpad
	LaunchpadIDKey contextKey = "LaunchpadID"
	// MetadataKey is the context key for the request & response metadata (Metadata)
	MetadataKey contextKey = "Metadata"
	// DropKey is the context key for the flag (bool) to indicate that the request / response should be dropped by the modifier
	DropKey contextKey = "Drop"
	// SkipKey is the context key for the flag (bool) to indicate that the request / response should be skipped by the modifiers
	SkipKey contextKey = "Skip"
	// HighlightKey is the context key for an optional highlight update (1..8 or nil) set by a response hook
	HighlightKey contextKey = "Highlight"
	// RouteRecordKey is the context key for the request's route record (*RouteRecord)
	RouteRecordKey contextKey = "RouteRecord"
)

// ContextWithRequestID returns a new request with a request ID in the context.
func ContextWithRequestID(req *http.Request, requestId uuid.UUID) *http.Request {
	ctx := context.WithValue(req.Context(), RequestIDKey, requestId)
	return req.WithContext(ctx)
}

// RequestIDFromContext returns the request ID from the context if it exists.
func RequestIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(RequestIDKey).(uuid.UUID)
	return id, ok
}

// ContextWithLaunchpadID returns a new request with the launchpad ID in the context.
func ContextWithLaunchpadID(req *http.Request, launchpadId uuid.UUID) *http.Request {
	ctx := context.WithValue(req.Context(), LaunchpadIDKey, launchpadId)
	return req.WithContext(ctx)
}

// LaunchpadIDFromContext returns the launchpad ID from the context if it exists.
func LaunchpadIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(LaunchpadIDKey).(uuid.UUID)
	return id, ok
}

// ContextWithMetadata returns a new request with metadata in the context.
func ContextWithMetadata(req *http.Request, metadata map[string]any) *http.Request {
	ctx := context.WithValue(req.Context(), MetadataKey, metadata)
	return req.WithContext(ctx)
}

// MetadataFromContext returns the metadata from the context if it exists.
func MetadataFromContext(ctx context.Context) (map[string]any, bool) {
	metadata, ok := ctx.Value(MetadataKey).(map[string]any)
	return metadata, ok
}

// ContextWithSkipFlag returns a new request with the skipped flag in the context.
func ContextWithSkipFlag(req *http.Request, skip bool) *http.Request {
	ctx := context.WithValue(req.Context(), SkipKey, skip)
	return req.WithContext(ctx)
}

// SkipFlagFromContext returns the value of the skipped flag from the context if it exists.
func SkipFlagFromContext(ctx context.Context) (bool, bool) {
	skip, ok := ctx.Value(SkipKey).(bool)
	return skip, ok
}

// ContextWithDropFlag returns a new request with the dropped flag in the context.
func ContextWithDropFlag(req *http.Request, drop bool) *http.Request {
	ctx := context.WithValue(req.Context(), DropKey, drop)
	return req.WithContext(ctx)
}

// DroppedFlagFromContext returns the value of the dropped flag from the context if it exists.
func DroppedFlagFromContext(ctx context.Context) (bool, bool) {
	dropped, ok := ctx.Value(DropKey).(bool)
	return dropped, ok
}

type highlightContextValue struct {
	value *int
}

// ContextWithHighlight returns a new request carrying an optional highlight
// update (1..8, or nil to clear) in its context.
func ContextWithHighlight(req *http.Request, highlight *int) *http.Request {
	var copied *int
	if highlight != nil {
		v := *highlight
		copied = &v
	}
	ctx := context.WithValue(req.Context(), HighlightKey, highlightContextValue{value: copied})
	return req.WithContext(ctx)
}

// HighlightFromContext returns the highlight value and true if a hook set or
// cleared it on ctx.
func HighlightFromContext(ctx context.Context) (*int, bool) {
	hv, ok := ctx.Value(HighlightKey).(highlightContextValue)
	if !ok {
		return nil, false
	}
	if hv.value == nil {
		return nil, true
	}
	v := *hv.value
	return &v, true
}

// RouteRecord collects the route a request went out on, for the pair's route
// snapshot. The transport fills it: with the route of the connection that
// carried the request, or, when no connection could be opened, with the
// route it tried. It is safe for concurrent use.
type RouteRecord struct {
	mu        sync.Mutex
	route     *domain.RouteSnapshot
	connected bool
}

// Connected records the route of a connection the request was sent on. A
// later connection, such as a retry, replaces it.
func (record *RouteRecord) Connected(route domain.RouteSnapshot) {
	record.mu.Lock()
	defer record.mu.Unlock()
	record.route, record.connected = &route, true
}

// Tried records a route whose connection failed. It never replaces a route
// the request was sent on.
func (record *RouteRecord) Tried(route domain.RouteSnapshot) {
	record.mu.Lock()
	defer record.mu.Unlock()
	if !record.connected {
		record.route = &route
	}
}

// Snapshot returns a copy of the recorded route, or nil when none is.
func (record *RouteRecord) Snapshot() *domain.RouteSnapshot {
	record.mu.Lock()
	defer record.mu.Unlock()
	if record.route == nil {
		return nil
	}
	route := *record.route
	return &route
}

// ContextWithRouteRecord returns a new request whose context carries record.
func ContextWithRouteRecord(req *http.Request, record *RouteRecord) *http.Request {
	ctx := context.WithValue(req.Context(), RouteRecordKey, record)
	return req.WithContext(ctx)
}

// RouteRecordFromContext returns the route record from the context if it exists.
func RouteRecordFromContext(ctx context.Context) (*RouteRecord, bool) {
	record, ok := ctx.Value(RouteRecordKey).(*RouteRecord)
	return record, ok
}
