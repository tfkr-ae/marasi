package db

import (
	"database/sql"
	"errors"
	"fmt"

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

// messageIndexQueued schedules a flush of the message index queue within
// indexQueueDelay, unless one is already scheduled or the repository is closed.
func (repo *Repository) messageIndexQueued() {
	repo.messageIndexQueue.schedule(repo.flushMessageIndexQueue)
}

// closeMessageIndexQueue stops scheduled flushes and indexes what is still
// queued. Messages a failed flush leaves queued are indexed when the project
// next opens.
func (repo *Repository) closeMessageIndexQueue() {
	repo.messageIndexQueue.close(repo.flushMessageIndexQueueLocked)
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

// messageIndexQueueBatchBytes bounds how many indexed text bytes one flush
// transaction writes to FTS5 before releasing the SQLite writer lock so live
// capture writes (InsertStreamMessage, InsertMessage, InsertRequest) never
// stall behind a large FTS5 batch. Small messages still batch dozens per
// transaction; large payloads (such as 16–256 KB messages or hex-dumped
// protobuf) flush one at a time between writer turns.
const messageIndexQueueBatchBytes = 32 << 10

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

// flushMessageIndexBatch prepares a size-capped batch of queued messages on the
// reader pool (keeping protobuf decoding and payload reading off the writer
// lock), then writes their message_index rows in one brief writer transaction
// and reports whether more remain queued. When a message fails to index for an
// error in its own data, that message is returned so the caller can drop it
// from the queue; a failure of the database returns only the error.
func (repo *Repository) flushMessageIndexBatch() (bool, *pendingMessage, error) {
	var pending []pendingMessage
	err := repo.reader.Select(&pending, `SELECT kind, message_id FROM message_index_pending ORDER BY message_id`)
	if err != nil {
		return false, nil, fmt.Errorf("reading the message index queue: %w", err)
	}
	if len(pending) == 0 {
		return false, nil, nil
	}

	var remaining bool
	type batchEntry struct {
		pending  pendingMessage
		prepared preparedMessageIndex
		missing  bool
	}
	batch := make([]batchEntry, 0, min(len(pending), 64))
	total := 0
	for i, msg := range pending {
		if i > 0 && total >= messageIndexQueueBatchBytes {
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
		if i > 0 && total+textBytes > messageIndexQueueBatchBytes {
			remaining = true
			break
		}
		total += textBytes
		batch = append(batch, batchEntry{pending: msg, prepared: p})
	}

	var failed *pendingMessage
	err = repo.inTx(func(tx *sqlx.Tx) error {
		for _, entry := range batch {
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
	repo.messageIndexQueue.resumeIfPending(repo.reader, `SELECT EXISTS (SELECT 1 FROM message_index_pending)`, repo.flushMessageIndexQueue)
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
