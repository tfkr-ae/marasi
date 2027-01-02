package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/db/migrations"
	"github.com/tfkr-ae/marasi/internal/migrationbackup"
	"github.com/tfkr-ae/marasi/internal/schemaversion"
	"modernc.org/sqlite"
)

//go:embed migrations/0*_*.sql migrations/0*_*.go
var embedMigrations embed.FS

type migrationMeta struct {
	names         []string
	latestVersion int64
}

var embeddedMigrationMeta = sync.OnceValues(func() (migrationMeta, error) {
	var names []string
	for _, pattern := range []string{"migrations/0*_*.sql", "migrations/0*_*.go"} {
		matches, err := fs.Glob(embedMigrations, pattern)
		if err != nil {
			return migrationMeta{}, fmt.Errorf("listing migrations: %w", err)
		}
		for _, match := range matches {
			names = append(names, filepath.Base(match))
		}
	}
	slices.Sort(names)
	var latest int64
	if len(names) > 0 {
		prefix, _, _ := strings.Cut(names[len(names)-1], "_")
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			return migrationMeta{}, fmt.Errorf("parsing migration version %q: %w", names[len(names)-1], err)
		}
		latest = v
	}
	return migrationMeta{names: names, latestVersion: latest}, nil
})

// newDBCreates counts brand-new database creations in this process. Short-lived
// CLI processes that create only one project skip building emptyDBTemplate so
// they do not pay for an extra temp file and journal-mode flip.
var newDBCreates atomic.Int64

// emptyDBTemplate builds a freshly migrated, reconciled, and optimized empty
// SQLite database once per process so creating a new project or in-memory DB
// does not replay every historical migration from scratch.
var emptyDBTemplate = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "marasi-db-template-*")
	if err != nil {
		return nil, fmt.Errorf("creating template dir: %w", err)
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "template.marasi")
	dsn, err := fileDSN(path)
	if err != nil {
		return nil, err
	}
	writer, err := sqlx.Connect("sqlite", dsn+"?"+sqliteBasePragmas+"&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("connecting to template db: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	migrationsFS, err := fs.Sub(embedMigrations, "migrations")
	if err != nil {
		writer.Close()
		return nil, fmt.Errorf("creating migrations fs: %w", err)
	}
	reporter := &migrationReporter{}
	if _, _, err := migrate(writer, migrationsFS, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1})), reporter, migrateConfig{}); err != nil {
		writer.Close()
		return nil, err
	}
	if err := reconcileJobs(writer); err != nil {
		writer.Close()
		return nil, fmt.Errorf("reconciling template jobs: %w", err)
	}
	if err := optimize(writer); err != nil {
		writer.Close()
		return nil, fmt.Errorf("optimizing template db: %w", err)
	}
	// Switch to rollback journal mode before closing so the resulting file has
	// no WAL header and can be both copied for file DBs (which enable WAL on
	// connect) and deserialized directly into :memory: connections.
	if _, err := writer.Exec("PRAGMA journal_mode = DELETE;"); err != nil {
		writer.Close()
		return nil, fmt.Errorf("switching template journal mode: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("closing template db: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading template db: %w", err)
	}
	return raw, nil
})

func newMigrationProvider(sqlDB *sql.DB, migrationsFS fs.FS, opts ...goose.ProviderOption) (*goose.Provider, error) {
	baseOpts := make([]goose.ProviderOption, 0, 2+len(opts))
	baseOpts = append(baseOpts,
		goose.WithDisableGlobalRegistry(true),
		goose.WithGoMigrations(migrations.GoMigrations()...),
	)
	baseOpts = append(baseOpts, opts...)
	return goose.NewProvider(goose.DialectSQLite3, sqlDB, migrationsFS, baseOpts...)
}

func seedNewFile(path string, raw []byte) bool {
	if _, err := os.Lstat(path); err == nil {
		return false
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".marasi-init-*")
	if err != nil {
		return false
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return false
	}
	if err := tmp.Close(); err != nil {
		return false
	}
	return os.Link(tmpPath, path) == nil
}

func restoreInto(writer *sqlx.DB, raw []byte) error {
	tmp, err := os.CreateTemp("", "marasi-mem-seed-*")
	if err != nil {
		return fmt.Errorf("creating memory seed file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing memory seed file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing memory seed file: %w", err)
	}
	srcURI, err := fileDSN(tmpPath)
	if err != nil {
		return err
	}
	conn, err := writer.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("acquiring sqlite connection: %w", err)
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		restorer, ok := driverConn.(interface {
			NewRestore(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("sqlite driver does not support NewRestore")
		}
		backup, err := restorer.NewRestore(srcURI + "?mode=ro&immutable=1")
		if err != nil {
			return err
		}
		_, stepErr := backup.Step(-1)
		finishErr := backup.Finish()
		return errors.Join(stepErr, finishErr)
	})
}

