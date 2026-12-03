package service

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// reportingQueryProject is a real SQLite project with pairs, findings, test
// cases, launchpads, and sitemap entries served through the HTTP control API.
type reportingQueryProject struct {
	repo   *db.Repository
	server *Server
	pairs  map[string]uuid.UUID
	items  map[string]uuid.UUID // findings, test cases, launchpads by name
}

func setupReportingQueryProject(t *testing.T) *reportingQueryProject {
	t.Helper()
	database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := db.NewProxyRepo(database)
	proxy := &marasi.Proxy{
		TrafficRepo:   repo,
		ReportingRepo: repo,
		LaunchpadRepo: repo,
	}
	p := &reportingQueryProject{
		repo:   repo,
		server: newTestServer(proxy, func() {}),
		pairs:  map[string]uuid.UUID{},
		items:  map[string]uuid.UUID{},
	}

	// Capture 5 pairs oldest-first: a, b, c, d, e.
	seedPairs := []struct {
		name   string
		host   string
		path   string
		status int
		body   string
		note   string
	}{
		{name: "a", host: "alpha.example.com", path: "/accounts/1", status: 200, body: "alpha payload"},
		{name: "b", host: "beta.example.com", path: "/oauth/callback", status: 200, body: "beta payload"},
		{name: "c", host: "gamma.example.com", path: "/admin/export", status: 500, body: "gamma sharedkw"},
		{name: "d", host: "delta.example.com", path: "/health", status: 200, body: "delta payload", note: "pairnote sharedkw"},
		{name: "e", host: "epsilon.example.com", path: "/public", status: 404, body: "epsilon payload"},
	}
	for _, spec := range seedPairs {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          id,
			Scheme:      "https",
			Method:      "GET",
			Host:        spec.host,
			Path:        spec.path,
			Raw:         []byte("GET " + spec.path + " HTTP/1.1\r\nHost: " + spec.host + "\r\n\r\n"),
			Metadata:    map[string]any{},
			RequestedAt: now,
		}); err != nil {
			t.Fatalf("inserting request %s: %v", spec.name, err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          id,
			Status:      fmt.Sprintf("%d OK", spec.status),
			StatusCode:  spec.status,
			ContentType: "text/plain",
			Length:      fmt.Sprintf("%d", len(spec.body)),
			Raw:         []byte(fmt.Sprintf("HTTP/1.1 %d OK\r\nContent-Type: text/plain\r\n\r\n%s", spec.status, spec.body)),
			Metadata:    map[string]any{},
			RespondedAt: now.Add(time.Millisecond),
		}); err != nil {
			t.Fatalf("inserting response %s: %v", spec.name, err)
		}
		if spec.note != "" {
			if err := repo.UpdateNote(id, spec.note); err != nil {
				t.Fatalf("noting %s: %v", spec.name, err)
			}
		}
		p.pairs[spec.name] = id
	}

	// Findings:
	// - f_idor (linked to a, c): high, 8.2, title/writeup/treatment_plan/cvss_vector
	// - f_info (linked to b, c): Info, 0.0, short ID "C1"
	// - f_unlinked (linked to NO pairs): critical, 9.8, contains "orphanfinding"
	fIDOR := uuid.Must(uuid.NewV7())
	if err := repo.SaveFinding(&domain.Finding{
		ID:            fIDOR,
		Title:         "IDOR on Account Endpoint",
		CVSSVector:    "CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:N",
		CVSSScore:     8.2,
		Severity:      "High",
		WriteUp:       "Observed CVE-2026-4242 cross-tenant leak with sharedkw in writeup.",
		TreatmentPlan: "Enforce tenant ownership check before returning account record.",
		Requests:      []uuid.UUID{p.pairs["a"], p.pairs["c"]},
	}); err != nil {
		t.Fatalf("saving f_idor: %v", err)
	}
	p.items["f_idor"] = fIDOR

	fInfo := uuid.Must(uuid.NewV7())
	if err := repo.SaveFinding(&domain.Finding{
		ID:            fInfo,
		Title:         "C1 Banner Disclosure",
		CVSSVector:    "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:N",
		CVSSScore:     0.0,
		Severity:      "info",
		WriteUp:       "Server header exposes version*build marker.",
		TreatmentPlan: "Strip version banner.",
		Requests:      []uuid.UUID{p.pairs["b"], p.pairs["c"]},
	}); err != nil {
		t.Fatalf("saving f_info: %v", err)
	}
	p.items["f_info"] = fInfo

	fUnlinked := uuid.Must(uuid.NewV7())
	if err := repo.SaveFinding(&domain.Finding{
		ID:            fUnlinked,
		Title:         "orphanfinding Critical RCE",
		CVSSVector:    "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		CVSSScore:     9.8,
		Severity:      "critical",
		WriteUp:       "Unlinked finding must never match traffic queries.",
		TreatmentPlan: "Patch immediately.",
	}); err != nil {
		t.Fatalf("saving f_unlinked: %v", err)
	}
	p.items["f_unlinked"] = fUnlinked

	// Test cases:
	// - tc_oauth (linked to b, d): category "Authentication", tags ["OWASP", "v2", "oauth-flow"]
	// - tc_admin (linked to a): category "Authorization", tags ["v20", "star*tag"]
	// - tc_notags (linked to c): category "Session Management", tags []
	// - tc_unlinked (linked to NO pairs): contains "orphantestcase"
	tcOAuth := uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID:          tcOAuth,
		Title:       "OAuth Redirect Validation",
		Description: "Verify state parameter and redirect_uri allowlist.",
		Category:    "Authentication",
		Tags:        []string{"OWASP", "v2", "oauth-flow"},
		Note:        "Retest step-42 after hotfix for sharedkw.",
		Requests:    []uuid.UUID{p.pairs["b"], p.pairs["d"]},
	}); err != nil {
		t.Fatalf("saving tc_oauth: %v", err)
	}
	p.items["tc_oauth"] = tcOAuth

	tcAdmin := uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID:          tcAdmin,
		Title:       "Admin Privilege Matrix",
		Description: "Check RBAC isolation.",
		Category:    "Authorization",
		Tags:        []string{"v20", "star*tag"},
		Note:        "Follow up with team.",
		Requests:    []uuid.UUID{p.pairs["a"]},
	}); err != nil {
		t.Fatalf("saving tc_admin: %v", err)
	}
	p.items["tc_admin"] = tcAdmin

	tcNoTags := uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID:          tcNoTags,
		Title:       "Cookie Flags",
		Description: "Check HttpOnly and Secure.",
		Category:    "Session Management",
		Tags:        []string{},
		Note:        "Pending review.",
		Requests:    []uuid.UUID{p.pairs["c"]},
	}); err != nil {
		t.Fatalf("saving tc_notags: %v", err)
	}
	p.items["tc_notags"] = tcNoTags

	tcUnlinked := uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID:          tcUnlinked,
		Title:       "orphantestcase Check",
		Description: "Not linked to any pair.",
		Category:    "Orphan",
		Tags:        []string{"orphan"},
		Note:        "Never matches traffic.",
	}); err != nil {
		t.Fatalf("saving tc_unlinked: %v", err)
	}
	p.items["tc_unlinked"] = tcUnlinked

	return p
}

