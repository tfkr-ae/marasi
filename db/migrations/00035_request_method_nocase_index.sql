-- +goose Up
-- The method query field ignores case (method = ? COLLATE NOCASE). A
-- BINARY index cannot serve that comparison, so this one does.
-- idx_request_method_id stays for the method sort, which keeps exact order.
CREATE INDEX IF NOT EXISTS idx_request_method_nocase_id ON request(method COLLATE NOCASE, id);

-- +goose Down
DROP INDEX IF EXISTS idx_request_method_nocase_id;
