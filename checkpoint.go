package marasi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/rawhttp"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

var (
	// ErrCheckpointNotFound is returned when a Checkpoint item is missing or already resolved.
	ErrCheckpointNotFound = errors.New("checkpoint item not found")
	// ErrCheckpointExists is returned when a Checkpoint id is already pending.
	ErrCheckpointExists = errors.New("checkpoint item already pending")
	// ErrInterceptResponseNotAllowed is returned when intercept_response is set on a non-request item.
	ErrInterceptResponseNotAllowed = errors.New("intercept_response is only valid for request items")
)

// CheckpointForward is the optional edit applied when forwarding a pending Checkpoint item.
type CheckpointForward struct {
	// Raw replaces the dumped HTTP request or response when non-nil.
	Raw *[]byte
	// InterceptResponse holds the matching response after a request forward.
	InterceptResponse bool
	// Payload replaces the WebSocket frame payload, or the stream message
	// payload, when non-nil.
	Payload *[]byte
	// Text replaces the stream message payload with what its text form
	// encodes to when non-nil (stream.TextSubject.Edit): a protobuf
	// message's named form re-encoded from its schema, or its protobuf
	// text form. Text equal to the message's text is no edit. It is
	// refused with ErrStreamText alongside Payload.
	Text *string
	// Form is the form Text is in. "" means the form the message's text
	// is read in: named when a schema matches and the payload parses,
	// protoscope otherwise.
	Form stream.Form
	// Opcode replaces the WebSocket frame opcode when non-nil.
	Opcode *int
}

type pendingHTTP struct {
	item              domain.CheckpointItem
	req               *http.Request
	res               *http.Response
	done              chan struct{}
	dropped           bool
	interceptResponse bool
	rebuiltReq        *http.Request
	rebuiltRes        *http.Response
	// edit reads an edit through the codec for a message the engine read
	// from the wire; nil rebuilds it with net/http.
	edit *checkpointEdit
	// ended is what the request's engine runs as the hold ends (holdHooks).
	ended func()
}

// release ends the hold: the engine is told, then the held message goes on.
// The caller has taken pending out of the pending items.
func (pending *pendingHTTP) release() {
	if pending.ended != nil {
		pending.ended()
	}
	close(pending.done)
}

type httpHoldResult struct {
	dropped           bool
	interceptResponse bool
	rebuiltReq        *http.Request
	rebuiltRes        *http.Response
}

type checkpointState struct {
	mu          sync.Mutex
	http        map[uuid.UUID]*pendingHTTP
	stream      map[uuid.UUID]*pendingStream
	order       []uuid.UUID
	wsConn      map[uuid.UUID]uuid.UUID
	holdStarted chan struct{}
	// now stamps each HTTP hold; tests replace it to pin the time.
	now func() time.Time
}

func newCheckpointState() *checkpointState {
	return &checkpointState{
		http:        make(map[uuid.UUID]*pendingHTTP),
		stream:      make(map[uuid.UUID]*pendingStream),
		wsConn:      make(map[uuid.UUID]uuid.UUID),
		holdStarted: make(chan struct{}),
		now:         time.Now,
	}
}

func (state *checkpointState) signalHoldStarted() {
	close(state.holdStarted)
	state.holdStarted = make(chan struct{})
}

func cloneCheckpointItem(item domain.CheckpointItem) domain.CheckpointItem {
	item.Raw = bytes.Clone(item.Raw)
	item.Payload = bytes.Clone(item.Payload)
	item.Metadata = maps.Clone(item.Metadata)
	if item.Flags != nil {
		flags := *item.Flags
		item.Flags = &flags
	}
	return item
}

// CheckpointItemFromWebSocket returns the Checkpoint item for a held
// WebSocket message.
func CheckpointItemFromWebSocket(message domain.WebSocketMessage) domain.CheckpointItem {
	return domain.CheckpointItem{
		ID:           message.ID,
		Type:         domain.CheckpointTypeWebSocket,
		Payload:      bytes.Clone(message.Payload),
		Opcode:       message.Opcode,
		Direction:    message.Direction,
		ConnectionID: message.ConnectionID,
		RequestID:    message.RequestID,
		FrameCount:   message.FrameCount,
		Compressed:   message.Compressed,
		Metadata:     maps.Clone(message.Metadata),
		// A message is held at most once, right after the proxy reads it and
		// runs its hooks, so the time the proxy observed it stands for its hold.
		InterceptedAt: message.CreatedAt,
	}
}

