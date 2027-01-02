package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.DocumentRepository = (*Repository)(nil)

// documentTimeLayout is fixed-width UTC RFC3339Nano (30 bytes, zero-padded
// nanoseconds) so SQLite lexicographical ORDER BY updated_at DESC, id DESC and
// keyset cursor comparisons match exact chronological order.
const documentTimeLayout = "2006-01-02T15:04:05.000000000Z"

type documentTimestamp struct {
	time.Time
}

func (ts *documentTimestamp) Scan(src any) error {
	switch v := src.(type) {
	case time.Time:
		ts.Time = v.UTC()
		return nil
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return fmt.Errorf("parsing document timestamp %q: %w", v, err)
		}
		ts.Time = parsed.UTC()
		return nil
	case []byte:
		parsed, err := time.Parse(time.RFC3339Nano, string(v))
		if err != nil {
			return fmt.Errorf("parsing document timestamp %q: %w", string(v), err)
		}
		ts.Time = parsed.UTC()
		return nil
	default:
		return fmt.Errorf("unsupported document timestamp type %T", src)
	}
}

type documentMetadataRow struct {
	ID              uuid.UUID                `db:"id"`
	OwnerType       domain.DocumentOwnerType `db:"owner_type"`
	OwnerID         string                   `db:"owner_id"`
	Kind            string                   `db:"kind"`
	Name            string                   `db:"name"`
	Revision        int64                    `db:"revision"`
	DataVersion     int64                    `db:"data_version"`
	BodySize        int64                    `db:"body_size"`
	AttachmentCount int64                    `db:"attachment_count"`
	CreatedAt       documentTimestamp        `db:"created_at"`
	UpdatedAt       documentTimestamp        `db:"updated_at"`
}

func (r documentMetadataRow) metadata() domain.DocumentMetadata {
	return domain.DocumentMetadata{
		ID:              r.ID,
		OwnerType:       r.OwnerType,
		OwnerID:         r.OwnerID,
		Kind:            r.Kind,
		Name:            r.Name,
		Revision:        r.Revision,
		DataVersion:     r.DataVersion,
		BodySize:        r.BodySize,
		AttachmentCount: r.AttachmentCount,
		CreatedAt:       r.CreatedAt.Time,
		UpdatedAt:       r.UpdatedAt.Time,
	}
}

type documentRow struct {
	documentMetadataRow
	Body string `db:"body"`
}

func (r documentRow) document() domain.Document {
	return domain.Document{
		DocumentMetadata: r.documentMetadataRow.metadata(),
		Body:             json.RawMessage(r.Body),
	}
}

const selectDocumentMetadataColumns = `
	d.id, d.owner_type, d.owner_id, d.kind, d.name,
	d.revision, d.data_version, d.body_size,
	(SELECT COUNT(*) FROM document_attachments a WHERE a.document_id = d.id) AS attachment_count,
	d.created_at, d.updated_at`

const selectDocumentColumns = selectDocumentMetadataColumns + `, d.body`

func formatDocumentTime(t time.Time) string {
	return t.UTC().Format(documentTimeLayout)
}

