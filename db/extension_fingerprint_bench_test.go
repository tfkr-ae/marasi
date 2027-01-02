package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func openBenchRepo(tb testing.TB) *Repository {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "bench.marasi")
	conn, err := New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		tb.Fatalf("opening bench db: %v", err)
	}
	repo := NewProxyRepo(conn)
	tb.Cleanup(func() { repo.Close() })
	return repo
}

func seedRigWith24MBData(tb testing.TB, repo *Repository) (uuid.UUID, domain.DocumentOwner, uuid.UUID) {
	tb.Helper()

	rigID := uuid.Must(uuid.NewV7())
	owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: rigID.String()}
	limits := domain.DocumentLimits{
		MaxBodyBytes:        10 << 20,
		MaxAttachmentBytes:  10 << 20,
		ClientQuotaBytes:    100 << 20,
		ExtensionQuotaBytes: 100 << 20,
		ExtensionMaxCount:   1000,
	}

	// Create the small marasi.store document FIRST so its UUIDv7 sits at the
	// front of ORDER BY id ASC (worst case for sequential re-hashing).
	smallDoc, err := repo.CreateDocument(owner, domain.DocumentCreate{
		Kind:   "marasi.store",
		Name:   "state",
		Body:   json.RawMessage(`{"counter":0,"padding":"` + strings.Repeat("a", 900) + `"}`),
		Limits: limits,
	})
	if err != nil {
		tb.Fatalf("creating small doc: %v", err)
	}

	// 10 documents x 1 MiB = 10 MiB of JSON document bodies.
	largeBody := json.RawMessage(`{"blob":"` + strings.Repeat("x", (1<<20)-16) + `"}`)
	var docForAttachments uuid.UUID
	for i := range 10 {
		doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind:   "snapshot",
			Name:   fmt.Sprintf("large-%02d", i),
			Body:   largeBody,
			Limits: limits,
		})
		if err != nil {
			tb.Fatalf("creating large doc %d: %v", i, err)
		}
		if i == 0 {
			docForAttachments = doc.ID
		}
	}

	// 7 attachments x 2 MiB = 14 MiB of immutable binary attachments.
	attPayload := bytes.Repeat([]byte{0xAB}, 2<<20)
	for i := range 7 {
		if _, err := repo.CreateDocumentAttachment(owner, docForAttachments, domain.DocumentAttachmentCreate{
			Filename: fmt.Sprintf("capture-%02d.bin", i),
			MimeType: "application/octet-stream",
			Data:     attPayload,
			Limits:   limits,
		}); err != nil {
			tb.Fatalf("creating attachment %d: %v", i, err)
		}
	}

	return rigID, owner, smallDoc.ID
}