func (p *reportingQueryProject) listTraffic(t *testing.T, query string) (*httptest.ResponseRecorder, []string) {
	t.Helper()
	resp := httptest.NewRecorder()
	target := "/traffic?q=" + url.QueryEscape(query)
	p.server.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, target, nil))
	if resp.Code != http.StatusOK {
		return resp, nil
	}
	var body trafficPageBody
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /traffic body: %v", err)
	}
	// /traffic returns items oldest-first on the page.
	names := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		for name, id := range p.pairs {
			if id == item.ID {
				names = append(names, name)
				break
			}
		}
	}
	return resp, names
}

func TestTrafficReportingQuery_BareText(t *testing.T) {
	t.Parallel()
	p := setupReportingQueryProject(t)

	tests := []struct {
		name  string
		query string
		want  []string // oldest-first as returned by GET /traffic
	}{
		{name: "finding title case-insensitive", query: `"idor on account"`, want: []string{"a", "c"}},
		{name: "finding writeup", query: `"cve-2026-4242"`, want: []string{"a", "c"}},
		{name: "finding treatment_plan", query: `"tenant ownership"`, want: []string{"a", "c"}},
		{name: "finding cvss_vector", query: `"PR:L/UI:N"`, want: []string{"a", "c"}},
		{name: "test case title", query: `"redirect validation"`, want: []string{"b", "d"}},
		{name: "test case description", query: `"allowlist"`, want: []string{"b", "d"}},
		{name: "test case category", query: `"session management"`, want: []string{"c"}},
		{name: "test case tags element", query: `"oauth-flow"`, want: []string{"b", "d"}},
		{name: "test case note", query: `"step-42"`, want: []string{"b", "d"}},
		{name: "unions HTTP body, pair note, finding, and test case", query: `"sharedkw"`, want: []string{"a", "b", "c", "d"}},
		{name: "unlinked finding never matches", query: `"orphanfinding"`, want: []string{}},
		{name: "unlinked test case never matches", query: `"orphantestcase"`, want: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, got := p.listTraffic(t, tc.query)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", tc.query, resp.Code, resp.Body)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", tc.query, tc.want, got)
			}
		})
	}

	t.Run("should enforce 3-character minimum on bare text", func(t *testing.T) {
		resp, _ := p.listTraffic(t, `"v2"`)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("wanted 400, got %d %s", resp.Code, resp.Body)
		}
		var errBody invalidQuery
		if err := json.Unmarshal(resp.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("decoding error body: %v", err)
		}
		if errBody.Error != "invalid_query" || !strings.Contains(errBody.Message, "shorter than 3 characters") || errBody.Position != 1 {
			t.Fatalf("unexpected error body: %+v", errBody)
		}
	})

	t.Run("should reflect finding and test case edits, links, and unlinks immediately", func(t *testing.T) {
		// Initially e has no finding or test case containing "freshneedle".
		resp, got := p.listTraffic(t, `"freshneedle"`)
		if resp.Code != http.StatusOK || len(got) != 0 {
			t.Fatalf("before edit: wanted [], got %d %v", resp.Code, got)
		}

		// Edit f_unlinked to include "freshneedle" — still unlinked, so still 0 pairs.
		w := requestControlAPI(p.server, http.MethodPost, "/finding/"+p.items["f_unlinked"].String(), `{"writeup":"contains freshneedle"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("updating finding: %d %s", w.Code, w.Body)
		}
		_, got = p.listTraffic(t, `"freshneedle"`)
		if len(got) != 0 {
			t.Fatalf("still unlinked: wanted [], got %v", got)
		}

		// Link e to f_unlinked -> immediately visible.
		w = requestControlAPI(p.server, http.MethodPost, "/finding/"+p.items["f_unlinked"].String()+"/traffic", fmt.Sprintf(`{"id":%q}`, p.pairs["e"]))
		if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
			t.Fatalf("linking finding: %d %s", w.Code, w.Body)
		}
		_, got = p.listTraffic(t, `"freshneedle"`)
		if want := []string{"e"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("after link: wanted %v, got %v", want, got)
		}

		// Unlink e from f_unlinked -> immediately gone.
		w = requestControlAPI(p.server, http.MethodDelete, "/finding/"+p.items["f_unlinked"].String()+"/traffic/"+p.pairs["e"].String(), "")
		if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
			t.Fatalf("unlinking finding: %d %s", w.Code, w.Body)
		}
		_, got = p.listTraffic(t, `"freshneedle"`)
		if len(got) != 0 {
			t.Fatalf("after unlink: wanted [], got %v", got)
		}

		// Same immediate consistency for test case edit, link, and unlink.
		w = requestControlAPI(p.server, http.MethodPost, "/test-case/"+p.items["tc_unlinked"].String(), `{"note":"contains tcneedle"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("updating test case: %d %s", w.Code, w.Body)
		}
		_, got = p.listTraffic(t, `"tcneedle"`)
		if len(got) != 0 {
			t.Fatalf("unlinked test case: wanted [], got %v", got)
		}
		w = requestControlAPI(p.server, http.MethodPost, "/test-case/"+p.items["tc_unlinked"].String()+"/traffic", fmt.Sprintf(`{"id":%q}`, p.pairs["e"]))
		if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
			t.Fatalf("linking test case: %d %s", w.Code, w.Body)
		}
		_, got = p.listTraffic(t, `"tcneedle"`)
		if want := []string{"e"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("after test case link: wanted %v, got %v", want, got)
		}
		w = requestControlAPI(p.server, http.MethodDelete, "/test-case/"+p.items["tc_unlinked"].String()+"/traffic/"+p.pairs["e"].String(), "")
		if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
			t.Fatalf("unlinking test case: %d %s", w.Code, w.Body)
		}
		_, got = p.listTraffic(t, `"tcneedle"`)
		if len(got) != 0 {
			t.Fatalf("after test case unlink: wanted [], got %v", got)
		}
	})
}

