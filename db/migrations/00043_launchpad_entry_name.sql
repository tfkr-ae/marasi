-- +goose Up
-- Each launchpad entry has a name, held on the link because the same pair can
-- be an entry in several launchpads. It starts as the pair's path with its
-- query, which is what clients showed for an entry before names existed. An
-- empty name means the entry has none, and clients show the path.
ALTER TABLE launchpad_request ADD COLUMN name TEXT NOT NULL DEFAULT '';
UPDATE launchpad_request
SET name = coalesce((SELECT path FROM request WHERE request.id = launchpad_request.request_id), '');

-- +goose Down
ALTER TABLE launchpad_request DROP COLUMN name;
