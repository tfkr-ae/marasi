package db

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// A pair's source is kept in pair_source, and each source's share of the
// stored sitemap in sitemap_source_count (migration 00053,
// docs/adr/2026-12-30-a-pairs-source-is-recorded-when-it-is-captured.md).

// metadataSource is the source the metadata of a pair captured before
// pair_source existed names, NULL when it names none or is not valid JSON.
// New pairs take their source from domain.ProxyRequest instead, so a later
// metadata edit does not change it.
const metadataSource = `CASE WHEN json_valid(metadata) THEN CASE
	WHEN json_extract(metadata, '` + armoryRunPath + `') IS NOT NULL THEN '` + string(domain.SourceArmory) + `'
	WHEN json_extract(metadata, '$.launchpad') = true OR json_extract(metadata, '$.launchpad_id') IS NOT NULL THEN '` + string(domain.SourceLaunchpad) + `'
	WHEN json_extract(metadata, '$.request_builder') = true OR (json_extract(metadata, '$.marasi_rig_id') IS NOT NULL AND json_extract(metadata, '$.marasi_rig_id') NOT IN ('', '00000000-0000-0000-0000-000000000000')) THEN '` + string(domain.SourceRig) + `'
	END END`

// trafficSourceBatchPairs is how many pairs one batch of the traffic_source
// job checks. It reads metadata, so it is sized as interceptedBatchPairs is.
var trafficSourceBatchPairs = 500

// trafficSourceScan is where the traffic_source job keeps its position.
const trafficSourceScan = metadataScan("traffic_source_scan")

var trafficSourceJob = jobDefinition{
	name:    domain.JobTrafficSource,
	version: 2,
	batch: func(repo *Repository, _ int) (int, bool, error) {
		return repo.RecordMissingSources(trafficSourceBatchPairs)
	},
	// Recorded sources are kept: metadata may no longer name them. A rebuild
	// checks every pair again and only adds.
	discard: trafficSourceScan.reset,
	reopen:  trafficSourceScan.reopen,

	rebuildable: true,
}

// sourceList is sources as a SQL list of literals, which is safe because
// domain.NormalizeSourceExclusion lets only known constants through.
func sourceList(sources []domain.TrafficSource) string {
	quoted := make([]string, len(sources))
	for i, source := range sources {
		quoted[i] = `'` + string(source) + `'`
	}
	return `(` + strings.Join(quoted, `, `) + `)`
}

// pairSourceCondition returns a condition on request that hides the pairs
// sent from sources, which must be normalised. Like pairExclusionCondition
// it filters the candidates by a lookup and leaves the plan to the query. It
// returns "" for no sources.
func pairSourceCondition(sources []domain.TrafficSource) string {
	if len(sources) == 0 {
		return ""
	}
	return `NOT EXISTS (SELECT 1 FROM pair_source WHERE pair_source.request_id = request.id AND pair_source.source IN ` + sourceList(sources) + `)`
}

// keptSitemapCount returns the expression for column, pairs or errors, of
// the sitemap_count row c without what came from sources, which must be
// normalised.
func keptSitemapCount(column string, sources []domain.TrafficSource) string {
	if len(sources) == 0 {
		return `c.` + column
	}
	return `(c.` + column + ` - coalesce((SELECT sum(s.` + column + `) FROM sitemap_source_count s
		WHERE s.parent_id = c.parent_id AND s.node_id = c.node_id AND s.content_type = c.content_type
			AND s.source IN ` + sourceList(sources) + `), 0))`
}

// recordSource records that the pair with id was sent from source and, when
// the pair is already in the sitemap, counts it there under source. A pair
// whose source is already recorded keeps it.
func recordSource(tx *sqlx.Tx, id uuid.UUID, source domain.TrafficSource) error {
	result, err := tx.Exec(`INSERT OR IGNORE INTO pair_source (request_id, source) VALUES (?, ?)`, id, source)
	if err != nil {
		return fmt.Errorf("recording the source of pair %s: %w", id, err)
	}
	if added, err := result.RowsAffected(); err != nil || added == 0 {
		return err
	}
	node, bucket, _, err := sitemapState(tx, id)
	if err != nil || !node.Valid {
		return err
	}
	chain, err := sitemapAncestry(tx, node.Int64)
	if err != nil {
		return err
	}
	return countSourceInSitemap(tx, chain, bucket, 1)
}

