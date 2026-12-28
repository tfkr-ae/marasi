package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const documentsMigrationVersion = 46

func TestDocumentsMigration(t *testing.T) {
	t.Parallel()

	t.Run("should create documents and document_attachments on up and drop them on down", func(t *testing.T) {
		repo := setupTestDB(t)

		for _, table := range []string{"documents", "document_attachments"} {
			if !tableExists(t, repo, table) {
				t.Fatalf("wanted: table %s present after migration up\ngot: missing", table)
			}
		}

		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("migrations fs: %v", err)
		}
		provider, err := newMigrationProvider(repo.writer.DB, migrationsFS)
		if err != nil {
			t.Fatalf("creating migration provider: %v", err)
		}
		if _, err := provider.DownTo(context.Background(), documentsMigrationVersion-1); err != nil {
			t.Fatalf("rolling back migration %d: %v", documentsMigrationVersion, err)
		}

		for _, table := range []string{"documents", "document_attachments"} {
			if tableExists(t, repo, table) {
				t.Fatalf("wanted: table %s dropped after migration down\ngot: still present", table)
			}
		}

		if _, err := provider.Up(context.Background()); err != nil {
			t.Fatalf("re-applying migration %d: %v", documentsMigrationVersion, err)
		}
		for _, table := range []string{"documents", "document_attachments"} {
			if !tableExists(t, repo, table) {
				t.Fatalf("wanted: table %s recreated after migration up\ngot: missing", table)
			}
		}
	})
}

func TestDocumentPersistenceAcrossReopen(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "project.marasi")
	repo := openTestProjectFile(t, path)

	owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
	created, err := repo.CreateDocument(owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Architecture",
		Body: json.RawMessage(`{"elements":[1,2,3]}`),
	})
	if err != nil {
		repo.Close()
		t.Fatalf("creating document: %v", err)
	}
	if created.Revision != 1 || created.DataVersion != 1 || created.BodySize != int64(len(`{"elements":[1,2,3]}`)) {
		repo.Close()
		t.Fatalf("wanted: revision=1 data_version=1 body_size=%d\ngot: %+v", len(`{"elements":[1,2,3]}`), created)
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("closing project: %v", err)
	}

	reopened := openTestProjectFile(t, path)
	defer reopened.Close()

	got, err := reopened.GetDocument(owner, created.ID)
	if err != nil {
		t.Fatalf("getting document after reopen: %v", err)
	}
	if got.ID != created.ID || got.OwnerType != owner.Type || got.OwnerID != owner.ID ||
		got.Kind != "drawing" || got.Name != "Architecture" ||
		got.Revision != 1 || got.DataVersion != 1 ||
		string(got.Body) != `{"elements":[1,2,3]}` ||
		!got.CreatedAt.Equal(created.CreatedAt) || !got.UpdatedAt.Equal(created.UpdatedAt) {
		t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", created, got)
	}

	// Cross-owner read must fail with ErrDocumentNotFound.
	otherOwner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "other-app"}
	if _, err := reopened.GetDocument(otherOwner, created.ID); !errors.Is(err, domain.ErrDocumentNotFound) {
		t.Fatalf("wanted: %v\ngot: %v", domain.ErrDocumentNotFound, err)
	}

	// Verify timestamps are stored in fixed-width sortable UTC RFC3339Nano format.
	var rawCreated, rawUpdated string
	if err := reopened.reader.QueryRow(`SELECT CAST(created_at AS TEXT), CAST(updated_at AS TEXT) FROM documents WHERE id = ?`, created.ID.String()).Scan(&rawCreated, &rawUpdated); err != nil {
		t.Fatalf("reading raw timestamps: %v", err)
	}
	for _, raw := range []string{rawCreated, rawUpdated} {
		if len(raw) != len(documentTimeLayout) {
			t.Fatalf("wanted: fixed-width %d-byte UTC RFC3339Nano timestamp\ngot: %q (len %d)", len(documentTimeLayout), raw, len(raw))
		}
		parsed, err := time.Parse(documentTimeLayout, raw)
		if err != nil || parsed.Format(documentTimeLayout) != raw {
			t.Fatalf("wanted: timestamp matching %s\ngot: %q (err=%v)", documentTimeLayout, raw, err)
		}
	}
}