// refuseNewer returns an error wrapping domain.ErrNewerMarasi when a newer
// Marasi migrated the project at path, whose file URI is dsn.
func refuseNewer(path, dsn string) error {
	meta, err := embeddedMigrationMeta()
	if err != nil {
		return err
	}
	return schemaversion.Refuse(context.Background(), path, dsn, meta.latestVersion)
}

func isUpToDate(db *sqlx.DB) bool {
	meta, err := embeddedMigrationMeta()
	if err != nil || len(meta.names) == 0 {
		return false
	}
	var count int
	var maxVersion int64
	err = db.QueryRow(`SELECT COUNT(DISTINCT version_id), COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1 AND version_id > 0`).Scan(&count, &maxVersion)
	return err == nil && count == len(meta.names) && maxVersion == meta.latestVersion
}

func reportAllMigrations(reporter *migrationReporter) ([]string, error) {
	meta, err := embeddedMigrationMeta()
	if err != nil {
		return nil, err
	}
	reporter.start(len(meta.names))
	for i, name := range meta.names {
		reporter.report(MigrationStep{Migration: name, Applied: i + 1, Total: len(meta.names)})
	}
	return meta.names, nil
}

const (
	// readerMaxOpenConns is the size of the query-only reader pool. Four
	// connections serve concurrent Ledger pages, counts, drawer reads, and
	// sitemap reads without multiplying per-connection SQLite page caches.
	readerMaxOpenConns = 4
	// sqliteBasePragmas are the connection pragmas shared by both pools.
	// modernc.org/sqlite reads only _pragma parameters; it ignores the
	// _journal, _timeout, and _fk spellings of other drivers.
	// synchronous NORMAL fsyncs only at WAL checkpoints
	// (docs/adr/2026-10-13-project-commits-fsync-only-at-checkpoints.md).
	sqliteBasePragmas = "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
)

// DB holds the writer and reader connection pools for one project database
// (docs/adr/2026-12-02-split-database-reads-from-writes.md).
type DB struct {
	writer *sqlx.DB
	reader *sqlx.DB
}

// Writer returns the single-connection write pool.
func (d *DB) Writer() *sqlx.DB { return d.writer }

// Reader returns the multi-connection query-only read pool. For an in-memory
// database it returns the same pool as Writer, because SQLite gives each
// connection its own private in-memory database.
func (d *DB) Reader() *sqlx.DB { return d.reader }

// Close closes the reader pool first and waits for in-flight reads to release
// their connections and WAL read marks, then closes the writer pool so SQLite
// checkpoints the WAL into the project file.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var readerErr error
	if d.reader != nil && d.reader != d.writer {
		readerErr = closePoolAndWait(d.reader)
	}
	var writerErr error
	if d.writer != nil {
		writerErr = d.writer.Close()
	}
	return errors.Join(readerErr, writerErr)
}

// closePoolAndWait closes pool and waits until every in-use connection has
// finished and closed. database/sql's Close closes idle connections and
// returns without waiting for checked-out connections; waiting ensures no
// reader still holds the SQLite file or a WAL read mark when the writer closes
// or the project switches.
func closePoolAndWait(pool *sqlx.DB) error {
	err := pool.Close()
	for pool.Stats().OpenConnections > 0 {
		time.Sleep(time.Millisecond)
	}
	return err
}

