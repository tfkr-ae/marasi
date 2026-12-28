package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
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
	ExtensionID uuid.UUID `db:"extension_id"`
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
	query := `SELECT ` + extensionSelectColumns + ` FROM extensions ORDER BY id ASC`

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
	query := `SELECT ` + extensionSelectColumns + ` FROM extensions WHERE id = ?`

	err := repo.reader.Get(&dbExt, query, id)
	if err != nil {
		return nil, fmt.Errorf("fetching extension %s: %w", id, err)
	}

	return toDomainExtension(&dbExt), nil
}

// SetExtensionEnabledByUUID implements the domain.ExtensionRepository interface.
func (repo *Repository) SetExtensionEnabledByUUID(id uuid.UUID, enabled bool) error {
	query := `UPDATE extensions SET enabled = ? WHERE id = ?`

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
		result, err := tx.Exec(`INSERT INTO extensions (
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
		result, err := tx.Exec(`UPDATE extensions SET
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
		if _, err := tx.Exec(`DELETE FROM extension_files WHERE extension_id = ?`, extension.ID); err != nil {
			return fmt.Errorf("clearing extension files for %s: %w", extension.ID, err)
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
		if err := tx.Get(&existing, `SELECT state, package_id FROM extensions WHERE id = ?`, extension.ID); err != nil {
			return fmt.Errorf("looking up dormant extension %s: %w", extension.ID, err)
		}
		if existing.State != string(domain.ExtensionStateRemoved) {
			return fmt.Errorf("reattaching extension %s: %w", extension.ID, domain.ErrExtensionNotRemoved)
		}
		if existing.PackageID.Valid && existing.PackageID.String != "" && existing.PackageID.String != *extension.PackageID {
			return fmt.Errorf("reattaching extension %s: %w", extension.ID, domain.ErrExtensionPackageMismatch)
		}
		result, err := tx.Exec(`UPDATE extensions SET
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
		if _, err := tx.Exec(`DELETE FROM extension_files WHERE extension_id = ?`, extension.ID); err != nil {
			return fmt.Errorf("clearing extension files for %s: %w", extension.ID, err)
		}
		if err := insertExtensionFilesTx(tx, extension.ID, files); err != nil {
			return err
		}
		return tx.Get(&updated, `SELECT `+extensionSelectColumns+` FROM extensions WHERE id = ?`, extension.ID)
	})
	if err != nil {
		return nil, err
	}
	return toDomainExtension(&updated), nil
}

func insertExtensionFilesTx(tx *sqlx.Tx, extensionID uuid.UUID, files []domain.ExtensionFile) error {
	for _, file := range files {
		if _, err := tx.Exec(`INSERT INTO extension_files (
			extension_id, path, kind, content, mime_type, size_bytes
		) VALUES (?, ?, ?, ?, ?, ?)`,
			extensionID, file.Path, string(file.Kind), file.Content, file.MimeType, file.SizeBytes,
		); err != nil {
			return fmt.Errorf("inserting extension file %q for %s: %w", file.Path, extensionID, err)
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
	if err := sqlx.SelectContext(ctx, reader, &rows, `SELECT extension_id, path, kind, content, mime_type, size_bytes
		FROM extension_files WHERE extension_id = ? ORDER BY path ASC`, extensionID); err != nil {
		return nil, fmt.Errorf("fetching extension files for %s: %w", extensionID, err)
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
		if err := tx.GetContext(ctx, &row, `SELECT `+extensionSelectColumns+` FROM extensions WHERE id = ?`, id); err != nil {
			return fmt.Errorf("fetching extension %s: %w", id, err)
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
	if err := repo.reader.Get(&row, `SELECT extension_id, path, kind, content, mime_type, size_bytes
		FROM extension_files WHERE extension_id = ? AND path = ?`, extensionID, path); err != nil {
		return nil, fmt.Errorf("fetching extension file %q for %s: %w", path, extensionID, err)
	}
	file := toDomainExtensionFile(row)
	return &file, nil
}

// HasExtensionFiles implements domain.ExtensionRepository.
func (repo *Repository) HasExtensionFiles(extensionID uuid.UUID) (bool, error) {
	var count int
	if err := repo.reader.Get(&count, `SELECT COUNT(*) FROM extension_files WHERE extension_id = ? LIMIT 1`, extensionID); err != nil {
		return false, fmt.Errorf("checking extension files for %s: %w", extensionID, err)
	}
	return count > 0, nil
}

// EvaluateStoredPackage implements domain.ExtensionRepository, streaming
// extension_files one row at a time ordered by path to recompute the canonical
// SHA-256 package digest without retaining asset blobs in memory.
func (repo *Repository) EvaluateStoredPackage(ctx context.Context, extension *domain.Extension) (*domain.EvaluatedExtensionPackage, error) {
	if extension == nil {
		return nil, fmt.Errorf("%w: extension is nil", domain.ErrInvalidExtensionManifest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return domain.EvaluateStoredExtensionPackage(extension, func(yield func(domain.ExtensionFile) error) error {
		rows, err := repo.reader.QueryxContext(ctx, `SELECT extension_id, path, kind, content, mime_type, size_bytes
			FROM extension_files WHERE extension_id = ? ORDER BY path ASC`, extension.ID)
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

// ComputeExtensionDataFingerprint implements domain.ExtensionRepository.
// It streams all project documents and attachments owned by ('extension', id)
// in a single read-only snapshot transaction to compute a deterministic
// domain-separated SHA-256. When an installation owns no documents, the
// returned digest equals domain.EmptyExtensionDataFingerprint().
func (repo *Repository) ComputeExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error) {
	h := sha256.New()
	_, _ = h.Write([]byte(domain.ExtensionDataFingerprintDomain))
	ownerID := id.String()

	err := repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		// 1. Documents ordered deterministically by id ASC.
		docRows, err := tx.QueryxContext(ctx, `
			SELECT id, kind, name, data_version, revision, body
			FROM documents
			WHERE owner_type = ? AND owner_id = ?
			ORDER BY id ASC`,
			domain.DocumentOwnerExtension, ownerID,
		)
		if err != nil {
			return fmt.Errorf("streaming extension documents for fingerprint %s: %w", ownerID, err)
		}
		for docRows.Next() {
			var doc struct {
				ID          string `db:"id"`
				Kind        string `db:"kind"`
				Name        string `db:"name"`
				DataVersion int64  `db:"data_version"`
				Revision    int64  `db:"revision"`
				Body        []byte `db:"body"`
			}
			if err := docRows.StructScan(&doc); err != nil {
				_ = docRows.Close()
				return fmt.Errorf("scanning extension document for fingerprint %s: %w", ownerID, err)
			}
			_, _ = h.Write([]byte("doc\n"))
			writeHashString(h, doc.ID)
			writeHashString(h, doc.Kind)
			writeHashString(h, doc.Name)
			writeHashInt64(h, doc.DataVersion)
			writeHashInt64(h, doc.Revision)
			writeHashBytes(h, doc.Body)
		}
		if err := docRows.Err(); err != nil {
			_ = docRows.Close()
			return fmt.Errorf("iterating extension documents for fingerprint %s: %w", ownerID, err)
		}
		if err := docRows.Close(); err != nil {
			return fmt.Errorf("closing extension documents cursor for fingerprint %s: %w", ownerID, err)
		}

		// 2. Document attachments ordered deterministically by document_id ASC, id ASC.
		attRows, err := tx.QueryxContext(ctx, `
			SELECT a.document_id, a.id, a.filename, a.mime_type, a.size_bytes, a.data
			FROM document_attachments a
			JOIN documents d ON d.id = a.document_id
			WHERE d.owner_type = ? AND d.owner_id = ?
			ORDER BY a.document_id ASC, a.id ASC`,
			domain.DocumentOwnerExtension, ownerID,
		)
		if err != nil {
			return fmt.Errorf("streaming extension document attachments for fingerprint %s: %w", ownerID, err)
		}
		for attRows.Next() {
			var att struct {
				DocumentID string `db:"document_id"`
				ID         string `db:"id"`
				Filename   string `db:"filename"`
				MimeType   string `db:"mime_type"`
				SizeBytes  int64  `db:"size_bytes"`
				Data       []byte `db:"data"`
			}
			if err := attRows.StructScan(&att); err != nil {
				_ = attRows.Close()
				return fmt.Errorf("scanning extension attachment for fingerprint %s: %w", ownerID, err)
			}
			dataSum := sha256.Sum256(att.Data)
			_, _ = h.Write([]byte("att\n"))
			writeHashString(h, att.DocumentID)
			writeHashString(h, att.ID)
			writeHashString(h, att.Filename)
			writeHashString(h, att.MimeType)
			writeHashInt64(h, att.SizeBytes)
			_, _ = h.Write(dataSum[:])
		}
		if err := attRows.Err(); err != nil {
			_ = attRows.Close()
			return fmt.Errorf("iterating extension attachments for fingerprint %s: %w", ownerID, err)
		}
		if err := attRows.Close(); err != nil {
			return fmt.Errorf("closing extension attachments cursor for fingerprint %s: %w", ownerID, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeHashBytes(h hash.Hash, b []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(b)
}

func writeHashString(h hash.Hash, s string) {
	writeHashBytes(h, []byte(s))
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

// ClearExtensionData implements domain.ExtensionRepository, atomically deleting
// all project Documents (cascading document_attachments) owned by ('extension', id).
func (repo *Repository) ClearExtensionData(id uuid.UUID) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		var exists int
		if err := tx.Get(&exists, `SELECT 1 FROM extensions WHERE id = ?`, id); err != nil {
			return fmt.Errorf("clearing data for extension %s: %w", id, err)
		}
		if _, err := tx.Exec(`DELETE FROM documents WHERE owner_type = ? AND owner_id = ?`,
			domain.DocumentOwnerExtension, id.String()); err != nil {
			return fmt.Errorf("clearing documents for extension %s: %w", id, err)
		}
		return nil
	})
}

// MarkExtensionRemoved implements domain.ExtensionRepository, atomically
// deleting extension_files, clearing package code/manifest/index, disabling the
// row, and transitioning state to 'removed' while keeping id, package_id, name,
// and owned Documents intact.
func (repo *Repository) MarkExtensionRemoved(id uuid.UUID, removedAt time.Time) (*domain.Extension, error) {
	var updated dbExtension
	err := repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`UPDATE extensions SET
			enabled = 0,
			manifest_json = NULL,
			index_json = NULL,
			hooks_lua = NULL,
			routes_lua = NULL,
			state = 'removed',
			update_at = ?
		WHERE id = ? AND state = 'installed'`, removedAt.UTC(), id)
		if err != nil {
			return fmt.Errorf("marking extension %s removed: %w", id, err)
		}
		if err := changedRow(result, sql.ErrNoRows); err != nil {
			return fmt.Errorf("marking extension %s removed: %w", id, err)
		}
		if _, err := tx.Exec(`DELETE FROM extension_files WHERE extension_id = ?`, id); err != nil {
			return fmt.Errorf("deleting extension files for %s: %w", id, err)
		}
		return tx.Get(&updated, `SELECT `+extensionSelectColumns+` FROM extensions WHERE id = ?`, id)
	})
	if err != nil {
		return nil, err
	}
	return toDomainExtension(&updated), nil
}

// PurgeExtensionByUUID implements domain.ExtensionRepository, atomically
// deleting all Documents (cascading document_attachments) owned by
// ('extension', id) and deleting the extension row itself (cascading
// extension_files and proxy logs) for either active or dormant rows.
func (repo *Repository) PurgeExtensionByUUID(id uuid.UUID) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`DELETE FROM extensions WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("purging extension %s: %w", id, err)
		}
		if err := changedRow(result, sql.ErrNoRows); err != nil {
			return fmt.Errorf("purging extension %s: %w", id, err)
		}
		if _, err := tx.Exec(`DELETE FROM documents WHERE owner_type = ? AND owner_id = ?`,
			domain.DocumentOwnerExtension, id.String()); err != nil {
			return fmt.Errorf("purging documents for extension %s: %w", id, err)
		}
		return nil
	})
}

// DeleteExtensionByUUID implements the domain.ExtensionRepository interface.
// The extension's logs and extension_files go with it (ON DELETE CASCADE).
func (repo *Repository) DeleteExtensionByUUID(id uuid.UUID) error {
	result, err := repo.writer.Exec(`DELETE FROM extensions WHERE id = ?`, id)
	if err == nil {
		err = changedRow(result, sql.ErrNoRows)
	}
	if err != nil {
		return fmt.Errorf("deleting extension %s: %w", id, err)
	}
	return nil
}
