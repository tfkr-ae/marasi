package service

import (
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type documentAttachmentListResponse struct {
	Items []domain.DocumentAttachmentMetadata `json:"items"`
}

type documentAttachmentCreatedEvent struct {
	ID         uuid.UUID                `json:"id"`
	DocumentID uuid.UUID                `json:"document_id"`
	OwnerType  domain.DocumentOwnerType `json:"owner_type"`
	OwnerID    string                   `json:"owner_id"`
	Kind       string                   `json:"kind"`
	Filename   string                   `json:"filename"`
	MimeType   string                   `json:"mime_type"`
	Size       int64                    `json:"size"`
	CreatedAt  time.Time                `json:"created_at"`
}

type documentAttachmentDeletedResponse struct {
	ID         uuid.UUID `json:"id"`
	DocumentID uuid.UUID `json:"document_id"`
}

type documentAttachmentDeletedEvent struct {
	ID         uuid.UUID                `json:"id"`
	DocumentID uuid.UUID                `json:"document_id"`
	OwnerType  domain.DocumentOwnerType `json:"owner_type"`
	OwnerID    string                   `json:"owner_id"`
	Kind       string                   `json:"kind"`
}

// attachmentDocumentInput is the document whose attachments a tool works on.
type attachmentDocumentInput struct {
	OwnerType string    `json:"owner_type" enum:"client,rig" jsonschema:"who owns the document"`
	OwnerID   string    `json:"owner_id" jsonschema:"the client's name, or the rig's id"`
	ID        uuid.UUID `json:"id" jsonschema:"id of the document, from document_list"`
	RigToken  string    `json:"rig_token,omitempty" jsonschema:"for a rig's document, rig_token from rig_get; fails with rig_changed if the rig has changed since"`
}

// documentAttachmentListInput is the path of GET .../attachments.
type documentAttachmentListInput struct {
	attachmentDocumentInput
	optionalProjectToken
}

var _ = declareTool(routeTool[documentAttachmentListInput, documentAttachmentListResponse](toolSpec{
	name:   "document_attachment_list",
	route:  "GET /documents/{owner_type}/{owner_id}/{id}/attachments",
	effect: toolReads,
	description: `List the binary attachments of a project document, such as the images in a drawing, oldest first. ` +
		`Each has its filename, MIME type and size; read the file itself with document_attachment_download. Files attached to findings and test cases are artifacts, see artifact_list.`,
}))

// documentAttachmentAddInput is the path, query and body of POST .../attachments.
type documentAttachmentAddInput struct {
	attachmentDocumentInput
	uploadInput
	requiredProjectToken
}

var _ = declareTool(routeTool[documentAttachmentAddInput, domain.DocumentAttachmentMetadata](toolSpec{
	name:   "document_attachment_add",
	route:  "POST /documents/{owner_type}/{owner_id}/{id}/attachments",
	effect: toolChanges,
	description: `Upload a binary file, such as an image, as an attachment on a project document. ` +
		`An attachment cannot be edited, and adding one does not change the document's revision. The default limit is 20 MiB per file. ` +
		`The client name marasi is reserved. For evidence on a finding or test case use artifact_upload_to_finding or artifact_upload_to_test_case.`,
}))

// documentAttachmentGetInput is the path of GET .../attachments/{attachment_id}.
type documentAttachmentGetInput struct {
	attachmentDocumentInput
	AttachmentID uuid.UUID `json:"attachment_id" jsonschema:"id of the attachment, from document_attachment_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[documentAttachmentGetInput, domain.DocumentAttachmentMetadata](toolSpec{
	name:   "document_attachment_get",
	route:  "GET /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}",
	effect: toolReads,
	description: `Document attachment metadata: the filename, MIME type, size and creation time of one attachment. ` +
		`It does not hold the file; use document_attachment_download for that.`,
}))

// documentAttachmentDownloadInput is the path of GET .../attachments/{attachment_id}/content.
type documentAttachmentDownloadInput struct {
	documentAttachmentGetInput
	saveToInput
}

var _ = declareTool(downloadTool[documentAttachmentDownloadInput](toolSpec{
	name:  "document_attachment_download",
	route: "GET /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}/content",
	description: `Download a project document's attachment. ` +
		`Returns the file in base64, or with save_to writes it to a path on the instance machine and returns the path and size. ` +
		`Use save_to for a large file, or one you only need on disk.`,
}, "attachment"))

// documentAttachmentDeleteInput is the path of DELETE .../attachments/{attachment_id}.
type documentAttachmentDeleteInput struct {
	attachmentDocumentInput
	AttachmentID uuid.UUID `json:"attachment_id" jsonschema:"id of the attachment, from document_attachment_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[documentAttachmentDeleteInput, documentAttachmentDeletedResponse](toolSpec{
	name:   "document_attachment_delete",
	route:  "DELETE /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}",
	effect: toolDestroys,
	description: `Delete one attachment of a project document for good. The document and its revision stay as they are, ` +
		`so remove any reference to the attachment from the document's body yourself.`,
}))

