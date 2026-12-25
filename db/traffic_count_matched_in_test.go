package db

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// appGroups are the six source groups the Ledger's facet bar asks for.
var appGroups = [][]string{
	{"request_head", "request_body"},
	{"response_head", "response_body"},
	{"note", "metadata"},
	{"finding"},
	{"test_case"},
	{"websocket_message", "stream_message"},
}

// seedMatchedInCorpus writes pairs that carry the terms zephyr and quartz in
// random sources, with every source covered, and returns their ids.
func seedMatchedInCorpus(t *testing.T, repo *Repository, pairs int) []uuid.UUID {
	t.Helper()
	r := rand.New(rand.NewPCG(7, 11))
	pick := func() string {
		switch r.IntN(4) {
		case 0:
			return "zephyr"
		case 1:
			return "quartz"
		case 2:
			return "zephyr quartz"
		}
		return "plain"
	}
	ids := make([]uuid.UUID, 0, pairs)
	for i := range pairs {
		time.Sleep(time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		host := []string{"a.example.com", "b.example.com"}[i%2]
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "POST", Host: host, Path: fmt.Sprintf("/%d", i),
			Raw:      []byte(fmt.Sprintf("POST /%d HTTP/1.1\r\nHost: %s\r\nX-Tag: %s\r\n\r\n%s", i, host, pick(), pick())),
			Metadata: map[string]any{"k": pick()}, RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
		status := []int{200, 404}[r.IntN(2)]
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: fmt.Sprintf("%d Status", status), StatusCode: status, ContentType: "text/plain", Length: "10",
			Raw:      []byte(fmt.Sprintf("HTTP/1.1 %d Status\r\nContent-Type: text/plain\r\nX-Tag: %s\r\n\r\n%s", status, pick(), pick())),
			Metadata: map[string]any{}, RespondedAt: now,
		}); err != nil {
			t.Fatalf("InsertResponse: %v", err)
		}
		if note := pick(); note != "plain" || r.IntN(2) == 0 {
			if err := repo.UpdateNote(id, "note "+note); err != nil {
				t.Fatalf("UpdateNote: %v", err)
			}
		}
		if r.IntN(3) == 0 {
			finding := &domain.Finding{ID: uuid.Must(uuid.NewV7()), Title: "finding " + pick(), Severity: "high", WriteUp: "details"}
			if err := repo.SaveFinding(finding); err != nil {
				t.Fatalf("SaveFinding: %v", err)
			}
			if err := repo.LinkRequestToFinding(finding.ID, id); err != nil {
				t.Fatalf("LinkRequestToFinding: %v", err)
			}
		}
		if r.IntN(3) == 0 {
			testCase := &domain.TestCase{ID: uuid.Must(uuid.NewV7()), Title: "case " + pick(), Category: "auth"}
			if err := repo.SaveTestCase(testCase); err != nil {
				t.Fatalf("SaveTestCase: %v", err)
			}
			if err := repo.LinkRequestToTestCase(testCase.ID, id); err != nil {
				t.Fatalf("LinkRequestToTestCase: %v", err)
			}
		}
		switch r.IntN(3) {
		case 0:
			connection := uuid.Must(uuid.NewV7())
			if err := repo.InsertConnection(&domain.WebSocketConnection{
				ID: connection, RequestID: id, State: "open", Transport: "wss", Host: host, Path: "/ws", StartedAt: now,
			}); err != nil {
				t.Fatalf("InsertConnection: %v", err)
			}
			if err := repo.InsertMessage(&domain.WebSocketMessage{
				ID: uuid.Must(uuid.NewV7()), ConnectionID: connection, Direction: "client", Opcode: 1, FrameCount: 1,
				Payload: []byte("frame " + pick()), CreatedAt: now, Metadata: map[string]any{},
			}); err != nil {
				t.Fatalf("InsertMessage: %v", err)
			}
		case 1:
			if err := repo.InsertStreamMessage(&domain.StreamMessage{
				ID: uuid.Must(uuid.NewV7()), PairID: id, Direction: domain.StreamDirectionResponse,
				Framing: "sse", Payload: []byte("event " + pick()), CreatedAt: now, Metadata: map[string]any{},
			}); err != nil {
				t.Fatalf("InsertStreamMessage: %v", err)
			}
		}
		ids = append(ids, id)
	}
	return ids
}

// matchedInByPage reads every page of query and returns each pair's
// matched_in.
func matchedInByPage(t *testing.T, repo *Repository, q domain.TrafficQuery) map[uuid.UUID][]string {
	t.Helper()
	got := map[uuid.UUID][]string{}
	q.Limit = 7
	for {
		page, err := repo.ListTraffic(q)
		if err != nil {
			t.Fatalf("ListTraffic(%q): %v", q.Text, err)
		}
		for _, item := range page.Items {
			got[item.ID] = item.MatchedIn
		}
		if page.NextCursor == nil {
			return got
		}
		q.Cursor = *page.NextCursor
	}
}

// wantGroupCounts counts, per group, the pairs whose matched_in names one
// of the group's sources.
func wantGroupCounts(matched map[uuid.UUID][]string, groups [][]string) []int {
	counts := make([]int, len(groups))
	for _, sources := range matched {
		for i, group := range groups {
			if slices.ContainsFunc(group, func(s string) bool { return slices.Contains(sources, s) }) {
				counts[i]++
			}
		}
	}
	return counts
}

