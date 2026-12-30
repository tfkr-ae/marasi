package db

import (
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// queryPair describes one captured request/response pair for query tests.
type queryPair struct {
	name        string
	scheme      string
	method      string
	host        string
	path        string
	requestedAt time.Time
	metadata    map[string]any
	// statusCode 0 leaves the pair in flight, without a response.
	statusCode  int
	contentType string
}

// seedQueryPairs captures the pairs oldest first through the normal write
// operations and returns their ids by name.
func seedQueryPairs(t *testing.T, repo *Repository, pairs []queryPair) map[string]uuid.UUID {
	t.Helper()
	ids := make(map[string]uuid.UUID, len(pairs))
	for _, pair := range pairs {
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}
		metadata := pair.metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		err = repo.InsertRequest(&domain.ProxyRequest{
			ID:          id,
			Scheme:      pair.scheme,
			Method:      pair.method,
			Host:        pair.host,
			Path:        pair.path,
			Raw:         []byte(pair.method + " " + pair.path + " HTTP/1.1\r\nHost: " + pair.host + "\r\n\r\n"),
			Metadata:    metadata,
			RequestedAt: pair.requestedAt,
		})
		if err != nil {
			t.Fatalf("inserting request %s: %v", pair.name, err)
		}
		if pair.statusCode != 0 {
			err = repo.InsertResponse(&domain.ProxyResponse{
				ID:          id,
				Status:      "status",
				StatusCode:  pair.statusCode,
				ContentType: pair.contentType,
				Length:      "0",
				Raw:         []byte("HTTP/1.1 200 OK\r\n\r\n"),
				Metadata:    metadata,
				RespondedAt: pair.requestedAt.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("inserting response %s: %v", pair.name, err)
			}
		}
		ids[pair.name] = id
		time.Sleep(2 * time.Millisecond)
	}
	return ids
}

func queryTestPairs() []queryPair {
	plus4 := time.FixedZone("+04", 4*3600)
	minus5 := time.FixedZone("-05", -5*3600)
	return []queryPair{
		{
			name: "a", scheme: "https", method: "GET", host: "api.example.com", path: "/api/users?id=1",
			requestedAt: time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC),
			metadata:    map[string]any{"extension": "workshop", "count": 5, "flag": true},
			statusCode:  200, contentType: "application/json",
		},
		{
			name: "b", scheme: "https", method: "POST", host: "www.example.com", path: "/API/users",
			requestedAt: time.Date(2024, 1, 1, 14, 30, 0, 0, plus4), // 10:30Z
			metadata:    map[string]any{"extension": "other"},
			statusCode:  500, contentType: "text/html",
		},
		{
			name: "c", scheme: "http", method: "GET", host: "example.com", path: "/login",
			requestedAt: time.Date(2024, 1, 1, 6, 0, 0, 0, minus5), // 11:00Z
			statusCode:  404, contentType: "text/plain",
		},
		{
			name: "d", scheme: "https", method: "PUT", host: "Example.com", path: "/api/v2",
			requestedAt: time.Date(2024, 1, 1, 11, 30, 0, 500_000_000, time.UTC).Local(),
			metadata:    map[string]any{"nested": map[string]any{"k": "v"}},
			statusCode:  503, contentType: "application/json; charset=utf-8",
		},
		{
			name: "e", scheme: "https", method: "GET", host: "other.org", path: "/",
			requestedAt: time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC),
		},
	}
}

