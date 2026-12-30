-- +goose Up
-- A pair's source is how it was sent: by an Armory run or by a launch
-- (docs/adr/2026-12-30-a-pairs-source-is-recorded-when-it-is-captured.md).
-- A pair with no row is ordinary captured traffic. The repository writes the
-- row with the pair, and the traffic_source background job adds the rows of
-- pairs captured before this migration, from their metadata.
CREATE TABLE IF NOT EXISTS pair_source (
    request_id TEXT PRIMARY KEY REFERENCES request(id) ON DELETE CASCADE,
    source TEXT NOT NULL
) WITHOUT ROWID;

-- The part of each sitemap_count bucket that came from each source, so that
-- a read leaves a source out by subtracting. A pair is counted here when it
-- has both a source and a sitemap link.
CREATE TABLE IF NOT EXISTS sitemap_source_count (
    parent_id INTEGER NOT NULL,
    node_id INTEGER NOT NULL,
    content_type TEXT NOT NULL,
    source TEXT NOT NULL,
    pairs INTEGER NOT NULL DEFAULT 0,
    errors INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (parent_id, node_id, content_type, source)
) WITHOUT ROWID;

-- The pairs the traffic_source job has still to check: those with an id
-- above above and below below, where NULL is no bound.
CREATE TABLE IF NOT EXISTS traffic_source_scan (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    above TEXT,
    below TEXT
);
INSERT OR IGNORE INTO traffic_source_scan (id, above, below) VALUES (1, NULL, NULL);

-- +goose Down
DROP TABLE IF EXISTS traffic_source_scan;
DROP TABLE IF EXISTS sitemap_source_count;
DROP TABLE IF EXISTS pair_source;
