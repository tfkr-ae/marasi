package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var (
	// ErrUnknownJob means no background job has the requested name.
	ErrUnknownJob = errors.New("unknown background job")
	// ErrJobNotRebuildable means the background job cannot be rebuilt.
	ErrJobNotRebuildable = errors.New("background job cannot be rebuilt")
)

// JobState is the saved state of one background job. Total is 0 until the
// job has counted its work.
type JobState struct {
	Name     domain.JobName
	Complete bool
	Done     int64
	Total    int64
}

// jobSource describes the rows a background job processes: pairs in request
// (the default) or messages in websocket_messages and stream_messages.
type jobSource struct {
	// isMessage reports whether the job tracks message ids rather than pair ids.
	isMessage bool
	// totalSQL is a scalar SQL expression counting all source rows.
	totalSQL string
	// newest returns the highest id of the job's source rows, or invalid when
	// the project has none.
	newest func(q sqlx.Queryer) (sql.NullString, error)
	// countAfter returns how many source rows have an id above highWater, or
	// all source rows when highWater is invalid.
	countAfter func(q sqlx.Queryer, highWater sql.NullString) (int64, error)
}

var pairJobSource = jobSource{
	totalSQL: `(SELECT count(*) FROM request)`,
	newest:   newestPair,
	countAfter: func(q sqlx.Queryer, highWater sql.NullString) (int64, error) {
		var added int64
		err := sqlx.Get(q, &added, `SELECT count(*) FROM request WHERE ? IS NULL OR id > ?`, highWater, highWater)
		return added, err
	},
}

var messageJobSource = jobSource{
	isMessage: true,
	totalSQL:  `((SELECT count(*) FROM websocket_messages) + (SELECT count(*) FROM stream_messages))`,
	newest:    newestMessage,
	countAfter: func(q sqlx.Queryer, highWater sql.NullString) (int64, error) {
		var added int64
		if !highWater.Valid {
			err := sqlx.Get(q, &added, `SELECT (SELECT count(*) FROM websocket_messages) + (SELECT count(*) FROM stream_messages)`)
			return added, err
		}
		err := sqlx.Get(q, &added, `SELECT (SELECT count(*) FROM websocket_messages WHERE id > ?) + (SELECT count(*) FROM stream_messages WHERE id > ?)`,
			highWater.String, highWater.String)
		return added, err
	},
}

// jobDefinition registers a background job with this binary. Unless source is
// set, a job works through the project's pairs, so a project without pairs has
// nothing to do.
type jobDefinition struct {
	name domain.JobName
	// version is the job's rule or decoder version. A project whose saved
	// version differs resets the job when it opens.
	version int
	// source describes the rows the job processes; nil defaults to pairJobSource.
	source *jobSource
	// batch runs one batch of the job in one transaction, which records the
	// batch with advanceJob. It returns how many items the batch processed
	// and whether work remains.
	batch func(repo *Repository, maxBytes int) (int, bool, error)
	// discard, when set, removes the job's output so that a reset job redoes
	// all of it. It runs in the reset transaction on a version change or a
	// rebuild.
	discard func(tx *sqlx.Tx) error
	// forget, when set, drops what the repository remembers about the job's
	// progress after a reset.
	forget func(repo *Repository)
	// rebuildable means a client may ask for the job to be rebuilt.
	rebuildable bool
	// reopen, when set, tells the job that the items above row's high-water
	// mark are new work. It runs in the open's transaction before the job
	// reopens.
	reopen func(tx *sqlx.Tx, row jobRow) error
	// stale, when set, reports that an older binary left the output of the
	// completed job wrong, so that the open restarts the job.
	stale func(tx *sqlx.Tx) (bool, error)
}

func (j jobDefinition) jobSource() jobSource {
	if j.source != nil {
		return *j.source
	}
	return pairJobSource
}

// jobRegistry lists the background jobs this binary runs, in the order they
// run.
var jobRegistry = []jobDefinition{
	{
		name:    domain.JobTrafficIndex,
		version: bodyDecoderVersion,
		batch: func(repo *Repository, maxBytes int) (int, bool, error) {
			return repo.IndexMissingTraffic(maxBytes)
		},
		discard: func(tx *sqlx.Tx) error {
			_, err := tx.Exec(`INSERT INTO traffic_index (traffic_index) VALUES ('delete-all')`)
			return err
		},
		forget:      func(repo *Repository) { repo.index.reset() },
		rebuildable: true,
	},
	{
		name:    domain.JobAnnotationIndex,
		version: 1,
		batch: func(repo *Repository, maxBytes int) (int, bool, error) {
			return repo.IndexMissingAnnotations(maxBytes)
		},
		discard: func(tx *sqlx.Tx) error {
			_, err := tx.Exec(`INSERT INTO traffic_annotation_index (traffic_annotation_index) VALUES ('delete-all')`)
			return err
		},
		forget:      func(repo *Repository) { repo.annotationIndex.reset() },
		rebuildable: true,
	},
	{
		name:    domain.JobMessageIndex,
		version: 1,
		source:  &messageJobSource,
		batch: func(repo *Repository, maxBytes int) (int, bool, error) {
			return repo.IndexMissingMessages(maxBytes)
		},
		discard: func(tx *sqlx.Tx) error {
			if _, err := tx.Exec(`INSERT INTO message_index (message_index) VALUES ('delete-all')`); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM message_index_key`); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM message_index_pending`); err != nil {
				return err
			}
			return nil
		},
		forget:      func(repo *Repository) { repo.messageIndex.reset() },
		rebuildable: true,
	},
	statusCodeCountJob,
	trafficSourceJob,
	sitemapJob,
	interceptedCountJob,
	indexCutJob,
}

