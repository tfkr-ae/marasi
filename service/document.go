package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	documentRequestEnvelopeSlack = 64 << 10
	documentRenameMaxBodyBytes   = 64 << 10
	documentBatchGetMaxBodyBytes = 64 << 10
)

type createDocumentRequest struct {
	Kind        string          `json:"kind"`
	Name        string          `json:"name"`
	Body        json.RawMessage `json:"body"`
	DataVersion json.RawMessage `json:"data_version"`
}

type updateDocumentRequest struct {
	Name        json.RawMessage `json:"name"`
	Body        json.RawMessage `json:"body"`
	DataVersion json.RawMessage `json:"data_version"`
}

type renameDocumentRequest struct {
	Name string `json:"name"`
}

type batchGetDocumentsRequest struct {
	IDs []string `json:"ids"`
}

type batchGetDocumentsResponse struct {
	Items []domain.Document `json:"items"`
}

type documentDeletedResponse struct {
	ID uuid.UUID `json:"id"`
}

type documentDeletedEvent struct {
	ID        uuid.UUID `json:"id"`
	OwnerType string    `json:"owner_type"`
	OwnerID   string    `json:"owner_id"`
	Kind      string    `json:"kind"`
}

type documentRevisionConflictResponse struct {
	Error    string `json:"error"`
	Message  string `json:"message"`
	Revision int64  `json:"revision"`
}

// addDocumentRoutes registers the owner-scoped project document lifecycle routes
// (docs/adr/2026-12-27-documents-are-owner-scoped-in-path-and-sql.md).
func addDocumentRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /documents/{owner_type}/{owner_id}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		query, err := parseDocumentListQuery(r)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		page, err := repo.ListDocuments(owner, query)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, page)
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateWritableDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		limits := proxy.DocumentLimits()
		var req createDocumentRequest
		if err := decodeStrictDocumentJSON(w, r, documentRequestMaxBytes(limits.MaxBodyBytes), &req); err != nil {
			writeDocumentError(w, r, err)
			return
		}
		dataVersion, err := parseOptionalInt64Field(req.DataVersion)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind:        req.Kind,
			Name:        req.Name,
			Body:        req.Body,
			DataVersion: dataVersion,
			Limits:      limits,
		})
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		publishDocumentEvent(events, "document.created", doc.DocumentMetadata)
		setDocumentETag(w, doc.Revision)
		writeJSON(w, r, http.StatusOK, doc)
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}/batch-get", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		var req batchGetDocumentsRequest
		if err := decodeStrictDocumentJSON(w, r, documentBatchGetMaxBodyBytes, &req); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		if req.IDs == nil || len(req.IDs) > domain.MaxDocumentBatchGetIDs {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		ids := make([]uuid.UUID, len(req.IDs))
		for i, rawID := range req.IDs {
			parsed, err := uuid.Parse(rawID)
			if err != nil {
				writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
				return
			}
			ids[i] = parsed
		}
		docs, err := repo.BatchGetDocuments(owner, ids)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		if docs == nil {
			docs = []domain.Document{}
		}
		writeJSON(w, r, http.StatusOK, batchGetDocumentsResponse{Items: docs})
	})

	mux.HandleFunc("GET /documents/{owner_type}/{owner_id}/{id}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		doc, err := repo.GetDocument(owner, id)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		setDocumentETag(w, doc.Revision)
		writeJSON(w, r, http.StatusOK, doc)
	})

	mux.HandleFunc("PUT /documents/{owner_type}/{owner_id}/{id}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateWritableDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		expectedRevision, ok := parseDocumentIfMatch(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		limits := proxy.DocumentLimits()
		var req updateDocumentRequest
		if err := decodeStrictDocumentJSON(w, r, documentRequestMaxBytes(limits.MaxBodyBytes), &req); err != nil {
			writeDocumentError(w, r, err)
			return
		}
		name, err := parseOptionalStringField(req.Name)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		dataVersion, err := parseOptionalInt64Field(req.DataVersion)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		doc, err := repo.UpdateDocument(owner, id, domain.DocumentUpdate{
			Name:             name,
			Body:             req.Body,
			DataVersion:      dataVersion,
			ExpectedRevision: expectedRevision,
			Limits:           limits,
		})
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		publishDocumentEvent(events, "document.updated", doc.DocumentMetadata)
		setDocumentETag(w, doc.Revision)
		writeJSON(w, r, http.StatusOK, doc)
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}/{id}/rename", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateWritableDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		expectedRevision, ok := parseDocumentIfMatch(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		var req renameDocumentRequest
		if err := decodeStrictDocumentJSON(w, r, documentRenameMaxBodyBytes, &req); err != nil {
			writeDocumentError(w, r, err)
			return
		}
		meta, err := repo.RenameDocument(owner, id, domain.DocumentRename{
			Name:             req.Name,
			ExpectedRevision: expectedRevision,
		})
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		publishDocumentEvent(events, "document.updated", meta)
		setDocumentETag(w, meta.Revision)
		writeJSON(w, r, http.StatusOK, meta)
	})

	mux.HandleFunc("DELETE /documents/{owner_type}/{owner_id}/{id}", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := documentRepo(w, r, proxy)
		if !ok {
			return
		}
		owner, err := domain.ValidateWritableDocumentOwner(documentOwnerFromRequest(r))
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		meta, err := repo.DeleteDocument(owner, id)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		publishDocumentEvent(events, "document.deleted", documentDeletedEvent{
			ID:        meta.ID,
			OwnerType: meta.OwnerType,
			OwnerID:   meta.OwnerID,
			Kind:      meta.Kind,
		})
		writeJSON(w, r, http.StatusOK, documentDeletedResponse{ID: meta.ID})
	})
}

