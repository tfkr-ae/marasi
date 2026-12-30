package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.ProjectRepository = (*Repository)(nil)

// GetProjectID implements domain.ProjectRepository, returning the project's
// persistent UUIDv7 from the singleton app row.
func (repo *Repository) GetProjectID() (uuid.UUID, error) {
	var raw string
	if err := repo.reader.Get(&raw, `SELECT project_id FROM app LIMIT 1`); err != nil {
		return uuid.Nil, fmt.Errorf("reading project id: %w", err)
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("parsing project id %q: %w", raw, err)
	}
	return id, nil
}

// SnapshotTo implements domain.ProjectRepository, writing a single-transaction
// consistent copy of the open project database to destination via VACUUM INTO.
// destination must not already exist. A failed snapshot may leave a partial
// file at destination, so write it in a temporary directory the caller removes.
func (repo *Repository) SnapshotTo(ctx context.Context, destination string) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("snapshotting project: %s: %w", destination, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("snapshotting project: %w", err)
	}
	if _, err := repo.writer.ExecContext(ctx, `VACUUM INTO ?`, destination); err != nil {
		return fmt.Errorf("snapshotting project: %w", err)
	}
	return nil
}

// mintProjectID generates a fresh UUIDv7 and writes it into app.project_id on
// db.
func mintProjectID(db *sqlx.DB) (uuid.UUID, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, fmt.Errorf("generating project id: %w", err)
	}
	res, err := db.Exec(`UPDATE app SET project_id = ?`, id.String())
	if err != nil {
		return uuid.Nil, fmt.Errorf("updating project id: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return uuid.Nil, fmt.Errorf("checking project id update: %w", err)
	}
	if affected == 0 {
		if _, err := db.Exec(`INSERT INTO app (version, project_id) VALUES ('1.0.0', ?)`, id.String()); err != nil {
			return uuid.Nil, fmt.Errorf("inserting project id: %w", err)
		}
	}
	return id, nil
}

func hasAppProjectIDColumn(connection *sqlx.DB) (bool, error) {
	var hasColumn int
	if err := connection.Get(&hasColumn, `SELECT COUNT(*) FROM pragma_table_info('app') WHERE name = 'project_id'`); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("checking app.project_id column: %w", err)
	}
	return hasColumn > 0, nil
}

// ResetProjectID mints a fresh UUIDv7 project_id in the closed project
// database at path without enabling WAL mode or leaving sidecar files behind.
// If the database predates migration 00047 (no app.project_id column), it
// returns uuid.Nil, nil so the copy will mint its own UUIDv7 when first opened.
func ResetProjectID(path string) (uuid.UUID, error) {
	dsn, err := fileDSN(path)
	if err != nil {
		return uuid.Nil, err
	}
	connection, err := sqlx.Connect("sqlite", dsn+"?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return uuid.Nil, fmt.Errorf("opening project to reset id: %w", err)
	}
	connection.SetMaxOpenConns(1)
	defer connection.Close()

	hasColumn, err := hasAppProjectIDColumn(connection)
	if err != nil {
		return uuid.Nil, err
	}
	if !hasColumn {
		return uuid.Nil, nil
	}
	id, err := mintProjectID(connection)
	if err != nil {
		return uuid.Nil, err
	}
	if err := connection.Close(); err != nil {
		return uuid.Nil, fmt.Errorf("closing project after resetting id: %w", err)
	}
	return id, nil
}

// openProjectReadOnly opens the project database at path for reading
// without changing anything beside it: no -wal or -shm file is created and
// no write lock is taken. A project with no -wal file has no open
// connection, since a connection in WAL mode keeps one, so it is read as
// immutable, which takes no lock and creates no file. A project with a -wal
// file, whether another Marasi holds it or a crash left it, is read through
// that -wal, so committed pairs still in the log count. A busy project fails
// at once rather than waiting. queryOnly also refuses statements that write,
// which VACUUM INTO counts among, though it writes only its own file.
func openProjectReadOnly(path string, queryOnly bool) (*sqlx.DB, error) {
	dsn, err := fileDSN(path)
	if err != nil {
		return nil, err
	}
	query := "?mode=ro&_pragma=busy_timeout(0)"
	if _, err := os.Lstat(path + "-wal"); errors.Is(err, os.ErrNotExist) {
		query = "?mode=ro&immutable=1"
	} else if err != nil {
		return nil, fmt.Errorf("checking project log: %w", err)
	}
	if _, err := os.Stat(path); err != nil {
		// SQLite would report a missing file as a generic open failure.
		return nil, fmt.Errorf("checking project: %w", err)
	}
	if queryOnly {
		query += "&_pragma=query_only(1)"
	}
	connection, err := sqlx.Open("sqlite", dsn+query)
	if err != nil {
		return nil, fmt.Errorf("opening project: %w", err)
	}
	connection.SetMaxOpenConns(1)
	return connection, nil
}

