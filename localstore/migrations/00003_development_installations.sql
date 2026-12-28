-- +goose Up
-- +goose StatementBegin
CREATE TABLE development_installations (
    canonical_path TEXT NOT NULL,
    project_id TEXT NOT NULL,
    installation_uuid TEXT NOT NULL,
    digest TEXT NOT NULL,
    PRIMARY KEY (canonical_path, project_id, installation_uuid)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS development_installations;
-- +goose StatementEnd
