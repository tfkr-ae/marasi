-- +goose NO TRANSACTION
-- +goose Up
-- Rename extensions schema to rigs:
--   extensions -> rigs (with idx_rigs_active_package_id)
--   extension_files -> rig_files (column extension_id -> rig_id)
--   logs.extension_id -> logs.rig_id (referencing rigs(id))
--   documents.owner_type: 'extension' -> 'rig' (CHECK IN ('client', 'rig'))
--   scope_rule.owner: 'extension' -> 'rig' (CHECK IN ('project', 'global', 'rig'))
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;

CREATE TABLE rigs (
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

INSERT INTO rigs (
    id, package_id, name, version, author, description,
    manifest_json, index_json, hooks_lua, routes_lua,
    enabled, state, installed_at, update_at
)
SELECT
    id, package_id, name, version, author, description,
    manifest_json, index_json, hooks_lua, routes_lua,
    enabled, state, installed_at, update_at
FROM extensions;

DROP TABLE extensions;

CREATE UNIQUE INDEX IF NOT EXISTS idx_rigs_active_package_id
    ON rigs (package_id)
    WHERE state = 'installed';

CREATE TABLE rig_files (
    rig_id TEXT NOT NULL,
    path TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('lib', 'asset')),
    content BLOB NOT NULL,
    mime_type TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    PRIMARY KEY (rig_id, path),
    FOREIGN KEY (rig_id) REFERENCES rigs(id) ON DELETE CASCADE
);

INSERT INTO rig_files (rig_id, path, kind, content, mime_type, size_bytes)
SELECT extension_id, path, kind, content, mime_type, size_bytes
FROM extension_files;

DROP TABLE extension_files;

CREATE TABLE logs_v2 (
    id TEXT PRIMARY KEY,
    timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
    level TEXT NOT NULL CHECK (level IN ('DEBUG', 'INFO', 'WARN', 'ERROR', 'FATAL')),
    message TEXT NOT NULL,
    context JSON DEFAULT '{}',
    request_id TEXT,
    rig_id TEXT,
    FOREIGN KEY (request_id) REFERENCES request(id) ON DELETE CASCADE,
    FOREIGN KEY (rig_id) REFERENCES rigs(id) ON DELETE CASCADE
);

INSERT INTO logs_v2 (id, timestamp, level, message, context, request_id, rig_id)
SELECT id, timestamp, level, message, context, request_id, extension_id
FROM logs;

DROP TABLE logs;
ALTER TABLE logs_v2 RENAME TO logs;
CREATE INDEX IF NOT EXISTS idx_logs_request_id ON logs(request_id);

CREATE TABLE documents_v2 (
    id TEXT PRIMARY KEY,
    owner_type TEXT NOT NULL CHECK (owner_type IN ('client', 'rig')),
    owner_id TEXT NOT NULL CHECK (length(owner_id) > 0),
    kind TEXT NOT NULL CHECK (length(kind) > 0),
    name TEXT NOT NULL CHECK (length(name) > 0),
    body JSON NOT NULL,
    body_size INTEGER NOT NULL CHECK (body_size >= 0),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    data_version INTEGER NOT NULL DEFAULT 1 CHECK (data_version >= 1),
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);

INSERT INTO documents_v2 (
    id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at
)
SELECT
    id,
    CASE WHEN owner_type = 'extension' THEN 'rig' ELSE owner_type END,
    owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at
FROM documents;

DROP TABLE documents;
ALTER TABLE documents_v2 RENAME TO documents;

