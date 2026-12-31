package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestTrafficRepo_AppendNote_KeepsExistingNotesAsPrefix(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	const pairs = 1_000
	ids := make([]uuid.UUID, pairs)
	existing := map[uuid.UUID]string{}
	for i := range ids {
		ids[i] = insertTraffic(t, repo, "GET", "a.example.com", fmt.Sprintf("/%d", i))
		if i%3 == 0 {
			existing[ids[i]] = fmt.Sprintf("seen %d", i)
			if err := repo.UpdateNote(ids[i], existing[ids[i]]); err != nil {
				t.Fatalf("UpdateNote() error = %v", err)
			}
		}
	}

	sel := domain.Selection{Query: &domain.SelectionQuery{Text: `method = "GET"`, AsOf: ids[pairs-1]}}
	count, err := repo.AppendNote(sel, "triaged")
	if err != nil {
		t.Fatalf("AppendNote() error = %v", err)
	}
	if count != pairs {
		t.Errorf("AppendNote() count = %d, want %d", count, pairs)
	}
	for _, id := range ids {
		want := "triaged"
		if old, ok := existing[id]; ok {
			want = old + "\n\ntriaged"
		}
		got, err := repo.GetNote(id)
		if err != nil {
			t.Fatalf("GetNote(%s) error = %v", id, err)
		}
		if got != want {
			t.Fatalf("GetNote(%s) = %q, want %q", id, got, want)
		}
	}
}

// hasNote reports whether the pair's metadata carries has_note.
func hasNote(t *testing.T, repo *Repository, id uuid.UUID) bool {
	t.Helper()
	metadata, err := repo.GetMetadata(id)
	if err != nil {
		t.Fatalf("GetMetadata(%s) error = %v", id, err)
	}
	_, ok := metadata["has_note"]
	return ok
}

func TestTrafficRepo_AppendNote_UpdatesHasNoteAndSearch(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	ids := captureTextPairs(t, repo, []textPair{
		{name: "noted", request: "GET /a HTTP/1.1\r\n\r\n"},
		{name: "bare", request: "GET /b HTTP/1.1\r\n\r\n"},
		{name: "other", request: "GET /c HTTP/1.1\r\n\r\n"},
	})
	if err := repo.UpdateNote(ids["noted"], "idor candidate"); err != nil {
		t.Fatalf("UpdateNote() error = %v", err)
	}

	count, err := repo.AppendNote(domain.Selection{IDs: []uuid.UUID{ids["noted"], ids["bare"]}}, "confirmed")
	if err != nil {
		t.Fatalf("AppendNote() error = %v", err)
	}
	if count != 2 {
		t.Errorf("AppendNote() count = %d, want 2", count)
	}
	if !hasNote(t, repo, ids["bare"]) {
		t.Errorf("bare pair has_note = false, want true")
	}
	assertListNames(t, repo, ids, "after append", `note:"confirmed"`, "bare,noted")
	assertListNames(t, repo, ids, "after append", `note:"idor candidate"`, "noted")
}

func TestTrafficRepo_AppendNote_RejectsEmptyText(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	id := insertTraffic(t, repo, "GET", "a.example.com", "/")

	_, err := repo.AppendNote(domain.Selection{IDs: []uuid.UUID{id}}, "")
	if !errors.Is(err, domain.ErrEmptyNote) {
		t.Fatalf("AppendNote() error = %v, want ErrEmptyNote", err)
	}
	if hasNote(t, repo, id) {
		t.Errorf("has_note = true after rejected append")
	}
}

