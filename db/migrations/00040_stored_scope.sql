-- +goose Up
-- Scope is stored data, not a Lua extension
-- (docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md).
-- Each pattern is a Go regular expression that must match the whole of its
-- URL part; '' matches anything. owner_id is the global's or the
-- extension's id, '' for a project rule.
CREATE TABLE IF NOT EXISTS scope_rule (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    action TEXT NOT NULL CHECK (action IN ('include', 'exclude')),
    scheme TEXT NOT NULL DEFAULT '',
    host TEXT NOT NULL DEFAULT '',
    port TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    note TEXT NOT NULL DEFAULT '',
    owner TEXT NOT NULL DEFAULT 'project' CHECK (owner IN ('project', 'global', 'extension')),
    owner_id TEXT NOT NULL DEFAULT ''
);

-- The scope switch and the default policy: one row.
CREATE TABLE IF NOT EXISTS scope_setting (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL,
    default_policy TEXT NOT NULL CHECK (default_policy IN ('in', 'out'))
);

INSERT INTO scope_setting (id, enabled, default_policy) VALUES (1, 1, 'in');

-- Compass is no longer an extension. Nothing of its Lua or rules is kept.
DELETE FROM extensions WHERE name = 'compass';

-- +goose Down
DROP TABLE IF EXISTS scope_setting;
DROP TABLE IF EXISTS scope_rule;
