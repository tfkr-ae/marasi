package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// DocumentOwnerType identifies whether a document belongs to a client or an
// extension installation.
type DocumentOwnerType string

// Owner types for project documents.
const (
	DocumentOwnerClient    DocumentOwnerType = "client"
	DocumentOwnerExtension DocumentOwnerType = "extension"
)

// Default limits for the project document store.
const (
	MaxDocumentKindBytes               = 256
	MaxDocumentNameBytes               = 256
	DefaultDocumentMaxBodyBytes        = 5 << 20
	DefaultDocumentExtensionQuotaBytes = 50 << 20
	DefaultDocumentExtensionMaxCount   = 1000
	DefaultDocumentClientQuotaBytes    = 0
	DefaultDocumentListLimit           = 200
	MaxDocumentListLimit               = 500
	DefaultDocumentIncludeBodyLimit    = 100
	MaxDocumentIncludeBodyLimit        = 100
	MaxDocumentBatchGetIDs             = 50
	MaxDocumentResponseBodyBytes       = 16 << 20
)

// Sentinel errors returned by the project document store.
var (
	// ErrDocumentNotFound is returned when a document does not exist or belongs
	// to a different owner.
	ErrDocumentNotFound = errors.New("document not found")
	// ErrInvalidDocument is returned when a document owner, field, or payload
	// violates the document store validation rules.
	ErrInvalidDocument = errors.New("invalid document")
	// ErrDocumentTooLarge is returned when a document body exceeds the
	// configured maximum byte size.
	ErrDocumentTooLarge = errors.New("document body exceeds maximum size")
	// ErrDocumentQuotaExceeded is returned when creating or updating a
	// document or uploading an attachment would exceed the owner's aggregate
	// byte quota or document count limit.
	ErrDocumentQuotaExceeded = errors.New("document quota exceeded")
	// ErrDocumentResponseTooLarge is returned when a batch-get response would
	// exceed the aggregate body byte limit.
	ErrDocumentResponseTooLarge = errors.New("document response exceeds maximum size")
	// ErrDocumentRevisionConflict is returned when an update or rename
	// precondition does not match the document's current revision.
	ErrDocumentRevisionConflict = errors.New("document revision conflict")
	// ErrDocumentKindExists is returned when creating a document that must be
	// the only one of its kind and its owner already has one.
	ErrDocumentKindExists = errors.New("the owner already has a document of this kind")
)

// DocumentLimits holds the effective per-item size limits and per-owner
// storage quotas for project documents. Zero values select defaults (where
// ClientQuotaBytes 0 means unlimited aggregate bytes for client owners).
type DocumentLimits struct {
	MaxBodyBytes        int64
	MaxAttachmentBytes  int64
	ExtensionQuotaBytes int64
	ExtensionMaxCount   int64
	ClientQuotaBytes    int64
}

// DefaultDocumentLimits returns the default document size limits and quotas.
func DefaultDocumentLimits() DocumentLimits {
	return DocumentLimits{
		MaxBodyBytes:        DefaultDocumentMaxBodyBytes,
		MaxAttachmentBytes:  DefaultDocumentMaxAttachmentBytes,
		ExtensionQuotaBytes: DefaultDocumentExtensionQuotaBytes,
		ExtensionMaxCount:   DefaultDocumentExtensionMaxCount,
		ClientQuotaBytes:    DefaultDocumentClientQuotaBytes,
	}
}

// Effective returns l with any non-positive fields replaced by their defaults.
// ClientQuotaBytes remains 0 (unlimited) unless set to a positive value.
func (l DocumentLimits) Effective() DocumentLimits {
	defaults := DefaultDocumentLimits()
	if l.MaxBodyBytes <= 0 {
		l.MaxBodyBytes = defaults.MaxBodyBytes
	}
	if l.MaxAttachmentBytes <= 0 {
		l.MaxAttachmentBytes = defaults.MaxAttachmentBytes
	}
	if l.ExtensionQuotaBytes <= 0 {
		l.ExtensionQuotaBytes = defaults.ExtensionQuotaBytes
	}
	if l.ExtensionMaxCount <= 0 {
		l.ExtensionMaxCount = defaults.ExtensionMaxCount
	}
	if l.ClientQuotaBytes < 0 {
		l.ClientQuotaBytes = defaults.ClientQuotaBytes
	}
	return l
}

