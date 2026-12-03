-- +goose Up
-- Scoped WebSocket message reads (GET /websocket/{connection_id}/message) page
-- newest-first by id within one connection. An index on (connection_id, id)
-- lets SQLite walk one page in reverse index order without scanning and sorting
-- every message of a high-volume connection, matching idx_stream_messages_request_id.
CREATE INDEX IF NOT EXISTS idx_ws_msgs_connection_id_id
    ON websocket_messages(connection_id, id);

-- +goose Down
DROP INDEX IF EXISTS idx_ws_msgs_connection_id_id;
