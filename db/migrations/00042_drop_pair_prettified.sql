-- +goose Up
-- Prettifying captured bodies moved to clients
-- (docs/adr/2026-12-23-marasi-does-not-prettify-captured-bodies.md).
-- Scrub any legacy prettified copies left in request.metadata by pre-00014
-- projects that did not finish prettified_move, skipping the table scan when
-- prettified_move is already recorded as complete.
UPDATE request
SET metadata = json_remove(metadata, '$."prettified-request"', '$."prettified-response"')
WHERE NOT EXISTS (
    SELECT 1 FROM background_job WHERE name = 'prettified_move' AND complete = 1
)
  AND instr(metadata, '"prettified-') > 0
  AND json_valid(metadata)
  AND (
    json_type(metadata, '$."prettified-request"') IS NOT NULL
    OR json_type(metadata, '$."prettified-response"') IS NOT NULL
  );

DROP TABLE IF EXISTS pair_prettified;
DELETE FROM background_job WHERE name = 'prettified_move';

-- +goose Down
CREATE TABLE IF NOT EXISTS pair_prettified (
    request_id TEXT PRIMARY KEY REFERENCES request(id) ON DELETE CASCADE,
    request TEXT,
    response TEXT
);
