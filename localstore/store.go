package localstore

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/filelock"
	"github.com/tfkr-ae/marasi/internal/migrationbackup"
	"github.com/tfkr-ae/marasi/internal/schemaversion"
	_ "modernc.org/sqlite"
)

//go:embed migrations/0*_*.sql
var embedLocalMigrations embed.FS

const (
	localDBFilename    = "marasi.db"
	localDBLockName    = "marasi.db.lock"
	extensionsDirName  = "rigs"
	archiveFileSuffix  = ".marasi-rig"
	configDirMode      = 0700
	extensionsDirMode  = 0700
	localDBFileMode    = 0600
	archiveFileMode    = 0600
	readerMaxOpenConns = 4
	// sqliteLocalPragmas uses modernc.org/sqlite's _pragma syntax so WAL mode,
	// busy_timeout, synchronous NORMAL, and foreign keys apply on every connection.
	sqliteLocalPragmas = "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
)

var (
	// ErrNotFound means the requested record does not exist in the machine-local store.
	ErrNotFound = errors.New("not found")
	// ErrInvalidSecretValue means a secret value is empty or exceeds the maximum byte size.
	ErrInvalidSecretValue = errors.New("invalid secret value")
)

// Store manages the instance machine's local SQLite database (configDir/marasi.db)
// and content-addressed rig package archives (configDir/rigs/<digest>.marasi-rig).
type Store struct {
	configDir     string
	dbPath        string
	extensionsDir string
	writer        *sqlx.DB
	reader        *sqlx.DB
}

// Open initializes configDir/marasi.db with 0600 permissions, WAL mode,
// busy_timeout, and dedicated local migrations, and ensures
// configDir/extensions exists with 0700 permissions. A database migrated by a
// newer Marasi is left as it was, with an error wrapping domain.ErrNewerMarasi.
func Open(ctx context.Context, configDir string) (*Store, error) {
	return openWithExtraMigrations(ctx, configDir)
}

func openWithExtraMigrations(ctx context.Context, configDir string, extraGoMigrations ...*goose.Migration) (*Store, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("opening local store: config directory is empty")
	}
	absConfigDir, err := filepath.Abs(configDir)
	if err != nil {
		return nil, fmt.Errorf("resolving config directory: %w", err)
	}
	if err := os.MkdirAll(absConfigDir, configDirMode); err != nil {
		return nil, fmt.Errorf("creating config directory: %w", err)
	}

	extDir := filepath.Join(absConfigDir, extensionsDirName)
	if err := os.MkdirAll(extDir, extensionsDirMode); err != nil {
		return nil, fmt.Errorf("creating rigs directory: %w", err)
	}
	if err := os.Chmod(extDir, extensionsDirMode); err != nil {
		return nil, fmt.Errorf("setting rigs directory permissions: %w", err)
	}

	dbPath := filepath.Join(absConfigDir, localDBFilename)
	// Serialize initial file creation and schema migrations across concurrent
	// service instances sharing one config directory so two startups never race
	// on goose_db_version or CREATE TABLE statements.
	lockPath := filepath.Join(absConfigDir, localDBLockName)
	lock, err := filelock.Acquire(ctx, lockPath, "local store")
	if err != nil {
		return nil, fmt.Errorf("acquiring local store migration lock: %w", err)
	}
	defer func() {
		_ = filelock.Unlock(lock)
		_ = lock.Close()
	}()

	dsn, err := fileDSN(dbPath)
	if err != nil {
		return nil, err
	}
	latest, err := latestLocalMigration()
	if err != nil {
		return nil, err
	}
	if err := schemaversion.Refuse(ctx, dbPath, dsn, latest); err != nil {
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}

	hadData, err := migrationbackup.ExistsWithData(dbPath)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}

	if err := ensurePrivateFile(dbPath, localDBFileMode); err != nil {
		return nil, fmt.Errorf("preparing local store file: %w", err)
	}

	writer, err := sqlx.ConnectContext(ctx, "sqlite", dsn+"?"+sqliteLocalPragmas+"&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("connecting local store writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	backup, err := applyLocalMigrations(ctx, writer, dbPath, hadData, extraGoMigrations...)
	if err != nil {
		_ = writer.Close()
		return nil, migrationbackup.RestoreOnFailure(err, backup)
	}
	if backup != nil {
		_ = backup.Remove()
	}

	if err := importLegacyMachineConfig(ctx, absConfigDir, writer); err != nil {
		_ = writer.Close()
		return nil, err
	}

	if err := os.Chmod(dbPath, localDBFileMode); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("setting local store permissions: %w", err)
	}

	reader, err := sqlx.ConnectContext(ctx, "sqlite", dsn+"?"+sqliteLocalPragmas+"&_pragma=query_only(1)")
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("connecting local store reader: %w", err)
	}
	reader.SetMaxOpenConns(readerMaxOpenConns)
	reader.SetMaxIdleConns(readerMaxOpenConns)

	return &Store{
		configDir:     absConfigDir,
		dbPath:        dbPath,
		extensionsDir: extDir,
		writer:        writer,
		reader:        reader,
	}, nil
}