func TestTrafficRepo_ClearNotes_CountsOnlyNotedPairs(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	ids := captureTextPairs(t, repo, []textPair{
		{name: "noted", request: "GET /a HTTP/1.1\r\n\r\n"},
		{name: "bare", request: "GET /b HTTP/1.1\r\n\r\n"},
		{name: "kept", request: "GET /c HTTP/1.1\r\n\r\n"},
	})
	for _, name := range []string{"noted", "kept"} {
		if err := repo.UpdateNote(ids[name], "triaged "+name); err != nil {
			t.Fatalf("UpdateNote() error = %v", err)
		}
	}

	sel := domain.Selection{IDs: []uuid.UUID{ids["noted"], ids["bare"]}}
	count, err := repo.ClearNotes(sel)
	if err != nil {
		t.Fatalf("ClearNotes() error = %v", err)
	}
	if count != 1 {
		t.Errorf("ClearNotes() count = %d, want 1", count)
	}
	if _, err := repo.GetNote(ids["noted"]); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetNote(noted) error = %v, want sql.ErrNoRows", err)
	}
	if hasNote(t, repo, ids["noted"]) {
		t.Errorf("noted pair has_note = true after clear")
	}
	if !hasNote(t, repo, ids["kept"]) {
		t.Errorf("kept pair has_note = false, want true")
	}
	assertListNames(t, repo, ids, "after clear", `note:"triaged"`, "kept")

	count, err = repo.ClearNotes(sel)
	if err != nil {
		t.Fatalf("second ClearNotes() error = %v", err)
	}
	if count != 0 {
		t.Errorf("second ClearNotes() count = %d, want 0", count)
	}
}

func TestTrafficRepo_BulkNotes_MultiBatchSearchAndMetadataPreserved(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	const (
		batchSize = 250
		pairs     = batchSize*2 + 37
	)
	ids := make([]uuid.UUID, pairs)
	for i := range ids {
		ids[i] = insertTraffic(t, repo, "GET", "a.example.com", fmt.Sprintf("/%d", i))
	}
	if _, err := repo.SetMetadataKey(domain.Selection{IDs: []uuid.UUID{ids[0], ids[pairs-1]}}, "tag", json.RawMessage(`"keepmeta"`)); err != nil {
		t.Fatalf("SetMetadataKey() error = %v", err)
	}
	if err := repo.UpdateNote(ids[0], "prior-note"); err != nil {
		t.Fatalf("UpdateNote() error = %v", err)
	}

	sel := domain.Selection{Query: &domain.SelectionQuery{Text: `method = "GET"`, AsOf: ids[pairs-1]}}
	appended, err := repo.appendNoteBatched(sel, "batchtoken", batchSize, nil)
	if err != nil {
		t.Fatalf("AppendNote() error = %v", err)
	}
	if appended != pairs {
		t.Fatalf("AppendNote() count = %d, want %d", appended, pairs)
	}

	got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"batchtoken"`})
	if err != nil {
		t.Fatalf("CountTraffic(batchtoken) error = %v", err)
	}
	if got.Count != pairs {
		t.Errorf("CountTraffic(batchtoken) = %d, want %d", got.Count, pairs)
	}
	gotPrior, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"prior-note"`})
	if err != nil {
		t.Fatalf("CountTraffic(prior-note) error = %v", err)
	}
	if gotPrior.Count != 1 {
		t.Errorf("CountTraffic(prior-note) = %d, want 1", gotPrior.Count)
	}
	gotMeta, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `metadata:"keepmeta"`})
	if err != nil {
		t.Fatalf("CountTraffic(keepmeta) error = %v", err)
	}
	if gotMeta.Count != 2 {
		t.Errorf("CountTraffic(keepmeta) = %d, want 2", gotMeta.Count)
	}

	cleared, err := repo.clearNotesBatched(sel, batchSize, nil)
	if err != nil {
		t.Fatalf("ClearNotes() error = %v", err)
	}
	if cleared != pairs {
		t.Fatalf("ClearNotes() count = %d, want %d", cleared, pairs)
	}

	gotAfterClear, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"batchtoken"`})
	if err != nil {
		t.Fatalf("CountTraffic(batchtoken after clear) error = %v", err)
	}
	if gotAfterClear.Count != 0 {
		t.Errorf("CountTraffic(batchtoken after clear) = %d, want 0", gotAfterClear.Count)
	}
	gotPriorAfterClear, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"prior-note"`})
	if err != nil {
		t.Fatalf("CountTraffic(prior-note after clear) error = %v", err)
	}
	if gotPriorAfterClear.Count != 0 {
		t.Errorf("CountTraffic(prior-note after clear) = %d, want 0", gotPriorAfterClear.Count)
	}
	gotMetaAfterClear, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `metadata:"keepmeta"`})
	if err != nil {
		t.Fatalf("CountTraffic(keepmeta after clear) error = %v", err)
	}
	if gotMetaAfterClear.Count != 2 {
		t.Errorf("CountTraffic(keepmeta after clear) = %d, want 2", gotMetaAfterClear.Count)
	}
}

