package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.WebSocketRepository = (*Repository)(nil)

type dbWebSocketConnection struct {
	ID          uuid.UUID    `db:"id"`
	RequestID   uuid.UUID    `db:"request_id"`
	State       string       `db:"state"`
	Transport   string       `db:"transport"`
	Host        string       `db:"host"`
	Path        string       `db:"path"`
	StartedAt   time.Time    `db:"started_at"`
	ClosedAt    sql.NullTime `db:"closed_at"`
	CloseCode   int          `db:"close_code"`
	CloseReason string       `db:"close_reason"`
	// Deflate is the negotiated permessage-deflate configuration as JSON, or NULL.
	Deflate           sql.NullString `db:"deflate"`
	RemovedExtensions StringArray    `db:"removed_extensions"`
}

// dbWebSocketDeflate is the stored JSON form of domain.WebSocketDeflate.
type dbWebSocketDeflate struct {
	ServerNoContextTakeover bool `json:"server_no_context_takeover"`
	ClientNoContextTakeover bool `json:"client_no_context_takeover"`
	ServerMaxWindowBits     int  `json:"server_max_window_bits"`
	ClientMaxWindowBits     int  `json:"client_max_window_bits"`
}

type dbWebSocketMessage struct {
	ID           uuid.UUID `db:"id"`
	ConnectionID uuid.UUID `db:"connection_id"`
	Direction    string    `db:"direction"`
	Opcode       int       `db:"opcode"`
	FrameCount   int       `db:"frame_count"`
	Compressed   bool      `db:"compressed"`
	Payload      []byte    `db:"payload"`
	IsBinary     int       `db:"is_binary"`
	CreatedAt    time.Time `db:"created_at"`
	Metadata     Metadata  `db:"metadata"`
}

func fromDomainWebSocketConnection(c *domain.WebSocketConnection) (*dbWebSocketConnection, error) {
	row := &dbWebSocketConnection{
		RemovedExtensions: StringArray(c.RemovedExtensions),
		ID:                c.ID,
		RequestID:         c.RequestID,
		State:             c.State,
		Transport:         c.Transport,
		Host:              c.Host,
		Path:              c.Path,
		StartedAt:         c.StartedAt,
		CloseCode:         c.CloseCode,
		CloseReason:       c.CloseReason,
	}

	if c.ClosedAt != nil {
		row.ClosedAt = sql.NullTime{Time: *c.ClosedAt, Valid: true}
	}

	if c.Deflate != nil {
		deflate, err := json.Marshal(dbWebSocketDeflate(*c.Deflate))
		if err != nil {
			return nil, fmt.Errorf("encoding websocket deflate parameters: %w", err)
		}
		row.Deflate = sql.NullString{String: string(deflate), Valid: true}
	}

	return row, nil
}

func toDomainWebSocketConnection(row *dbWebSocketConnection) (*domain.WebSocketConnection, error) {
	c := &domain.WebSocketConnection{
		ID:          row.ID,
		RequestID:   row.RequestID,
		State:       row.State,
		Transport:   row.Transport,
		Host:        row.Host,
		Path:        row.Path,
		StartedAt:   row.StartedAt,
		CloseCode:   row.CloseCode,
		CloseReason: row.CloseReason,
	}

	if row.ClosedAt.Valid {
		t := row.ClosedAt.Time
		c.ClosedAt = &t
	}

	if len(row.RemovedExtensions) > 0 {
		c.RemovedExtensions = []string(row.RemovedExtensions)
	}

	if row.Deflate.Valid {
		var deflate dbWebSocketDeflate
		if err := json.Unmarshal([]byte(row.Deflate.String), &deflate); err != nil {
			return nil, fmt.Errorf("decoding websocket deflate parameters of connection %s: %w", row.ID, err)
		}
		params := domain.WebSocketDeflate(deflate)
		c.Deflate = &params
	}

	return c, nil
}

func fromDomainWebSocketMessage(msg *domain.WebSocketMessage) *dbWebSocketMessage {
	isBinary := 0

	if msg.IsBinary {
		isBinary = 1
	}

	return &dbWebSocketMessage{
		ID:           msg.ID,
		ConnectionID: msg.ConnectionID,
		Direction:    msg.Direction,
		Opcode:       msg.Opcode,
		FrameCount:   msg.FrameCount,
		Compressed:   msg.Compressed,
		Payload:      msg.Payload,
		IsBinary:     isBinary,
		CreatedAt:    msg.CreatedAt,
		Metadata:     Metadata(msg.Metadata),
	}
}

func toDomainWebSocketMessage(row *dbWebSocketMessage) *domain.WebSocketMessage {
	return &domain.WebSocketMessage{
		ID:           row.ID,
		ConnectionID: row.ConnectionID,
		Direction:    row.Direction,
		Opcode:       row.Opcode,
		FrameCount:   row.FrameCount,
		Compressed:   row.Compressed,
		Payload:      row.Payload,
		IsBinary:     row.IsBinary != 0,
		CreatedAt:    row.CreatedAt,
		Metadata:     map[string]any(row.Metadata),
	}
}

