package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.ExtensionRepository = (*Repository)(nil)

// dbExtension represents the structure of a packaged extension row in SQLite.
type dbExtension struct {
	ID           uuid.UUID      `db:"id"`
	PackageID    sql.NullString `db:"package_id"`
	Name         string         `db:"name"`
	Version      string         `db:"version"`
	Author       string         `db:"author"`
	Description  string         `db:"description"`
	ManifestJSON sql.NullString `db:"manifest_json"`
	IndexJSON    sql.NullString `db:"index_json"`
	HooksLua     sql.NullString `db:"hooks_lua"`
	RoutesLua    sql.NullString `db:"routes_lua"`
	Enabled      bool           `db:"enabled"`
	State        string         `db:"state"`
	InstalledAt  time.Time      `db:"installed_at"`
	UpdatedAt    time.Time      `db:"update_at"`
}

type dbExtensionFile struct {
	ExtensionID uuid.UUID `db:"rig_id"`
	Path        string    `db:"path"`
	Kind        string    `db:"kind"`
	Content     []byte    `db:"content"`
	MimeType    string    `db:"mime_type"`
	SizeBytes   int64     `db:"size_bytes"`
}

const extensionSelectColumns = `id, package_id, name, version, author, description,
	manifest_json, index_json, hooks_lua, routes_lua, enabled, state, installed_at, update_at`

func nullStringPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	s := ns.String
	return &s
}

func stringPtrNull(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}

// toDomainExtension converts a dbExtension struct to its domain.Extension representation.
func toDomainExtension(dbExt *dbExtension) *domain.Extension {
	state := domain.ExtensionState(dbExt.State)
	if state == "" {
		state = domain.ExtensionStateInstalled
	}
	installedAt := dbExt.InstalledAt
	if installedAt.IsZero() {
		installedAt = dbExt.UpdatedAt
	}
	return &domain.Extension{
		ID:           dbExt.ID,
		PackageID:    nullStringPtr(dbExt.PackageID),
		Name:         dbExt.Name,
		Version:      dbExt.Version,
		Author:       dbExt.Author,
		Description:  dbExt.Description,
		ManifestJSON: nullStringPtr(dbExt.ManifestJSON),
		IndexJSON:    nullStringPtr(dbExt.IndexJSON),
		HooksLua:     nullStringPtr(dbExt.HooksLua),
		RoutesLua:    nullStringPtr(dbExt.RoutesLua),
		Enabled:      dbExt.Enabled,
		State:        state,
		InstalledAt:  installedAt,
		UpdatedAt:    dbExt.UpdatedAt,
	}
}

func toDomainExtensionFile(row dbExtensionFile) domain.ExtensionFile {
	return domain.ExtensionFile{
		ExtensionID: row.ExtensionID,
		Path:        row.Path,
		Kind:        domain.ExtensionPackageFileKind(row.Kind),
		Content:     row.Content,
		MimeType:    row.MimeType,
		SizeBytes:   row.SizeBytes,
	}
}

// GetExtensions implements the domain.ExtensionRepository interface.
// It retrieves all extension metadata rows without loading extension_files blobs.
func (repo *Repository) GetExtensions() ([]*domain.Extension, error) {
	var dbExts []*dbExtension
	query := `SELECT ` + extensionSelectColumns + ` FROM rigs ORDER BY id ASC`

	err := repo.reader.Select(&dbExts, query)
	if err != nil {
		return nil, fmt.Errorf("fetching all extensions: %w", err)
	}

	domainExts := make([]*domain.Extension, len(dbExts))
	for i, dbExt := range dbExts {
		domainExts[i] = toDomainExtension(dbExt)
	}
	return domainExts, nil
}

// GetExtensionByUUID implements the domain.ExtensionRepository interface.
func (repo *Repository) GetExtensionByUUID(id uuid.UUID) (*domain.Extension, error) {
	var dbExt dbExtension
	query := `SELECT ` + extensionSelectColumns + ` FROM rigs WHERE id = ?`

	err := repo.reader.Get(&dbExt, query, id)
	if err != nil {
		return nil, fmt.Errorf("fetching extension %s: %w", id, err)
	}

	return toDomainExtension(&dbExt), nil
}

// SetExtensionEnabledByUUID implements the domain.ExtensionRepository interface.
func (repo *Repository) SetExtensionEnabledByUUID(id uuid.UUID, enabled bool) error {
	query := `UPDATE rigs SET enabled = ? WHERE id = ?`

	result, err := repo.writer.Exec(query, enabled, id)
	if err == nil {
		err = changedRow(result, sql.ErrNoRows)
	}
	if err != nil {
		return fmt.Errorf("updating enabled for extension %s: %w", id, err)
	}
	return nil
}

