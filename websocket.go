package marasi

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// SetWebSocketIntercept enables or disables global WebSocket message interception.
func (proxy *Proxy) SetWebSocketIntercept(enabled bool) {
	proxy.webSocketIntercept.Store(enabled)
}

// GetWebSocketIntercept reports whether global WebSocket interception is enabled.
func (proxy *Proxy) GetWebSocketIntercept() bool {
	return proxy.webSocketIntercept.Load()
}

// GetPendingWebSocketInterceptions returns snapshots of paused WebSocket messages.
func (proxy *Proxy) GetPendingWebSocketInterceptions() []domain.WebSocketMessage {
	if proxy.WebSocketInterceptor == nil {
		return []domain.WebSocketMessage{}
	}
	return proxy.WebSocketInterceptor.Pending()
}

// ResolveWebSocketInterception applies a decision to a paused WebSocket message.
func (proxy *Proxy) ResolveWebSocketInterception(
	messageID uuid.UUID,
	decision marasiws.InterceptionDecision,
) error {
	if proxy.WebSocketInterceptor == nil {
		return errors.New("websocket interceptor not configured")
	}
	err := proxy.WebSocketInterceptor.Resolve(messageID, decision)
	if err == nil {
		proxy.forgetCheckpoint(messageID)
	}
	return err
}

// OpenWebSockets returns the number of open recorded WebSocket connections.
// Out-of-scope WebSockets and other opaque upgrades are not counted.
func (proxy *Proxy) OpenWebSockets() int {
	if proxy == nil || proxy.WebSocketRegistry == nil {
		return 0
	}
	return proxy.WebSocketRegistry.Count()
}

// GetWebSocketConnection returns live connection state for an upgrade request ID.
func (proxy *Proxy) GetWebSocketConnection(requestID uuid.UUID) (domain.WebSocketConnection, bool) {
	if proxy.WebSocketRegistry == nil {
		return domain.WebSocketConnection{}, false
	}
	connection, exists := proxy.WebSocketRegistry.GetByRequestID(requestID)
	if !exists {
		return domain.WebSocketConnection{}, false
	}

	if proxy.WebSocketRepo != nil {
		record, err := proxy.WebSocketRepo.GetConnectionByRequestID(requestID)
		if err == nil && record != nil {
			return *record, true
		}
	}

	closeCode, closeReason := connection.CloseDetails()
	return domain.WebSocketConnection{
		ID:          connection.ID,
		RequestID:   connection.RequestID,
		State:       "open",
		CloseCode:   closeCode,
		CloseReason: closeReason,
	}, true
}

// GetWebSocketMessages returns persisted messages for an upgrade request ID.
func (proxy *Proxy) GetWebSocketMessages(requestID uuid.UUID) ([]*domain.WebSocketMessage, error) {
	if proxy.WebSocketRepo == nil {
		return nil, ErrWebSocketRepositoryNotSet
	}
	return proxy.WebSocketRepo.GetMessagesByRequestID(requestID)
}

// InjectWebSocketMessage injects a message into a live connection.
// direction must be client or server. With permessage-deflate the message is
// compressed by the leg's compressor unless options.NeverCompress is set.
func (proxy *Proxy) InjectWebSocketMessage(
	requestID uuid.UUID,
	direction string,
	opcode int,
	payload []byte,
	options marasiws.InjectOptions,
) (domain.WebSocketMessage, error) {
	if proxy.WebSocketRegistry == nil {
		return domain.WebSocketMessage{}, fmt.Errorf("%w: %s", ErrWebSocketConnectionNotFound, requestID)
	}
	connection, exists := proxy.WebSocketRegistry.GetByRequestID(requestID)
	if !exists {
		return domain.WebSocketMessage{}, fmt.Errorf("%w: %s", ErrWebSocketConnectionNotFound, requestID)
	}

	switch direction {
	case marasiws.DirectionFromClient, marasiws.DirectionFromServer:
		return connection.Inject(direction, opcode, payload, options)
	default:
		return domain.WebSocketMessage{}, fmt.Errorf("%w: %q", ErrWebSocketDirection, direction)
	}
}

