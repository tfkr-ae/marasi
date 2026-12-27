package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// DocumentAPIError reports a non-200 refusal returned by a document control
// API route.
type DocumentAPIError struct {
	StatusCode int
	Code       string
	Message    string
	Revision   int64
}

func (e *DocumentAPIError) Error() string {
	switch {
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("document api %d (%s): %s", e.StatusCode, e.Code, e.Message)
	case e.Code != "":
		return fmt.Sprintf("document api %d (%s)", e.StatusCode, e.Code)
	default:
		return fmt.Sprintf("document api %d", e.StatusCode)
	}
}

// documentErrorBodyMaxBytes caps how much of an error response body the client
// reads when decoding a control API refusal.
const documentErrorBodyMaxBytes = 64 << 10

type documentCreatePayload struct {
	Kind        string          `json:"kind"`
	Name        string          `json:"name"`
	Body        json.RawMessage `json:"body,omitempty"`
	DataVersion *int64          `json:"data_version,omitempty"`
}

type documentUpdatePayload struct {
	Name        *string         `json:"name,omitempty"`
	Body        json.RawMessage `json:"body,omitempty"`
	DataVersion *int64          `json:"data_version,omitempty"`
}

type documentRenamePayload struct {
	Name string `json:"name"`
}

type documentBatchGetPayload struct {
	IDs []string `json:"ids"`
}

// CreateDocument creates a new project document for owner.
func (c *Client) CreateDocument(ctx context.Context, owner domain.DocumentOwner, input domain.DocumentCreate) (domain.Document, error) {
	payload := documentCreatePayload{
		Kind:        input.Kind,
		Name:        input.Name,
		Body:        input.Body,
		DataVersion: input.DataVersion,
	}
	var doc domain.Document
	if err := c.doDocumentJSON(ctx, http.MethodPost, documentOwnerPath(owner), payload, nil, &doc); err != nil {
		return domain.Document{}, err
	}
	return doc, nil
}

// GetDocument fetches one project document owned by owner.
func (c *Client) GetDocument(ctx context.Context, owner domain.DocumentOwner, id uuid.UUID) (domain.Document, error) {
	var doc domain.Document
	if err := c.doDocumentJSON(ctx, http.MethodGet, documentItemPath(owner, id), nil, nil, &doc); err != nil {
		return domain.Document{}, err
	}
	return doc, nil
}

// ListDocuments returns one paginated page of project documents owned by owner.
func (c *Client) ListDocuments(ctx context.Context, owner domain.DocumentOwner, query domain.DocumentListQuery) (domain.DocumentListPage, error) {
	path := documentOwnerPath(owner)
	params := url.Values{}
	if query.Kind != "" {
		params.Set("kind", query.Kind)
	}
	if query.Limit != 0 {
		params.Set("limit", strconv.Itoa(query.Limit))
	}
	if query.Cursor != "" {
		params.Set("cursor", query.Cursor)
	}
	if query.IncludeBody {
		params.Set("include_body", "true")
	}
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var page domain.DocumentListPage
	if err := c.doDocumentJSON(ctx, http.MethodGet, path, nil, nil, &page); err != nil {
		return domain.DocumentListPage{}, err
	}
	if page.Items == nil {
		page.Items = []domain.DocumentListItem{}
	}
	return page, nil
}

// BatchGetDocuments fetches up to 50 documents owned by owner by UUID,
// preserving request order and omitting missing or out-of-scope IDs.
func (c *Client) BatchGetDocuments(ctx context.Context, owner domain.DocumentOwner, ids []uuid.UUID) ([]domain.Document, error) {
	idStrings := make([]string, len(ids))
	for i, id := range ids {
		idStrings[i] = id.String()
	}
	var res batchGetDocumentsResponse
	if err := c.doDocumentJSON(ctx, http.MethodPost, documentOwnerPath(owner)+"/batch-get", documentBatchGetPayload{IDs: idStrings}, nil, &res); err != nil {
		return nil, err
	}
	if res.Items == nil {
		res.Items = []domain.Document{}
	}
	return res.Items, nil
}

// UpdateDocument replaces a document's body (and optionally name and
// data_version), honoring input.ExpectedRevision via If-Match when set.
func (c *Client) UpdateDocument(ctx context.Context, owner domain.DocumentOwner, id uuid.UUID, input domain.DocumentUpdate) (domain.Document, error) {
	payload := documentUpdatePayload{
		Name:        input.Name,
		Body:        input.Body,
		DataVersion: input.DataVersion,
	}
	var doc domain.Document
	if err := c.doDocumentJSON(ctx, http.MethodPut, documentItemPath(owner, id), payload, input.ExpectedRevision, &doc); err != nil {
		return domain.Document{}, err
	}
	return doc, nil
}

// RenameDocument updates a document's name without re-sending its body,
// honoring input.ExpectedRevision via If-Match when set.
func (c *Client) RenameDocument(ctx context.Context, owner domain.DocumentOwner, id uuid.UUID, input domain.DocumentRename) (domain.DocumentMetadata, error) {
	payload := documentRenamePayload{Name: input.Name}
	var meta domain.DocumentMetadata
	if err := c.doDocumentJSON(ctx, http.MethodPost, documentItemPath(owner, id)+"/rename", payload, input.ExpectedRevision, &meta); err != nil {
		return domain.DocumentMetadata{}, err
	}
	return meta, nil
}

// DeleteDocument removes one project document owned by owner.
func (c *Client) DeleteDocument(ctx context.Context, owner domain.DocumentOwner, id uuid.UUID) error {
	return c.doDocumentJSON(ctx, http.MethodDelete, documentItemPath(owner, id), nil, nil, nil)
}

func documentOwnerPath(owner domain.DocumentOwner) string {
	return "/documents/" + url.PathEscape(string(owner.Type)) + "/" + url.PathEscape(owner.ID)
}

func documentItemPath(owner domain.DocumentOwner, id uuid.UUID) string {
	return documentOwnerPath(owner) + "/" + id.String()
}

func (c *Client) doDocumentJSON(ctx context.Context, method, path string, reqBody any, expectedRevision *int64, dst any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("encoding document request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://marasi"+path, bodyReader)
	if err != nil {
		return fmt.Errorf("creating document request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if expectedRevision != nil {
		req.Header.Set("If-Match", `"`+strconv.FormatInt(*expectedRevision, 10)+`"`)
	}

	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return decodeDocumentAPIError(res)
	}
	if dst == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(dst); err != nil {
		return fmt.Errorf("decoding document response: %w", err)
	}
	return nil
}

func decodeDocumentAPIError(res *http.Response) error {
	apiErr := &DocumentAPIError{StatusCode: res.StatusCode}
	body, err := io.ReadAll(io.LimitReader(res.Body, documentErrorBodyMaxBytes))
	if err != nil || len(body) == 0 {
		return apiErr
	}
	var payload struct {
		Error    string `json:"error"`
		Message  string `json:"message"`
		Revision int64  `json:"revision"`
	}
	if json.Unmarshal(body, &payload) == nil {
		apiErr.Code = payload.Error
		apiErr.Message = payload.Message
		apiErr.Revision = payload.Revision
	}
	return apiErr
}
