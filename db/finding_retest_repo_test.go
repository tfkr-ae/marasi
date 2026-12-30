package db

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestReportingRepo_FindingRetests(t *testing.T) {
	t.Parallel()

	t.Run("should persist, order chronologically with id tie-breaking, update, and delete retests", func(t *testing.T) {
		repo := setupTestDB(t)
		findingID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveFinding(&domain.Finding{ID: findingID, Title: "IDOR", Severity: "High"}); err != nil {
			t.Fatal(err)
		}

		reqOlder := capturePair(t, repo, "https://example.test/older", "text/plain", 200)
		reqNewer := capturePair(t, repo, "https://example.test/newer", "text/plain", 200)

		tLate := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		tEarly := time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)

		// Create later timestamp first, then two retests sharing tEarly so UUIDv7 order breaks the tie.
		rLateID, _ := uuid.NewV7()
		time.Sleep(2 * time.Millisecond)
		rTie1ID, _ := uuid.NewV7()
		time.Sleep(2 * time.Millisecond)
		rTie2ID, _ := uuid.NewV7()

		for _, r := range []*domain.Retest{
			{ID: rLateID, FindingID: findingID, Status: domain.RetestStatusFixed, Note: "verified fixed", TestedAt: tLate, Requests: []uuid.UUID{reqNewer, reqOlder}},
			{ID: rTie1ID, FindingID: findingID, Status: domain.RetestStatusVulnerable, Note: "still vulnerable", TestedAt: tEarly},
			{ID: rTie2ID, FindingID: findingID, Status: domain.RetestStatusPartial, Note: "partially fixed", TestedAt: tEarly},
		} {
			if err := repo.SaveFindingRetest(r); err != nil {
				t.Fatalf("SaveFindingRetest(%s): %v", r.ID, err)
			}
		}

		retests, err := repo.ListFindingRetests(findingID)
		if err != nil {
			t.Fatalf("ListFindingRetests: %v", err)
		}
		wantOrder := []uuid.UUID{rTie1ID, rTie2ID, rLateID}
		gotOrder := []uuid.UUID{retests[0].ID, retests[1].ID, retests[2].ID}
		if !slices.Equal(gotOrder, wantOrder) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOrder, gotOrder)
		}
		if !slices.Equal(retests[2].Requests, []uuid.UUID{reqOlder, reqNewer}) {
			t.Fatalf("\nwanted:\noldest-first requests %v\ngot:\n%v", []uuid.UUID{reqOlder, reqNewer}, retests[2].Requests)
		}

		// GetFinding and ListFindings both include retests in the same chronological order.
		gotFinding, err := repo.GetFinding(findingID)
		if err != nil {
			t.Fatalf("GetFinding: %v", err)
		}
		if len(gotFinding.Retests) != 3 || gotFinding.Retests[0].ID != rTie1ID || gotFinding.Retests[2].ID != rLateID {
			t.Fatalf("\nwanted:\n3 ordered retests on GetFinding\ngot:\n%+v", gotFinding.Retests)
		}
		allFindings, err := repo.ListFindings()
		if err != nil || len(allFindings) != 1 || len(allFindings[0].Retests) != 3 {
			t.Fatalf("\nwanted:\n1 finding with 3 retests\ngot:\n%v, %v", allFindings, err)
		}

		// Update status, note, and tested_at to move rTie1 after rLate.
		newStatus := domain.RetestStatusFixed
		newNote := "re-checked later"
		newTime := tLate.Add(time.Hour)
		if err := repo.UpdateFindingRetest(findingID, rTie1ID, domain.RetestMutation{
			Status:   &newStatus,
			Note:     &newNote,
			TestedAt: &newTime,
		}); err != nil {
			t.Fatalf("UpdateFindingRetest: %v", err)
		}
		updated, err := repo.GetFindingRetest(findingID, rTie1ID)
		if err != nil {
			t.Fatalf("GetFindingRetest: %v", err)
		}
		if updated.Status != domain.RetestStatusFixed || updated.Note != newNote || !updated.TestedAt.Equal(newTime) {
			t.Fatalf("\nwanted:\nupdated retest fields\ngot:\n%+v", updated)
		}
		retests, err = repo.ListFindingRetests(findingID)
		if err != nil {
			t.Fatal(err)
		}
		if got := []uuid.UUID{retests[0].ID, retests[1].ID, retests[2].ID}; !slices.Equal(got, []uuid.UUID{rTie2ID, rLateID, rTie1ID}) {
			t.Fatalf("\nwanted:\nre-ordered retests after tested_at edit\ngot:\n%v", got)
		}

		// Delete one retest and ensure the finding and other retests remain.
		if err := repo.DeleteFindingRetest(findingID, rTie2ID); err != nil {
			t.Fatalf("DeleteFindingRetest: %v", err)
		}
		if _, err := repo.GetFindingRetest(findingID, rTie2ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}
	})

	t.Run("should allow independent request links and cascade on finding delete", func(t *testing.T) {
		repo := setupTestDB(t)
		findingA, _ := uuid.NewV7()
		findingB, _ := uuid.NewV7()
		if err := repo.SaveFinding(&domain.Finding{ID: findingA, Title: "Finding A", Severity: "High"}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveFinding(&domain.Finding{ID: findingB, Title: "Finding B", Severity: "Low"}); err != nil {
			t.Fatal(err)
		}
		reqID := capturePair(t, repo, "https://example.test/shared", "text/plain", 200)
		retestID, _ := uuid.NewV7()
		if err := repo.SaveFindingRetest(&domain.Retest{ID: retestID, FindingID: findingA, Status: domain.RetestStatusPartial, TestedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}

		// Same request can be linked to both the finding and its retest.
		if err := repo.LinkRequestToFinding(findingA, reqID); err != nil {
			t.Fatal(err)
		}
		if err := repo.LinkRequestToFindingRetest(findingA, retestID, reqID); err != nil {
			t.Fatal(err)
		}
		if err := repo.LinkRequestToFindingRetest(findingA, retestID, reqID); !errors.Is(err, domain.ErrReportingAlreadyLinked) {
			t.Fatalf("\nwanted:\nErrReportingAlreadyLinked\ngot:\n%v", err)
		}
		// Wrong finding ID is refused with sql.ErrNoRows.
		if err := repo.LinkRequestToFindingRetest(findingB, retestID, reqID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("\nwanted:\nsql.ErrNoRows for wrong finding\ngot:\n%v", err)
		}
		if err := repo.UnlinkRequestFromFindingRetest(findingA, retestID, reqID); err != nil {
			t.Fatal(err)
		}
		if err := repo.UnlinkRequestFromFindingRetest(findingA, retestID, reqID); !errors.Is(err, domain.ErrReportingNotLinked) {
			t.Fatalf("\nwanted:\nErrReportingNotLinked\ngot:\n%v", err)
		}

		// Re-link and delete finding -> retest and retest link rows cascade away.
		if err := repo.LinkRequestToFindingRetest(findingA, retestID, reqID); err != nil {
			t.Fatal(err)
		}
		if err := repo.DeleteFinding(findingA); err != nil {
			t.Fatal(err)
		}
		var retestCount, linkCount int
		if err := repo.reader.Get(&retestCount, `SELECT count(*) FROM finding_retests WHERE finding_id = ?`, findingA); err != nil || retestCount != 0 {
			t.Fatalf("\nwanted:\n0 retests after finding delete\ngot:\n%d, %v", retestCount, err)
		}
		if err := repo.reader.Get(&linkCount, `SELECT count(*) FROM finding_retest_requests WHERE retest_id = ?`, retestID); err != nil || linkCount != 0 {
			t.Fatalf("\nwanted:\n0 retest links after finding delete\ngot:\n%d, %v", linkCount, err)
		}
	})
}

func TestTrafficQuery_FindingRetests(t *testing.T) {
	t.Parallel()

	t.Run("should match retest-linked pairs and retest notes across finding queries and provenance", func(t *testing.T) {
		repo := setupTestDB(t)
		findingID, _ := uuid.NewV7()
		if err := repo.SaveFinding(&domain.Finding{
			ID:        findingID,
			Title:     "Broken object level auth",
			Severity:  "High",
			CVSSScore: 8.2,
		}); err != nil {
			t.Fatal(err)
		}
		retestID, _ := uuid.NewV7()
		if err := repo.SaveFindingRetest(&domain.Retest{
			ID:        retestID,
			FindingID: findingID,
			Status:    domain.RetestStatusFixed,
			Note:      "Confirmed patched with tenant-boundary check",
			TestedAt:  time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		origPair := capturePair(t, repo, "https://api.example.test/orig", "application/json", 200)
		retestPair := capturePair(t, repo, "https://api.example.test/retest", "application/json", 403)
		unrelatedPair := capturePair(t, repo, "https://api.example.test/other", "application/json", 200)
		if err := repo.LinkRequestToFinding(findingID, origPair); err != nil {
			t.Fatal(err)
		}
		if err := repo.LinkRequestToFindingRetest(findingID, retestID, retestPair); err != nil {
			t.Fatal(err)
		}

		ids := map[string]uuid.UUID{
			"orig":      origPair,
			"retest":    retestPair,
			"unrelated": unrelatedPair,
		}

		assertListNames(t, repo, ids, "finding by UUID", `finding = "`+findingID.String()+`"`, "retest,orig")
		assertListNames(t, repo, ids, "finding presence", `finding:*`, "retest,orig")
		assertListNames(t, repo, ids, "finding severity", `finding.severity = "high"`, "retest,orig")
		assertListNames(t, repo, ids, "finding cvss_score", `finding.cvss_score >= 8.0`, "retest,orig")
		assertListNames(t, repo, ids, "finding title text", `finding:"object level"`, "retest,orig")
		assertListNames(t, repo, ids, "finding retest note text", `finding:"tenant-boundary"`, "retest,orig")
		assertListNames(t, repo, ids, "finding retest note regex", `regex(finding, "tenant-\\w+")`, "retest,orig")
		assertListNames(t, repo, ids, "bare text searches retest note", `"tenant-boundary"`, "retest,orig")

		// Verify matched_in provenance tags retest-linked pair as "finding".
		page, err := repo.ListTraffic(domain.TrafficQuery{Text: `"tenant-boundary"`, Limit: 10})
		if err != nil {
			t.Fatalf("ListTraffic: %v", err)
		}
		if len(page.Items) != 2 {
			t.Fatalf("\nwanted:\n2 matched pairs\ngot:\n%d", len(page.Items))
		}
		for _, item := range page.Items {
			if !slices.Contains(item.MatchedIn, "finding") {
				t.Errorf("\nwanted:\nmatched_in to include finding for %s\ngot:\n%v", item.ID, item.MatchedIn)
			}
		}
	})
}
