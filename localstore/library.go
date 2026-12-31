package localstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// LibraryPackage represents the single active installed version of an extension
// package in the instance machine's Extension library.
type LibraryPackage struct {
	PackageID    string                   `json:"package_id"`
	Version      string                   `json:"version"`
	Digest       string                   `json:"digest"`
	Manifest     domain.ExtensionManifest `json:"manifest"`
	ManifestJSON json.RawMessage          `json:"-"`
	Index        *domain.ExtensionIndex   `json:"index,omitempty"`
	IndexJSON    json.RawMessage          `json:"-"`
	AutoInclude  bool                     `json:"auto_include"`
	InstalledAt  time.Time                `json:"installed_at"`
	UpdatedAt    time.Time                `json:"updated_at"`
}

type libraryRow struct {
	PackageID    string `db:"package_id"`
	Version      string `db:"version"`
	Digest       string `db:"digest"`
	ManifestJSON string `db:"manifest_json"`
	IndexJSON    string `db:"index_json"`
	AutoInclude  int    `db:"auto_include"`
	InstalledAt  string `db:"installed_at"`
	UpdatedAt    string `db:"updated_at"`
}

func (r libraryRow) toLibraryPackage() (LibraryPackage, error) {
	manifest, err := domain.ParseExtensionManifest([]byte(r.ManifestJSON))
	if err != nil {
		return LibraryPackage{}, fmt.Errorf("decoding stored manifest for %s: %w", r.PackageID, err)
	}
	var parsedIndex *domain.ExtensionIndex
	var indexJSON json.RawMessage
	if r.IndexJSON != "" {
		idx, err := domain.ParseExtensionIndex([]byte(r.IndexJSON))
		if err != nil {
			return LibraryPackage{}, fmt.Errorf("decoding stored index for %s: %w", r.PackageID, err)
		}
		parsedIndex = &idx
		indexJSON = json.RawMessage(r.IndexJSON)
	}
	installedAt, err := parseTimestamp(r.InstalledAt)
	if err != nil {
		return LibraryPackage{}, err
	}
	updatedAt, err := parseTimestamp(r.UpdatedAt)
	if err != nil {
		return LibraryPackage{}, err
	}
	return LibraryPackage{
		PackageID:    r.PackageID,
		Version:      r.Version,
		Digest:       r.Digest,
		Manifest:     manifest,
		ManifestJSON: json.RawMessage(r.ManifestJSON),
		Index:        parsedIndex,
		IndexJSON:    indexJSON,
		AutoInclude:  r.AutoInclude != 0,
		InstalledAt:  installedAt,
		UpdatedAt:    updatedAt,
	}, nil
}

// InstallLibraryPackage validates a .marasi-ext archive, writes it content-addressed
// to configDir/extensions/<digest>.marasi-ext with 0600 permissions, upserts the
// single active library entry for its package_id, and garbage-collects any
// previously referenced archive file that no library entry references anymore.
func (s *Store) InstallLibraryPackage(ctx context.Context, archiveBytes []byte) (LibraryPackage, error) {
	return s.InstallLibraryPackageForAPILevel(ctx, archiveBytes, 0)
}

// InstallLibraryPackageForAPILevel validates and installs a .marasi-ext archive,
// rejecting packages whose min_api_level exceeds maxAPILevel when maxAPILevel > 0.
func (s *Store) InstallLibraryPackageForAPILevel(ctx context.Context, archiveBytes []byte, maxAPILevel int) (LibraryPackage, error) {
	pkg, _, err := s.UpsertLibraryPackageForAPILevel(ctx, archiveBytes, maxAPILevel)
	return pkg, err
}

