-- Extract Checkpoint out of the extensions table into a dedicated singleton
-- checkpoint_config table (docs/adr/2026-12-27-checkpoint-runs-in-an-isolated-predicate-vm-outside-extensions.md).

-- +goose Up
CREATE TABLE IF NOT EXISTS checkpoint_config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    lua_content TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO checkpoint_config (id, enabled, lua_content, updated_at)
SELECT 1, enabled, lua_content, COALESCE(update_at, CURRENT_TIMESTAMP)
FROM extensions
WHERE id = '01937d13-9632-75b1-9e73-c5129b06fa8c' OR name = 'checkpoint'
ORDER BY CASE WHEN id = '01937d13-9632-75b1-9e73-c5129b06fa8c' THEN 0 ELSE 1 END
LIMIT 1;

INSERT INTO checkpoint_config (id, enabled, lua_content, updated_at)
SELECT 1, TRUE, '-- Intercept Code
function interceptRequest(request)
	return 1~=1
end

function interceptResponse(response)
	return 1~=1
end

function interceptWebSocketMessage(message)
	return false
end

function interceptStreamMessage(message)
	return false
end
', CURRENT_TIMESTAMP
WHERE NOT EXISTS (SELECT 1 FROM checkpoint_config WHERE id = 1);

DELETE FROM extensions
WHERE id = '01937d13-9632-75b1-9e73-c5129b06fa8c' OR name = 'checkpoint';

-- +goose Down
INSERT INTO extensions (id, name, source_url, author, lua_content, update_at, enabled, description, settings)
SELECT '01937d13-9632-75b1-9e73-c5129b06fa8c', 'checkpoint', 'marasi-internal', 'Colms', lua_content, updated_at, enabled, 'Intercept Requests / Responses', '{}'
FROM checkpoint_config
WHERE id = 1
  AND NOT EXISTS (SELECT 1 FROM extensions WHERE id = '01937d13-9632-75b1-9e73-c5129b06fa8c' OR name = 'checkpoint');

DROP TABLE IF EXISTS checkpoint_config;
