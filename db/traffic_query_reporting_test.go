package db

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// Bare-text queries that match linked findings and linked test cases must
// return identical pages under both the index plan and the walk plan, whether
// the search index is complete or still building.
func TestTrafficRepo_BareTextReportingWalkAndIndexPlansAgree(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	ids := planPairs(t, repo, 40)
	indexCapturedTraffic(t, repo)

	// Link a finding and a test case carrying the common body term "@example.com"
	// and a unique reporting-only term to pairs whose bodies do NOT hold those terms
	// (including an in-flight pair with no response body and an older pair).
	findingID := uuid.Must(uuid.NewV7())
	if err := repo.SaveFinding(&domain.Finding{
		ID:       findingID,
		Title:    "Linked @example.com finding",
		WriteUp:  "Details for rep-only-term.",
		Severity: "high",
		Requests: []uuid.UUID{ids[5], ids[38]}, // ids[5] is in flight!
	}); err != nil {
		t.Fatalf("SaveFinding: %v", err)
	}
	tcID := uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID:       tcID,
		Title:    "Linked test case",
		Category: "Auth",
		Tags:     []string{"@example.com", "tc-only-tag"},
		Requests: []uuid.UUID{ids[16], ids[33]},
	}); err != nil {
		t.Fatalf("SaveTestCase: %v", err)
	}

	readAll := func(query string) []uuid.UUID {
		t.Helper()
		var out []uuid.UUID
		q := domain.TrafficQuery{Text: query, Limit: 5}
		for {
			page, err := repo.ListTraffic(q)
			if err != nil {
				t.Fatalf("ListTraffic(%q): %v", query, err)
			}
			for _, item := range page.Items {
				out = append(out, item.ID)
			}
			if page.NextCursor == nil {
				break
			}
			q.Cursor, q.AsOf = *page.NextCursor, page.AsOf
		}
		return out
	}

	queries := []string{
		`"@example.com"`,
		`"rep-only-term"`,
		`"tc-only-tag"`,
		`NOT "rep-only-term"`,
		`"@example.com" AND host = "b.example"`,
	}

	compare := func(t *testing.T, state string) {
		t.Helper()
		for _, query := range queries {
			repo.textPlan, repo.walkCap = textPlanIndex, 0
			want := readAll(query)
			for _, cap := range []int{1, 7, 1000} {
				repo.textPlan, repo.walkCap = textPlanWalk, cap
				if got := readAll(query); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s (%s, cap %d)\nwanted: %v\ngot:    %v", state, query, cap, want, got)
				}
			}
			repo.textPlan, repo.walkCap = textPlanAuto, 0
			if got := readAll(query); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s (%s, auto)\nwanted: %v\ngot:    %v", state, query, want, got)
			}
		}
	}

	t.Run("should agree on a complete index", func(t *testing.T) {
		compare(t, "complete index")
	})

	t.Run("should agree while the index builds", func(t *testing.T) {
		if err := repo.RebuildJob(domain.JobTrafficIndex); err != nil {
			t.Fatal(err)
		}
		// Index only a small batch so older pairs (including ids[5]) have no index row.
		if _, remaining := indexMissing(t, repo, 500); !remaining {
			t.Fatal("expected remaining unindexed pairs")
		}
		compare(t, "incomplete index")
	})
}