// CreateDocument stores a new document for owner at revision 1.
func (repo *Repository) CreateDocument(owner domain.DocumentOwner, input domain.DocumentCreate) (domain.Document, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return domain.Document{}, err
	}
	if err := domain.ValidateDocumentKind(input.Kind); err != nil {
		return domain.Document{}, err
	}
	name, err := domain.ValidateDocumentName(input.Name)
	if err != nil {
		return domain.Document{}, err
	}
	limits := input.Limits.Effective()
	if err := domain.ValidateDocumentBody(input.Body, limits.MaxBodyBytes); err != nil {
		return domain.Document{}, err
	}
	dataVersion := int64(1)
	if input.DataVersion != nil {
		if err := domain.ValidateDocumentDataVersion(*input.DataVersion); err != nil {
			return domain.Document{}, err
		}
		dataVersion = *input.DataVersion
	}

	id, err := uuid.NewV7()
	if err != nil {
		return domain.Document{}, fmt.Errorf("generating document id: %w", err)
	}
	now := time.Now().UTC()
	nowStr := formatDocumentTime(now)
	bodySize := int64(len(input.Body))
	bodyHash := sha256.Sum256(input.Body)

	err = repo.inTx(func(tx *sqlx.Tx) error {
		if input.OnlyOfKind {
			var exists bool
			if err := tx.Get(&exists, `
				SELECT EXISTS (SELECT 1 FROM documents WHERE owner_type = ? AND owner_id = ? AND kind = ?)`,
				canonicalOwner.Type, canonicalOwner.ID, input.Kind,
			); err != nil {
				return err
			}
			if exists {
				return domain.ErrDocumentKindExists
			}
		}
		if err := checkOwnerDocumentQuota(tx, canonicalOwner, limits, 1, bodySize); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO documents (
				id, owner_type, owner_id, kind, name, body, body_size, body_sha256,
				revision, data_version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			id.String(), canonicalOwner.Type, canonicalOwner.ID, input.Kind, name,
			string(input.Body), bodySize, bodyHash[:], dataVersion, nowStr, nowStr,
		)
		return err
	})
	if err != nil {
		if isDomainDocumentError(err) {
			return domain.Document{}, err
		}
		return domain.Document{}, fmt.Errorf("creating document: %w", err)
	}

	return domain.Document{
		DocumentMetadata: domain.DocumentMetadata{
			ID:              id,
			OwnerType:       canonicalOwner.Type,
			OwnerID:         canonicalOwner.ID,
			Kind:            input.Kind,
			Name:            name,
			Revision:        1,
			DataVersion:     dataVersion,
			BodySize:        bodySize,
			AttachmentCount: 0,
			CreatedAt:       now,
			UpdatedAt:       now,
		},
		Body: append(json.RawMessage(nil), input.Body...),
	}, nil
}

// GetDocument fetches one document owned by owner, or ErrDocumentNotFound.
func (repo *Repository) GetDocument(owner domain.DocumentOwner, id uuid.UUID) (domain.Document, error) {
	return repo.GetDocumentContext(context.Background(), owner, id)
}

// GetDocumentContext fetches one document owned by owner, or ErrDocumentNotFound.
func (repo *Repository) GetDocumentContext(ctx context.Context, owner domain.DocumentOwner, id uuid.UUID) (domain.Document, error) {
	canonicalOwner, err := domain.ValidateDocumentOwner(owner)
	if err != nil {
		return domain.Document{}, err
	}
	var row documentRow
	err = repo.reader.GetContext(ctx, &row, `
		SELECT `+selectDocumentColumns+`
		FROM documents d
		WHERE d.id = ? AND d.owner_type = ? AND d.owner_id = ?`,
		id.String(), canonicalOwner.Type, canonicalOwner.ID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Document{}, domain.ErrDocumentNotFound
	}
	if err != nil {
		return domain.Document{}, fmt.Errorf("getting document %s: %w", id, err)
	}
	return row.document(), nil
}

// documentCursorVersion versions the opaque keyset cursor payload so tokens
// from an incompatible schema are rejected with ErrInvalidCursor.
const documentCursorVersion = 1

type documentCursor struct {
	Version   int       `json:"v"`
	UpdatedAt string    `json:"u"`
	ID        uuid.UUID `json:"id"`
}

