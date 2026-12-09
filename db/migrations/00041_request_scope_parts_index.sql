-- +goose Up
-- The in_scope query field judges each pair on its scheme, host and path
-- (db/scope_status.go). This index holds all three, so an in_scope count is
-- read from the index alone instead of from every pair's row.
--
-- host leads, not scheme: a project has one or two schemes, and the sampled
-- statistics the planner keeps (analysis_limit) can count a scheme as a few
-- hundred pairs, so a scheme-led index would be chosen for scheme filters
-- and sort whole tables. id before scheme lets a host and path filter seek
-- an id range (as_of, after) and keep id order for a first page.
CREATE INDEX IF NOT EXISTS idx_request_host_path_id_scheme ON request(host, path, id, scheme);

-- +goose Down
DROP INDEX IF EXISTS idx_request_host_path_id_scheme;
