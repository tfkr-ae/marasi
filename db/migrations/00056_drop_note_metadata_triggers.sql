-- +goose Up
-- has_note is now derived on read from the notes table rather than maintained
-- on request.metadata by triggers, avoiding wide request row rewrites on bulk
-- note edits. Legacy $.has_note keys in existing request.metadata documents
-- are left untouched on open, overridden or removed on read, and stripped on
-- metadata writes.
DROP TRIGGER IF EXISTS note_inserted;
DROP TRIGGER IF EXISTS note_updated;
DROP TRIGGER IF EXISTS note_deleted;

-- +goose Down
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS note_inserted
AFTER INSERT ON notes
FOR EACH ROW
BEGIN
    UPDATE request
    SET metadata = CASE
        WHEN NEW.note IS NULL OR NEW.note = ''
            THEN json_remove(metadata, '$.has_note')
        ELSE json_set(metadata, '$.has_note', true)
    END
    WHERE id = NEW.request_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS note_updated
AFTER UPDATE ON notes
FOR EACH ROW
BEGIN
    UPDATE request
    SET metadata = CASE
        WHEN NEW.note IS NULL OR NEW.note = ''
            THEN json_remove(metadata, '$.has_note')
        ELSE json_set(metadata, '$.has_note', true)
    END
    WHERE id = NEW.request_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS note_deleted
AFTER DELETE ON notes
FOR EACH ROW
BEGIN
    UPDATE request
    SET metadata = json_remove(metadata, '$.has_note')
    WHERE id = OLD.request_id;
END;
-- +goose StatementEnd
