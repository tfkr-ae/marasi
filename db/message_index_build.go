package db

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// SkippedMessageError reports that the message index build gave up on a
// WebSocket or stream message that failed to index indexPairAttempts times.
// Later batches leave the message out until the project is opened again.
type SkippedMessageError struct {
	Kind string
	ID   uuid.UUID
	Err  error
}

func (e *SkippedMessageError) Error() string {
	return fmt.Sprintf("skipped %s message %s after %d failed attempts to index it: %v", e.Kind, e.ID, indexPairAttempts, e.Err)
}

func (e *SkippedMessageError) Unwrap() error { return e.Err }

// missingMessage is one unindexed WebSocket or stream message selected for a
// backfill batch.
type missingMessage struct {
	Kind messageKind `db:"kind"`
	ID   uuid.UUID   `db:"id"`
	Size int         `db:"size"`
}

// IndexMissingMessages runs one batch of the message_index background job: it
// indexes WebSocket messages and stream messages missing from message_index,
// newest first, in one transaction, and reports whether any remain. A batch
// takes messages while their stored payload and metadata fit in maxBytes, and
// always takes at least one. Once nothing remains the job is marked complete
// and later batches do nothing.
//
// A message that fails to index rolls back the batch. After it has failed
// indexPairAttempts batches, IndexMissingMessages returns a
// *SkippedMessageError and later batches leave it out. A failure of the
// database itself is returned without counting against any message.
func (repo *Repository) IndexMissingMessages(maxBytes int) (int, bool, error) {
	repo.jobMu.Lock()
	defer repo.jobMu.Unlock()
	state := &repo.messageIndex
	indexedFrom, skipped := state.snapshot()

	var batch []missingMessage
	var remaining bool
	var failed *missingMessage
	err := repo.inTx(func(tx *sqlx.Tx) error {
		job, err := loadJob(tx, domain.JobMessageIndex)
		if err != nil {
			return fmt.Errorf("reading the %s job: %w", domain.JobMessageIndex, err)
		}
		if job.Complete {
			return nil
		}
		batch, remaining, err = missingFromMessageIndex(tx, indexedFrom, skipped, maxBytes)
		if err != nil {
			return err
		}
		for _, msg := range batch {
			if err := indexMessage(tx, msg.Kind, msg.ID); err != nil {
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
		return advanceMessageJob(tx, domain.JobMessageIndex, len(batch), remaining)
	})
	if err != nil {
		if failed != nil && state.failed(failed.ID) {
			return 0, false, &SkippedMessageError{Kind: string(failed.Kind), ID: failed.ID, Err: err}
		}
		return 0, false, fmt.Errorf("running the %s job: %w", domain.JobMessageIndex, err)
	}

	if remaining {
		state.lowerBound(batch[len(batch)-1].ID)
	}
	return len(batch), remaining, nil
}

// missingFromMessageIndex returns WebSocket and stream messages without a row
// in message_index, newest first, below indexedFrom when set and leaving out
// skipped, while their stored payload and metadata fit in maxBytes.
func missingFromMessageIndex(q sqlx.Queryer, indexedFrom *uuid.UUID, skipped []uuid.UUID, maxBytes int) ([]missingMessage, bool, error) {
	branchFilter := func(args *[]any) string {
		var clause string
		if indexedFrom != nil {
			clause += ` AND m.id < ?`
			*args = append(*args, *indexedFrom)
		}
		if len(skipped) > 0 {
			clause += ` AND m.id NOT IN (?` + strings.Repeat(", ?", len(skipped)-1) + `)`
			for _, id := range skipped {
				*args = append(*args, id)
			}
		}
		return clause
	}

	var args []any
	wsClause := branchFilter(&args)
	streamClause := branchFilter(&args)

	query := `SELECT kind, id, size FROM (
		SELECT '` + string(messageKindWebSocket) + `' AS kind, m.id AS id,
			coalesce(octet_length(m.payload), 0) + coalesce(octet_length(m.metadata), 0) AS size
		FROM websocket_messages m
		LEFT JOIN message_index_key k ON k.message_id = m.id
		WHERE (k.id IS NULL OR NOT EXISTS (SELECT 1 FROM message_index_docsize d WHERE d.id = k.id))` + wsClause + `
		UNION ALL
		SELECT '` + string(messageKindStream) + `' AS kind, m.id AS id,
			coalesce(octet_length(m.payload), 0) + coalesce(octet_length(m.metadata), 0) AS size
		FROM stream_messages m
		LEFT JOIN message_index_key k ON k.message_id = m.id
		WHERE (k.id IS NULL OR NOT EXISTS (SELECT 1 FROM message_index_docsize d WHERE d.id = k.id))` + streamClause + `
	) ORDER BY id DESC`

	rows, err := q.Queryx(query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("finding messages missing from %s: %w", domain.JobMessageIndex, err)
	}
	defer rows.Close()

	var batch []missingMessage
	total := 0
	for rows.Next() {
		var msg missingMessage
		if err := rows.StructScan(&msg); err != nil {
			return nil, false, fmt.Errorf("finding messages missing from %s: %w", domain.JobMessageIndex, err)
		}
		if len(batch) > 0 && total+msg.Size > maxBytes {
			return batch, true, nil
		}
		batch = append(batch, msg)
		total += msg.Size
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("finding messages missing from %s: %w", domain.JobMessageIndex, err)
	}
	return batch, false, nil
}
