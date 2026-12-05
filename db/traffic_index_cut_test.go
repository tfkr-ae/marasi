package db

import (
	"crypto/rand"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// randomBase64 returns n bytes of base64 text of random bytes, the worst
// case for the trigram index: nearly every trigram is new.
func randomBase64(t testing.TB, n int) string {
	t.Helper()
	raw := make([]byte, n*3/4+3)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("reading random bytes: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)[:n]
}

// overCapBody returns a body over maxIndexedBodyText that holds early near
// its start and late only past the cap.
func overCapBody(t testing.TB, early, late string) string {
	t.Helper()
	return early + " " + randomBase64(t, maxIndexedBodyText) + " " + late
}

func TestCapIndexedText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		text    string
		wantLen int
		wantCut bool
	}{
		{"under the cap", "short", 5, false},
		{"exactly the cap", strings.Repeat("a", maxIndexedBodyText), maxIndexedBodyText, false},
		{"over the cap", strings.Repeat("a", maxIndexedBodyText+1), maxIndexedBodyText, true},
		// A three-byte rune that starts two bytes before the cap is left out
		// whole.
		{"rune across the cap", strings.Repeat("a", maxIndexedBodyText-2) + "€" + "tail", maxIndexedBodyText - 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, cut := capIndexedText(tc.text)
			if len(got) != tc.wantLen || cut != tc.wantCut || !utf8.ValidString(got) {
				t.Fatalf("\nwanted:\nlen %d, cut %v, valid UTF-8\ngot:\nlen %d, cut %v, valid %v", tc.wantLen, tc.wantCut, len(got), cut, utf8.ValidString(got))
			}
		})
	}
}

// A body over the cap is searched only in its first 256 KB, by plain and by
// regex search, and its pair says which body was cut.
func TestTrafficRepo_IndexedBodyTextIsCapped(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := captureTextPairs(t, repo, []textPair{
		{
			name:     "response",
			request:  "GET /big HTTP/1.1\r\n\r\n",
			response: []byte("HTTP/1.1 200 OK\r\n\r\n" + overCapBody(t, "early-response", "late-response")),
		},
		{
			name:     "request",
			request:  "POST /big HTTP/1.1\r\n\r\n" + overCapBody(t, "early-request", "late-request"),
			response: []byte("HTTP/1.1 200 OK\r\n\r\nsmall"),
		},
		{
			name:     "small",
			request:  "POST /small HTTP/1.1\r\n\r\nearly-request late-request",
			response: []byte("HTTP/1.1 200 OK\r\n\r\nearly-response late-response"),
		},
	})

	for _, tc := range []struct{ query, want string }{
		{`"early-response"`, "small,response"},
		{`"late-response"`, "small"},
		{`"early-request"`, "small,request"},
		{`"late-request"`, "small"},
		{`regex(response_body, "early-respons[e]")`, "small,response"},
		{`regex(response_body, "late-respons[e]")`, "small"},
		{`regex(request_body, "late-reques[t]")`, "small"},
	} {
		assertListNames(t, repo, ids, "capped", tc.query, tc.want)
	}

	assertIndexCut(t, repo, ids, map[string]domain.IndexCut{
		"response": {ResponseBody: true},
		"request":  {RequestBody: true},
		"small":    {},
	})
}

// assertIndexCut requires each named pair to carry want in a list row and in
// a pair read.
func assertIndexCut(t *testing.T, repo *Repository, ids map[string]uuid.UUID, want map[string]domain.IndexCut) {
	t.Helper()
	items, _, _, err := listPage(repo, nil, 200, "")
	if err != nil {
		t.Fatalf("listing traffic: %v", err)
	}
	listed := make(map[uuid.UUID]domain.IndexCut, len(items))
	for _, item := range items {
		listed[item.ID] = item.IndexCut
	}
	for name, cut := range want {
		if got := listed[ids[name]]; got != cut {
			t.Errorf("list row %s:\nwanted:\n%+v\ngot:\n%+v", name, cut, got)
		}
		row, err := repo.GetRequestResponseRow(ids[name])
		if err != nil {
			t.Fatalf("reading pair %s: %v", name, err)
		}
		if row.IndexCut != cut {
			t.Errorf("pair read %s:\nwanted:\n%+v\ngot:\n%+v", name, cut, row.IndexCut)
		}
	}
}

