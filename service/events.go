package service

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// eventQueueSize is a subscriber's queue length. The last slot is reserved
// for stream.dropped, so a subscriber counts as full at eventQueueSize-1.
const eventQueueSize = 1024

// extensionBackpressureLen is the 50% subscriber queue threshold (512) at which
// live-only extension.event and extension.log entries are dropped without
// disconnecting the subscriber.
const extensionBackpressureLen = eventQueueSize / 2

// Token-bucket limits for live-only extension.event and extension.log publishing
// (docs/adr/2026-12-27-extension-events-and-logs-are-live-only.md).
const (
	extensionRatePerSec    = 50.0
	extensionRateBurst     = 100.0
	extensionAggRatePerSec = 200.0
	extensionAggRateBurst  = 200.0
	// maxCachedExtensionLimiters triggers sweeping idle full buckets from
	// extLimiters so repeated installs/uninstalls cannot grow the map without bound.
	maxCachedExtensionLimiters = 256
)

// The replay buffer keeps the newest published events up to both limits
// (docs/adr/2026-11-07-the-event-stream-resumes-from-a-shared-replay-buffer.md).
const (
	eventReplayEvents = 4096     // most events kept
	eventReplayBytes  = 16 << 20 // most payload bytes kept
)

// Reasons a resuming subscriber gets stream.reset instead of a replay.
const (
	resetExpired   = "expired"   // the id is older than the replay buffer
	resetRestarted = "restarted" // the id is from another run of the instance
	resetInvalid   = "invalid"   // the id cannot be parsed or was never issued
)

// serviceEvent is one Server-Sent Event written to a subscriber.
type serviceEvent struct {
	name  string                     // SSE event name
	data  []byte                     // JSON payload
	seq   uint64                     // position in this run, written as the id; 0 for no id
	wsMsg *webSocketMessageEventData // set for websocket.message so subscribers can opt into a payload prefix
}

// replaySize is the byte size charged to the replay buffer for e.
func (e serviceEvent) replaySize() int {
	if e.wsMsg != nil {
		return len(e.wsMsg.Payload) + len(e.wsMsg.Metadata) + 256
	}
	return len(e.data)
}

// bytes returns the JSON payload of e for a subscriber. When wsPayloadPrefix is
// non-nil and e is websocket.message, Payload is capped to at most
// *wsPayloadPrefix bytes and payload_size and payload_truncated are populated;
// otherwise the full payload is encoded unchanged.
func (e serviceEvent) bytes(wsPayloadPrefix *int) []byte {
	if e.wsMsg == nil {
		return e.data
	}
	return e.wsMsg.marshal(wsPayloadPrefix)
}

// droppedEvent is the final event of a subscriber whose queue overflowed.
var droppedEvent = serviceEvent{name: "stream.dropped", data: []byte(`{"reason":"overflow"}`)}

// resyncBackpressureEvent is the coalesced live-only marker emitted when live
// rig events/logs are dropped for a backpressured subscriber.
var resyncBackpressureEvent = serviceEvent{name: "rig.resync", data: []byte(`{"reason":"backpressure"}`)}

// eventSubscriber is one live /events connection.
type eventSubscriber struct {
	events       chan serviceEvent // buffered events, closed when the subscriber is removed
	resyncQueued bool              // true after extension.resync is emitted until queue drains below 50%
}

type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate, burst float64, now time.Time) *tokenBucket {
	return &tokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		last:   now,
	}
}

func (tb *tokenBucket) refill(now time.Time) {
	if now.After(tb.last) {
		tb.tokens += now.Sub(tb.last).Seconds() * tb.rate
		if tb.tokens > tb.burst {
			tb.tokens = tb.burst
		}
		tb.last = now
	}
}

func (tb *tokenBucket) hasToken(now time.Time) bool {
	tb.refill(now)
	return tb.tokens >= 1.0
}

func (tb *tokenBucket) take() {
	tb.tokens -= 1.0
}

// eventBroadcaster sends service events to live /events subscribers.
type eventBroadcaster struct {
	mu          sync.Mutex                    // guards every field below
	subscribers map[*eventSubscriber]struct{} // active event streams
	closed      bool                          // true after close
	stopping    chan struct{}                 // closed by endWaits
	endWaits    func()                        // ends every wait, now and later; safe to call again
	runID       string                        // first part of every event id
	seq         uint64                        // seq of the newest published event
	replay      eventReplay                   // newest published events, shared by all subscribers
	now         func() time.Time              // clock for extension rate limiters (defaults to time.Now)
	aggLimiter  *tokenBucket                  // aggregate 200/sec limiter across all extensions
	extLimiters map[uuid.UUID]*tokenBucket    // per-extension 50/sec (burst 100) limiters
}

