package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestLaunchpadRepo_SearchLaunchpadEntries(t *testing.T) {
	t.Parallel()
	f := setupLaunchpadQueryFixture(t)

	namesByLaunchpad := func(got map[uuid.UUID][]uuid.UUID) map[string]string {
		out := make(map[string]string, len(got))
		for launchpadID, ids := range got {
			launchpad := "?" + launchpadID.String()
			for name, id := range f.launchpads {
				if id == launchpadID {
					launchpad = name
				}
			}
			names := make([]string, 0, len(ids))
			for _, id := range ids {
				name := "?" + id.String()
				for candidate, candidateID := range f.ids {
					if candidateID == id {
						name = candidate
					}
				}
				names = append(names, name)
			}
			out[launchpad] = strings.Join(names, ",")
		}
		return out
	}

	t.Run("should group matches by launchpad in entry order including linked originals and shared pairs", func(t *testing.T) {
		tests := []struct {
			query string
			want  map[string]string
		}{
			{query: ``, want: map[string]string{"one": "orig,launched,shared,hostile", "two": "shared,other"}},
			{query: `   `, want: map[string]string{"one": "orig,launched,shared,hostile", "two": "shared,other"}},
			{query: `"token"`, want: map[string]string{"one": "orig,launched,shared", "two": "shared,other"}},
			{query: `response_body:"shared"`, want: map[string]string{"one": "shared", "two": "shared"}},
			{query: `status_code >= 500`, want: map[string]string{"one": "launched", "two": "other"}},
			{query: `response_body:"session"`, want: map[string]string{"one": "orig"}},
			{query: `launchpad = "<two>"`, want: map[string]string{"one": "shared", "two": "shared,other"}},
			{query: `launchpad != "<one>"`, want: map[string]string{"two": "other"}},
			{query: `response_body:"free"`, want: map[string]string{}},
			{query: `response_body:"nothing-matches-this"`, want: map[string]string{}},
		}
		for _, test := range tests {
			got, err := f.repo.SearchLaunchpadEntries(f.expand(test.query))
			if err != nil {
				t.Fatalf("\n%s wanted:\nnil\ngot:\n%v", test.query, err)
			}
			actual := namesByLaunchpad(got)
			if len(actual) != len(test.want) {
				t.Fatalf("\n%s wanted:\n%v\ngot:\n%v", test.query, test.want, actual)
			}
			for launchpad, want := range test.want {
				if actual[launchpad] != want {
					t.Fatalf("\n%s wanted:\n%v\ngot:\n%v", test.query, test.want, actual)
				}
			}
		}
	})

	t.Run("should preserve entry order after entries are reordered", func(t *testing.T) {
		// Move shared before orig in launchpad "one".
		if _, err := f.repo.MoveLaunchpadEntries(domain.LaunchpadMove{
			SourceID:   f.launchpads["one"],
			TargetID:   f.launchpads["one"],
			RequestIDs: []uuid.UUID{f.ids["shared"]},
			BeforeID:   f.ids["orig"],
		}); err != nil {
			t.Fatalf("reordering entries: %v", err)
		}
		got, err := f.repo.SearchLaunchpadEntries(`"token"`)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		actual := namesByLaunchpad(got)
		if actual["one"] != "shared,orig,launched" || actual["two"] != "shared,other" {
			t.Fatalf("\nwanted:\none=shared,orig,launched two=shared,other\ngot:\n%v", actual)
		}
	})

	t.Run("should return invalid query errors positioned in the text as typed", func(t *testing.T) {
		got, err := f.repo.SearchLaunchpadEntries(`status_code = 200 AND stauts = 5`)
		assertQueryError(t, err, `unknown field "stauts"`, 23)
		if got != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", got)
		}
		got, err = f.repo.SearchLaunchpadEntries(`"token")`)
		var queryErr *domain.QueryError
		if !errors.As(err, &queryErr) {
			t.Fatalf("\nwanted:\n*domain.QueryError\ngot:\n%T %v", err, err)
		}
		if got != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", got)
		}
	})
}