// QuotaBytesForOwner returns the aggregate byte quota for ownerType, or 0
// when aggregate storage is unlimited for that owner type.
func (l DocumentLimits) QuotaBytesForOwner(ownerType DocumentOwnerType) int64 {
	effective := l.Effective()
	switch ownerType {
	case DocumentOwnerExtension:
		return effective.ExtensionQuotaBytes
	case DocumentOwnerClient:
		return effective.ClientQuotaBytes
	default:
		return 0
	}
}

// MaxCountForOwner returns the document count limit for ownerType, or 0 when
// document count is unlimited for that owner type.
func (l DocumentLimits) MaxCountForOwner(ownerType DocumentOwnerType) int64 {
	effective := l.Effective()
	if ownerType == DocumentOwnerExtension {
		return effective.ExtensionMaxCount
	}
	return 0
}

// DocumentRevisionConflictError reports an optimistic concurrency failure
// together with the document's current revision.
type DocumentRevisionConflictError struct {
	CurrentRevision int64
}

func (e *DocumentRevisionConflictError) Error() string {
	return fmt.Sprintf("document revision conflict: current revision is %d", e.CurrentRevision)
}

func (e *DocumentRevisionConflictError) Unwrap() error {
	return ErrDocumentRevisionConflict
}

// DocumentOwner identifies who owns a document: either a client by client name
// or an extension by installation UUID.
type DocumentOwner struct {
	Type DocumentOwnerType `json:"owner_type"`
	ID   string            `json:"owner_id"`
}

