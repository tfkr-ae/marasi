package db

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// planPairs captures pairs for the text plan tests, oldest first: an
// e-mail address at example.com in about 40% of bodies, a term only the
// oldest 20 pairs hold, a rare term, a repeated-trigram term, compressed
// bodies, notes, varied hosts, types and lengths, and pairs in flight.
func planPairs(t *testing.T, repo *Repository, n int) []uuid.UUID {
	t.Helper()
	hosts := []string{"a.example", "b.example", "c.test", "d.test"}
	types := []string{"application/json", "text/plain", "image/png", "text/html"}
	var ids []uuid.UUID
	for i := range n {
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		host := hosts[i%len(hosts)]
		err = repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: host, Path: fmt.Sprintf("/p%d", i),
			Raw:      []byte(fmt.Sprintf("GET /p%d HTTP/1.1\r\nHost: %s\r\n\r\n", i, host)),
			Metadata: map[string]any{}, RequestedAt: time.Now(),
		})
		if err != nil {
			t.Fatalf("inserting request %d: %v", i, err)
		}
		ids = append(ids, id)
		if i%11 == 5 {
			continue // in flight
		}
		var body strings.Builder
		fmt.Fprintf(&body, "pair %d says hello", i)
		if (i*7)%10 < 4 {
			fmt.Fprintf(&body, " from user%d.name@example.com", i%3)
		}
		if i < 20 {
			body.WriteString(" cluster-term")
		}
		if i == 13 || i == 61 {
			body.WriteString(" quokkaventure")
		}
		if i%6 == 0 {
			body.WriteString(" aaaaaa")
		}
		contentType := types[i%len(types)]
		head := "HTTP/1.1 200 OK\r\nContent-Type: " + contentType + "\r\n"
		text := body.String()
		if i%5 == 0 {
			head += "Content-Encoding: gzip\r\n"
			text = encode(t, text, "gzip")
		}
		err = repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200 + i%3, ContentType: contentType,
			Length: strconv.Itoa(len(text) + i%4), Raw: []byte(head + "\r\n" + text),
			Metadata: map[string]any{}, RespondedAt: time.Now(),
		})
		if err != nil {
			t.Fatalf("inserting response %d: %v", i, err)
		}
		if i%9 == 0 {
			if err := repo.UpdateNote(id, "noted for user9.name@example.com"); err != nil {
				t.Fatal(err)
			}
		}
	}
	return ids
}

// planQueries are the query shapes the plan tests read under both plans.
var planQueries = []string{
	`regex(response_body, "\\w+\\.\\w+@example\\.com")`,
	`regex(response_body, "(?i)USER\\d\\.NAME@EXAMPLE")`,
	`response_body:"@example.com"`,
	`"name@example.com"`,
	`"cluster-term"`,
	`regex(response_body, "cluster-\\w+")`,
	`"quokkaventure"`,
	`response_body:"aaaaaa"`,
	`response_head:"content-type: application/json"`,
	`NOT regex(response_body, "@example\\.com")`,
	`NOT "cluster-term"`,
	`"@example.com" AND host = "a.example"`,
	`regex(response_body, "@example\\.com") OR host = "c.test"`,
	`regex(response_body, "@example\\.com") OR "cluster-term"`,
	`(response_body:"@example.com" OR status_code = 201) AND NOT host = "d.test"`,
}

