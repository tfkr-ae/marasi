-- +goose Up
-- +goose StatementBegin
ALTER TABLE extension_library RENAME TO rig_library;
DROP INDEX IF EXISTS idx_extension_library_digest;
CREATE INDEX idx_rig_library_digest ON rig_library (digest);

ALTER TABLE extension_secrets RENAME TO rig_secrets;
ALTER TABLE replaced_extension_permissions RENAME TO replaced_rig_permissions;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE replaced_rig_permissions RENAME TO replaced_extension_permissions;
ALTER TABLE rig_secrets RENAME TO extension_secrets;

DROP INDEX IF EXISTS idx_rig_library_digest;
ALTER TABLE rig_library RENAME TO extension_library;
CREATE INDEX idx_extension_library_digest ON extension_library (digest);
-- +goose StatementEnd
