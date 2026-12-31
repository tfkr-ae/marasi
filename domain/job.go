package domain

// JobName names a background job (docs/adr/2026-10-14-background-jobs-save-their-state.md).
type JobName string

const (
	// JobTrafficIndex builds the traffic index.
	JobTrafficIndex JobName = "traffic_index"
	// JobAnnotationIndex backfills the annotation index, which holds notes
	// and metadata (docs/adr/2026-10-14-search-index-splits-annotations-from-bodies.md).
	JobAnnotationIndex JobName = "annotation_index"
	// JobMessageIndex backfills the per-message FTS5 index over WebSocket
	// messages and stream messages (docs/adr/2026-12-03-message-index-is-a-per-message-fts5-index.md).
	JobMessageIndex JobName = "message_index"
	// JobTrafficSource records the source of the pairs captured before
	// sources were (docs/adr/2026-12-30-a-pairs-source-is-recorded-when-it-is-captured.md).
	JobTrafficSource JobName = "traffic_source"
	// JobStatusCodeCount counts pairs per response status code for projects
	// opened from before stored status code totals existed.
	JobStatusCodeCount JobName = "status_code_count"
	// JobSitemap adds pairs to the stored sitemap (docs/adr/2026-10-14-sitemap-is-stored-by-node-and-content-type.md).
	JobSitemap JobName = "sitemap"
	// JobInterceptedCount counts the intercepted pairs captured before the
	// dashboard's maintained counts existed.
	JobInterceptedCount JobName = "intercepted_count"
	// JobIndexCut records which bodies the body index holds cut for pairs
	// indexed before the cap (docs/adr/2026-12-01-indexed-body-text-is-capped.md),
	// and caps their index rows.
	JobIndexCut JobName = "index_body_cut"
)

// SearchIndexJobs are the jobs text search depends on. A traffic read's
// index.complete is true when all of them are complete.
var SearchIndexJobs = []JobName{JobTrafficIndex, JobAnnotationIndex, JobMessageIndex}