// addDocumentAttachmentRoutes registers the owner-scoped immutable document
// attachment routes on the project gate.
func addDocumentAttachmentRoutes(mux routeMux, projects *ProjectLifecycle, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /documents/{owner_type}/{owner_id}/{id}/attachments", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, docID, ok := prepareDocumentItemRequest(w, r, projects, proxy, false)
		if !ok {
			return
		}
		items, err := repo.ListDocumentAttachmentsContext(r.Context(), owner, docID)
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, documentAttachmentListResponse{Items: items})
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}/{id}/attachments", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, docID, ok := prepareDocumentItemRequest(w, r, projects, proxy, true)
		if !ok {
			return
		}
		filename, err := domain.ValidateDocumentAttachmentFilename(r.URL.Query().Get("filename"))
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		mimeType, err := domain.ValidateDocumentAttachmentMimeType(r.Header.Get("Content-Type"))
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		limits := proxy.DocumentLimits()
		data, err := readBoundedAttachmentBody(r.Body, limits.MaxAttachmentBytes)
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		created, err := repo.CreateDocumentAttachment(owner, docID, domain.DocumentAttachmentCreate{
			Filename: filename,
			MimeType: mimeType,
			Data:     data,
			Limits:   limits,
		})
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		if err := refreshDocumentOwnerFingerprint(r.Context(), projects, owner); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		publishDocumentEvent(events, "document.attachment.created", documentAttachmentCreatedEvent{
			ID:         created.ID,
			DocumentID: created.DocumentID,
			OwnerType:  created.OwnerType,
			OwnerID:    created.OwnerID,
			Kind:       created.Kind,
			Filename:   created.Filename,
			MimeType:   created.MimeType,
			Size:       created.Size,
			CreatedAt:  created.CreatedAt,
		})
		writeJSON(w, r, http.StatusOK, created.DocumentAttachmentMetadata)
	})

	mux.HandleFunc("GET /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, docID, attID, ok := prepareDocumentAttachmentRequest(w, r, projects, proxy, false)
		if !ok {
			return
		}
		meta, err := repo.GetDocumentAttachmentMetadataContext(r.Context(), owner, docID, attID)
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, meta)
	})

	mux.HandleFunc("GET /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}/content", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, docID, attID, ok := prepareDocumentAttachmentRequest(w, r, projects, proxy, false)
		if !ok {
			return
		}
		att, err := repo.GetDocumentAttachmentContext(r.Context(), owner, docID, attID)
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		// Force download and sandbox raw attachment bytes so untrusted HTML or
		// scripts cannot execute in the control origin
		// (docs/adr/2026-10-06-raw-artifact-bodies.md).
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": att.Filename})
		if disposition == "" {
			disposition = "attachment"
		}
		w.Header().Set("Content-Type", att.MimeType)
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(att.Data)
	})

	mux.HandleFunc("DELETE /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, docID, attID, ok := prepareDocumentAttachmentRequest(w, r, projects, proxy, true)
		if !ok {
			return
		}
		deleted, err := repo.DeleteDocumentAttachment(owner, docID, attID)
		if err != nil {
			writeDocumentAttachmentError(w, r, err)
			return
		}
		if err := refreshDocumentOwnerFingerprint(r.Context(), projects, owner); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		publishDocumentEvent(events, "document.attachment.deleted", documentAttachmentDeletedEvent{
			ID:         deleted.ID,
			DocumentID: deleted.DocumentID,
			OwnerType:  deleted.OwnerType,
			OwnerID:    deleted.OwnerID,
			Kind:       deleted.Kind,
		})
		writeJSON(w, r, http.StatusOK, documentAttachmentDeletedResponse{
			ID:         deleted.ID,
			DocumentID: deleted.DocumentID,
		})
	})
}

func prepareDocumentAttachmentRequest(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, proxy *marasi.Proxy, writable bool) (domain.DocumentRepository, domain.DocumentOwner, uuid.UUID, uuid.UUID, bool) {
	repo, owner, docID, ok := prepareDocumentItemRequest(w, r, projects, proxy, writable)
	if !ok {
		return nil, domain.DocumentOwner{}, uuid.Nil, uuid.Nil, false
	}
	attID, ok := parsePathID(w, r, "attachment_id")
	if !ok {
		return nil, domain.DocumentOwner{}, uuid.Nil, uuid.Nil, false
	}
	return repo, owner, docID, attID, true
}

func readBoundedAttachmentBody(body io.Reader, maxBytes int64) ([]byte, error) {
	if body == nil {
		return []byte{}, nil
	}
	readLimit := maxBytes + 1
	if maxBytes == math.MaxInt64 {
		readLimit = math.MaxInt64
	}
	data, err := io.ReadAll(io.LimitReader(body, readLimit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: attachment exceeds limit of %d bytes", domain.ErrDocumentAttachmentTooLarge, maxBytes)
	}
	return data, nil
}

func writeDocumentAttachmentError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrDocumentAttachmentNotFound):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, domain.ErrDocumentAttachmentTooLarge):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "attachment_too_large", err.Error())
	default:
		writeDocumentError(w, r, err)
	}
}
