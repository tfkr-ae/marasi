-- +goose Up
-- +goose StatementBegin
CREATE TABLE machine_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    body_threshold INTEGER NOT NULL DEFAULT 0 CHECK (body_threshold >= 0),
    websocket_max_message_size INTEGER NOT NULL DEFAULT 0 CHECK (websocket_max_message_size >= 0),
    stream_max_message_size INTEGER NOT NULL DEFAULT 0 CHECK (stream_max_message_size >= 0),
    documents_max_body_bytes INTEGER NOT NULL DEFAULT 0 CHECK (documents_max_body_bytes >= 0),
    documents_max_attachment_bytes INTEGER NOT NULL DEFAULT 0 CHECK (documents_max_attachment_bytes >= 0),
    documents_rig_quota_bytes INTEGER NOT NULL DEFAULT 0 CHECK (documents_rig_quota_bytes >= 0),
    documents_rig_max_count INTEGER NOT NULL DEFAULT 0 CHECK (documents_rig_max_count >= 0),
    documents_client_quota_bytes INTEGER NOT NULL DEFAULT 0 CHECK (documents_client_quota_bytes >= 0),
    updates_channel TEXT NOT NULL DEFAULT '' CHECK (updates_channel IN ('', 'release', 'nightly')),
    updates_auto_check INTEGER NOT NULL DEFAULT 1 CHECK (updates_auto_check IN (0, 1)),
    updated_at TEXT NOT NULL DEFAULT ''
);

INSERT INTO machine_settings (id) VALUES (1);

CREATE TABLE chrome_paths (
    position INTEGER PRIMARY KEY AUTOINCREMENT,
    os TEXT NOT NULL,
    path TEXT NOT NULL,
    UNIQUE (os, path)
);

CREATE TABLE chrome_profiles (
    position INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE
);

CREATE TABLE upstream_proxies (
    position INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    url TEXT NOT NULL,
    ca TEXT NOT NULL DEFAULT ''
);

CREATE TABLE global_scope_rules (
    position INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    action TEXT NOT NULL,
    scheme TEXT NOT NULL DEFAULT '',
    host TEXT NOT NULL DEFAULT '',
    port TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    note TEXT NOT NULL DEFAULT ''
);

CREATE TABLE given_builtin_scope_rules (
    position INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE
);

CREATE TABLE update_checks (
    channel TEXT PRIMARY KEY CHECK (channel IN ('release', 'nightly')),
    checked_at TEXT NOT NULL,
    latest_json TEXT NOT NULL DEFAULT '',
    error_text TEXT NOT NULL DEFAULT ''
);

CREATE TABLE update_nightlies (
    position INTEGER PRIMARY KEY AUTOINCREMENT,
    commit_hash TEXT NOT NULL UNIQUE,
    published_at TEXT NOT NULL
);

CREATE TABLE machine_config_imports (
    source TEXT PRIMARY KEY,
    status TEXT NOT NULL CHECK (status IN ('imported', 'absent')),
    imported_at TEXT NOT NULL
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS machine_config_imports;
DROP TABLE IF EXISTS update_nightlies;
DROP TABLE IF EXISTS update_checks;
DROP TABLE IF EXISTS given_builtin_scope_rules;
DROP TABLE IF EXISTS global_scope_rules;
DROP TABLE IF EXISTS upstream_proxies;
DROP TABLE IF EXISTS chrome_profiles;
DROP TABLE IF EXISTS chrome_paths;
DROP TABLE IF EXISTS machine_settings;
-- +goose StatementEnd