func removeCheckpointID(order []uuid.UUID, id uuid.UUID) []uuid.UUID {
	return slices.DeleteFunc(order, func(existing uuid.UUID) bool {
		return existing == id
	})
}

// SetIntercept enables or disables global HTTP Checkpoint.
func (proxy *Proxy) SetIntercept(enabled bool) {
	proxy.httpIntercept.Store(enabled)
}

// GetIntercept reports whether global HTTP Checkpoint is enabled.
func (proxy *Proxy) GetIntercept() bool {
	return proxy.httpIntercept.Load()
}

// CheckpointHoldStarted returns a channel closed when the next Checkpoint item
// becomes pending. A hold replaces the channel, so callers must re-check
// HasPendingCheckpoint after receiving.
func (proxy *Proxy) CheckpointHoldStarted() <-chan struct{} {
	state := proxy.checkpoint
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.holdStarted
}

// HasPendingCheckpoint reports whether any HTTP, WebSocket or stream Checkpoint item is pending.
func (proxy *Proxy) HasPendingCheckpoint() bool {
	if proxy.httpPendingCount() != 0 {
		return true
	}
	return len(proxy.GetPendingWebSocketInterceptions()) != 0
}

func (proxy *Proxy) httpPendingCount() int {
	if proxy.checkpoint == nil {
		return 0
	}
	proxy.checkpoint.mu.Lock()
	defer proxy.checkpoint.mu.Unlock()
	return len(proxy.checkpoint.http) + len(proxy.checkpoint.stream)
}

// CheckpointItems returns pending HTTP, WebSocket and stream items in hold order, oldest first.
func (proxy *Proxy) CheckpointItems() []domain.CheckpointItem {
	if proxy.checkpoint == nil {
		return []domain.CheckpointItem{}
	}

	wsByID := make(map[uuid.UUID]domain.CheckpointItem)
	for _, message := range proxy.GetPendingWebSocketInterceptions() {
		wsByID[message.ID] = CheckpointItemFromWebSocket(message)
	}

	proxy.checkpoint.mu.Lock()
	defer proxy.checkpoint.mu.Unlock()

	items := make([]domain.CheckpointItem, 0, len(proxy.checkpoint.order))
	seen := make(map[uuid.UUID]struct{}, len(proxy.checkpoint.order))
	for _, id := range proxy.checkpoint.order {
		seen[id] = struct{}{}
		if pending, ok := proxy.checkpoint.http[id]; ok {
			items = append(items, cloneCheckpointItem(pending.item))
			continue
		}
		if pending, ok := proxy.checkpoint.stream[id]; ok {
			items = append(items, pending.read())
			continue
		}
		if item, ok := wsByID[id]; ok {
			items = append(items, item)
		}
	}
	for id, item := range wsByID {
		if _, ok := seen[id]; ok {
			continue
		}
		items = append(items, item)
	}
	return items
}

// GetCheckpoint returns one pending Checkpoint item.
func (proxy *Proxy) GetCheckpoint(id uuid.UUID) (domain.CheckpointItem, bool) {
	if proxy.checkpoint != nil {
		proxy.checkpoint.mu.Lock()
		pending, ok := proxy.checkpoint.http[id]
		if ok {
			item := cloneCheckpointItem(pending.item)
			proxy.checkpoint.mu.Unlock()
			return item, true
		}
		if pending, ok := proxy.checkpoint.stream[id]; ok {
			item := pending.read()
			proxy.checkpoint.mu.Unlock()
			return item, true
		}
		proxy.checkpoint.mu.Unlock()
	}

	for _, message := range proxy.GetPendingWebSocketInterceptions() {
		if message.ID == id {
			return CheckpointItemFromWebSocket(message), true
		}
	}
	return domain.CheckpointItem{}, false
}

