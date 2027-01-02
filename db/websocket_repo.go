package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	MessageCount      int64          `db:"message_count"`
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
		ID:           row.ID,
		RequestID:    row.RequestID,
		State:        row.State,
		Transport:    row.Transport,
		Host:         row.Host,
		Path:         row.Path,
		StartedAt:    row.StartedAt,
		CloseCode:    row.CloseCode,
		CloseReason:  row.CloseReason,
		MessageCount: row.MessageCount,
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

	return changedRow(result, fmt.Errorf("no websocket connection found with id %s to update", conn.ID))
}

// webSocketConnectionSelect reads connections into a dbWebSocketConnection.
const webSocketConnectionSelect = `SELECT c.id, c.request_id, c.state, c.transport, c.host, c.path,
					 c.started_at, c.closed_at, c.close_code, c.close_reason,
					 c.deflate, c.removed_extensions,
					 (SELECT COUNT(*) FROM websocket_messages m WHERE m.connection_id = c.id) AS message_count
			  FROM websocket_connections c`

func (repo *Repository) GetConnection(id uuid.UUID) (*domain.WebSocketConnection, error) {
	var row dbWebSocketConnection
	query := webSocketConnectionSelect + ` WHERE c.id = ?`

	err := repo.reader.Get(&row, query, id)
	if err != nil {
		return nil, fmt.Errorf("getting websocket connection %s: %w", id, err)
	}

	return toDomainWebSocketConnection(&row)
}

func (repo *Repository) GetConnectionByRequestID(requestID uuid.UUID) (*domain.WebSocketConnection, error) {
	var row dbWebSocketConnection
	query := webSocketConnectionSelect + ` WHERE c.request_id = ?`

	err := repo.reader.Get(&row, query, requestID)
	if err != nil {
		return nil, fmt.Errorf("getting websocket connection for request %s: %w", requestID, err)
	}

	return toDomainWebSocketConnection(&row)
}