func TestTrafficRepo_ListTrafficQuery(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	ids := seedQueryPairs(t, repo, queryTestPairs())

	tests := []struct {
		query string
		want  string // names newest first
	}{
		{query: ``, want: "edcba"},
		{query: `   `, want: "edcba"},

		{query: `host = "example.com"`, want: "c"},
		{query: `host = example.com`, want: "c"},
		{query: `host = "*.example.com"`, want: "ba"},
		{query: `host = *.example.com`, want: "ba"},
		{query: `host = "*example.com"`, want: "cba"},
		{query: `host = "*xample*"`, want: "dcba"},
		{query: `host = "*"`, want: "edcba"},
		{query: `host != "*.example.com"`, want: "edc"},
		{query: `host = "EXAMPLE.COM"`, want: ""},
		{query: `host = "%example%"`, want: ""},
		{query: `host = "_xample.com"`, want: ""},
		{query: `path = "/api/*"`, want: "da"},
		{query: `path = "/API/*"`, want: "b"},
		{query: `path = "*users*"`, want: "ba"},
		{query: `path = "/"`, want: "e"},
		{query: `method = "GET"`, want: "eca"},
		{query: `method = GET`, want: "eca"},
		{query: `method = "get"`, want: "eca"},
		{query: `method = "GeT"`, want: "eca"},
		{query: `method = get`, want: "eca"},
		{query: `method != "get"`, want: "db"},
		{query: `method = "po*"`, want: "b"},
		{query: `method = "*t"`, want: "edcba"},
		{query: `method = "*u*"`, want: "d"},
		{query: `method != "GET"`, want: "db"},
		{query: `scheme = "http"`, want: "c"},
		{query: `content_type = "application/json*"`, want: "da"},
		{query: `content_type = "*html"`, want: "b"},

		{query: `status_code = 500`, want: "b"},
		{query: `status_code != 500`, want: "edca"},
		{query: `status_code < 500`, want: "ca"},
		{query: `status_code <= 404`, want: "ca"},
		{query: `status_code > 404`, want: "db"},
		{query: `status_code >= 500`, want: "db"},
		{query: `status_code = -1`, want: ""},
		{query: `status_code != -1`, want: "edcba"},
		{query: `status_code:*`, want: "dcba"},
		{query: `NOT status_code:*`, want: "e"},
		{query: `-status_code:*`, want: "e"},
		{query: `status_code:* AND method = "GET"`, want: "ca"},
		{query: `NOT status_code:* AND method = "GET"`, want: "e"},

		{query: `requested_at >= "2024-01-01T10:30:00Z"`, want: "edcb"},
		{query: `requested_at < "2024-01-01T14:30:00+04:00"`, want: "a"},
		{query: `requested_at = "2024-01-01T10:30:00Z"`, want: "b"},
		{query: `requested_at != "2024-01-01T10:30:00Z"`, want: "edca"},
		{query: `requested_at > "2024-01-01T11:30:00Z" AND requested_at <= "2024-01-01T11:30:00.5Z"`, want: "d"},
		{query: `requested_at > timestamp("2024-01-01T11:00:00Z")`, want: "ed"},
		{query: `responded_at > "2024-01-01T10:00:30Z"`, want: "dcb"},
		{query: `NOT responded_at > "2024-01-01T10:00:30Z"`, want: "ea"},

		{query: `metadata.extension = "workshop"`, want: "a"},
		{query: `metadata.extension = workshop`, want: "a"},
		{query: `metadata.extension != "workshop"`, want: "edcb"},
		{query: `metadata.count = 5`, want: "a"},
		{query: `metadata.count = "5"`, want: ""},
		{query: `metadata.flag = true`, want: "a"},
		{query: `metadata.nested.k = "v"`, want: "d"},
		{query: `metadata."extension" = "other"`, want: "b"},
		{query: `metadata.missing = "x"`, want: ""},

		{query: `method = "GET" AND host = "other.org"`, want: "e"},
		{query: `method = "GET" host = "other.org"`, want: "e"},
		{query: `method = "GET" OR method = "PUT"`, want: "edca"},
		{query: `NOT method = "GET"`, want: "db"},
		{query: `-method = "GET"`, want: "db"},
		{query: `(method = "GET" OR method = "POST") AND status_code = 500`, want: "b"},
		{query: `NOT (method = "GET" OR method = "POST")`, want: "d"},
		// OR binds tighter than AND, so these read as POST AND (500 OR 404).
		{query: `method = "POST" AND status_code = 500 OR status_code = 404`, want: "b"},
		{query: `status_code = 404 OR status_code = 500 AND method = "POST"`, want: "b"},
		{query: `method = "POST" status_code = 500 OR status_code = 404`, want: "b"},
	}
	for _, test := range tests {
		t.Run(test.query, func(t *testing.T) {
			items, nextCursor, _, err := listPage(repo, nil, 200, test.query)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			want := make([]uuid.UUID, 0, len(test.want))
			for _, name := range test.want {
				want = append(want, ids[string(name)])
			}
			if got := idsOf(items); !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", namesOf(ids, want), namesOf(ids, got))
			}
			if nextCursor != nil {
				t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
			}
		})
	}
}