// Repository provides a centralized structure for database operations, holding
// the writer and reader connection pools.
// It acts as a receiver for methods that implement the various repository interfaces defined in the domain package.
type Repository struct {
	writer *sqlx.DB // writer is the single-connection write pool.
	reader *sqlx.DB // reader is the multi-connection query-only read pool.
	index  indexBuildState
	// annotationIndex is what the repository knows about the annotation
	// index backfill.
	annotationIndex indexBuildState
	// messageIndex is what the repository knows about the message index
	// backfill (docs/adr/2026-12-03-message-index-is-a-per-message-fts5-index.md).
	messageIndex indexBuildState
	// jobMu serialises background job batches with job resets, so a reset
	// never lands between a batch reading its progress and committing it.
	jobMu sync.Mutex
	// sitemapFrom, when set, means every pair with an id at or above it is
	// in the sitemap. jobMu guards it.
	sitemapFrom *uuid.UUID
	// captured counts the pairs captured in this session, for the periodic
	// statistics refresh.
	captured atomic.Int64
	// statisticsDue is set when captured passes a multiple of
	// optimizeEveryPairs, until RefreshStatisticsIfDue runs the refresh.
	statisticsDue atomic.Bool
	// indexQueue indexes captured pairs in batches (docs/adr/2026-10-09-traffic-index-builds-in-the-background.md).
	indexQueue indexQueue
	// messageIndexQueue indexes captured WebSocket and stream messages in
	// batches (docs/adr/2026-12-03-message-index-is-a-per-message-fts5-index.md).
	messageIndexQueue indexQueue
	// pairNumber is the last pair number issued (docs/adr/2026-10-16-pairs-are-numbered-in-capture-order.md).
	pairNumber atomic.Int64
	// scopeHandle is the repository's handle for the in_scope query field,
	// 0 until SetScopeStatus (db/scope_status.go).
	scopeHandle atomic.Int64
	// afterBulkFlush, when set by a test, runs between a bulk operation's
	// index flush and its transaction.
	afterBulkFlush func()
	// textPlan, when set by a test, forces the plan of every text
	// condition on heads or bodies in a list read.
	textPlan textPlan
	// walkCap, when set by a test, replaces textWalkCap, the most pairs a
	// walk's window holds.
	walkCap int
	// fastMu guards fast, the cached driver.Stmt writer session for the single
	// SQLite writer connection (db/capture_fast.go).
	fastMu sync.Mutex
	fast   *fastWriter
}

// optimizeEveryPairs is how many captured pairs pass between refreshes of
// the planner statistics while a project is open (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md).
const optimizeEveryPairs = 1000

// NewProxyRepo initializes a new Repository with the given DB connection pools.
func NewProxyRepo(d *DB) *Repository {
	repo := &Repository{writer: d.writer, reader: d.reader}
	highest, err := highestPairNumber(repo.reader)
	if err != nil {
		// Numbers then start at 1, and a capture whose number is taken
		// fails its insert rather than reusing a number.
		slog.Default().Error("Failed to read the highest pair number", "error", err)
	}
	repo.pairNumber.Store(highest)
	repo.resumeIndexQueue()
	repo.resumeMessageIndexQueue()
	return repo
}

// Close terminates both database connection pools, waiting for in-flight reads
// on the reader pool before closing the writer.
// It is critical to call this to free up database resources.
func (repo *Repository) Close() error {
	// Close refreshes the statistics below, so a refresh the writer would
	// run later is not due, and would find the connection closed.
	repo.statisticsDue.Store(false)
	repo.forgetScope()
	repo.closeIndexQueue()
	repo.closeMessageIndexQueue()
	// Close the reader pool first and wait for in-flight reads to finish and
	// release their WAL read marks before the writer checkpoints on close.
	var readerErr error
	if repo.reader != nil && repo.reader != repo.writer {
		readerErr = closePoolAndWait(repo.reader)
	}
	// Fold this session's captures into the pair count, so the next open
	// does not count them. Both of the fold's updates commit together, so
	// a failure leaves them to the next open to count once.
	_ = repo.inTx(func(tx *sqlx.Tx) error { return foldPairCount(tx) })
	// A failure to refresh the statistics must not keep the project open.
	_ = optimize(repo.writer)
	repo.closeFastWriter()
	writerErr := repo.writer.Close()
	if err := errors.Join(readerErr, writerErr); err != nil {
		return fmt.Errorf("closing repo: %w", err)
	}
	return nil
}

// MigrationStep is one migration New has applied to a project database.
type MigrationStep struct {
	// Migration is the migration's file name, such as 00001_init.sql.
	Migration string
	// Applied counts the migrations applied so far by this New, this one
	// included, out of Total pending when it started.
	Applied int
	Total   int
}

// Option configures New.
type Option func(*newSettings)

type newSettings struct {
	migrationProgress func(MigrationStep)
	migrationBackup   func()
	extraGoMigrations []*goose.Migration
}

// WithMigrationProgress makes New report each migration it applies to
// progress, in order. Progress runs on its own goroutine, so it never holds a
// migration back. New returns once every step has been reported, so progress
// must return.
func WithMigrationProgress(progress func(MigrationStep)) Option {
	return func(settings *newSettings) {
		settings.migrationProgress = progress
	}
}