// Verify NULL cvss_score, NULL/malformed tags, Unicode case folding, and
// non-FTS5 independence for explicit finding and test case queries.
func TestTrafficRepo_ReportingEdgeCases(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)

	insertPair := func(path string) uuid.UUID {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now()
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: "edge.example.com", Path: path,
			Raw: []byte("GET " + path + " HTTP/1.1\r\nHost: edge.example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	pNull := insertPair("/null-score")
	pScored := insertPair("/scored")
	pBadTags := insertPair("/bad-tags")
	pUnicode := insertPair("/unicode")

	// Insert a finding with SQL NULL cvss_score directly.
	fNullID := uuid.Must(uuid.NewV7())
	if _, err := repo.writer.Exec(
		`INSERT INTO findings (id, title, cvss_score, severity) VALUES (?, ?, NULL, ?)`,
		fNullID, "Unscored Finding", "medium",
	); err != nil {
		t.Fatal(err)
	}
	if err := repo.LinkRequestToFinding(fNullID, pNull); err != nil {
		t.Fatal(err)
	}

	fScoredID := uuid.Must(uuid.NewV7())
	if err := repo.SaveFinding(&domain.Finding{
		ID: fScoredID, Title: "Café Vulnerability", CVSSScore: 7.5, Severity: "High",
		Requests: []uuid.UUID{pScored},
	}); err != nil {
		t.Fatal(err)
	}

	// Insert test cases with NULL tags and malformed JSON tags directly.
	tcNullTagsID := uuid.Must(uuid.NewV7())
	if _, err := repo.writer.Exec(
		`INSERT INTO test_cases (id, title, tags) VALUES (?, ?, NULL)`,
		tcNullTagsID, "Null Tags Case",
	); err != nil {
		t.Fatal(err)
	}
	if err := repo.LinkRequestToTestCase(tcNullTagsID, pBadTags); err != nil {
		t.Fatal(err)
	}
	tcBadTagsID := uuid.Must(uuid.NewV7())
	if _, err := repo.writer.Exec(
		`INSERT INTO test_cases (id, title, tags) VALUES (?, ?, '{not-json')`,
		tcBadTagsID, "Malformed Tags Case",
	); err != nil {
		t.Fatal(err)
	}
	if err := repo.LinkRequestToTestCase(tcBadTagsID, pBadTags); err != nil {
		t.Fatal(err)
	}

	tcUnicodeID := uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID: tcUnicodeID, Title: "Über Auth Check", Tags: []string{"Café"},
		Requests: []uuid.UUID{pUnicode},
	}); err != nil {
		t.Fatal(err)
	}

	ids := map[string]uuid.UUID{
		"n": pNull,
		"s": pScored,
		"b": pBadTags,
		"u": pUnicode,
	}

	// NULL cvss_score never matches =, <, <=, >, >=, and matches != (NOT of =).
	assertListed(t, repo, ids, `finding.cvss_score = 0`, "")
	assertListed(t, repo, ids, `finding.cvss_score >= 0`, "s")
	assertListed(t, repo, ids, `finding.cvss_score < 10`, "s")
	assertListed(t, repo, ids, `finding.cvss_score != 7.5`, "ubn")

	// NULL / malformed tags never error and match nothing on tags:* / tags:"...".
	assertListed(t, repo, ids, `test_case.tags:*`, "u")
	assertListed(t, repo, ids, `test_case.tags:"café"`, "u")
	assertListed(t, repo, ids, `test_case:"über"`, "u")
	assertListed(t, repo, ids, `finding:"café"`, "s")
	assertListed(t, repo, ids, `regex(test_case.tags, "Café")`, "u")

	// Explicit finding/test_case queries do not depend on FTS5 search index jobs,
	// so bulk selections succeed even while traffic_index is incomplete.
	if err := repo.RebuildJob(domain.JobTrafficIndex); err != nil {
		t.Fatal(err)
	}
	sel := domain.Selection{Query: &domain.SelectionQuery{Text: `finding.cvss_score >= 7.0 OR test_case.tags:"café"`, AsOf: pUnicode}}
	selected, err := repo.SelectionIncludes(sel, []uuid.UUID{pNull, pScored, pBadTags, pUnicode})
	if err != nil {
		t.Fatalf("SelectionIncludes while traffic_index incomplete: %v", err)
	}
	if want := []uuid.UUID{pScored, pUnicode}; !reflect.DeepEqual(selected, want) {
		t.Fatalf("SelectionIncludes\nwanted: %v\ngot:    %v", want, selected)
	}
}

// Verify top-level OR rewrites to UNION when all branches are index-driven,
// and stays a plain OR when a branch is negated (!=).
func TestTranslateTrafficQuery_ReportingUnionOptimization(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		`finding:"IDOR" OR host = "a.example"`,
		`regex(finding, "CVE") OR test_case:"auth"`,
		`finding.severity = "high" OR test_case.category = "Auth"`,
		`finding.cvss_score >= 7.0 OR test_case.tags:"owasp"`,
		`test_case.tags:* OR regex(test_case.tags, "^v2$")`,
	} {
		translated, err := translateTrafficQuery(noScope, query, nil, nil)
		if err != nil {
			t.Fatalf("translateTrafficQuery(noScope, %q): %v", query, err)
		}
		if !strings.HasPrefix(translated.where, "request.id IN (SELECT request.id FROM ") {
			t.Errorf("expected top-level UNION optimization for %q, got SQL: %s", query, translated.where)
		}
		if translated.text {
			t.Errorf("expected text=false for explicit reporting query %q", query)
		}
	}

	for _, query := range []string{
		`finding.severity != "info" OR host = "a.example"`,
		`finding.cvss_score != 7.0 OR host = "a.example"`,
		`test_case.category != "Auth" OR host = "a.example"`,
	} {
		translated, err := translateTrafficQuery(noScope, query, nil, nil)
		if err != nil {
			t.Fatalf("translateTrafficQuery(noScope, %q): %v", query, err)
		}
		if strings.HasPrefix(translated.where, "request.id IN (SELECT request.id FROM ") {
			t.Errorf("did not expect top-level UNION optimization for negated branch in %q, got SQL: %s", query, translated.where)
		}
	}
}