func (repo *Repository) InsertConnection(conn *domain.WebSocketConnection) error {
	row, err := fromDomainWebSocketConnection(conn)
	if err != nil {
		return fmt.Errorf("inserting websocket connection %s: %w", conn.ID, err)
	}
	query := `INSERT INTO websocket_connections(
				id, request_id, state, transport, host, path,
				started_at, closed_at, close_code, close_reason,
				deflate, removed_extensions
			  ) VALUES (
				:id, :request_id, :state, :transport, :host, :path,
				:started_at, :closed_at, :close_code, :close_reason,
				:deflate, :removed_extensions
			  )`

	_, err = repo.writer.NamedExec(query, row)
	if err != nil {
		return fmt.Errorf("inserting websocket connection %s: %w", conn.ID, err)
	}

	return nil
}

func (repo *Repository) UpdateConnection(conn *domain.WebSocketConnection) error {
	var closedAt sql.NullTime
	if conn.ClosedAt != nil {
		closedAt = sql.NullTime{Time: *conn.ClosedAt, Valid: true}
	}

	query := `UPDATE websocket_connections SET
				state = :state,
				closed_at = :closed_at,
				close_code = :close_code,
				close_reason = :close_reason
			  WHERE id = :id`

	result, err := repo.writer.NamedExec(query, map[string]any{
		"id":           conn.ID,
		"state":        conn.State,
		"closed_at":    closedAt,
		"close_code":   conn.CloseCode,
		"close_reason": conn.CloseReason,
	})

	if err != nil {
		return fmt.Errorf("updating websocket connection %s: %w", conn.ID, err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected for websocket connection %s: %w", conn.ID, err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no websocket connection found with id %s to update", conn.ID)
	}

	return nil
}

func (repo *Repository) GetConnection(id uuid.UUID) (*domain.WebSocketConnection, error) {
	var row dbWebSocketConnection
	query := `SELECT id, request_id, state, transport, host, path,
					 started_at, closed_at, close_code, close_reason,
					 deflate, removed_extensions
			  FROM websocket_connections
			  WHERE id = ?`

	err := repo.reader.Get(&row, query, id)
	if err != nil {
		return nil, fmt.Errorf("getting websocket connection %s: %w", id, err)
	}

	return toDomainWebSocketConnection(&row)
}

func (repo *Repository) GetConnectionByRequestID(requestID uuid.UUID) (*domain.WebSocketConnection, error) {
	var row dbWebSocketConnection
	query := `SELECT id, request_id, state, transport, host, path,
					 started_at, closed_at, close_code, close_reason,
					 deflate, removed_extensions
			  FROM websocket_connections
			  WHERE request_id = ?`

	err := repo.reader.Get(&row, query, requestID)
	if err != nil {
		return nil, fmt.Errorf("getting websocket connection for request %s: %w", requestID, err)
	}

	return toDomainWebSocketConnection(&row)
}

