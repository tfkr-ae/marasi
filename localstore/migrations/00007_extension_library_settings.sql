-- +goose Up
-- +goose StatementBegin
CREATE TABLE rig_library_settings (
    package_id TEXT PRIMARY KEY REFERENCES rig_library(package_id) ON DELETE CASCADE,
    settings_id TEXT NOT NULL,
    values_json TEXT NOT NULL DEFAULT '{}',
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    updated_at TEXT NOT NULL
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS rig_library_settings;
-- +goose StatementEnd