// eventReplay is a ring of the newest published events. Their seqs are
// consecutive and end at the broadcaster's seq.
type eventReplay struct {
	events [eventReplayEvents]serviceEvent // ring storage
	head   int                             // index of the oldest event
	count  int                             // events held
	bytes  int                             // payload bytes held
}

// add appends event, evicting the oldest events past either limit. The
// newest event is always kept, even when it alone passes the byte limit.
func (r *eventReplay) add(event serviceEvent) {
	if r.count == eventReplayEvents {
		r.evict()
	}
	r.events[(r.head+r.count)%eventReplayEvents] = event
	r.count++
	r.bytes += event.replaySize()
	for r.bytes > eventReplayBytes && r.count > 1 {
		r.evict()
	}
}

// evict drops the oldest event.
func (r *eventReplay) evict() {
	r.bytes -= r.events[r.head].replaySize()
	r.events[r.head] = serviceEvent{}
	r.head = (r.head + 1) % eventReplayEvents
	r.count--
}

// after copies the newest n events, oldest first.
func (r *eventReplay) after(n int) []serviceEvent {
	if n == 0 {
		return nil
	}
	events := make([]serviceEvent, n)
	start := r.head + r.count - n
	for index := range events {
		events[index] = r.events[(start+index)%eventReplayEvents]
	}
	return events
}

// eventResume is where a new subscriber starts.
type eventResume struct {
	connected bool           // fresh subscribe: send stream.connected with seq
	replay    []serviceEvent // missed events to write before live ones
	reset     string         // stream.reset reason, or "" for none
	seq       uint64         // seq for stream.connected or stream.reset
}

// trafficRequestEvent is the JSON body of a traffic.request SSE event.
type trafficRequestEvent struct {
	ID          uuid.UUID      `json:"id"`           // request UUID
	Number      int64          `json:"number"`       // pair number in capture order (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md)
	Scheme      string         `json:"scheme"`       // http or https
	Method      string         `json:"method"`       // HTTP method
	Host        string         `json:"host"`         // request host
	Path        string         `json:"path"`         // path including query
	Metadata    map[string]any `json:"metadata"`     // request metadata
	RequestedAt time.Time      `json:"requested_at"` // when the request was made
	SitemapNode string         `json:"sitemap_node"` // name of the pair's leaf node in the sitemap
	// ClientProtocol and OriginProtocol are as pair reads show them. The
	// origin protocol is the client's until the response names another.
	ClientProtocol string `json:"client_protocol"`
	OriginProtocol string `json:"origin_protocol"`
	// Highlight is an optional highlight (1..8) set by a request hook during capture.
	Highlight *int `json:"highlight,omitempty"`
}

// trafficResponseEvent is the JSON body of a traffic.response SSE event.
type trafficResponseEvent struct {
	ID          uuid.UUID      `json:"id"`           // request UUID
	Status      string         `json:"status"`       // HTTP status text
	StatusCode  int            `json:"status_code"`  // HTTP status code
	ContentType string         `json:"content_type"` // response content type
	Length      string         `json:"length"`       // content length
	Metadata    map[string]any `json:"metadata"`     // response metadata
	RespondedAt time.Time      `json:"responded_at"` // when the response arrived
	// UpstreamProxy is the route that carried the pair, as pair reads show it.
	UpstreamProxy *trafficRoute `json:"upstream_proxy"`
	// OriginProtocol is the protocol that carried the pair to the origin,
	// left out when the pair never reached it: the request's stands.
	OriginProtocol string `json:"origin_protocol,omitempty"`
	// Streamed is a streamed pair's final streamed state, as traffic list
	// items show it; left out for any other pair.
	Streamed *streamedState `json:"streamed,omitempty"`
	// GRPCStatus is the grpc-status a gRPC or gRPC-Web pair's response
	// ended with, as pair reads show it; left out for any other pair.
	GRPCStatus *int `json:"grpc_status,omitempty"`
	// Highlight is the highlight (1..8) a response hook set during capture,
	// or null when the hook cleared the one the pair had. It is left out when
	// no response hook changed it: the request's stands.
	Highlight any `json:"highlight,omitzero"`
}

// newEventBroadcaster returns an empty broadcaster.
func newEventBroadcaster() *eventBroadcaster {
	stopping := make(chan struct{})
	return &eventBroadcaster{
		stopping:    stopping,
		endWaits:    sync.OnceFunc(func() { close(stopping) }),
		subscribers: make(map[*eventSubscriber]struct{}),
		runID:       processRunID,
		now:         time.Now,
		extLimiters: make(map[uuid.UUID]*tokenBucket),
	}
}

