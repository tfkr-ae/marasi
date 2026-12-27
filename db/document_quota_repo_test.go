package db

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func jsonStringOfBytes(n int) json.RawMessage {
	if n < 2 {
		panic("jsonStringOfBytes requires n >= 2")
	}
	return json.RawMessage(`"` + strings.Repeat("a", n-2) + `"`)
}

func TestDocumentQuotaEnforcement(t *testing.T) {
	t.Parallel()

	t.Run("should enforce single-item MaxBodyBytes and MaxAttachmentBytes from limits", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
		limits := domain.DocumentLimits{
			MaxBodyBytes:       32,
			MaxAttachmentBytes: 16,
		}

		if _, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind:   "drawing",
			Name:   "Too Big",
			Body:   jsonStringOfBytes(33),
			Limits: limits,
		}); !errors.Is(err, domain.ErrDocumentTooLarge) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentTooLarge, err)
		}

		doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind:   "drawing",
			Name:   "Exact Body",
			Body:   jsonStringOfBytes(32),
			Limits: limits,
		})
		if err != nil {
			t.Fatalf("creating exact-limit document: %v", err)
		}

		if _, err := repo.UpdateDocument(owner, doc.ID, domain.DocumentUpdate{
			Body:   jsonStringOfBytes(33),
			Limits: limits,
		}); !errors.Is(err, domain.ErrDocumentTooLarge) {
			t.Fatalf("wanted: %v on update\ngot: %v", domain.ErrDocumentTooLarge, err)
		}

		if _, err := repo.CreateDocumentAttachment(owner, doc.ID, domain.DocumentAttachmentCreate{
			Filename: "big.bin",
			Data:     bytes.Repeat([]byte("x"), 17),
			Limits:   limits,
		}); !errors.Is(err, domain.ErrDocumentAttachmentTooLarge) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentAttachmentTooLarge, err)
		}

		if _, err := repo.CreateDocumentAttachment(owner, doc.ID, domain.DocumentAttachmentCreate{
			Filename: "exact.bin",
			Data:     bytes.Repeat([]byte("x"), 16),
			Limits:   limits,
		}); err != nil {
			t.Fatalf("creating exact-limit attachment: %v", err)
		}
	})

	t.Run("should enforce combined body and attachment byte quota per extension owner and free bytes on delete", func(t *testing.T) {
		repo := setupTestDB(t)
		extA := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		extB := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		limits := domain.DocumentLimits{
			MaxBodyBytes:        100,
			MaxAttachmentBytes:  100,
			ExtensionQuotaBytes: 100,
			ExtensionMaxCount:   10,
		}

		// 60-byte body succeeds (60/100)
		doc1, err := repo.CreateDocument(extA, domain.DocumentCreate{
			Kind:   "note",
			Name:   "Doc 1",
			Body:   jsonStringOfBytes(60),
			Limits: limits,
		})
		if err != nil {
			t.Fatalf("creating doc1: %v", err)
		}

		// 41-byte attachment exceeds remaining 40 bytes -> ErrDocumentQuotaExceeded
		if _, err := repo.CreateDocumentAttachment(extA, doc1.ID, domain.DocumentAttachmentCreate{
			Filename: "over.bin",
			Data:     bytes.Repeat([]byte("a"), 41),
			Limits:   limits,
		}); !errors.Is(err, domain.ErrDocumentQuotaExceeded) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentQuotaExceeded, err)
		}

		// 40-byte attachment succeeds (100/100)
		att1, err := repo.CreateDocumentAttachment(extA, doc1.ID, domain.DocumentAttachmentCreate{
			Filename: "fit.bin",
			Data:     bytes.Repeat([]byte("a"), 40),
			Limits:   limits,
		})
		if err != nil {
			t.Fatalf("creating att1: %v", err)
		}

		// Another 10-byte document for extA exceeds quota (110/100)
		if _, err := repo.CreateDocument(extA, domain.DocumentCreate{
			Kind:   "note",
			Name:   "Over Quota",
			Body:   jsonStringOfBytes(10),
			Limits: limits,
		}); !errors.Is(err, domain.ErrDocumentQuotaExceeded) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentQuotaExceeded, err)
		}

		// extB has its own independent 100-byte quota
		if _, err := repo.CreateDocument(extB, domain.DocumentCreate{
			Kind:   "note",
			Name:   "Ext B Doc",
			Body:   jsonStringOfBytes(100),
			Limits: limits,
		}); err != nil {
			t.Fatalf("creating extB doc within its own quota: %v", err)
		}

		// Deleting att1 immediately frees 40 bytes (60/100)
		if _, err := repo.DeleteDocumentAttachment(extA, doc1.ID, att1.ID); err != nil {
			t.Fatalf("deleting att1: %v", err)
		}

		// Uploading another 40-byte attachment succeeds immediately (100/100)
		if _, err := repo.CreateDocumentAttachment(extA, doc1.ID, domain.DocumentAttachmentCreate{
			Filename: "fit2.bin",
			Data:     bytes.Repeat([]byte("b"), 40),
			Limits:   limits,
		}); err != nil {
			t.Fatalf("creating replacement attachment after delete: %v", err)
		}

		// Deleting doc1 cascades its attachment and frees all 100 bytes immediately (0/100)
		if _, err := repo.DeleteDocument(extA, doc1.ID); err != nil {
			t.Fatalf("deleting doc1: %v", err)
		}

		// A fresh 100-byte document now fits immediately
		if _, err := repo.CreateDocument(extA, domain.DocumentCreate{
			Kind:   "note",
			Name:   "Fresh Full",
			Body:   jsonStringOfBytes(100),
			Limits: limits,
		}); err != nil {
			t.Fatalf("creating fresh document after cascade delete: %v", err)
		}
	})

	t.Run("should compute update quota using delta and check ownership and revision before quota", func(t *testing.T) {
		repo := setupTestDB(t)
		extA := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		extB := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		limits := domain.DocumentLimits{
			MaxBodyBytes:        100,
			MaxAttachmentBytes:  100,
			ExtensionQuotaBytes: 100,
			ExtensionMaxCount:   10,
		}

		doc, err := repo.CreateDocument(extA, domain.DocumentCreate{
			Kind:   "drawing",
			Name:   "Near Quota",
			Body:   jsonStringOfBytes(70),
			Limits: limits,
		})
		if err != nil {
			t.Fatalf("creating doc: %v", err)
		}
		if _, err := repo.CreateDocumentAttachment(extA, doc.ID, domain.DocumentAttachmentCreate{
			Filename: "img.bin",
			Data:     bytes.Repeat([]byte("z"), 25),
			Limits:   limits,
		}); err != nil {
			t.Fatalf("creating attachment: %v", err)
		}
		// Usage is now 70 + 25 = 95 / 100.

		// Updating body from 70 -> 75 bytes: delta = 95 - 70 + 75 = 100 <= 100 -> succeeds!
		updated, err := repo.UpdateDocument(extA, doc.ID, domain.DocumentUpdate{
			Body:   jsonStringOfBytes(75),
			Limits: limits,
		})
		if err != nil {
			t.Fatalf("wanted: delta update to 75 bytes to succeed\ngot: %v", err)
		}
		if updated.Revision != 2 || updated.BodySize != 75 {
			t.Fatalf("wanted: revision=2 body_size=75\ngot: %+v", updated)
		}

		// Updating body from 75 -> 76 bytes: delta = 100 - 75 + 76 = 101 > 100 -> ErrDocumentQuotaExceeded
		if _, err := repo.UpdateDocument(extA, doc.ID, domain.DocumentUpdate{
			Body:   jsonStringOfBytes(76),
			Limits: limits,
		}); !errors.Is(err, domain.ErrDocumentQuotaExceeded) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentQuotaExceeded, err)
		}

		// Stale revision check takes precedence over quota refusal
		staleRev := int64(1)
		var conflict *domain.DocumentRevisionConflictError
		if _, err := repo.UpdateDocument(extA, doc.ID, domain.DocumentUpdate{
			Body:             jsonStringOfBytes(76),
			ExpectedRevision: &staleRev,
			Limits:           limits,
		}); !errors.As(err, &conflict) || conflict.CurrentRevision != 2 {
			t.Fatalf("wanted: DocumentRevisionConflictError(2)\ngot: %v", err)
		}

		// Cross-owner update returns ErrDocumentNotFound even when body would exceed quota
		if _, err := repo.UpdateDocument(extB, doc.ID, domain.DocumentUpdate{
			Body:   jsonStringOfBytes(76),
			Limits: limits,
		}); !errors.Is(err, domain.ErrDocumentNotFound) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentNotFound, err)
		}

		// Shrinking body from 75 -> 20 bytes frees 55 bytes immediately (45/100)
		shrunk, err := repo.UpdateDocument(extA, doc.ID, domain.DocumentUpdate{
			Body:   jsonStringOfBytes(20),
			Limits: limits,
		})
		if err != nil {
			t.Fatalf("shrinking doc: %v", err)
		}
		if shrunk.BodySize != 20 {
			t.Fatalf("wanted: body_size=20\ngot: %d", shrunk.BodySize)
		}
		if _, err := repo.CreateDocument(extA, domain.DocumentCreate{
			Kind:   "drawing",
			Name:   "Uses Freed Space",
			Body:   jsonStringOfBytes(55),
			Limits: limits,
		}); err != nil {
			t.Fatalf("creating doc in space freed by shrink: %v", err)
		}
	})

	t.Run("should enforce extension_max_count per extension owner and free count on delete", func(t *testing.T) {
		repo := setupTestDB(t)
		extA := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		extB := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		client := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
		limits := domain.DocumentLimits{
			ExtensionQuotaBytes: 10 << 20,
			ExtensionMaxCount:   2,
		}

		doc1, err := repo.CreateDocument(extA, domain.DocumentCreate{Kind: "k", Name: "1", Body: json.RawMessage(`{}`), Limits: limits})
		if err != nil {
			t.Fatalf("creating doc1: %v", err)
		}
		if _, err := repo.CreateDocument(extA, domain.DocumentCreate{Kind: "k", Name: "2", Body: json.RawMessage(`{}`), Limits: limits}); err != nil {
			t.Fatalf("creating doc2: %v", err)
		}

		// Attachments do not consume document count and succeed even when doc count is at limit
		if _, err := repo.CreateDocumentAttachment(extA, doc1.ID, domain.DocumentAttachmentCreate{
			Filename: "a.bin",
			Data:     []byte("ok"),
			Limits:   limits,
		}); err != nil {
			t.Fatalf("uploading attachment at doc count limit: %v", err)
		}

		// 3rd document for extA fails with ErrDocumentQuotaExceeded
		if _, err := repo.CreateDocument(extA, domain.DocumentCreate{Kind: "k", Name: "3", Body: json.RawMessage(`{}`), Limits: limits}); !errors.Is(err, domain.ErrDocumentQuotaExceeded) {
			t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentQuotaExceeded, err)
		}

		// extB is unaffected
		if _, err := repo.CreateDocument(extB, domain.DocumentCreate{Kind: "k", Name: "b1", Body: json.RawMessage(`{}`), Limits: limits}); err != nil {
			t.Fatalf("creating extB doc: %v", err)
		}

		// client is unaffected by extension_max_count
		for i := range 4 {
			if _, err := repo.CreateDocument(client, domain.DocumentCreate{Kind: "k", Name: fmt.Sprintf("c%d", i), Body: json.RawMessage(`{}`), Limits: limits}); err != nil {
				t.Fatalf("creating client doc %d: %v", i, err)
			}
		}

		// Deleting doc1 immediately frees a document slot for extA
		if _, err := repo.DeleteDocument(extA, doc1.ID); err != nil {
			t.Fatalf("deleting doc1: %v", err)
		}
		if _, err := repo.CreateDocument(extA, domain.DocumentCreate{Kind: "k", Name: "3-after-delete", Body: json.RawMessage(`{}`), Limits: limits}); err != nil {
			t.Fatalf("creating doc after delete: %v", err)
		}
	})

	t.Run("should keep client owners uncapped by default and enforce client_quota_bytes when positive", func(t *testing.T) {
		repo := setupTestDB(t)
		clientA := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "app-a"}
		clientB := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "app-b"}

		// Default ClientQuotaBytes == 0 is uncapped even if ExtensionQuotaBytes is tiny
		uncappedLimits := domain.DocumentLimits{
			MaxBodyBytes:        100,
			ExtensionQuotaBytes: 10,
			ClientQuotaBytes:    0,
		}
		for i := range 3 {
			if _, err := repo.CreateDocument(clientA, domain.DocumentCreate{
				Kind:   "drawing",
				Name:   fmt.Sprintf("D%d", i),
				Body:   jsonStringOfBytes(50),
				Limits: uncappedLimits,
			}); err != nil {
				t.Fatalf("creating uncapped client doc %d: %v", i, err)
			}
		}

		// Enforced when ClientQuotaBytes > 0 (clientB has 0 bytes so far)
		cappedLimits := domain.DocumentLimits{
			MaxBodyBytes:       100,
			MaxAttachmentBytes: 100,
			ClientQuotaBytes:   80,
		}
		docB, err := repo.CreateDocument(clientB, domain.DocumentCreate{
			Kind:   "drawing",
			Name:   "B1",
			Body:   jsonStringOfBytes(50),
			Limits: cappedLimits,
		})
		if err != nil {
			t.Fatalf("creating clientB doc: %v", err)
		}
		if _, err := repo.CreateDocumentAttachment(clientB, docB.ID, domain.DocumentAttachmentCreate{
			Filename: "too-big-for-quota.bin",
			Data:     bytes.Repeat([]byte("q"), 31),
			Limits:   cappedLimits,
		}); !errors.Is(err, domain.ErrDocumentQuotaExceeded) {
			t.Fatalf("wanted: %v for clientB attachment\ngot: %v", domain.ErrDocumentQuotaExceeded, err)
		}
		if _, err := repo.CreateDocumentAttachment(clientB, docB.ID, domain.DocumentAttachmentCreate{
			Filename: "fits.bin",
			Data:     bytes.Repeat([]byte("q"), 30),
			Limits:   cappedLimits,
		}); err != nil {
			t.Fatalf("creating exact-quota clientB attachment: %v", err)
		}
	})
}