// planTranscript reads every query shape and returns what each read
// returned, one line per read.
func planTranscript(t *testing.T, repo *Repository, asOf uuid.UUID, after uuid.UUID) string {
	t.Helper()
	var out strings.Builder
	ids := func(items []*domain.RequestResponseSummary) string {
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = item.ID.String()[24:]
		}
		return strings.Join(parts, ",")
	}
	for _, text := range planQueries {
		for _, orderBy := range []string{"", "host", "status_code", "content_type desc", "length desc", "number desc"} {
			for _, exclusion := range [][]string{nil, {"image/png"}} {
				for _, limit := range []int{5} {
					q := domain.TrafficQuery{Text: text, OrderBy: orderBy, Exclusion: exclusion, Limit: limit}
					fmt.Fprintf(&out, "%s | %q | %v | %d:", text, orderBy, exclusion, limit)
					var last *string
					for page := 0; ; page++ {
						got, err := repo.ListTraffic(q)
						if err != nil {
							t.Fatalf("%+v\nwanted:\nnil\ngot:\n%v", q, err)
						}
						fmt.Fprintf(&out, " [%s] %v", ids(got.Items), got.Complete)
						if got.NextCursor == nil {
							break
						}
						last = got.NextCursor
						q.Cursor, q.AsOf = *got.NextCursor, got.AsOf
					}
					// Backward from the last page's cursor.
					if last != nil {
						back := q
						back.Cursor, back.Direction = *last, domain.Backward
						got, err := repo.ListTraffic(back)
						if err != nil {
							t.Fatal(err)
						}
						fmt.Fprintf(&out, " back [%s]", ids(got.Items))
					}
					out.WriteString("\n")
				}
			}
		}
		older := domain.TrafficQuery{Text: text, Limit: 5, AsOf: &asOf}
		got, err := repo.ListTraffic(older)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s as_of: [%s]\n", text, ids(got.Items))

		count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text})
		if err != nil {
			t.Fatal(err)
		}
		since, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text, After: &after})
		if err != nil {
			t.Fatal(err)
		}
		fields, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Text: text, Field: "status_code"})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s count %d after %d %v by status_code:", text, count.Count, since.Count, count.Complete)
		for _, field := range fields.Counts {
			fmt.Fprintf(&out, " %s=%d", field.Value, field.Count)
		}
		every, err := repo.ListTraffic(domain.TrafficQuery{Text: text, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		selected, err := repo.SelectionIncludes(domain.Selection{Query: &domain.SelectionQuery{Text: text, AsOf: *every.AsOf}}, idsOf(every.Items))
		switch {
		case errors.Is(err, domain.ErrSelectionIncomplete):
			out.WriteString(" selection incomplete\n")
		case err != nil:
			t.Fatal(err)
		default:
			if len(selected) != len(every.Items) {
				t.Fatalf("%s\nwanted:\na selection of the %d listed pairs\ngot:\n%d", text, len(every.Items), len(selected))
			}
			if count.Count != len(every.Items) {
				t.Fatalf("%s\nwanted:\na count of the %d listed pairs\ngot:\n%d", text, len(every.Items), count.Count)
			}
			fmt.Fprintf(&out, " selection %d\n", len(selected))
		}
	}
	return out.String()
}

// Both text plans return the same pairs for every read, whether the index
// is complete or still building, and however the walk's window falls.
func TestTrafficRepo_TextPlansAgree(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		// It reads from one goroutine, so the race detector finds nothing
		// here, and it slows SQLite about 25 times: 29 s becomes about 12 minutes. CI's test-norace
		// job runs it.
		t.Skip("one goroutine sweeping every read shape; the race detector only slows it")
	}
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := planPairs(t, repo, 90)
	indexCapturedTraffic(t, repo)
	asOf, after := ids[60], ids[30]

	compare := func(t *testing.T, state string) {
		t.Helper()
		repo.textPlan, repo.walkCap = textPlanIndex, 0
		want := planTranscript(t, repo, asOf, after)
		for _, cap := range []int{1, 7, 1000} {
			repo.textPlan, repo.walkCap = textPlanWalk, cap
			if got := planTranscript(t, repo, asOf, after); got != want {
				t.Fatalf("%s, a window of %d pairs\nwanted:\n%s\ngot:\n%s", state, cap, want, got)
			}
		}
		repo.textPlan, repo.walkCap = textPlanAuto, 0
		if got := planTranscript(t, repo, asOf, after); got != want {
			t.Fatalf("%s, the chosen plan\nwanted:\n%s\ngot:\n%s", state, want, got)
		}
	}

	t.Run("should agree on a complete index", func(t *testing.T) { compare(t, "complete index") })

	t.Run("should agree while the index builds", func(t *testing.T) {
		if err := repo.RebuildJob(domain.JobTrafficIndex); err != nil {
			t.Fatal(err)
		}
		// Index the newest pairs only, as the build does first.
		if _, remaining := indexMissing(t, repo, 2000); !remaining {
			t.Fatal("\nwanted:\npairs left to index\ngot:\nnone")
		}
		if indexComplete(t, repo) {
			t.Fatal("\nwanted:\nan incomplete index\ngot:\ncomplete")
		}
		compare(t, "index building")
	})
}

