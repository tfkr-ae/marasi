package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

type documentAttachmentMetadataRow struct {
	ID         uuid.UUID         `db:"id"`
	DocumentID uuid.UUID         `db:"document_id"`
	Filename   string            `db:"filename"`
	MimeType   string            `db:"mime_type"`
	Size       int64             `db:"size_bytes"`
	CreatedAt  documentTimestamp `db:"created_at"`
}

func (r documentAttachmentMetadataRow) metadata() domain.DocumentAttachmentMetadata {
	return domain.DocumentAttachmentMetadata{
		ID:         r.ID,
		DocumentID: r.DocumentID,
		Filename:   r.Filename,
		MimeType:   r.MimeType,
		Size:       r.Size,
		CreatedAt:  r.CreatedAt.Time,
	}
}

type documentAttachmentRow struct {
	documentAttachmentMetadataRow
	Data []byte `db:"data"`
}

func (r documentAttachmentRow) attachment() domain.DocumentAttachment {
	data := r.Data
	if data == nil {
		data = []byte{}
	}
	return domain.DocumentAttachment{
		DocumentAttachmentMetadata: r.documentAttachmentMetadataRow.metadata(),
		Data:                       data,
	}
}

// ListDocumentAttachments returns metadata for every attachment belonging to
// documentID under owner, ordered by creation time ascending then ID ascending.
func (repo *Repository) ListDocumentAttachments(owner domain.DocumentOwner, documentID uuid.UUID) ([]domain.DocumentAttachmentMetadata, error) {
	return repo.ListDocumentAttachmentsContext(context.Background(), owner, documentID)
}

// ListDocumentAttachmentsContext returns metadata for every attachment belonging
// to documentID under owner, ordered by creation time ascending then ID ascending.
func (repo *Repository) ListDocumentAttachmentsContext(ctx context.Context, owner domain.DocumentOwner, documentID uuid.UUID) ([]domain.DocumentAttachmentMetadata, error) {
	canonicalOwner, err := domain.ValidateDocumentOwner(owner)
	if err != nil {
		return nil, err
	}
	var rows []documentAttachmentMetadataRow
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		var exists int
		err := tx.GetContext(ctx, &exists, `
			SELECT 1 FROM documents
			WHERE id = ? AND owner_type = ? AND owner_id = ?`,
			documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrDocumentNotFound
		}
		if err != nil {
			return err
		}
		return tx.SelectContext(ctx, &rows, `
			SELECT a.id, a.document_id, a.filename, a.mime_type, a.size_bytes, a.created_at
			FROM document_attachments a
			JOIN documents d ON d.id = a.document_id
			WHERE a.document_id = ? AND d.owner_type = ? AND d.owner_id = ?
			ORDER BY a.created_at ASC, a.id ASC`,
			documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
	})
	if err != nil {
		if isDomainDocumentAttachmentError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("listing attachments for document %s: %w", documentID, err)
	}
	items := make([]domain.DocumentAttachmentMetadata, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.metadata())
	}
	return items, nil
}

