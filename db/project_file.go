package db

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/jmoiron/sqlx"
)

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
// in a live -wal are copied and a write in progress is not. It copies into an
// empty temporary file beside destination and links that to destination, so
// it never replaces a file there and a failed copy leaves nothing behind.
func SnapshotProject(source, destination string) (err error) {
	connection, err := openProjectReadOnly(source, false)
	if err != nil {
		return err
	}
	defer connection.Close()
	temporary, err := os.CreateTemp(filepath.Dir(destination), "."+filepath.Base(destination)+".copy-*")
	if err != nil {
		return fmt.Errorf("creating project copy: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() {
		removeErr := os.Remove(temporaryPath)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		err = errors.Join(err, removeErr)
	}()
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("creating project copy: %w", err)
	}
	// VACUUM INTO writes into an empty file.
	if _, err := connection.Exec(`VACUUM INTO ?`, temporaryPath); err != nil {
		return fmt.Errorf("copying project: %w", err)
	}
	if err := os.Link(temporaryPath, destination); err != nil {
		return fmt.Errorf("naming project copy: %w", err)
	}
	return nil
}

// migrationTable is the table goose records Marasi's migrations in. Every
// Marasi project has it from its first open.
const migrationTable = "goose_db_version"

// sqliteHeader starts every SQLite database file.
const sqliteHeader = "SQLite format 3\x00"

// IsMarasiProject reports whether the file at path is a Marasi project: a
// SQLite database holding Marasi's migration table. It reads the file as
// ReadPairCount does, without opening the project. A file that cannot be
// read is an error.
func IsMarasiProject(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("checking project: %w", err)
	}
	header := make([]byte, len(sqliteHeader))
	_, err = io.ReadFull(file, header)
	file.Close()
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || (err == nil && string(header) != sqliteHeader) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking project: %w", err)
	}
	connection, err := openProjectReadOnly(path, true)
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var tables int
	if err := connection.Get(&tables, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, migrationTable); err != nil {
		return false, fmt.Errorf("checking project: %w", err)
	}
	return tables == 1, nil
}