func TestDocumentConcurrentQuotaWrites(t *testing.T) {
	t.Parallel()

	t.Run("should serialize concurrent creates against extension_quota_bytes", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		limits := domain.DocumentLimits{
			MaxBodyBytes:        100,
			ExtensionQuotaBytes: 100,
			ExtensionMaxCount:   100,
		}

		const workers = 16
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				<-start
				_, err := repo.CreateDocument(owner, domain.DocumentCreate{
					Kind:   "note",
					Name:   fmt.Sprintf("N%d", n),
					Body:   jsonStringOfBytes(30), // 3 * 30 = 90 <= 100, 4 * 30 = 120 > 100
					Limits: limits,
				})
				errs <- err
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)

		var wins, quotaErrs int
		for err := range errs {
			switch {
			case err == nil:
				wins++
			case errors.Is(err, domain.ErrDocumentQuotaExceeded):
				quotaErrs++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if wins != 3 || quotaErrs != workers-3 {
			t.Fatalf("wanted: 3 wins and %d quota errors\ngot: %d wins and %d quota errors", workers-3, wins, quotaErrs)
		}
	})

	t.Run("should serialize concurrent creates against extension_max_count", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		limits := domain.DocumentLimits{
			ExtensionQuotaBytes: 10 << 20,
			ExtensionMaxCount:   4,
		}

		const workers = 16
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				<-start
				_, err := repo.CreateDocument(owner, domain.DocumentCreate{
					Kind:   "note",
					Name:   fmt.Sprintf("N%d", n),
					Body:   json.RawMessage(`{}`),
					Limits: limits,
				})
				errs <- err
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)

		var wins, quotaErrs int
		for err := range errs {
			switch {
			case err == nil:
				wins++
			case errors.Is(err, domain.ErrDocumentQuotaExceeded):
				quotaErrs++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if wins != 4 || quotaErrs != workers-4 {
			t.Fatalf("wanted: 4 wins and %d quota errors\ngot: %d wins and %d quota errors", workers-4, wins, quotaErrs)
		}
	})

	t.Run("should serialize concurrent attachment uploads against extension_quota_bytes", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		limits := domain.DocumentLimits{
			MaxBodyBytes:        100,
			MaxAttachmentBytes:  100,
			ExtensionQuotaBytes: 100,
			ExtensionMaxCount:   10,
		}

		// 10-byte body leaves 90 bytes for attachments -> exactly 3 x 30-byte attachments fit
		doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind:   "drawing",
			Name:   "Canvas",
			Body:   jsonStringOfBytes(10),
			Limits: limits,
		})
		if err != nil {
			t.Fatalf("creating doc: %v", err)
		}

		const workers = 14
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				<-start
				_, err := repo.CreateDocumentAttachment(owner, doc.ID, domain.DocumentAttachmentCreate{
					Filename: fmt.Sprintf("img-%d.bin", n),
					Data:     bytes.Repeat([]byte("a"), 30),
					Limits:   limits,
				})
				errs <- err
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)

		var wins, quotaErrs int
		for err := range errs {
			switch {
			case err == nil:
				wins++
			case errors.Is(err, domain.ErrDocumentQuotaExceeded):
				quotaErrs++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if wins != 3 || quotaErrs != workers-3 {
			t.Fatalf("wanted: 3 wins and %d quota errors\ngot: %d wins and %d quota errors", workers-3, wins, quotaErrs)
		}
	})

	t.Run("should serialize concurrent body growth updates against extension_quota_bytes", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
		limits := domain.DocumentLimits{
			MaxBodyBytes:        100,
			ExtensionQuotaBytes: 100,
			ExtensionMaxCount:   20,
		}

		// Create 6 documents of 10 bytes each (total = 60 bytes, remaining = 40 bytes).
		// Each concurrent worker tries to grow its own document from 10 -> 30 bytes (+20 delta).
		// Exactly 2 workers should succeed (60 + 20 + 20 = 100), and 4 should fail with ErrDocumentQuotaExceeded.
		const workers = 6
		docs := make([]domain.Document, workers)
		for i := range workers {
			doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
				Kind:   "note",
				Name:   fmt.Sprintf("D%d", i),
				Body:   jsonStringOfBytes(10),
				Limits: limits,
			})
			if err != nil {
				t.Fatalf("creating doc %d: %v", i, err)
			}
			docs[i] = doc
		}

		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(doc domain.Document) {
				defer wg.Done()
				<-start
				_, err := repo.UpdateDocument(owner, doc.ID, domain.DocumentUpdate{
					Body:   jsonStringOfBytes(30),
					Limits: limits,
				})
				errs <- err
			}(docs[i])
		}
		close(start)
		wg.Wait()
		close(errs)

		var wins, quotaErrs int
		for err := range errs {
			switch {
			case err == nil:
				wins++
			case errors.Is(err, domain.ErrDocumentQuotaExceeded):
				quotaErrs++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if wins != 2 || quotaErrs != workers-2 {
			t.Fatalf("wanted: 2 wins and %d quota errors\ngot: %d wins and %d quota errors", workers-2, wins, quotaErrs)
		}
	})
}