// DocumentMetadata holds the metadata fields of a stored project document
// without its JSON body.
type DocumentMetadata struct {
	ID              uuid.UUID         `json:"id"`
	OwnerType       DocumentOwnerType `json:"owner_type"`
	OwnerID         string            `json:"owner_id"`
	Kind            string            `json:"kind"`
	Name            string            `json:"name"`
	Revision        int64             `json:"revision"`
	DataVersion     int64             `json:"data_version"`
	BodySize        int64             `json:"body_size"`
	AttachmentCount int64             `json:"attachment_count"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

// Document is a named, revisioned JSON record stored in the open project under
// an owner and an immutable kind.
type Document struct {
	DocumentMetadata
	Body json.RawMessage `json:"body"`
}

// DocumentCreate describes a new document to create under an owner.
// Limits overrides the default size and quota limits when calling a repository
// directly; zero fields use their defaults and HTTP clients ignore it.
type DocumentCreate struct {
	Kind        string
	Name        string
	Body        json.RawMessage
	DataVersion *int64
	// OnlyOfKind refuses the create with ErrDocumentKindExists when the owner
	// already has a document of Kind.
	OnlyOfKind bool
	Limits     DocumentLimits
}

// DocumentUpdate describes an update to an existing document. Body is required;
// nil Name or DataVersion preserves the stored value; ExpectedRevision checks
// the current revision atomically when non-nil. Limits overrides the default
// size and quota limits when calling a repository directly; zero fields use
// their defaults and HTTP clients ignore it.
type DocumentUpdate struct {
	Name             *string
	Body             json.RawMessage
	DataVersion      *int64
	ExpectedRevision *int64
	Limits           DocumentLimits
}

// DocumentRename describes a rename of an existing document without changing
// its body. ExpectedRevision checks the current revision atomically when
// non-nil.
type DocumentRename struct {
	Name             string
	ExpectedRevision *int64
}

// DocumentListQuery filters and paginates a document list for one owner.
type DocumentListQuery struct {
	Kind        string
	Limit       int
	Cursor      string
	IncludeBody bool
}

// DocumentListItem is one item in a DocumentListPage. Body is omitted unless
// IncludeBody was requested.
type DocumentListItem struct {
	DocumentMetadata
	Body json.RawMessage `json:"body,omitempty"`
}

// DocumentListPage is one page of documents returned by ListDocuments.
type DocumentListPage struct {
	Items      []DocumentListItem `json:"items"`
	NextCursor *string            `json:"next_cursor"`
}

// ValidateDocumentOwner validates owner and returns its canonical form.
// Extension owner IDs are normalized to canonical hyphenated UUID strings.
func ValidateDocumentOwner(owner DocumentOwner) (DocumentOwner, error) {
	switch owner.Type {
	case DocumentOwnerClient:
		if !clientNamePattern.MatchString(owner.ID) {
			return DocumentOwner{}, fmt.Errorf("%w: client owner_id %q does not match %s", ErrInvalidDocument, owner.ID, clientNamePattern)
		}
		return owner, nil
	case DocumentOwnerExtension:
		parsed, err := uuid.Parse(owner.ID)
		if err != nil {
			return DocumentOwner{}, fmt.Errorf("%w: extension owner_id %q is not a valid UUID", ErrInvalidDocument, owner.ID)
		}
		return DocumentOwner{Type: DocumentOwnerExtension, ID: parsed.String()}, nil
	default:
		return DocumentOwner{}, fmt.Errorf("%w: owner_type %q must be %q or %q", ErrInvalidDocument, owner.Type, DocumentOwnerClient, DocumentOwnerExtension)
	}
}

// ValidateWritableDocumentOwner validates owner and rejects the reserved
// "marasi" client namespace with ErrReservedClient.
func ValidateWritableDocumentOwner(owner DocumentOwner) (DocumentOwner, error) {
	canonical, err := ValidateDocumentOwner(owner)
	if err != nil {
		return DocumentOwner{}, err
	}
	if canonical.Type == DocumentOwnerClient && canonical.ID == ReservedClient {
		return DocumentOwner{}, fmt.Errorf("%w: %s", ErrReservedClient, canonical.ID)
	}
	return canonical, nil
}

// validateDocumentText checks that value is valid UTF-8 with no control
// characters, naming field in any validation error.
func validateDocumentText(field, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidDocument, field)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s contains a control character", ErrInvalidDocument, field)
		}
	}
	return nil
}

// ValidateDocumentKind checks that kind is non-empty valid UTF-8 with no
// leading/trailing whitespace, no control characters, and at most 256 bytes.
func ValidateDocumentKind(kind string) error {
	if kind == "" {
		return fmt.Errorf("%w: kind is empty", ErrInvalidDocument)
	}
	if err := validateDocumentText("kind", kind); err != nil {
		return err
	}
	if strings.TrimSpace(kind) != kind {
		return fmt.Errorf("%w: kind must not have leading or trailing whitespace", ErrInvalidDocument)
	}
	if len(kind) > MaxDocumentKindBytes {
		return fmt.Errorf("%w: kind is longer than %d bytes", ErrInvalidDocument, MaxDocumentKindBytes)
	}
	return nil
}

// ValidateDocumentName trims surrounding whitespace and checks that the name
// is non-empty valid UTF-8 with no control characters and at most 256 bytes.
func ValidateDocumentName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if err := validateDocumentText("name", trimmed); err != nil {
		return "", err
	}
	if trimmed == "" {
		return "", fmt.Errorf("%w: name is empty", ErrInvalidDocument)
	}
	if len(trimmed) > MaxDocumentNameBytes {
		return "", fmt.Errorf("%w: name is longer than %d bytes", ErrInvalidDocument, MaxDocumentNameBytes)
	}
	return trimmed, nil
}

// ParseDocumentIfMatch parses an If-Match revision value, accepting a bare or
// double-quoted positive integer such as 3 or "3".
func ParseDocumentIfMatch(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	if trimmed == "" {
		return 0, fmt.Errorf("%w: invalid if-match revision %q", ErrInvalidDocument, raw)
	}
	for i := range len(trimmed) {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, fmt.Errorf("%w: invalid if-match revision %q", ErrInvalidDocument, raw)
		}
	}
	rev, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || rev < 1 {
		return 0, fmt.Errorf("%w: invalid if-match revision %q", ErrInvalidDocument, raw)
	}
	return rev, nil
}

// ValidateDocumentBody checks that body is non-empty valid JSON within maxBytes.
func ValidateDocumentBody(body json.RawMessage, maxBytes int64) error {
	if len(body) == 0 {
		return fmt.Errorf("%w: body is required", ErrInvalidDocument)
	}
	if maxBytes > 0 && int64(len(body)) > maxBytes {
		return fmt.Errorf("%w: body is %d bytes, limit is %d bytes", ErrDocumentTooLarge, len(body), maxBytes)
	}
	if !json.Valid(body) {
		return fmt.Errorf("%w: body is not valid JSON", ErrInvalidDocument)
	}
	return nil
}

// ValidateDocumentDataVersion checks that version is at least 1.
func ValidateDocumentDataVersion(version int64) error {
	if version < 1 {
		return fmt.Errorf("%w: data_version must be >= 1", ErrInvalidDocument)
	}
	return nil
}

// DocumentRepository defines persistence operations for project documents.
type DocumentRepository interface {
	CreateDocument(owner DocumentOwner, input DocumentCreate) (Document, error)
	GetDocument(owner DocumentOwner, id uuid.UUID) (Document, error)
	GetDocumentContext(ctx context.Context, owner DocumentOwner, id uuid.UUID) (Document, error)
	ListDocuments(owner DocumentOwner, query DocumentListQuery) (DocumentListPage, error)
	ListDocumentsContext(ctx context.Context, owner DocumentOwner, query DocumentListQuery) (DocumentListPage, error)
	BatchGetDocuments(owner DocumentOwner, ids []uuid.UUID) ([]Document, error)
	BatchGetDocumentsContext(ctx context.Context, owner DocumentOwner, ids []uuid.UUID) ([]Document, error)
	UpdateDocument(owner DocumentOwner, id uuid.UUID, input DocumentUpdate) (Document, error)
	RenameDocument(owner DocumentOwner, id uuid.UUID, input DocumentRename) (DocumentMetadata, error)
	DeleteDocument(owner DocumentOwner, id uuid.UUID) (DocumentMetadata, error)
	// KeepNewestDocument deletes every document of kind that owner has except
	// the one ListDocuments returns first, and returns the deleted ones.
	KeepNewestDocument(ctx context.Context, owner DocumentOwner, kind string) ([]DocumentMetadata, error)
	ListDocumentAttachments(owner DocumentOwner, documentID uuid.UUID) ([]DocumentAttachmentMetadata, error)
	ListDocumentAttachmentsContext(ctx context.Context, owner DocumentOwner, documentID uuid.UUID) ([]DocumentAttachmentMetadata, error)
	CreateDocumentAttachment(owner DocumentOwner, documentID uuid.UUID, input DocumentAttachmentCreate) (DocumentAttachmentChange, error)
	GetDocumentAttachmentMetadata(owner DocumentOwner, documentID, attachmentID uuid.UUID) (DocumentAttachmentMetadata, error)
	GetDocumentAttachmentMetadataContext(ctx context.Context, owner DocumentOwner, documentID, attachmentID uuid.UUID) (DocumentAttachmentMetadata, error)
	GetDocumentAttachment(owner DocumentOwner, documentID, attachmentID uuid.UUID) (DocumentAttachment, error)
	GetDocumentAttachmentContext(ctx context.Context, owner DocumentOwner, documentID, attachmentID uuid.UUID) (DocumentAttachment, error)
	DeleteDocumentAttachment(owner DocumentOwner, documentID, attachmentID uuid.UUID) (DocumentAttachmentChange, error)
}