// Close closes the reader pool first, waiting for in-flight reads to release
// WAL read marks, then closes the writer pool.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var readerErr error
	if s.reader != nil && s.reader != s.writer {
		readerErr = closePoolAndWait(s.reader)
	}
	var writerErr error
	if s.writer != nil {
		writerErr = s.writer.Close()
	}
	return errors.Join(readerErr, writerErr)
}

// DBPath returns the absolute path to configDir/marasi.db.
func (s *Store) DBPath() string {
	return s.dbPath
}

// ExtensionsDir returns the absolute path to configDir/rigs.
func (s *Store) ExtensionsDir() string {
	return s.extensionsDir
}

// ArchivePath returns the content-addressed path for digest under configDir/rigs.
func (s *Store) ArchivePath(digest string) (string, error) {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return "", err
	}
	return filepath.Join(s.extensionsDir, digest+archiveFileSuffix), nil
}

func (s *Store) inTxContext(ctx context.Context, fn func(*sqlx.Tx) error) error {
	tx, err := s.writer.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning local store transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing local store transaction: %w", err)
	}
	return nil
}

// latestLocalMigration returns the version of the newest migration this build
// has for the local store.
func latestLocalMigration() (int64, error) {
	names, err := fs.Glob(embedLocalMigrations, "migrations/*.sql")
	if err != nil {
		return 0, fmt.Errorf("listing local store migrations: %w", err)
	}
	var latest int64
	for _, name := range names {
		version, err := goose.NumericComponent(name)
		if err != nil {
			return 0, fmt.Errorf("reading local store migration version: %w", err)
		}
		latest = max(latest, version)
	}
	return latest, nil
}

func applyLocalMigrations(ctx context.Context, writer *sqlx.DB, dbPath string, hadData bool, extraGoMigrations ...*goose.Migration) (*migrationbackup.Backup, error) {
	migrationsFS, err := fs.Sub(embedLocalMigrations, "migrations")
	if err != nil {
		return nil, fmt.Errorf("loading local store migrations: %w", err)
	}
	opts := []goose.ProviderOption{
		goose.WithDisableGlobalRegistry(true),
	}
	if len(extraGoMigrations) > 0 {
		opts = append(opts, goose.WithGoMigrations(extraGoMigrations...))
	}
	provider, err := goose.NewProvider(
		goose.DialectSQLite3,
		writer.DB,
		migrationsFS,
		opts...,
	)
	if err != nil {
		return nil, fmt.Errorf("creating local store migration provider: %w", err)
	}
	statuses, err := provider.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading local store migration status: %w", err)
	}
	pending := 0
	for _, status := range statuses {
		if status.State == goose.StatePending {
			pending++
		}
	}
	if pending == 0 {
		return nil, nil
	}
	var backup *migrationbackup.Backup
	if hadData {
		backup, err = migrationbackup.Create(ctx, writer, dbPath, localDBFileMode)
		if err != nil {
			return nil, err
		}
	}
	if _, err := provider.Up(ctx); err != nil {
		return backup, fmt.Errorf("applying local store migrations: %w", err)
	}
	if err := migrationbackup.CheckForeignKeys(ctx, writer); err != nil {
		return backup, err
	}
	return backup, nil
}

func ensurePrivateFile(path string, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, mode)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

func fileDSN(name string) (string, error) {
	path, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("resolving local store path: %w", err)
	}
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String(), nil
}

func closePoolAndWait(pool *sqlx.DB) error {
	err := pool.Close()
	for pool.Stats().OpenConnections > 0 {
		time.Sleep(time.Millisecond)
	}
	return err
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTimestamp(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing timestamp %q: %w", raw, err)
	}
	return t.UTC(), nil
}