func encodeDocumentCursor(row documentMetadataRow) string {
	raw, _ := json.Marshal(documentCursor{
		Version:   documentCursorVersion,
		UpdatedAt: formatDocumentTime(row.UpdatedAt.Time),
		ID:        row.ID,
	})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeDocumentCursor(token string) (documentCursor, error) {
	invalid := fmt.Errorf("%w: malformed cursor", domain.ErrInvalidCursor)
	if token == "" {
		return documentCursor{}, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return documentCursor{}, invalid
	}
	var cursor documentCursor
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil {
		return documentCursor{}, invalid
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return documentCursor{}, invalid
	}
	if cursor.Version != documentCursorVersion || cursor.ID == uuid.Nil {
		return documentCursor{}, invalid
	}
	if len(cursor.UpdatedAt) != len(documentTimeLayout) {
		return documentCursor{}, invalid
	}
	parsed, err := time.Parse(documentTimeLayout, cursor.UpdatedAt)
	if err != nil || parsed.UTC().Format(documentTimeLayout) != cursor.UpdatedAt {
		return documentCursor{}, invalid
	}
	return cursor, nil
}

// ListDocuments returns one page of documents owned by owner ordered by
// updated_at DESC, id DESC.
func (repo *Repository) ListDocuments(owner domain.DocumentOwner, query domain.DocumentListQuery) (domain.DocumentListPage, error) {
	return repo.ListDocumentsContext(context.Background(), owner, query)
}

// ListDocumentsContext returns one page of documents owned by owner ordered by
// updated_at DESC, id DESC.
func (repo *Repository) ListDocumentsContext(ctx context.Context, owner domain.DocumentOwner, query domain.DocumentListQuery) (domain.DocumentListPage, error) {
	canonicalOwner, err := domain.ValidateDocumentOwner(owner)
	if err != nil {
		return domain.DocumentListPage{}, err
	}
	if query.Kind != "" {
		if err := domain.ValidateDocumentKind(query.Kind); err != nil {
			return domain.DocumentListPage{}, err
		}
	}
	defaultLimit := domain.DefaultDocumentListLimit
	maxLimit := domain.MaxDocumentListLimit
	if query.IncludeBody {
		defaultLimit = domain.DefaultDocumentIncludeBodyLimit
		maxLimit = domain.MaxDocumentIncludeBodyLimit
	}
	limit := query.Limit
	if limit == 0 {
		limit = defaultLimit
	}
	if limit < 1 || limit > maxLimit {
		return domain.DocumentListPage{}, fmt.Errorf("%w: invalid limit %d", domain.ErrInvalidDocument, limit)
	}
	var cursor *documentCursor
	if query.Cursor != "" {
		decoded, err := decodeDocumentCursor(query.Cursor)
		if err != nil {
			return domain.DocumentListPage{}, err
		}
		cursor = &decoded
	}

	var b strings.Builder
	args := make([]any, 0, 7)
	b.WriteString(`SELECT `)
	b.WriteString(selectDocumentMetadataColumns)
	b.WriteString(` FROM documents d WHERE d.owner_type = ? AND d.owner_id = ?`)
	args = append(args, canonicalOwner.Type, canonicalOwner.ID)
	if query.Kind != "" {
		b.WriteString(` AND d.kind = ?`)
		args = append(args, query.Kind)
	}
	if cursor != nil {
		b.WriteString(` AND (d.updated_at < ? OR (d.updated_at = ? AND d.id < ?))`)
		args = append(args, cursor.UpdatedAt, cursor.UpdatedAt, cursor.ID.String())
	}
	b.WriteString(` ORDER BY d.updated_at DESC, d.id DESC LIMIT ?`)
	args = append(args, limit+1)
	sqlQuery := b.String()

	if !query.IncludeBody {
		var rows []documentMetadataRow
		if err := repo.reader.SelectContext(ctx, &rows, sqlQuery, args...); err != nil {
			return domain.DocumentListPage{}, fmt.Errorf("listing documents: %w", err)
		}
		hasMore := len(rows) > limit
		if hasMore {
			rows = rows[:limit]
		}
		items := make([]domain.DocumentListItem, len(rows))
		for i, row := range rows {
			items[i] = domain.DocumentListItem{DocumentMetadata: row.metadata()}
		}
		var nextCursor *string
		if hasMore {
			encoded := encodeDocumentCursor(rows[len(rows)-1])
			nextCursor = &encoded
		}
		return domain.DocumentListPage{
			Items:      items,
			NextCursor: nextCursor,
		}, nil
	}

	var page domain.DocumentListPage
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		var metaRows []documentMetadataRow
		if err := tx.SelectContext(ctx, &metaRows, sqlQuery, args...); err != nil {
			return err
		}
		var (
			selected   []documentMetadataRow
			totalBytes int64
			hasMore    bool
		)
		for i, row := range metaRows {
			if i == limit {
				hasMore = true
				break
			}
			if len(selected) > 0 && totalBytes+row.BodySize > domain.MaxDocumentResponseBodyBytes {
				hasMore = true
				break
			}
			selected = append(selected, row)
			totalBytes += row.BodySize
		}

		items := make([]domain.DocumentListItem, len(selected))
		if len(selected) > 0 {
			ids := make([]string, len(selected))
			for i, row := range selected {
				ids[i] = row.ID.String()
			}
			bodyQuery, bodyArgs, err := sqlx.In(`
				SELECT id, body
				FROM documents
				WHERE owner_type = ? AND owner_id = ? AND id IN (?)`,
				canonicalOwner.Type, canonicalOwner.ID, ids,
			)
			if err != nil {
				return err
			}
			var bodyRows []struct {
				ID   uuid.UUID `db:"id"`
				Body string    `db:"body"`
			}
			if err := tx.SelectContext(ctx, &bodyRows, tx.Rebind(bodyQuery), bodyArgs...); err != nil {
				return err
			}
			bodiesByID := make(map[uuid.UUID]json.RawMessage, len(bodyRows))
			for _, br := range bodyRows {
				bodiesByID[br.ID] = json.RawMessage(br.Body)
			}
			for i, row := range selected {
				items[i] = domain.DocumentListItem{
					DocumentMetadata: row.metadata(),
					Body:             bodiesByID[row.ID],
				}
			}
		}

		var nextCursor *string
		if hasMore {
			encoded := encodeDocumentCursor(selected[len(selected)-1])
			nextCursor = &encoded
		}
		page = domain.DocumentListPage{
			Items:      items,
			NextCursor: nextCursor,
		}
		return nil
	})
	if err != nil {
		return domain.DocumentListPage{}, fmt.Errorf("listing documents: %w", err)
	}
	return page, nil
}