func (p *reportingQueryProject) expand(query string) string {
	for name, id := range p.items {
		query = strings.ReplaceAll(query, "<"+name+">", id.String())
	}
	return query
}

func TestTrafficReportingQuery_FindingFields(t *testing.T) {
	t.Parallel()
	p := setupReportingQueryProject(t)

	tests := []struct {
		name  string
		query string
		want  []string // oldest-first
	}{
		// Existing link forms unchanged
		{name: "exact uuid", query: `finding = "<f_idor>"`, want: []string{"a", "c"}},
		{name: "not equal uuid", query: `finding != "<f_idor>"`, want: []string{"b", "d", "e"}},
		{name: "presence", query: `finding:*`, want: []string{"a", "b", "c"}},
		{name: "negated presence", query: `NOT finding:*`, want: []string{"d", "e"}},

		// finding:"..." text search (no 3-char minimum)
		{name: "finding text title case-insensitive", query: `finding:"idor"`, want: []string{"a", "c"}},
		{name: "finding text writeup", query: `finding:"cross-tenant"`, want: []string{"a", "c"}},
		{name: "finding text treatment_plan", query: `finding:"tenant ownership"`, want: []string{"a", "c"}},
		{name: "finding text cvss_vector", query: `finding:"AV:N/AC:L/PR:L"`, want: []string{"a", "c"}},
		{name: "finding short term (<3 chars)", query: `finding:"C1"`, want: []string{"b", "c"}},
		{name: "finding quoted literal asterisk searches text", query: `finding:"*"`, want: []string{"b", "c"}},
		{name: "finding unquoted short word", query: `finding:c1`, want: []string{"b", "c"}},
		{name: "finding text does not match unlinked", query: `finding:"orphanfinding"`, want: []string{}},
		{name: "negated finding text", query: `NOT finding:"C1"`, want: []string{"a", "d", "e"}},

		// regex(finding, ...) (no 3-char literal minimum)
		{name: "regex finding CVE pattern", query: `regex(finding, "CVE-202\\d-\\d+")`, want: []string{"a", "c"}},
		{name: "regex finding short pattern without 3-char literal", query: `regex(finding, "C\\d")`, want: []string{"b", "c"}},
		{name: "regex finding case-sensitive", query: `regex(finding, "idor")`, want: []string{}},
		{name: "regex finding case-insensitive flag", query: `regex(finding, "(?i)idor")`, want: []string{"a", "c"}},
		{name: "regex finding cvss_vector", query: `regex(finding, "^CVSS:3\\.1/.*PR:L")`, want: []string{"a", "c"}},

		// finding.severity (=, != ASCII case-insensitive, * wildcards, regex)
		{name: "severity exact lower matches High", query: `finding.severity = "high"`, want: []string{"a", "c"}},
		{name: "severity exact upper matches info", query: `finding.severity = "INFO"`, want: []string{"b", "c"}},
		{name: "severity unquoted", query: `finding.severity = high`, want: []string{"a", "c"}},
		{name: "severity trailing wildcard", query: `finding.severity = "hi*"`, want: []string{"a", "c"}},
		{name: "severity leading wildcard", query: `finding.severity = "*fo"`, want: []string{"b", "c"}},
		{name: "severity both wildcards", query: `finding.severity = "*IG*"`, want: []string{"a", "c"}},
		{name: "severity star matches any linked finding", query: `finding.severity = "*"`, want: []string{"a", "b", "c"}},
		{name: "severity not equal is NOT of equal", query: `finding.severity != "info"`, want: []string{"a", "d", "e"}},
		{name: "severity not equal combined with finding:*", query: `finding:* AND finding.severity != "info"`, want: []string{"a"}},
		{name: "severity unlinked critical never matches", query: `finding.severity = "critical"`, want: []string{}},
		{name: "regex severity case-sensitive", query: `regex(finding.severity, "^High$")`, want: []string{"a", "c"}},
		{name: "regex severity case-insensitive", query: `regex(finding.severity, "(?i)^(high|info)$")`, want: []string{"a", "b", "c"}},

		// finding.cvss_score (=, !=, <, <=, >, >= with int and decimal)
		{name: "cvss_score equal decimal", query: `finding.cvss_score = 8.2`, want: []string{"a", "c"}},
		{name: "cvss_score equal integer zero", query: `finding.cvss_score = 0`, want: []string{"b", "c"}},
		{name: "cvss_score equal decimal zero", query: `finding.cvss_score = 0.0`, want: []string{"b", "c"}},
		{name: "cvss_score not equal is NOT of equal", query: `finding.cvss_score != 8.2`, want: []string{"b", "d", "e"}},
		{name: "cvss_score gte decimal", query: `finding.cvss_score >= 7.0`, want: []string{"a", "c"}},
		{name: "cvss_score gte integer", query: `finding.cvss_score >= 8`, want: []string{"a", "c"}},
		{name: "cvss_score gt boundary", query: `finding.cvss_score > 8.2`, want: []string{}},
		{name: "cvss_score lte boundary", query: `finding.cvss_score <= 8.2`, want: []string{"a", "b", "c"}},
		{name: "cvss_score lt decimal", query: `finding.cvss_score < 7.0`, want: []string{"b", "c"}},
		{name: "cvss_score unlinked 9.8 never matches", query: `finding.cvss_score >= 9.0`, want: []string{}},

		// Top-level OR (UNION path) and compound queries
		{name: "OR across finding fields and host", query: `finding.severity = "high" OR host = "epsilon.example.com"`, want: []string{"a", "c", "e"}},
		{name: "OR across finding text and cvss_score", query: `finding:"C1" OR finding.cvss_score >= 8.0`, want: []string{"a", "b", "c"}},
		{name: "OR across regex finding and host", query: `regex(finding, "C\\d") OR host = "delta.example.com"`, want: []string{"b", "c", "d"}},
		{name: "OR with negated severity keeps non-union semantics", query: `finding.severity != "high" OR host = "alpha.example.com"`, want: []string{"a", "b", "d", "e"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := p.expand(tc.query)
			resp, got := p.listTraffic(t, q)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", q, resp.Code, resp.Body)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", q, tc.want, got)
			}
		})
	}
}