// WithMigrationBackup makes New invoke onBackup right before taking the
// ephemeral pre-upgrade backup of an existing project database that has
// pending migrations. It is not called for new or already up-to-date projects.
func WithMigrationBackup(onBackup func()) Option {
	return func(settings *newSettings) {
		settings.migrationBackup = onBackup
	}
}

// New establishes writer and reader pools to a SQLite database file and applies all pending migrations.
// It configures both pools for WAL mode, normal sync, a busy timeout, and foreign keys; the writer
// pool holds one connection with immediate transactions, and the reader pool holds query-only
// connections so reads never queue behind writes.
//
// The `name` parameter should be the file path for the SQLite database.
//
// It returns a ready-to-use DB holding both pools or an error if connecting or migrations fail.
// A project migrated by a newer Marasi is left as it was, with an error wrapping domain.ErrNewerMarasi.
func New(name string, logger *slog.Logger, options ...Option) (*DB, error) {
	var settings newSettings
	for _, option := range options {
		option(&settings)
	}
	if logger == nil {
		logger = slog.Default()
	}

	dbLogger := logger.With("component", "db")
	dbLogger.Info("Connecting to SQLite...", "path", name)

	dsn := name
	if name == "" {
		// SQLite's private temporary database. The driver reads the
		// parameters only after a non-empty name.
		dsn = "file:"
	}
	isFile := name != ":memory:" && name != ""
	var seeded bool
	var hadData bool
	if isFile {
		var err error
		if dsn, err = fileDSN(name); err != nil {
			return nil, err
		}
		if _, statErr := os.Lstat(name); errors.Is(statErr, os.ErrNotExist) && len(settings.extraGoMigrations) == 0 && newDBCreates.Add(1) > 1 {
			if tpl, tplErr := emptyDBTemplate(); tplErr == nil {
				seeded = seedNewFile(name, tpl)
			}
		}
		if !seeded {
			if err := refuseNewer(name, dsn); err != nil {
				dbLogger.Error("Failed to check the database version", "error", err)
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			hadData, err = migrationbackup.ExistsWithData(name)
			if err != nil {
				dbLogger.Error("Failed to inspect existing database", "error", err)
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	writer, err := sqlx.Connect("sqlite", dsn+"?"+sqliteBasePragmas+"&_txlock=immediate")
	if err != nil {
		dbLogger.Error("Failed to connect to database", "error", err)
		return nil, fmt.Errorf("connecting to db: %w", err)
	}

	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	if !isFile && len(settings.extraGoMigrations) == 0 && newDBCreates.Add(1) > 1 {
		if tpl, tplErr := emptyDBTemplate(); tplErr == nil {
			if err := restoreInto(writer, tpl); err == nil {
				seeded = true
			}
		}
	}

	reporter := &migrationReporter{progress: settings.migrationProgress}
	var applied []string
	if seeded {
		// emptyDBTemplate carries the project_id minted when the template was
		// built once per process; replace it so every seeded project gets its
		// own persistent UUIDv7.
		if _, err := mintProjectID(writer); err != nil {
			writer.Close()
			dbLogger.Error("Failed to assign project id", "error", err)
			return nil, err
		}
		applied, err = reportAllMigrations(reporter)
		reporter.finish()
		if err != nil {
			writer.Close()
			dbLogger.Error("Failed to report migrations", "error", err)
			return nil, err
		}
		dbLogger.Info("Migrations completed", "count", len(applied), "applied", applied)
	} else {
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			writer.Close()
			dbLogger.Error("Failed to load migration file system", "error", err)
			return nil, fmt.Errorf("creating migrations fs: %w", err)
		}

		cfg := migrateConfig{
			onBackup:          settings.migrationBackup,
			extraGoMigrations: settings.extraGoMigrations,
		}
		if isFile && hadData {
			cfg.backupTarget = name
		}
		var backup *migrationbackup.Backup
		applied, backup, err = migrate(writer, migrationsFS, logger, reporter, cfg)
		reporter.finish()
		if err != nil {
			_ = writer.Close()
			err = migrationbackup.RestoreOnFailure(err, backup)
			dbLogger.Error("Failed to apply migrations", "error", err)
			return nil, err
		}
		if backup != nil {
			if rmErr := backup.Remove(); rmErr != nil {
				dbLogger.Warn("Failed to remove pre-upgrade backup", "path", backup.Path(), "error", rmErr)
			}
		}
		if len(applied) > 0 {
			dbLogger.Info("Migrations completed", "count", len(applied), "applied", applied)
		} else {
			dbLogger.Info("Migrations up to date", "count", 0)
		}
		if err := reconcileJobs(writer); err != nil {
			writer.Close()
			dbLogger.Error("Failed to reconcile background jobs", "error", err)
			return nil, fmt.Errorf("reconciling background jobs: %w", err)
		}
		if err := optimize(writer); err != nil {
			writer.Close()
			dbLogger.Error("Failed to optimize the database", "error", err)
			return nil, fmt.Errorf("optimizing the database: %w", err)
		}
	}

	reader := writer
	if isFile {
		reader, err = sqlx.Connect("sqlite", dsn+"?"+sqliteBasePragmas+"&_pragma=query_only(1)")
		if err != nil {
			writer.Close()
			dbLogger.Error("Failed to connect reader pool to database", "error", err)
			return nil, fmt.Errorf("connecting reader pool: %w", err)
		}
		reader.SetMaxOpenConns(readerMaxOpenConns)
		reader.SetMaxIdleConns(readerMaxOpenConns)
	}

	return &DB{writer: writer, reader: reader}, nil
}

// fileDSN returns the SQLite file URI, without a query, for the database
// file at name.
func fileDSN(name string) (string, error) {
	path, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("resolving database path: %w", err)
	}
	path = filepath.ToSlash(path)
	// SQLite file URIs use /C:/... for absolute Windows drive paths.
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String(), nil
}

type migrateConfig struct {
	backupTarget      string
	onBackup          func()
	extraGoMigrations []*goose.Migration
}

// migrate applies the pending migrations one at a time, reporting each, and
// returns the names of those it applied plus any ephemeral pre-upgrade backup
// taken so the caller can remove it on success or restore it after closing db
// on failure.
func migrate(db *sqlx.DB, migrationsFS fs.FS, logger *slog.Logger, reporter *migrationReporter, cfg migrateConfig) ([]string, *migrationbackup.Backup, error) {
	if len(cfg.extraGoMigrations) == 0 && isUpToDate(db) {
		return nil, nil, nil
	}
	providerOpts := []goose.ProviderOption{
		goose.WithVerbose(true),
		goose.WithSlog(logger),
	}
	if len(cfg.extraGoMigrations) > 0 {
		providerOpts = append(providerOpts, goose.WithGoMigrations(cfg.extraGoMigrations...))
	}
	provider, err := newMigrationProvider(db.DB, migrationsFS, providerOpts...)
	if err != nil {
		return nil, nil, fmt.Errorf("creating goose provider: %w", err)
	}
	ctx := context.Background()
	statuses, err := provider.Status(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("reading migration status: %w", err)
	}
	total := 0
	for _, status := range statuses {
		if status.State == goose.StatePending {
			total++
		}
	}
	if total == 0 {
		return nil, nil, nil
	}
	var backup *migrationbackup.Backup
	if cfg.backupTarget != "" {
		if cfg.onBackup != nil {
			cfg.onBackup()
		}
		backup, err = migrationbackup.Create(ctx, db, cfg.backupTarget, 0)
		if err != nil {
			return nil, nil, err
		}
	}
	reporter.start(total)
	applied := make([]string, 0, total)
	for len(applied) < total {
		result, err := provider.UpByOne(ctx)
		if err != nil {
			return applied, backup, fmt.Errorf("applying migration: %w", err)
		}
		applied = append(applied, result.Source.Path)
		reporter.report(MigrationStep{Migration: result.Source.Path, Applied: len(applied), Total: total})
	}
	if err := migrationbackup.CheckForeignKeys(ctx, db); err != nil {
		return applied, backup, err
	}
	return applied, backup, nil
}

// migrationReporter hands migration steps to a progress callback on its own
// goroutine. Its queue holds every pending step, so reporting one never waits
// on the callback.
type migrationReporter struct {
	progress func(MigrationStep)
	steps    chan MigrationStep
	done     chan struct{}
}

func (reporter *migrationReporter) start(total int) {
	if reporter.progress == nil || total == 0 {
		return
	}
	reporter.steps = make(chan MigrationStep, total)
	reporter.done = make(chan struct{})
	go func() {
		defer close(reporter.done)
		for step := range reporter.steps {
			reporter.progress(step)
		}
	}()
}

func (reporter *migrationReporter) report(step MigrationStep) {
	if reporter.steps != nil {
		reporter.steps <- step
	}
}

// finish waits until every reported step has reached the callback, so a
// caller of New sees all of them before New returns.
func (reporter *migrationReporter) finish() {
	if reporter.steps != nil {
		close(reporter.steps)
		<-reporter.done
	}
}

// optimize refreshes the statistics the planner uses to choose between a
// sort index and a filter's index (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md) with
// PRAGMA optimize, which analyses only the tables whose size has changed
// a lot since their last analysis. 0x10000 checks every table, not only
// those this connection has used, since reads run on the reader pool.
// analysis_limit keeps each analysis of a large project to a sample; it is
// set every time because the pool may have replaced the connection. The FTS5
// shadow tables are then pinned again, since optimize may have measured them.
func optimize(db *sqlx.DB) error {
	if _, err := db.Exec(`PRAGMA analysis_limit = 400; PRAGMA optimize = 0x10002`); err != nil {
		return err
	}
	if err := pinSearchIndexStatistics(db); err != nil {
		return fmt.Errorf("pinning search index statistics: %w", err)
	}
	return nil
}

// pairCaptured counts a captured pair and, every optimizeEveryPairs pairs,
// marks the planner statistics due for a refresh. Statistics taken when a
// project was opened small would otherwise steer list reads for the rest of
// a long session. The refresh is not run here: capture runs on the proxy's
// database writer, and a refresh holds it long enough for a WebSocket relay
// waiting on the writer to miss its close deadline.
func (repo *Repository) pairCaptured() {
	repo.pairsCaptured(1)
}

func (repo *Repository) pairsCaptured(n int64) {
	if n <= 0 {
		return
	}
	before := repo.captured.Add(n) - n
	if (before+n)/optimizeEveryPairs > before/optimizeEveryPairs {
		repo.statisticsDue.Store(true)
	}
}

// RefreshStatisticsIfDue refreshes the planner statistics when captures
// have marked them due (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md). The proxy's database writer calls it when
// it has been idle for a while, so the refresh does not hold up capture. A
// failed refresh leaves the old statistics until the project next opens or
// closes.
func (repo *Repository) RefreshStatisticsIfDue() {
	if repo.statisticsDue.CompareAndSwap(true, false) {
		if err := optimize(repo.writer); err == nil {
			repo.reloadReaderStatistics()
		}
	}
}

// reloadReaderStatistics recycles idle reader connections so they pick up new
// sqlite_stat1 rows on their next query. ANALYZE bumps SQLite's schema cookie,
// which already invalidates open readers, whereas direct writes to sqlite_stat1
// (such as pinSearchIndexStatistics) do not.
func (repo *Repository) reloadReaderStatistics() {
	if repo.reader == nil || repo.reader == repo.writer {
		return
	}
	repo.reader.SetMaxIdleConns(0)
	repo.reader.SetMaxIdleConns(readerMaxOpenConns)
}

// pinSearchIndexStatistics gives every FTS5 shadow table the statistics
// SQLite assumes for a table it has never analysed, a million rows, in place
// of whatever ANALYZE measured. FTS5 reads and writes its shadow tables only
// by key, so measured statistics can only make that worse: taken while a
// project is new, they record a two-row traffic_index_data, and the planner
// runs the rowid-range DELETE that every FTS5 segment merge issues as a full
// scan of the index. Each capture then costs more the larger the index has
// grown, until the project is reopened and analysed again. Deleting the rows
// is not enough: reloading statistics keeps a table's last measured size.
func pinSearchIndexStatistics(db *sqlx.DB) error {
	var statTables []string
	if err := db.Select(&statTables, `SELECT name FROM sqlite_schema
		WHERE type = 'table' AND name IN ('sqlite_stat1', 'sqlite_stat4')`); err != nil {
		return err
	}
	if !slices.Contains(statTables, "sqlite_stat1") {
		return nil
	}
	shadows := `SELECT s.name FROM sqlite_schema s
		JOIN sqlite_schema v ON v.type = 'table' AND v.sql LIKE 'CREATE VIRTUAL TABLE%USING fts5%'
		WHERE s.type = 'table' AND s.name IN (v.name || '_data', v.name || '_idx',
			v.name || '_content', v.name || '_docsize', v.name || '_config')`
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stat := range statTables {
		if _, err := tx.Exec(`DELETE FROM ` + stat + ` WHERE tbl IN (` + shadows + `)`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO sqlite_stat1 (tbl, idx, stat)
		SELECT name, NULL, '1000000' FROM (` + shadows + `)`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = db.Exec(`ANALYZE sqlite_schema`)
	return err
}
