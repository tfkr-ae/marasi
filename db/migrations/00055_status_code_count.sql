-- +goose Up
-- Pairs per response status code, kept as pairs are captured, updated and
-- deleted so unfiltered status_code counts do not scan every pair.
-- status_code -1 holds pairs with no status code (NULL or -1 on request).
CREATE TABLE IF NOT EXISTS status_code_count (
    status_code INTEGER PRIMARY KEY,
    pairs INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

-- Position of the status_code_count background job in (status_code, id)
-- order over idx_request_status_code_id. When the job is incomplete and
-- started = 1, every pair at or before (status_code, request_id) has been
-- counted in status_code_count.
CREATE TABLE IF NOT EXISTS status_code_count_scan (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    started INTEGER NOT NULL DEFAULT 0,
    status_code INTEGER,
    request_id TEXT
);
INSERT OR IGNORE INTO status_code_count_scan (id, started, status_code, request_id) VALUES (1, 0, NULL, NULL);

-- +goose Down
DROP TABLE IF EXISTS status_code_count_scan;
DROP TABLE IF EXISTS status_code_count;
