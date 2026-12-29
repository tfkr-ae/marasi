package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	// documentRequestEnvelopeSlack reserves room above MaxBodyBytes for the
	// surrounding JSON envelope (kind, name, data_version, keys, and whitespace)
	// so an exact-limit body is not rejected by MaxBytesReader.
	documentRequestEnvelopeSlack = 64 << 10
	// documentRenameMaxBodyBytes caps the JSON envelope accepted by /rename,
	// which carries only a document name (at most 256 bytes).
	documentRenameMaxBodyBytes = 64 << 10
	// documentBatchGetMaxBodyBytes caps the JSON envelope accepted by /batch-get,
	// which carries at most 50 UUID strings.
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
	ID        uuid.UUID                `json:"id"`
	OwnerType domain.DocumentOwnerType `json:"owner_type"`
	OwnerID   string                   `json:"owner_id"`
	Kind      string                   `json:"kind"`
}

func newDocumentDeletedEvent(meta domain.DocumentMetadata) documentDeletedEvent {
	return documentDeletedEvent{ID: meta.ID, OwnerType: meta.OwnerType, OwnerID: meta.OwnerID, Kind: meta.Kind}
}

type documentRevisionConflictResponse struct {
	Error    string `json:"error"`
	Message  string `json:"message"`
	Revision int64  `json:"revision"`
}

// documentOwnerInput is the path of an owner's documents.
type documentOwnerInput struct {
	OwnerType domain.DocumentOwnerType `json:"owner_type" jsonschema:"client for a client's documents, rig for an installed rig's"`
	OwnerID   string                   `json:"owner_id" jsonschema:"client name such as marasi-app, or the rig's installation UUID, not its package ID"`
	RigToken  string                   `json:"rig_token,omitempty" jsonschema:"rig_token of the owning rig from rig_get; fails with rig_changed if the rig has changed since"`
}

// documentItemInput is the path of one document.
type documentItemInput struct {
	documentOwnerInput
	ID uuid.UUID `json:"id" jsonschema:"id of the document, from document_list"`
}

type documentListInput struct {
	documentOwnerInput
	Kind        string `json:"kind,omitempty" jsonschema:"list only documents of this kind"`
	Limit       int    `json:"limit,omitempty" jsonschema:"documents per page: 1 to 500, 200 by default; at most and by default 100 with include_body"`
	Cursor      string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
	IncludeBody bool   `json:"include_body,omitempty" jsonschema:"include each document's JSON body"`
	optionalProjectToken
}

type documentCreateInput struct {
	documentOwnerInput
	Kind        string          `json:"kind" jsonschema:"what the document is, such as drawing or recipe; it cannot change later"`
	Name        string          `json:"name" jsonschema:"display name, at most 256 bytes"`
	Body        json.RawMessage `json:"body" jsonschema:"any JSON value, at most 5 MiB by default"`
	DataVersion int64           `json:"data_version,omitempty" jsonschema:"your own version of the body's format, 1 or more; 1 by default"`
	requiredProjectToken
}

type documentBatchGetInput struct {
	documentOwnerInput
	IDs []uuid.UUID `json:"ids" jsonschema:"ids of up to 50 documents"`
	optionalProjectToken
}

type documentGetInput struct {
	documentItemInput
	optionalProjectToken
}

type documentUpdateInput struct {
	documentItemInput
	Body        json.RawMessage `json:"body" jsonschema:"the whole new body, any JSON value"`
	Name        string          `json:"name,omitempty" jsonschema:"new name; leave out to keep it"`
	DataVersion int64           `json:"data_version,omitempty" jsonschema:"new version of the body's format, 1 or more; leave out to keep it"`
	IfMatch     int64           `json:"if_match,omitempty" jsonschema:"revision you read; the update fails with revision_conflict if the document has changed since"`
	requiredProjectToken
}

