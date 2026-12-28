-- +goose Up
-- +goose StatementBegin
CREATE TABLE replaced_extension_permissions (
    canonical_path TEXT NOT NULL,
    project_id TEXT NOT NULL,
    installation_uuid TEXT NOT NULL,
    permissions TEXT NOT NULL,
    PRIMARY KEY (canonical_path, project_id, installation_uuid)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS replaced_extension_permissions;
-- +goose StatementEnd