// InsertPackageExtension implements domain.ExtensionRepository, inserting the
// packaged extension metadata row and its lib/asset extension_files atomically.
func (repo *Repository) InsertPackageExtension(extension *domain.Extension, files []domain.ExtensionFile) error {
	if extension == nil || extension.PackageID == nil || *extension.PackageID == "" {
		return fmt.Errorf("%w: package_id is required", domain.ErrInvalidExtensionManifest)
	}
	state := extension.State
	if state == "" {
		state = domain.ExtensionStateInstalled
	}
	installedAt := extension.InstalledAt
	if installedAt.IsZero() {
		installedAt = extension.UpdatedAt
	}
	return repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`INSERT INTO rigs (
			id, package_id, name, version, author, description,
			manifest_json, index_json, hooks_lua, routes_lua,
			enabled, state, installed_at, update_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (package_id) WHERE state = 'installed' DO NOTHING`,
			extension.ID, *extension.PackageID, extension.Name, extension.Version,
			extension.Author, extension.Description,
			stringPtrNull(extension.ManifestJSON), stringPtrNull(extension.IndexJSON),
			stringPtrNull(extension.HooksLua), stringPtrNull(extension.RoutesLua),
			extension.Enabled, string(state), installedAt.UTC(), extension.UpdatedAt.UTC(),
		)
		if err != nil {
			return fmt.Errorf("inserting package extension %s: %w", *extension.PackageID, err)
		}
		if err := changedRow(result, domain.ErrExtensionPackageInstalled); err != nil {
			return fmt.Errorf("inserting package extension %s: %w", *extension.PackageID, err)
		}
		return insertExtensionFilesTx(tx, extension.ID, files)
	})
}

// ReplacePackageExtension implements domain.ExtensionRepository, atomically
// updating a packaged extension's snapshot columns and replacing its
// extension_files while preserving id, logs, and owned documents.
func (repo *Repository) ReplacePackageExtension(extension *domain.Extension, files []domain.ExtensionFile) error {
	if extension == nil || extension.PackageID == nil || *extension.PackageID == "" {
		return fmt.Errorf("%w: package_id is required", domain.ErrInvalidExtensionManifest)
	}
	return repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`UPDATE rigs SET
			package_id = ?,
			name = ?,
			version = ?,
			author = ?,
			description = ?,
			manifest_json = ?,
			index_json = ?,
			hooks_lua = ?,
			routes_lua = ?,
			update_at = ?
		WHERE id = ? AND state = 'installed'`,
			*extension.PackageID, extension.Name, extension.Version,
			extension.Author, extension.Description,
			stringPtrNull(extension.ManifestJSON), stringPtrNull(extension.IndexJSON),
			stringPtrNull(extension.HooksLua), stringPtrNull(extension.RoutesLua),
			extension.UpdatedAt.UTC(), extension.ID,
		)
		if err != nil {
			if isSQLiteConstraintError(err) {
				return fmt.Errorf("replacing package extension %s: %w", extension.ID, domain.ErrExtensionPackageInstalled)
			}
			return fmt.Errorf("replacing package extension %s: %w", extension.ID, err)
		}
		if err := changedRow(result, sql.ErrNoRows); err != nil {
			return fmt.Errorf("replacing package extension %s: %w", extension.ID, err)
		}
		if _, err := tx.Exec(`DELETE FROM rig_files WHERE rig_id = ?`, extension.ID); err != nil {
			return fmt.Errorf("clearing rig files for %s: %w", extension.ID, err)
		}
		return insertExtensionFilesTx(tx, extension.ID, files)
	})
}