// A method stored in any case matches the method in any other case.
func TestTrafficRepo_ListTrafficQueryMethodStoredInAnyCase(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	ids := seedQueryPairs(t, repo, []queryPair{
		{name: "l", scheme: "https", method: "post", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200},
		{name: "m", scheme: "https", method: "PoSt", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200},
		{name: "g", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200},
	})
	for query, wantNames := range map[string]string{
		`method = "POST"`:  "ml",
		`method = "post"`:  "ml",
		`method != "POST"`: "g",
		`method = "PO*"`:   "ml",
	} {
		t.Run(query, func(t *testing.T) {
			items, _, _, err := listPage(repo, nil, 200, query)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			want := make([]uuid.UUID, 0, len(wantNames))
			for _, name := range wantNames {
				want = append(want, ids[string(name)])
			}
			if got := idsOf(items); !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", namesOf(ids, want), namesOf(ids, got))
			}
		})
	}
}

func TestTrafficRepo_ListTrafficQueryPaging(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	ids := seedQueryPairs(t, repo, queryTestPairs())

	items, nextCursor, _, err := listPage(repo, nil, 2, `method = "GET"`)
	if err != nil {
		t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
	}
	if got, want := idsOf(items), []uuid.UUID{ids["e"], ids["c"]}; !reflect.DeepEqual(got, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
	}
	if nextCursor == nil {
		t.Fatal("\nwanted:\nnext cursor\ngot:\nnil")
	}

	older, olderNext, _, err := listPage(repo, nextCursor, 2, `method = "GET"`)
	if err != nil {
		t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
	}
	if got, want := idsOf(older), []uuid.UUID{ids["a"]}; !reflect.DeepEqual(got, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
	}
	if olderNext != nil {
		t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", olderNext)
	}
}

// parserTokenName matches the AIP-160 library's token type names, which mean
// nothing to someone writing a query.
var parserTokenName = regexp.MustCompile(`\b(WS|TEXT|STRING|NUM|HEX)\b|trailing token`)

func TestTrafficRepo_ListTrafficQueryLimits(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	captureTextPairs(t, repo, textSearchPairs())

	// The most deeply nested queries allowed must still run in SQLite.
	for name, query := range map[string]string{
		"200 text terms":       strings.Repeat(`"abc" `, 200),
		"200 negated terms":    strings.Repeat(`NOT "abc" `, 100),
		"199 nested NOTs":      strings.Repeat(`NOT (`, 199) + `metadata.a.b = "v"` + strings.Repeat(`)`, 199),
		"200 ORed comparisons": strings.Repeat(`metadata.k != "v" OR `, 199) + `status_code >= 200`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := listPage(repo, nil, 10, query); err != nil {
				t.Fatalf("\nwanted:\nthe query to run\ngot:\n%v", err)
			}
		})
	}
}

// invalidTrafficQuery is one query the translator rejects, with the message
// it must contain and the position it must report.
type invalidTrafficQuery struct {
	query    string
	message  string
	position int
}