// UpsertLibraryPackageForAPILevel validates and installs a .marasi-rig archive,
// rejecting packages whose min_api_level exceeds maxAPILevel when maxAPILevel > 0,
// and reports whether it replaced an existing library entry for the package ID.
func (s *Store) UpsertLibraryPackageForAPILevel(ctx context.Context, archiveBytes []byte, maxAPILevel int) (LibraryPackage, bool, error) {
	outcome, err := s.UpsertLibraryPackageWithOutcome(ctx, archiveBytes, maxAPILevel)
	if err != nil {
		return LibraryPackage{}, false, err
	}
	return outcome.Package, outcome.Replaced, nil
}

// UpsertLibraryPackageWithOutcome validates and installs a .marasi-rig archive,
// rejecting packages whose min_api_level exceeds maxAPILevel when maxAPILevel > 0,
// pruning any saved global settings that no longer fit the updated manifest,
// and reporting both replacement and settings-pruning outcomes.
func (s *Store) UpsertLibraryPackageWithOutcome(ctx context.Context, archiveBytes []byte, maxAPILevel int) (LibraryPackageUpsert, error) {
	pkg, err := domain.ParseExtensionArchive(archiveBytes)
	if err != nil {
		return LibraryPackageUpsert{}, err
	}
	if maxAPILevel > 0 && !pkg.Manifest.CompatibleWithAPILevel(maxAPILevel) {
		return LibraryPackageUpsert{}, fmt.Errorf("%w: package %s requires API level %d (instance API level %d)",
			domain.ErrIncompatibleAPILevel, pkg.Manifest.ID, *pkg.Manifest.MinAPILevel, maxAPILevel)
	}
	return s.installValidatedPackage(ctx, pkg, archiveBytes)
}