// ForwardCheckpoint dequeues a pending item and forwards it with optional edits.
func (proxy *Proxy) ForwardCheckpoint(id uuid.UUID, fwd CheckpointForward) error {
	if fwd.InterceptResponse {
		item, ok := proxy.GetCheckpoint(id)
		if !ok {
			return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
		}
		if item.Type != domain.CheckpointTypeRequest {
			return ErrInterceptResponseNotAllowed
		}
	}

	if err := proxy.forwardHTTP(id, fwd); err == nil || !errors.Is(err, ErrCheckpointNotFound) {
		return err
	}
	if proxy.checkpoint != nil {
		if err := proxy.forwardStream(id, fwd); err == nil || !errors.Is(err, ErrCheckpointNotFound) {
			return err
		}
	}
	return proxy.forwardWebSocket(id, fwd)
}

// DropCheckpoint dequeues a pending item without sending it.
func (proxy *Proxy) DropCheckpoint(id uuid.UUID) error {
	if err := proxy.dropHTTP(id); err == nil || !errors.Is(err, ErrCheckpointNotFound) {
		return err
	}
	if proxy.checkpoint != nil {
		if err := proxy.dropStream(id); err == nil || !errors.Is(err, ErrCheckpointNotFound) {
			return err
		}
	}
	return proxy.dropWebSocket(id)
}

// DropAllCheckpoint unblocks every pending HTTP, WebSocket and stream item as drop.
// It returns the items it actually removed.
func (proxy *Proxy) DropAllCheckpoint() []domain.CheckpointItem {
	var httpPending []*pendingHTTP
	var streamPending []*pendingStream
	if proxy.checkpoint != nil {
		proxy.checkpoint.mu.Lock()
		httpPending = make([]*pendingHTTP, 0, len(proxy.checkpoint.http))
		for id, pending := range proxy.checkpoint.http {
			pending.dropped = true
			httpPending = append(httpPending, pending)
			delete(proxy.checkpoint.http, id)
		}
		streamPending = proxy.checkpoint.dropAllStreams()
		proxy.checkpoint.order = nil
		clear(proxy.checkpoint.wsConn)
		proxy.checkpoint.mu.Unlock()
	}

	removed := make([]domain.CheckpointItem, 0, len(httpPending))
	for _, pending := range httpPending {
		removed = append(removed, cloneCheckpointItem(pending.item))
		pending.release()
	}
	for _, pending := range streamPending {
		removed = append(removed, cloneCheckpointItem(pending.item))
		close(pending.done)
	}
	if proxy.WebSocketInterceptor != nil {
		for _, message := range proxy.WebSocketInterceptor.CancelAll() {
			removed = append(removed, CheckpointItemFromWebSocket(message))
		}
	}
	return removed
}

// holdHTTPRequest holds a request until it is forwarded or dropped. edit
// reads a forward's raw text, or is nil to rebuild it with net/http.
func (proxy *Proxy) holdHTTPRequest(id uuid.UUID, raw []byte, req *http.Request, edit *checkpointEdit) (httpHoldResult, error) {
	return proxy.holdHTTP(domain.CheckpointItem{
		ID:   id,
		Type: domain.CheckpointTypeRequest,
		Raw:  bytes.Clone(raw),
	}, req, nil, edit)
}

// holdHTTPResponse is holdHTTPRequest for a response.
func (proxy *Proxy) holdHTTPResponse(id uuid.UUID, raw []byte, res *http.Response, edit *checkpointEdit) (httpHoldResult, error) {
	return proxy.holdHTTP(domain.CheckpointItem{
		ID:   id,
		Type: domain.CheckpointTypeResponse,
		Raw:  bytes.Clone(raw),
	}, nil, res, edit)
}

func (proxy *Proxy) holdHTTP(item domain.CheckpointItem, req *http.Request, res *http.Response, edit *checkpointEdit) (httpHoldResult, error) {
	if proxy.checkpoint == nil {
		proxy.checkpoint = newCheckpointState()
	}

	item.InterceptedAt = proxy.checkpoint.now()
	pending := &pendingHTTP{
		item: item,
		req:  req,
		res:  res,
		done: make(chan struct{}),
		edit: edit,
	}
	if req != nil {
		if hooks, ok := req.Context().Value(holdHooksKey{}).(holdHooks); ok {
			hooks.started()
			pending.ended = hooks.ended
		}
	}

	proxy.checkpoint.mu.Lock()
	if _, exists := proxy.checkpoint.http[item.ID]; exists {
		proxy.checkpoint.mu.Unlock()
		return httpHoldResult{}, fmt.Errorf("%w: %s", ErrCheckpointExists, item.ID)
	}
	proxy.checkpoint.http[item.ID] = pending
	proxy.checkpoint.order = append(proxy.checkpoint.order, item.ID)
	proxy.checkpoint.signalHoldStarted()
	notify := proxy.OnIntercept
	proxy.checkpoint.mu.Unlock()

	if notify != nil {
		_ = notify(cloneCheckpointItem(item))
	}

	select {
	case <-pending.done:
	case <-checkpointHoldContext(req, res).Done():
		proxy.abandonHTTP(pending)
		<-pending.done
	}
	return httpHoldResult{
		dropped:           pending.dropped,
		interceptResponse: pending.interceptResponse,
		rebuiltReq:        pending.rebuiltReq,
		rebuiltRes:        pending.rebuiltRes,
	}, nil
}