type documentRenameInput struct {
	documentItemInput
	Name    string `json:"name" jsonschema:"new name, at most 256 bytes"`
	IfMatch int64  `json:"if_match,omitempty" jsonschema:"revision you read; the rename fails with revision_conflict if the document has changed since"`
	requiredProjectToken
}

type documentDeleteInput struct {
	documentItemInput
	requiredProjectToken
}

var _ = typeSchema[domain.DocumentOwnerType](&jsonschema.Schema{Type: "string", Enum: []any{
	string(domain.DocumentOwnerClient), string(domain.DocumentOwnerExtension),
}})

var _ = declareTool(routeTool[documentListInput, domain.DocumentListPage](toolSpec{
	name:   "document_list",
	route:  "GET /documents/{owner_type}/{owner_id}",
	effect: toolReads,
	description: `List project documents: the named, revisioned JSON records a client or a rig keeps in the open project, newest update first. ` +
		`Bodies are left out unless include_body is true; read chosen ones with document_get or document_batch_get. ` +
		`For the next page pass next_cursor as cursor, with the same kind and include_body, until it is null. A page can be short of limit when bodies are large. ` +
		`A rig's settings are its one document of kind marasi.settings.`,
}))

var _ = declareTool(routeTool[documentCreateInput, domain.Document](toolSpec{
	name:   "document_create",
	route:  "POST /documents/{owner_type}/{owner_id}",
	effect: toolChanges,
	description: `Create a project document: a named JSON record stored in the open project under a client name or a rig, starting at revision 1. ` +
		`Names need not be unique, so calling it twice makes two documents. The client name marasi is reserved. ` +
		`A rig has one document of kind marasi.settings, which is checked against its manifest; a second one fails with rig_settings_exist. ` +
		`For a small key and value use settings_set.`,
}))

var _ = declareTool(routeTool[documentBatchGetInput, batchGetDocumentsResponse](toolSpec{
	name:   "document_batch_get",
	route:  "POST /documents/{owner_type}/{owner_id}/batch-get",
	effect: toolReads,
	description: `Read up to 50 project documents of one owner at once, bodies included, in the order of ids. ` +
		`Missing ids and those of another owner are left out without an error, so compare the ids you got. ` +
		`Bodies over 16 MiB together fail with response_too_large; ask for fewer.`,
}))

var _ = declareTool(routeTool[documentGetInput, domain.Document](toolSpec{
	name:   "document_get",
	route:  "GET /documents/{owner_type}/{owner_id}/{id}",
	effect: toolReads,
	description: `Read one project document in full: its JSON body, name, kind and revision. ` +
		`Pass revision as if_match when you update or rename it. A document of another owner fails with not_found.`,
}))

var _ = declareTool(routeTool[documentUpdateInput, domain.Document](toolSpec{
	name:   "document_update",
	route:  "PUT /documents/{owner_type}/{owner_id}/{id}",
	effect: toolDestroys,
	description: `Replace a project document's JSON body, and optionally its name or data version. ` +
		`The body is replaced whole and the old one is not kept, so to change part of it read it with document_get, edit it and send all of it with if_match. ` +
		`After revision_conflict, whose revision is the current one, read the document again and redo the edit. Without if_match the last writer wins. ` +
		`The body of a rig's marasi.settings document must fit the settings in its manifest.`,
}))

var _ = declareTool(routeTool[documentRenameInput, domain.DocumentMetadata](toolSpec{
	name:        "document_rename",
	route:       "POST /documents/{owner_type}/{owner_id}/{id}/rename",
	effect:      toolDestroys,
	description: `Rename a project document without sending its body again. It raises the revision, so use the returned one as the next if_match.`,
}))

var _ = declareTool(routeTool[documentDeleteInput, documentDeletedResponse](toolSpec{
	name:   "document_delete",
	route:  "DELETE /documents/{owner_type}/{owner_id}/{id}",
	effect: toolDestroys,
	description: `Delete a project document and all of its attachments. It cannot be undone. ` +
		`Deleting a rig's marasi.settings document puts the rig back on its default settings.`,
}))