// invalidTrafficQueries is every invalid query the translator tests cover.
func invalidTrafficQueries() []invalidTrafficQuery {
	return []invalidTrafficQuery{
		{query: `stauts = 5`, message: `unknown field "stauts"`, position: 1},
		{query: `   stauts = 5`, message: `unknown field "stauts"`, position: 4},
		{query: `host = "a" AND stauts = 5`, message: `unknown field "stauts"`, position: 16},
		{query: `foo.bar = "x"`, message: `unknown field "foo.bar"`, position: 1},
		{query: `host.name = "x"`, message: `field "host" has no member "name"`, position: 1},
		{query: `host > "a"`, message: `operator > is not supported on host; use = or !=`, position: 1},
		{query: `host = 5`, message: `host needs a text value`, position: 8},
		{query: `status_code = "x"`, message: `status_code needs a whole number`, position: 15},
		{query: `status_code = 1.5`, message: `status_code needs a whole number`, position: 15},
		{query: `status_code:200`, message: `operator : on status_code takes only *, as in status_code:*`, position: 1},
		{query: `status_code:"200"`, message: `operator : on status_code takes only *, as in status_code:*`, position: 1},
		{query: `status_code:ok`, message: `operator : on status_code takes only *, as in status_code:*`, position: 1},
		{query: `host = "a" AND status_code:200`, message: `operator : on status_code takes only *, as in status_code:*`, position: 16},
		{query: `status_code.x:*`, message: `field "status_code" has no member "x"`, position: 1},
		{query: `requested_at > "yesterday"`, message: `"yesterday" is not an RFC 3339 timestamp`, position: 16},
		{query: `requested_at > 5`, message: `requested_at needs an RFC 3339 timestamp`, position: 16},
		{query: `metadata = "x"`, message: `compare a metadata key`, position: 1},
		{query: `metadata.k > 5`, message: `operator > is not supported on metadata keys`, position: 1},
		{query: `metadata.k:"x"`, message: `operator : on a metadata key takes only *, as in metadata.k:*`, position: 1},
		{query: `metadata.k:x*`, message: `operator : on a metadata key takes only *`, position: 1},
		{query: `foo(bar)`, message: `unknown function "foo"`, position: 1},
		{query: `(host = "a"`, message: `expected ")"`, position: 12},
		{query: `host = "a")`, message: `unexpected ")"`, position: 11},
		{query: `host = "a" AND`, message: `expected a condition after AND`, position: 12},
		{query: `host = "a" AND `, message: `expected a condition after AND`, position: 12},
		{query: `host = "a" OR`, message: `expected a condition after OR`, position: 12},
		{query: `host = "a" AND host = "b" AND`, message: `expected a condition after AND`, position: 27},
		{query: `NOT`, message: `expected a condition after NOT`, position: 1},
		{query: `host = "a" AND AND host = "b"`, message: `unexpected "AND"`, position: 16},
		{query: `status_code = 99999999999999999999`, message: `99999999999999999999 is not a valid number`, position: 15},
		{query: `status_code = 0xZZ`, message: `0x is not a valid number`, position: 15},
		{query: `status_code = 1e99`, message: `unexpected "e99"`, position: 16},
		{query: `host =`, message: `unexpected end of query`, position: 7},
		{query: `host = "unterminated`, message: `unterminated string`, position: 8},
		{query: `host = "é" AND status_code = "x"`, message: `status_code needs a whole number`, position: 30},
		{query: `host = "é" AND stauts = 5`, message: `unknown field "stauts"`, position: 16},
		{query: `id = 01937f5d-351a-7e68-936d-61a7a25661a3`, message: `quote the UUID: "01937f5d-351a-7e68-936d-61a7a25661a3"`, position: 6},
		{query: `id = a1937f5d-351a-7e68-936d-61a7a25661a3`, message: `quote the UUID`, position: 6},
		{query: `host = "a" AND id != 01937f5d-351a-7e68-936d-61a7a25661a3`, message: `quote the UUID`, position: 22},
		{query: `id = "not-a-uuid"`, message: `"not-a-uuid" is not a pair id`, position: 6},
		{query: `id = 5`, message: `id needs a quoted pair id`, position: 6},
		{query: `id > "01937f5d-351a-7e68-936d-61a7a25661a3"`, message: `operator > is not supported on id; use = or !=`, position: 1},
		{query: `id:*`, message: `operator : is not supported on id; use = or !=`, position: 1},
		{query: `id.x = "01937f5d-351a-7e68-936d-61a7a25661a3"`, message: `field "id" has no member "x"`, position: 1},
		{query: `regex(host, "(a")`, message: "error parsing regexp: missing closing ): `(a`", position: 13},
		{query: `host = "a" AND regex(path, "a{1001}")`, message: "error parsing regexp: invalid repeat count: `{1001}`", position: 28},
		{query: `NOT regex(host, "[z-a]")`, message: "error parsing regexp: invalid character class range: `z-a`", position: 17},
		{query: `regex(host, "\\")`, message: "error parsing regexp: trailing backslash at end of expression", position: 13},
		{query: `regex(path, "\d+")`, message: `invalid escape \d in a quoted string; write \\d for a backslash`, position: 14},
		{query: `host = "a" AND regex(path, "/v\d")`, message: `invalid escape \d in a quoted string; write \\d for a backslash`, position: 31},
		{query: `host = "\."`, message: `invalid escape \. in a quoted string; write \\. for a backslash`, position: 9},
		{query: `regex(path, "\bapi")`, message: `\b in a quoted string is a backspace; write \\b for a word boundary`, position: 13},
		{query: `regex(host)`, message: `regex takes a field and a quoted pattern, as in regex(path, "^/api/")`, position: 1},
		{query: `regex()`, message: `regex takes a field and a quoted pattern`, position: 1},
		{query: `regex(host, "a", "b")`, message: `regex takes a field and a quoted pattern`, position: 1},
		{query: `host = "a" AND regex(host, "a", "b")`, message: `regex takes a field and a quoted pattern`, position: 16},
		{query: `regex(host, a)`, message: `regex needs a quoted pattern, as in regex(host, "^/api/")`, position: 13},
		{query: `regex(host, 5)`, message: `regex needs a quoted pattern`, position: 13},
		{query: `regex(host, metadata.pattern)`, message: `regex needs a quoted pattern`, position: 13},
		{query: `regex(host, timestamp("2024-01-02T15:04:05Z"))`, message: `regex needs a quoted pattern`, position: 13},
		{query: `regex("host", "a")`, message: `regex needs a field name first, as in regex(path, "^/api/")`, position: 7},
		{query: `regex(5, "a")`, message: `regex needs a field name first`, position: 7},
		{query: `regex(stauts, "a")`, message: `unknown field "stauts"`, position: 7},
		{query: `regex(host.name, "a")`, message: `field "host" has no member "name"`, position: 7},
		{query: `regex(grpc_status, "1")`, message: `regex is not supported on grpc_status; use it on a text field such as host or path, or on status_code`, position: 7},
		{query: `regex(length, "1")`, message: `regex is not supported on length`, position: 7},
		{query: `regex(requested_at, "2024")`, message: `regex is not supported on requested_at`, position: 7},
		{query: `regex(responded_at, "2024")`, message: `regex is not supported on responded_at`, position: 7},
		{query: `regex(id, "^0193")`, message: `regex is not supported on id`, position: 7},
		{query: `regex(launchpad, "a")`, message: `regex is not supported on launchpad`, position: 7},
		{query: `regex(finding.cvss_score, "7")`, message: `regex is not supported on finding.cvss_score`, position: 7},
		{query: `regex(finding.id, "a")`, message: `field "finding" has no member "id"`, position: 7},
		{query: `regex(finding.severity.x, "a")`, message: `field "finding.severity" has no member "x"`, position: 7},
		{query: `regex(finding.severity, 5)`, message: `regex needs a quoted pattern, as in regex(finding.severity, "^/api/")`, position: 25},
		{query: `regex(finding.cvss_score, "(")`, message: "error parsing regexp: missing closing ): `(`", position: 27},
		{query: `regex(test_case.id, "a")`, message: `field "test_case" has no member "id"`, position: 7},
		{query: `regex(test_case.tags.x, "a")`, message: `field "test_case.tags" has no member "x"`, position: 7},
		{query: `finding:""`, message: `text term cannot be empty`, position: 9},
		{query: `finding.severity:"high"`, message: `operator : is not supported on finding.severity`, position: 1},
		{query: `finding.severity > "high"`, message: `operator > is not supported on finding.severity; use = or !=`, position: 1},
		{query: `finding.severity = 5`, message: `finding.severity needs a text value`, position: 20},
		{query: `finding.severity.x = "high"`, message: `field "finding.severity" has no member "x"`, position: 1},
		{query: `finding.cvss_score:*`, message: `operator : is not supported on finding.cvss_score`, position: 1},
		{query: `finding.cvss_score = "7.0"`, message: `finding.cvss_score needs a number`, position: 22},
		{query: `finding.cvss_score >= high`, message: `finding.cvss_score needs a number`, position: 23},
		{query: `test_case:""`, message: `text term cannot be empty`, position: 11},
		{query: `test_case.category:"Auth"`, message: `operator : is not supported on test_case.category`, position: 1},
		{query: `test_case.category < "Auth"`, message: `operator < is not supported on test_case.category; use = or !=`, position: 1},
		{query: `test_case.category = 5`, message: `test_case.category needs a text value`, position: 22},
		{query: `test_case.category.x = "Auth"`, message: `field "test_case.category" has no member "x"`, position: 1},
		{query: `test_case.tags = "owasp"`, message: `operator = is not supported on test_case.tags`, position: 1},
		{query: `test_case.tags != "owasp"`, message: `operator != is not supported on test_case.tags`, position: 1},
		{query: `test_case.tags:""`, message: `tag cannot be empty`, position: 16},
		{query: `test_case.tags.x:*`, message: `field "test_case.tags" has no member "x"`, position: 1},
		{query: `host = "a" AND finding.cvss_score = "x"`, message: `finding.cvss_score needs a number`, position: 37},
		{query: `regex(sitemap, "a")`, message: `regex is not supported on sitemap`, position: 7},
		{query: `regex(highlight, "3")`, message: `regex is not supported on highlight`, position: 7},
		{query: `regex(number, "1")`, message: `regex is not supported on number`, position: 7},
		{query: `regex(streamed, "a")`, message: `regex is not supported on streamed`, position: 7},
		// A regex on indexed text needs a literal the trigram index can find,
		// however the rest of the query narrows.
		{query: `regex(response_body, "\\d{16}")`, message: `a regex on response_body needs a literal of at least 3 characters, as in regex(response_body, "card=\\d{16}")`, position: 22},
		{query: `host = "a" AND regex(request_head, "ab.")`, message: `a regex on request_head needs a literal of at least 3 characters`, position: 36},
		{query: `regex(request_body, ".*")`, message: `a regex on request_body needs a literal`, position: 21},
		{query: `regex(response_head, "[a-z]{3}")`, message: `a regex on response_head needs a literal`, position: 22},
		{query: `regex(note, "TO|DO")`, message: `a regex on note needs a literal of at least 3 characters, as in regex(note, "card=\\d{16}")`, position: 13},
		{query: `regex(response_body, "(token|\\w+)=")`, message: `a regex on response_body needs a literal`, position: 22},
		{query: `regex(response_body, "token") OR regex(response_body, "\\w+")`, message: `a regex on response_body needs a literal`, position: 55},
		{query: `id = "01937f5d-351a-7e68-936d-61a7a25661a3" AND NOT regex(note, "a")`, message: `a regex on note needs a literal`, position: 65},
		{query: `regex(response_body, "(")`, message: "error parsing regexp: missing closing ): `(`", position: 22},
		{query: `regex(metadata, "a")`, message: `regex needs a metadata key, as in regex(metadata.extension, "^\\d+$")`, position: 7},
		{query: `host = "a" AND NOT regex(metadata, "")`, message: `regex needs a metadata key`, position: 26},
		{query: `regex(metadata.k, "(a")`, message: "error parsing regexp: missing closing ): `(a`", position: 19},
		{query: `regex(metadata.k, "\d")`, message: `invalid escape \d in a quoted string`, position: 20},
		{query: `regex(metadata.k, 5)`, message: `regex needs a quoted pattern, as in regex(metadata.k, "^\\d+$")`, position: 19},
		{query: `regex(metadata."a b".c, x)`, message: `regex needs a quoted pattern, as in regex(metadata."a b".c, "^\\d+$")`, position: 25},
		{query: `regex(metadata, 5)`, message: `regex needs a quoted pattern, as in regex(metadata.extension, "^\\d+$")`, position: 17},
		{query: `regex(metadata."a\\b", "x")`, message: `metadata key "a\\b" cannot contain a quote or backslash`, position: 7},
		{query: strings.Repeat(" ", maxQueryLength) + `host = "a"`, message: `query is longer than`, position: 1},
		{query: strings.Repeat(`"abc" `, 201), message: `query nests more than 200 conditions`, position: 1},
		{query: strings.Repeat(`"abc" AND `, 200) + `"abc"`, message: `query nests more than 200 conditions`, position: 1},
		{query: strings.Repeat(`NOT (`, 200) + `"abc"` + strings.Repeat(`)`, 200), message: `query nests more than 200 conditions`, position: 1001},
	}
}

