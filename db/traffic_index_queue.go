package db

import (
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// indexQueueDelay is how long a captured pair may wait in
// traffic_index_pending before the repository indexes it, when no text query
// indexes it first (docs/adr/2026-10-09-traffic-index-builds-in-the-background.md).
const indexQueueDelay = 250 * time.Millisecond

// indexQueueBatchBytes caps the stored text one indexing transaction takes
// from the queue, so a burst of large bodies does not hold the project's
// single connection for long. A pair larger than the cap is indexed alone.
const indexQueueBatchBytes = 4 << 20

// indexQueue manages the debounced timer, shutdown barrier, and flush
// serialisation shared by the traffic index pending queue and the message index
// pending queue.
type indexQueue struct {
	// mu guards timer and closed.
	mu     sync.Mutex
	timer  *time.Timer
	closed bool
	// flushMu serialises flushes, so two never index the same rows.
	flushMu sync.Mutex
}

// schedule arms a debounced flush within indexQueueDelay unless one is already
// scheduled or the queue is closed. A failed flush re-schedules itself.
func (q *indexQueue) schedule(flush func() error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.timer != nil {
		return
	}
	q.timer = time.AfterFunc(indexQueueDelay, func() {
		q.mu.Lock()
		q.timer = nil
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return
		}
		// A failure of the database leaves the items queued; try again.
		if err := flush(); err != nil {
			q.schedule(flush)
		}
	})
}

// isClosed reports whether close or stop has been called on the queue.
func (q *indexQueue) isClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

// close stops scheduled flushes and runs a final serialised flush.
func (q *indexQueue) close(flushLocked func() error) {
	q.mu.Lock()
	q.closed = true
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	q.mu.Unlock()
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	_ = flushLocked()
}

// stop cancels scheduled flushes without running a final flush and waits for
// any in-flight flush to finish.
func (q *indexQueue) stop() {
	q.mu.Lock()
	q.closed = true
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	q.mu.Unlock()
	q.flushMu.Lock()
	//lint:ignore SA2001 the empty critical section is a barrier: it waits for a flush in progress.
	q.flushMu.Unlock()
}

// flushIfPending checks existsQuery on reader first so an empty queue avoids
// contending on the writer lock, then serialises flushLocked under flushMu.
func (q *indexQueue) flushIfPending(reader *sqlx.DB, existsQuery, label string, flushLocked func() error) error {
	var queued bool
	if err := reader.Get(&queued, existsQuery); err != nil {
		return fmt.Errorf("checking %s: %w", label, err)
	}
	if !queued {
		return nil
	}
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	return flushLocked()
}

// resumeIfPending schedules a flush when existsQuery reports leftover queued
// rows from a previous run.
func (q *indexQueue) resumeIfPending(reader *sqlx.DB, existsQuery string, flush func() error) {
	var queued bool
	if err := reader.Get(&queued, existsQuery); err == nil && queued {
		q.schedule(flush)
	}
}

// queueIndex records that the pair with id needs both of its index rows
// written again. Call it in the transaction that captured the pair's request
// or response, then call indexQueued after it commits.
func queueIndex(tx sqlx.Execer, id uuid.UUID) error {
	_, err := tx.Exec(`INSERT INTO traffic_index_pending (request_id) VALUES (?) ON CONFLICT DO NOTHING`, id)
	if err != nil {
		return fmt.Errorf("queueing pair %s for the index: %w", id, err)
	}
	return nil
}

// indexQueued schedules a flush of the queue within indexQueueDelay, unless
// one is already scheduled or the repository is closed.
func (repo *Repository) indexQueued() {
	repo.indexQueue.schedule(repo.flushIndexQueue)
}

// closeIndexQueue stops scheduled flushes and indexes what is still queued.
// Pairs a failed flush leaves queued are indexed when the project next opens.
func (repo *Repository) closeIndexQueue() {
	repo.indexQueue.close(repo.flushIndexQueueLocked)
}

// flushIndexQueue indexes every queued pair, in transactions capped by
// indexQueueBatchBytes. Text queries call it first, so they read every pair
// captured before them. When the queue is already empty, the reader check
// avoids taking the writer lock behind an unrelated write.
func (repo *Repository) flushIndexQueue() error {
	return repo.indexQueue.flushIfPending(
		repo.reader,
		`SELECT EXISTS (SELECT 1 FROM traffic_index_pending)`,
		"the index queue",
		repo.flushIndexQueueLocked,
	)
}

func (repo *Repository) flushIndexQueueLocked() error {
	for {
		remaining, failed, err := repo.flushIndexBatch()
		if failed != nil {
			// The pair failed for an error in its own data. It leaves the
			// queue unindexed, as the background build skips such a pair,
			// and the rest of the batch is indexed without it.
			_, err = repo.writer.Exec(`DELETE FROM traffic_index_pending WHERE request_id = ?`, *failed)
			remaining = true
		}
		if err != nil {
			return fmt.Errorf("indexing captured traffic: %w", err)
		}
		if !remaining {
			return nil
		}
	}
}

// flushIndexBatch indexes queued pairs, oldest first, in one transaction,
// and reports whether more remain queued. When a pair fails to index for an
// error in its own data, the batch rolls back and returns that pair's id;
// a failure of the database returns only the error.
func (repo *Repository) flushIndexBatch() (bool, *uuid.UUID, error) {
	var remaining bool
	var failed *uuid.UUID
	err := repo.inTx(func(tx *sqlx.Tx) error {
		var pending []struct {
			ID   uuid.UUID `db:"request_id"`
			Size int       `db:"size"`
		}
		// CROSS JOIN keeps the queue as the outer loop. Without statistics
		// for the queue, SQLite scanned every pair of request instead: 87 ms
		// on an empty queue at 100k pairs, before every text query.
		err := tx.Select(&pending, `SELECT p.request_id,
			coalesce(octet_length(r.request_raw), 0) + coalesce(octet_length(r.response_raw), 0) AS size
			FROM traffic_index_pending p CROSS JOIN request r ON r.id = p.request_id
			ORDER BY p.request_id`)
		if err != nil {
			return fmt.Errorf("reading the index queue: %w", err)
		}
		total := 0
		for i, pair := range pending {
			if i > 0 && total+pair.Size > indexQueueBatchBytes {
				remaining = true
				break
			}
			total += pair.Size
			if err := indexPair(tx, pair.ID); err != nil {
				if !databaseFailure(err) {
					failed = &pair.ID
				}
				return err
			}
			if _, err := tx.Exec(`DELETE FROM traffic_index_pending WHERE request_id = ?`, pair.ID); err != nil {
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

// indexReadyFor indexes every queued pair and message when match has a text
// term, so the term matches everything captured before the read.
func (repo *Repository) indexReadyFor(match trafficMatch) error {
	if !match.text {
		return nil
	}
	if err := repo.flushIndexQueue(); err != nil {
		return err
	}
	return repo.flushMessageIndexQueue()
}

// resumeIndexQueue schedules a flush when the project holds pairs a previous
// run queued but never indexed.
func (repo *Repository) resumeIndexQueue() {
	repo.indexQueue.resumeIfPending(repo.reader, `SELECT EXISTS (SELECT 1 FROM traffic_index_pending)`, repo.flushIndexQueue)
}
