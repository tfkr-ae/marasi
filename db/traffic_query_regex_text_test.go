package db

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// regexTextPairs are pairs whose heads and bodies regex tests on indexed
// text search.
func regexTextPairs() []textPair {
	return []textPair{
		{
			name:     "card",
			host:     "shop.example.com",
			request:  "POST /pay HTTP/1.1\r\nHost: shop.example.com\r\nAuthorization: Bearer abc.def\r\n\r\ncard=4111111111111111&cvv=123",
			response: []byte("HTTP/1.1 200 OK\r\nSet-Cookie: session=s1\r\nContent-Type: text/plain\r\n\r\npaid card=4111111111111111"),
		},
		{
			name:     "short",
			host:     "shop.example.com",
			request:  "POST /pay HTTP/1.1\r\nHost: shop.example.com\r\nauthorization: bearer xyz\r\n\r\ncard=4111",
			response: []byte("HTTP/1.1 402 Payment Required\r\nContent-Type: text/plain\r\n\r\ndeclined card=4111"),
		},
		{
			name:     "token",
			host:     "api.example.com",
			request:  "GET /me HTTP/1.1\r\nHost: api.example.com\r\n\r\n",
			response: []byte("HTTP/1.1 200 OK\r\nX-Session: set-cookie: session=no\r\n\r\n{\"token\":\"t-1\"} xabbc"),
		},
	}
}

func TestTrafficRepo_ListTrafficQueryRegexOnIndexedText(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := captureTextPairs(t, repo, regexTextPairs())
	if err := repo.UpdateNote(ids["card"], "TODO: report the card leak"); err != nil {
		t.Fatalf("noting\nwanted:\nnil\ngot:\n%v", err)
	}
	if err := repo.UpdateNote(ids["token"], "FIXME later"); err != nil {
		t.Fatalf("noting\nwanted:\nnil\ngot:\n%v", err)
	}

	for _, test := range []struct {
		query string
		want  string // names newest first, comma-separated
	}{
		{`regex(response_body, "card=\\d{16}")`, "card"},
		{`regex(response_body, "card=\\d{4}$")`, "short"},
		{`regex(response_body, "card=\\d+")`, "short,card"},
		{`regex(request_body, "card=\\d{16}&cvv=\\d{3}$")`, "card"},
		{`regex(request_body, "^card=")`, "short,card"},
		{`regex(request_head, "Authorization: Bearer \\S+")`, "card"},
		{`regex(request_head, "(?i)authorization: bearer \\S+")`, "short,card"},
		{`regex(response_head, "(?m)^set-cookie: session=")`, ""},
		{`regex(response_head, "(?im)^set-cookie: session=")`, "card"},
		{`regex(response_head, "set-cookie: session=")`, "token"},
		{`regex(note, "TODO|FIXME")`, "token,card"},
		{`regex(note, "^TODO: \\w+")`, "card"},
		// Each field is its own text: the request body holds no head.
		{`regex(request_body, "Host: shop")`, ""},
		// b+ has no exact set: xabbc holds no abc.
		{`regex(response_body, "xab+c")`, "token"},
		{`regex(response_body, "card=\\d{16}") OR regex(note, "FIXME")`, "token,card"},
		{`regex(response_body, "card=\\d+") AND regex(note, "TODO")`, "card"},
		{`regex(response_body, "card=\\d+") AND host = "shop.example.com" AND NOT regex(response_body, "card=\\d{16}")`, "short"},
		{`NOT regex(response_body, "card=\\d{16}")`, "token,short"},
		{`NOT regex(note, "TODO|FIXME")`, "short"},
		{`regex(response_body, "card=\\d{16}") OR host = "api.example.com"`, "token,card"},
		{`"declined" OR regex(response_body, "paid card=")`, "short,card"},
	} {
		t.Run("should list "+strconv.Quote(test.want)+" for "+test.query, func(t *testing.T) {
			assertListNames(t, repo, ids, "listing", test.query, test.want)
		})
	}
}

// A regex on a body sees the decoded text the body index holds, for every
// content coding and past the decode cap, so for one literal it finds the
// pairs response_body:"..." finds.
func TestTrafficRepo_RegexOnBodiesAgreesWithTextSearch(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	response := func(codings, body string) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Encoding: " + codings + "\r\n\r\n" + body)
	}
	const literal = "leaked-secret"
	huge := literal + " " + strings.Repeat("x", 10<<20)
	ids := captureTextPairs(t, repo, []textPair{
		{name: "gzip", request: "GET /g HTTP/1.1\r\n\r\n", response: response("gzip", encode(t, "a "+literal+" gzip", "gzip"))},
		{name: "br", request: "GET /b HTTP/1.1\r\n\r\n", response: response("br", encode(t, literal+" br", "br"))},
		{name: "stacked", request: "GET /s HTTP/1.1\r\n\r\n", response: response("deflate, zstd", encode(t, "stacked "+literal, "deflate", "zstd"))},
		{name: "plain", request: "GET /p HTTP/1.1\r\n\r\n", response: []byte("HTTP/1.1 200 OK\r\n\r\nplain " + literal)},
		{name: "huge", request: "GET /h HTTP/1.1\r\n\r\n", response: response("gzip", encode(t, huge, "gzip"))},
		{name: "fits", request: "GET /f HTTP/1.1\r\n\r\n", response: response("gzip", encode(t, literal+" fits", "gzip"))},
		{name: "stored", request: "GET /x HTTP/1.1\r\n\r\n", response: response("gzip", "not gzip at all "+literal)},
		{name: "request", request: "POST /r HTTP/1.1\r\nContent-Encoding: gzip\r\n\r\n" + encode(t, "sent "+literal, "gzip"),
			response: []byte("HTTP/1.1 204 No Content\r\n\r\n")},
		{name: "other", request: "GET /o HTTP/1.1\r\n\r\n", response: response("gzip", encode(t, "nothing here", "gzip"))},
	})

	for _, field := range []string{"response_body", "request_body"} {
		want := listNames(t, repo, ids, field+`:"`+literal+`"`)
		if want == "" {
			t.Fatalf("%s:%q\nwanted:\nsome pairs\ngot:\nnone", field, literal)
		}
		assertListNames(t, repo, ids, "agreeing with "+field+":", `regex(`+field+`, "`+literal+`")`, want)
	}
	// The pattern sees each decoded body whole, from its first character.
	assertListNames(t, repo, ids, "decoding", `regex(response_body, "^(a |stacked )?leaked-secret( gzip| br| fits)?$")`,
		"fits,stacked,br,gzip")
}