func TestTrafficRepo_ListTrafficQueryErrors(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	seedQueryPairs(t, repo, queryTestPairs()[:1])

	for _, test := range invalidTrafficQueries() {
		t.Run(test.query, func(t *testing.T) {
			items, nextCursor, _, err := listPage(repo, nil, 200, test.query)
			var queryErr *domain.QueryError
			if !errors.As(err, &queryErr) {
				t.Fatalf("\nwanted:\n*domain.QueryError\ngot:\n%T %v", err, err)
			}
			if !strings.Contains(queryErr.Message, test.message) {
				t.Fatalf("\nwanted message containing:\n%s\ngot:\n%s", test.message, queryErr.Message)
			}
			if leaked := parserTokenName.FindString(queryErr.Message); leaked != "" {
				t.Fatalf("\nwanted:\nno parser token name in the message\ngot:\n%s (%s)", leaked, queryErr.Message)
			}
			if queryErr.Position != test.position {
				t.Fatalf("\nwanted position:\n%d\ngot:\n%d (%s)", test.position, queryErr.Position, queryErr.Message)
			}
			if items != nil || nextCursor != nil {
				t.Fatalf("\nwanted:\nno page\ngot:\n%v %v", items, nextCursor)
			}
			var validateErr *domain.QueryError
			if err := ValidateTrafficQuery(test.query, nil, nil, ""); !errors.As(err, &validateErr) || *validateErr != *queryErr {
				t.Fatalf("\nwanted ValidateTrafficQuery to return:\n%+v\ngot:\n%v", *queryErr, err)
			}
		})
	}
}