func TestTrafficReportingQuery_TestCaseFields(t *testing.T) {
	t.Parallel()
	p := setupReportingQueryProject(t)

	tests := []struct {
		name  string
		query string
		want  []string // oldest-first
	}{
		// Existing link forms unchanged
		{name: "exact uuid", query: `test_case = "<tc_oauth>"`, want: []string{"b", "d"}},
		{name: "not equal uuid", query: `test_case != "<tc_oauth>"`, want: []string{"a", "c", "e"}},
		{name: "presence", query: `test_case:*`, want: []string{"a", "b", "c", "d"}},
		{name: "negated presence", query: `NOT test_case:*`, want: []string{"e"}},

		// test_case:"..." text search (no 3-char minimum)
		{name: "test_case text title case-insensitive", query: `test_case:"oauth"`, want: []string{"b", "d"}},
		{name: "test_case text description", query: `test_case:"rbac isolation"`, want: []string{"a"}},
		{name: "test_case text category", query: `test_case:"session management"`, want: []string{"c"}},
		{name: "test_case text tag substring", query: `test_case:"flow"`, want: []string{"b", "d"}},
		{name: "test_case text note", query: `test_case:"step-42"`, want: []string{"b", "d"}},
		{name: "test_case short term (<3 chars)", query: `test_case:"v2"`, want: []string{"a", "b", "d"}}, // matches tag "v2" and "v20" as substring
		{name: "test_case quoted literal asterisk searches text", query: `test_case:"*"`, want: []string{"a"}},
		{name: "test_case unquoted short word", query: `test_case:v2`, want: []string{"a", "b", "d"}},
		{name: "test_case text does not match unlinked", query: `test_case:"orphantestcase"`, want: []string{}},
		{name: "negated test_case text", query: `NOT test_case:"oauth"`, want: []string{"a", "c", "e"}},

		// regex(test_case, ...) (no 3-char literal minimum)
		{name: "regex test_case note pattern", query: `regex(test_case, "step-\\d+")`, want: []string{"b", "d"}},
		{name: "regex test_case short pattern without 3-char literal", query: `regex(test_case, "^v\\d$")`, want: []string{"b", "d"}},
		{name: "regex test_case case-sensitive", query: `regex(test_case, "RBAC")`, want: []string{"a"}},
		{name: "regex test_case case-sensitive miss", query: `regex(test_case, "rbac")`, want: []string{}},
		{name: "regex test_case tag element", query: `regex(test_case, "star\\*tag")`, want: []string{"a"}},

		// test_case.category (=, != exact case with leading/trailing * wildcards, regex)
		{name: "category exact match", query: `test_case.category = "Authentication"`, want: []string{"b", "d"}},
		{name: "category exact case miss", query: `test_case.category = "authentication"`, want: []string{}},
		{name: "category trailing wildcard", query: `test_case.category = "Auth*"`, want: []string{"a", "b", "d"}},
		{name: "category leading wildcard", query: `test_case.category = "*Management"`, want: []string{"c"}},
		{name: "category both wildcards", query: `test_case.category = "*tion*"`, want: []string{"a", "b", "d"}},
		{name: "category star matches any linked test case", query: `test_case.category = "*"`, want: []string{"a", "b", "c", "d"}},
		{name: "category not equal is NOT of equal", query: `test_case.category != "Authentication"`, want: []string{"a", "c", "e"}},
		{name: "category unlinked never matches", query: `test_case.category = "Orphan"`, want: []string{}},
		{name: "regex category", query: `regex(test_case.category, "^Auth(entication|orization)$")`, want: []string{"a", "b", "d"}},
		{name: "regex category short pattern", query: `regex(test_case.category, "M")`, want: []string{"c"}},

		// test_case.tags (:", :*, regex)
		{name: "tags case-insensitive match", query: `test_case.tags:"owasp"`, want: []string{"b", "d"}},
		{name: "tags exact element match short tag v2 excludes v20", query: `test_case.tags:"v2"`, want: []string{"b", "d"}},
		{name: "tags unquoted short tag", query: `test_case.tags:v20`, want: []string{"a"}},
		{name: "tags partial non-element does not match", query: `test_case.tags:"oauth"`, want: []string{}},
		{name: "tags presence excludes test case with empty tags", query: `test_case.tags:*`, want: []string{"a", "b", "d"}},
		{name: "negated tags presence", query: `NOT test_case.tags:*`, want: []string{"c", "e"}},
		{name: "tags quoted asterisk searches literal tag", query: `test_case.tags:"*"`, want: []string{}},
		{name: "tags unlinked never matches", query: `test_case.tags:"orphan"`, want: []string{}},
		{name: "regex tags short pattern", query: `regex(test_case.tags, "^v\\d+$")`, want: []string{"a", "b", "d"}},
		{name: "regex tags case-insensitive", query: `regex(test_case.tags, "(?i)^owasp$")`, want: []string{"b", "d"}},
		{name: "regex tags partial element", query: `regex(test_case.tags, "flow")`, want: []string{"b", "d"}},

		// Top-level OR (UNION path) and compound queries
		{name: "OR across test_case fields and finding", query: `test_case.tags:"v2" OR finding.cvss_score >= 8.0`, want: []string{"a", "b", "c", "d"}},
		{name: "OR across test_case.category and host", query: `test_case.category = "Authorization" OR host = "epsilon.example.com"`, want: []string{"a", "e"}},
		{name: "OR across regex test_case.tags and test_case text", query: `regex(test_case.tags, "^v2$") OR test_case:"Cookie"`, want: []string{"b", "c", "d"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := p.expand(tc.query)
			resp, got := p.listTraffic(t, q)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", q, resp.Code, resp.Body)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", q, tc.want, got)
			}
		})
	}
}