// A pair indexed whole before the cap stops matching text past the cap,
// and gets its cut flags, once the index_body_cut job reaches it.
func TestTrafficRepo_IndexCutJobCapsPairsIndexedBeforeTheCap(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	body := overCapBody(t, "early-response", "late-response")
	ids := captureTextPairs(t, repo, []textPair{
		{name: "old", request: "GET /old HTTP/1.1\r\n\r\n", response: []byte("HTTP/1.1 200 OK\r\n\r\n" + body)},
		{name: "small", request: "GET /small HTTP/1.1\r\n\r\n", response: []byte("HTTP/1.1 200 OK\r\n\r\nlate-response")},
	})
	indexCapturedTraffic(t, repo)

	// The row and flags an earlier binary left: the whole body, no flags.
	var key int64
	if err := repo.reader.Get(&key, `SELECT id FROM traffic_index_key WHERE request_id = ?`, ids["old"]); err != nil {
		t.Fatalf("reading the index key: %v", err)
	}
	if err := writeTrafficIndexRow(repo.writer, trafficIndexRow{
		rowID:        key,
		requestHead:  "GET /old HTTP/1.1",
		responseHead: "HTTP/1.1 200 OK",
		responseBody: body,
	}); err != nil {
		t.Fatalf("writing the old index row: %v", err)
	}
	if err := repo.RebuildJob(domain.JobIndexCut); err != nil {
		t.Fatalf("RebuildJob: %v", err)
	}
	assertListNames(t, repo, ids, "before the job", `"late-response"`, "small,old")
	assertIndexCut(t, repo, ids, map[string]domain.IndexCut{"old": {}, "small": {}})

	finishJob(t, repo, domain.JobIndexCut)

	assertListNames(t, repo, ids, "after the job", `"late-response"`, "small")
	assertListNames(t, repo, ids, "after the job", `"early-response"`, "old")
	assertIndexCut(t, repo, ids, map[string]domain.IndexCut{"old": {ResponseBody: true}, "small": {}})
}

// An 11 MB base64 response, which FTS5 took about 13 s to index whole, gives
// the index no more than the cap's worth of tokens. FTS5's cost grows with
// the tokens it indexes, so the count stands for the time without depending
// on how loaded the machine is: whole, the body is about 11.5 million
// trigrams; capped, at most maxIndexedBodyText.
func TestTrafficRepo_LargeBase64ResponseIndexesAtMostTheCap(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		t.Skip("one goroutine indexing one large body; the race detector only slows it")
	}
	repo, teardown := setupTestDB(t)
	defer teardown()
	id := captureRequest(t, repo, "example.com", "GET /large HTTP/1.1\r\n\r\n")
	captureResponse(t, repo, id, []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n"+randomBase64(t, 11<<20)))

	start := time.Now()
	indexCapturedTraffic(t, repo)
	t.Logf("indexing an 11 MB base64 response took %v", time.Since(start))
	if tokens := bodyIndexTokens(t, repo, id, responseBodyColumn); tokens == 0 || tokens > maxIndexedBodyText {
		t.Fatalf("the response body's tokens in the body index\nwanted:\n1 to %d\ngot:\n%d", maxIndexedBodyText, tokens)
	}
	assertIndexCut(t, repo, map[string]uuid.UUID{"large": id}, map[string]domain.IndexCut{"large": {ResponseBody: true}})
}

// bodyIndexTokens returns how many tokens the body index holds for column of
// the pair with id, from the FTS5 docsize table: one varint per column of
// traffic_index, in table order.
func bodyIndexTokens(t *testing.T, repo *Repository, id uuid.UUID, column bodyIndexColumn) uint64 {
	t.Helper()
	var size []byte
	err := repo.reader.Get(&size, `SELECT d.sz FROM traffic_index_docsize d
		JOIN traffic_index_key k ON k.id = d.id WHERE k.request_id = ?`, id)
	if err != nil {
		t.Fatalf("reading the body index docsize: %v", err)
	}
	want := slices.Index(bodyIndexColumns, column)
	for i := 0; len(size) > 0; i++ {
		tokens, n := sqliteVarint(size)
		if i == want {
			return tokens
		}
		size = size[n:]
	}
	t.Fatalf("the body index docsize %x has no column %s", size, column)
	return 0
}

// sqliteVarint decodes the SQLite varint at the start of b, which FTS5's
// docsize table uses, and returns it with its length in bytes.
func sqliteVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 9; i++ {
		if i == 8 {
			return v<<8 | uint64(b[i]), 9
		}
		v = v<<7 | uint64(b[i]&0x7f)
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}
	return v, len(b)
}