func TestComputeExtensionDataFingerprint_QueryPlan(t *testing.T) {
	t.Parallel()

	repo := openBenchRepo(t)
	rigID, _, _ := seedRigWith24MBData(t, repo)
	ownerID := rigID.String()

	assertPlans := func(phase string) {
		t.Helper()
		docPlan := queryPlan(t, repo, fingerprintDocsIndexedQuery, domain.DocumentOwnerExtension, ownerID)
		attPlan := queryPlan(t, repo, fingerprintAttsIndexedQuery, domain.DocumentOwnerExtension, ownerID)
		t.Logf("%s docs plan:\n%s", phase, docPlan)
		t.Logf("%s atts plan:\n%s", phase, attPlan)

		if !strings.Contains(docPlan, "COVERING INDEX idx_documents_owner_id") {
			t.Errorf("%s: documents fingerprint query plan =\n%s\nwant COVERING INDEX idx_documents_owner_id", phase, docPlan)
		}
		if strings.Contains(docPlan, "TEMP B-TREE") {
			t.Errorf("%s: documents fingerprint query plan uses temp B-tree:\n%s", phase, docPlan)
		}
		if !strings.Contains(attPlan, "SEARCH documents USING COVERING INDEX") {
			t.Errorf("%s: attachments fingerprint query plan =\n%s\nwant COVERING INDEX scan on documents", phase, attPlan)
		}
		if !strings.Contains(attPlan, "COVERING INDEX idx_document_attachments_fingerprint") {
			t.Errorf("%s: attachments fingerprint query plan =\n%s\nwant COVERING INDEX idx_document_attachments_fingerprint", phase, attPlan)
		}
		if strings.Contains(attPlan, "TEMP B-TREE") {
			t.Errorf("%s: attachments fingerprint query plan uses temp B-tree:\n%s", phase, attPlan)
		}
	}

	assertPlans("before ANALYZE")
	if _, err := repo.writer.Exec(`ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	assertPlans("after ANALYZE")
}

func TestMigration00058_DocumentFingerprintHashes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "v57.marasi")
	raw := openProjectAtVersion(t, path, 57)

	rigID := uuid.Must(uuid.NewV7())
	docID := uuid.Must(uuid.NewV7())
	attID := uuid.Must(uuid.NewV7())
	now := time.Now().UTC().Format(documentTimeLayout)
	docBody := []byte(`{"url":"https://example.test","items":[1,2,3]}`)
	attData := []byte("immutable-binary-payload-\x00\xff")

	if _, err := raw.Exec(
		`INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
		 VALUES (?, 'rig', ?, 'config', 'main', ?, ?, 1, 1, ?, ?)`,
		docID.String(), rigID.String(), string(docBody), len(docBody), now, now,
	); err != nil {
		raw.Close()
		t.Fatalf("inserting v57 document: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO document_attachments (id, document_id, filename, mime_type, data, size_bytes, created_at)
		 VALUES (?, ?, 'payload.bin', 'application/octet-stream', ?, ?, ?)`,
		attID.String(), docID.String(), attData, len(attData), now,
	); err != nil {
		raw.Close()
		t.Fatalf("inserting v57 attachment: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("closing v57 db: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn, err := New(path, logger)
	if err != nil {
		t.Fatalf("upgrading v57 to HEAD: %v", err)
	}
	defer conn.Close()
	assertHealthyUpgradedDB(t, conn, dir)

	// Verify backfilled digests match raw bytes.
	var storedDocHash, storedAttHash []byte
	if err := conn.Reader().Get(&storedDocHash, `SELECT body_sha256 FROM documents WHERE id = ?`, docID.String()); err != nil {
		t.Fatalf("reading backfilled body_sha256: %v", err)
	}
	wantDocHash := sha256.Sum256(docBody)
	if !bytes.Equal(storedDocHash, wantDocHash[:]) {
		t.Fatalf("\nwanted:\nbody_sha256=%x\ngot:\n%x", wantDocHash, storedDocHash)
	}
	if err := conn.Reader().Get(&storedAttHash, `SELECT data_sha256 FROM document_attachments WHERE id = ?`, attID.String()); err != nil {
		t.Fatalf("reading backfilled data_sha256: %v", err)
	}
	wantAttHash := sha256.Sum256(attData)
	if !bytes.Equal(storedAttHash, wantAttHash[:]) {
		t.Fatalf("\nwanted:\ndata_sha256=%x\ngot:\n%x", wantAttHash, storedAttHash)
	}

	repo := NewProxyRepo(conn)
	defer repo.Close()
	ctx := context.Background()
	fastFP, err := repo.ComputeExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("ComputeExtensionDataFingerprint: %v", err)
	}
	v2, v1, stale, err := repo.VerifyExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("VerifyExtensionDataFingerprint: %v", err)
	}
	if stale {
		t.Fatal("wanted hashesStale=false right after migration 00058 backfill")
	}
	if fastFP != v2 {
		t.Fatalf("\nwanted:\nfastFP == verified v2 (%s)\ngot:\n%s", v2, fastFP)
	}
	if v1 == "" || v1 == v2 {
		t.Fatalf("\nwanted:\ndistinct non-empty legacy v1 digest\ngot:\nv1=%q v2=%q", v1, v2)
	}

	// Verify migration 00058 is cleanly reversible (DownTo 57 and back Up).
	subFS, err := fs.Sub(embedMigrations, "migrations")
	if err != nil {
		t.Fatalf("creating migrations sub-fs: %v", err)
	}
	provider, err := newMigrationProvider(conn.Writer().DB, subFS)
	if err != nil {
		t.Fatalf("creating goose provider: %v", err)
	}
	if _, err := provider.DownTo(ctx, 57); err != nil {
		t.Fatalf("reverting migration 00058 down to 57: %v", err)
	}
	var idxCount int
	if err := conn.Writer().Get(&idxCount, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'index' AND name IN ('idx_documents_owner_id', 'idx_document_attachments_fingerprint')
	`); err != nil {
		t.Fatalf("checking dropped indexes: %v", err)
	}
	if idxCount != 0 {
		t.Fatalf("\nwanted:\n0 fingerprint indexes after down migration\ngot:\n%d", idxCount)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("re-applying migration 00058 up: %v", err)
	}
	reappliedFP, err := repo.ComputeExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("ComputeExtensionDataFingerprint after re-up: %v", err)
	}
	if reappliedFP != fastFP {
		t.Fatalf("\nwanted:\nidentical fingerprint %s after down+up\ngot:\n%s", fastFP, reappliedFP)
	}
}

func TestComputeExtensionDataFingerprint_ParityAndRepair(t *testing.T) {
	t.Parallel()

	repo := setupTestDB(t)
	ctx := context.Background()
	rigID := uuid.Must(uuid.NewV7())
	owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: rigID.String()}

	// Empty rig matches EmptyExtensionDataFingerprint across both fast and verified paths.
	emptyFast, err := repo.ComputeExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("empty ComputeExtensionDataFingerprint: %v", err)
	}
	emptyV2, emptyV1, emptyStale, err := repo.VerifyExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("empty VerifyExtensionDataFingerprint: %v", err)
	}
	if emptyFast != domain.EmptyExtensionDataFingerprint() || emptyV2 != emptyFast || emptyV1 != emptyFast || emptyStale {
		t.Fatalf("empty rig mismatch: fast=%s v2=%s v1=%s stale=%v", emptyFast, emptyV2, emptyV1, emptyStale)
	}

	// Create, update, rename, attach, delete: fast always equals verified v2.
	doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
		Kind: "state",
		Name: "s1",
		Body: json.RawMessage(`{"v":1}`),
	})
	if err != nil {
		t.Fatalf("CreateDocument: %v", err)
	}
	att, err := repo.CreateDocumentAttachment(owner, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "a.bin",
		MimeType: "application/octet-stream",
		Data:     []byte("initial-bytes"),
	})
	if err != nil {
		t.Fatalf("CreateDocumentAttachment: %v", err)
	}
	if _, err := repo.UpdateDocument(owner, doc.ID, domain.DocumentUpdate{Body: json.RawMessage(`{"v":2}`)}); err != nil {
		t.Fatalf("UpdateDocument: %v", err)
	}
	if _, err := repo.RenameDocument(owner, doc.ID, domain.DocumentRename{Name: "s1-renamed"}); err != nil {
		t.Fatalf("RenameDocument: %v", err)
	}

	assertParity := func(label string) string {
		t.Helper()
		fast, err := repo.ComputeExtensionDataFingerprint(ctx, rigID)
		if err != nil {
			t.Fatalf("%s fast: %v", label, err)
		}
		v2, _, stale, err := repo.VerifyExtensionDataFingerprint(ctx, rigID)
		if err != nil {
			t.Fatalf("%s verify: %v", label, err)
		}
		if stale {
			t.Fatalf("%s: wanted stale=false", label)
		}
		if fast != v2 {
			t.Fatalf("%s: fast=%s != verified=%s", label, fast, v2)
		}
		return fast
	}
	beforeTamper := assertParity("after normal mutations")

	// Simulate out-of-band SQLite tampering that leaves body_sha256 / data_sha256 unchanged.
	if _, err := repo.writer.Exec(`UPDATE documents SET body = '{"v":"evil"}' WHERE id = ?`, doc.ID.String()); err != nil {
		t.Fatalf("tampering doc body: %v", err)
	}
	v2AfterDocTamper, _, staleAfterDocTamper, err := repo.VerifyExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("verify after doc tamper: %v", err)
	}
	if !staleAfterDocTamper || v2AfterDocTamper == beforeTamper {
		t.Fatalf("wanted stale=true and changed v2 after doc tamper: stale=%v v2=%s before=%s", staleAfterDocTamper, v2AfterDocTamper, beforeTamper)
	}

	if _, err := repo.writer.Exec(`UPDATE document_attachments SET data = ? WHERE id = ?`, []byte("evil-bytes"), att.ID.String()); err != nil {
		t.Fatalf("tampering att data: %v", err)
	}
	v2AfterAttTamper, _, staleAfterAttTamper, err := repo.VerifyExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("verify after att tamper: %v", err)
	}
	if !staleAfterAttTamper || v2AfterAttTamper == v2AfterDocTamper {
		t.Fatalf("wanted stale=true and changed v2 after att tamper: stale=%v v2=%s prev=%s", staleAfterAttTamper, v2AfterAttTamper, v2AfterDocTamper)
	}

	// SyncExtensionDataFingerprint repairs both cached hashes so fast matches verified again.
	synced, err := repo.SyncExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("SyncExtensionDataFingerprint: %v", err)
	}
	if synced != v2AfterAttTamper {
		t.Fatalf("\nwanted:\nsynced=%s\ngot:\n%s", v2AfterAttTamper, synced)
	}
	assertParity("after sync repair")

	// NULL body_sha256 / data_sha256 (e.g. raw SQL insert) falls back cleanly inside ComputeExtensionDataFingerprint.
	if _, err := repo.writer.Exec(`UPDATE documents SET body_sha256 = NULL WHERE id = ?`, doc.ID.String()); err != nil {
		t.Fatalf("clearing body_sha256: %v", err)
	}
	fallbackDocFP, err := repo.ComputeExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("ComputeExtensionDataFingerprint with NULL body_sha256: %v", err)
	}
	if fallbackDocFP != synced {
		t.Fatalf("\nwanted:\nfallback=%s\ngot:\n%s", synced, fallbackDocFP)
	}
	if _, err := repo.SyncExtensionDataFingerprint(ctx, rigID); err != nil {
		t.Fatalf("re-sync: %v", err)
	}
	if _, err := repo.writer.Exec(`UPDATE document_attachments SET data_sha256 = NULL WHERE id = ?`, att.ID.String()); err != nil {
		t.Fatalf("clearing data_sha256: %v", err)
	}
	fallbackAttFP, err := repo.ComputeExtensionDataFingerprint(ctx, rigID)
	if err != nil {
		t.Fatalf("ComputeExtensionDataFingerprint with NULL data_sha256: %v", err)
	}
	if fallbackAttFP != synced {
		t.Fatalf("\nwanted:\nfallback=%s\ngot:\n%s", synced, fallbackAttFP)
	}
}

func BenchmarkComputeExtensionDataFingerprint_24MB(b *testing.B) {
	repo := openBenchRepo(b)
	rigID, _, _ := seedRigWith24MBData(b, repo)
	ctx := context.Background()

	// Warm SQLite page cache once before measuring.
	if _, err := repo.ComputeExtensionDataFingerprint(ctx, rigID); err != nil {
		b.Fatalf("warmup ComputeExtensionDataFingerprint: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := repo.ComputeExtensionDataFingerprint(ctx, rigID); err != nil {
			b.Fatalf("ComputeExtensionDataFingerprint: %v", err)
		}
	}
}

func BenchmarkUpdateSmallDocAndFingerprint_24MB(b *testing.B) {
	repo := openBenchRepo(b)
	rigID, owner, smallDocID := seedRigWith24MBData(b, repo)
	ctx := context.Background()
	limits := domain.DocumentLimits{
		MaxBodyBytes:        10 << 20,
		MaxAttachmentBytes:  10 << 20,
		ClientQuotaBytes:    100 << 20,
		ExtensionQuotaBytes: 100 << 20,
		ExtensionMaxCount:   1000,
	}
	padding := strings.Repeat("a", 900)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		body := json.RawMessage(fmt.Sprintf(`{"counter":%d,"padding":"%s"}`, i+1, padding))
		if _, err := repo.UpdateDocument(owner, smallDocID, domain.DocumentUpdate{
			Body:   body,
			Limits: limits,
		}); err != nil {
			b.Fatalf("UpdateDocument: %v", err)
		}
		if _, err := repo.ComputeExtensionDataFingerprint(ctx, rigID); err != nil {
			b.Fatalf("ComputeExtensionDataFingerprint: %v", err)
		}
	}
}