func TestTrafficReportingQuery_ErrorsAndValidate(t *testing.T) {
	t.Parallel()
	p := setupReportingQueryProject(t)
	noProjectServer := newTestServer(&marasi.Proxy{}, func() {})

	cases := []struct {
		query    string
		message  string
		position int
	}{
		{query: `finding:""`, message: `text term cannot be empty`, position: 9},
		{query: `finding.unknown = "x"`, message: `field "finding" has no member "unknown"`, position: 1},
		{query: `finding.severity:"high"`, message: `operator : is not supported on finding.severity`, position: 1},
		{query: `finding.severity > "high"`, message: `operator > is not supported on finding.severity`, position: 1},
		{query: `finding.severity = 5`, message: `finding.severity needs a text value`, position: 20},
		{query: `finding.cvss_score = "7.0"`, message: `finding.cvss_score needs a number`, position: 22},
		{query: `finding.cvss_score:*`, message: `operator : is not supported on finding.cvss_score`, position: 1},
		{query: `regex(finding.cvss_score, "7")`, message: `regex is not supported on finding.cvss_score`, position: 7},
		{query: `test_case:""`, message: `text term cannot be empty`, position: 11},
		{query: `test_case.unknown = "x"`, message: `field "test_case" has no member "unknown"`, position: 1},
		{query: `test_case.category:"Auth"`, message: `operator : is not supported on test_case.category`, position: 1},
		{query: `test_case.category = 5`, message: `test_case.category needs a text value`, position: 22},
		{query: `test_case.tags = "owasp"`, message: `operator = is not supported on test_case.tags`, position: 1},
		{query: `test_case.tags:""`, message: `tag cannot be empty`, position: 16},
		{query: `host = "a" AND test_case.tags = "v2"`, message: `operator = is not supported on test_case.tags`, position: 16},
		{query: `host = "a" AND regex(finding, "(")`, message: `error parsing regexp`, position: 31},
	}

	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			escaped := url.QueryEscape(tc.query)

			listResp, _ := p.listTraffic(t, tc.query)
			if listResp.Code != http.StatusBadRequest {
				t.Fatalf("GET /traffic?q=%s: wanted 400, got %d %s", tc.query, listResp.Code, listResp.Body)
			}
			var errBody invalidQuery
			if err := json.Unmarshal(listResp.Body.Bytes(), &errBody); err != nil {
				t.Fatalf("decoding error body: %v", err)
			}
			if errBody.Error != "invalid_query" || !strings.Contains(errBody.Message, tc.message) || errBody.Position != tc.position {
				t.Fatalf("GET /traffic?q=%s\nwanted: invalid_query containing %q at %d\ngot: %+v", tc.query, tc.message, tc.position, errBody)
			}

			valOpen := httptest.NewRecorder()
			p.server.ServeHTTP(valOpen, httptest.NewRequest(http.MethodGet, "/traffic/query?q="+escaped, nil))
			if valOpen.Code != http.StatusBadRequest || valOpen.Body.String() != listResp.Body.String() {
				t.Fatalf("GET /traffic/query (open)\nwanted: 400 %s\ngot: %d %s", listResp.Body, valOpen.Code, valOpen.Body)
			}

			valClosed := httptest.NewRecorder()
			noProjectServer.ServeHTTP(valClosed, httptest.NewRequest(http.MethodGet, "/traffic/query?q="+escaped, nil))
			if valClosed.Code != http.StatusBadRequest || valClosed.Body.String() != listResp.Body.String() {
				t.Fatalf("GET /traffic/query (no project)\nwanted: 400 %s\ngot: %d %s", listResp.Body, valClosed.Code, valClosed.Body)
			}
		})
	}

	// Valid new queries return 204 on GET /traffic/query even with no project open.
	for _, valid := range []string{
		`finding:"C1"`,
		`regex(finding, "CVE-\\d+")`,
		`finding.severity = "high" AND finding.cvss_score >= 7.0`,
		`test_case:"v2" AND test_case.category = "Auth*" AND test_case.tags:"v2"`,
		`test_case.tags:* AND regex(test_case.tags, "^v\\d")`,
	} {
		t.Run("valid "+valid, func(t *testing.T) {
			w := httptest.NewRecorder()
			noProjectServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/traffic/query?q="+url.QueryEscape(valid), nil))
			if w.Code != http.StatusNoContent {
				t.Fatalf("GET /traffic/query?q=%s (no project): wanted 204, got %d %s", valid, w.Code, w.Body)
			}
		})
	}
}