// CloseWebSocket closes a live connection identified by its upgrade request ID.
// A code of 0 is treated as normal closure 1000.
func (proxy *Proxy) CloseWebSocket(requestID uuid.UUID, code int, reason string) error {
	if proxy.WebSocketRegistry == nil {
		return fmt.Errorf("%w: %s", ErrWebSocketConnectionNotFound, requestID)
	}
	connection, exists := proxy.WebSocketRegistry.GetByRequestID(requestID)
	if !exists {
		return fmt.Errorf("%w: %s", ErrWebSocketConnectionNotFound, requestID)
	}
	if code == 0 {
		code = 1000
	}
	return connection.Close(code, reason)
}

// CloseWebSockets closes every live WebSocket connection, and every other
// upgraded connection.
func (proxy *Proxy) CloseWebSockets(code int, reason string) error {
	return proxy.closeWebSockets(code, reason, false)
}

// CloseWebSocketsAndFlush normally closes live WebSockets, closes every other
// upgraded connection, and flushes their persistence updates.
func (proxy *Proxy) CloseWebSocketsAndFlush() error {
	return proxy.closeWebSockets(marasiws.CloseNormalClosure, "", true)
}

func (proxy *Proxy) closeWebSockets(code int, reason string, flush bool) error {
	closePayload, err := marasiws.EncodeClosePayload(code, reason)
	if err != nil {
		return fmt.Errorf("encoding websocket close payload: %w", err)
	}

	proxy.webSocketLifecycleMu.Lock()
	defer proxy.webSocketLifecycleMu.Unlock()

	proxy.opaqueRelays.Range(func(relay, _ any) bool {
		relay.(*opaqueRelay).startClose(closePayload)
		return true
	})
	if proxy.WebSocketRegistry == nil {
		proxy.webSocketSessions.Wait()
		return nil
	}

	closeErr := proxy.WebSocketRegistry.CloseAll(code, reason)
	proxy.webSocketSessions.Wait()
	if !flush {
		return closeErr
	}

	proxy.flushDBWrites()
	return closeErr
}

var errWebSocketsClosing = errors.New("proxy websockets closing")

// runWebSocketSessionWithRelease registers a connection, emits lifecycle events, and runs the relay.
func (proxy *Proxy) runWebSocketSessionWithRelease(connection *marasiws.Connection, record domain.WebSocketConnection, release func()) error {
	if connection.ID != record.ID {
		return fmt.Errorf(
			"websocket connection ID mismatch: %s != %s",
			connection.ID,
			record.ID,
		)
	}

	if connection.RequestID != record.RequestID {
		return fmt.Errorf(
			"websocket request ID mismatch: %s != %s",
			connection.RequestID,
			record.RequestID,
		)
	}

	var registered bool
	defer func() {
		if registered {
			proxy.WebSocketRegistry.Remove(connection.ID)
			proxy.webSocketSessions.Done()
		}
	}()

	runErr := connection.RunAfter(func() error {
		proxy.webSocketLifecycleMu.RLock()
		if proxy.webSocketsClosing {
			proxy.webSocketLifecycleMu.RUnlock()
			return errWebSocketsClosing
		}
		proxy.webSocketSessions.Add(1)
		if err := proxy.WebSocketRegistry.Add(connection); err != nil {
			proxy.webSocketSessions.Done()
			proxy.webSocketLifecycleMu.RUnlock()
			return fmt.Errorf("registering websocket connection: %w", err)
		}
		proxy.webSocketLifecycleMu.RUnlock()
		registered = true
		if release != nil {
			release()
		}

		if record.StartedAt.IsZero() {
			record.StartedAt = time.Now()
		}
		record.State = "open"
		record.ClosedAt = nil

		openRecord := record
		proxy.queueDBWrite(&openRecord)

		if proxy.OnWebSocketOpen != nil {
			_ = proxy.OnWebSocketOpen(openRecord)
		}
		return nil
	})
	if errors.Is(runErr, errWebSocketsClosing) {
		_ = connection.Close(marasiws.CloseGoingAway, "Proxy shutting down")
		return nil
	}
	if !registered {
		return runErr
	}

	closeCode, closeReason := connection.CloseDetails()
	closedAt := time.Now()

	closedRecord := record
	closedRecord.State = "closed"
	closedRecord.ClosedAt = &closedAt
	closedRecord.CloseCode = closeCode
	closedRecord.CloseReason = closeReason
	closedRecord.MessageCount = connection.MessageCount()

	if runErr != nil && closedRecord.CloseCode == 0 {
		closedRecord.State = "error"
		closedRecord.CloseCode = 1006
	}

	connection.PublishClosedRecord(closedRecord)
	if proxy.OnWebSocketClose != nil {
		_ = proxy.OnWebSocketClose(closedRecord)
	}

	_ = proxy.updateWebSocketRequestState(connection.RequestID, closedRecord.State)
	proxy.queueDBWrite(&domain.WebSocketConnectionUpdate{
		Connection: closedRecord,
	})

	return runErr
}

