-- +goose Up
-- A protobuf schema (GLOSSARY) is kept as its compiled definitions, a
-- serialized FileDescriptorSet; the .proto source is not kept
-- (docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md).
-- kind is how it was added, and origin the origin a reflection fetch read.
CREATE TABLE IF NOT EXISTS proto_schema (
    name TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('proto', 'descriptor-set', 'reflection')),
    origin TEXT NOT NULL DEFAULT '',
    descriptor_set BLOB NOT NULL,
    added_at DATETIME NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS proto_schema;