// holdHooks is what a request's engine runs as Checkpoint starts to hold the
// request, and as the hold ends, before the request goes on: an HTTP/2
// stream is passed over by the streams behind it while it is held, so the
// hold blocks only its own stream.
type holdHooks struct {
	started, ended func()
}

type holdHooksKey struct{}

// withHoldHooks returns ctx with hooks run around a hold of its request.
func withHoldHooks(ctx context.Context, hooks holdHooks) context.Context {
	return context.WithValue(ctx, holdHooksKey{}, hooks)
}

// checkpointHoldContext returns the context that ends an HTTP hold: the request's,
// or for a response the context of the response's request.
func checkpointHoldContext(req *http.Request, res *http.Response) context.Context {
	if req != nil {
		return req.Context()
	}
	if res != nil && res.Request != nil {
		return res.Request.Context()
	}
	return context.Background()
}

// waitHTTPHoldsEnded waits until no HTTP item with one of ids is held. A
// launch's pair id is its launch id, so this waits for launches' holds.
func (proxy *Proxy) waitHTTPHoldsEnded(ids []uuid.UUID) {
	if proxy.checkpoint == nil {
		return
	}
	for _, id := range ids {
		proxy.checkpoint.mu.Lock()
		pending, ok := proxy.checkpoint.http[id]
		proxy.checkpoint.mu.Unlock()
		if ok {
			<-pending.done
		}
	}
}

// abandonHTTP drops a held item whose client left. A forward or drop that already
// removed it wins, and the abandon does nothing.
func (proxy *Proxy) abandonHTTP(pending *pendingHTTP) {
	id := pending.item.ID
	proxy.checkpoint.mu.Lock()
	if proxy.checkpoint.http[id] != pending {
		proxy.checkpoint.mu.Unlock()
		return
	}
	pending.dropped = true
	delete(proxy.checkpoint.http, id)
	proxy.checkpoint.order = removeCheckpointID(proxy.checkpoint.order, id)
	notify := proxy.OnCheckpointAbandoned
	proxy.checkpoint.mu.Unlock()
	pending.release()

	if notify != nil {
		_ = notify(cloneCheckpointItem(pending.item))
	}
}

func (proxy *Proxy) forwardHTTP(id uuid.UUID, fwd CheckpointForward) error {
	if proxy.checkpoint == nil {
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}

	proxy.checkpoint.mu.Lock()
	pending, ok := proxy.checkpoint.http[id]
	if !ok {
		proxy.checkpoint.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}

	raw := pending.item.Raw
	if fwd.Raw != nil {
		raw = *fwd.Raw
	}

	var err error
	switch pending.item.Type {
	case domain.CheckpointTypeRequest:
		if pending.edit != nil {
			err = pending.edit.rebuild(raw)
		} else {
			pending.rebuiltReq, err = rawhttp.RebuildRequest(raw, pending.req)
		}
		if err != nil {
			proxy.checkpoint.mu.Unlock()
			return fmt.Errorf("%w: %w", ErrRebuildRequest, err)
		}
	case domain.CheckpointTypeResponse:
		if pending.edit != nil {
			err = pending.edit.rebuild(raw)
		} else {
			pending.rebuiltRes, err = rawhttp.RebuildResponse(raw, pending.res.Request)
		}
		if err != nil {
			proxy.checkpoint.mu.Unlock()
			return fmt.Errorf("%w: %w", ErrRebuildResponse, err)
		}
	default:
		proxy.checkpoint.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}

	pending.dropped = false
	pending.interceptResponse = fwd.InterceptResponse
	delete(proxy.checkpoint.http, id)
	proxy.checkpoint.order = removeCheckpointID(proxy.checkpoint.order, id)
	proxy.checkpoint.mu.Unlock()
	pending.release()
	return nil
}

