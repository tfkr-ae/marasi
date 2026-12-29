-- +goose Up
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS workshop_library_snippets (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL CHECK (length(trim(name)) > 0),
    kind TEXT NOT NULL CHECK (kind IN ('script', 'hook')),
    code TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_workshop_library_snippets_updated
    ON workshop_library_snippets (updated_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS workshop_hook_trust (
    canonical_path TEXT NOT NULL,
    project_id TEXT NOT NULL,
    snippet_id TEXT NOT NULL DEFAULT '',
    code_digest TEXT NOT NULL DEFAULT '',
    library_snippet_id TEXT NOT NULL DEFAULT '',
    trusted_at TEXT NOT NULL,
    PRIMARY KEY (canonical_path, project_id, snippet_id, library_snippet_id)
);

CREATE INDEX IF NOT EXISTS idx_workshop_hook_trust_project
    ON workshop_hook_trust (canonical_path, project_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS workshop_hook_trust;
DROP TABLE IF EXISTS workshop_library_snippets;
-- +goose StatementEnd
