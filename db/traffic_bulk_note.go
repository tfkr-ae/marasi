package db

import (
	"encoding/json"
	"fmt"
	"runtime"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// bulkNoteBatchSize caps how many pairs AppendNote or ClearNotes updates and
// reindexes in one write transaction so concurrent traffic captures and other
// writes can interleave on the writer pool between batches instead of stalling
// for the whole change. With has_note derived on read (no request row
// rewrites), 2,000-pair batches finish 100,000 pairs in ~1.4–1.7 s while
// keeping concurrent capture latency around ~40–50 ms p50 (<100 ms p95).
const bulkNoteBatchSize = 2000

// AppendNote gives every pair in sel with no note the note text, and adds a
// blank line and text to the note of every pair that has one. It returns the
// number of notes written. An empty text returns domain.ErrEmptyNote.
//
// Selections of at most bulkNoteBatchSize pairs run in one transaction. Larger
// selections resolve their target pairs once and commit in batches of
// bulkNoteBatchSize pairs ordered by id so concurrent captures can interleave
// between batches. Each batch updates notes and traffic_annotation_index
// atomically, and has_note is derived on read from notes, so a concurrent
// reader never sees a pair whose note disagrees with its has_note flag or
// search index; meanwhile, readers observe prefix progress in ascending id
// order until all batches finish.
func (repo *Repository) AppendNote(sel domain.Selection, text string) (int, error) {
	return repo.appendNoteBatched(sel, text, bulkNoteBatchSize, nil)
}

func (repo *Repository) appendNoteBatched(sel domain.Selection, text string, batchSize int, afterBatch func()) (int, error) {
	if text == "" {
		return 0, domain.ErrEmptyNote
	}
	var rest []uuid.UUID
	total, err := repo.bulkInTx(sel, func(tx *sqlx.Tx, selected string, args []any) (int, error) {
		ids, err := selectedIDs(tx, `SELECT id FROM (`+selected+`) ORDER BY id`, args)
		if err != nil {
			return 0, err
		}
		if len(ids) == 0 {
			return 0, nil
		}
		end := min(batchSize, len(ids))
		rest = ids[end:]
		return appendNoteBatch(tx, ids[:end], text)
	})
	if err != nil {
		return 0, err
	}
	for start := 0; start < len(rest); start += batchSize {
		if afterBatch != nil {
			afterBatch()
		}
		runtime.Gosched()
		chunk := rest[start:min(start+batchSize, len(rest))]
		var n int
		err := repo.inTx(func(tx *sqlx.Tx) error {
			var batchErr error
			n, batchErr = appendNoteBatch(tx, chunk, text)
			return batchErr
		})
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// ClearNotes deletes the note of every pair in sel and returns the number of
// notes deleted.
//
// Like AppendNote, selections of at most bulkNoteBatchSize noted pairs run in
// one transaction, while larger selections commit in per-pair-consistent
// batches ordered by id so concurrent captures do not stall for the whole
// change, and concurrent readers observe prefix progress in ascending id order
// until all batches finish.
func (repo *Repository) ClearNotes(sel domain.Selection) (int, error) {
	return repo.clearNotesBatched(sel, bulkNoteBatchSize, nil)
}

func (repo *Repository) clearNotesBatched(sel domain.Selection, batchSize int, afterBatch func()) (int, error) {
	var rest []uuid.UUID
	total, err := repo.bulkInTx(sel, func(tx *sqlx.Tx, selected string, args []any) (int, error) {
		ids, err := selectedIDs(tx, `SELECT request_id FROM notes WHERE request_id IN (`+selected+`) ORDER BY request_id`, args)
		if err != nil {
			return 0, err
		}
		if len(ids) == 0 {
			return 0, nil
		}
		end := min(batchSize, len(ids))
		rest = ids[end:]
		return clearNotesBatch(tx, ids[:end])
	})
	if err != nil {
		return 0, err
	}
	for start := 0; start < len(rest); start += batchSize {
		if afterBatch != nil {
			afterBatch()
		}
		runtime.Gosched()
		chunk := rest[start:min(start+batchSize, len(rest))]
		var n int
		err := repo.inTx(func(tx *sqlx.Tx) error {
			var batchErr error
			n, batchErr = clearNotesBatch(tx, chunk)
			return batchErr
		})
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// appendNoteBatch appends text to the notes of every pair in ids that still
// exists in request and rewrites their annotation index rows in tx.
func appendNoteBatch(tx *sqlx.Tx, ids []uuid.UUID, text string) (int, error) {
	idsJSON, err := encodeBatchIDs(ids)
	if err != nil {
		return 0, err
	}
	query := `INSERT INTO notes (request_id, note, created_at)
		SELECT r.id, ?, CURRENT_TIMESTAMP
		FROM json_each(?) AS batch
		JOIN request r ON r.id = batch.value
		WHERE true
		ON CONFLICT(request_id) DO UPDATE SET
			note = CASE WHEN note IS NULL OR note = '' THEN excluded.note
				ELSE note || char(10, 10) || excluded.note END,
			created_at = CURRENT_TIMESTAMP`
	count, err := execCount(tx, "appending notes", query, text, idsJSON)
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, nil
	}
	return count, reindexAnnotationsBatch(tx, idsJSON)
}

// clearNotesBatch deletes the notes of every pair in ids that still has one
// and rewrites their annotation index rows in tx.
func clearNotesBatch(tx *sqlx.Tx, ids []uuid.UUID) (int, error) {
	idsJSON, err := encodeBatchIDs(ids)
	if err != nil {
		return 0, err
	}
	var deleted []uuid.UUID
	if err := tx.Select(&deleted, `DELETE FROM notes
		WHERE request_id IN (SELECT value FROM json_each(?))
		RETURNING request_id`, idsJSON); err != nil {
		return 0, fmt.Errorf("clearing notes: %w", err)
	}
	if len(deleted) == 0 {
		return 0, nil
	}
	deletedJSON := idsJSON
	if len(deleted) < len(ids) {
		deletedJSON, err = encodeBatchIDs(deleted)
		if err != nil {
			return 0, err
		}
	}
	return len(deleted), reindexAnnotationsBatch(tx, deletedJSON)
}

func encodeBatchIDs(ids []uuid.UUID) (string, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return "", fmt.Errorf("encoding batch ids: %w", err)
	}
	return string(raw), nil
}

// selectedIDs runs query, which selects one id column, in tx.
func selectedIDs(tx *sqlx.Tx, query string, args []any) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	if err := tx.Select(&ids, query, args...); err != nil {
		return nil, fmt.Errorf("reading selected pairs: %w", err)
	}
	return ids, nil
}
