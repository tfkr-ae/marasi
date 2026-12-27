-- +goose NO TRANSACTION
-- +goose Up
-- Remove all legacy single-file extension rows (package_id IS NULL, including
-- seeded workshop) and rebuild extensions into a clean package-only schema
-- without lua_content, source_url, settings, or idx_extensions_active_legacy_name.
-- Packaged extensions, dormant removed rows (preserving id, package_id, name,
-- state for reattach_from), and their owned Documents and Document attachments
-- are preserved intact.
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;

DELETE FROM extension_files
WHERE extension_id IN (SELECT id FROM extensions WHERE package_id IS NULL OR package_id = '');

DELETE FROM logs
WHERE extension_id IN (SELECT id FROM extensions WHERE package_id IS NULL OR package_id = '');

CREATE TABLE extensions_v3 (
    id TEXT PRIMARY KEY,
    package_id TEXT NOT NULL,
    name TEXT NOT NULL,
    version TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL,
    description TEXT NOT NULL,
    manifest_json TEXT,
    index_json TEXT,
    hooks_lua TEXT,
    routes_lua TEXT,
    enabled BOOLEAN NOT NULL DEFAULT false,
    state TEXT NOT NULL DEFAULT 'installed' CHECK (state IN ('installed', 'removed')),
    installed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    update_at TIMESTAMP NOT NULL
);

INSERT INTO extensions_v3 (
    id, package_id, name, version, author, description,
    manifest_json, index_json, hooks_lua, routes_lua,
    enabled, state, installed_at, update_at
)
SELECT
    id, package_id, name, version, author, description,
    manifest_json, index_json, hooks_lua, routes_lua,
    enabled, state, installed_at, update_at
FROM extensions
WHERE package_id IS NOT NULL AND package_id <> '';

DROP TABLE extensions;
ALTER TABLE extensions_v3 RENAME TO extensions;

CREATE UNIQUE INDEX IF NOT EXISTS idx_extensions_active_package_id
    ON extensions (package_id)
    WHERE state = 'installed';

COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;

CREATE TABLE extensions_v2 (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    source_url TEXT NOT NULL,
    author TEXT NOT NULL,
    lua_content TEXT NOT NULL,
    update_at TIMESTAMP NOT NULL,
    enabled BOOLEAN DEFAULT false,
    description TEXT NOT NULL,
    settings JSON DEFAULT '{}',
    package_id TEXT,
    version TEXT NOT NULL DEFAULT '',
    manifest_json TEXT,
    index_json TEXT,
    hooks_lua TEXT,
    routes_lua TEXT,
    state TEXT NOT NULL DEFAULT 'installed' CHECK (state IN ('installed', 'removed')),
    installed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO extensions_v2 (
    id, name, source_url, author, lua_content, update_at, enabled, description, settings,
    package_id, version, manifest_json, index_json, hooks_lua, routes_lua, state, installed_at
)
SELECT
    id, name, '', author, '', update_at, enabled, description, '{}',
    package_id, version, manifest_json, index_json, hooks_lua, routes_lua, state, installed_at
FROM extensions;

DROP TABLE extensions;
ALTER TABLE extensions_v2 RENAME TO extensions;

CREATE UNIQUE INDEX IF NOT EXISTS idx_extensions_active_legacy_name
    ON extensions (name)
    WHERE state = 'installed' AND package_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_extensions_active_package_id
    ON extensions (package_id)
    WHERE state = 'installed' AND package_id IS NOT NULL;

COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;