// CreateDocumentAttachment stores an immutable binary attachment on documentID
// owned by owner without modifying the parent document's revision.
func (repo *Repository) CreateDocumentAttachment(owner domain.DocumentOwner, documentID uuid.UUID, input domain.DocumentAttachmentCreate) (domain.DocumentAttachmentChange, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return domain.DocumentAttachmentChange{}, err
	}
	filename, err := domain.ValidateDocumentAttachmentFilename(input.Filename)
	if err != nil {
		return domain.DocumentAttachmentChange{}, err
	}
	mimeType, err := domain.ValidateDocumentAttachmentMimeType(input.MimeType)
	if err != nil {
		return domain.DocumentAttachmentChange{}, err
	}
	data := input.Data
	if data == nil {
		data = []byte{}
	}
	limits := input.Limits.Effective()
	if int64(len(data)) > limits.MaxAttachmentBytes {
		return domain.DocumentAttachmentChange{}, fmt.Errorf(
			"%w: attachment is %d bytes, limit is %d bytes",
			domain.ErrDocumentAttachmentTooLarge, len(data), limits.MaxAttachmentBytes,
		)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return domain.DocumentAttachmentChange{}, fmt.Errorf("generating document attachment id: %w", err)
	}
	now := time.Now().UTC()
	nowStr := formatDocumentTime(now)
	sizeBytes := int64(len(data))
	dataHash := sha256.Sum256(data)

	var kind string
	err = repo.inTx(func(tx *sqlx.Tx) error {
		err := tx.Get(&kind, `
			SELECT kind FROM documents
			WHERE id = ? AND owner_type = ? AND owner_id = ?`,
			documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrDocumentNotFound
		}
		if err != nil {
			return err
		}
		if err := checkOwnerDocumentQuota(tx, canonicalOwner, limits, 0, sizeBytes); err != nil {
			return err
		}
		_, err = tx.Exec(`
			INSERT INTO document_attachments (
				id, document_id, filename, mime_type, data, size_bytes, data_sha256, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id.String(), documentID.String(), filename, mimeType, data, sizeBytes, dataHash[:], nowStr,
		)
		return err
	})
	if err != nil {
		if isDomainDocumentAttachmentError(err) {
			return domain.DocumentAttachmentChange{}, err
		}
		return domain.DocumentAttachmentChange{}, fmt.Errorf("creating attachment for document %s: %w", documentID, err)
	}

	return domain.DocumentAttachmentChange{
		DocumentAttachmentMetadata: domain.DocumentAttachmentMetadata{
			ID:         id,
			DocumentID: documentID,
			Filename:   filename,
			MimeType:   mimeType,
			Size:       sizeBytes,
			CreatedAt:  now,
		},
		OwnerType: canonicalOwner.Type,
		OwnerID:   canonicalOwner.ID,
		Kind:      kind,
	}, nil
}

// GetDocumentAttachmentMetadata fetches one attachment's metadata without
// loading its binary payload, enforcing both document_id and owner in SQL.
func (repo *Repository) GetDocumentAttachmentMetadata(owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (domain.DocumentAttachmentMetadata, error) {
	return repo.GetDocumentAttachmentMetadataContext(context.Background(), owner, documentID, attachmentID)
}

// GetDocumentAttachmentMetadataContext fetches one attachment's metadata without
// loading its binary payload, enforcing both document_id and owner in SQL.
func (repo *Repository) GetDocumentAttachmentMetadataContext(ctx context.Context, owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (domain.DocumentAttachmentMetadata, error) {
	canonicalOwner, err := domain.ValidateDocumentOwner(owner)
	if err != nil {
		return domain.DocumentAttachmentMetadata{}, err
	}
	var row documentAttachmentMetadataRow
	err = repo.reader.GetContext(ctx, &row, `
		SELECT a.id, a.document_id, a.filename, a.mime_type, a.size_bytes, a.created_at
		FROM document_attachments a
		JOIN documents d ON d.id = a.document_id
		WHERE a.id = ? AND a.document_id = ? AND d.owner_type = ? AND d.owner_id = ?`,
		attachmentID.String(), documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DocumentAttachmentMetadata{}, domain.ErrDocumentAttachmentNotFound
	}
	if err != nil {
		return domain.DocumentAttachmentMetadata{}, fmt.Errorf("getting document attachment metadata %s: %w", attachmentID, err)
	}
	return row.metadata(), nil
}

// GetDocumentAttachment fetches one attachment's metadata and raw bytes,
// enforcing both document_id and owner in SQL.
func (repo *Repository) GetDocumentAttachment(owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (domain.DocumentAttachment, error) {
	return repo.GetDocumentAttachmentContext(context.Background(), owner, documentID, attachmentID)
}

// GetDocumentAttachmentContext fetches one attachment's metadata and raw bytes,
// enforcing both document_id and owner in SQL.
func (repo *Repository) GetDocumentAttachmentContext(ctx context.Context, owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (domain.DocumentAttachment, error) {
	canonicalOwner, err := domain.ValidateDocumentOwner(owner)
	if err != nil {
		return domain.DocumentAttachment{}, err
	}
	var row documentAttachmentRow
	err = repo.reader.GetContext(ctx, &row, `
		SELECT a.id, a.document_id, a.filename, a.mime_type, a.size_bytes, a.created_at, a.data
		FROM document_attachments a
		JOIN documents d ON d.id = a.document_id
		WHERE a.id = ? AND a.document_id = ? AND d.owner_type = ? AND d.owner_id = ?`,
		attachmentID.String(), documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DocumentAttachment{}, domain.ErrDocumentAttachmentNotFound
	}
	if err != nil {
		return domain.DocumentAttachment{}, fmt.Errorf("getting document attachment %s: %w", attachmentID, err)
	}
	return row.attachment(), nil
}

// DeleteDocumentAttachment removes one attachment from documentID owned by
// owner without modifying the parent document's revision, returning its
// metadata and parent owner/kind for event publication.
func (repo *Repository) DeleteDocumentAttachment(owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (domain.DocumentAttachmentChange, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return domain.DocumentAttachmentChange{}, err
	}
	type deleteAttachmentRow struct {
		documentAttachmentMetadataRow
		Kind string `db:"kind"`
	}
	var row deleteAttachmentRow
	err = repo.inTx(func(tx *sqlx.Tx) error {
		err := tx.Get(&row, `
			SELECT a.id, a.document_id, a.filename, a.mime_type, a.size_bytes, a.created_at, d.kind
			FROM document_attachments a
			JOIN documents d ON d.id = a.document_id
			WHERE a.id = ? AND a.document_id = ? AND d.owner_type = ? AND d.owner_id = ?`,
			attachmentID.String(), documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrDocumentAttachmentNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			DELETE FROM document_attachments
			WHERE id = ? AND document_id = ?
			  AND EXISTS (
				SELECT 1 FROM documents
				WHERE id = ? AND owner_type = ? AND owner_id = ?
			  )`,
			attachmentID.String(), documentID.String(),
			documentID.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		return err
	})
	if err != nil {
		if isDomainDocumentAttachmentError(err) {
			return domain.DocumentAttachmentChange{}, err
		}
		return domain.DocumentAttachmentChange{}, fmt.Errorf("deleting document attachment %s: %w", attachmentID, err)
	}
	return domain.DocumentAttachmentChange{
		DocumentAttachmentMetadata: row.documentAttachmentMetadataRow.metadata(),
		OwnerType:                  canonicalOwner.Type,
		OwnerID:                    canonicalOwner.ID,
		Kind:                       row.Kind,
	}, nil
}

func isDomainDocumentAttachmentError(err error) bool {
	return isDomainDocumentError(err) ||
		errors.Is(err, domain.ErrDocumentAttachmentNotFound) ||
		errors.Is(err, domain.ErrDocumentAttachmentTooLarge)
}