// BatchGetDocuments fetches up to MaxDocumentBatchGetIDs documents owned by
// owner, deduplicating IDs while preserving request order, silently omitting
// missing or cross-owner IDs, and enforcing MaxDocumentResponseBodyBytes across
// the returned documents.
func (repo *Repository) BatchGetDocuments(owner domain.DocumentOwner, ids []uuid.UUID) ([]domain.Document, error) {
	return repo.BatchGetDocumentsContext(context.Background(), owner, ids)
}

// BatchGetDocumentsContext fetches up to MaxDocumentBatchGetIDs documents owned
// by owner, deduplicating IDs while preserving request order, silently omitting
// missing or cross-owner IDs, and enforcing MaxDocumentResponseBodyBytes across
// the returned documents.
func (repo *Repository) BatchGetDocumentsContext(ctx context.Context, owner domain.DocumentOwner, ids []uuid.UUID) ([]domain.Document, error) {
	canonicalOwner, err := domain.ValidateDocumentOwner(owner)
	if err != nil {
		return nil, err
	}
	if len(ids) > domain.MaxDocumentBatchGetIDs {
		return nil, fmt.Errorf("%w: batch-get accepts at most %d ids", domain.ErrInvalidDocument, domain.MaxDocumentBatchGetIDs)
	}
	if len(ids) == 0 {
		return []domain.Document{}, nil
	}

	uniqueIDs := make([]uuid.UUID, 0, len(ids))
	idStrings := make([]string, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
		idStrings = append(idStrings, id.String())
	}

	var result []domain.Document
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		sizeQuery, sizeArgs, err := sqlx.In(`
			SELECT COALESCE(SUM(body_size), 0)
			FROM documents
			WHERE owner_type = ? AND owner_id = ? AND id IN (?)`,
			canonicalOwner.Type, canonicalOwner.ID, idStrings,
		)
		if err != nil {
			return err
		}
		var totalBytes int64
		if err := tx.GetContext(ctx, &totalBytes, tx.Rebind(sizeQuery), sizeArgs...); err != nil {
			return err
		}
		if totalBytes > domain.MaxDocumentResponseBodyBytes {
			return fmt.Errorf("%w: aggregate body size %d bytes exceeds limit of %d bytes", domain.ErrDocumentResponseTooLarge, totalBytes, domain.MaxDocumentResponseBodyBytes)
		}

		docQuery, docArgs, err := sqlx.In(`
			SELECT `+selectDocumentColumns+`
			FROM documents d
			WHERE d.owner_type = ? AND d.owner_id = ? AND d.id IN (?)`,
			canonicalOwner.Type, canonicalOwner.ID, idStrings,
		)
		if err != nil {
			return err
		}
		var rows []documentRow
		if err := tx.SelectContext(ctx, &rows, tx.Rebind(docQuery), docArgs...); err != nil {
			return err
		}
		byID := make(map[uuid.UUID]domain.Document, len(rows))
		for _, row := range rows {
			doc := row.document()
			byID[doc.ID] = doc
		}
		result = make([]domain.Document, 0, len(rows))
		for _, id := range uniqueIDs {
			if doc, ok := byID[id]; ok {
				result = append(result, doc)
			}
		}
		return nil
	})
	if err != nil {
		if isDomainDocumentError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("batch-getting documents: %w", err)
	}
	return result, nil
}