// A regex on indexed text is a text condition: it sees pairs recorded but
// not yet indexed, it reports the search index jobs, and a query selection
// that uses it is refused while they build.
func TestTrafficRepo_RegexOnIndexedTextIsATextCondition(t *testing.T) {
	t.Parallel()

	t.Run("should list, count and select pairs recorded but not yet indexed", func(t *testing.T) {
		t.Parallel()
		repo, teardown := setupTestDB(t)
		defer teardown()
		// No timer flush: only the read itself can index the pairs.
		stopIndexQueue(repo)
		ids := captureTextPairs(t, repo, regexTextPairs())
		var queued int
		if err := repo.reader.Get(&queued, `SELECT count(*) FROM traffic_index_pending`); err != nil || queued == 0 {
			t.Fatalf("queued pairs\nwanted:\nthe captured pairs queued\ngot:\n%d, %v", queued, err)
		}
		query := `regex(response_body, "card=\\d+")`
		assertListNames(t, repo, ids, "listing", query, "short,card")

		stopIndexQueue(repo)
		if _, err := repo.writer.Exec(`DELETE FROM traffic_index`); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if _, err := repo.writer.Exec(`INSERT INTO traffic_index_pending (request_id) SELECT id FROM request`); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: query})
		if err != nil || count.Count != 2 {
			t.Fatalf("CountTraffic(%s)\nwanted:\n2\ngot:\n%+v, %v", query, count, err)
		}
		byCode, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Text: query, Field: "status_code"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		// captureResponse stores status 200.
		if want := []domain.TrafficFieldCount{{Value: "200", Count: 2}}; !reflect.DeepEqual(fieldCounts(byCode), want) {
			t.Fatalf("CountTrafficByField(%s)\nwanted:\n%+v\ngot:\n%+v", query, want, fieldCounts(byCode))
		}
		all := []uuid.UUID{ids["card"], ids["short"], ids["token"]}
		got, err := repo.SelectionIncludes(domain.Selection{Query: &domain.SelectionQuery{Text: "NOT " + query, AsOf: ids["token"]}}, all)
		if err != nil || !reflect.DeepEqual(got, []uuid.UUID{ids["token"]}) {
			t.Fatalf("SelectionIncludes(NOT %s)\nwanted:\nonly token\ngot:\n%v, %v", query, namesOf(ids, got), err)
		}
	})

	t.Run("should report the search index jobs", func(t *testing.T) {
		t.Parallel()
		repo, teardown := setupTestDB(t)
		defer teardown()
		ids := captureTextPairs(t, repo, regexTextPairs())
		if _, err := repo.writer.Exec(`UPDATE background_job SET complete = 0 WHERE name = ?`, domain.JobAnnotationIndex); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := map[domain.JobName]bool{domain.JobTrafficIndex: true, domain.JobAnnotationIndex: false, domain.JobMessageIndex: true, domain.JobSitemap: true}
		for _, query := range []string{`regex(response_body, "card=")`, `regex(note, "TODO")`} {
			page, err := repo.ListSitemapChildren(context.Background(), domain.SitemapQuery{
				Query: &domain.SelectionQuery{Text: query, AsOf: ids["token"]}, Limit: 10})
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if !maps.Equal(page.Complete, want) {
				t.Fatalf("query-mode sitemap of %s\nwanted:\n%v\ngot:\n%v", query, want, page.Complete)
			}
		}
	})

	t.Run("should refuse a query selection while its index rebuilds, and change nothing", func(t *testing.T) {
		t.Parallel()
		for job, query := range map[domain.JobName]string{
			domain.JobTrafficIndex:    `NOT regex(response_body, "card=\\d{16}")`,
			domain.JobAnnotationIndex: `NOT regex(note, "TODO|FIXME")`,
		} {
			repo, teardown := setupTestDB(t)
			ids := captureTextPairs(t, repo, regexTextPairs())
			if err := repo.RebuildJob(job); err != nil {
				t.Fatalf("RebuildJob(%s)\nwanted:\nnil\ngot:\n%v", job, err)
			}
			count, err := repo.DeleteTraffic(domain.Selection{Query: &domain.SelectionQuery{Text: query, AsOf: ids["token"]}})
			var incomplete *domain.SelectionIncompleteError
			if !errors.As(err, &incomplete) || !slices.Contains(incomplete.Jobs, job) {
				t.Fatalf("DeleteTraffic(%s)\nwanted:\na *domain.SelectionIncompleteError naming %s\ngot:\n%d, %v", query, job, count, err)
			}
			var pairs int
			if err := repo.reader.Get(&pairs, `SELECT count(*) FROM request`); err != nil || pairs != 3 {
				t.Fatalf("pairs after the refused delete\nwanted:\n3\ngot:\n%d, %v", pairs, err)
			}
			teardown()
		}
	})
}
