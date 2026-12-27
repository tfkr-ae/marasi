package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Default limits and MIME fallback for immutable project document attachments.
const (
	DefaultDocumentMaxAttachmentBytes = 20 << 20
	DefaultDocumentAttachmentMimeType = "application/octet-stream"
)

// Sentinel errors returned by project document attachment operations.
var (
	// ErrDocumentAttachmentNotFound is returned when an attachment does not
	// exist, belongs to a different document, or its document belongs to a
	// different owner.
	ErrDocumentAttachmentNotFound = errors.New("document attachment not found")
	// ErrDocumentAttachmentTooLarge is returned when an uploaded attachment
	// exceeds the configured maximum byte size.
	ErrDocumentAttachmentTooLarge = errors.New("document attachment exceeds maximum size")
)

// DocumentAttachmentMetadata holds the metadata fields of an immutable
// document attachment without its binary payload.
type DocumentAttachmentMetadata struct {
	ID         uuid.UUID `json:"id"`
	DocumentID uuid.UUID `json:"document_id"`
	Filename   string    `json:"filename"`
	MimeType   string    `json:"mime_type"`
	Size       int64     `json:"size"`
	CreatedAt  time.Time `json:"created_at"`
}

// DocumentAttachment holds a document attachment's metadata together with its
// raw binary payload.
type DocumentAttachment struct {
	DocumentAttachmentMetadata
	Data []byte `json:"-"`
}

// DocumentAttachmentChange carries attachment metadata together with its
// parent document's owner and kind for metadata-only change events.
type DocumentAttachmentChange struct {
	DocumentAttachmentMetadata
	OwnerType string
	OwnerID   string
	Kind      string
}

// DocumentAttachmentCreate describes a new immutable binary attachment to
// attach to an existing project document. Limits overrides the default size
// and quota limits when calling a repository directly; zero fields use their
// defaults and HTTP clients ignore it.
type DocumentAttachmentCreate struct {
	Filename string
	MimeType string
	Data     []byte
	Limits   DocumentLimits `json:"-"`
}

// ValidateDocumentAttachmentFilename trims surrounding whitespace and checks
// that filename is non-empty valid UTF-8 with no control characters.
func ValidateDocumentAttachmentFilename(filename string) (string, error) {
	if !utf8.ValidString(filename) {
		return "", fmt.Errorf("%w: filename is not valid UTF-8", ErrInvalidDocument)
	}
	trimmed := strings.TrimSpace(filename)
	if trimmed == "" {
		return "", fmt.Errorf("%w: filename is required", ErrInvalidDocument)
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: filename contains a control character", ErrInvalidDocument)
		}
	}
	return trimmed, nil
}

// ValidateDocumentAttachmentMimeType normalizes mimeType, defaulting empty
// values to application/octet-stream and rejecting invalid UTF-8 or control
// characters.
func ValidateDocumentAttachmentMimeType(mimeType string) (string, error) {
	if !utf8.ValidString(mimeType) {
		return "", fmt.Errorf("%w: mime_type is not valid UTF-8", ErrInvalidDocument)
	}
	trimmed := strings.TrimSpace(mimeType)
	if trimmed == "" {
		return DefaultDocumentAttachmentMimeType, nil
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: mime_type contains a control character", ErrInvalidDocument)
		}
	}
	return trimmed, nil
}
