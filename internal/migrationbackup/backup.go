// Package migrationbackup snapshots an existing SQLite database into an
// ephemeral sibling directory before schema migrations run, verifies foreign
// key integrity afterward, removes the snapshot on success, and restores it
// automatically if the upgrade fails.
package migrationbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

// ErrUpgradeFailed marks an error that prevented a database schema upgrade
// from completing (including pre-upgrade backup failures, migration failures,
// and post-migration foreign-key check failures).
var ErrUpgradeFailed = errors.New("database upgrade failed")

// Backup holds a self-contained pre-migration snapshot of one SQLite database.
type Backup struct {
	target string
	dir    string
	path   string
	mode   os.FileMode
}

// ExistsWithData reports whether path resolves to an existing non-empty file.
// Brand-new or zero-byte database files have no pre-existing state to back up.
func ExistsWithData(path string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking database file: %w", err)
	}
	info, err := os.Stat(resolved)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking database file: %w", err)
	}
	return info.Mode().IsRegular() && info.Size() > 0, nil
}

// Create writes a single-transaction consistent copy of db to an ephemeral
// 0700 directory beside the resolved targetPath using VACUUM INTO. When mode
// is 0, the target file's existing permission bits are preserved.
func Create(ctx context.Context, db *sqlx.DB, targetPath string, mode os.FileMode) (*Backup, error) {
	resolved, err := filepath.EvalSymlinks(targetPath)
	if err != nil {
		return nil, fmt.Errorf("resolving database path for pre-upgrade backup: %w", err)
	}
	if mode == 0 {
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("reading database permissions for pre-upgrade backup: %w", err)
		}
		mode = info.Mode().Perm()
		if mode == 0 {
			mode = 0600
		}
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(resolved), ".marasi-upgrade-*")
	if err != nil {
		return nil, fmt.Errorf("creating pre-upgrade backup directory: %w", err)
	}
	backupPath := filepath.Join(tmpDir, "backup.sqlite")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, backupPath); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("%w: backing up database before upgrade: %w", ErrUpgradeFailed, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(backupPath, mode); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, fmt.Errorf("setting pre-upgrade backup permissions: %w", err)
		}
	}
	return &Backup{
		target: resolved,
		dir:    tmpDir,
		path:   backupPath,
		mode:   mode,
	}, nil
}

// Path returns the filesystem path of the snapshot file.
func (b *Backup) Path() string {
	if b == nil {
		return ""
	}
	return b.path
}

// Remove deletes the ephemeral backup and its temporary directory.
func (b *Backup) Remove() error {
	if b == nil || b.dir == "" {
		return nil
	}
	dir := b.dir
	b.dir = ""
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("removing pre-upgrade backup: %w", err)
	}
	return nil
}

// Restore replaces the target database file with the pre-upgrade snapshot and
// removes any stale WAL/SHM sidecars. All SQLite connections to the target
// database must be closed before Restore is called. If Restore fails, the
// backup file is kept on disk so the user does not lose their untouched copy.
func (b *Backup) Restore() error {
	if b == nil || b.path == "" {
		return nil
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(b.target + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing %s sidecar: %w", suffix, err)
		}
	}
	if err := os.Rename(b.path, b.target); err != nil {
		return fmt.Errorf("replacing database with pre-upgrade backup: %w", err)
	}
	if runtime.GOOS != "windows" && b.mode != 0 {
		_ = os.Chmod(b.target, b.mode)
	}
	_ = b.Remove()
	return nil
}

// RestoreOnFailure restores backup after a failed upgrade (with the database
// connection already closed) and annotates upgradeErr with ErrUpgradeFailed
// and the restore outcome.
func RestoreOnFailure(upgradeErr error, backup *Backup) error {
	if upgradeErr == nil {
		return nil
	}
	if backup == nil {
		if errors.Is(upgradeErr, ErrUpgradeFailed) {
			return upgradeErr
		}
		return fmt.Errorf("%w: %w", ErrUpgradeFailed, upgradeErr)
	}
	if restoreErr := backup.Restore(); restoreErr != nil {
		return fmt.Errorf("%w: %w (could not restore pre-upgrade backup; untouched copy kept at %s: %v)", ErrUpgradeFailed, upgradeErr, backup.Path(), restoreErr)
	}
	return fmt.Errorf("%w: %w (database restored to pre-upgrade state)", ErrUpgradeFailed, upgradeErr)
}

// CheckForeignKeys runs PRAGMA foreign_key_check and returns an error if any
// foreign key constraints are violated.
func CheckForeignKeys(ctx context.Context, db *sqlx.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("checking foreign keys after migration: %w", err)
	}
	defer rows.Close()

	const maxSamples = 5
	var samples []string
	total := 0
	for rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("reading foreign key check row: %w", err)
		}
		total++
		if len(samples) < maxSamples {
			rowLabel := "null"
			if rowid.Valid {
				rowLabel = strconv.FormatInt(rowid.Int64, 10)
			}
			samples = append(samples, fmt.Sprintf("%s(rowid=%s)->%s[fk=%d]", table, rowLabel, parent, fkid))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating foreign key check rows: %w", err)
	}
	if total == 0 {
		return nil
	}
	return fmt.Errorf("foreign key check failed after migration (%d violation(s): %s)", total, strings.Join(samples, ", "))
}
