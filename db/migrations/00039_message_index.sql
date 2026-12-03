-- +goose Up
-- WebSocket messages and stream messages have their own per-message contentless
-- FTS5 trigram index (docs/adr/2026-12-03-message-index-is-a-per-message-fts5-index.md).
-- Index rows are keyed on message_index_key.id rather than table rowids so
-- VACUUM never renumbers them.
CREATE TABLE IF NOT EXISTS message_index_key (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL CHECK (kind IN ('websocket', 'stream')),
    message_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL REFERENCES request(id) ON DELETE CASCADE,
    connection_id TEXT
);

CREATE INDEX IF NOT EXISTS idx_message_index_key_request_kind_id ON message_index_key (request_id, kind, id);
CREATE INDEX IF NOT EXISTS idx_message_index_key_connection_id ON message_index_key (connection_id, id);

CREATE VIRTUAL TABLE IF NOT EXISTS message_index USING fts5(
    payload,
    metadata,
    content = '',
    contentless_delete = 1,
    tokenize = 'trigram case_sensitive 0'
);

-- Leave deleted rows as tombstones for automerge so deleting a pair never
-- rewrites index segments inside the delete transaction.
INSERT INTO message_index (message_index, rank) VALUES ('deletemerge', 0);

-- Message capture records new messages here instead of writing message_index
-- inside each message's own transaction, and the repository indexes queued
-- messages in batches within 250 ms and before any read that depends on
-- message_index.
CREATE TABLE IF NOT EXISTS message_index_pending (
    kind TEXT NOT NULL CHECK (kind IN ('websocket', 'stream')),
    message_id TEXT NOT NULL,
    PRIMARY KEY (kind, message_id)
) WITHOUT ROWID;

-- Scoped WebSocket message reads (GET /websocket/{connection_id}/message) page
-- newest-first by id within one connection. An index on (connection_id, id)
-- lets SQLite walk one page in reverse index order without scanning and sorting
-- every message of a high-volume connection, matching idx_stream_messages_request_id.
CREATE INDEX IF NOT EXISTS idx_ws_msgs_connection_id_id
    ON websocket_messages(connection_id, id);

-- +goose Down
DROP INDEX IF EXISTS idx_ws_msgs_connection_id_id;
DROP TABLE IF EXISTS message_index_pending;
DROP TABLE IF EXISTS message_index;
DROP TABLE IF EXISTS message_index_key;
DELETE FROM background_job WHERE name = 'message_index';