func TestTrafficRepo_ListTrafficQueryID(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	ids := seedQueryPairs(t, repo, queryTestPairs())

	tests := []struct {
		query string
		want  string // names newest first
	}{
		{query: `id = "{c}"`, want: "c"},
		{query: `id = "{C}"`, want: "c"},
		{query: `id != "{c}"`, want: "edba"},
		{query: `NOT id = "{c}"`, want: "edba"},
		{query: `id = "{c}" OR id = "{a}"`, want: "ca"},
		{query: `id = "{c}" AND method = "GET"`, want: "c"},
		{query: `id = "{c}" AND method = "POST"`, want: ""},
		{query: `id = "01937f5d-351a-7e68-936d-61a7a25661a3"`, want: ""},
	}
	for _, test := range tests {
		query := test.query
		for name, id := range ids {
			query = strings.ReplaceAll(query, "{"+name+"}", id.String())
			query = strings.ReplaceAll(query, "{"+strings.ToUpper(name)+"}", strings.ToUpper(id.String()))
		}
		t.Run(test.query, func(t *testing.T) {
			items, _, _, err := listPage(repo, nil, 200, query)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			want := make([]uuid.UUID, 0, len(test.want))
			for _, name := range test.want {
				want = append(want, ids[string(name)])
			}
			if got := idsOf(items); !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", namesOf(ids, want), namesOf(ids, got))
			}
		})
	}
}

