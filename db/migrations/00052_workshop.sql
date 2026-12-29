-- +goose Up
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS workshop_snippets (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL CHECK (length(trim(name)) > 0),
    kind TEXT NOT NULL CHECK (kind IN ('script', 'hook')),
    code TEXT NOT NULL DEFAULT '',
    active_hook BOOLEAN NOT NULL DEFAULT false,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_workshop_snippets_active_hook
    ON workshop_snippets (active_hook)
    WHERE active_hook = 1;

CREATE INDEX IF NOT EXISTS idx_workshop_snippets_updated
    ON workshop_snippets (updated_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS workshop_runs (
    id TEXT PRIMARY KEY,
    snippet_id TEXT,
    snippet_name TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL DEFAULT 'project' CHECK (scope IN ('project', 'library')),
    code_snapshot TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('ok', 'error', 'stopped')),
    duration_ms INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    result_json JSON NOT NULL DEFAULT 'null',
    error TEXT NOT NULL DEFAULT '',
    logs_json JSON NOT NULL DEFAULT '[]',
    started_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_workshop_runs_started
    ON workshop_runs (started_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS workshop_hook_sessions (
    id TEXT PRIMARY KEY,
    snippet_id TEXT,
    snippet_name TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL DEFAULT 'project' CHECK (scope IN ('project', 'library')),
    attached_at DATETIME NOT NULL,
    detached_at DATETIME,
    hits INTEGER NOT NULL DEFAULT 0 CHECK (hits >= 0),
    errors INTEGER NOT NULL DEFAULT 0 CHECK (errors >= 0),
    logs_json JSON NOT NULL DEFAULT '[]'
);

CREATE INDEX IF NOT EXISTS idx_workshop_hook_sessions_attached
    ON workshop_hook_sessions (attached_at DESC, id DESC);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS workshop_hook_sessions;
DROP TABLE IF EXISTS workshop_runs;
DROP TABLE IF EXISTS workshop_snippets;
-- +goose StatementEnd