// ReadProjectID returns the persistent UUIDv7 project_id of the project at path
// without opening, migrating, or creating sidecar files beside it. Returns
// uuid.Nil, nil if the project predates migration 00047.
func ReadProjectID(path string) (uuid.UUID, error) {
	connection, err := openProjectReadOnly(path, true)
	if err != nil {
		return uuid.Nil, err
	}
	defer connection.Close()

	hasColumn, err := hasAppProjectIDColumn(connection)
	if err != nil {
		return uuid.Nil, err
	}
	if !hasColumn {
		return uuid.Nil, nil
	}
	var raw string
	if err := connection.Get(&raw, `SELECT project_id FROM app LIMIT 1`); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, nil
		}
		return uuid.Nil, fmt.Errorf("reading project id: %w", err)
	}
	if raw == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("parsing project id %q: %w", raw, err)
	}
	return id, nil
}

// ReadPairCount returns the pair count of the project at path, the figure
// the dashboard reports as pairs, without opening the project: it never
// migrates, takes ownership of, or waits on the project. A project whose
// schema predates the kept count (migration 00023) is an error rather than a
// scan, so a large old project never stalls the caller.
func ReadPairCount(path string) (int64, error) {
	connection, err := openProjectReadOnly(path, true)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	var count int64
	if err := connection.Get(&count, `SELECT `+pairCount); err != nil {
		return 0, fmt.Errorf("reading pair count: %w", err)
	}
	return count, nil
}

// SnapshotProject writes a consistent copy of the project at source to
// destination with VACUUM INTO, which reads one transaction, so pairs still
// in a live -wal are copied and a write in progress is not. destination must
// not exist: SnapshotProject never replaces a file. A failed copy may leave a
// partial file at destination, so write it in a directory the caller removes.
// A project migrated by a newer Marasi is refused with domain.ErrNewerMarasi,
// since ResetProjectID may not know how to give its copy an id.
func SnapshotProject(source, destination string) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("copying project: %s: %w", destination, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("copying project: %w", err)
	}
	dsn, err := fileDSN(source)
	if err != nil {
		return err
	}
	if err := refuseNewer(source, dsn); err != nil {
		return err
	}
	connection, err := openProjectReadOnly(source, false)
	if err != nil {
		return err
	}
	defer connection.Close()
	// VACUUM INTO refuses a destination that exists and is not empty.
	if _, err := connection.Exec(`VACUUM INTO ?`, destination); err != nil {
		return fmt.Errorf("copying project: %w", err)
	}
	return nil
}

// migrationTable is the table goose records Marasi's migrations in. Every
// Marasi project has it from its first open.
const migrationTable = "goose_db_version"

// sqliteHeader starts every SQLite database file.
const sqliteHeader = "SQLite format 3\x00"

// IsMarasiProjectFile reports whether file, open for reading, is a Marasi
// project: a SQLite database holding Marasi's migration table. It reads
// through file itself rather than a path, so the file checked is the file
// the caller holds, even if its path now names another. It reads the
// project file only, as an immutable database, so it takes no lock, creates
// no file, and does not see a table that is still only in a -wal.
func IsMarasiProjectFile(file *os.File) (bool, error) {
	header := make([]byte, len(sqliteHeader))
	_, err := file.ReadAt(header, 0)
	if errors.Is(err, io.EOF) || (err == nil && string(header) != sqliteHeader) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking project: %w", err)
	}
	dsn, err := fileDSN(openFilePath(file))
	if err != nil {
		return false, err
	}
	connection, err := sqlx.Open("sqlite", dsn+"?mode=ro&immutable=1&_pragma=query_only(1)")
	if err != nil {
		return false, fmt.Errorf("checking project: %w", err)
	}
	defer connection.Close()
	connection.SetMaxOpenConns(1)
	var tables int
	if err := connection.Get(&tables, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, migrationTable); err != nil {
		// A file with a SQLite header that SQLite cannot read is not one.
		return false, nil
	}
	return tables == 1, nil
}
