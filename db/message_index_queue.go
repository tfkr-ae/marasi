package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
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
		return repo.flushMessageIndexQueueWithBudget(messageIndexQueueCloseBudget, 0)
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
		repo.flushMessageIndexQueueLocked,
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

func (repo *Repository) flushMessageIndexQueueLocked() error {
	return repo.flushMessageIndexQueueWithBudget(0, 0)
}

// flushMessageIndexQueueWithBudget drains message_index_pending until empty or
// until totalBudget (when > 0) elapses.
func (repo *Repository) flushMessageIndexQueueWithBudget(totalBudget, txBudget time.Duration) error {
	var deadline time.Time
	if totalBudget > 0 {
		deadline = time.Now().Add(totalBudget)
	}
	for {
		remaining, err := repo.flushMessageIndexStep(txBudget)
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
// reader pool (keeping protobuf decoding and payload reading off the writer
// lock), then writes their message_index rows in one writer transaction capped
// by indexQueueBatchBytes and txBudget (when > 0), reporting whether more
// remain queued.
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
	type batchEntry struct {
		pending  pendingMessage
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
		p, err := prepareMessageIndex(repo.reader, msg.Kind, msg.ID)
		if errors.Is(err, sql.ErrNoRows) {
			batch = append(batch, batchEntry{pending: msg, missing: true})
			continue
		}
		if err != nil {
			if !databaseFailure(err) {
				m := msg
				return false, &m, nil
			}
			return false, nil, err
		}
		textBytes := preparedMessageTextBytes(p)
		if i > 0 && total+textBytes > indexQueueBatchBytes {
			remaining = true
			break
		}
		total += textBytes
		batch = append(batch, batchEntry{pending: msg, prepared: p})
	}

	var failed *pendingMessage
	err = repo.inTx(func(tx *sqlx.Tx) error {
		txStart := time.Now()
		written := 0
		for _, entry := range batch {
			if txBudget > 0 && written > 0 && time.Since(txStart) >= txBudget {
				remaining = true
				break
			}
			res, err := tx.Exec(`DELETE FROM message_index_pending WHERE kind = ? AND message_id = ?`, entry.pending.Kind, entry.pending.ID)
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
			if p.needsResponseCheck {
				var hasResponse bool
				if err := tx.Get(&hasResponse, `SELECT coalesce(content_type, '') != '' OR coalesce(octet_length(response_raw), 0) > 0 FROM request WHERE id = ?`, p.requestID); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if hasResponse {
					refreshed, err := prepareMessageIndex(tx, p.kind, p.messageID)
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
			if err := writePreparedMessageIndex(tx, p); err != nil {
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