func TestCountTrafficMatchedIn(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		t.Skip("one goroutine sweeping matched_in queries; the race detector only slows SQLite")
	}
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := seedMatchedInCorpus(t, repo, 60)

	var single [][]string
	for _, source := range domain.MatchSources {
		single = append(single, []string{source})
	}
	groupSets := [][][]string{appGroups, single, {domain.MatchSources}}

	queries := []string{
		`zephyr`,
		`"zephyr"`,
		`zephyr AND host = "a.example.com"`,
		`zephyr AND quartz`,
		`zephyr OR quartz`,
		`response_body:"zephyr"`,
		`response_body:"zephyr" AND note:"quartz"`,
		`note:"zephyr" OR finding:"quartz"`,
		`(host = "a.example.com" AND response_body:"zephyr") OR note:"quartz"`,
		`(response_body:"zephyr" AND note:"quartz") OR finding:"zephyr"`,
		`(host = "b.example.com" AND (status_code = 200 OR request_body:"zephyr") AND note:"quartz") OR test_case:"zephyr"`,
		`NOT (NOT response_body:"zephyr")`,
		`NOT (host = "a.example.com" OR NOT response_body:"zephyr") OR note:"quartz"`,
		`NOT (NOT zephyr OR quartz)`,
		`zephyr AND NOT quartz`,
		`NOT zephyr OR quartz`,
		`websocket_message:"zephyr" OR stream_message:"quartz"`,
		`metadata.k = "zephyr" OR metadata:"quartz"`,
		`regex(response_body, "zep+hyr") OR regex(note, "qu[a]rtz")`,
		`note:* AND finding:*`,
		`status_code = 404 AND (zephyr OR quartz)`,
	}
	for _, query := range queries {
		matched := matchedInByPage(t, repo, domain.TrafficQuery{Text: query})
		for _, groups := range groupSets {
			count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: query, MatchedIn: groups})
			if err != nil {
				t.Fatalf("CountTraffic(%q): %v", query, err)
			}
			if len(count.MatchedIn) != len(groups) {
				t.Fatalf("query %q: wanted %d groups, got %+v", query, len(groups), count.MatchedIn)
			}
			want := wantGroupCounts(matched, groups)
			for i, group := range count.MatchedIn {
				if group.Count != want[i] || group.Capped {
					t.Errorf("query %q group %v:\nwanted: %d\ngot:    %d (capped %v)", query, groups[i], want[i], group.Count, group.Capped)
				}
			}
		}
	}

	t.Run("should count within as_of, after and an exclusion", func(t *testing.T) {
		asOf, after := ids[45], ids[10]
		for _, q := range []domain.TrafficQuery{
			{Text: "zephyr", AsOf: &asOf},
			{Text: "zephyr OR quartz", Exclusion: []string{"text/plain"}},
		} {
			matched := matchedInByPage(t, repo, q)
			count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: q.Text, AsOf: q.AsOf, Exclusion: q.Exclusion, MatchedIn: appGroups})
			if err != nil {
				t.Fatal(err)
			}
			want := wantGroupCounts(matched, appGroups)
			for i, group := range count.MatchedIn {
				if group.Count != want[i] {
					t.Errorf("query %+v group %v:\nwanted: %d\ngot:    %d", q, appGroups[i], want[i], group.Count)
				}
			}
		}
		count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: "zephyr", After: &after, MatchedIn: appGroups})
		if err != nil {
			t.Fatal(err)
		}
		matched := matchedInByPage(t, repo, domain.TrafficQuery{Text: "zephyr"})
		newer := map[uuid.UUID][]string{}
		for id, sources := range matched {
			if id.String() > after.String() {
				newer[id] = sources
			}
		}
		want := wantGroupCounts(newer, appGroups)
		for i, group := range count.MatchedIn {
			if group.Count != want[i] {
				t.Errorf("after group %v:\nwanted: %d\ngot:    %d", appGroups[i], want[i], group.Count)
			}
		}
	})

	t.Run("should echo each group's sources deduplicated in canonical order", func(t *testing.T) {
		count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: "zephyr", MatchedIn: [][]string{{"request_body", "request_head", "request_body"}}})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"request_body", "request_head"}; !reflect.DeepEqual(count.MatchedIn[0].Sources, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, count.MatchedIn[0].Sources)
		}
	})

	t.Run("should omit the groups when the query has no positive content condition", func(t *testing.T) {
		for _, query := range []string{"", `host = "a.example.com"`, `NOT zephyr`, `status_code != 200`} {
			count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: query, MatchedIn: appGroups})
			if err != nil {
				t.Fatal(err)
			}
			if count.MatchedIn != nil {
				t.Errorf("query %q: wanted no groups, got %+v", query, count.MatchedIn)
			}
		}
	})

	t.Run("should refuse an unknown or empty source and too many groups", func(t *testing.T) {
		for _, groups := range [][][]string{
			{{"request_head", "headers"}},
			{{}},
			slices.Repeat([][]string{{"note"}}, domain.MaxMatchedInGroups+1),
		} {
			_, err := repo.CountTraffic(domain.TrafficCountQuery{Text: "zephyr", MatchedIn: groups})
			if !errors.Is(err, domain.ErrInvalidMatchedIn) {
				t.Errorf("groups %v:\nwanted:\n%v\ngot:\n%v", groups, domain.ErrInvalidMatchedIn, err)
			}
		}
	})
}