// RecordMissingSources runs one batch of the traffic_source job: it checks
// up to maxPairs of the pairs it has still to check, newest first, and
// records the source their metadata names. It returns how many pairs the
// batch checked and whether work remains.
func (repo *Repository) RecordMissingSources(maxPairs int) (int, bool, error) {
	repo.jobMu.Lock()
	defer repo.jobMu.Unlock()

	var checked int
	var remaining bool
	err := repo.inTx(func(tx *sqlx.Tx) error {
		job, err := loadJob(tx, domain.JobTrafficSource)
		if err != nil {
			return fmt.Errorf("reading the traffic_source job: %w", err)
		}
		if job.Complete {
			return nil
		}
		var pairs []scannedPair
		pairs, remaining, err = trafficSourceScan.next(tx, metadataSource, maxPairs)
		if err != nil {
			return err
		}
		for _, pair := range pairs {
			if !pair.Value.Valid {
				continue
			}
			if err := recordSource(tx, pair.ID, domain.TrafficSource(pair.Value.String)); err != nil {
				return err
			}
		}
		checked = len(pairs)
		return advanceJob(tx, domain.JobTrafficSource, checked, remaining)
	})
	if err != nil {
		return 0, false, fmt.Errorf("recording traffic sources: %w", err)
	}
	return checked, remaining, nil
}

// sourceCountsStale reports that a binary older than sitemap_source_count
// deleted pairs: it cascades to pair_source but does not subtract from the
// counts. It is only meaningful while the sitemap job is complete, when
// every pair has a sitemap link.
func sourceCountsStale(tx *sqlx.Tx) (bool, error) {
	var stale bool
	err := tx.Get(&stale, `SELECT coalesce((SELECT sum(pairs) FROM sitemap_source_count WHERE parent_id = 0), 0)
		<> (SELECT count(*) FROM pair_source)`)
	if err != nil {
		return false, fmt.Errorf("checking the sitemap's source counts: %w", err)
	}
	return stale, nil
}

// metadataScan names the one-row table where a background job that checks
// every pair's metadata, newest first, keeps the pairs it has still to
// check: those with an id above above and below below, where NULL is no
// bound.
type metadataScan string

// scannedPair is a pair a metadataScan reached, with the value it read.
type scannedPair struct {
	ID    uuid.UUID      `db:"id"`
	Value sql.NullString `db:"value"`
}

// reset makes every pair unchecked.
func (scan metadataScan) reset(tx *sqlx.Tx) error {
	_, err := tx.Exec(`UPDATE ` + string(scan) + ` SET above = NULL, below = NULL`)
	return err
}

// reopen is the job's jobDefinition.reopen. Pairs an older binary captured
// are above the job's high-water mark. A complete job checks only those. An
// incomplete one starts again from the newest pair, down to where it had
// still to check.
func (scan metadataScan) reopen(tx *sqlx.Tx, row jobRow) error {
	if row.Complete {
		_, err := tx.Exec(`UPDATE `+string(scan)+` SET above = ?, below = NULL`, row.HighWater)
		return err
	}
	_, err := tx.Exec(`UPDATE ` + string(scan) + ` SET below = NULL`)
	return err
}

// next returns up to maxPairs of the pairs still to check with the value of
// expr, a SQL expression over request, saves the position after them, and
// reports whether any remain.
func (scan metadataScan) next(tx *sqlx.Tx, expr string, maxPairs int) ([]scannedPair, bool, error) {
	var bounds struct {
		Above sql.NullString `db:"above"`
		Below sql.NullString `db:"below"`
	}
	if err := tx.Get(&bounds, `SELECT above, below FROM `+string(scan)+` WHERE id = 1`); err != nil {
		return nil, false, fmt.Errorf("reading the job's position: %w", err)
	}
	query := `SELECT id, ` + expr + ` AS value FROM request WHERE 1`
	args := []any{}
	if bounds.Above.Valid {
		query += ` AND id > ?`
		args = append(args, bounds.Above.String)
	}
	if bounds.Below.Valid {
		query += ` AND id < ?`
		args = append(args, bounds.Below.String)
	}
	var pairs []scannedPair
	if err := tx.Select(&pairs, query+` ORDER BY id DESC LIMIT ?`, append(args, maxPairs+1)...); err != nil {
		return nil, false, fmt.Errorf("checking pairs: %w", err)
	}
	remaining := len(pairs) > maxPairs
	// Once done, nothing is left to check until an open reopens the job: no
	// id is below ''.
	above, below := sql.NullString{}, sql.NullString{Valid: true}
	if remaining {
		pairs = pairs[:maxPairs]
		above, below.String = bounds.Above, pairs[len(pairs)-1].ID.String()
	}
	if _, err := tx.Exec(`UPDATE `+string(scan)+` SET above = ?, below = ? WHERE id = 1`, above, below); err != nil {
		return nil, false, fmt.Errorf("saving the job's position: %w", err)
	}
	return pairs, remaining, nil
}