// addDocumentRoutes registers the owner-scoped project document lifecycle routes
// (docs/adr/2026-12-27-documents-are-owner-scoped-in-path-and-sql.md).
func addDocumentRoutes(mux routeMux, projects *ProjectLifecycle, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /documents/{owner_type}/{owner_id}", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, ok := prepareDocumentRequest(w, r, projects, proxy, false)
		if !ok {
			return
		}
		query, err := parseDocumentListQuery(r)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		page, err := repo.ListDocumentsContext(r.Context(), owner, query)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, page)
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, ok := prepareDocumentRequest(w, r, projects, proxy, true)
		if !ok {
			return
		}
		limits := proxy.DocumentLimits()
		var req createDocumentRequest
		if err := decodeStrictDocumentJSON(w, r, documentRequestMaxBytes(limits.MaxBodyBytes), &req); err != nil {
			writeDocumentError(w, r, err)
			return
		}
		dataVersion, err := parseOptionalField[int64](req.DataVersion)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		input := domain.DocumentCreate{
			Kind:        req.Kind,
			Name:        req.Name,
			Body:        req.Body,
			DataVersion: dataVersion,
			Limits:      limits,
		}
		var doc domain.Document
		if req.Kind == domain.ExtensionSettingsDocumentKind {
			doc, err = projects.createExtensionSettings(r.Context(), owner, input)
		} else {
			doc, err = repo.CreateDocument(owner, input)
		}
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		if err := refreshDocumentOwnerFingerprint(r.Context(), projects, owner); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		publishDocumentEvent(events, "document.created", doc.DocumentMetadata)
		setDocumentETag(w, doc.Revision)
		writeJSON(w, r, http.StatusOK, doc)
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}/batch-get", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, ok := prepareDocumentRequest(w, r, projects, proxy, false)
		if !ok {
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
		docs, err := repo.BatchGetDocumentsContext(r.Context(), owner, ids)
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
		repo, owner, id, ok := prepareDocumentItemRequest(w, r, projects, proxy, false)
		if !ok {
			return
		}
		doc, err := repo.GetDocumentContext(r.Context(), owner, id)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		setDocumentETag(w, doc.Revision)
		writeJSON(w, r, http.StatusOK, doc)
	})

	mux.HandleFunc("PUT /documents/{owner_type}/{owner_id}/{id}", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, id, ok := prepareDocumentItemRequest(w, r, projects, proxy, true)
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
		name, err := parseOptionalField[string](req.Name)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		dataVersion, err := parseOptionalField[int64](req.DataVersion)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		input := domain.DocumentUpdate{
			Name:             name,
			Body:             req.Body,
			DataVersion:      dataVersion,
			ExpectedRevision: expectedRevision,
			Limits:           limits,
		}
		isSettings, err := isSettingsDocument(r.Context(), repo, owner, id)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		var doc domain.Document
		if isSettings {
			doc, err = projects.updateExtensionSettings(r.Context(), owner, id, input)
		} else {
			doc, err = repo.UpdateDocument(owner, id, input)
		}
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		if err := refreshDocumentOwnerFingerprint(r.Context(), projects, owner); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		publishDocumentEvent(events, "document.updated", doc.DocumentMetadata)
		setDocumentETag(w, doc.Revision)
		writeJSON(w, r, http.StatusOK, doc)
	})

	mux.HandleFunc("POST /documents/{owner_type}/{owner_id}/{id}/rename", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, id, ok := prepareDocumentItemRequest(w, r, projects, proxy, true)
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
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		input := domain.DocumentRename{Name: req.Name, ExpectedRevision: expectedRevision}
		isSettings, err := isSettingsDocument(r.Context(), repo, owner, id)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		var meta domain.DocumentMetadata
		if isSettings {
			meta, err = projects.renameExtensionSettings(r.Context(), owner, id, input)
		} else {
			meta, err = repo.RenameDocument(owner, id, input)
		}
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		if err := refreshDocumentOwnerFingerprint(r.Context(), projects, owner); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		publishDocumentEvent(events, "document.updated", meta)
		setDocumentETag(w, meta.Revision)
		writeJSON(w, r, http.StatusOK, meta)
	})

	mux.HandleFunc("DELETE /documents/{owner_type}/{owner_id}/{id}", func(w http.ResponseWriter, r *http.Request) {
		repo, owner, id, ok := prepareDocumentItemRequest(w, r, projects, proxy, true)
		if !ok {
			return
		}
		isSettings, err := isSettingsDocument(r.Context(), repo, owner, id)
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		var meta domain.DocumentMetadata
		if isSettings {
			meta, err = projects.deleteExtensionSettings(r.Context(), owner, id)
		} else {
			meta, err = repo.DeleteDocument(owner, id)
		}
		if err != nil {
			writeDocumentError(w, r, err)
			return
		}
		if err := refreshDocumentOwnerFingerprint(r.Context(), projects, owner); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		publishDocumentEvent(events, "document.deleted", newDocumentDeletedEvent(meta))
		writeJSON(w, r, http.StatusOK, documentDeletedResponse{ID: meta.ID})
	})
}

