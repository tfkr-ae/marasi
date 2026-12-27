package core

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	// ExtensionChainHeader is the internal stripped request header carrying the
	// comma-separated causal chain of extension installation UUIDs that
	// originated an outbound request.
	ExtensionChainHeader = "x-marasi-extension-chain"
	// ExtensionOriginHeader is the internal CONNECT header sent by Marasi's own
	// clients when opening a tunnel for an extension-originated request so
	// origin-first dials enforce dial-time Control listener blocking.
	ExtensionOriginHeader = "X-Marasi-Extension-Origin"
	// MaxExtensionChainDepth is the maximum allowed causal extension sender
	// chain depth before subsequent extension-originated requests are refused.
	MaxExtensionChainDepth = 4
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
	// ExtensionChainKey is the context key for the causal sender chain ([]uuid.UUID).
	ExtensionChainKey contextKey = "ExtensionChain"
	// ExtensionOriginKey is the context key marking a dial or request as extension-originated.
	ExtensionOriginKey contextKey = "ExtensionOrigin"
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

// WithExtensionChain returns a context carrying a detached copy of chain.
func WithExtensionChain(ctx context.Context, chain []uuid.UUID) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ExtensionChainKey, slices.Clone(chain))
}

// ContextWithExtensionChain returns req with chain stored on its context.
func ContextWithExtensionChain(req *http.Request, chain []uuid.UUID) *http.Request {
	return req.WithContext(WithExtensionChain(req.Context(), chain))
}

// ExtensionChainFromContext returns a copy of the sender chain stored on ctx.
func ExtensionChainFromContext(ctx context.Context) []uuid.UUID {
	if ctx == nil {
		return nil
	}
	chain, _ := ctx.Value(ExtensionChainKey).([]uuid.UUID)
	if len(chain) == 0 {
		return nil
	}
	return slices.Clone(chain)
}

// WithExtensionOrigin marks ctx as belonging to an extension-originated request or dial.
func WithExtensionOrigin(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ExtensionOriginKey, true)
}

// IsExtensionOrigin reports whether ctx was marked as extension-originated.
func IsExtensionOrigin(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(ExtensionOriginKey).(bool)
	return v
}

// ParseExtensionChain parses a comma-separated list of extension UUIDs.
func ParseExtensionChain(raw string) []uuid.UUID {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var chain []uuid.UUID
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if id, err := uuid.Parse(part); err == nil && id != uuid.Nil {
			chain = append(chain, id)
		}
	}
	return chain
}

// FormatExtensionChain formats chain as a comma-separated list of UUIDs.
func FormatExtensionChain(chain []uuid.UUID) string {
	parts := make([]string, 0, len(chain))
	for _, id := range chain {
		if id != uuid.Nil {
			parts = append(parts, id.String())
		}
	}
	return strings.Join(parts, ",")
}

// AppendExtensionChain returns a new slice containing chain followed by id (if non-nil).
func AppendExtensionChain(chain []uuid.UUID, id uuid.UUID) []uuid.UUID {
	out := slices.Clone(chain)
	if id != uuid.Nil {
		out = append(out, id)
	}
	return out
}

// NormalizeExtensionChain returns a detached copy of chain reconciled with id:
// if id is non-nil and not yet in chain it is appended; if id is uuid.Nil and
// chain is non-empty, the last UUID in chain becomes id.
func NormalizeExtensionChain(id uuid.UUID, chain []uuid.UUID) (uuid.UUID, []uuid.UUID) {
	out := slices.Clone(chain)
	if id != uuid.Nil {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	} else if len(out) > 0 {
		id = out[len(out)-1]
	}
	return id, out
}