// UpdateDocument replaces a document's body (and optionally name and
// data_version), incrementing revision atomically and honoring ExpectedRevision.
func (repo *Repository) UpdateDocument(owner domain.DocumentOwner, id uuid.UUID, input domain.DocumentUpdate) (domain.Document, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return domain.Document{}, err
	}
	limits := input.Limits.Effective()
	if err := domain.ValidateDocumentBody(input.Body, limits.MaxBodyBytes); err != nil {
		return domain.Document{}, err
	}
	var nextName sql.NullString
	if input.Name != nil {
		trimmed, err := domain.ValidateDocumentName(*input.Name)
		if err != nil {
			return domain.Document{}, err
		}
		nextName = sql.NullString{String: trimmed, Valid: true}
	}
	var nextDataVersion sql.NullInt64
	if input.DataVersion != nil {
		if err := domain.ValidateDocumentDataVersion(*input.DataVersion); err != nil {
			return domain.Document{}, err
		}
		nextDataVersion = sql.NullInt64{Int64: *input.DataVersion, Valid: true}
	}

	nowStr := formatDocumentTime(time.Now().UTC())
	bodySize := int64(len(input.Body))
	bodyHash := sha256.Sum256(input.Body)

	var row documentRow
	err = repo.inTx(func(tx *sqlx.Tx) error {
		var existing struct {
			BodySize int64 `db:"body_size"`
			Revision int64 `db:"revision"`
		}
		err := tx.Get(&existing, `
			SELECT body_size, revision FROM documents
			WHERE id = ? AND owner_type = ? AND owner_id = ?`,
			id.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrDocumentNotFound
		}
		if err != nil {
			return err
		}
		if input.ExpectedRevision != nil && existing.Revision != *input.ExpectedRevision {
			return &domain.DocumentRevisionConflictError{CurrentRevision: existing.Revision}
		}
		if err := checkOwnerDocumentQuota(tx, canonicalOwner, limits, 0, bodySize-existing.BodySize); err != nil {
			return err
		}
		var result sql.Result
		if input.ExpectedRevision != nil {
			result, err = tx.Exec(`
				UPDATE documents
				SET body = ?, body_size = ?, body_sha256 = ?,
				    name = COALESCE(?, name),
				    data_version = COALESCE(?, data_version),
				    revision = revision + 1,
				    updated_at = ?
				WHERE id = ? AND owner_type = ? AND owner_id = ? AND revision = ?`,
				string(input.Body), bodySize, bodyHash[:], nextName, nextDataVersion, nowStr,
				id.String(), canonicalOwner.Type, canonicalOwner.ID, *input.ExpectedRevision,
			)
		} else {
			result, err = tx.Exec(`
				UPDATE documents
				SET body = ?, body_size = ?, body_sha256 = ?,
				    name = COALESCE(?, name),
				    data_version = COALESCE(?, data_version),
				    revision = revision + 1,
				    updated_at = ?
				WHERE id = ? AND owner_type = ? AND owner_id = ?`,
				string(input.Body), bodySize, bodyHash[:], nextName, nextDataVersion, nowStr,
				id.String(), canonicalOwner.Type, canonicalOwner.ID,
			)
		}
		if err != nil {
			return err
		}
		if err := checkDocumentUpdateRows(tx, result, canonicalOwner, id, input.ExpectedRevision); err != nil {
			return err
		}
		return tx.Get(&row, `
			SELECT `+selectDocumentColumns+`
			FROM documents d
			WHERE d.id = ? AND d.owner_type = ? AND d.owner_id = ?`,
			id.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
	})
	if err != nil {
		if isDomainDocumentError(err) {
			return domain.Document{}, err
		}
		return domain.Document{}, fmt.Errorf("updating document %s: %w", id, err)
	}
	return row.document(), nil
}