// ReattachPackageExtension implements domain.ExtensionRepository, atomically
// reattaching a package snapshot onto a dormant (state = 'removed') installation
// UUID while preserving id, installed_at, logs, and owned Documents.
func (repo *Repository) ReattachPackageExtension(extension *domain.Extension, files []domain.ExtensionFile) (*domain.Extension, error) {
	if extension == nil || extension.PackageID == nil || *extension.PackageID == "" {
		return nil, fmt.Errorf("%w: package_id is required", domain.ErrInvalidExtensionManifest)
	}
	var updated dbExtension
	err := repo.inTx(func(tx *sqlx.Tx) error {
		var existing struct {
			State     string         `db:"state"`
			PackageID sql.NullString `db:"package_id"`
		}
		if err := tx.Get(&existing, `SELECT state, package_id FROM rigs WHERE id = ?`, extension.ID); err != nil {
			return fmt.Errorf("looking up dormant rig %s: %w", extension.ID, err)
		}
		if existing.State != string(domain.ExtensionStateRemoved) {
			return fmt.Errorf("reattaching rig %s: %w", extension.ID, domain.ErrExtensionNotRemoved)
		}
		if existing.PackageID.Valid && existing.PackageID.String != "" && existing.PackageID.String != *extension.PackageID {
			return fmt.Errorf("reattaching rig %s: %w", extension.ID, domain.ErrExtensionPackageMismatch)
		}
		result, err := tx.Exec(`UPDATE rigs SET
			package_id = ?,
			name = ?,
			version = ?,
			author = ?,
			description = ?,
			manifest_json = ?,
			index_json = ?,
			hooks_lua = ?,
			routes_lua = ?,
			enabled = ?,
			state = 'installed',
			update_at = ?
		WHERE id = ? AND state = 'removed'`,
			*extension.PackageID, extension.Name, extension.Version,
			extension.Author, extension.Description,
			stringPtrNull(extension.ManifestJSON), stringPtrNull(extension.IndexJSON),
			stringPtrNull(extension.HooksLua), stringPtrNull(extension.RoutesLua),
			extension.Enabled, extension.UpdatedAt.UTC(), extension.ID,
		)
		if err != nil {
			if isSQLiteConstraintError(err) {
				return fmt.Errorf("reattaching package extension %s: %w", extension.ID, domain.ErrExtensionPackageInstalled)
			}
			return fmt.Errorf("reattaching package extension %s: %w", extension.ID, err)
		}
		if err := changedRow(result, domain.ErrExtensionNotRemoved); err != nil {
			return fmt.Errorf("reattaching package extension %s: %w", extension.ID, err)
		}
		if _, err := tx.Exec(`DELETE FROM rig_files WHERE rig_id = ?`, extension.ID); err != nil {
			return fmt.Errorf("clearing rig files for %s: %w", extension.ID, err)
		}
		if err := insertExtensionFilesTx(tx, extension.ID, files); err != nil {
			return err
		}
		return tx.Get(&updated, `SELECT `+extensionSelectColumns+` FROM rigs WHERE id = ?`, extension.ID)
	})
	if err != nil {
		return nil, err
	}
	return toDomainExtension(&updated), nil
}

func insertExtensionFilesTx(tx *sqlx.Tx, extensionID uuid.UUID, files []domain.ExtensionFile) error {
	for _, file := range files {
		if _, err := tx.Exec(`INSERT INTO rig_files (
			rig_id, path, kind, content, mime_type, size_bytes
		) VALUES (?, ?, ?, ?, ?, ?)`,
			extensionID, file.Path, string(file.Kind), file.Content, file.MimeType, file.SizeBytes,
		); err != nil {
			return fmt.Errorf("inserting rig file %q for %s: %w", file.Path, extensionID, err)
		}
	}
	return nil
}

func isSQLiteConstraintError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// GetExtensionFiles implements domain.ExtensionRepository.
func (repo *Repository) GetExtensionFiles(extensionID uuid.UUID) ([]domain.ExtensionFile, error) {
	return selectExtensionFiles(context.Background(), repo.reader, extensionID)
}

func selectExtensionFiles(ctx context.Context, reader sqlx.QueryerContext, extensionID uuid.UUID) ([]domain.ExtensionFile, error) {
	var rows []dbExtensionFile
	if err := sqlx.SelectContext(ctx, reader, &rows, `SELECT rig_id, path, kind, content, mime_type, size_bytes
		FROM rig_files WHERE rig_id = ? ORDER BY path ASC`, extensionID); err != nil {
		return nil, fmt.Errorf("fetching rig files for %s: %w", extensionID, err)
	}
	files := make([]domain.ExtensionFile, len(rows))
	for i, row := range rows {
		files[i] = toDomainExtensionFile(row)
	}
	return files, nil
}

// GetExtensionSnapshot implements domain.ExtensionRepository.
func (repo *Repository) GetExtensionSnapshot(ctx context.Context, id uuid.UUID) (*domain.Extension, []domain.ExtensionFile, error) {
	var (
		row   dbExtension
		files []domain.ExtensionFile
	)
	err := repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &row, `SELECT `+extensionSelectColumns+` FROM rigs WHERE id = ?`, id); err != nil {
			return fmt.Errorf("fetching rig %s: %w", id, err)
		}
		var err error
		files, err = selectExtensionFiles(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return toDomainExtension(&row), files, nil
}