// ListConnections returns a newest-first page of connections older than cursor.
func (repo *Repository) ListConnections(cursor *uuid.UUID, limit int) ([]*domain.WebSocketConnection, *uuid.UUID, error) {
	if limit < 1 {
		return nil, nil, fmt.Errorf("listing websocket connections: limit %d is not positive", limit)
	}
	query := webSocketConnectionSelect
	var args []any
	if cursor != nil {
		query += ` WHERE c.id < ?`
		args = append(args, *cursor)
	}
	query += ` ORDER BY c.id DESC LIMIT ?`
	args = append(args, limit+1)

	var rows []dbWebSocketConnection
	if err := repo.reader.Select(&rows, query, args...); err != nil {
		return nil, nil, fmt.Errorf("listing websocket connections: %w", err)
	}
	rows, nextCursor := trimPage(rows, limit, func(row dbWebSocketConnection) uuid.UUID { return row.ID })
	items := make([]*domain.WebSocketConnection, len(rows))
	for i := range rows {
		item, err := toDomainWebSocketConnection(&rows[i])
		if err != nil {
			return nil, nil, fmt.Errorf("listing websocket connections: %w", err)
		}
		items[i] = item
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

// GetMessage returns one stored WebSocket message in full, with its upgrade
// RequestID populated, or domain.ErrWebSocketMessageNotFound when missing.
func (repo *Repository) GetMessage(id uuid.UUID) (*domain.WebSocketMessage, error) {
	var row struct {
		dbWebSocketMessage
		RequestID uuid.UUID `db:"request_id"`
	}
	query := `SELECT m.id, m.connection_id, c.request_id, m.direction, m.opcode, m.frame_count, m.compressed, m.payload, m.is_binary, m.created_at, m.metadata
			  FROM websocket_messages m
			  JOIN websocket_connections c ON c.id = m.connection_id
			  WHERE m.id = ?`
	err := repo.reader.Get(&row, query, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("getting websocket message %s: %w", id, domain.ErrWebSocketMessageNotFound)
	case err != nil:
		return nil, fmt.Errorf("getting websocket message %s: %w", id, err)
	}
	msg := toDomainWebSocketMessage(&row.dbWebSocketMessage)
	msg.RequestID = row.RequestID
	return msg, nil
}

// QueryMessages returns a newest-first page of stored WebSocket messages for
// connectionID matching q.Text, along with message_index job completeness from
// the same read snapshot. Text and regex queries flush message_index_pending
// before reading.
func (repo *Repository) QueryMessages(connectionID uuid.UUID, q domain.WebSocketMessageQuery) (domain.WebSocketMessagePage, error) {
	return repo.QueryMessagesContext(context.Background(), connectionID, q)
}

type dbWebSocketMessagePrefix struct {
	dbWebSocketMessage
	PayloadSize int64 `db:"payload_size"`
}

// QueryMessagesContext is QueryMessages for a read that stops when ctx ends.
func (repo *Repository) QueryMessagesContext(ctx context.Context, connectionID uuid.UUID, q domain.WebSocketMessageQuery) (domain.WebSocketMessagePage, error) {
	if q.Limit < 1 {
		return domain.WebSocketMessagePage{}, fmt.Errorf("listing websocket messages for connection %s: limit %d is not positive", connectionID, q.Limit)
	}
	if q.PayloadPrefix != nil && *q.PayloadPrefix < 0 {
		return domain.WebSocketMessagePage{}, fmt.Errorf("listing websocket messages for connection %s: payload prefix %d is negative", connectionID, *q.PayloadPrefix)
	}
	translated, err := translateMessageQuery(webSocketMessageScope, q.Text, connectionID)
	if err != nil {
		return domain.WebSocketMessagePage{}, err
	}
	if translated.text {
		if err := repo.flushMessageIndexQueue(); err != nil {
			return domain.WebSocketMessagePage{}, err
		}
	}

	var args []any
	var selectClause string
	if q.PayloadPrefix == nil {
		selectClause = `SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, m.payload, m.is_binary, m.created_at, m.metadata`
	} else if *q.PayloadPrefix == 0 {
		selectClause = `SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, X'' AS payload, coalesce(octet_length(m.payload), 0) AS payload_size, m.is_binary, m.created_at, m.metadata`
	} else {
		selectClause = `SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, substr(m.payload, 1, ?) AS payload, coalesce(octet_length(m.payload), 0) AS payload_size, m.is_binary, m.created_at, m.metadata`
		args = append(args, *q.PayloadPrefix)
	}

	query := selectClause + ` FROM websocket_messages m WHERE m.connection_id = ?`
	args = append(args, connectionID)
	if q.Direction != "" {
		query += ` AND m.direction = ?`
		args = append(args, q.Direction)
	}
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

	var complete map[domain.JobName]bool
	if q.PayloadPrefix == nil {
		var rows []dbWebSocketMessage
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
		rows, nextCursor := trimPage(rows, q.Limit, func(row dbWebSocketMessage) uuid.UUID { return row.ID })
		items := make([]*domain.WebSocketMessage, len(rows))
		for i := range rows {
			items[i] = toDomainWebSocketMessage(&rows[i])
		}
		return domain.WebSocketMessagePage{
			Items:      items,
			NextCursor: nextCursor,
			Complete:   complete,
		}, nil
	}

	prefix := int64(*q.PayloadPrefix)
	var rows []dbWebSocketMessagePrefix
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
	rows, nextCursor := trimPage(rows, q.Limit, func(row dbWebSocketMessagePrefix) uuid.UUID { return row.ID })
	items := make([]*domain.WebSocketMessage, len(rows))
	for i := range rows {
		msg := toDomainWebSocketMessage(&rows[i].dbWebSocketMessage)
		size := rows[i].PayloadSize
		truncated := size > prefix
		msg.PayloadSize = &size
		msg.PayloadTruncated = &truncated
		items[i] = msg
	}
	return domain.WebSocketMessagePage{
		Items:      items,
		NextCursor: nextCursor,
		Complete:   complete,
	}, nil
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