func TestTrafficRepo_AppendNote_KeysUnindexedPairsAndSanitizesText(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	stopIndexQueue(repo)

	id := insertTraffic(t, repo, "GET", "a.example.com", "/unkeyed")
	// Confirm the pair has no traffic_index_key row yet.
	var keyCount int
	if err := repo.reader.Get(&keyCount, `SELECT count(*) FROM traffic_index_key WHERE request_id = ?`, id); err != nil {
		t.Fatalf("checking key count: %v", err)
	}
	if keyCount != 0 {
		t.Fatalf("key count before AppendNote = %d, want 0", keyCount)
	}

	// Include NUL and invalid UTF-8 bytes alongside searchable tokens.
	noteText := "alpha\x00beta\xffgamma"
	count, err := repo.AppendNote(domain.Selection{IDs: []uuid.UUID{id}}, noteText)
	if err != nil {
		t.Fatalf("AppendNote() error = %v", err)
	}
	if count != 1 {
		t.Fatalf("AppendNote() count = %d, want 1", count)
	}
	if bodyIndexRowExists(t, repo, id) {
		t.Fatalf("AppendNote() wrote to the body index")
	}

	for _, term := range []string{"alpha", "beta", "gamma"} {
		got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: fmt.Sprintf(`note:%q`, term)})
		if err != nil {
			t.Fatalf("CountTraffic(%q) error = %v", term, err)
		}
		if got.Count != 1 {
			t.Errorf("CountTraffic(%q) = %d, want 1", term, got.Count)
		}
	}
}