// RenameDocument changes a document's name without touching its body,
// incrementing revision atomically and honoring ExpectedRevision.
func (repo *Repository) RenameDocument(owner domain.DocumentOwner, id uuid.UUID, input domain.DocumentRename) (domain.DocumentMetadata, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return domain.DocumentMetadata{}, err
	}
	name, err := domain.ValidateDocumentName(input.Name)
	if err != nil {
		return domain.DocumentMetadata{}, err
	}
	nowStr := formatDocumentTime(time.Now().UTC())

	var row documentMetadataRow
	err = repo.inTx(func(tx *sqlx.Tx) error {
		var (
			result sql.Result
			err    error
		)
		if input.ExpectedRevision != nil {
			result, err = tx.Exec(`
				UPDATE documents
				SET name = ?, revision = revision + 1, updated_at = ?
				WHERE id = ? AND owner_type = ? AND owner_id = ? AND revision = ?`,
				name, nowStr, id.String(), canonicalOwner.Type, canonicalOwner.ID, *input.ExpectedRevision,
			)
		} else {
			result, err = tx.Exec(`
				UPDATE documents
				SET name = ?, revision = revision + 1, updated_at = ?
				WHERE id = ? AND owner_type = ? AND owner_id = ?`,
				name, nowStr, id.String(), canonicalOwner.Type, canonicalOwner.ID,
			)
		}
		if err != nil {
			return err
		}
		if err := checkDocumentUpdateRows(tx, result, canonicalOwner, id, input.ExpectedRevision); err != nil {
			return err
		}
		return tx.Get(&row, `
			SELECT `+selectDocumentMetadataColumns+`
			FROM documents d
			WHERE d.id = ? AND d.owner_type = ? AND d.owner_id = ?`,
			id.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
	})
	if err != nil {
		if isDomainDocumentError(err) {
			return domain.DocumentMetadata{}, err
		}
		return domain.DocumentMetadata{}, fmt.Errorf("renaming document %s: %w", id, err)
	}
	return row.metadata(), nil
}