CREATE INDEX IF NOT EXISTS idx_documents_owner_kind_updated
    ON documents (owner_type, owner_id, kind, updated_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_documents_owner_updated
    ON documents (owner_type, owner_id, updated_at DESC, id DESC);

CREATE TABLE scope_rule_v2 (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    action TEXT NOT NULL CHECK (action IN ('include', 'exclude')),
    scheme TEXT NOT NULL DEFAULT '',
    host TEXT NOT NULL DEFAULT '',
    port TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    note TEXT NOT NULL DEFAULT '',
    owner TEXT NOT NULL DEFAULT 'project' CHECK (owner IN ('project', 'global', 'rig')),
    owner_id TEXT NOT NULL DEFAULT ''
);

INSERT INTO scope_rule_v2 (id, action, scheme, host, port, path, enabled, note, owner, owner_id)
SELECT
    id, action, scheme, host, port, path, enabled, note,
    CASE WHEN owner = 'extension' THEN 'rig' ELSE owner END,
    owner_id
FROM scope_rule;

DROP TABLE scope_rule;
ALTER TABLE scope_rule_v2 RENAME TO scope_rule;

COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;

CREATE TABLE extensions (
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

INSERT INTO extensions (
    id, package_id, name, version, author, description,
    manifest_json, index_json, hooks_lua, routes_lua,
    enabled, state, installed_at, update_at
)
SELECT
    id, package_id, name, version, author, description,
    manifest_json, index_json, hooks_lua, routes_lua,
    enabled, state, installed_at, update_at
FROM rigs;

DROP TABLE rigs;

CREATE UNIQUE INDEX IF NOT EXISTS idx_extensions_active_package_id
    ON extensions (package_id)
    WHERE state = 'installed';

CREATE TABLE extension_files (
    extension_id TEXT NOT NULL,
    path TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('lib', 'asset')),
    content BLOB NOT NULL,
    mime_type TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    PRIMARY KEY (extension_id, path),
    FOREIGN KEY (extension_id) REFERENCES extensions(id) ON DELETE CASCADE
);

INSERT INTO extension_files (extension_id, path, kind, content, mime_type, size_bytes)
SELECT rig_id, path, kind, content, mime_type, size_bytes
FROM rig_files;

DROP TABLE rig_files;

CREATE TABLE logs_v1 (
    id TEXT PRIMARY KEY,
    timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
    level TEXT NOT NULL CHECK (level IN ('DEBUG', 'INFO', 'WARN', 'ERROR', 'FATAL')),
    message TEXT NOT NULL,
    context JSON DEFAULT '{}',
    request_id TEXT,
    extension_id TEXT,
    FOREIGN KEY (request_id) REFERENCES request(id) ON DELETE CASCADE,
    FOREIGN KEY (extension_id) REFERENCES extensions(id) ON DELETE CASCADE
);

INSERT INTO logs_v1 (id, timestamp, level, message, context, request_id, extension_id)
SELECT id, timestamp, level, message, context, request_id, rig_id
FROM logs;

DROP TABLE logs;
ALTER TABLE logs_v1 RENAME TO logs;
CREATE INDEX IF NOT EXISTS idx_logs_request_id ON logs(request_id);

CREATE TABLE documents_v1 (
    id TEXT PRIMARY KEY,
    owner_type TEXT NOT NULL CHECK (owner_type IN ('client', 'extension')),
    owner_id TEXT NOT NULL CHECK (length(owner_id) > 0),
    kind TEXT NOT NULL CHECK (length(kind) > 0),
    name TEXT NOT NULL CHECK (length(name) > 0),
    body JSON NOT NULL,
    body_size INTEGER NOT NULL CHECK (body_size >= 0),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    data_version INTEGER NOT NULL DEFAULT 1 CHECK (data_version >= 1),
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);

INSERT INTO documents_v1 (
    id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at
)
SELECT
    id,
    CASE WHEN owner_type = 'rig' THEN 'extension' ELSE owner_type END,
    owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at
FROM documents;

DROP TABLE documents;
ALTER TABLE documents_v1 RENAME TO documents;

CREATE INDEX IF NOT EXISTS idx_documents_owner_kind_updated
    ON documents (owner_type, owner_id, kind, updated_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_documents_owner_updated
    ON documents (owner_type, owner_id, updated_at DESC, id DESC);

CREATE TABLE scope_rule_v1 (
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

INSERT INTO scope_rule_v1 (id, action, scheme, host, port, path, enabled, note, owner, owner_id)
SELECT
    id, action, scheme, host, port, path, enabled, note,
    CASE WHEN owner = 'rig' THEN 'extension' ELSE owner END,
    owner_id
FROM scope_rule;

DROP TABLE scope_rule;
ALTER TABLE scope_rule_v1 RENAME TO scope_rule;

COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;