func findJob(name domain.JobName) (jobDefinition, bool) {
	for _, job := range jobRegistry {
		if job.name == name {
			return job, true
		}
	}
	return jobDefinition{}, false
}

// jobRow is a background_job row.
type jobRow struct {
	Name      domain.JobName `db:"name"`
	Version   int            `db:"version"`
	Complete  bool           `db:"complete"`
	Done      int64          `db:"done"`
	Total     sql.NullInt64  `db:"total"`
	HighWater sql.NullString `db:"high_water"`
}

func loadJob(q sqlx.Queryer, name domain.JobName) (jobRow, error) {
	var row jobRow
	err := sqlx.Get(q, &row, `SELECT name, version, complete, done, total, high_water FROM background_job WHERE name = ?`, name)
	return row, err
}

// newestPair returns the id of the newest pair, which is invalid when the
// project has no pairs.
func newestPair(q sqlx.Queryer) (sql.NullString, error) {
	var newest sql.NullString
	err := sqlx.Get(q, &newest, `SELECT max(id) FROM request`)
	return newest, err
}

// newestMessage returns the id of the newest WebSocket or stream message,
// which is invalid when the project has no messages.
func newestMessage(q sqlx.Queryer) (sql.NullString, error) {
	var newest sql.NullString
	err := sqlx.Get(q, &newest, `SELECT max(id) FROM (
		SELECT max(id) AS id FROM websocket_messages
		UNION ALL
		SELECT max(id) AS id FROM stream_messages
	)`)
	return newest, err
}

// reconcileJobs brings the saved state of every registered job up to date
// when a project opens (docs/adr/2026-10-14-background-jobs-save-their-state.md). A job this binary has not run on the
// project before starts, complete when there are no source rows. A job whose saved
// version differs, or whose output is stale, resets and discards its output. A job whose high-water mark
// is behind the newest source row was skipped by a binary that does not maintain it,
// so it resets to process the rows above the mark.
func reconcileJobs(conn *sqlx.DB) error {
	tx, err := conn.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := numberUnnumberedPairs(tx); err != nil {
		return err
	}
	if err := foldPairCount(tx); err != nil {
		return err
	}
	newestPairID, err := newestPair(tx)
	if err != nil {
		return fmt.Errorf("finding the newest pair: %w", err)
	}
	newestMessageID, err := newestMessage(tx)
	if err != nil {
		return fmt.Errorf("finding the newest message: %w", err)
	}
	for _, job := range jobRegistry {
		newest := newestPairID
		if job.jobSource().isMessage {
			newest = newestMessageID
		}
		row, err := loadJob(tx, job.name)
		stale := false
		if err == nil && row.Complete && job.stale != nil {
			stale, err = job.stale(tx)
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.Exec(`INSERT INTO background_job (name, version, complete, done, total, high_water)
				VALUES (?, ?, ?, 0, CASE WHEN ? THEN 0 END, ?)`,
				job.name, job.version, !newest.Valid, !newest.Valid, newest)
		case err != nil:
		case row.Version != job.version || stale:
			err = restartJob(tx, job, newest)
		case newest.Valid && (!row.HighWater.Valid || newest.String > row.HighWater.String):
			if job.reopen != nil {
				if err = job.reopen(tx, row); err != nil {
					break
				}
			}
			err = reopenJob(tx, job, row, newest)
		}
		if err != nil {
			return fmt.Errorf("reconciling background job %s: %w", job.name, err)
		}
	}
	return tx.Commit()
}

// restartJob resets job so that it redoes all of its work from scratch.
func restartJob(tx *sqlx.Tx, job jobDefinition, newest sql.NullString) error {
	if job.discard != nil {
		if err := job.discard(tx); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`INSERT INTO background_job (name, version, complete, done, total, high_water, updated_at)
		VALUES (?, ?, ?, 0, CASE WHEN ? THEN 0 END, ?, CURRENT_TIMESTAMP)
		ON CONFLICT (name) DO UPDATE SET version = excluded.version, complete = excluded.complete,
			done = 0, total = excluded.total, high_water = excluded.high_water, updated_at = excluded.updated_at`,
		job.name, job.version, !newest.Valid, !newest.Valid, newest)
	return err
}

