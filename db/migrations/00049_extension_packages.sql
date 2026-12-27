-- +goose NO TRANSACTION
-- +goose Up
-- Embed validated extension packages in project databases: add package columns
-- and lifecycle state to extensions, replace the blanket UNIQUE(name) with
-- partial unique indexes so dormant removed rows and distinct packages do not
-- collide, and store lib/asset files in a separate extension_files table so
-- opening a project does not load asset blobs into extension metadata rows.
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
    state, installed_at
)
SELECT
    id, name, source_url, author, lua_content, update_at, enabled, description, settings,
    'installed', update_at
FROM extensions;

DROP TABLE extensions;
ALTER TABLE extensions_v2 RENAME TO extensions;

CREATE UNIQUE INDEX IF NOT EXISTS idx_extensions_active_legacy_name
    ON extensions (name)
    WHERE state = 'installed' AND package_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_extensions_active_package_id
    ON extensions (package_id)
    WHERE state = 'installed' AND package_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS extension_files (
    extension_id TEXT NOT NULL,
    path TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('lib', 'asset')),
    content BLOB NOT NULL,
    mime_type TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    PRIMARY KEY (extension_id, path),
    FOREIGN KEY (extension_id) REFERENCES extensions(id) ON DELETE CASCADE
);
COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;
DROP TABLE IF EXISTS extension_files;

CREATE TABLE extensions_v1 (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    source_url TEXT NOT NULL,
    author TEXT NOT NULL,
    lua_content TEXT NOT NULL,
    update_at TIMESTAMP NOT NULL,
    enabled BOOLEAN DEFAULT false,
    description TEXT NOT NULL,
    settings JSON DEFAULT '{}'
);

INSERT INTO extensions_v1 (
    id, name, source_url, author, lua_content, update_at, enabled, description, settings
)
SELECT
    id, name, source_url, author, lua_content, update_at, enabled, description, settings
FROM extensions
WHERE state = 'installed' AND package_id IS NULL;

DROP TABLE extensions;
ALTER TABLE extensions_v1 RENAME TO extensions;
COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;