func TestDocumentConcurrentIfMatchRaces(t *testing.T) {
	t.Parallel()

	t.Run("should allow exactly one concurrent update matching revision 1", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
		created, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind: "drawing",
			Name: "Shared Canvas",
			Body: json.RawMessage(`{"v":0}`),
		})
		if err != nil {
			t.Fatalf("creating document: %v", err)
		}

		const workers = 20
		start := make(chan struct{})
		type outcome struct {
			doc domain.Document
			err error
		}
		results := make(chan outcome, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				<-start
				rev := int64(1)
				doc, err := repo.UpdateDocument(owner, created.ID, domain.DocumentUpdate{
					Body:             json.RawMessage(fmt.Sprintf(`{"v":%d}`, n)),
					ExpectedRevision: &rev,
				})
				results <- outcome{doc: doc, err: err}
			}(i)
		}
		close(start)
		wg.Wait()
		close(results)

		var wins, conflicts int
		for res := range results {
			if res.err == nil {
				if res.doc.Revision != 2 {
					t.Fatalf("wanted: winning revision 2\ngot: %d", res.doc.Revision)
				}
				wins++
				continue
			}
			var conflict *domain.DocumentRevisionConflictError
			if !errors.As(res.err, &conflict) || conflict.CurrentRevision != 2 {
				t.Fatalf("wanted: DocumentRevisionConflictError with revision 2\ngot: %v", res.err)
			}
			conflicts++
		}
		if wins != 1 || conflicts != workers-1 {
			t.Fatalf("wanted: 1 win and %d conflicts\ngot: %d wins and %d conflicts", workers-1, wins, conflicts)
		}
	})

	t.Run("should allow exactly one concurrent rename matching current revision", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
		created, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind: "recipe",
			Name: "Initial",
			Body: json.RawMessage(`{"steps":[]}`),
		})
		if err != nil {
			t.Fatalf("creating document: %v", err)
		}

		const workers = 12
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				<-start
				rev := int64(1)
				_, err := repo.RenameDocument(owner, created.ID, domain.DocumentRename{
					Name:             fmt.Sprintf("Name %d", n),
					ExpectedRevision: &rev,
				})
				errs <- err
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)

		var wins, conflicts int
		for err := range errs {
			if err == nil {
				wins++
				continue
			}
			var conflict *domain.DocumentRevisionConflictError
			if !errors.As(err, &conflict) || conflict.CurrentRevision != 2 {
				t.Fatalf("wanted: DocumentRevisionConflictError with revision 2\ngot: %v", err)
			}
			conflicts++
		}
		if wins != 1 || conflicts != workers-1 {
			t.Fatalf("wanted: 1 win and %d conflicts\ngot: %d wins and %d conflicts", workers-1, wins, conflicts)
		}
	})

	t.Run("should cascade delete document_attachments rows when deleting a document", func(t *testing.T) {
		repo := setupTestDB(t)
		owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
		created, err := repo.CreateDocument(owner, domain.DocumentCreate{
			Kind: "drawing",
			Name: "With Attachment",
			Body: json.RawMessage(`{}`),
		})
		if err != nil {
			t.Fatalf("creating document: %v", err)
		}
		attID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("generating attachment uuid: %v", err)
		}
		if _, err := repo.writer.Exec(`
			INSERT INTO document_attachments (id, document_id, filename, mime_type, data, size_bytes, created_at)
			VALUES (?, ?, 'shot.png', 'image/png', ?, 4, ?)`,
			attID.String(), created.ID.String(), []byte{1, 2, 3, 4}, formatDocumentTime(time.Now().UTC()),
		); err != nil {
			t.Fatalf("inserting attachment: %v", err)
		}

		got, err := repo.GetDocument(owner, created.ID)
		if err != nil || got.AttachmentCount != 1 {
			t.Fatalf("wanted: attachment_count 1\ngot: %d (err=%v)", got.AttachmentCount, err)
		}

		if _, err := repo.DeleteDocument(owner, created.ID); err != nil {
			t.Fatalf("deleting document: %v", err)
		}
		var remaining int
		if err := repo.reader.Get(&remaining, `SELECT count(*) FROM document_attachments WHERE document_id = ?`, created.ID.String()); err != nil {
			t.Fatalf("counting attachments: %v", err)
		}
		if remaining != 0 {
			t.Fatalf("wanted: 0 attachments after cascade delete\ngot: %d", remaining)
		}
	})
}

func tableExists(t *testing.T, repo *Repository, name string) bool {
	t.Helper()
	var count int
	if err := repo.reader.Get(&count, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name); err != nil {
		t.Fatalf("checking table %s: %v", name, err)
	}
	return count == 1
}

func TestDocumentsOfOneKind(t *testing.T) {
	t.Parallel()

	repo := setupTestDB(t)
	owner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}
	create := func(kind string, only bool) (domain.Document, error) {
		return repo.CreateDocument(owner, domain.DocumentCreate{Kind: kind, Name: "n", Body: json.RawMessage(`{}`), OnlyOfKind: only})
	}

	t.Run("should create only one document of a kind when many ask at once", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() { _, errs[i] = create("only", true) })
		}
		wg.Wait()
		created := 0
		for _, err := range errs {
			if err == nil {
				created++
			} else if !errors.Is(err, domain.ErrDocumentKindExists) {
				t.Errorf("\nwanted:\n%v\ngot:\n%v", domain.ErrDocumentKindExists, err)
			}
		}
		if created != 1 {
			t.Fatalf("\nwanted:\n1 created\ngot:\n%d", created)
		}
	})

	t.Run("should keep the document that a list returns first and other kinds", func(t *testing.T) {
		for range 3 {
			if _, err := create("many", false); err != nil {
				t.Fatal(err)
			}
		}
		before, err := repo.ListDocuments(owner, domain.DocumentListQuery{Kind: "many"})
		if err != nil {
			t.Fatal(err)
		}
		deleted, err := repo.KeepNewestDocument(context.Background(), owner, "many")
		if err != nil || len(deleted) != 2 {
			t.Fatalf("\nwanted:\n2 deleted\ngot:\n%+v (err=%v)", deleted, err)
		}
		after, err := repo.ListDocuments(owner, domain.DocumentListQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(after.Items) != 2 || after.Items[0].ID != before.Items[0].ID || after.Items[1].Kind != "only" {
			t.Fatalf("\nwanted:\n%s and the other kind\ngot:\n%+v", before.Items[0].ID, after.Items)
		}
	})
}
