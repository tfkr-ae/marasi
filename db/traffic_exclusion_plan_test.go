package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// A count, and the sitemap's matching set, need only index columns for a
// query on one field, so the field's index is the whole read. A
// content-type exclusion must not change that plan: it filters the
// matches, not the project. As a plain condition on content_type it made
// SQLite walk every pair up to as_of in id order, seconds on a cold 100k
// project (ticket 25).
func TestTrafficMatch_ExclusionKeepsTheQueryIndex(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	// The statistics of ledgerbench's 100k project, where a plain
	// condition on content_type read every pair.
	if _, err := repo.writer.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.writer.Exec(`DELETE FROM sqlite_stat1 WHERE tbl = 'request'`); err != nil {
		t.Fatal(err)
	}
	for index, stat := range map[string]string{
		"idx_request_length_id":        "88000 401 1",
		"idx_request_status_code_id":   "88000 267 1",
		"idx_request_path_id":          "88000 2 1",
		"idx_request_method_id":        "88000 401 1",
		"idx_request_method_nocase_id": "88000 401 1",
		"idx_request_content_type_id":  "88000 134 1",
		"idx_request_host_id":          "88000 51 1",
		"sqlite_autoindex_request_1":   "88000 1",
	} {
		if _, err := repo.writer.Exec(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES ('request', ?, ?)`, index, stat); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.writer.Exec(`ANALYZE sqlite_schema`); err != nil {
		t.Fatal(err)
	}
	repo.reloadReaderStatistics()

	for text, index := range map[string]string{
		`status_code >= 500`:       "idx_request_status_code_id",
		`host = "app.example.com"`: "idx_request_host_id",
		// method ignores case, so its equality reads the NOCASE index.
		`method = "POST"`: "idx_request_method_nocase_id",
	} {
		match, err := newTrafficMatch(noScope, text, exclusions{types: []string{"image/png", "font/*", "application/javascript"}})
		if err != nil {
			t.Fatal(err)
		}
		match.add(`id <= ?`, "ffffffff-ffff-ffff-ffff-ffffffffffff")
		for name, query := range map[string]string{
			"count":          trafficCountSQL(match),
			"matched leaves": matchedLeavesSQL(match),
		} {
			args := append(append([]any{}, match.args...), 1)
			plan := queryPlan(t, repo, query, args[:strings.Count(query, "?")]...)
			var outer string
			for _, line := range strings.Split(plan, "\n") {
				if strings.Contains(line, " request ") || strings.HasSuffix(line, " request") {
					outer = line
					break
				}
			}
			if !strings.Contains(outer, index) {
				t.Errorf("the %s of %q with an exclusion reads\n%s\nwant it to read %s first", name, text, plan, index)
			}
		}
	}
}

// Without a query, the covering-index fallback for content-type exclusions
// reads idx_request_content_type_id directly instead of touching request by
// rowid for every pair.
func TestTrafficMatch_QuerylessExclusionUsesContentTypeIndex(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	if _, err := repo.writer.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.writer.Exec(`DELETE FROM sqlite_stat1 WHERE tbl = 'request'`); err != nil {
		t.Fatal(err)
	}
	for index, stat := range map[string]string{
		"idx_request_content_type_id": "88000 134 1",
		"sqlite_autoindex_request_1":  "88000 1",
	} {
		if _, err := repo.writer.Exec(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES ('request', ?, ?)`, index, stat); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.writer.Exec(`ANALYZE sqlite_schema`); err != nil {
		t.Fatal(err)
	}
	repo.reloadReaderStatistics()

	asOf := uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
	for _, tc := range []struct {
		name    string
		sources []domain.TrafficSource
		asOf    bool
	}{
		{"types only", nil, false},
		{"types and as_of", nil, true},
		{"types, source and as_of", []domain.TrafficSource{domain.SourceArmory}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bound *uuid.UUID
			if tc.asOf {
				bound = &asOf
			}
			m := querylessIndexMatch([]string{"image/*", "font/*", "text/css"}, tc.sources, bound)
			query := trafficCountSQL(m)
			plan := queryPlan(t, repo, query, append(m.args, 100_001)...)
			if !strings.Contains(plan, "COVERING INDEX idx_request_content_type_id") {
				t.Errorf("queryless count fallback reads\n%s\nwant COVERING INDEX idx_request_content_type_id", plan)
			}
		})
	}
}
