package db

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// indexCapturedTraffic indexes the pairs capture queued, as the repository
// does within a second, for tests that read or rewrite stored index rows.
func indexCapturedTraffic(t *testing.T, repo *Repository) {
	t.Helper()
	if err := repo.flushIndexQueue(); err != nil {
		t.Fatalf("indexing captured traffic: %v", err)
	}
}

// projectFile returns the path of repo's project file.
func projectFile(t *testing.T, repo *Repository) string {
	t.Helper()
	var databases []struct {
		Seq  int    `db:"seq"`
		Name string `db:"name"`
		File string `db:"file"`
	}
	if err := repo.reader.Select(&databases, `PRAGMA database_list`); err != nil || len(databases) == 0 {
		t.Fatalf("finding the project file: %v", err)
	}
	return databases[0].File
}

// storedIndexMatches returns the ids of the pairs whose stored body index row
// matches the FTS5 expression match, read on a separate connection to path
// so that nothing in the capturing repository runs first.
func storedIndexMatches(t *testing.T, path, match string) []uuid.UUID {
	t.Helper()
	// A plain read-only connection, not a second Repository: opening a
	// Repository runs open-time writes that would race the live one's index
	// flush, and Marasi never opens one project twice.
	reader, err := sqlx.Connect("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("opening the stored index: %v", err)
	}
	defer reader.Close()
	var ids []uuid.UUID
	err = reader.Select(&ids, `SELECT k.request_id FROM traffic_index
		JOIN traffic_index_key k ON k.id = traffic_index.rowid WHERE traffic_index MATCH ?`, match)
	if err != nil {
		t.Fatalf("reading the stored index: %v", err)
	}
	return ids
}

// A captured pair reaches the stored index within about a second, at its
// request and again at its response, even when nothing reads the traffic.
func TestTrafficRepo_CapturedPairIsIndexedWithinASecond(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	path := projectFile(t, repo)

	inFlight := captureRequest(t, repo, "example.com", "GET /never-answered HTTP/1.1\r\n\r\n")
	answered := captureRequest(t, repo, "example.com", "GET /answered HTTP/1.1\r\n\r\n")
	captureResponse(t, repo, answered, []byte("HTTP/1.1 200 OK\r\n\r\nanswer-text"))

	for match, want := range map[string]uuid.UUID{
		`request_head : "never-answered"`: inFlight,
		`response_body : "answer-text"`:   answered,
	} {
		deadline := time.Now().Add(1500 * time.Millisecond)
		for {
			got := storedIndexMatches(t, path, match)
			if len(got) == 1 && got[0] == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s\nwanted:\n%v\ngot:\n%v", match, []uuid.UUID{want}, got)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// Pairs captured just before the process stops, so that the repository
// neither closes nor indexes them, are searchable by their request and
// response text once the project is opened again.
func TestTrafficRepo_PairsCapturedBeforeACrashAreSearchableAfterReopening(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	path := projectFile(t, repo)
	// The repository dies before its first flush, so every pair is still
	// queued when the next run opens the project.
	stopIndexQueue(repo)
	ids := captureTextPairs(t, repo, textSearchPairs())
	var queued int
	if err := repo.reader.Get(&queued, `SELECT count(*) FROM traffic_index_pending`); err != nil {
		t.Fatalf("counting queued pairs: %v", err)
	}
	if queued != len(ids) {
		t.Fatalf("wanted every pair queued before the crash, got %d of %d", queued, len(ids))
	}

	// A second repository on the same file stands in for the next run.
	crash(repo)
	reopened := openTestProjectFile(t, path)
	defer reopened.Close()

	for query, want := range map[string]string{
		`request_head:"slow"`:      "pending",
		`response_body:"password"`: "reset",
		`"hbGci"`:                  "jwt",
	} {
		if got := listNames(t, reopened, ids, query); got != want {
			t.Fatalf("%s\nwanted:\n%q\ngot:\n%q", query, want, got)
		}
	}
}

// crash stops repo the way a dead process would: no scheduled or final index
// flush and no close-time writes. It waits for a flush already in progress, so
// the file has a single writer when the test opens it again.
func crash(repo *Repository) {
	stopIndexQueue(repo)
	_ = (&DB{writer: repo.writer, reader: repo.reader}).Close()
}

// stopIndexQueue stops repo's scheduled index flushes, without a final one,
// and waits for a flush already in progress.
func stopIndexQueue(repo *Repository) {
	repo.indexQueue.stop()
}

// stop cancels scheduled flushes without running a final flush and waits for
// any in-flight flush to finish.
func (q *indexQueue) stop() {
	q.mu.Lock()
	q.closed = true
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	q.mu.Unlock()
	q.flushMu.Lock()
	//lint:ignore SA2001 the empty critical section is a barrier: it waits for a flush in progress.
	q.flushMu.Unlock()
}
