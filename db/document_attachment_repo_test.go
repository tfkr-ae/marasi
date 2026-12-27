package db

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

func TestDocumentAttachmentPersistenceAcrossReopen(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "project.marasi")
	repo := openTestProjectFile(t, path)

	owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
	docA, err := repo.CreateDocument(owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Canvas A",
		Body: json.RawMessage(`{"v":1}`),
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating docA: %v", err)
	}
	docB, err := repo.CreateDocument(owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Canvas B",
		Body: json.RawMessage(`{"v":1}`),
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating docB: %v", err)
	}

	rawBinary := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0xfe, 0xff}
	att1, err := repo.CreateDocumentAttachment(owner, docA.ID, domain.DocumentAttachmentCreate{
		Filename: "shot.png",
		MimeType: "image/png",
		Data:     rawBinary,
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating att1: %v", err)
	}
	if att1.OwnerType != owner.Type || att1.OwnerID != owner.ID || att1.Kind != "drawing" {
		repo.Close()
		t.Fatalf("\nwanted:\nowner=%s/%s kind=drawing\ngot:\nowner=%s/%s kind=%s", owner.Type, owner.ID, att1.OwnerType, att1.OwnerID, att1.Kind)
	}

	att2, err := repo.CreateDocumentAttachment(owner, docA.ID, domain.DocumentAttachmentCreate{
		Filename: "empty.bin",
		Data:     nil,
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating att2: %v", err)
	}
	if att2.MimeType != domain.DefaultDocumentAttachmentMimeType || att2.Size != 0 {
		repo.Close()
		t.Fatalf("\nwanted:\nmime_type=%q size=0\ngot:\nmime_type=%q size=%d", domain.DefaultDocumentAttachmentMimeType, att2.MimeType, att2.Size)
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("closing project: %v", err)
	}

	reopened := openTestProjectFile(t, path)

	// Parent document revision unchanged, attachment_count == 2
	gotDoc, err := reopened.GetDocument(owner, docA.ID)
	if err != nil {
		reopened.Close()
		t.Fatalf("getting docA after reopen: %v", err)
	}
	if gotDoc.Revision != 1 || !gotDoc.UpdatedAt.Equal(docA.UpdatedAt) || gotDoc.AttachmentCount != 2 {
		reopened.Close()
		t.Fatalf("wanted: revision=1 updated_at=%s attachment_count=2\ngot: revision=%d updated_at=%s attachment_count=%d",
			docA.UpdatedAt, gotDoc.Revision, gotDoc.UpdatedAt, gotDoc.AttachmentCount)
	}

	// List, metadata, and raw bytes survive reopen
	listed, err := reopened.ListDocumentAttachments(owner, docA.ID)
	if err != nil {
		reopened.Close()
		t.Fatalf("listing attachments after reopen: %v", err)
	}
	if len(listed) != 2 || listed[0].ID != att1.ID || listed[1].ID != att2.ID {
		reopened.Close()
		t.Fatalf("wanted: [%s, %s]\ngot: %+v", att1.ID, att2.ID, listed)
	}

	gotAtt1, err := reopened.GetDocumentAttachment(owner, docA.ID, att1.ID)
	if err != nil {
		reopened.Close()
		t.Fatalf("getting att1 after reopen: %v", err)
	}
	if !bytes.Equal(gotAtt1.Data, rawBinary) || gotAtt1.Filename != "shot.png" ||
		gotAtt1.MimeType != "image/png" || gotAtt1.Size != int64(len(rawBinary)) ||
		!gotAtt1.CreatedAt.Equal(att1.CreatedAt) {
		reopened.Close()
		t.Fatalf("\nwanted:\nfilename=shot.png mime_type=image/png size=%d created_at=%s data=%x\ngot:\nfilename=%s mime_type=%s size=%d created_at=%s data=%x",
			len(rawBinary), att1.CreatedAt, rawBinary, gotAtt1.Filename, gotAtt1.MimeType, gotAtt1.Size, gotAtt1.CreatedAt, gotAtt1.Data)
	}

	gotAtt2, err := reopened.GetDocumentAttachment(owner, docA.ID, att2.ID)
	if err != nil {
		reopened.Close()
		t.Fatalf("getting att2 after reopen: %v", err)
	}
	if len(gotAtt2.Data) != 0 || gotAtt2.Size != 0 {
		reopened.Close()
		t.Fatalf("\nwanted:\nlen(data)=0 size=0\ngot:\nlen(data)=%d size=%d", len(gotAtt2.Data), gotAtt2.Size)
	}

	// Cross-owner and mismatched document_id SQL enforcement
	otherOwner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "other-app"}
	if _, err := reopened.ListDocumentAttachments(otherOwner, docA.ID); !errors.Is(err, domain.ErrDocumentNotFound) {
		reopened.Close()
		t.Fatalf("wanted: %v on cross-owner list\ngot: %v", domain.ErrDocumentNotFound, err)
	}
	if _, err := reopened.GetDocumentAttachmentMetadata(otherOwner, docA.ID, att1.ID); !errors.Is(err, domain.ErrDocumentAttachmentNotFound) {
		reopened.Close()
		t.Fatalf("wanted: %v on cross-owner metadata\ngot: %v", domain.ErrDocumentAttachmentNotFound, err)
	}
	if _, err := reopened.GetDocumentAttachment(owner, docB.ID, att1.ID); !errors.Is(err, domain.ErrDocumentAttachmentNotFound) {
		reopened.Close()
		t.Fatalf("wanted: %v on mismatched doc\ngot: %v", domain.ErrDocumentAttachmentNotFound, err)
	}
	if _, err := reopened.DeleteDocumentAttachment(owner, docB.ID, att1.ID); !errors.Is(err, domain.ErrDocumentAttachmentNotFound) {
		reopened.Close()
		t.Fatalf("wanted: %v on mismatched doc delete\ngot: %v", domain.ErrDocumentAttachmentNotFound, err)
	}

	// Verify created_at stored in fixed-width sortable UTC RFC3339Nano format
	var rawCreated string
	if err := reopened.reader.QueryRow(`SELECT CAST(created_at AS TEXT) FROM document_attachments WHERE id = ?`, att1.ID.String()).Scan(&rawCreated); err != nil {
		reopened.Close()
		t.Fatalf("reading raw attachment timestamp: %v", err)
	}
	if len(rawCreated) != len(documentTimeLayout) {
		reopened.Close()
		t.Fatalf("wanted: fixed-width %d-byte timestamp\ngot: %q (len %d)", len(documentTimeLayout), rawCreated, len(rawCreated))
	}
	if parsed, err := time.Parse(documentTimeLayout, rawCreated); err != nil || parsed.Format(documentTimeLayout) != rawCreated {
		reopened.Close()
		t.Fatalf("wanted: timestamp matching %s\ngot: %q (err=%v)", documentTimeLayout, rawCreated, err)
	}

	// Delete one attachment, close, reopen, verify deletion persisted and revision stayed 1
	deleted, err := reopened.DeleteDocumentAttachment(owner, docA.ID, att1.ID)
	if err != nil {
		reopened.Close()
		t.Fatalf("deleting att1: %v", err)
	}
	if deleted.ID != att1.ID || deleted.DocumentID != docA.ID || deleted.Kind != "drawing" {
		reopened.Close()
		t.Fatalf("\nwanted:\nid=%s document_id=%s kind=drawing\ngot:\nid=%s document_id=%s kind=%s", att1.ID, docA.ID, deleted.ID, deleted.DocumentID, deleted.Kind)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("closing reopened project: %v", err)
	}

	finalRepo := openTestProjectFile(t, path)
	defer finalRepo.Close()

	gotDocAfter, err := finalRepo.GetDocument(owner, docA.ID)
	if err != nil {
		t.Fatalf("getting docA after delete reopen: %v", err)
	}
	if gotDocAfter.Revision != 1 || gotDocAfter.AttachmentCount != 1 {
		t.Fatalf("wanted: revision=1 attachment_count=1\ngot: revision=%d attachment_count=%d", gotDocAfter.Revision, gotDocAfter.AttachmentCount)
	}
	if _, err := finalRepo.GetDocumentAttachment(owner, docA.ID, att1.ID); !errors.Is(err, domain.ErrDocumentAttachmentNotFound) {
		t.Fatalf("wanted: %v for deleted attachment after reopen\ngot: %v", domain.ErrDocumentAttachmentNotFound, err)
	}
}