func documentRepo(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy) (domain.DocumentRepository, bool) {
	repo, err := proxy.GetDocumentRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, false
	}
	return repo, true
}

func documentOwnerFromRequest(r *http.Request) domain.DocumentOwner {
	return domain.DocumentOwner{
		Type: r.PathValue("owner_type"),
		ID:   r.PathValue("owner_id"),
	}
}

func setDocumentETag(w http.ResponseWriter, revision int64) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(revision, 10)+`"`)
}

func publishDocumentEvent(events *eventBroadcaster, name string, payload any) {
	if events != nil {
		events.publish(name, payload)
	}
}

// parseDocumentIfMatch parses an optional If-Match header accepting a quoted
// positive integer (e.g. "3") or a bare positive integer (e.g. 3).
func parseDocumentIfMatch(r *http.Request) (*int64, bool) {
	values := r.Header.Values("If-Match")
	if len(values) == 0 {
		return nil, true
	}
	if len(values) > 1 {
		return nil, false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		return nil, false
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = raw[1 : len(raw)-1]
	}
	if raw == "" {
		return nil, false
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return nil, false
		}
	}
	rev, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || rev < 1 {
		return nil, false
	}
	return &rev, true
}

func documentRequestMaxBytes(maxBodyBytes int64) int64 {
	if maxBodyBytes > math.MaxInt64-documentRequestEnvelopeSlack {
		return math.MaxInt64
	}
	return maxBodyBytes + documentRequestEnvelopeSlack
}

func decodeStrictDocumentJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return domain.ErrInvalidDocument
	}
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return fmt.Errorf("%w: request body exceeds limit", domain.ErrDocumentTooLarge)
		}
		return domain.ErrInvalidDocument
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return fmt.Errorf("%w: request body exceeds limit", domain.ErrDocumentTooLarge)
		}
		return domain.ErrInvalidDocument
	}
	return nil
}

func parseOptionalStringField(raw json.RawMessage) (*string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, domain.ErrInvalidDocument
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, domain.ErrInvalidDocument
	}
	return &value, nil
}

func parseOptionalInt64Field(raw json.RawMessage) (*int64, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, domain.ErrInvalidDocument
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, domain.ErrInvalidDocument
	}
	return &value, nil
}

func parseDocumentListQuery(r *http.Request) (domain.DocumentListQuery, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return domain.DocumentListQuery{}, domain.ErrInvalidDocument
	}
	var query domain.DocumentListQuery

	if rawIncludeBody, ok := values["include_body"]; ok {
		if len(rawIncludeBody) != 1 {
			return domain.DocumentListQuery{}, domain.ErrInvalidDocument
		}
		switch rawIncludeBody[0] {
		case "true":
			query.IncludeBody = true
		case "false":
			query.IncludeBody = false
		default:
			return domain.DocumentListQuery{}, domain.ErrInvalidDocument
		}
	}

	maxLimit := domain.MaxDocumentListLimit
	if query.IncludeBody {
		maxLimit = domain.MaxDocumentIncludeBodyLimit
	}
	if rawLimit, ok := values["limit"]; ok {
		if len(rawLimit) != 1 || rawLimit[0] == "" {
			return domain.DocumentListQuery{}, domain.ErrInvalidDocument
		}
		parsed, err := strconv.Atoi(rawLimit[0])
		if err != nil || parsed < 1 || parsed > maxLimit {
			return domain.DocumentListQuery{}, domain.ErrInvalidDocument
		}
		query.Limit = parsed
	}

	if rawKind, ok := values["kind"]; ok {
		if len(rawKind) != 1 {
			return domain.DocumentListQuery{}, domain.ErrInvalidDocument
		}
		if rawKind[0] != "" {
			if err := domain.ValidateDocumentKind(rawKind[0]); err != nil {
				return domain.DocumentListQuery{}, err
			}
			query.Kind = rawKind[0]
		}
	}

	if rawCursor, ok := values["cursor"]; ok {
		if len(rawCursor) != 1 || rawCursor[0] == "" {
			return domain.DocumentListQuery{}, domain.ErrInvalidCursor
		}
		query.Cursor = rawCursor[0]
	}

	return query, nil
}

func writeDocumentError(w http.ResponseWriter, r *http.Request, err error) {
	var conflict *domain.DocumentRevisionConflictError
	switch {
	case errors.Is(err, domain.ErrReservedClient):
		writeErrorCode(w, r, http.StatusBadRequest, "reserved_client")
	case errors.Is(err, domain.ErrInvalidCursor):
		writeErrorCode(w, r, http.StatusBadRequest, "invalid_cursor")
	case errors.Is(err, domain.ErrInvalidDocument):
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
	case errors.Is(err, domain.ErrDocumentNotFound):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.As(err, &conflict):
		writeJSON(w, r, http.StatusPreconditionFailed, documentRevisionConflictResponse{
			Error:    "revision_conflict",
			Message:  conflict.Error(),
			Revision: conflict.CurrentRevision,
		})
	case errors.Is(err, domain.ErrDocumentTooLarge):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "document_too_large", err.Error())
	case errors.Is(err, domain.ErrDocumentQuotaExceeded):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "quota_exceeded", err.Error())
	case errors.Is(err, domain.ErrDocumentResponseTooLarge):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "response_too_large", err.Error())
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
