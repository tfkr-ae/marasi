// Package schemaversion refuses a database that a newer Marasi has migrated.
package schemaversion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	_ "modernc.org/sqlite"
)

// Refuse returns an error wrapping domain.ErrNewerMarasi when the database at
// path has a migration applied that is later than latest, the newest this
// build has. dsn is the file URI of path, without a query. The error does not
// name the database, so the caller adds the path its user knows it by.
//
// It must run before the database is opened for writing, since connecting
// alone can write: it sets the journal mode and folds in a leftover -wal. The
// check itself reads through any -wal without folding it in. A database with
// no migrations recorded, or no file at path, passes.
func Refuse(ctx context.Context, path, dsn string, latest int64) error {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking database version: %w", err)
	}
	query := "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"
	// SQLite keeps the -wal beside a symlink's target. With none, no
	// connection is open, and an immutable read creates no files.
	if _, err := os.Lstat(resolved + "-wal"); errors.Is(err, os.ErrNotExist) {
		query = "?mode=ro&immutable=1"
	} else if err != nil {
		return fmt.Errorf("checking database log: %w", err)
	}
	connection, err := sqlx.Open("sqlite", dsn+query)
	if err != nil {
		return fmt.Errorf("checking database version: %w", err)
	}
	defer connection.Close()
	connection.SetMaxOpenConns(1)

	var tables int
	if err := connection.GetContext(ctx, &tables, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'goose_db_version'`); err != nil {
		return fmt.Errorf("checking database version: %w", err)
	}
	if tables == 0 {
		return nil
	}
	var version int64
	if err := connection.GetContext(ctx, &version, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1`); err != nil {
		return fmt.Errorf("checking database version: %w", err)
	}
	if version > latest {
		return fmt.Errorf("%w; update Marasi to open it (its database is version %d, and this build supports up to %d)",
			domain.ErrNewerMarasi, version, latest)
	}
	return nil
}
