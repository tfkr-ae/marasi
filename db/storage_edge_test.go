package db

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestNew_EmptyName(t *testing.T) {
	t.Run("should open a private temporary database with the pragmas and leave no file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		conn, err := New("", nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer conn.Close()
		var timeout int
		if err := conn.Writer().Get(&timeout, "PRAGMA busy_timeout"); err != nil {
			t.Fatal(err)
		}
		if timeout != 5000 {
			t.Errorf("busy_timeout\nwanted:\n5000\ngot:\n%d", timeout)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("\nwanted:\nno files\ngot:\n%v", entries)
		}
	})
}

func TestMetadata_ScanMalformed(t *testing.T) {
	t.Run("should return an error for malformed JSON", func(t *testing.T) {
		for _, value := range []any{"{not valid json", []byte("{not valid json")} {
			var m Metadata
			if err := m.Scan(value); err == nil {
				t.Errorf("%T\nwanted:\nan error\ngot:\n%v", value, m)
			}
		}
	})

	t.Run("should read an empty column and JSON null as no metadata", func(t *testing.T) {
		for _, value := range []any{"", []byte{}, "null", nil} {
			var m Metadata
			if err := m.Scan(value); err != nil || m == nil || len(m) != 0 {
				t.Errorf("%#v\nwanted:\nempty metadata\ngot:\n%v, error %v", value, m, err)
			}
		}
	})
}

func TestSplitHTTPMessage_FirstBlankLine(t *testing.T) {
	t.Run("should split at the first blank line, whichever way it ends", func(t *testing.T) {
		for _, test := range []struct{ raw, head, body string }{
			{"HTTP/1.1 200 OK\nA: b\n\nfirst\r\n\r\nsecond", "HTTP/1.1 200 OK\nA: b", "first\r\n\r\nsecond"},
			{"HTTP/1.1 200 OK\r\nA: b\r\n\r\nfirst\n\nsecond", "HTTP/1.1 200 OK\r\nA: b", "first\n\nsecond"},
			{"HTTP/1.1 200 OK", "HTTP/1.1 200 OK", ""},
		} {
			head, body := splitHTTPMessage([]byte(test.raw))
			if string(head) != test.head || string(body) != test.body {
				t.Errorf("%q\nwanted:\n%q %q\ngot:\n%q %q", test.raw, test.head, test.body, head, body)
			}
		}
	})
}

func TestIndexQueue_CloseWaitsForAFiringTimer(t *testing.T) {
	t.Run("should wait for a flush that has not taken flushMu", func(t *testing.T) {
		q := &indexQueue{}
		entered, release := make(chan struct{}), make(chan struct{})
		q.schedule(func() error { close(entered); <-release; return nil })
		<-entered
		ended := make(chan struct{})
		go func() { q.close(func() error { return nil }); close(ended) }()
		select {
		case <-ended:
			t.Error("it returned while the flush ran")
		case <-time.After(100 * time.Millisecond):
		}
		close(release)
		<-ended
	})
}

func TestWebSocketPages_RefuseANonPositiveLimit(t *testing.T) {
	repo := setupTestDB(t)
	connection := insertWSConn(t, repo, testRequest(t, repo, nil))
	insertLegacyWSMessage(t, repo, connection, "hello")

	for _, limit := range []int{0, -1} {
		t.Run("should return an error rather than panic", func(t *testing.T) {
			if _, _, err := repo.ListConnections(nil, limit); err == nil {
				t.Errorf("ListConnections limit %d\nwanted:\nan error\ngot:\nnil", limit)
			}
			if _, err := repo.QueryMessages(connection, domain.WebSocketMessageQuery{Limit: limit}); err == nil {
				t.Errorf("QueryMessages limit %d\nwanted:\nan error\ngot:\nnil", limit)
			}
		})
	}
}