func TestTrafficReportingQuery_AllTrafficBackedEndpoints(t *testing.T) {
	t.Parallel()
	p := setupReportingQueryProject(t)

	// Build sitemap so sitemap endpoints return nodes.
	for {
		_, remaining, err := p.repo.RunJobBatch(domain.JobSitemap, 1<<20)
		if err != nil {
			t.Fatalf("building sitemap: %v", err)
		}
		if !remaining {
			break
		}
	}

	// Create a launchpad containing pairs a, b, e.
	lpID, err := p.repo.CreateLaunchpad("reporting-lp", "")
	if err != nil {
		t.Fatalf("CreateLaunchpad: %v", err)
	}
	for _, name := range []string{"a", "b", "e"} {
		if err := p.repo.LinkRequestToLaunchpad(p.pairs[name], lpID); err != nil {
			t.Fatalf("LinkRequestToLaunchpad(%s): %v", name, err)
		}
	}

	// Query matching pairs a, b, c (f_idor: a,c; tc_oauth tags "v2": b,d -> combined with finding:* gives a,b,c).
	query := `finding.severity = "high" OR test_case.tags:"v2"` // matches a, b, c, d

	// 1. GET /traffic
	resp, gotList := p.listTraffic(t, query)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /traffic: %d %s", resp.Code, resp.Body)
	}
	if want := []string{"a", "b", "c", "d"}; !reflect.DeepEqual(gotList, want) {
		t.Fatalf("GET /traffic\nwanted: %v\ngot: %v", want, gotList)
	}

	// 2. GET /traffic/count
	countResp := httptest.NewRecorder()
	p.server.ServeHTTP(countResp, httptest.NewRequest(http.MethodGet, "/traffic/count?q="+url.QueryEscape(query), nil))
	if countResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/count: %d %s", countResp.Code, countResp.Body)
	}
	var countBody struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(countResp.Body.Bytes(), &countBody); err != nil {
		t.Fatalf("decoding count: %v", err)
	}
	if countBody.Count != 4 {
		t.Fatalf("GET /traffic/count: wanted 4, got %d", countBody.Count)
	}

	// 3. GET /traffic/count/by-field
	fieldResp := httptest.NewRecorder()
	p.server.ServeHTTP(fieldResp, httptest.NewRequest(http.MethodGet, "/traffic/count/by-field?field=status_code&q="+url.QueryEscape(query), nil))
	if fieldResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/count/by-field: %d %s", fieldResp.Code, fieldResp.Body)
	}
	var fieldBody trafficFieldCounts
	if err := json.Unmarshal(fieldResp.Body.Bytes(), &fieldBody); err != nil {
		t.Fatalf("decoding count/by-field: %v", err)
	}
	// a(200), b(200), c(500), d(200) -> 200:3, 500:1
	gotByCode := map[string]int{}
	for _, c := range fieldBody.Items {
		gotByCode[c.Value] = c.Count
	}
	if want := map[string]int{"200": 3, "500": 1}; !reflect.DeepEqual(gotByCode, want) {
		t.Fatalf("GET /traffic/count/by-field\nwanted: %v\ngot: %v", want, gotByCode)
	}

	// 4. GET /traffic/sitemap (scope=matching)
	asOf := p.pairs["e"].String()
	smResp := httptest.NewRecorder()
	p.server.ServeHTTP(smResp, httptest.NewRequest(http.MethodGet, "/traffic/sitemap?scope=matching&as_of="+asOf+"&q="+url.QueryEscape(query), nil))
	if smResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/sitemap: %d %s", smResp.Code, smResp.Body)
	}
	var smBody struct {
		Items []struct {
			Name     string `json:"name"`
			Matching *int64 `json:"matching"`
		} `json:"items"`
	}
	if err := json.Unmarshal(smResp.Body.Bytes(), &smBody); err != nil {
		t.Fatalf("decoding sitemap: %v", err)
	}
	if len(smBody.Items) != 4 {
		t.Fatalf("GET /traffic/sitemap matching origins: wanted 4, got %d (%+v)", len(smBody.Items), smBody.Items)
	}

	// 5. POST /traffic/sitemap/levels
	levelsReq := fmt.Sprintf(`{"nodes":[""],"scope":"matching","selection":{"query":%q,"as_of":%q}}`, query, asOf)
	levelsResp := requestControlAPI(p.server, http.MethodPost, "/traffic/sitemap/levels", levelsReq)
	if levelsResp.Code != http.StatusOK {
		t.Fatalf("POST /traffic/sitemap/levels: %d %s", levelsResp.Code, levelsResp.Body)
	}
	var levelsBody sitemapLevelsBody
	if err := json.Unmarshal(levelsResp.Body.Bytes(), &levelsBody); err != nil {
		t.Fatalf("decoding sitemap/levels: %v", err)
	}
	if len(levelsBody.Levels) != 1 || len(levelsBody.Levels[0].Items) != 4 {
		t.Fatalf("POST /traffic/sitemap/levels: wanted 4 matching origins, got %+v", levelsBody.Levels)
	}

	// 6. POST /traffic/bulk/highlight
	bulkBody := fmt.Sprintf(`{"selection":{"query":%q,"as_of":%q},"highlight":3}`, `finding.cvss_score >= 8.0`, asOf)
	bulkResp := requestControlAPI(p.server, http.MethodPost, "/traffic/bulk/highlight", bulkBody)
	if bulkResp.Code != http.StatusOK {
		t.Fatalf("POST /traffic/bulk/highlight: %d %s", bulkResp.Code, bulkResp.Body)
	}
	var bulkResult struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(bulkResp.Body.Bytes(), &bulkResult); err != nil {
		t.Fatalf("decoding bulk highlight: %v", err)
	}
	if bulkResult.Count != 2 { // pairs a and c
		t.Fatalf("POST /traffic/bulk/highlight: wanted count 2, got %d", bulkResult.Count)
	}

	// 7. GET /launchpad/{id}?q=...
	lpResp := httptest.NewRecorder()
	p.server.ServeHTTP(lpResp, httptest.NewRequest(http.MethodGet, "/launchpad/"+lpID.String()+"?q="+url.QueryEscape(query), nil))
	if lpResp.Code != http.StatusOK {
		t.Fatalf("GET /launchpad/{id}: %d %s", lpResp.Code, lpResp.Body)
	}
	var lpBody struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(lpResp.Body.Bytes(), &lpBody); err != nil {
		t.Fatalf("decoding launchpad items: %v", err)
	}
	// Launchpad has a, b, e; query matches a, b, c, d -> intersection is a, b.
	gotLP := make([]uuid.UUID, len(lpBody.Items))
	for i, item := range lpBody.Items {
		gotLP[i] = item.ID
	}
	if want := []uuid.UUID{p.pairs["a"], p.pairs["b"]}; !reflect.DeepEqual(gotLP, want) {
		t.Fatalf("GET /launchpad/{id}?q=...\nwanted: %v\ngot: %v", want, gotLP)
	}
}
