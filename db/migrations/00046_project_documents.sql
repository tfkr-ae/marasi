-- +goose Up
-- Project document store: owner-scoped revisioned JSON documents and immutable
-- binary document attachments
-- (docs/adr/2026-12-27-documents-are-owner-scoped-in-path-and-sql.md).
CREATE TABLE IF NOT EXISTS documents (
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

CREATE INDEX IF NOT EXISTS idx_documents_owner_kind_updated
    ON documents (owner_type, owner_id, kind, updated_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_documents_owner_updated
    ON documents (owner_type, owner_id, updated_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS document_attachments (
    id TEXT PRIMARY KEY,
    document_id TEXT NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    filename TEXT NOT NULL CHECK (length(filename) > 0),
    mime_type TEXT NOT NULL CHECK (length(mime_type) > 0),
    data BLOB NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    created_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_document_attachments_document_created
    ON document_attachments (document_id, created_at ASC, id ASC);

-- +goose Down
DROP TABLE IF EXISTS document_attachments;
DROP TABLE IF EXISTS documents;