func TestTrafficRepo_BulkNotes_BatchesAllowInterleavedCapturesAndConsistentReads(t *testing.T) {
	t.Parallel()
	repo := openTestProjectFile(t, t.TempDir()+"/bulk-note-concurrent.marasi")

	ids := make([]uuid.UUID, 6)
	for i := range ids {
		ids[i] = insertTraffic(t, repo, "GET", "a.example.com", fmt.Sprintf("/%d", i))
	}
	sel := domain.Selection{IDs: ids}

	// Between batch 1 (ids[0:2]) and batch 2 (ids[2:4]), verify:
	// 1. A concurrent capture succeeds immediately on the writer pool.
	// 2. A concurrent reader sees batch 1 updated consistently (note + has_note + search)
	//    and batch 2 still in its prior state.
	var capturedDuringAppend uuid.UUID
	batchesSeen := 0
	count, err := repo.appendNoteBatched(sel, "interleaved", 2, func() {
		batchesSeen++
		if batchesSeen != 1 {
			return
		}
		// Reader sees prefix progress: ids[0:2] committed atomically, ids[2:] untouched.
		for _, id := range ids[:2] {
			if !hasNote(t, repo, id) {
				t.Errorf("committed batch pair %s has_note = false, want true", id)
			}
		}
		for _, id := range ids[2:] {
			if hasNote(t, repo, id) {
				t.Errorf("pending batch pair %s has_note = true, want false", id)
			}
		}
		got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"interleaved"`})
		if err != nil {
			t.Errorf("CountTraffic() mid-append error = %v", err)
		} else if got.Count != 2 {
			t.Errorf("CountTraffic() mid-append = %d, want 2", got.Count)
		}

		// Concurrent capture runs on the writer pool between batches.
		capturedDuringAppend = uuid.Must(uuid.NewV7())
		now := time.Now()
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: capturedDuringAppend, Scheme: "https", Method: "GET", Host: "live.example.com", Path: "/live",
			Raw: []byte("GET /live HTTP/1.1\r\nHost: live.example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
		}); err != nil {
			t.Errorf("InsertRequest() between append batches error = %v", err)
		}
	})
	if err != nil {
		t.Fatalf("appendNoteBatched() error = %v", err)
	}
	if count != len(ids) {
		t.Errorf("appendNoteBatched() count = %d, want %d", count, len(ids))
	}
	if batchesSeen != 2 {
		t.Errorf("inter-batch pauses = %d, want 2", batchesSeen)
	}
	if hasNote(t, repo, capturedDuringAppend) {
		t.Errorf("pair captured mid-append should not receive the bulk note")
	}

	// Now verify ClearNotes batches allow interleaved captures and consistent prefix reads too.
	clearBatchesSeen := 0
	cleared, err := repo.clearNotesBatched(sel, 2, func() {
		clearBatchesSeen++
		if clearBatchesSeen != 1 {
			return
		}
		for _, id := range ids[:2] {
			if hasNote(t, repo, id) {
				t.Errorf("cleared batch pair %s has_note = true, want false", id)
			}
		}
		for _, id := range ids[2:] {
			if !hasNote(t, repo, id) {
				t.Errorf("pending clear pair %s has_note = false, want true", id)
			}
		}
		got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"interleaved"`})
		if err != nil {
			t.Errorf("CountTraffic() mid-clear error = %v", err)
		} else if got.Count != 4 {
			t.Errorf("CountTraffic() mid-clear = %d, want 4", got.Count)
		}

		liveID := uuid.Must(uuid.NewV7())
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: liveID, Scheme: "https", Method: "GET", Host: "live.example.com", Path: "/live-clear",
			Raw: []byte("GET /live-clear HTTP/1.1\r\nHost: live.example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
		}); err != nil {
			t.Errorf("InsertRequest() between clear batches error = %v", err)
		}
	})
	if err != nil {
		t.Fatalf("clearNotesBatched() error = %v", err)
	}
	if cleared != len(ids) {
		t.Errorf("clearNotesBatched() count = %d, want %d", cleared, len(ids))
	}
	got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"interleaved"`})
	if err != nil {
		t.Fatalf("CountTraffic() after clear error = %v", err)
	}
	if got.Count != 0 {
		t.Errorf("CountTraffic() after clear = %d, want 0", got.Count)
	}
}

func TestTrafficRepo_BulkNotes_SurvivesConcurrentDeleteBetweenBatches(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	ids := make([]uuid.UUID, 4)
	for i := range ids {
		ids[i] = insertTraffic(t, repo, "GET", "a.example.com", fmt.Sprintf("/%d", i))
	}

	// Delete ids[3] after batch 1 (ids[0:2]) commits, before batch 2 (ids[2:4]) runs.
	appended, err := repo.appendNoteBatched(domain.Selection{IDs: ids}, "surviving", 2, func() {
		if _, err := repo.DeleteTraffic(domain.Selection{IDs: []uuid.UUID{ids[3]}}); err != nil {
			t.Errorf("DeleteTraffic() error = %v", err)
		}
	})
	if err != nil {
		t.Fatalf("appendNoteBatched() error = %v", err)
	}
	if appended != 3 {
		t.Errorf("appendNoteBatched() count = %d, want 3", appended)
	}
	got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"surviving"`})
	if err != nil {
		t.Fatalf("CountTraffic() error = %v", err)
	}
	if got.Count != 3 {
		t.Errorf("CountTraffic() = %d, want 3", got.Count)
	}

	// Delete ids[2] between batch 1 and batch 2 of ClearNotes.
	cleared, err := repo.clearNotesBatched(domain.Selection{IDs: ids[:3]}, 2, func() {
		if _, err := repo.DeleteTraffic(domain.Selection{IDs: []uuid.UUID{ids[2]}}); err != nil {
			t.Errorf("DeleteTraffic() error = %v", err)
		}
	})
	if err != nil {
		t.Fatalf("clearNotesBatched() error = %v", err)
	}
	if cleared != 2 {
		t.Errorf("clearNotesBatched() count = %d, want 2", cleared)
	}
	gotAfter, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `note:"surviving"`})
	if err != nil {
		t.Fatalf("CountTraffic() after clear error = %v", err)
	}
	if gotAfter.Count != 0 {
		t.Errorf("CountTraffic() after clear = %d, want 0", gotAfter.Count)
	}
}