func (proxy *Proxy) dropHTTP(id uuid.UUID) error {
	if proxy.checkpoint == nil {
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}

	proxy.checkpoint.mu.Lock()
	pending, ok := proxy.checkpoint.http[id]
	if !ok {
		proxy.checkpoint.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}
	pending.dropped = true
	delete(proxy.checkpoint.http, id)
	proxy.checkpoint.order = removeCheckpointID(proxy.checkpoint.order, id)
	proxy.checkpoint.mu.Unlock()
	pending.release()
	return nil
}

func (proxy *Proxy) forwardWebSocket(id uuid.UUID, fwd CheckpointForward) error {
	item, ok := proxy.GetCheckpoint(id)
	if !ok || item.Type != domain.CheckpointTypeWebSocket {
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}

	decision := marasiws.InterceptionDecision{
		Resume:  true,
		Opcode:  item.Opcode,
		Payload: bytes.Clone(item.Payload),
	}
	if fwd.Opcode != nil {
		decision.Opcode = *fwd.Opcode
	}
	if fwd.Payload != nil {
		decision.Payload = bytes.Clone(*fwd.Payload)
	}
	return mapWebSocketResolveError(id, proxy.ResolveWebSocketInterception(id, decision))
}

func (proxy *Proxy) dropWebSocket(id uuid.UUID) error {
	item, ok := proxy.GetCheckpoint(id)
	if !ok || item.Type != domain.CheckpointTypeWebSocket {
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}
	return mapWebSocketResolveError(id, proxy.ResolveWebSocketInterception(id, marasiws.InterceptionDecision{Resume: false}))
}

func mapWebSocketResolveError(id uuid.UUID, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, marasiws.ErrInterceptionNotFound) {
		return fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
	}
	return err
}

func (proxy *Proxy) noteWebSocketHold(message *marasiws.Message) {
	if proxy.checkpoint == nil {
		proxy.checkpoint = newCheckpointState()
	}
	proxy.checkpoint.mu.Lock()
	defer proxy.checkpoint.mu.Unlock()
	if _, exists := proxy.checkpoint.wsConn[message.ID]; exists {
		return
	}
	proxy.checkpoint.wsConn[message.ID] = message.ConnectionID
	proxy.checkpoint.order = append(proxy.checkpoint.order, message.ID)
	proxy.checkpoint.signalHoldStarted()
}

func (proxy *Proxy) forgetCheckpoint(id uuid.UUID) {
	if proxy.checkpoint == nil {
		return
	}
	proxy.checkpoint.mu.Lock()
	defer proxy.checkpoint.mu.Unlock()
	delete(proxy.checkpoint.wsConn, id)
	proxy.checkpoint.order = removeCheckpointID(proxy.checkpoint.order, id)
}

// abandonWebSocketCheckpoint drops the messages held for a connection that closed
// (docs/adr/2026-10-13-checkpoint-hold-ends-when-its-client-leaves.md) and reports each through OnCheckpointAbandoned. Removal happens under
// the interceptor lock, so a forward or drop that resolved a message first wins.
func (proxy *Proxy) abandonWebSocketCheckpoint(connectionID uuid.UUID) {
	var abandoned []domain.WebSocketMessage
	if proxy.WebSocketInterceptor != nil {
		abandoned = proxy.WebSocketInterceptor.CancelConnection(connectionID)
	}
	if proxy.checkpoint == nil {
		return
	}
	proxy.checkpoint.mu.Lock()
	for messageID, heldConnectionID := range proxy.checkpoint.wsConn {
		if heldConnectionID != connectionID {
			continue
		}
		delete(proxy.checkpoint.wsConn, messageID)
		proxy.checkpoint.order = removeCheckpointID(proxy.checkpoint.order, messageID)
	}
	notify := proxy.OnCheckpointAbandoned
	proxy.checkpoint.mu.Unlock()

	if notify == nil {
		return
	}
	for _, message := range abandoned {
		_ = notify(CheckpointItemFromWebSocket(message))
	}
}