func TestLinkedRequests_MatchTheTrafficList(t *testing.T) {
	t.Run("should give the summaries the traffic list gives", func(t *testing.T) {
		repo := setupTestDB(t)
		id := insertStreamedPair(t, repo, &domain.StreamedState{
			Request:  &domain.StreamedDirectionState{Framing: "grpc", Ending: "complete"},
			Response: &domain.StreamedDirectionState{Framing: "grpc", Ending: "complete"},
		})
		status := 7
		insertGRPCResponse(t, repo, id, &status)
		if _, err := repo.writer.Exec(`UPDATE traffic_index_key SET request_body_cut = 1, response_body_cut = 1 WHERE request_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		indexCapturedTraffic(t, repo)
		if _, err := repo.writer.Exec(`UPDATE traffic_index_key SET request_body_cut = 1, response_body_cut = 1 WHERE request_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		testCase, finding := uuid.New(), uuid.New()
		if err := repo.SaveTestCase(&domain.TestCase{ID: testCase, Title: "case"}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveFinding(&domain.Finding{ID: finding, Title: "finding"}); err != nil {
			t.Fatal(err)
		}
		if err := repo.LinkRequestToTestCase(testCase, id); err != nil {
			t.Fatal(err)
		}
		if err := repo.LinkRequestToFinding(finding, id); err != nil {
			t.Fatal(err)
		}

		page, err := repo.ListTraffic(domain.TrafficQuery{Limit: 10})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("ListTraffic: %v, error %v", page.Items, err)
		}
		want := page.Items[0]
		if want.Streamed == nil || want.GRPCStatus == nil || !want.IndexCut.RequestBody || !want.IndexCut.ResponseBody {
			t.Fatalf("the listed pair\nwanted:\nstreamed, a grpc status and both bodies cut\ngot:\n%+v", want)
		}
		check := func(name string, got []*domain.RequestResponseSummary, err error) {
			t.Helper()
			if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], want) {
				t.Errorf("%s\nwanted:\n%+v\ngot:\n%+v, error %v", name, want, got, err)
			}
		}
		got, err := repo.GetTestCaseRequests(testCase)
		check("GetTestCaseRequests", got, err)
		got, err = repo.GetFindingRequests(finding)
		check("GetFindingRequests", got, err)
		all, err := repo.ListTestCaseRequests()
		check("ListTestCaseRequests", all[testCase], err)
		all, err = repo.ListFindingRequests()
		check("ListFindingRequests", all[finding], err)
	})
}

func TestTrafficProvenance_NegatedAND(t *testing.T) {
	repo := setupTestDB(t)
	ids := captureTextPairs(t, repo, []textPair{{
		name: "mine", host: "mine.com",
		request:  "GET / HTTP/1.1\r\nHost: mine.com\r\n\r\n",
		response: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nalpha payload"),
	}})
	if err := repo.UpdateNote(ids["mine"], "gamma note"); err != nil {
		t.Fatal(err)
	}

	for query, want := range map[string]string{
		// The AND's own arm does not hold, so nothing it names matched.
		`NOT (NOT (host = "other.com" AND response_body:"alpha") AND NOT note:"gamma")`:       "note",
		`NOT (host = "other.com" AND NOT (host = "other.com" AND response_body:"alpha"))`:     "",
		`NOT (host = "other.com" AND NOT response_body:"alpha")`:                              "response_body",
		`NOT (host = "mine.com" AND NOT (host = "mine.com" AND response_body:"alpha"))`:       "response_body",
		`note:"gamma" AND NOT (note:"absent" AND NOT (host = "x" AND response_body:"alpha"))`: "note",
	} {
		t.Run("should name only the sources that made it match: "+query, func(t *testing.T) {
			matched, ok := matchedInByPage(t, repo, domain.TrafficQuery{Text: query})[ids["mine"]]
			if got := strings.Join(matched, " "); !ok || got != want {
				t.Errorf("matched_in\nwanted:\n%q\ngot:\n%q, listed %v", want, got, ok)
			}
			groups := [][]string{{"note"}, {"response_body"}}
			count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: query, MatchedIn: groups})
			if err != nil {
				t.Fatal(err)
			}
			for i, group := range count.MatchedIn {
				wanted := 0
				if strings.Contains(want, groups[i][0]) {
					wanted = 1
				}
				if group.Count != wanted {
					t.Errorf("count of %v\nwanted:\n%d\ngot:\n%d", groups[i], wanted, group.Count)
				}
			}
		})
	}
}