// GetExtensionFile implements domain.ExtensionRepository.
func (repo *Repository) GetExtensionFile(extensionID uuid.UUID, path string) (*domain.ExtensionFile, error) {
	var row dbExtensionFile
	if err := repo.reader.Get(&row, `SELECT rig_id, path, kind, content, mime_type, size_bytes
		FROM rig_files WHERE rig_id = ? AND path = ?`, extensionID, path); err != nil {
		return nil, fmt.Errorf("fetching rig file %q for %s: %w", path, extensionID, err)
	}
	file := toDomainExtensionFile(row)
	return &file, nil
}

// HasExtensionFiles implements domain.ExtensionRepository.
func (repo *Repository) HasExtensionFiles(extensionID uuid.UUID) (bool, error) {
	var count int
	if err := repo.reader.Get(&count, `SELECT COUNT(*) FROM rig_files WHERE rig_id = ? LIMIT 1`, extensionID); err != nil {
		return false, fmt.Errorf("checking rig files for %s: %w", extensionID, err)
	}
	return count > 0, nil
}

// EvaluateStoredPackage implements domain.ExtensionRepository, streaming
// rig_files one row at a time ordered by path to recompute the canonical
// SHA-256 package digest without retaining asset blobs in memory.
func (repo *Repository) EvaluateStoredPackage(ctx context.Context, extension *domain.Extension) (*domain.EvaluatedExtensionPackage, error) {
	if extension == nil {
		return nil, fmt.Errorf("%w: rig is nil", domain.ErrInvalidExtensionManifest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return domain.EvaluateStoredExtensionPackage(extension, func(yield func(domain.ExtensionFile) error) error {
		rows, err := repo.reader.QueryxContext(ctx, `SELECT rig_id, path, kind, content, mime_type, size_bytes
			FROM rig_files WHERE rig_id = ? ORDER BY path ASC`, extension.ID)
		if err != nil {
			return fmt.Errorf("streaming extension files for %s: %w", extension.ID, err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var row dbExtensionFile
			if err := rows.StructScan(&row); err != nil {
				return fmt.Errorf("scanning extension file for %s: %w", extension.ID, err)
			}
			if err := yield(toDomainExtensionFile(row)); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating extension files for %s: %w", extension.ID, err)
		}
		return nil
	})
}

const (
	fingerprintDocsIndexedQuery = `
		SELECT id, kind, name, data_version, revision, body_sha256
		FROM documents
		WHERE owner_type = ? AND owner_id = ?
		ORDER BY id ASC`
	fingerprintAttsIndexedQuery = `
		SELECT a.document_id, a.id, a.filename, a.mime_type, a.size_bytes, a.data_sha256
		FROM document_attachments a
		WHERE a.document_id IN (
			SELECT id FROM documents WHERE owner_type = ? AND owner_id = ?
		)
		ORDER BY a.document_id ASC, a.id ASC`
)

// ComputeExtensionDataFingerprint implements domain.ExtensionRepository.
// It streams covering-index metadata and persisted SHA-256 content hashes for
// all project documents and attachments owned by ('rig', id) in a single
// read-only snapshot transaction without reading document bodies or attachment
// BLOBs. When an installation owns no documents, the returned digest equals
// domain.EmptyExtensionDataFingerprint(). If any row is missing a cached
// SHA-256 (for example after an out-of-band SQL insert), it falls back within
// the same snapshot transaction to hashing the raw bytes directly.
func (repo *Repository) ComputeExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error) {
	ownerID := id.String()
	var result string

	err := repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		h := sha256.New()
		_, _ = h.Write([]byte(domain.ExtensionDataFingerprintV2Domain))
		var (
			docCount    int
			missingHash bool
		)

		// 1. Documents ordered deterministically by id ASC via covering index.
		docRows, err := tx.QueryContext(ctx, fingerprintDocsIndexedQuery,
			domain.DocumentOwnerExtension, ownerID,
		)
		if err != nil {
			return fmt.Errorf("streaming extension documents for fingerprint %s: %w", ownerID, err)
		}
		var (
			docID       string
			kind        string
			name        string
			dataVersion int64
			revision    int64
			bodySHA256  []byte
		)
		for docRows.Next() {
			if err := docRows.Scan(&docID, &kind, &name, &dataVersion, &revision, &bodySHA256); err != nil {
				_ = docRows.Close()
				return fmt.Errorf("scanning extension document for fingerprint %s: %w", ownerID, err)
			}
			if len(bodySHA256) != sha256.Size {
				missingHash = true
				break
			}
			docCount++
			writeFingerprintDocV2(h, docID, kind, name, dataVersion, revision, bodySHA256)
		}
		if !missingHash {
			if err := docRows.Err(); err != nil {
				_ = docRows.Close()
				return fmt.Errorf("iterating extension documents for fingerprint %s: %w", ownerID, err)
			}
		}
		if err := docRows.Close(); err != nil {
			return fmt.Errorf("closing extension documents cursor for fingerprint %s: %w", ownerID, err)
		}
		if missingHash {
			v2, _, _, err := computeVerifiedExtensionDataFingerprintTx(ctx, tx, ownerID, false)
			if err != nil {
				return err
			}
			result = v2
			return nil
		}
		if docCount == 0 {
			result = domain.EmptyExtensionDataFingerprint()
			return nil
		}

		// 2. Document attachments ordered deterministically by document_id ASC, id ASC via covering indexes.
		attRows, err := tx.QueryContext(ctx, fingerprintAttsIndexedQuery,
			domain.DocumentOwnerExtension, ownerID,
		)
		if err != nil {
			return fmt.Errorf("streaming extension document attachments for fingerprint %s: %w", ownerID, err)
		}
		var (
			attDocID   string
			attID      string
			filename   string
			mimeType   string
			sizeBytes  int64
			dataSHA256 []byte
		)
		for attRows.Next() {
			if err := attRows.Scan(&attDocID, &attID, &filename, &mimeType, &sizeBytes, &dataSHA256); err != nil {
				_ = attRows.Close()
				return fmt.Errorf("scanning extension attachment for fingerprint %s: %w", ownerID, err)
			}
			if len(dataSHA256) != sha256.Size {
				missingHash = true
				break
			}
			writeFingerprintAttachment(h, attDocID, attID, filename, mimeType, sizeBytes, dataSHA256)
		}
		if !missingHash {
			if err := attRows.Err(); err != nil {
				_ = attRows.Close()
				return fmt.Errorf("iterating extension attachments for fingerprint %s: %w", ownerID, err)
			}
		}
		if err := attRows.Close(); err != nil {
			return fmt.Errorf("closing extension attachments cursor for fingerprint %s: %w", ownerID, err)
		}
		if missingHash {
			v2, _, _, err := computeVerifiedExtensionDataFingerprintTx(ctx, tx, ownerID, false)
			if err != nil {
				return err
			}
			result = v2
			return nil
		}

		result = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	if err != nil {
		return "", err
	}
	return result, nil
}

// VerifyExtensionDataFingerprint hashes the actual document bodies and
// attachment BLOBs owned by ('rig', id) in a single read-only snapshot
// transaction, ignoring stored hash columns for digest computation so
// out-of-band SQLite tampering is always detected. It returns both the current
// v2 fingerprint and the legacy v1 fingerprint (so existing marasi.db trust
// records upgrade seamlessly without false imported_data_changed), plus
// hashesStale when any stored body_sha256 or data_sha256 disagrees with the
// live bytes.
func (repo *Repository) VerifyExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (v2 string, v1 string, hashesStale bool, err error) {
	ownerID := id.String()
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		var calcErr error
		v2, v1, hashesStale, calcErr = computeVerifiedExtensionDataFingerprintTx(ctx, tx, ownerID, true)
		return calcErr
	})
	return v2, v1, hashesStale, err
}

