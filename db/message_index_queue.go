package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// pendingMessage identifies one message queued in message_index_pending.
type pendingMessage struct {
	Kind messageKind `db:"kind"`
	ID   uuid.UUID   `db:"message_id"`
}

// queueMessageIndex records that the message with kind and id needs its
// message_index row written. Call it in the transaction that captured the
// message, then call messageIndexQueued after it commits.
func queueMessageIndex(tx sqlx.Execer, kind messageKind, id uuid.UUID) error {
	_, err := tx.Exec(`INSERT INTO message_index_pending (kind, message_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, kind, id)
	if err != nil {
		return fmt.Errorf("queueing %s message %s for the index: %w", kind, id, err)
	}
	return nil
}

// messageIndexQueuePageSize bounds how many pending IDs each flush iteration
// reads from message_index_pending so a large burst (such as hundreds of
// thousands of WebSocket messages) never triggers O(N^2) queue scans.
const messageIndexQueuePageSize = 512

// messageIndexQueueLiveTxBudget caps how long a single background flush writer
// transaction may hold the SQLite writer lock before yielding so live proxy
// capture (InsertStreamMessage, InsertMessage, InsertRequest) never stalls even
// under heavy load or the race detector.
const messageIndexQueueLiveTxBudget = 50 * time.Millisecond

// messageIndexQueueCloseBudget bounds how long Repository.Close spends draining
// message_index_pending on shutdown. Normal sessions drain completely in
// milliseconds; an extreme backlog stops cleanly and resumes on next open.
const messageIndexQueueCloseBudget = 5 * time.Second

// messageIndexQueued schedules a flush of the message index queue within
// indexQueueDelay, unless one is already scheduled or the repository is closed.
func (repo *Repository) messageIndexQueued() {
	repo.messageIndexQueue.schedule(repo.flushMessageIndexQueueBackground)
}

// closeMessageIndexQueue stops scheduled flushes and indexes queued messages
// within messageIndexQueueCloseBudget. Messages left queued are indexed when
// the project next opens.
func (repo *Repository) closeMessageIndexQueue() {
	repo.messageIndexQueue.close(func() error {
		return repo.flushMessageIndexQueueWithBudget(messageIndexQueueCloseBudget)
	})
}

// flushMessageIndexQueue indexes every queued message in transactions capped
// by indexQueueBatchBytes. Reads that depend on message_index call it first so
// they see every message captured before them. When the queue is already empty,
// the reader-pool check avoids contending on the writer pool.
func (repo *Repository) flushMessageIndexQueue() error {
	return repo.messageIndexQueue.flushIfPending(
		repo.reader,
		`SELECT EXISTS (SELECT 1 FROM message_index_pending)`,
		"the message index queue",
		func() error { return repo.flushMessageIndexQueueWithBudget(0) },
	)
}

// flushMessageIndexQueueBackground drains one bounded slice of
// message_index_pending per timer tick and re-schedules when more remain, so a
// sustained message firehose never starves live capture or delays shutdown.
func (repo *Repository) flushMessageIndexQueueBackground() error {
	var remaining bool
	err := repo.messageIndexQueue.flushIfPending(
		repo.reader,
		`SELECT EXISTS (SELECT 1 FROM message_index_pending)`,
		"the message index queue",
		func() error {
			if repo.messageIndexQueue.isClosed() {
				return nil
			}
			var batchErr error
			remaining, batchErr = repo.flushMessageIndexStep(messageIndexQueueLiveTxBudget)
			return batchErr
		},
	)
	if err != nil {
		return err
	}
	if remaining && !repo.messageIndexQueue.isClosed() {
		repo.messageIndexQueued()
	}
	return nil
}

// flushMessageIndexQueueWithBudget drains message_index_pending until empty or
// until totalBudget (when > 0) elapses.
func (repo *Repository) flushMessageIndexQueueWithBudget(totalBudget time.Duration) error {
	var deadline time.Time
	if totalBudget > 0 {
		deadline = time.Now().Add(totalBudget)
	}
	for {
		remaining, err := repo.flushMessageIndexStep(0)
		if err != nil {
			return err
		}
		if !remaining {
			return nil
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return nil
		}
	}
}

// flushMessageIndexStep runs one bounded batch from message_index_pending,
// dropping any single message whose own data fails to decode without wedging
// the queue, and reports whether more rows remain queued.
func (repo *Repository) flushMessageIndexStep(txBudget time.Duration) (bool, error) {
	remaining, failed, err := repo.flushMessageIndexBatch(txBudget)
	if failed != nil {
		// The message failed for an error in its own data. It leaves the
		// queue unindexed, as the background build skips such a message,
		// and the rest of the batch is indexed without it.
		_, err = repo.writer.Exec(`DELETE FROM message_index_pending WHERE kind = ? AND message_id = ?`, failed.Kind, failed.ID)
		remaining = true
	}
	if err != nil {
		return false, fmt.Errorf("indexing captured messages: %w", err)
	}
	return remaining, nil
}

func preparedMessageTextBytes(p preparedMessageIndex) int {
	n := 0
	if s, ok := p.payload.(string); ok {
		n += len(s)
	}
	if s, ok := p.metadata.(string); ok {
		n += len(s)
	}
	return n
}

// flushMessageIndexBatch prepares a bounded page of queued messages on the
// reader pool in batched queries (keeping protobuf decoding and payload reading
// off the writer lock), then writes their message_index rows in one fast writer
// transaction capped by indexQueueBatchBytes and txBudget (when > 0), reporting
// whether more remain queued.
func (repo *Repository) flushMessageIndexBatch(txBudget time.Duration) (bool, *pendingMessage, error) {
	var pending []pendingMessage
	// ORDER BY kind, message_id matches message_index_pending's WITHOUT ROWID
	// primary key so SQLite stops after messageIndexQueuePageSize rows instead
	// of scanning and sorting the whole queue.
	err := repo.reader.Select(&pending, `SELECT kind, message_id FROM message_index_pending ORDER BY kind, message_id LIMIT ?`, messageIndexQueuePageSize)
	if err != nil {
		return false, nil, fmt.Errorf("reading the message index queue: %w", err)
	}
	if len(pending) == 0 {
		return false, nil, nil
	}

	remaining := len(pending) == messageIndexQueuePageSize
	wsRows, streamRows, err := repo.fetchPendingMessagesBatch(pending)
	if err != nil {
		return false, nil, err
	}

	type batchEntry struct {
		pending  pendingMessage
		idStr    string
		prepared preparedMessageIndex
		missing  bool
	}
	batch := make([]batchEntry, 0, len(pending))
	total := 0
	prepStart := time.Now()
	for i, msg := range pending {
		if i > 0 && (total >= indexQueueBatchBytes || (txBudget > 0 && time.Since(prepStart) >= txBudget)) {
			remaining = true
			break
		}
		var (
			p       preparedMessageIndex
			prepErr error
			found   bool
		)
		switch msg.Kind {
		case messageKindWebSocket:
			if row, ok := wsRows[msg.ID]; ok {
				found = true
				p, prepErr = buildPreparedWebSocketMessage(row)
			}
		case messageKindStream:
			if row, ok := streamRows[msg.ID]; ok {
				found = true
				p, prepErr = buildPreparedStreamMessage(row)
			}
		default:
			p, prepErr = prepareMessageIndex(repo.reader, msg.Kind, msg.ID)
			found = !errors.Is(prepErr, sql.ErrNoRows)
		}
		if !found {
			batch = append(batch, batchEntry{pending: msg, idStr: msg.ID.String(), missing: true})
			continue
		}
		if prepErr != nil {
			if !databaseFailure(prepErr) {
				m := msg
				return false, &m, nil
			}
			return false, nil, prepErr
		}
		textBytes := preparedMessageTextBytes(p)
		if i > 0 && total+textBytes > indexQueueBatchBytes {
			remaining = true
			break
		}
		total += textBytes
		batch = append(batch, batchEntry{pending: msg, idStr: msg.ID.String(), prepared: p})
	}

	var failed *pendingMessage
	err = repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		txStart := time.Now()
		written := 0
		var delArgs [2]driver.NamedValue
		var chkArgs [1]driver.NamedValue
		var chkDest [1]driver.Value
		var keyArgs [4]driver.NamedValue
		var selArgs [1]driver.NamedValue
		var selDest [1]driver.Value
		var idxArgs [3]driver.NamedValue

		for _, entry := range batch {
			if txBudget > 0 && written > 0 && time.Since(txStart) >= txBudget {
				remaining = true
				break
			}
			delArgs[0] = nv(1, string(entry.pending.Kind))
			delArgs[1] = nv(2, entry.idStr)
			res, err := fw.exec(ctx, sqlDeleteMessagePending, delArgs[:])
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected == 0 || entry.missing {
				continue
			}
			p := entry.prepared
			reqStr := p.requestID.String()
			if p.needsResponseCheck {
				chkArgs[0] = nv(1, reqStr)
				ok, err := fw.queryRow(ctx, sqlCheckStreamHasResponse, chkArgs[:], chkDest[:])
				if err != nil {
					return err
				}
				if ok && asInt64(chkDest[0]) != 0 {
					refreshed, err := fw.refreshStreamMessageIndex(ctx, entry.idStr)
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					if err != nil {
						if !databaseFailure(err) {
							m := entry.pending
							failed = &m
						}
						return err
					}
					p = refreshed
				}
			}

			var connArg driver.Value
			if p.connectionID != nil {
				connArg = p.connectionID.String()
			}
			keyArgs[0] = nv(1, string(p.kind))
			keyArgs[1] = nv(2, entry.idStr)
			keyArgs[2] = nv(3, reqStr)
			keyArgs[3] = nv(4, connArg)
			keyRes, err := fw.exec(ctx, sqlInsertMessageIndexKey, keyArgs[:])
			if err != nil {
				if !databaseFailure(err) {
					m := entry.pending
					failed = &m
				}
				return err
			}
			var keyID int64
			if keyAff, _ := keyRes.RowsAffected(); keyAff == 1 {
				keyID, _ = keyRes.LastInsertId()
			}
			if keyID <= 0 {
				selArgs[0] = nv(1, entry.idStr)
				ok, err := fw.queryRow(ctx, sqlSelectMessageIndexKey, selArgs[:], selDest[:])
				if err != nil || !ok {
					if err == nil {
						err = sql.ErrNoRows
					}
					if !databaseFailure(err) {
						m := entry.pending
						failed = &m
					}
					return err
				}
				keyID = asInt64(selDest[0])
			}

			idxArgs[0] = nv(1, keyID)
			idxArgs[1] = nv(2, p.payload)
			idxArgs[2] = nv(3, p.metadata)
			if _, err := fw.exec(ctx, sqlWriteMessageIndex, idxArgs[:]); err != nil {
				if !databaseFailure(err) {
					m := entry.pending
					failed = &m
				}
				return err
			}
			written++
		}
		return nil
	})
	if failed != nil {
		return false, failed, nil
	}
	return remaining, nil, err
}

func (repo *Repository) fetchPendingMessagesBatch(pending []pendingMessage) (map[uuid.UUID]storedWebSocketMessage, map[uuid.UUID]storedStreamMessage, error) {
	var wsIDs, streamIDs []any
	for _, m := range pending {
		switch m.Kind {
		case messageKindWebSocket:
			wsIDs = append(wsIDs, m.ID)
		case messageKindStream:
			streamIDs = append(streamIDs, m.ID)
		}
	}
	var wsMap map[uuid.UUID]storedWebSocketMessage
	if len(wsIDs) > 0 {
		wsMap = make(map[uuid.UUID]storedWebSocketMessage, len(wsIDs))
		for start := 0; start < len(wsIDs); start += multiRowChunkSize {
			end := min(start+multiRowChunkSize, len(wsIDs))
			chunk := wsIDs[start:end]
			var rows []storedWebSocketMessage
			query := `SELECT m.id, m.connection_id, c.request_id, m.payload, m.metadata
				FROM websocket_messages m
				JOIN websocket_connections c ON c.id = m.connection_id
				WHERE m.id IN (?` + strings.Repeat(", ?", len(chunk)-1) + `)`
			if err := repo.reader.Select(&rows, query, chunk...); err != nil {
				return nil, nil, fmt.Errorf("reading pending websocket messages: %w", err)
			}
			for _, r := range rows {
				wsMap[r.ID] = r
			}
		}
	}
	var streamMap map[uuid.UUID]storedStreamMessage
	if len(streamIDs) > 0 {
		streamMap = make(map[uuid.UUID]storedStreamMessage, len(streamIDs))
		for start := 0; start < len(streamIDs); start += multiRowChunkSize {
			end := min(start+multiRowChunkSize, len(streamIDs))
			chunk := streamIDs[start:end]
			var rows []storedStreamMessage
			query := `SELECT m.id, m.request_id, m.direction, m.payload, m.compressed, m.metadata,
				r.request_raw, r.response_raw, r.content_type
				FROM stream_messages m
				JOIN request r ON r.id = m.request_id
				WHERE m.id IN (?` + strings.Repeat(", ?", len(chunk)-1) + `)`
			if err := repo.reader.Select(&rows, query, chunk...); err != nil {
				return nil, nil, fmt.Errorf("reading pending stream messages: %w", err)
			}
			for _, r := range rows {
				streamMap[r.ID] = r
			}
		}
	}
	return wsMap, streamMap, nil
}

func buildPreparedWebSocketMessage(msg storedWebSocketMessage) (preparedMessageIndex, error) {
	metadata, err := messageMetadataColumn.webSocketText(msg.Payload, msg.Metadata)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading metadata of websocket message %s: %w", msg.ID, err)
	}
	connID := msg.ConnectionID
	return preparedMessageIndex{
		kind:         messageKindWebSocket,
		messageID:    msg.ID,
		requestID:    msg.RequestID,
		connectionID: &connID,
		payload:      webSocketMessageIndexPayload(msg.Payload),
		metadata:     metadata,
	}, nil
}

func buildPreparedStreamMessage(msg storedStreamMessage) (preparedMessageIndex, error) {
	metadata, meta, err := parseMessageMetadata(msg.Metadata)
	if err != nil {
		return preparedMessageIndex{}, fmt.Errorf("reading metadata of stream message %s: %w", msg.ID, err)
	}
	isResponse := msg.Direction == domain.StreamDirectionResponse
	contentType := stream.HeadContentType(msg.RequestRaw, msg.ResponseRaw, msg.ResponseContentType.String, isResponse)
	needsResponseCheck := isResponse && len(msg.ResponseRaw) == 0 && msg.ResponseContentType.String == ""
	return preparedMessageIndex{
		kind:               messageKindStream,
		messageID:          msg.ID,
		requestID:          msg.RequestID,
		payload:            streamMessageIndexPayload(contentType, msg.Payload, msg.Compressed, meta),
		metadata:           metadata,
		needsResponseCheck: needsResponseCheck,
	}, nil
}

const sqlSelectStreamMessageForIndex = `SELECT m.id, m.request_id, m.direction, m.payload, m.compressed, m.metadata,
	r.request_raw, r.response_raw, r.content_type
	FROM stream_messages m
	JOIN request r ON r.id = m.request_id
	WHERE m.id = ?`

func (fw *fastWriter) refreshStreamMessageIndex(ctx context.Context, idStr string) (preparedMessageIndex, error) {
	var args [1]driver.NamedValue
	args[0] = nv(1, idStr)
	var dest [9]driver.Value
	ok, err := fw.queryRow(ctx, sqlSelectStreamMessageForIndex, args[:], dest[:])
	if err != nil {
		return preparedMessageIndex{}, err
	}
	if !ok {
		return preparedMessageIndex{}, sql.ErrNoRows
	}
	id, err := uuid.Parse(asString(dest[0]))
	if err != nil {
		return preparedMessageIndex{}, err
	}
	reqID, err := uuid.Parse(asString(dest[1]))
	if err != nil {
		return preparedMessageIndex{}, err
	}
	return buildPreparedStreamMessage(storedStreamMessage{
		ID:                  id,
		RequestID:           reqID,
		Direction:           asString(dest[2]),
		Payload:             asBytes(dest[3]),
		Compressed:          asInt64(dest[4]) != 0,
		Metadata:            asNullString(dest[5]),
		RequestRaw:          asBytes(dest[6]),
		ResponseRaw:         asBytes(dest[7]),
		ResponseContentType: asNullString(dest[8]),
	})
}

// resumeMessageIndexQueue schedules a flush when the project holds messages a
// previous run queued but never indexed.
func (repo *Repository) resumeMessageIndexQueue() {
	repo.messageIndexQueue.resumeIfPending(repo.reader, `SELECT EXISTS (SELECT 1 FROM message_index_pending)`, repo.flushMessageIndexQueueBackground)
}

// indexQueuedMessagesUpTo indexes, in tx, any queued messages whose parent pair
// has an id at or below asOf. Mirrors indexQueuedUpTo for messages arriving
// between bulkInTx's pre-flush and its transaction.
func indexQueuedMessagesUpTo(tx *sqlx.Tx, asOf uuid.UUID) error {
	var queued []pendingMessage
	err := tx.Select(&queued, `SELECT p.kind, p.message_id
		FROM message_index_pending p
		LEFT JOIN websocket_messages wm ON p.kind = 'websocket' AND wm.id = p.message_id
		LEFT JOIN websocket_connections wc ON wc.id = wm.connection_id
		LEFT JOIN stream_messages sm ON p.kind = 'stream' AND sm.id = p.message_id
		WHERE (p.kind = 'websocket' AND wc.request_id <= ?)
		   OR (p.kind = 'stream' AND sm.request_id <= ?)
		ORDER BY p.message_id`, asOf, asOf)
	if err != nil {
		return fmt.Errorf("reading the message index queue: %w", err)
	}
	for _, msg := range queued {
		if err := indexMessage(tx, msg.Kind, msg.ID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			if databaseFailure(err) {
				return err
			}
			return &domain.SelectionIncompleteError{Jobs: []domain.JobName{domain.JobMessageIndex}}
		}
		if _, err := tx.Exec(`DELETE FROM message_index_pending WHERE kind = ? AND message_id = ?`, msg.Kind, msg.ID); err != nil {
			return err
		}
	}
	return nil
}