// resume adds a subscriber positioned after lastEventID, which is empty for a
// fresh subscribe. It reads the replay buffer and registers the subscriber
// under one lock, so no event is missed or repeated between the replay and
// the live queue. A fresh subscribe starts with stream.connected carrying the
// current seq; an id it cannot resume from gives a reset and no replay.
func (b *eventBroadcaster) resume(lastEventID string) (*eventSubscriber, eventResume) {
	subscriber := &eventSubscriber{events: make(chan serviceEvent, eventQueueSize)}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(subscriber.events)
		return subscriber, eventResume{}
	}
	b.subscribers[subscriber] = struct{}{}
	if lastEventID == "" {
		return subscriber, eventResume{connected: true, seq: b.seq}
	}
	missed, reason := b.missedLocked(lastEventID)
	if reason != "" {
		return subscriber, eventResume{reset: reason, seq: b.seq}
	}
	return subscriber, eventResume{replay: b.replay.after(missed)}
}

// missedLocked returns how many buffered events follow lastEventID, or why
// the stream cannot resume from it. The caller must hold b.mu.
func (b *eventBroadcaster) missedLocked(lastEventID string) (int, string) {
	dot := strings.LastIndexByte(lastEventID, '.')
	if dot <= 0 {
		return 0, resetInvalid
	}
	seq, err := strconv.ParseUint(lastEventID[dot+1:], 10, 64)
	if err != nil {
		return 0, resetInvalid
	}
	if lastEventID[:dot] != b.runID {
		return 0, resetRestarted
	}
	if seq > b.seq {
		return 0, resetInvalid
	}
	missed := b.seq - seq
	if missed > uint64(b.replay.count) {
		return 0, resetExpired
	}
	return int(missed), ""
}

// close removes every subscriber and rejects later publishes.
func (b *eventBroadcaster) close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	for subscriber := range b.subscribers {
		b.removeLocked(subscriber)
	}
	b.mu.Unlock()
}

// unsubscribe removes one subscriber.
func (b *eventBroadcaster) unsubscribe(subscriber *eventSubscriber) {
	b.mu.Lock()
	b.removeLocked(subscriber)
	b.mu.Unlock()
}

// publishRequest publishes a traffic.request event.
func (b *eventBroadcaster) publishRequest(request domain.ProxyRequest) {
	sitemapNode := request.SitemapNode
	if sitemapNode == "" {
		sitemapNode = domain.SitemapLeaf(request.Scheme, request.Host, request.Path)
	}
	b.publish("traffic.request", trafficRequestEvent{
		SitemapNode: sitemapNode,
		ID:          request.ID,
		Number:      request.Number,
		Scheme:      request.Scheme,
		Method:      request.Method,
		Host:        request.Host,
		Path:        request.Path,
		Metadata:    nonNilMetadata(request.Metadata),
		RequestedAt: request.RequestedAt,
		// The repository stores an empty protocol as HTTP/1.1.
		ClientProtocol: cmp.Or(request.ClientProtocol, domain.ProtocolHTTP1),
		OriginProtocol: cmp.Or(request.OriginProtocol, request.ClientProtocol, domain.ProtocolHTTP1),
		Highlight:      request.Highlight,
	})
}

// publishSitemapChanged publishes a sitemap.changed event, after which
// clients re-read the sitemap nodes they have expanded. reason is "rebuild"
// or "delete".
func (b *eventBroadcaster) publishSitemapChanged(reason string) {
	b.publish("sitemap.changed", struct {
		Reason string `json:"reason"`
	}{Reason: reason})
}

// publishResponse publishes a traffic.response event.
func (b *eventBroadcaster) publishResponse(response domain.ProxyResponse) {
	var highlight any
	if response.HighlightSet || response.Highlight != nil {
		highlight = response.Highlight // a nil *int in an any encodes as null
	}
	b.publish("traffic.response", trafficResponseEvent{
		ID:             response.ID,
		Status:         response.Status,
		StatusCode:     response.StatusCode,
		ContentType:    response.ContentType,
		Length:         response.Length,
		Metadata:       nonNilMetadata(response.Metadata),
		RespondedAt:    response.RespondedAt,
		UpstreamProxy:  trafficRouteFromDomain(response.Route),
		OriginProtocol: response.OriginProtocol,
		Streamed:       streamedStateFromDomain(response.Streamed),
		GRPCStatus:     response.GRPCStatus,
		Highlight:      highlight,
	})
}