func namesOf(ids map[string]uuid.UUID, got []uuid.UUID) string {
	var b strings.Builder
	for _, id := range got {
		for name, candidate := range ids {
			if candidate == id {
				b.WriteString(name)
			}
		}
	}
	return b.String()
}

func TestTrafficRepo_ListTrafficQueryMetadataHasKey(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	ids := seedQueryPairs(t, repo, []queryPair{
		{name: "s", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"highlight": "#EF4444"}},
		{name: "n", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"highlight": 3}},
		// In flight: a null in the response metadata would delete the key
		// (RFC 7396 merge).
		{name: "z", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at,
			metadata: map[string]any{"highlight": nil}},
		{name: "o", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"other": "highlight", "nested": map[string]any{"highlight": "x"}}},
		{name: "e", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at},
	})

	tests := []struct {
		query string
		want  string // names, newest first
	}{
		{query: `metadata.highlight:*`, want: "zns"},
		{query: `NOT metadata.highlight:*`, want: "eo"},
		{query: `-metadata.highlight:*`, want: "eo"},
		{query: `metadata.nested.highlight:*`, want: "o"},
		{query: `metadata."highlight":*`, want: "zns"},
	}
	for _, test := range tests {
		t.Run(test.query, func(t *testing.T) {
			items, _, _, err := listPage(repo, nil, 200, test.query)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			want := make([]uuid.UUID, 0, len(test.want))
			for _, name := range test.want {
				want = append(want, ids[string(name)])
			}
			if got := idsOf(items); !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", namesOf(ids, want), namesOf(ids, got))
			}
		})
	}
}