func (s *Store) installValidatedPackage(ctx context.Context, pkg *domain.ExtensionPackage, archiveBytes []byte) (LibraryPackageUpsert, error) {
	if err := os.MkdirAll(s.extensionsDir, extensionsDirMode); err != nil {
		return LibraryPackageUpsert{}, fmt.Errorf("ensuring extensions directory: %w", err)
	}
	if err := os.Chmod(s.extensionsDir, extensionsDirMode); err != nil {
		return LibraryPackageUpsert{}, fmt.Errorf("setting extensions directory permissions: %w", err)
	}

	finalPath, err := s.ArchivePath(pkg.Digest)
	if err != nil {
		return LibraryPackageUpsert{}, err
	}

	tmpPath, err := writePrivateTempArchive(s.extensionsDir, archiveBytes)
	if err != nil {
		return LibraryPackageUpsert{}, err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	now := time.Now().UTC()
	nowStr := formatTimestamp(now)
	var outcome LibraryPackageUpsert

	err = s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		// Place the content-addressed archive while holding the IMMEDIATE
		// SQLite write lock so a concurrent delete cannot garbage-collect this
		// digest between file creation and row commit.
		if err := os.Rename(tmpPath, finalPath); err != nil {
			return fmt.Errorf("storing extension archive: %w", err)
		}
		renamed = true

		var (
			oldDigest   string
			installedAt = nowStr
			autoInclude = 0
		)
		var existing libraryRow
		err := tx.GetContext(ctx, &existing,
			`SELECT package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
			 FROM rig_library WHERE package_id = ?`, pkg.Manifest.ID)
		if err == nil {
			outcome.Replaced = true
			oldDigest = existing.Digest
			installedAt = existing.InstalledAt
			autoInclude = existing.AutoInclude
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading existing library entry: %w", err)
		}

		indexText := string(pkg.IndexJSON)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rig_library (
				package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(package_id) DO UPDATE SET
				version = excluded.version,
				digest = excluded.digest,
				manifest_json = excluded.manifest_json,
				index_json = excluded.index_json,
				updated_at = excluded.updated_at
		`, pkg.Manifest.ID, pkg.Manifest.Version, pkg.Digest, string(pkg.ManifestJSON), indexText, autoInclude, installedAt, nowStr); err != nil {
			return fmt.Errorf("upserting library entry: %w", err)
		}

		if oldDigest != "" && oldDigest != pkg.Digest {
			if err := s.removeUnreferencedArchiveTx(ctx, tx, oldDigest); err != nil {
				return err
			}
		}

		parsedInstalledAt, err := parseTimestamp(installedAt)
		if err != nil {
			return err
		}
		outcome.Package = LibraryPackage{
			PackageID:    pkg.Manifest.ID,
			Version:      pkg.Manifest.Version,
			Digest:       pkg.Digest,
			Manifest:     pkg.Manifest,
			ManifestJSON: json.RawMessage(slices.Clone(pkg.ManifestJSON)),
			Index:        pkg.Index,
			IndexJSON:    json.RawMessage(slices.Clone(pkg.IndexJSON)),
			AutoInclude:  autoInclude != 0,
			InstalledAt:  parsedInstalledAt,
			UpdatedAt:    now,
		}
		if outcome.Replaced {
			settingsState, pruned, err := pruneLibrarySettingsTx(ctx, tx, outcome.Package, nowStr)
			if err != nil {
				return err
			}
			outcome.SettingsPruned = pruned
			outcome.Settings = settingsState
		}
		return nil
	})
	if err != nil {
		if renamed {
			// If the transaction rolled back after moving finalPath into place,
			// remove it when no committed library row references this digest.
			_ = s.gcUnreferencedArchive(context.WithoutCancel(ctx), pkg.Digest)
		}
		return LibraryPackageUpsert{}, err
	}
	return outcome, nil
}

func (s *Store) gcUnreferencedArchive(ctx context.Context, digest string) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		return s.removeUnreferencedArchiveTx(ctx, tx, digest)
	})
}

// ListLibraryPackages returns all packages in the Extension library ordered by package_id.
func (s *Store) ListLibraryPackages(ctx context.Context) ([]LibraryPackage, error) {
	return s.queryLibraryPackages(ctx, `
		SELECT package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
		FROM rig_library
		ORDER BY package_id ASC
	`)
}

// ListAutoIncludePackages returns library packages marked auto_include = true
// ordered by package_id.
func (s *Store) ListAutoIncludePackages(ctx context.Context) ([]LibraryPackage, error) {
	return s.queryLibraryPackages(ctx, `
		SELECT package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
		FROM rig_library
		WHERE auto_include = 1
		ORDER BY package_id ASC
	`)
}

func (s *Store) queryLibraryPackages(ctx context.Context, query string) ([]LibraryPackage, error) {
	var rows []libraryRow
	if err := s.reader.SelectContext(ctx, &rows, query); err != nil {
		return nil, fmt.Errorf("listing library packages: %w", err)
	}
	items := make([]LibraryPackage, 0, len(rows))
	for _, row := range rows {
		pkg, err := row.toLibraryPackage()
		if err != nil {
			return nil, err
		}
		items = append(items, pkg)
	}
	return items, nil
}

// GetLibraryPackage returns the active library entry for packageID, or ErrNotFound.
func (s *Store) GetLibraryPackage(ctx context.Context, packageID string) (LibraryPackage, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return LibraryPackage{}, err
	}
	var row libraryRow
	err := s.reader.GetContext(ctx, &row, `
		SELECT package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
		FROM rig_library
		WHERE package_id = ?
	`, packageID)
	if errors.Is(err, sql.ErrNoRows) {
		return LibraryPackage{}, ErrNotFound
	}
	if err != nil {
		return LibraryPackage{}, fmt.Errorf("reading library package %s: %w", packageID, err)
	}
	return row.toLibraryPackage()
}

// ReadLibraryArchive reads the stored .marasi-ext archive bytes and metadata for packageID.
func (s *Store) ReadLibraryArchive(ctx context.Context, packageID string) ([]byte, LibraryPackage, error) {
	pkg, err := s.GetLibraryPackage(ctx, packageID)
	if err != nil {
		return nil, LibraryPackage{}, err
	}
	raw, err := s.ReadArchiveByDigest(ctx, pkg.Digest)
	if err != nil {
		return nil, LibraryPackage{}, err
	}
	return raw, pkg, nil
}

// ReadArchiveByDigest reads the stored .marasi-ext archive for digest using a
// bounded reader.
func (s *Store) ReadArchiveByDigest(_ context.Context, digest string) ([]byte, error) {
	archivePath, err := s.ArchivePath(digest)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(archivePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("opening extension archive %s: %w", digest, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, domain.MaxExtensionArchiveUploadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading extension archive %s: %w", digest, err)
	}
	if int64(len(raw)) > domain.MaxExtensionArchiveUploadBytes {
		return nil, fmt.Errorf("%w: stored archive %s exceeds maximum size", domain.ErrExtensionArchiveTooLarge, digest)
	}
	return raw, nil
}

// SetLibraryPackageAutoInclude updates auto_include for packageID and returns
// the updated library entry, or ErrNotFound if not installed.
func (s *Store) SetLibraryPackageAutoInclude(ctx context.Context, packageID string, autoInclude bool) (LibraryPackage, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return LibraryPackage{}, err
	}
	flag := 0
	if autoInclude {
		flag = 1
	}
	nowStr := formatTimestamp(time.Now().UTC())
	var row libraryRow
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE rig_library
			SET auto_include = ?, updated_at = ?
			WHERE package_id = ?
		`, flag, nowStr, packageID)
		if err != nil {
			return fmt.Errorf("updating auto_include for %s: %w", packageID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading updated row count for %s: %w", packageID, err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		if err := tx.GetContext(ctx, &row, `
			SELECT package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
			FROM rig_library WHERE package_id = ?
		`, packageID); err != nil {
			return fmt.Errorf("reloading library package %s: %w", packageID, err)
		}
		return nil
	})
	if err != nil {
		return LibraryPackage{}, err
	}
	return row.toLibraryPackage()
}

// DeleteLibraryPackage removes packageID from the Extension library, deletes
// any saved global settings for it, and deletes its archive file on disk when
// no other library entry references that digest.
func (s *Store) DeleteLibraryPackage(ctx context.Context, packageID string) error {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return err
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var digest string
		err := tx.GetContext(ctx, &digest, `SELECT digest FROM rig_library WHERE package_id = ?`, packageID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("looking up library package %s: %w", packageID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rig_library_settings WHERE package_id = ?`, packageID); err != nil {
			return fmt.Errorf("deleting library settings for %s: %w", packageID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rig_library WHERE package_id = ?`, packageID); err != nil {
			return fmt.Errorf("deleting library package %s: %w", packageID, err)
		}
		return s.removeUnreferencedArchiveTx(ctx, tx, digest)
	})
}

func (s *Store) removeUnreferencedArchiveTx(ctx context.Context, tx *sqlx.Tx, digest string) error {
	var refs int
	if err := tx.GetContext(ctx, &refs, `SELECT COUNT(*) FROM rig_library WHERE digest = ?`, digest); err != nil {
		return fmt.Errorf("counting archive references for %s: %w", digest, err)
	}
	if refs > 0 {
		return nil
	}
	archivePath, err := s.ArchivePath(digest)
	if err != nil {
		return err
	}
	if err := os.Remove(archivePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing unreferenced extension archive %s: %w", digest, err)
	}
	return nil
}

func writePrivateTempArchive(dir string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".ext-archive-*.tmp")
	if err != nil {
		return "", fmt.Errorf("creating temporary extension archive: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func(cause error) (string, error) {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", cause
	}
	if err := tmp.Chmod(archiveFileMode); err != nil {
		return cleanup(fmt.Errorf("setting temporary extension archive permissions: %w", err))
	}
	if _, err := tmp.Write(data); err != nil {
		return cleanup(fmt.Errorf("writing temporary extension archive: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(fmt.Errorf("syncing temporary extension archive: %w", err))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("closing temporary extension archive: %w", err)
	}
	return tmpPath, nil
}