// publish JSON-encodes payload, gives it the next seq, keeps it for replay
// and sends it to every subscriber. A subscriber whose queue is full gets
// stream.dropped in its reserved last slot and is removed.
func (b *eventBroadcaster) publish(name string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "encoding %s event: %v\n", name, err)
		return
	}
	b.enqueue(serviceEvent{name: name, data: data})
}

// publishWebSocketMessage publishes a websocket.message event whose payload can
// be encoded whole (for default subscribers and older clients) or truncated to
// a subscriber-requested prefix (with payload_size and payload_truncated).
func (b *eventBroadcaster) publishWebSocketMessage(msg webSocketMessageResponse) {
	meta, err := marshalEventJSON(msg.Metadata)
	if err != nil {
		fmt.Fprintf(os.Stderr, "encoding websocket.message metadata: %v\n", err)
		return
	}
	payload := bytes.Clone(msg.Payload)
	if payload == nil {
		payload = []byte{}
	}
	b.enqueue(serviceEvent{
		name: "websocket.message",
		wsMsg: &webSocketMessageEventData{
			ID:           msg.ID,
			ConnectionID: msg.ConnectionID,
			RequestID:    msg.RequestID,
			Direction:    msg.Direction,
			Opcode:       msg.Opcode,
			FrameCount:   msg.FrameCount,
			Compressed:   msg.Compressed,
			Payload:      payload,
			IsBinary:     msg.IsBinary,
			CreatedAt:    msg.CreatedAt,
			Metadata:     json.RawMessage(meta),
		},
	})
}

func (b *eventBroadcaster) enqueue(event serviceEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.seq++
	event.seq = b.seq
	b.replay.add(event)
	for subscriber := range b.subscribers {
		// Only publish sends, under b.mu, so the length cannot grow here.
		qlen := len(subscriber.events)
		if qlen < extensionBackpressureLen {
			subscriber.resyncQueued = false
		}
		if qlen >= eventQueueSize-1 {
			subscriber.events <- droppedEvent
			b.removeLocked(subscriber)
			continue
		}
		subscriber.events <- event
	}
}

// publishExtensionLive publishes a live-only extension event (extension.event or
// extension.log) with seq = 0 so it never receives an SSE id, never enters the
// core replay buffer, and never advances b.seq. It enforces per-extension
// (50/sec, burst 100) and aggregate (200/sec) rate limits, and drops messages
// for any subscriber whose queue is >= 50% full (512) without disconnecting it,
// coalescing a single live extension.resync marker until the queue drains.
func (b *eventBroadcaster) publishExtensionLive(extID uuid.UUID, name string, payload any) {
	data, err := marshalEventJSON(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "encoding %s event: %v\n", name, err)
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if !b.allowExtensionLiveLocked(extID) {
		return
	}

	event := serviceEvent{name: name, data: data, seq: 0}
	for subscriber := range b.subscribers {
		qlen := len(subscriber.events)
		if qlen >= extensionBackpressureLen {
			if !subscriber.resyncQueued && qlen < eventQueueSize-1 {
				subscriber.events <- resyncBackpressureEvent
				subscriber.resyncQueued = true
			}
			continue
		}
		subscriber.resyncQueued = false
		subscriber.events <- event
	}
}

func (b *eventBroadcaster) allowExtensionLiveLocked(extID uuid.UUID) bool {
	clock := b.now
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	if b.aggLimiter == nil {
		b.aggLimiter = newTokenBucket(extensionAggRatePerSec, extensionAggRateBurst, now)
	}
	if b.extLimiters == nil {
		b.extLimiters = make(map[uuid.UUID]*tokenBucket)
	}
	extBucket, ok := b.extLimiters[extID]
	if !ok {
		if len(b.extLimiters) > maxCachedExtensionLimiters {
			for k, tb := range b.extLimiters {
				tb.refill(now)
				if tb.tokens >= tb.burst {
					delete(b.extLimiters, k)
				}
			}
		}
		extBucket = newTokenBucket(extensionRatePerSec, extensionRateBurst, now)
		b.extLimiters[extID] = extBucket
	}
	if !extBucket.hasToken(now) || !b.aggLimiter.hasToken(now) {
		return false
	}
	extBucket.take()
	b.aggLimiter.take()
	return true
}

func marshalEventJSON(payload any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// removeLocked removes subscriber. The caller must hold b.mu.
func (b *eventBroadcaster) removeLocked(subscriber *eventSubscriber) {
	if _, ok := b.subscribers[subscriber]; !ok {
		return
	}
	delete(b.subscribers, subscriber)
	close(subscriber.events)
}
