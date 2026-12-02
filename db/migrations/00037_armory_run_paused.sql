-- +goose NO TRANSACTION
-- +goose Up
-- An Armory run can be paused (GLOSSARY). SQLite cannot change a CHECK, so
-- armory_run is rebuilt with paused among its statuses. armory_entry and
-- armory_failed_attempt cascade from armory_run, so foreign keys are off
-- while the old table is dropped, outside goose's transaction, or the drop
-- would delete them.
PRAGMA foreign_keys = OFF;
BEGIN;
CREATE TABLE armory_run_paused (
    id TEXT PRIMARY KEY,
    template_id TEXT NOT NULL,
    template_snapshot TEXT NOT NULL,
    use_https BOOLEAN NOT NULL DEFAULT FALSE,
    wordlists JSON NOT NULL DEFAULT '[]',
    status TEXT NOT NULL CHECK (status IN ('draft', 'in_progress', 'paused', 'complete', 'failed', 'cancelled')),
    attack_type TEXT NOT NULL CHECK (attack_type IN ('harpoon', 'broadside', 'tandem', 'maelstrom')),
    max_concurrent INTEGER NOT NULL CHECK (max_concurrent > 0),
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at DATETIME,
    finished_at DATETIME,
    template_framing TEXT,
    FOREIGN KEY (template_id) REFERENCES armory_template(id) ON DELETE CASCADE
);
INSERT INTO armory_run_paused (id, template_id, template_snapshot, use_https, wordlists, status, attack_type, max_concurrent, created_at, started_at, finished_at, template_framing)
    SELECT id, template_id, template_snapshot, use_https, wordlists, status, attack_type, max_concurrent, created_at, started_at, finished_at, template_framing FROM armory_run;
DROP TABLE armory_run;
ALTER TABLE armory_run_paused RENAME TO armory_run;
CREATE INDEX IF NOT EXISTS idx_armory_run_template_id ON armory_run(template_id);
COMMIT;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
BEGIN;
CREATE TABLE armory_run_unpaused (
    id TEXT PRIMARY KEY,
    template_id TEXT NOT NULL,
    template_snapshot TEXT NOT NULL,
    use_https BOOLEAN NOT NULL DEFAULT FALSE,
    wordlists JSON NOT NULL DEFAULT '[]',
    status TEXT NOT NULL CHECK (status IN ('draft', 'in_progress', 'complete', 'failed', 'cancelled')),
    attack_type TEXT NOT NULL CHECK (attack_type IN ('harpoon', 'broadside', 'tandem', 'maelstrom')),
    max_concurrent INTEGER NOT NULL CHECK (max_concurrent > 0),
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at DATETIME,
    finished_at DATETIME,
    template_framing TEXT,
    FOREIGN KEY (template_id) REFERENCES armory_template(id) ON DELETE CASCADE
);
INSERT INTO armory_run_unpaused (id, template_id, template_snapshot, use_https, wordlists, status, attack_type, max_concurrent, created_at, started_at, finished_at, template_framing)
    SELECT id, template_id, template_snapshot, use_https, wordlists,
        CASE status WHEN 'paused' THEN 'cancelled' ELSE status END,
        attack_type, max_concurrent, created_at, started_at,
        CASE status WHEN 'paused' THEN CURRENT_TIMESTAMP ELSE finished_at END,
        template_framing FROM armory_run;
DROP TABLE armory_run;
ALTER TABLE armory_run_unpaused RENAME TO armory_run;
CREATE INDEX IF NOT EXISTS idx_armory_run_template_id ON armory_run(template_id);
COMMIT;
PRAGMA foreign_keys = ON;
