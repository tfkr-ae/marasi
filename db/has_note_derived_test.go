package db

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func rawStoredMetadata(t *testing.T, repo *Repository, id uuid.UUID) string {
	t.Helper()
	var raw string
	if err := repo.reader.Get(&raw, `SELECT metadata FROM request WHERE id = ?`, id); err != nil {
		t.Fatalf("reading raw request.metadata for %s: %v", id, err)
	}
	return raw
}

func TestDropNoteMetadataTriggersAndDerivedHasNote(t *testing.T) {
	t.Parallel()

	t.Run("should drop note metadata triggers in migration 00056", func(t *testing.T) {
		repo := setupTestDB(t)

		var triggers []string
		err := repo.reader.Select(&triggers, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name IN ('note_inserted', 'note_updated', 'note_deleted')`)
		if err != nil {
			t.Fatalf("listing note triggers: %v", err)
		}
		if len(triggers) != 0 {
			t.Fatalf("wanted no note metadata triggers, got %v", triggers)
		}
	})

	t.Run("should derive has_note without writing it to request.metadata", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "derived-has-note.marasi")
		repo := openTestProjectFile(t, path)

		id := insertTraffic(t, repo, "GET", "example.com", "/fresh")
		if err := repo.UpdateNote(id, "first note"); err != nil {
			t.Fatalf("UpdateNote: %v", err)
		}
		if raw := rawStoredMetadata(t, repo, id); strings.Contains(raw, "has_note") {
			t.Fatalf("raw request.metadata = %s, want no has_note persisted", raw)
		}

		// UpdateMetadata with a caller-supplied has_note must also avoid persisting it.
		if err := repo.UpdateMetadata(map[string]any{"tag": "v1", "has_note": true}, id); err != nil {
			t.Fatalf("UpdateMetadata: %v", err)
		}
		if raw := rawStoredMetadata(t, repo, id); strings.Contains(raw, "has_note") {
			t.Fatalf("raw request.metadata after UpdateMetadata = %s, want no has_note persisted", raw)
		}

		assertDerivedMeta := func(r *Repository, want map[string]any) {
			t.Helper()
			gotMeta, err := r.GetMetadata(id)
			if err != nil {
				t.Fatalf("GetMetadata: %v", err)
			}
			if !reflect.DeepEqual(gotMeta, want) {
				t.Fatalf("GetMetadata = %#v, want %#v", gotMeta, want)
			}
			gotRow, err := r.GetRequestResponseRow(id)
			if err != nil {
				t.Fatalf("GetRequestResponseRow: %v", err)
			}
			if !reflect.DeepEqual(gotRow.Metadata, want) {
				t.Fatalf("GetRequestResponseRow.Metadata = %#v, want %#v", gotRow.Metadata, want)
			}
			gotRows, err := r.GetRequestResponseRows([]uuid.UUID{id})
			if err != nil || len(gotRows) != 1 {
				t.Fatalf("GetRequestResponseRows: len=%d err=%v", len(gotRows), err)
			}
			if !reflect.DeepEqual(gotRows[0].Metadata, want) {
				t.Fatalf("GetRequestResponseRows[0].Metadata = %#v, want %#v", gotRows[0].Metadata, want)
			}
			page, err := r.ListTraffic(domain.TrafficQuery{Limit: 10})
			if err != nil || len(page.Items) != 1 {
				t.Fatalf("ListTraffic: len=%d err=%v", len(page.Items), err)
			}
			if !reflect.DeepEqual(page.Items[0].Metadata, want) {
				t.Fatalf("ListTraffic[0].Metadata = %#v, want %#v", page.Items[0].Metadata, want)
			}
			summaries, err := r.GetRequestResponseSummary()
			if err != nil || len(summaries) != 1 {
				t.Fatalf("GetRequestResponseSummary: len=%d err=%v", len(summaries), err)
			}
			if !reflect.DeepEqual(summaries[0].Metadata, want) {
				t.Fatalf("GetRequestResponseSummary[0].Metadata = %#v, want %#v", summaries[0].Metadata, want)
			}
		}

		assertDerivedMeta(repo, map[string]any{"tag": "v1", "has_note": float64(1)})

		// Updating note to empty string must hide has_note across all reads.
		if err := repo.UpdateNote(id, ""); err != nil {
			t.Fatalf("UpdateNote empty: %v", err)
		}
		assertDerivedMeta(repo, map[string]any{"tag": "v1"})

		// Restoring a non-empty note brings has_note back.
		if err := repo.UpdateNote(id, "restored"); err != nil {
			t.Fatalf("UpdateNote restored: %v", err)
		}
		assertDerivedMeta(repo, map[string]any{"tag": "v1", "has_note": float64(1)})

		// Reopen project and verify derived has_note persists cleanly.
		if err := repo.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened := openTestProjectFile(t, path)
		assertDerivedMeta(reopened, map[string]any{"tag": "v1", "has_note": float64(1)})

		// DeleteNote hides has_note again, including across reopen.
		if err := reopened.DeleteNote(id); err != nil {
			t.Fatalf("DeleteNote: %v", err)
		}
		assertDerivedMeta(reopened, map[string]any{"tag": "v1"})
	})

	t.Run("should mask legacy stale has_note keys across every summary and detail read", func(t *testing.T) {
		repo := setupTestDB(t)

		legacyCleared := insertTraffic(t, repo, "GET", "example.com", "/legacy-cleared")
		legacyOrphan := insertTraffic(t, repo, "GET", "example.com", "/legacy-orphan")
		legacyEmpty := insertTraffic(t, repo, "GET", "example.com", "/legacy-empty")
		legacyKept := insertTraffic(t, repo, "GET", "example.com", "/legacy-kept")

		if err := repo.UpdateNote(legacyCleared, "old note"); err != nil {
			t.Fatalf("UpdateNote legacyCleared: %v", err)
		}
		if err := repo.UpdateNote(legacyEmpty, ""); err != nil {
			t.Fatalf("UpdateNote legacyEmpty: %v", err)
		}
		if err := repo.UpdateNote(legacyKept, "still here"); err != nil {
			t.Fatalf("UpdateNote legacyKept: %v", err)
		}

		// Simulate pre-00056 request.metadata rows carrying $.has_note directly.
		for id, rawJSON := range map[uuid.UUID]string{
			legacyCleared: `{"has_note":1,"keep":"cleared"}`,
			legacyOrphan:  `{"has_note":true,"keep":"orphan"}`,
			legacyEmpty:   `{"has_note":1,"keep":"empty"}`,
			legacyKept:    `{"has_note":true,"keep":"kept"}`,
		} {
			if _, err := repo.writer.Exec(`UPDATE request SET metadata = ? WHERE id = ?`, rawJSON, id); err != nil {
				t.Fatalf("seeding legacy metadata for %s: %v", id, err)
			}
		}

		// Link legacyCleared to launchpad, armory run, test case, finding, and retest to verify every summary query.
		lpID, err := repo.CreateLaunchpad("lp", "")
		if err != nil {
			t.Fatalf("CreateLaunchpad: %v", err)
		}
		if err := repo.LinkRequestToLaunchpad(legacyCleared, lpID); err != nil {
			t.Fatalf("LinkRequestToLaunchpad: %v", err)
		}
		runID := uuid.Must(uuid.NewV7())
		tplID := uuid.Must(uuid.NewV7())
		if err := repo.CreateArmoryTemplate(&domain.ArmoryTemplate{ID: tplID, Name: "t", RawTemplate: "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"}); err != nil {
			t.Fatalf("CreateArmoryTemplate: %v", err)
		}
		if err := repo.CreateArmoryRun(&domain.ArmoryRun{ID: runID, TemplateID: tplID, TemplateSnapshot: "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", AttackType: domain.ArmoryAttackHarpoon, Status: domain.ArmoryRunCompleted, MaxConcurrent: 1}); err != nil {
			t.Fatalf("CreateArmoryRun: %v", err)
		}
		if err := repo.CreateArmoryEntry(&domain.ArmoryEntry{RunID: runID, RequestID: legacyCleared}); err != nil {
			t.Fatalf("CreateArmoryEntry: %v", err)
		}
		tc := &domain.TestCase{ID: uuid.Must(uuid.NewV7()), Title: "tc", Category: "cat"}
		if err := repo.SaveTestCase(tc); err != nil {
			t.Fatalf("SaveTestCase: %v", err)
		}
		if err := repo.LinkRequestToTestCase(tc.ID, legacyCleared); err != nil {
			t.Fatalf("LinkRequestToTestCase: %v", err)
		}
		f := &domain.Finding{ID: uuid.Must(uuid.NewV7()), Title: "f", Severity: "High"}
		if err := repo.SaveFinding(f); err != nil {
			t.Fatalf("SaveFinding: %v", err)
		}
		if err := repo.LinkRequestToFinding(f.ID, legacyCleared); err != nil {
			t.Fatalf("LinkRequestToFinding: %v", err)
		}
		retest := &domain.Retest{ID: uuid.Must(uuid.NewV7()), FindingID: f.ID, Status: domain.RetestStatusFixed}
		if err := repo.SaveFindingRetest(retest); err != nil {
			t.Fatalf("SaveFindingRetest: %v", err)
		}
		if err := repo.LinkRequestToFindingRetest(f.ID, retest.ID, legacyCleared); err != nil {
			t.Fatalf("LinkRequestToFindingRetest: %v", err)
		}

		// Clear legacyCleared's note via ClearNotes (must NOT touch request.metadata, yet must never lie on read).
		if count, err := repo.ClearNotes(domain.Selection{IDs: []uuid.UUID{legacyCleared}}); err != nil || count != 1 {
			t.Fatalf("ClearNotes legacyCleared: count=%d err=%v", count, err)
		}
		// Raw request.metadata still holds legacy JSON because we don't rewrite request rows.
		if raw := rawStoredMetadata(t, repo, legacyCleared); !strings.Contains(raw, `"has_note":1`) {
			t.Fatalf("expected legacy raw metadata untouched, got %s", raw)
		}

		wantByID := map[uuid.UUID]map[string]any{
			legacyCleared: {"keep": "cleared"},
			legacyOrphan:  {"keep": "orphan"},
			legacyEmpty:   {"keep": "empty"},
			legacyKept:    {"keep": "kept", "has_note": float64(1)},
		}

		for id, want := range wantByID {
			gotMeta, err := repo.GetMetadata(id)
			if err != nil {
				t.Fatalf("GetMetadata(%s): %v", id, err)
			}
			if !reflect.DeepEqual(gotMeta, want) {
				t.Fatalf("GetMetadata(%s) = %#v, want %#v", id, gotMeta, want)
			}
			gotRow, err := repo.GetRequestResponseRow(id)
			if err != nil {
				t.Fatalf("GetRequestResponseRow(%s): %v", id, err)
			}
			if !reflect.DeepEqual(gotRow.Metadata, want) {
				t.Fatalf("GetRequestResponseRow(%s) = %#v, want %#v", id, gotRow.Metadata, want)
			}
		}

		// Check secondary summary readers for legacyCleared.
		wantCleared := wantByID[legacyCleared]
		lpItems, _, err := repo.GetLaunchpadRequests(lpID, "", nil, "")
		if err != nil || len(lpItems) != 1 || !reflect.DeepEqual(lpItems[0].Metadata, wantCleared) {
			t.Fatalf("GetLaunchpadRequests = %#v (err=%v), want %#v", lpItems, err, wantCleared)
		}
		armoryItems, _, _, err := repo.ListArmoryRunTraffic(runID, nil, 10)
		if err != nil || len(armoryItems) != 1 || !reflect.DeepEqual(armoryItems[0].Metadata, wantCleared) {
			t.Fatalf("ListArmoryRunTraffic = %#v (err=%v), want %#v", armoryItems, err, wantCleared)
		}
		tcItems, err := repo.GetTestCaseRequests(tc.ID)
		if err != nil || len(tcItems) != 1 || !reflect.DeepEqual(tcItems[0].Metadata, wantCleared) {
			t.Fatalf("GetTestCaseRequests = %#v (err=%v), want %#v", tcItems, err, wantCleared)
		}
		fItems, err := repo.GetFindingRequests(f.ID)
		if err != nil || len(fItems) != 1 || !reflect.DeepEqual(fItems[0].Metadata, wantCleared) {
			t.Fatalf("GetFindingRequests = %#v (err=%v), want %#v", fItems, err, wantCleared)
		}
		rtItems, err := repo.GetFindingRetestRequests(retest.ID)
		if err != nil || len(rtItems) != 1 || !reflect.DeepEqual(rtItems[0].Metadata, wantCleared) {
			t.Fatalf("GetFindingRetestRequests = %#v (err=%v), want %#v", rtItems, err, wantCleared)
		}
		noteItems, _, err := repo.ListNotes(nil, 10)
		if err != nil || len(noteItems) != 1 || noteItems[0].ID != legacyKept || !reflect.DeepEqual(noteItems[0].Metadata, wantByID[legacyKept]) {
			t.Fatalf("ListNotes = %#v (err=%v), want only legacyKept with has_note=1", noteItems, err)
		}
	})

	t.Run("should answer metadata.has_note, note:*, and metadata text queries truthfully with legacy rows", func(t *testing.T) {
		repo := setupTestDB(t)
		ids := captureTextPairs(t, repo, []textPair{
			{name: "noted", request: "GET /noted HTTP/1.1\r\n\r\n"},
			{name: "bare", request: "GET /bare HTTP/1.1\r\n\r\n"},
			{name: "empty", request: "GET /empty HTTP/1.1\r\n\r\n"},
			{name: "legacy_cleared", request: "GET /legacy-cleared HTTP/1.1\r\n\r\n"},
			{name: "legacy_orphan", request: "GET /legacy-orphan HTTP/1.1\r\n\r\n"},
		})

		if err := repo.UpdateNote(ids["noted"], "real note"); err != nil {
			t.Fatalf("UpdateNote noted: %v", err)
		}
		if err := repo.UpdateNote(ids["empty"], ""); err != nil {
			t.Fatalf("UpdateNote empty: %v", err)
		}
		if err := repo.UpdateNote(ids["legacy_cleared"], "will clear"); err != nil {
			t.Fatalf("UpdateNote legacy_cleared: %v", err)
		}
		// Inject stale $.has_note directly into request.metadata to mimic a pre-00056 DB.
		for name, rawJSON := range map[string]string{
			"legacy_cleared": `{"has_note":1,"marker":"legacy_cleared_tok"}`,
			"legacy_orphan":  `{"has_note":1,"marker":"legacy_orphan_tok"}`,
		} {
			if _, err := repo.writer.Exec(`UPDATE request SET metadata = ? WHERE id = ?`, rawJSON, ids[name]); err != nil {
				t.Fatalf("injecting legacy metadata for %s: %v", name, err)
			}
		}
		if _, err := repo.ClearNotes(domain.Selection{IDs: []uuid.UUID{ids["legacy_cleared"]}}); err != nil {
			t.Fatalf("ClearNotes legacy_cleared: %v", err)
		}

		assertListNames(t, repo, ids, "note:*", `note:*`, "noted")
		assertListNames(t, repo, ids, "NOT note:*", `NOT note:*`, "legacy_orphan,legacy_cleared,empty,bare")
		assertListNames(t, repo, ids, "metadata.has_note:*", `metadata.has_note:*`, "noted")
		assertListNames(t, repo, ids, "NOT metadata.has_note:*", `NOT metadata.has_note:*`, "legacy_orphan,legacy_cleared,empty,bare")
		assertListNames(t, repo, ids, "metadata.has_note = 1", `metadata.has_note = 1`, "noted")
		assertListNames(t, repo, ids, "metadata.has_note != 1", `metadata.has_note != 1`, "legacy_orphan,legacy_cleared,empty,bare")
		assertListNames(t, repo, ids, "metadata.has_note = 0", `metadata.has_note = 0`, "")
		assertListNames(t, repo, ids, "metadata.has_note = true", `metadata.has_note = true`, "")
		assertListNames(t, repo, ids, "metadata.has_note.sub:*", `metadata.has_note.sub:*`, "")
		assertListNames(t, repo, ids, "regex(metadata.has_note)", `regex(metadata.has_note, ".*")`, "")
		// Reindexed cleared legacy row keeps its real metadata keys searchable and drops legacy has_note from the index.
		assertListNames(t, repo, ids, "metadata legacy_cleared_tok", `metadata:"legacy_cleared_tok"`, "legacy_cleared")
		assertListNames(t, repo, ids, "metadata has_note", `metadata:"has_note"`, "")

		// Verify matched_in provenance for OR query mixing metadata.has_note with id.
		page, err := repo.ListTraffic(domain.TrafficQuery{
			Text:  `metadata.has_note = 1 OR id = "` + ids["bare"].String() + `"`,
			Limit: 10,
		})
		if err != nil {
			t.Fatalf("ListTraffic provenance: %v", err)
		}
		if len(page.Items) != 2 {
			t.Fatalf("ListTraffic provenance len = %d, want 2", len(page.Items))
		}
		for _, item := range page.Items {
			switch item.ID {
			case ids["noted"]:
				if !reflect.DeepEqual(item.MatchedIn, []string{"metadata"}) {
					t.Fatalf("noted MatchedIn = %v, want [metadata]", item.MatchedIn)
				}
			case ids["bare"]:
				if len(item.MatchedIn) != 0 {
					t.Fatalf("bare MatchedIn = %v, want empty", item.MatchedIn)
				}
			}
		}
	})
}
