-- +goose Up
-- The body index holds the first 256 KB of each body's text
-- (docs/adr/2026-12-01-indexed-body-text-is-capped.md). Each pair's
-- traffic_index_key row records whether its request body and its response
-- body were cut to make its index row, so clients can mark a pair whose body
-- was only partly searched. They live on the key because they describe the
-- pair's body index row, which the key names, and are written in the
-- transaction that writes that row.
--
-- NULL means not yet known: a pair indexed before the cap, or by an older
-- binary. The index_body_cut background job sets them, and rewrites the
-- index row of any such pair whose body is over the cap, so its text past
-- the cap stops matching. The partial index finds those pairs without a scan.
ALTER TABLE traffic_index_key ADD COLUMN request_body_cut INTEGER;
ALTER TABLE traffic_index_key ADD COLUMN response_body_cut INTEGER;
CREATE INDEX IF NOT EXISTS idx_traffic_index_key_cut_unknown ON traffic_index_key(id) WHERE request_body_cut IS NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_traffic_index_key_cut_unknown;
ALTER TABLE traffic_index_key DROP COLUMN response_body_cut;
ALTER TABLE traffic_index_key DROP COLUMN request_body_cut;
