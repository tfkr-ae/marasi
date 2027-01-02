package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
)

// upDocumentFingerprintHashes persists per-row SHA-256 digests for document
// bodies and immutable attachment BLOBs, backfills existing rows by streaming
// one row at a time, and creates covering indexes ordered by (owner_type,
// owner_id, id) and (document_id, id) so rig data-fingerprint refreshes avoid
// reading bodies/BLOBs and avoid temp B-tree sorts.
func upDocumentFingerprintHashes(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `ALTER TABLE documents ADD COLUMN body_sha256 BLOB`); err != nil {
		return fmt.Errorf("adding documents.body_sha256: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE document_attachments ADD COLUMN data_sha256 BLOB`); err != nil {
		return fmt.Errorf("adding document_attachments.data_sha256: %w", err)
	}

	if err := backfillRowSHA256(ctx, tx,
		`SELECT id, body FROM documents WHERE body_sha256 IS NULL`,
		`UPDATE documents SET body_sha256 = ? WHERE id = ?`,
		"documents.body_sha256",
	); err != nil {
		return err
	}
	if err := backfillRowSHA256(ctx, tx,
		`SELECT id, data FROM document_attachments WHERE data_sha256 IS NULL`,
		`UPDATE document_attachments SET data_sha256 = ? WHERE id = ?`,
		"document_attachments.data_sha256",
	); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_documents_owner_id
			ON documents (owner_type, owner_id, id, kind, name, data_version, revision, body_sha256)
	`); err != nil {
		return fmt.Errorf("creating idx_documents_owner_id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_document_attachments_fingerprint
			ON document_attachments (document_id, id, filename, mime_type, size_bytes, data_sha256)
	`); err != nil {
		return fmt.Errorf("creating idx_document_attachments_fingerprint: %w", err)
	}
	return nil
}

// downDocumentFingerprintHashes drops the covering fingerprint indexes and
// hash columns added by upDocumentFingerprintHashes.
func downDocumentFingerprintHashes(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_document_attachments_fingerprint`); err != nil {
		return fmt.Errorf("dropping idx_document_attachments_fingerprint: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_documents_owner_id`); err != nil {
		return fmt.Errorf("dropping idx_documents_owner_id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE document_attachments DROP COLUMN data_sha256`); err != nil {
		return fmt.Errorf("dropping document_attachments.data_sha256: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE documents DROP COLUMN body_sha256`); err != nil {
		return fmt.Errorf("dropping documents.body_sha256: %w", err)
	}
	return nil
}

func backfillRowSHA256(ctx context.Context, tx *sql.Tx, selectQuery, updateQuery, label string) error {
	type idDigest struct {
		id     string
		digest [sha256.Size]byte
	}
	rows, err := tx.QueryContext(ctx, selectQuery)
	if err != nil {
		return fmt.Errorf("reading %s for backfill: %w", label, err)
	}
	var pending []idDigest
	for rows.Next() {
		var (
			id   string
			data []byte
		)
		if err := rows.Scan(&id, &data); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning %s for backfill: %w", label, err)
		}
		pending = append(pending, idDigest{
			id:     id,
			digest: sha256.Sum256(data),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating %s for backfill: %w", label, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing %s backfill cursor: %w", label, err)
	}
	if len(pending) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, updateQuery)
	if err != nil {
		return fmt.Errorf("preparing %s backfill update: %w", label, err)
	}
	defer stmt.Close()
	for i := range pending {
		if _, err := stmt.ExecContext(ctx, pending[i].digest[:], pending[i].id); err != nil {
			return fmt.Errorf("updating %s for %s: %w", label, pending[i].id, err)
		}
	}
	return nil
}