func TestDocumentAttachmentCascadeDeleteAcrossReopen(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cascade.marasi")
	repo := openTestProjectFile(t, path)

	owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
	doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Cascade Reopen",
		Body: json.RawMessage(`{}`),
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating doc: %v", err)
	}
	att1, err := repo.CreateDocumentAttachment(owner, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "one.png",
		MimeType: "image/png",
		Data:     []byte("one"),
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating att1: %v", err)
	}
	if _, err := repo.CreateDocumentAttachment(owner, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "two.png",
		MimeType: "image/png",
		Data:     []byte("two"),
	}); err != nil {
		repo.Close()
		t.Fatalf("creating att2: %v", err)
	}

	if _, err := repo.DeleteDocument(owner, doc.ID); err != nil {
		repo.Close()
		t.Fatalf("deleting parent document: %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatalf("closing project: %v", err)
	}

	reopened := openTestProjectFile(t, path)
	defer reopened.Close()

	var remaining int
	if err := reopened.reader.Get(&remaining, `SELECT count(*) FROM document_attachments WHERE document_id = ?`, doc.ID.String()); err != nil {
		t.Fatalf("counting attachments after reopen: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("wanted: 0 cascaded attachment rows after reopen\ngot: %d", remaining)
	}
	if _, err := reopened.ListDocumentAttachments(owner, doc.ID); !errors.Is(err, domain.ErrDocumentNotFound) {
		t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentNotFound, err)
	}
	if _, err := reopened.GetDocumentAttachment(owner, doc.ID, att1.ID); !errors.Is(err, domain.ErrDocumentAttachmentNotFound) {
		t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentAttachmentNotFound, err)
	}
}
