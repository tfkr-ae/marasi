-- +goose Up

CREATE TABLE IF NOT EXISTS finding_retests (
    id TEXT PRIMARY KEY,
    finding_id TEXT NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
    status TEXT NOT NULL CHECK (status IN ('Fixed', 'Partial', 'Vulnerable')),
    note TEXT NOT NULL DEFAULT '',
    tested_at TIMESTAMP NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_finding_retests_finding_tested
    ON finding_retests (finding_id, tested_at ASC, id ASC);

CREATE TABLE IF NOT EXISTS finding_retest_requests (
    retest_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    PRIMARY KEY (retest_id, request_id),
    FOREIGN KEY(retest_id) REFERENCES finding_retests(id) ON DELETE CASCADE,
    FOREIGN KEY(request_id) REFERENCES request(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_finding_retest_requests_request_id
    ON finding_retest_requests (request_id);

-- +goose Down

DROP TABLE IF EXISTS finding_retest_requests;
DROP TABLE IF EXISTS finding_retests;
