package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// DocumentAttachmentContent holds the raw bytes and response metadata returned
// by a document attachment content download.
type DocumentAttachmentContent struct {
	Filename string
	MimeType string
	Data     []byte
}

// ListDocumentAttachments lists attachment metadata for one document owned by owner.
func (c *Client) ListDocumentAttachments(ctx context.Context, owner domain.DocumentOwner, documentID uuid.UUID) ([]domain.DocumentAttachmentMetadata, error) {
	var payload documentAttachmentListResponse
	if err := c.doDocumentJSON(ctx, http.MethodGet, documentAttachmentsPath(owner, documentID), nil, nil, &payload); err != nil {
		return nil, err
	}
	if payload.Items == nil {
		return []domain.DocumentAttachmentMetadata{}, nil
	}
	return payload.Items, nil
}

// UploadDocumentAttachment uploads raw binary bytes as an immutable attachment
// on documentID owned by owner.
func (c *Client) UploadDocumentAttachment(ctx context.Context, owner domain.DocumentOwner, documentID uuid.UUID, input domain.DocumentAttachmentCreate) (domain.DocumentAttachmentMetadata, error) {
	query := url.Values{}
	if input.Filename != "" {
		query.Set("filename", input.Filename)
	}
	endpoint := "http://marasi" + documentAttachmentsPath(owner, documentID)
	if encoded := query.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(input.Data))
	if err != nil {
		return domain.DocumentAttachmentMetadata{}, fmt.Errorf("creating document attachment upload request: %w", err)
	}
	if input.MimeType != "" {
		req.Header.Set("Content-Type", input.MimeType)
	}

	res, err := c.Do(req)
	if err != nil {
		return domain.DocumentAttachmentMetadata{}, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return domain.DocumentAttachmentMetadata{}, decodeDocumentAPIError(res)
	}
	var meta domain.DocumentAttachmentMetadata
	if err := json.NewDecoder(res.Body).Decode(&meta); err != nil {
		return domain.DocumentAttachmentMetadata{}, fmt.Errorf("decoding document attachment response: %w", err)
	}
	return meta, nil
}

// GetDocumentAttachment fetches metadata for one attachment owned by owner.
func (c *Client) GetDocumentAttachment(ctx context.Context, owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (domain.DocumentAttachmentMetadata, error) {
	var meta domain.DocumentAttachmentMetadata
	if err := c.doDocumentJSON(ctx, http.MethodGet, documentAttachmentItemPath(owner, documentID, attachmentID), nil, nil, &meta); err != nil {
		return domain.DocumentAttachmentMetadata{}, err
	}
	return meta, nil
}

// DownloadDocumentAttachment downloads the raw bytes and response headers for
// one attachment owned by owner.
func (c *Client) DownloadDocumentAttachment(ctx context.Context, owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) (DocumentAttachmentContent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://marasi"+documentAttachmentItemPath(owner, documentID, attachmentID)+"/content", nil)
	if err != nil {
		return DocumentAttachmentContent{}, fmt.Errorf("creating document attachment download request: %w", err)
	}
	res, err := c.Do(req)
	if err != nil {
		return DocumentAttachmentContent{}, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return DocumentAttachmentContent{}, decodeDocumentAPIError(res)
	}
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return DocumentAttachmentContent{}, fmt.Errorf("reading document attachment content: %w", err)
	}
	var filename string
	if disposition := res.Header.Get("Content-Disposition"); disposition != "" {
		if _, params, err := mime.ParseMediaType(disposition); err == nil {
			filename = params["filename"]
		}
	}
	return DocumentAttachmentContent{
		Filename: filename,
		MimeType: res.Header.Get("Content-Type"),
		Data:     data,
	}, nil
}

// DeleteDocumentAttachment removes one attachment from documentID owned by owner.
func (c *Client) DeleteDocumentAttachment(ctx context.Context, owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) error {
	return c.doDocumentJSON(ctx, http.MethodDelete, documentAttachmentItemPath(owner, documentID, attachmentID), nil, nil, nil)
}

func documentAttachmentsPath(owner domain.DocumentOwner, documentID uuid.UUID) string {
	return documentItemPath(owner, documentID) + "/attachments"
}

func documentAttachmentItemPath(owner domain.DocumentOwner, documentID, attachmentID uuid.UUID) string {
	return documentAttachmentsPath(owner, documentID) + "/" + attachmentID.String()
}
