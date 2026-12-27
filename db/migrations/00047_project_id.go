package migrations

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddMigrationContext(upProjectID, downProjectID)
}

// upProjectID adds a persistent UUIDv7 project_id column to the singleton app
// table and populates it once for existing and newly created projects.
func upProjectID(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `ALTER TABLE app ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("adding app.project_id: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generating project id: %w", err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE app SET project_id = ? WHERE project_id = ''`, id.String())
	if err != nil {
		return fmt.Errorf("setting app.project_id: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking app.project_id update: %w", err)
	}
	if affected == 0 {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app`).Scan(&count); err != nil {
			return fmt.Errorf("counting app rows: %w", err)
		}
		if count == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO app (version, project_id) VALUES ('1.0.0', ?)`, id.String()); err != nil {
				return fmt.Errorf("inserting app row with project_id: %w", err)
			}
		}
	}
	return nil
}

// downProjectID drops app.project_id.
func downProjectID(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `ALTER TABLE app DROP COLUMN project_id`); err != nil {
		return fmt.Errorf("dropping app.project_id: %w", err)
	}
	return nil
}