// SyncExtensionDataFingerprint hashes the actual document bodies and attachment
// BLOBs owned by ('rig', id), repairs any stale or NULL body_sha256 /
// data_sha256 values in the same transaction, and returns the verified v2
// fingerprint.
func (repo *Repository) SyncExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error) {
	ownerID := id.String()
	var v2 string
	err := repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		type hashRepair struct {
			id     string
			digest [sha256.Size]byte
		}
		hV2 := sha256.New()
		_, _ = hV2.Write([]byte(domain.ExtensionDataFingerprintV2Domain))
		var (
			docCount   int
			docRepairs []hashRepair
			attRepairs []hashRepair
		)

		docRows, err := tx.QueryContext(ctx, `
			SELECT id, kind, name, data_version, revision, body, body_sha256
			FROM documents
			WHERE owner_type = ? AND owner_id = ?
			ORDER BY id ASC`,
			domain.DocumentOwnerExtension, ownerID,
		)
		if err != nil {
			return fmt.Errorf("streaming extension documents for fingerprint sync %s: %w", ownerID, err)
		}
		for docRows.Next() {
			var (
				docID       string
				kind        string
				name        string
				dataVersion int64
				revision    int64
				body        []byte
				storedHash  []byte
			)
			if err := docRows.Scan(&docID, &kind, &name, &dataVersion, &revision, &body, &storedHash); err != nil {
				_ = docRows.Close()
				return fmt.Errorf("scanning extension document for fingerprint sync %s: %w", ownerID, err)
			}
			bodySum := sha256.Sum256(body)
			if !bytes.Equal(storedHash, bodySum[:]) {
				docRepairs = append(docRepairs, hashRepair{id: docID, digest: bodySum})
			}
			docCount++
			writeFingerprintDocV2(hV2, docID, kind, name, dataVersion, revision, bodySum[:])
		}
		if err := docRows.Err(); err != nil {
			_ = docRows.Close()
			return fmt.Errorf("iterating extension documents for fingerprint sync %s: %w", ownerID, err)
		}
		if err := docRows.Close(); err != nil {
			return fmt.Errorf("closing extension documents cursor for fingerprint sync %s: %w", ownerID, err)
		}
		if docCount == 0 {
			v2 = domain.EmptyExtensionDataFingerprint()
			return nil
		}

		attRows, err := tx.QueryContext(ctx, `
			SELECT a.document_id, a.id, a.filename, a.mime_type, a.size_bytes, a.data, a.data_sha256
			FROM document_attachments a
			WHERE a.document_id IN (
				SELECT id FROM documents WHERE owner_type = ? AND owner_id = ?
			)
			ORDER BY a.document_id ASC, a.id ASC`,
			domain.DocumentOwnerExtension, ownerID,
		)
		if err != nil {
			return fmt.Errorf("streaming extension attachments for fingerprint sync %s: %w", ownerID, err)
		}
		for attRows.Next() {
			var (
				attDocID   string
				attID      string
				filename   string
				mimeType   string
				sizeBytes  int64
				data       []byte
				storedHash []byte
			)
			if err := attRows.Scan(&attDocID, &attID, &filename, &mimeType, &sizeBytes, &data, &storedHash); err != nil {
				_ = attRows.Close()
				return fmt.Errorf("scanning extension attachment for fingerprint sync %s: %w", ownerID, err)
			}
			dataSum := sha256.Sum256(data)
			if !bytes.Equal(storedHash, dataSum[:]) {
				attRepairs = append(attRepairs, hashRepair{id: attID, digest: dataSum})
			}
			writeFingerprintAttachment(hV2, attDocID, attID, filename, mimeType, sizeBytes, dataSum[:])
		}
		if err := attRows.Err(); err != nil {
			_ = attRows.Close()
			return fmt.Errorf("iterating extension attachments for fingerprint sync %s: %w", ownerID, err)
		}
		if err := attRows.Close(); err != nil {
			return fmt.Errorf("closing extension attachments cursor for fingerprint sync %s: %w", ownerID, err)
		}

		for i := range docRepairs {
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET body_sha256 = ? WHERE id = ?`,
				docRepairs[i].digest[:], docRepairs[i].id); err != nil {
				return fmt.Errorf("repairing document body_sha256 %s: %w", docRepairs[i].id, err)
			}
		}
		for i := range attRepairs {
			if _, err := tx.ExecContext(ctx, `UPDATE document_attachments SET data_sha256 = ? WHERE id = ?`,
				attRepairs[i].digest[:], attRepairs[i].id); err != nil {
				return fmt.Errorf("repairing attachment data_sha256 %s: %w", attRepairs[i].id, err)
			}
		}

		v2 = hex.EncodeToString(hV2.Sum(nil))
		return nil
	})
	if err != nil {
		return "", err
	}
	return v2, nil
}

func computeVerifiedExtensionDataFingerprintTx(ctx context.Context, tx *sqlx.Tx, ownerID string, includeV1 bool) (v2 string, v1 string, hashesStale bool, err error) {
	hV2 := sha256.New()
	_, _ = hV2.Write([]byte(domain.ExtensionDataFingerprintV2Domain))
	var hV1 hash.Hash
	if includeV1 {
		hV1 = sha256.New()
		_, _ = hV1.Write([]byte(domain.ExtensionDataFingerprintDomain))
	}
	var docCount int

	docRows, err := tx.QueryContext(ctx, `
		SELECT id, kind, name, data_version, revision, body, body_sha256
		FROM documents
		WHERE owner_type = ? AND owner_id = ?
		ORDER BY id ASC`,
		domain.DocumentOwnerExtension, ownerID,
	)
	if err != nil {
		return "", "", false, fmt.Errorf("streaming extension documents for verified fingerprint %s: %w", ownerID, err)
	}
	for docRows.Next() {
		var (
			docID       string
			kind        string
			name        string
			dataVersion int64
			revision    int64
			body        []byte
			storedHash  []byte
		)
		if err := docRows.Scan(&docID, &kind, &name, &dataVersion, &revision, &body, &storedHash); err != nil {
			_ = docRows.Close()
			return "", "", false, fmt.Errorf("scanning extension document for verified fingerprint %s: %w", ownerID, err)
		}
		bodySum := sha256.Sum256(body)
		if !bytes.Equal(storedHash, bodySum[:]) {
			hashesStale = true
		}
		docCount++
		writeFingerprintDocV2(hV2, docID, kind, name, dataVersion, revision, bodySum[:])
		if hV1 != nil {
			_, _ = hV1.Write([]byte("doc\n"))
			writeHashString(hV1, docID)
			writeHashString(hV1, kind)
			writeHashString(hV1, name)
			writeHashInt64(hV1, dataVersion)
			writeHashInt64(hV1, revision)
			writeHashBytes(hV1, body)
		}
	}
	if err := docRows.Err(); err != nil {
		_ = docRows.Close()
		return "", "", false, fmt.Errorf("iterating extension documents for verified fingerprint %s: %w", ownerID, err)
	}
	if err := docRows.Close(); err != nil {
		return "", "", false, fmt.Errorf("closing extension documents cursor for verified fingerprint %s: %w", ownerID, err)
	}
	if docCount == 0 {
		empty := domain.EmptyExtensionDataFingerprint()
		return empty, empty, false, nil
	}

	attRows, err := tx.QueryContext(ctx, `
		SELECT a.document_id, a.id, a.filename, a.mime_type, a.size_bytes, a.data, a.data_sha256
		FROM document_attachments a
		WHERE a.document_id IN (
			SELECT id FROM documents WHERE owner_type = ? AND owner_id = ?
		)
		ORDER BY a.document_id ASC, a.id ASC`,
		domain.DocumentOwnerExtension, ownerID,
	)
	if err != nil {
		return "", "", false, fmt.Errorf("streaming extension attachments for verified fingerprint %s: %w", ownerID, err)
	}
	for attRows.Next() {
		var (
			attDocID   string
			attID      string
			filename   string
			mimeType   string
			sizeBytes  int64
			data       []byte
			storedHash []byte
		)
		if err := attRows.Scan(&attDocID, &attID, &filename, &mimeType, &sizeBytes, &data, &storedHash); err != nil {
			_ = attRows.Close()
			return "", "", false, fmt.Errorf("scanning extension attachment for verified fingerprint %s: %w", ownerID, err)
		}
		dataSum := sha256.Sum256(data)
		if !bytes.Equal(storedHash, dataSum[:]) {
			hashesStale = true
		}
		writeFingerprintAttachment(hV2, attDocID, attID, filename, mimeType, sizeBytes, dataSum[:])
		if hV1 != nil {
			writeFingerprintAttachment(hV1, attDocID, attID, filename, mimeType, sizeBytes, dataSum[:])
		}
	}
	if err := attRows.Err(); err != nil {
		_ = attRows.Close()
		return "", "", false, fmt.Errorf("iterating extension attachments for verified fingerprint %s: %w", ownerID, err)
	}
	if err := attRows.Close(); err != nil {
		return "", "", false, fmt.Errorf("closing extension attachments cursor for verified fingerprint %s: %w", ownerID, err)
	}

	v2 = hex.EncodeToString(hV2.Sum(nil))
	if hV1 != nil {
		v1 = hex.EncodeToString(hV1.Sum(nil))
	}
	return v2, v1, hashesStale, nil
}

func writeFingerprintDocV2(h hash.Hash, docID, kind, name string, dataVersion, revision int64, bodySHA256 []byte) {
	_, _ = h.Write([]byte("doc\n"))
	writeHashString(h, docID)
	writeHashString(h, kind)
	writeHashString(h, name)
	writeHashInt64(h, dataVersion)
	writeHashInt64(h, revision)
	_, _ = h.Write(bodySHA256)
}

func writeFingerprintAttachment(h hash.Hash, docID, attID, filename, mimeType string, sizeBytes int64, dataSHA256 []byte) {
	_, _ = h.Write([]byte("att\n"))
	writeHashString(h, docID)
	writeHashString(h, attID)
	writeHashString(h, filename)
	writeHashString(h, mimeType)
	writeHashInt64(h, sizeBytes)
	_, _ = h.Write(dataSHA256)
}

func writeHashBytes(h hash.Hash, b []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(b)
}

func writeHashString(h hash.Hash, s string) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = io.WriteString(h, s)
}

func writeHashInt64(h hash.Hash, v int64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(v))
	_, _ = h.Write(buf[:])
}

// GetExtensionImportedDataSummary implements domain.ExtensionRepository.
func (repo *Repository) GetExtensionImportedDataSummary(ctx context.Context, id uuid.UUID) (domain.ExtensionImportedDataSummary, error) {
	summary := domain.ExtensionImportedDataSummary{
		Kinds: []string{},
	}
	ownerID := id.String()
	err := repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		var usage ownerDocumentUsage
		if err := tx.GetContext(ctx, &usage, `
			SELECT
				(SELECT COUNT(*) FROM documents WHERE owner_type = ? AND owner_id = ?) AS document_count,
				(SELECT COALESCE(SUM(body_size), 0) FROM documents WHERE owner_type = ? AND owner_id = ?) +
				(SELECT COALESCE(SUM(a.size_bytes), 0)
				 FROM document_attachments a
				 JOIN documents d ON d.id = a.document_id
				 WHERE d.owner_type = ? AND d.owner_id = ?) AS total_bytes`,
			domain.DocumentOwnerExtension, ownerID,
			domain.DocumentOwnerExtension, ownerID,
			domain.DocumentOwnerExtension, ownerID,
		); err != nil {
			return fmt.Errorf("counting extension documents for %s: %w", ownerID, err)
		}
		summary.DocumentCount = usage.DocumentCount
		summary.TotalBytes = usage.TotalBytes

		var kinds []string
		if err := tx.SelectContext(ctx, &kinds, `
			SELECT DISTINCT kind
			FROM documents
			WHERE owner_type = ? AND owner_id = ?
			ORDER BY kind ASC`,
			domain.DocumentOwnerExtension, ownerID,
		); err != nil {
			return fmt.Errorf("listing extension document kinds for %s: %w", ownerID, err)
		}
		if len(kinds) > 0 {
			summary.Kinds = kinds
		}
		return nil
	})
	if err != nil {
		return domain.ExtensionImportedDataSummary{}, err
	}
	return summary, nil
}

// MarkExtensionRemoved implements domain.ExtensionRepository, atomically
// deleting extension_files, clearing package code/manifest/index, disabling the
// row, and transitioning state to 'removed' while keeping id, package_id, name,
// and owned Documents intact.
func (repo *Repository) MarkExtensionRemoved(id uuid.UUID, removedAt time.Time) (*domain.Extension, error) {
	var updated dbExtension
	err := repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`UPDATE rigs SET
			enabled = 0,
			manifest_json = NULL,
			index_json = NULL,
			hooks_lua = NULL,
			routes_lua = NULL,
			state = 'removed',
			update_at = ?
		WHERE id = ? AND state = 'installed'`, removedAt.UTC(), id)
		if err != nil {
			return fmt.Errorf("marking rig %s removed: %w", id, err)
		}
		if err := changedRow(result, sql.ErrNoRows); err != nil {
			return fmt.Errorf("marking rig %s removed: %w", id, err)
		}
		if _, err := tx.Exec(`DELETE FROM rig_files WHERE rig_id = ?`, id); err != nil {
			return fmt.Errorf("deleting rig files for %s: %w", id, err)
		}
		return tx.Get(&updated, `SELECT `+extensionSelectColumns+` FROM rigs WHERE id = ?`, id)
	})
	if err != nil {
		return nil, err
	}
	return toDomainExtension(&updated), nil
}

// PurgeExtensionByUUID implements domain.ExtensionRepository, atomically
// deleting all Documents (cascading document_attachments) owned by
// ('rig', id) and deleting the rig row itself (cascading rig_files and proxy
// logs) for either active or dormant rows.
func (repo *Repository) PurgeExtensionByUUID(id uuid.UUID) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`DELETE FROM rigs WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("purging rig %s: %w", id, err)
		}
		if err := changedRow(result, sql.ErrNoRows); err != nil {
			return fmt.Errorf("purging rig %s: %w", id, err)
		}
		if _, err := tx.Exec(`DELETE FROM documents WHERE owner_type = ? AND owner_id = ?`,
			domain.DocumentOwnerExtension, id.String()); err != nil {
			return fmt.Errorf("purging documents for rig %s: %w", id, err)
		}
		return nil
	})
}

// DeleteExtensionByUUID implements the domain.ExtensionRepository interface.
// The rig's logs and rig_files go with it (ON DELETE CASCADE).
func (repo *Repository) DeleteExtensionByUUID(id uuid.UUID) error {
	result, err := repo.writer.Exec(`DELETE FROM rigs WHERE id = ?`, id)
	if err == nil {
		err = changedRow(result, sql.ErrNoRows)
	}
	if err != nil {
		return fmt.Errorf("deleting rig %s: %w", id, err)
	}
	return nil
}
