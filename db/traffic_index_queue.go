package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	// firing counts the timer callbacks that passed the closed check, so
	// close waits for one that has not reached flushMu yet.
	firing sync.WaitGroup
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
		if q.closed {
			q.mu.Unlock()
			return
		}
		q.firing.Add(1)
		q.mu.Unlock()
		defer q.firing.Done()
		// A failure of the database leaves the items queued; try again.
		if err := flush(); err != nil {
			q.schedule(flush)
		}
	})
}

// isClosed reports whether close has been called on the queue.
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
	q.firing.Wait()
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	_ = flushLocked()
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

// trafficIndexQueuePageSize caps how many queued pairs each flush reads at
// once so a large capture burst stays bounded in memory.
const trafficIndexQueuePageSize = 512

const sqlSelectTrafficPendingBatch = `SELECT p.request_id, r.request_raw, r.response_raw, r.metadata, n.note
	FROM traffic_index_pending p
	CROSS JOIN request r ON r.id = p.request_id
	LEFT JOIN notes n ON n.request_id = r.id
	ORDER BY p.request_id
	LIMIT ?`

// flushIndexBatch indexes queued pairs, oldest first, in one fast writer
// transaction, and reports whether more remain queued. Reading the batch's
// request, response, metadata, and note in one joined query inside the write
// transaction guarantees an exact snapshot (never overwriting a concurrent
// response or metadata update) while eliminating per-pair queries and
// database/sql's per-Query goroutine spawns. When a pair fails to index for an
// error in its own data, the batch rolls back and returns that pair's id; a
// failure of the database returns only the error.
func (repo *Repository) flushIndexBatch() (bool, *uuid.UUID, error) {
	var remaining bool
	var failed *uuid.UUID
	err := repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		remaining = false
		failed = nil

		type pendingPairRow struct {
			id          uuid.UUID
			idStr       string
			requestRaw  []byte
			responseRaw []byte
			metadata    sql.NullString
			note        sql.NullString
		}

		stmt, err := fw.stmt(ctx, sqlSelectTrafficPendingBatch)
		if err != nil {
			return fmt.Errorf("reading the index queue: %w", err)
		}
		var qArgs [1]driver.NamedValue
		qArgs[0] = nv(1, int64(trafficIndexQueuePageSize))
		rows, err := stmt.(driver.StmtQueryContext).QueryContext(ctx, qArgs[:])
		if err != nil {
			return fmt.Errorf("reading the index queue: %w", err)
		}
		var pending []pendingPairRow
		var dest [5]driver.Value
		for {
			if err := rows.Next(dest[:]); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				rows.Close()
				return fmt.Errorf("reading the index queue: %w", err)
			}
			idStr := asString(dest[0])
			id, parseErr := uuid.Parse(idStr)
			if parseErr != nil {
				rows.Close()
				return fmt.Errorf("parsing queued pair id %q: %w", idStr, parseErr)
			}
			// Copy byte slices out of the driver row buffer before advancing.
			reqRaw := append([]byte(nil), asBytes(dest[1])...)
			respRaw := append([]byte(nil), asBytes(dest[2])...)
			pending = append(pending, pendingPairRow{
				id:          id,
				idStr:       idStr,
				requestRaw:  reqRaw,
				responseRaw: respRaw,
				metadata:    asNullString(dest[3]),
				note:        asNullString(dest[4]),
			})
		}
		rows.Close()

		if len(pending) == trafficIndexQueuePageSize {
			remaining = true
		}

		var keyArgs [3]driver.NamedValue
		var selArgs [1]driver.NamedValue
		var selDest [1]driver.Value
		var cutArgs [3]driver.NamedValue
		var idxArgs [5]driver.NamedValue
		var annArgs [3]driver.NamedValue
		var delArgs [1]driver.NamedValue

		total := 0
		for i, pair := range pending {
			size := len(pair.requestRaw) + len(pair.responseRaw)
			if i > 0 && total+size > indexQueueBatchBytes {
				remaining = true
				break
			}
			total += size
			if pair.metadata.Valid && pair.metadata.String != "" && !json.Valid([]byte(pair.metadata.String)) {
				id := pair.id
				failed = &id
				return fmt.Errorf("malformed metadata JSON for pair %s", pair.id)
			}
			bodyRow, cut := newTrafficIndexRow(storedPair{RequestRaw: pair.requestRaw, ResponseRaw: pair.responseRaw})
			annotRow := newAnnotationIndexRow(storedAnnotations{Note: pair.note, Metadata: pair.metadata})

			keyArgs[0] = nv(1, pair.idStr)
			keyArgs[1] = nv(2, cut.request)
			keyArgs[2] = nv(3, cut.response)
			res, err := fw.exec(ctx, sqlInsertTrafficIndexKey, keyArgs[:])
			if err != nil {
				if !databaseFailure(err) {
					id := pair.id
					failed = &id
				}
				return err
			}
			var keyID int64
			if affected, _ := res.RowsAffected(); affected == 1 {
				keyID, _ = res.LastInsertId()
			}
			if keyID <= 0 {
				selArgs[0] = nv(1, pair.idStr)
				ok, err := fw.queryRow(ctx, sqlSelectTrafficIndexKey, selArgs[:], selDest[:])
				if err != nil || !ok {
					if err == nil {
						err = sql.ErrNoRows
					}
					if !databaseFailure(err) {
						id := pair.id
						failed = &id
					}
					return err
				}
				keyID = asInt64(selDest[0])
				cutArgs[0] = nv(1, cut.request)
				cutArgs[1] = nv(2, cut.response)
				cutArgs[2] = nv(3, keyID)
				if _, err := fw.exec(ctx, sqlUpdateTrafficBodyCut, cutArgs[:]); err != nil {
					if !databaseFailure(err) {
						id := pair.id
						failed = &id
					}
					return err
				}
			}

			idxArgs[0] = nv(1, keyID)
			idxArgs[1] = nv(2, bodyRow.requestHead)
			idxArgs[2] = nv(3, bodyRow.requestBody)
			idxArgs[3] = nv(4, bodyRow.responseHead)
			idxArgs[4] = nv(5, bodyRow.responseBody)
			if _, err := fw.exec(ctx, sqlWriteTrafficIndex, idxArgs[:]); err != nil {
				if !databaseFailure(err) {
					id := pair.id
					failed = &id
				}
				return err
			}

			annArgs[0] = nv(1, keyID)
			annArgs[1] = nv(2, annotRow.note)
			annArgs[2] = nv(3, annotRow.metadata)
			if _, err := fw.exec(ctx, sqlWriteAnnotationIndex, annArgs[:]); err != nil {
				if !databaseFailure(err) {
					id := pair.id
					failed = &id
				}
				return err
			}

			delArgs[0] = nv(1, pair.idStr)
			if _, err := fw.exec(ctx, sqlDeleteTrafficPending, delArgs[:]); err != nil {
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