// markDroppedWebSocketHandshake records websocket.state dropped on an upgrade
// request whose response a user or extension dropped. A handshake the proxy
// rejected keeps the failed state it already recorded.
func (proxy *Proxy) markDroppedWebSocketHandshake(pair *Pair) {
	if pair.webSocketFailed || !marasiws.IsUpgradeRequest(pair.Request) || pair.ID == uuid.Nil {
		return
	}
	proxy.endWebSocketHandshake(pair.ID, "dropped")
}

// endWebSocketHandshake stores websocket.state failed or dropped on an upgrade
// that will not open, then announces it, so a client reading the pair on the
// announcement sees the new state.
func (proxy *Proxy) endWebSocketHandshake(requestID uuid.UUID, state string) {
	if err := proxy.updateWebSocketRequestState(requestID, state); err != nil {
		return
	}
	if proxy.OnWebSocketHandshakeEnded != nil {
		proxy.OnWebSocketHandshakeEnded(requestID, state)
	}
}

// webSocketRequestState is a queued websocket.state change for an upgrade
// request. The DB writer applies it after the request insert queued before
// it, then closes done.
type webSocketRequestState struct {
	requestID uuid.UUID
	state     string
	err       error
	done      chan struct{}
}

// updateWebSocketRequestState merges websocket.state into the request metadata
// row. The row is inserted by the DB writer, so the change goes through the
// same queue and lands after it. It returns once the change is stored, with
// the error it has already written as a proxy log.
func (proxy *Proxy) updateWebSocketRequestState(requestID uuid.UUID, state string) error {
	if proxy.TrafficRepo == nil {
		return nil
	}

	var err error
	if proxy.dbWriterStarted.Load() && proxy.DBWriteChannel != nil {
		change := &webSocketRequestState{requestID: requestID, state: state, done: make(chan struct{})}
		if proxy.queueDBWrite(change) && proxy.awaitDBWrite(change.done) {
			err = change.err
		}
	} else {
		err = proxy.applyWebSocketRequestState(requestID, state)
	}
	if err != nil {
		_ = proxy.WriteLog("ERROR", err.Error())
	}
	return err
}

// applyWebSocketRequestState writes websocket.state into the request metadata row.
func (proxy *Proxy) applyWebSocketRequestState(requestID uuid.UUID, state string) error {
	metadata, err := proxy.TrafficRepo.GetMetadata(requestID)
	if err != nil {
		return fmt.Errorf("getting metadata for websocket request %s: %w", requestID, err)
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	metadata["websocket.state"] = state

	if err := proxy.TrafficRepo.UpdateMetadata(metadata, requestID); err != nil {
		return fmt.Errorf("updating websocket state metadata for %s: %w", requestID, err)
	}
	return nil
}
