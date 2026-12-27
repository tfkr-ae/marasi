-- +goose Up
-- +goose StatementBegin
CREATE TABLE extension_library (
    package_id TEXT PRIMARY KEY,
    version TEXT NOT NULL,
    digest TEXT NOT NULL,
    manifest_json TEXT NOT NULL,
    index_json TEXT NOT NULL DEFAULT '',
    auto_include INTEGER NOT NULL DEFAULT 0 CHECK (auto_include IN (0, 1)),
    installed_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_extension_library_digest ON extension_library (digest);

CREATE TABLE trusted_packages (
    digest TEXT PRIMARY KEY,
    package_id TEXT NOT NULL DEFAULT '',
    granted_permissions TEXT NOT NULL DEFAULT '[]',
    approved_at TEXT NOT NULL
);

CREATE INDEX idx_trusted_packages_package_id ON trusted_packages (package_id);

CREATE TABLE project_activations (
    canonical_path TEXT NOT NULL,
    project_id TEXT NOT NULL,
    installation_uuid TEXT NOT NULL,
    digest TEXT NOT NULL,
    data_fingerprint TEXT NOT NULL,
    activated_at TEXT NOT NULL,
    PRIMARY KEY (canonical_path, project_id, installation_uuid)
);

CREATE INDEX idx_project_activations_digest ON project_activations (digest);
CREATE INDEX idx_project_activations_project_id ON project_activations (project_id);

CREATE TABLE trusted_checkpoint_scripts (
    digest TEXT PRIMARY KEY,
    approved_at TEXT NOT NULL
);

CREATE TABLE extension_secrets (
    package_id TEXT NOT NULL,
    secret_key TEXT NOT NULL,
    secret_value TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (package_id, secret_key)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS extension_secrets;
DROP TABLE IF EXISTS trusted_checkpoint_scripts;
DROP TABLE IF EXISTS project_activations;
DROP TABLE IF EXISTS trusted_packages;
DROP TABLE IF EXISTS extension_library;
-- +goose StatementEnd