func prepareDocumentRequest(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, proxy *marasi.Proxy, writable bool) (domain.DocumentRepository, domain.DocumentOwner, bool) {
	repo, ok := documentRepo(w, r, proxy)
	if !ok {
		return nil, domain.DocumentOwner{}, false
	}
	rawOwner := documentOwnerFromRequest(r)
	var (
		owner domain.DocumentOwner
		err   error
	)
	if writable {
		owner, err = domain.ValidateWritableDocumentOwner(rawOwner)
	} else {
		owner, err = domain.ValidateDocumentOwner(rawOwner)
	}
	if err != nil {
		writeDocumentError(w, r, err)
		return nil, domain.DocumentOwner{}, false
	}
	if owner.Type == domain.DocumentOwnerExtension {
		extID, err := uuid.Parse(owner.ID)
		if err != nil {
			writeDocumentError(w, r, domain.ErrInvalidDocument)
			return nil, domain.DocumentOwner{}, false
		}
		if !checkRequestExtensionToken(projects, proxy, extID, w, r) {
			return nil, domain.DocumentOwner{}, false
		}
	}
	return repo, owner, true
}

func prepareDocumentItemRequest(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, proxy *marasi.Proxy, writable bool) (domain.DocumentRepository, domain.DocumentOwner, uuid.UUID, bool) {
	repo, owner, ok := prepareDocumentRequest(w, r, projects, proxy, writable)
	if !ok {
		return nil, domain.DocumentOwner{}, uuid.Nil, false
	}
	id, ok := parsePathID(w, r, "id")
	if !ok {
		return nil, domain.DocumentOwner{}, uuid.Nil, false
	}
	return repo, owner, id, true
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
		Type: domain.DocumentOwnerType(r.PathValue("owner_type")),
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

func refreshDocumentOwnerFingerprint(ctx context.Context, projects *ProjectLifecycle, owner domain.DocumentOwner) error {
	if projects == nil || owner.Type != domain.DocumentOwnerExtension {
		return nil
	}
	extID, err := uuid.Parse(owner.ID)
	if err != nil {
		return nil
	}
	return projects.refreshExtensionDataFingerprint(ctx, extID)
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
	rev, err := domain.ParseDocumentIfMatch(values[0])
	if err != nil {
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

func parseOptionalField[T any](raw json.RawMessage) (*T, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, domain.ErrInvalidDocument
	}
	var value T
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
	case errors.Is(err, domain.ErrInvalidExtensionSettings):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_rig_settings", err.Error())
	case errors.Is(err, domain.ErrExtensionSettingsExist):
		writeRefusal(w, r, http.StatusConflict, "rig_settings_exist", err.Error())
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
