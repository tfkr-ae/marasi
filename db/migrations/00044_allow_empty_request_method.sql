-- +goose NO TRANSACTION
-- +goose Up
-- Raw launches can send non-HTTP or malformed payloads whose best-effort
-- Method is empty. SQLite cannot drop a CHECK constraint in place, so
-- request is rebuilt without CHECK (method <> ''). Foreign keys are turned
-- off outside a transaction so dropping the old table does not cascade to
-- referencing tables, and legacy_alter_table keeps existing foreign-key and
-- trigger references pointing at request.
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;
CREATE TABLE request_raw_method (
    id TEXT PRIMARY KEY,
    scheme TEXT NOT NULL CHECK (scheme <> ''),
    method TEXT NOT NULL,
    host TEXT NOT NULL,
    path TEXT NOT NULL,
    status TEXT DEFAULT 'N/A',
    status_code INTEGER DEFAULT -1,
    content_type TEXT DEFAULT '',
    length TEXT DEFAULT '0',
    metadata JSON DEFAULT '{}',
    requested_at DATETIME NOT NULL,
    responded_at DATETIME,
    request_raw BLOB,
    response_raw BLOB,
    upstream_proxy_name TEXT,
    upstream_proxy_address TEXT,
    client_protocol TEXT NOT NULL DEFAULT 'http/1.1',
    origin_protocol TEXT NOT NULL DEFAULT 'http/1.1',
    request_framing TEXT,
    response_framing TEXT,
    request_stream_ending TEXT,
    response_stream_ending TEXT,
    grpc_status INTEGER
);
INSERT INTO request_raw_method (
    id, scheme, method, host, path, status, status_code, content_type, length,
    metadata, requested_at, responded_at, request_raw, response_raw,
    upstream_proxy_name, upstream_proxy_address, client_protocol, origin_protocol,
    request_framing, response_framing, request_stream_ending, response_stream_ending,
    grpc_status
)
SELECT
    id, scheme, method, host, path, status, status_code, content_type, length,
    metadata, requested_at, responded_at, request_raw, response_raw,
    upstream_proxy_name, upstream_proxy_address, client_protocol, origin_protocol,
    request_framing, response_framing, request_stream_ending, response_stream_ending,
    grpc_status
FROM request;
DROP TABLE request;
ALTER TABLE request_raw_method RENAME TO request;
CREATE INDEX IF NOT EXISTS idx_request_host_id ON request(host, id);
CREATE INDEX IF NOT EXISTS idx_request_content_type_id ON request(content_type, id);
CREATE INDEX IF NOT EXISTS idx_request_method_id ON request(method, id);
CREATE INDEX IF NOT EXISTS idx_request_path_id ON request(path, id);
CREATE INDEX IF NOT EXISTS idx_request_status_code_id ON request(status_code, id);
CREATE INDEX IF NOT EXISTS idx_request_length_id ON request(CAST(nullif(length, '') AS INTEGER), id);
CREATE INDEX IF NOT EXISTS idx_request_armory_run_id
    ON request(CASE WHEN json_valid(metadata) THEN json_extract(metadata, '$."armory_run_id"') END, id)
    WHERE CASE WHEN json_valid(metadata) THEN json_extract(metadata, '$."armory_run_id"') END IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_request_client_protocol_id ON request(client_protocol, id);
CREATE INDEX IF NOT EXISTS idx_request_origin_protocol_id ON request(origin_protocol, id);
CREATE INDEX IF NOT EXISTS idx_request_method_nocase_id ON request(method COLLATE NOCASE, id);
CREATE INDEX IF NOT EXISTS idx_request_host_path_id_scheme ON request(host, path, id, scheme);
COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
PRAGMA legacy_alter_table = ON;
BEGIN;
CREATE TABLE request_nonempty_method (
    id TEXT PRIMARY KEY,
    scheme TEXT NOT NULL CHECK (scheme <> ''),
    method TEXT NOT NULL CHECK (method <> ''),
    host TEXT NOT NULL,
    path TEXT NOT NULL,
    status TEXT DEFAULT 'N/A',
    status_code INTEGER DEFAULT -1,
    content_type TEXT DEFAULT '',
    length TEXT DEFAULT '0',
    metadata JSON DEFAULT '{}',
    requested_at DATETIME NOT NULL,
    responded_at DATETIME,
    request_raw BLOB,
    response_raw BLOB,
    upstream_proxy_name TEXT,
    upstream_proxy_address TEXT,
    client_protocol TEXT NOT NULL DEFAULT 'http/1.1',
    origin_protocol TEXT NOT NULL DEFAULT 'http/1.1',
    request_framing TEXT,
    response_framing TEXT,
    request_stream_ending TEXT,
    response_stream_ending TEXT,
    grpc_status INTEGER
);
INSERT INTO request_nonempty_method (
    id, scheme, method, host, path, status, status_code, content_type, length,
    metadata, requested_at, responded_at, request_raw, response_raw,
    upstream_proxy_name, upstream_proxy_address, client_protocol, origin_protocol,
    request_framing, response_framing, request_stream_ending, response_stream_ending,
    grpc_status
)
SELECT
    id, scheme, CASE method WHEN '' THEN 'RAW' ELSE method END, host, path, status, status_code, content_type, length,
    metadata, requested_at, responded_at, request_raw, response_raw,
    upstream_proxy_name, upstream_proxy_address, client_protocol, origin_protocol,
    request_framing, response_framing, request_stream_ending, response_stream_ending,
    grpc_status
FROM request;
DROP TABLE request;
ALTER TABLE request_nonempty_method RENAME TO request;
CREATE INDEX IF NOT EXISTS idx_request_host_id ON request(host, id);
CREATE INDEX IF NOT EXISTS idx_request_content_type_id ON request(content_type, id);
CREATE INDEX IF NOT EXISTS idx_request_method_id ON request(method, id);
CREATE INDEX IF NOT EXISTS idx_request_path_id ON request(path, id);
CREATE INDEX IF NOT EXISTS idx_request_status_code_id ON request(status_code, id);
CREATE INDEX IF NOT EXISTS idx_request_length_id ON request(CAST(nullif(length, '') AS INTEGER), id);
CREATE INDEX IF NOT EXISTS idx_request_armory_run_id
    ON request(CASE WHEN json_valid(metadata) THEN json_extract(metadata, '$."armory_run_id"') END, id)
    WHERE CASE WHEN json_valid(metadata) THEN json_extract(metadata, '$."armory_run_id"') END IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_request_client_protocol_id ON request(client_protocol, id);
CREATE INDEX IF NOT EXISTS idx_request_origin_protocol_id ON request(origin_protocol, id);
CREATE INDEX IF NOT EXISTS idx_request_method_nocase_id ON request(method COLLATE NOCASE, id);
CREATE INDEX IF NOT EXISTS idx_request_host_path_id_scheme ON request(host, path, id, scheme);
COMMIT;
PRAGMA legacy_alter_table = OFF;
PRAGMA foreign_keys = ON;