// The auto plan walks a common literal and keeps the index plan for a rare
// one.
func TestTrafficRepo_TextPlanChoosesByDensity(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	planPairs(t, repo, 90)
	indexCapturedTraffic(t, repo)

	for query, want := range map[string]bool{
		`regex(response_body, "\\w+\\.\\w+@example\\.com")`: true,
		`response_body:"@example.com"`:                      true,
		`"name@example.com"`:                                true,
		`"quokkaventure"`:                                   false,
		`regex(response_body, "quokka\\w+")`:                false,
		`note:"example.com"`:                                false,
		`host = "a.example"`:                                false,
		// Each branch of a UNION drives its own read from the index.
		`response_body:"@example.com" OR host = "c.test"`: false,
	} {
		t.Run(query, func(t *testing.T) {
			match, err := newTrafficMatch(noScope, query, nil)
			if err != nil {
				t.Fatal(err)
			}
			planner, err := repo.textPlanner(t.Context(), domain.TrafficQuery{Text: query, Limit: 10}, match)
			if err != nil {
				t.Fatal(err)
			}
			if got := planner != nil; got != want {
				t.Fatalf("\nwanted:\nwalks %v\ngot:\nwalks %v", want, got)
			}
		})
	}
}

// A required literal rejects a text before the regex runs, but never a text
// the pattern matches.
func TestRequiredLiterals(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string][]string{
		`\w+@example\.com`:      {"@example.com"},
		`card=\d{16}`:           {"card="},
		`(token|secret)=\w+`:    {"="},
		`(?:abc)+x{2,}`:         {"abc", "x"},
		`(?i)kelvin`:            nil,
		`(?i)@k`:                nil,
		`a?b*`:                  nil,
		"�abc":                  nil,
		`(?m)^set-cookie: sess`: {"set-cookie: sess"},
	} {
		entry, err := cachedQueryPattern(pattern)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(entry.required, want) {
			t.Errorf("%s\nwanted:\n%q\ngot:\n%q", pattern, want, entry.required)
		}
	}
	// Go folds k to the Kelvin sign under (?i), which a plain search for
	// "k" would not find.
	entry, err := cachedQueryPattern(`(?i)@k`)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.matchString("@K") {
		t.Fatal("\nwanted:\n(?i)@k to match @ and the Kelvin sign\ngot:\nno match")
	}
	// Go matches U+FFFD against an invalid byte.
	entry, err = cachedQueryPattern("�abc")
	if err != nil {
		t.Fatal(err)
	}
	if !entry.matchString("\xffabc") {
		t.Fatal("\nwanted:\nU+FFFD to match an invalid byte\ngot:\nno match")
	}
}

// A message stored as TEXT, as an older writer bound it, is checked as the
// index reads it: as bytes.
func TestTrafficRepo_ChecksAMessageStoredAsText(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := legacyPairs(t, repo, "first", "second")
	if err := repo.RebuildJob(domain.JobTrafficIndex); err != nil {
		t.Fatal(err)
	}
	finishJob(t, repo, domain.JobTrafficIndex)

	for query, want := range map[string]string{
		`regex(response_body, "body-s\\w+")`: "second",
		`regex(request_head, "GET /f\\w+")`:  "first",
	} {
		if got := listNames(t, repo, ids, query); got != want {
			t.Errorf("%s\nwanted:\n%q\ngot:\n%q", query, want, got)
		}
	}
}