// reopenJob resets a job to process the items newer than its high-water mark.
// A complete job starts over with those items as its work. An incomplete job
// keeps its progress and adds them to its work.
func reopenJob(tx *sqlx.Tx, job jobDefinition, row jobRow, newest sql.NullString) error {
	added, err := job.jobSource().countAfter(tx, row.HighWater)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE background_job SET
		done = CASE WHEN complete THEN 0 ELSE done END,
		total = CASE WHEN complete THEN ? ELSE total + ? END,
		complete = 0, high_water = ?, updated_at = CURRENT_TIMESTAMP
		WHERE name = ?`, added, added, newest, row.Name)
	return err
}

// advanceJob records a batch of a pair-based job that processed pairs, in the
// batch's transaction. A job counts its work on its first batch. When no work
// remains, the job is complete and done equals total.
func advanceJob(tx *sqlx.Tx, name domain.JobName, processed int, remaining bool) error {
	return advanceJobWithSource(tx, name, pairJobSource, processed, remaining)
}

// advanceMessageJob records a batch of a message-based job that processed
// messages, in the batch's transaction.
func advanceMessageJob(tx *sqlx.Tx, name domain.JobName, processed int, remaining bool) error {
	return advanceJobWithSource(tx, name, messageJobSource, processed, remaining)
}

func advanceJobWithSource(tx *sqlx.Tx, name domain.JobName, source jobSource, processed int, remaining bool) error {
	_, err := tx.Exec(`UPDATE background_job SET
		total = coalesce(total, `+source.totalSQL+`),
		done = done + ?,
		updated_at = CURRENT_TIMESTAMP
		WHERE name = ?`, processed, name)
	if err != nil || remaining {
		return err
	}
	_, err = tx.Exec(`UPDATE background_job SET
		complete = 1, total = max(total, done), done = max(total, done)
		WHERE name = ?`, name)
	return err
}

// advanceHighWater records that the pair with id was written by this binary,
// which maintains every registered pair-based job as it writes. Call it in the
// transaction that inserts the pair.
func advanceHighWater(tx sqlx.Execer, id uuid.UUID) error {
	return advanceSourceHighWater(tx, id, false)
}

// advanceMessageHighWater records that the WebSocket or stream message with id
// was written by this binary, which maintains every registered message-based
// job as it writes. Call it in the transaction that inserts the message.
func advanceMessageHighWater(tx sqlx.Execer, id uuid.UUID) error {
	return advanceSourceHighWater(tx, id, true)
}

func advanceSourceHighWater(tx sqlx.Execer, id uuid.UUID, isMessage bool) error {
	args := []any{id, id}
	count := 0
	for _, job := range jobRegistry {
		if job.jobSource().isMessage == isMessage {
			args = append(args, job.name)
			count++
		}
	}
	if count == 0 {
		return nil
	}
	_, err := tx.Exec(`UPDATE background_job SET high_water = ?
		WHERE (high_water IS NULL OR high_water < ?)
		AND name IN (?`+strings.Repeat(", ?", count-1)+`)`, args...)
	if err != nil {
		return fmt.Errorf("advancing the background job high-water mark: %w", err)
	}
	return nil
}

// ListJobs returns the saved state of each background job this binary runs.
func (repo *Repository) ListJobs() ([]JobState, error) {
	var rows []jobRow
	if err := repo.reader.Select(&rows, `SELECT name, version, complete, done, total, high_water FROM background_job`); err != nil {
		return nil, fmt.Errorf("listing background jobs: %w", err)
	}
	saved := make(map[domain.JobName]jobRow, len(rows))
	for _, row := range rows {
		saved[row.Name] = row
	}
	jobs := make([]JobState, 0, len(jobRegistry))
	for _, job := range jobRegistry {
		row, ok := saved[job.name]
		if !ok {
			continue
		}
		jobs = append(jobs, JobState{Name: row.Name, Complete: row.Complete, Done: row.Done, Total: row.Total.Int64})
	}
	return jobs, nil
}

// RunJobBatch runs one batch of the named background job, newest pairs first,
// with stored text capped at maxBytes. It returns how many pairs the batch
// processed and whether work remains. A complete job does nothing.
func (repo *Repository) RunJobBatch(name domain.JobName, maxBytes int) (int, bool, error) {
	job, ok := findJob(name)
	if !ok {
		return 0, false, fmt.Errorf("%w: %s", ErrUnknownJob, name)
	}
	return job.batch(repo, maxBytes)
}

// RebuildJob resets the named background job so that it redoes all of its
// work. It waits for the job's batch in flight. The job's output is incomplete
// until the job runs again.
func (repo *Repository) RebuildJob(name domain.JobName) error {
	job, ok := findJob(name)
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownJob, name)
	}
	if !job.rebuildable {
		return fmt.Errorf("%w: %s", ErrJobNotRebuildable, name)
	}
	repo.jobMu.Lock()
	defer repo.jobMu.Unlock()
	err := repo.inTx(func(tx *sqlx.Tx) error {
		newest, err := job.jobSource().newest(tx)
		if err != nil {
			return err
		}
		return restartJob(tx, job, newest)
	})
	if err != nil {
		return fmt.Errorf("rebuilding background job %s: %w", name, err)
	}
	if job.forget != nil {
		job.forget(repo)
	}
	return nil
}