func TestTrafficRepo_StatusCodePresenceCountAndSelection(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	ids := seedQueryPairs(t, repo, queryTestPairs())
	all := []uuid.UUID{ids["a"], ids["b"], ids["c"], ids["d"], ids["e"]}

	for _, test := range []struct {
		query string
		want  string // names in order of all
	}{
		{query: `status_code:*`, want: "abcd"},
		{query: `NOT status_code:*`, want: "e"},
		{query: `-status_code:*`, want: "e"},
		{query: `status_code = -1`, want: ""},
	} {
		t.Run(test.query, func(t *testing.T) {
			count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: test.query})
			if err != nil {
				t.Fatalf("CountTraffic(%q): %v", test.query, err)
			}
			if count.Count != len(test.want) {
				t.Fatalf("CountTraffic(%q)\nwanted:\n%d\ngot:\n%d", test.query, len(test.want), count.Count)
			}

			sel := domain.Selection{Query: &domain.SelectionQuery{Text: test.query, AsOf: ids["e"]}}
			got, err := repo.SelectionIncludes(sel, all)
			if err != nil {
				t.Fatalf("SelectionIncludes(%q): %v", test.query, err)
			}
			want := make([]uuid.UUID, 0, len(test.want))
			for _, name := range test.want {
				want = append(want, ids[string(name)])
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("SelectionIncludes(%q)\nwanted:\n%v\ngot:\n%v", test.query, namesOf(ids, want), namesOf(ids, got))
			}
		})
	}
}
