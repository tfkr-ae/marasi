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
