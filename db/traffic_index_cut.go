package db

import (
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// indexCutJob records which bodies the body index holds cut for pairs
// indexed before the cap existed, or by an older binary
// (docs/adr/2026-12-01-indexed-body-text-is-capped.md). A pair whose body is
// over the cap has its body index row written again, capped, so its text
// past the cap stops matching every search, not only those a check function
// settles. Any other pair only has its flags set, which writes nothing to
// the index.
var indexCutJob = jobDefinition{
	name:    domain.JobIndexCut,
	version: 1,
	batch: func(repo *Repository, maxBytes int) (int, bool, error) {
		return repo.RecordIndexCut(maxBytes)
	},
	discard: func(tx *sqlx.Tx) error {
		_, err := tx.Exec(`UPDATE traffic_index_key SET request_body_cut = NULL, response_body_cut = NULL`)
		return err
	},
	rebuildable: true,
}

// RecordIndexCut runs one batch of the index_body_cut job: it sets the cut
// flags of pairs keyed in the index without them, newest first, in one
// transaction, and reports whether any remain. A batch takes pairs while
// their stored text fits in maxBytes, and always takes at least one.
func (repo *Repository) RecordIndexCut(maxBytes int) (int, bool, error) {
	repo.jobMu.Lock()
	defer repo.jobMu.Unlock()
	var processed int
	var remaining bool
	err := repo.inTx(func(tx *sqlx.Tx) error {
		job, err := loadJob(tx, domain.JobIndexCut)
		if err != nil {
			return fmt.Errorf("reading the index cut job: %w", err)
		}
		if job.Complete {
			return nil
		}
		var pairs []storedPair
		pairs, remaining, err = unknownCuts(tx, maxBytes)
		if err != nil {
			return err
		}
		for _, pair := range pairs {
			if err := recordIndexCut(tx, pair); err != nil {
				return err
			}
		}
		processed = len(pairs)
		return advanceJob(tx, domain.JobIndexCut, processed, remaining)
	})
	if err != nil {
		return 0, false, fmt.Errorf("running the %s job: %w", domain.JobIndexCut, err)
	}
	return processed, remaining, nil
}

// recordIndexCut sets the pair's cut flags. A pair with a cut body that is
// in the body index has its row written again, capped, which sets the
// flags too; a pair not yet in the index gets its row when it is indexed.
func recordIndexCut(tx *sqlx.Tx, pair storedPair) error {
	cut := bodyCutOf(pair)
	if cut.request || cut.response {
		var indexed bool
		if err := tx.Get(&indexed, `SELECT EXISTS (SELECT 1 FROM traffic_index_docsize WHERE id = ?)`, pair.IndexRowID); err != nil {
			return fmt.Errorf("checking the index row of key %d: %w", pair.IndexRowID, err)
		}
		if indexed {
			row, _ := newTrafficIndexRow(pair)
			if err := writeTrafficIndexRow(tx, row); err != nil {
				return fmt.Errorf("capping the index row of key %d: %w", pair.IndexRowID, err)
			}
		}
	}
	if err := writeBodyCut(tx, pair.IndexRowID, cut); err != nil {
		return fmt.Errorf("recording the body cut of key %d: %w", pair.IndexRowID, err)
	}
	return nil
}

// unknownCuts returns the pairs keyed in the index without cut flags,
// newest key first, while their stored text fits in maxBytes. It returns at
// least one pair when any is unknown, and reports whether more are unknown
// than it returned. It reads the raw messages only of the pairs it returns.
func unknownCuts(tx *sqlx.Tx, maxBytes int) ([]storedPair, bool, error) {
	keys, remaining, err := unknownCutKeys(tx, maxBytes)
	if err != nil {
		return nil, false, err
	}
	pairs := make([]storedPair, 0, len(keys))
	for _, key := range keys {
		var pair storedPair
		err := tx.Get(&pair, `SELECT k.id AS index_rowid, r.request_raw, r.response_raw
			FROM traffic_index_key k JOIN request r ON r.id = k.request_id
			WHERE k.id = ?`, key)
		if err != nil {
			return nil, false, fmt.Errorf("reading key %d for its body cut: %w", key, err)
		}
		pairs = append(pairs, pair)
	}
	return pairs, remaining, nil
}

// unknownCutKeys returns the keys unknownCuts reads, and whether more remain.
func unknownCutKeys(tx *sqlx.Tx, maxBytes int) ([]int64, bool, error) {
	rows, err := tx.Queryx(`SELECT k.id,
		coalesce(octet_length(r.request_raw), 0) + coalesce(octet_length(r.response_raw), 0) AS size
		FROM traffic_index_key k JOIN request r ON r.id = k.request_id
		WHERE k.request_body_cut IS NULL
		ORDER BY k.id DESC`)
	if err != nil {
		return nil, false, fmt.Errorf("finding pairs without body cut flags: %w", err)
	}
	defer rows.Close()
	var keys []int64
	total := 0
	for rows.Next() {
		var key struct {
			ID   int64 `db:"id"`
			Size int   `db:"size"`
		}
		if err := rows.StructScan(&key); err != nil {
			return nil, false, fmt.Errorf("finding pairs without body cut flags: %w", err)
		}
		if len(keys) > 0 && total+key.Size > maxBytes {
			return keys, true, nil
		}
		keys = append(keys, key.ID)
		total += key.Size
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("finding pairs without body cut flags: %w", err)
	}
	return keys, false, nil
}