// ListConnections returns a newest-first page of connections older than cursor.
func (repo *Repository) ListConnections(cursor *uuid.UUID, limit int) ([]*domain.WebSocketConnection, *uuid.UUID, error) {
	query := `SELECT id, request_id, state, transport, host, path,
					 started_at, closed_at, close_code, close_reason,
					 deflate, removed_extensions
			  FROM websocket_connections`
	var args []any
	if cursor != nil {
		query += ` WHERE id < ?`
		args = append(args, *cursor)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)

	var rows []dbWebSocketConnection
	if err := repo.reader.Select(&rows, query, args...); err != nil {
		return nil, nil, fmt.Errorf("listing websocket connections: %w", err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	items := make([]*domain.WebSocketConnection, len(rows))
	for i := range rows {
		item, err := toDomainWebSocketConnection(&rows[i])
		if err != nil {
			return nil, nil, fmt.Errorf("listing websocket connections: %w", err)
		}
		items[i] = item
	}
	var nextCursor *uuid.UUID
	if hasMore {
		id := items[len(items)-1].ID
		nextCursor = &id
	}
	return items, nextCursor, nil
}

func (repo *Repository) InsertMessage(msg *domain.WebSocketMessage) error {
	row := fromDomainWebSocketMessage(msg)
	query := `INSERT INTO websocket_messages(
				id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata
			  ) VALUES (
				:id, :connection_id, :direction, :opcode, :frame_count, :compressed, :payload, :is_binary, :created_at, :metadata
			  )`

	err := repo.inTx(func(tx *sqlx.Tx) error {
		if _, err := tx.NamedExec(query, row); err != nil {
			return fmt.Errorf("inserting websocket message %s: %w", msg.ID, err)
		}
		if err := queueMessageIndex(tx, messageKindWebSocket, msg.ID); err != nil {
			return err
		}
		return advanceMessageHighWater(tx, msg.ID)
	})
	if err != nil {
		return err
	}
	repo.messageIndexQueued()
	return nil
}

func (repo *Repository) GetMessage(id uuid.UUID) (*domain.WebSocketMessage, error) {
	var row dbWebSocketMessage
	query := `SELECT id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata
			  FROM websocket_messages
			  WHERE id = ?`

	err := repo.reader.Get(&row, query, id)
	if err != nil {
		return nil, fmt.Errorf("getting websocket message %s: %w", id, err)
	}

	return toDomainWebSocketMessage(&row), nil
}

func (repo *Repository) GetMessages(connectionID uuid.UUID) ([]*domain.WebSocketMessage, error) {
	var rows []dbWebSocketMessage
	query := `SELECT id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata
			  FROM websocket_messages
			  WHERE connection_id = ?
			  ORDER BY id ASC`

	err := repo.reader.Select(&rows, query, connectionID)
	if err != nil {
		return nil, fmt.Errorf("getting websocket messages for connection %s: %w", connectionID, err)
	}

	messages := make([]*domain.WebSocketMessage, len(rows))
	for i := range rows {
		messages[i] = toDomainWebSocketMessage(&rows[i])
	}

	return messages, nil
}

// ListMessages returns a newest-first page of stored WebSocket messages older than cursor.
func (repo *Repository) ListMessages(connectionID uuid.UUID, cursor *uuid.UUID, limit int) ([]*domain.WebSocketMessage, *uuid.UUID, error) {
	page, err := repo.QueryMessages(connectionID, domain.WebSocketMessageQuery{
		Cursor: cursor,
		Limit:  limit,
	})
	if err != nil {
		return nil, nil, err
	}
	return page.Items, page.NextCursor, nil
}

// QueryMessages returns a newest-first page of stored WebSocket messages for
// connectionID matching q.Text, along with message_index job completeness from
// the same read snapshot. Text and regex queries flush message_index_pending
// before reading.
func (repo *Repository) QueryMessages(connectionID uuid.UUID, q domain.WebSocketMessageQuery) (domain.WebSocketMessagePage, error) {
	return repo.QueryMessagesContext(context.Background(), connectionID, q)
}

// QueryMessagesContext is QueryMessages for a read that stops when ctx ends.
func (repo *Repository) QueryMessagesContext(ctx context.Context, connectionID uuid.UUID, q domain.WebSocketMessageQuery) (domain.WebSocketMessagePage, error) {
	translated, err := translateMessageQuery(webSocketMessageScope, q.Text, connectionID)
	if err != nil {
		return domain.WebSocketMessagePage{}, err
	}
	if translated.text {
		if err := repo.flushMessageIndexQueue(); err != nil {
			return domain.WebSocketMessagePage{}, err
		}
	}

	query := `SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, m.payload, m.is_binary, m.created_at, m.metadata
			  FROM websocket_messages m WHERE m.connection_id = ?`
	args := []any{connectionID}
	if translated.where != "" {
		query += ` AND (` + translated.where + `)`
		args = append(args, translated.args...)
	}
	if q.Cursor != nil {
		query += ` AND m.id < ?`
		args = append(args, *q.Cursor)
	}
	query += ` ORDER BY m.id DESC LIMIT ?`
	args = append(args, q.Limit+1)

	var rows []dbWebSocketMessage
	var complete map[domain.JobName]bool
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		jobs, err := jobCompleteness(tx, domain.JobMessageIndex)
		if err != nil {
			return err
		}
		complete = jobs
		return tx.SelectContext(ctx, &rows, query, args...)
	})
	if err != nil {
		return domain.WebSocketMessagePage{}, fmt.Errorf("listing websocket messages for connection %s: %w", connectionID, err)
	}
	hasMore := len(rows) > q.Limit
	if hasMore {
		rows = rows[:q.Limit]
	}
	items := make([]*domain.WebSocketMessage, len(rows))
	for i := range rows {
		items[i] = toDomainWebSocketMessage(&rows[i])
	}
	var nextCursor *uuid.UUID
	if hasMore {
		id := items[len(items)-1].ID
		nextCursor = &id
	}
	return domain.WebSocketMessagePage{
		Items:      items,
		NextCursor: nextCursor,
		Complete:   complete,
	}, nil
}

func (repo *Repository) CountMessages(connectionID uuid.UUID) (int, error) {
	var count int
	query := `SELECT COUNT(*) FROM websocket_messages WHERE connection_id = ?`

	err := repo.reader.Get(&count, query, connectionID)
	if err != nil {
		return 0, fmt.Errorf("counting websocket messages for connection %s: %w", connectionID, err)
	}

	return count, nil
}

func (repo *Repository) GetMessagesByRequestID(requestID uuid.UUID) ([]*domain.WebSocketMessage, error) {
	var rows []dbWebSocketMessage
	query := `SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, m.payload, m.is_binary, m.created_at, m.metadata
			  FROM websocket_messages m
			  JOIN websocket_connections c ON c.id = m.connection_id
			  WHERE c.request_id = ?
			  ORDER BY m.id ASC`

	err := repo.reader.Select(&rows, query, requestID)
	if err != nil {
		return nil, fmt.Errorf("getting websocket messages for request %s: %w", requestID, err)
	}

	messages := make([]*domain.WebSocketMessage, len(rows))
	for i := range rows {
		messages[i] = toDomainWebSocketMessage(&rows[i])
	}

	return messages, nil
}