func TestLaunchpadRepo_SearchLaunchpadEntriesStatementCount(t *testing.T) {
	t.Parallel()

	countStatements := func(t *testing.T, launchpadCount int, query string) (int64, int) {
		t.Helper()
		repo := setupTestDB(t)
		reqID := testRequest(t, repo, nil)
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          reqID,
			Status:      "502 Bad Gateway",
			StatusCode:  502,
			ContentType: "text/plain",
			Length:      "5",
			Raw:         []byte("HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\ntoken"),
			Metadata:    map[string]any{},
			RespondedAt: time.Now(),
		}); err != nil {
			t.Fatalf("inserting response: %v", err)
		}
		for range launchpadCount {
			lpID := createTestLaunchpad(t, repo)
			linkTestRequests(t, repo, lpID, reqID)
		}
		counted, statements := countingRepo(t, repo)
		got, err := counted.SearchLaunchpadEntries(query)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		return statements.Load(), len(got)
	}

	t.Run("should run a constant number of statements regardless of launchpad count", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			query    string
			wantStmt int64
		}{
			{name: "empty", query: ``, wantStmt: 1},
			{name: "structured", query: `status_code >= 500`, wantStmt: 1},
			// Text search checks traffic_index_pending and message_index_pending
			// before running the single joined search query.
			{name: "text", query: `response_body:"token"`, wantStmt: 3},
		} {
			oneStmt, oneHits := countStatements(t, 1, tc.query)
			tenStmt, tenHits := countStatements(t, 10, tc.query)
			if oneHits != 1 || tenHits != 10 {
				t.Fatalf("\n%s wanted:\n1 and 10 matching launchpads\ngot:\n%d and %d", tc.name, oneHits, tenHits)
			}
			if oneStmt != tc.wantStmt || tenStmt != tc.wantStmt {
				t.Fatalf("\n%s wanted:\n%d statements for both 1 and 10 launchpads\ngot:\n%d and %d", tc.name, tc.wantStmt, oneStmt, tenStmt)
			}
		}
	})
}

func TestLaunchpadRepo_SearchStopsWhenContextEnds(t *testing.T) {
	// Not parallel: it sets its deadline from how long a read takes, which
	// other tests would change.
	repo := setupTestDB(t)
	pairs := 100_000
	if raceEnabled {
		pairs = 10_000
	}
	insertManyPairs(t, repo, pairs)

	launchpadID := createTestLaunchpad(t, repo)
	// Link every pair to the launchpad so the scan walks every pair before
	// finishing, giving the deadline a reliable window to interrupt it.
	linkSQL := `INSERT INTO launchpad_request (request_id, launchpad_id, position, name)
		SELECT id, ?, printf('%012d', rowid), path FROM request`
	if _, err := repo.writer.Exec(linkSQL, launchpadID); err != nil {
		t.Fatalf("linking pairs: %v", err)
	}

	reads := []struct {
		name string
		read func(ctx context.Context) error
	}{
		{"search all launchpads", func(ctx context.Context) error {
			// No pair matches, so SQLite evaluates every linked pair.
			_, err := repo.SearchLaunchpadEntriesContext(ctx, `path = "*zzz*"`)
			return err
		}},
		{"get one launchpad", func(ctx context.Context) error {
			_, _, err := repo.GetLaunchpadRequestsContext(ctx, launchpadID, `path = "*zzz*"`, nil, "")
			return err
		}},
	}
	for _, tt := range reads {
		t.Run("should stop "+tt.name+" promptly when the context ends and free the reader", func(t *testing.T) {
			full := time.Duration(math.MaxInt64)
			for range 2 {
				start := time.Now()
				if err := tt.read(context.Background()); err != nil {
					t.Fatal(err)
				}
				full = min(full, time.Since(start))
			}

			ctx, cancel := context.WithTimeout(context.Background(), full/10)
			defer cancel()
			if err := tt.read(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("\nwanted:\ncontext.DeadlineExceeded from a read given %v of the %v a full read takes\ngot:\n%v", full/10, full, err)
			}

			// Confirm the reader connection was freed and works for follow-up reads.
			if _, err := repo.SearchLaunchpadEntries(fmt.Sprintf(`id = %q`, uuid.Nil)); err != nil {
				t.Fatalf("a read after the cancelled one failed: %v", err)
			}
		})
	}
}