// DeleteDocument removes one document owned by owner (cascading attachments)
// and returns its metadata for event publication.
func (repo *Repository) DeleteDocument(owner domain.DocumentOwner, id uuid.UUID) (domain.DocumentMetadata, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return domain.DocumentMetadata{}, err
	}
	var row documentMetadataRow
	err = repo.inTx(func(tx *sqlx.Tx) error {
		err := tx.Get(&row, `
			SELECT `+selectDocumentMetadataColumns+`
			FROM documents d
			WHERE d.id = ? AND d.owner_type = ? AND d.owner_id = ?`,
			id.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrDocumentNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			DELETE FROM documents
			WHERE id = ? AND owner_type = ? AND owner_id = ?`,
			id.String(), canonicalOwner.Type, canonicalOwner.ID,
		)
		return err
	})
	if err != nil {
		if isDomainDocumentError(err) {
			return domain.DocumentMetadata{}, err
		}
		return domain.DocumentMetadata{}, fmt.Errorf("deleting document %s: %w", id, err)
	}
	return row.metadata(), nil
}

// KeepNewestDocument deletes every document of kind owned by owner except the
// newest, in the order of ListDocuments, and returns the deleted ones.
func (repo *Repository) KeepNewestDocument(ctx context.Context, owner domain.DocumentOwner, kind string) ([]domain.DocumentMetadata, error) {
	canonicalOwner, err := domain.ValidateWritableDocumentOwner(owner)
	if err != nil {
		return nil, err
	}
	if err := domain.ValidateDocumentKind(kind); err != nil {
		return nil, err
	}
	var rows []documentMetadataRow
	err = repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if err := tx.SelectContext(ctx, &rows, `
			SELECT `+selectDocumentMetadataColumns+`
			FROM documents d
			WHERE d.owner_type = ? AND d.owner_id = ? AND d.kind = ?
			ORDER BY d.updated_at DESC, d.id DESC LIMIT -1 OFFSET 1`,
			canonicalOwner.Type, canonicalOwner.ID, kind,
		); err != nil {
			return err
		}
		for _, row := range rows {
			if _, err := tx.ExecContext(ctx, `DELETE FROM documents WHERE id = ?`, row.ID.String()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("deleting older %s documents: %w", kind, err)
	}
	deleted := make([]domain.DocumentMetadata, len(rows))
	for i, row := range rows {
		deleted[i] = row.metadata()
	}
	return deleted, nil
}

func checkDocumentUpdateRows(tx *sqlx.Tx, result sql.Result, owner domain.DocumentOwner, id uuid.UUID, expectedRevision *int64) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}
	if expectedRevision == nil {
		return domain.ErrDocumentNotFound
	}
	var currentRevision int64
	err = tx.Get(&currentRevision, `
		SELECT revision FROM documents
		WHERE id = ? AND owner_type = ? AND owner_id = ?`,
		id.String(), owner.Type, owner.ID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrDocumentNotFound
	}
	if err != nil {
		return err
	}
	return &domain.DocumentRevisionConflictError{CurrentRevision: currentRevision}
}

type ownerDocumentUsage struct {
	DocumentCount int64 `db:"document_count"`
	TotalBytes    int64 `db:"total_bytes"`
}

func queryOwnerDocumentUsage(tx *sqlx.Tx, owner domain.DocumentOwner) (ownerDocumentUsage, error) {
	var usage ownerDocumentUsage
	err := tx.Get(&usage, `
		SELECT
			(SELECT COUNT(*) FROM documents WHERE owner_type = ? AND owner_id = ?) AS document_count,
			(SELECT COALESCE(SUM(body_size), 0) FROM documents WHERE owner_type = ? AND owner_id = ?) +
			(SELECT COALESCE(SUM(a.size_bytes), 0)
			 FROM document_attachments a
			 JOIN documents d ON d.id = a.document_id
			 WHERE d.owner_type = ? AND d.owner_id = ?) AS total_bytes`,
		owner.Type, owner.ID,
		owner.Type, owner.ID,
		owner.Type, owner.ID,
	)
	return usage, err
}

func checkOwnerDocumentQuota(tx *sqlx.Tx, owner domain.DocumentOwner, limits domain.DocumentLimits, addCount, deltaBytes int64) error {
	quotaBytes := limits.QuotaBytesForOwner(owner.Type)
	maxCount := limits.MaxCountForOwner(owner.Type)
	if quotaBytes <= 0 && (addCount <= 0 || maxCount <= 0) {
		return nil
	}
	usage, err := queryOwnerDocumentUsage(tx, owner)
	if err != nil {
		return err
	}
	if addCount > 0 && maxCount > 0 && usage.DocumentCount+addCount > maxCount {
		return fmt.Errorf(
			"%w: %s %q has %d documents, limit is %d",
			domain.ErrDocumentQuotaExceeded, owner.Type, owner.ID, usage.DocumentCount, maxCount,
		)
	}
	if quotaBytes > 0 {
		projectedBytes := usage.TotalBytes + deltaBytes
		if projectedBytes > quotaBytes {
			return fmt.Errorf(
				"%w: %s %q storage would be %d bytes, limit is %d bytes",
				domain.ErrDocumentQuotaExceeded, owner.Type, owner.ID, projectedBytes, quotaBytes,
			)
		}
	}
	return nil
}

func isDomainDocumentError(err error) bool {
	return errors.Is(err, domain.ErrDocumentNotFound) ||
		errors.Is(err, domain.ErrInvalidDocument) ||
		errors.Is(err, domain.ErrInvalidCursor) ||
		errors.Is(err, domain.ErrReservedClient) ||
		errors.Is(err, domain.ErrDocumentTooLarge) ||
		errors.Is(err, domain.ErrDocumentQuotaExceeded) ||
		errors.Is(err, domain.ErrDocumentResponseTooLarge) ||
		errors.Is(err, domain.ErrDocumentRevisionConflict) ||
		errors.Is(err, domain.ErrDocumentKindExists)
}
