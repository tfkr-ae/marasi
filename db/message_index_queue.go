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
	Kind string    `db:"kind"`
	ID   uuid.UUID `db:"message_id"`
	Size int       `db:"size"`
}

// queueMessageIndex records that the message with kind and id needs its
// message_index row written. Call it in the transaction that captured the
// message, then call messageIndexQueued after it commits.
func queueMessageIndex(tx sqlx.Execer, kind string, id uuid.UUID) error {
	_, err := tx.Exec(`INSERT INTO message_index_pending (kind, message_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, kind, id)
	if err != nil {
		return fmt.Errorf("queueing %s message %s for the index: %w", kind, id, err)
	}
	return nil
}

// messageIndexQueued schedules a flush of the message index queue within
// indexQueueDelay, unless one is already scheduled or the repository is closed.
func (repo *Repository) messageIndexQueued() {
	queue := &repo.messageIndexQueue
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if queue.closed || queue.timer != nil {
		return
	}
	queue.timer = time.AfterFunc(indexQueueDelay, func() {
		queue.mu.Lock()
		queue.timer = nil
		closed := queue.closed
		queue.mu.Unlock()
		if closed {
			return
		}
		if err := repo.flushMessageIndexQueue(); err != nil {
			repo.messageIndexQueued()
		}
	})
}

// closeMessageIndexQueue stops scheduled flushes and indexes what is still
// queued. Messages a failed flush leaves queued are indexed when the project
// next opens.
func (repo *Repository) closeMessageIndexQueue() {
	queue := &repo.messageIndexQueue
	queue.mu.Lock()
	queue.closed = true
	if queue.timer != nil {
		queue.timer.Stop()
		queue.timer = nil
	}
	queue.mu.Unlock()
	queue.flushMu.Lock()
	defer queue.flushMu.Unlock()
	_ = repo.flushMessageIndexQueueLocked()
}

// flushMessageIndexQueue indexes every queued message in transactions capped
// by indexQueueBatchBytes. Reads that depend on message_index call it first so
// they see every message captured before them. When the queue is already empty,
// the reader-pool check avoids contending on the writer pool.
func (repo *Repository) flushMessageIndexQueue() error {
	var queued bool
	if err := repo.reader.Get(&queued, `SELECT EXISTS (SELECT 1 FROM message_index_pending)`); err != nil {
		return fmt.Errorf("checking the message index queue: %w", err)
	}
	if !queued {
		return nil
	}
	repo.messageIndexQueue.flushMu.Lock()
	defer repo.messageIndexQueue.flushMu.Unlock()
	return repo.flushMessageIndexQueueLocked()
}

func (repo *Repository) flushMessageIndexQueueLocked() error {
	for {
		remaining, failed, err := repo.flushMessageIndexBatch()
		if failed != nil {
			// The message failed for an error in its own data. It leaves the
			// queue unindexed, as the background build skips such a message,
			// and the rest of the batch is indexed without it.
			_, err = repo.writer.Exec(`DELETE FROM message_index_pending WHERE kind = ? AND message_id = ?`, failed.Kind, failed.ID)
			remaining = true
		}
		if err != nil {
			return fmt.Errorf("indexing captured messages: %w", err)
		}
		if !remaining {
			return nil
		}
	}
}

// flushMessageIndexBatch indexes queued messages, oldest first, in one
// transaction, and reports whether more remain queued. When a message fails to
// index for an error in its own data, the batch rolls back and returns that
// message; a failure of the database returns only the error.
func (repo *Repository) flushMessageIndexBatch() (bool, *pendingMessage, error) {
	var remaining bool
	var failed *pendingMessage
	err := repo.inTx(func(tx *sqlx.Tx) error {
		var pending []pendingMessage
		// message_index_pending is the outer loop of LEFT JOIN so SQLite never
		// scans websocket_messages or stream_messages when the queue is small.
		err := tx.Select(&pending, `SELECT p.kind, p.message_id,
			CASE p.kind
				WHEN 'websocket' THEN coalesce(octet_length(wm.payload), 0) + coalesce(octet_length(wm.metadata), 0)
				WHEN 'stream' THEN coalesce(octet_length(sm.payload), 0) + coalesce(octet_length(sm.metadata), 0)
				ELSE 0
			END AS size
			FROM message_index_pending p
			LEFT JOIN websocket_messages wm ON p.kind = 'websocket' AND wm.id = p.message_id
			LEFT JOIN stream_messages sm ON p.kind = 'stream' AND sm.id = p.message_id
			ORDER BY p.message_id`)
		if err != nil {
			return fmt.Errorf("reading the message index queue: %w", err)
		}
		total := 0
		for i, msg := range pending {
			if i > 0 && total+msg.Size > indexQueueBatchBytes {
				remaining = true
				break
			}
			total += msg.Size
			if err := indexMessage(tx, msg.Kind, msg.ID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				if !databaseFailure(err) {
					m := msg
					failed = &m
				}
				return err
			}
			if _, err := tx.Exec(`DELETE FROM message_index_pending WHERE kind = ? AND message_id = ?`, msg.Kind, msg.ID); err != nil {
				return err
			}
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
	var queued bool
	if err := repo.reader.Get(&queued, `SELECT EXISTS (SELECT 1 FROM message_index_pending)`); err == nil && queued {
		repo.messageIndexQueued()
	}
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
