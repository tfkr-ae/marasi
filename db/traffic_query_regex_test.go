package db

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// assertListed fails unless query lists exactly the pairs named by want,
// newest first.
func assertListed(t *testing.T, repo *Repository, ids map[string]uuid.UUID, query, want string) {
	t.Helper()
	items, _, _, err := listPage(repo, nil, 200, query)
	if err != nil {
		t.Fatalf("%s\nwanted:\nnil\ngot:\n%v", query, err)
	}
	wantIDs := make([]uuid.UUID, 0, len(want))
	for _, name := range want {
		wantIDs = append(wantIDs, ids[string(name)])
	}
	if got := idsOf(items); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("%s\nwanted:\n%v\ngot:\n%v", query, namesOf(ids, wantIDs), namesOf(ids, got))
	}
}

// Patterns are AIP-160 strings, so a regex backslash is written \\.
func TestTrafficRepo_ListTrafficQueryRegex(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := seedQueryPairs(t, repo, queryTestPairs())

	for _, test := range []struct {
		query string
		want  string // names newest first
	}{
		// Unanchored, case-sensitive.
		{query: `regex(host, "example")`, want: "cba"},
		{query: `regex(host, "example\\.com$")`, want: "cba"},
		{query: `regex(host, "\\.example\\.com$")`, want: "ba"},
		{query: `regex(host, "^example\\.com$")`, want: "c"},
		{query: `regex(host, "(?i)^example\\.com$")`, want: "dc"},
		{query: `regex(host, "^(api|www)\\.")`, want: "ba"},
		{query: `regex(path, "^/api/v\\d+$")`, want: "d"},
		{query: `regex(path, "users")`, want: "ba"},
		{query: `regex(path, "API")`, want: "b"},
		{query: `regex(path, "(?i)^/api")`, want: "dba"},
		{query: `regex(path, "\\?id=\\d")`, want: "a"},
		{query: `regex(path, "^/$")`, want: "e"},
		// method keeps its stored case.
		{query: `regex(method, "GET")`, want: "eca"},
		{query: `regex(method, "get")`, want: ""},
		{query: `regex(method, "(?i)get")`, want: "eca"},
		{query: `regex(method, "^P")`, want: "db"},
		{query: `regex(scheme, "^http$")`, want: "c"},
		{query: `regex(content_type, "json")`, want: "da"},
		{query: `regex(content_type, "^text/")`, want: "cb"},
		// e has no response, so its content type is "", which is no value:
		// no pattern matches it, and NOT includes it.
		{query: `regex(content_type, ".*")`, want: "dcba"},
		{query: `regex(content_type, "^$")`, want: ""},
		{query: `NOT regex(content_type, ".*")`, want: "e"},
		{query: `NOT regex(content_type, "json")`, want: "ecb"},
		{query: `NOT regex(host, "example")`, want: "ed"},
		{query: `regex(host, "example") AND method = "GET"`, want: "ca"},
		{query: `regex(host, "example") method = "GET"`, want: "ca"},
		{query: `regex(path, "login") OR regex(host, "\\.org$")`, want: "ec"},
		{query: `host = "other.org" OR regex(path, "login")`, want: "ec"},
		{query: `regex(host, "example") AND NOT regex(path, "(?i)api")`, want: "c"},
		{query: `NOT (regex(method, "GET") OR regex(method, "POST"))`, want: "d"},
		{query: `regex(host, "example") AND status_code >= 500`, want: "b"},
		// status_code matches its decimal text. e is in flight, so it has
		// no status code: no pattern matches it, and NOT includes it.
		{query: `regex(status_code, "^5\\d\\d$")`, want: "db"},
		{query: `regex(status_code, "^(404|503)$")`, want: "dc"},
		{query: `regex(status_code, "0")`, want: "dcba"},
		{query: `regex(status_code, ".*")`, want: "dcba"},
		{query: `regex(status_code, "^-")`, want: ""},
		{query: `regex(status_code, "^4")`, want: "c"},
		{query: `NOT regex(status_code, "^5")`, want: "eca"},
		{query: `regex(status_code, "^[45]") AND regex(host, "example")`, want: "cb"},
	} {
		t.Run("should list "+strconv.Quote(test.want)+" for "+test.query, func(t *testing.T) {
			assertListed(t, repo, ids, test.query, test.want)
		})
	}
}

// A pattern has no length limit of its own: the query cap and Go's own
// limits bound it.
func TestTrafficRepo_ListTrafficQueryRegexLimits(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := seedQueryPairs(t, repo, queryTestPairs())

	keywords := make([]string, 60)
	for i := range keywords {
		keywords[i] = fmt.Sprintf("secret_keyword_number_%02d", i)
	}
	keywords[59] = "login"
	alternation := `regex(path, "(` + strings.Join(keywords, "|") + `)")`
	if len(alternation) < 1400 {
		t.Fatalf("\nwanted:\nan alternation of at least 1400 bytes\ngot:\n%d bytes", len(alternation))
	}
	assertListed(t, repo, ids, alternation, "c")
	assertListed(t, repo, ids, `regex(path, "^/(a|p|i|/){1000}")`, "")

	for query, message := range map[string]string{
		`regex(path, "(a{1000}){1000}")`: "error parsing regexp: invalid repeat count",
		`regex(path, "a{1001}")`:         "error parsing regexp: invalid repeat count",
	} {
		_, _, _, err := listPage(repo, nil, 200, query)
		var queryErr *domain.QueryError
		if !errors.As(err, &queryErr) || !strings.Contains(queryErr.Message, message) || queryErr.Position != 13 {
			t.Fatalf("%s\nwanted:\n%s at 13\ngot:\n%v", query, message, err)
		}
	}
}

// A regex counts, counts by field and selects the pairs it lists.
func TestTrafficRepo_RegexCountAndSelection(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := seedQueryPairs(t, repo, queryTestPairs())
	all := []uuid.UUID{ids["a"], ids["b"], ids["c"], ids["d"], ids["e"]}

	for _, test := range []struct {
		query string
		want  string // names in order of all
		codes []domain.TrafficFieldCount
	}{
		{query: `regex(host, "example\\.com$")`, want: "abc",
			codes: []domain.TrafficFieldCount{{Value: "200", Count: 1}, {Value: "404", Count: 1}, {Value: "500", Count: 1}}},
		{query: `NOT regex(host, "(?i)example")`, want: "e",
			codes: []domain.TrafficFieldCount{{Value: "", Count: 1}}},
		{query: `regex(path, "^/api/") OR regex(method, "^PO")`, want: "abd",
			codes: []domain.TrafficFieldCount{{Value: "200", Count: 1}, {Value: "500", Count: 1}, {Value: "503", Count: 1}}},
		{query: `regex(status_code, "^5")`, want: "bd",
			codes: []domain.TrafficFieldCount{{Value: "500", Count: 1}, {Value: "503", Count: 1}}},
		{query: `NOT regex(status_code, "^5")`, want: "ace",
			codes: []domain.TrafficFieldCount{{Value: "200", Count: 1}, {Value: "404", Count: 1}, {Value: "", Count: 1}}},
		{query: `regex(host, "nothing-matches")`, want: ""},
	} {
		t.Run("should count, count by field and select "+strconv.Quote(test.want)+" for "+test.query, func(t *testing.T) {
			count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: test.query})
			if err != nil {
				t.Fatalf("CountTraffic(%q)\nwanted:\nnil\ngot:\n%v", test.query, err)
			}
			if count.Count != len(test.want) {
				t.Fatalf("CountTraffic(%q)\nwanted:\n%d\ngot:\n%d", test.query, len(test.want), count.Count)
			}

			byCode, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Text: test.query, Field: "status_code"})
			if err != nil {
				t.Fatalf("CountTrafficByField(%q)\nwanted:\nnil\ngot:\n%v", test.query, err)
			}
			if got := fieldCounts(byCode); !reflect.DeepEqual(got, test.codes) {
				t.Fatalf("CountTrafficByField(%q)\nwanted:\n%+v\ngot:\n%+v", test.query, test.codes, got)
			}

			sel := domain.Selection{Query: &domain.SelectionQuery{Text: test.query, AsOf: ids["e"]}}
			got, err := repo.SelectionIncludes(sel, all)
			if err != nil {
				t.Fatalf("SelectionIncludes(%q)\nwanted:\nnil\ngot:\n%v", test.query, err)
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

// A regex query compiles its pattern once, not once per row. Not parallel,
// so no other test compiles a pattern while it counts.
func TestTrafficRepo_RegexCompilesItsPatternOnce(t *testing.T) {
	repo, teardown := setupTestDB(t)
	defer teardown()
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	var pairs []queryPair
	for i := range 40 {
		pairs = append(pairs, queryPair{name: string(rune('A' + i)), scheme: "https", method: "GET", host: "once.example.com",
			path: "/compile-once/" + string(rune('A'+i)), requestedAt: at, statusCode: 200})
	}
	seedQueryPairs(t, repo, pairs)

	query := `regex(path, "^/compile-once/[A-Z]$") AND regex(host, "^once\\.")`
	before := queryRegexps.compiles.Load()
	items, _, _, err := listPage(repo, nil, 200, query)
	if err != nil {
		t.Fatalf("listing\nwanted:\nnil\ngot:\n%v", err)
	}
	count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: query})
	if err != nil {
		t.Fatalf("counting\nwanted:\nnil\ngot:\n%v", err)
	}
	if len(items) != 26 || count.Count != 26 {
		t.Fatalf("\nwanted:\n26 listed and counted\ngot:\n%d listed, %d counted", len(items), count.Count)
	}
	if compiles := queryRegexps.compiles.Load() - before; compiles != 2 {
		t.Fatalf("\nwanted:\neach of 2 patterns compiled once over 40 pairs, read twice\ngot:\n%d compiles", compiles)
	}
}

// A query with more distinct patterns than the old 256-pattern cache held
// still compiles each one once: its patterns never evict each other. Not
// parallel, so no other test compiles a pattern while it counts.
func TestTrafficRepo_RegexCompilesManyPatternsOnce(t *testing.T) {
	repo, teardown := setupTestDB(t)
	defer teardown()
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	var pairs []queryPair
	for i := range 5 {
		pairs = append(pairs, queryPair{name: string(rune('a' + i)), scheme: "https", method: "GET", host: "many.example.com",
			path: "/many/" + string(rune('a'+i)), requestedAt: at, statusCode: 200})
	}
	seedQueryPairs(t, repo, pairs)

	// Groups of ten keep the query under the nesting cap. No pattern
	// matches, so every pair runs every pattern. The patterns are new to
	// this run, so none is cached already.
	const patterns = 270
	base := time.Now().UnixNano()%800000 + 100000
	var groups []string
	for g := range patterns / 10 {
		var group []string
		for i := range 10 {
			group = append(group, fmt.Sprintf(`regex(host,"^%d$")`, base+int64(g*10+i)))
		}
		groups = append(groups, "("+strings.Join(group, " OR ")+")")
	}
	query := strings.Join(groups, " OR ")
	before := queryRegexps.compiles.Load()
	items, _, _, err := listPage(repo, nil, 200, query)
	if err != nil {
		t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
	}
	if len(items) != 0 {
		t.Fatalf("\nwanted:\nno pairs\ngot:\n%d pairs", len(items))
	}
	if compiles := queryRegexps.compiles.Load() - before; compiles != patterns {
		t.Fatalf("\nwanted:\n%d compiles, one per pattern\ngot:\n%d compiles", patterns, compiles)
	}
}

// The route, protocol and framing fields, where a pair with no value never
// matches and NOT includes it.
func TestTrafficRepo_ListTrafficQueryRegexRouteProtocolAndFraming(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	ids := map[string]uuid.UUID{}
	respond := func(id uuid.UUID, route *domain.RouteSnapshot) {
		t.Helper()
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200, Raw: []byte{}, Metadata: map[string]any{},
			RespondedAt: time.Now(), Route: route,
		}); err != nil {
			t.Fatalf("InsertResponse()\nwanted:\nnil\ngot:\n%v", err)
		}
	}
	// d: direct over h2; p: through corp-proxy over http/1.1; n: in flight,
	// with no route; g: a gRPC call; s: server-sent events.
	ids["d"] = insertProtocolPair(t, repo, domain.ProtocolHTTP2, domain.ProtocolHTTP2)
	respond(ids["d"], &domain.RouteSnapshot{})
	ids["p"] = insertProtocolPair(t, repo, domain.ProtocolHTTP1, domain.ProtocolHTTP1)
	respond(ids["p"], &domain.RouteSnapshot{Name: "corp-proxy", Address: "http://10.0.0.1:3128"})
	ids["n"] = insertProtocolPair(t, repo, domain.ProtocolHTTP2, domain.ProtocolHTTP1)
	ids["g"] = insertStreamedPair(t, repo, &domain.StreamedState{Request: framing("grpc"), Response: framing("grpc")})
	ids["s"] = insertStreamedPair(t, repo, &domain.StreamedState{Response: framing("sse")})

	for _, test := range []struct {
		query string
		want  string // names newest first
	}{
		{query: `regex(upstream_proxy, "^corp-")`, want: "p"},
		// A direct route stores "", which is no value.
		{query: `regex(upstream_proxy, "^$")`, want: ""},
		{query: `regex(upstream_proxy, "")`, want: "p"},
		{query: `NOT regex(upstream_proxy, "proxy")`, want: "sgnd"},
		{query: `NOT regex(upstream_proxy, "")`, want: "sgnd"},
		{query: `regex(client_protocol, "^h2$")`, want: "nd"},
		{query: `regex(origin_protocol, "http/1\\.\\d")`, want: "sgnp"},
		{query: `regex(request_framing, "^grpc")`, want: "g"},
		{query: `regex(response_framing, "grpc|sse")`, want: "sg"},
		{query: `regex(response_framing, "")`, want: "sg"},
		{query: `NOT regex(request_framing, "")`, want: "snpd"},
	} {
		t.Run("should list "+strconv.Quote(test.want)+" for "+test.query, func(t *testing.T) {
			assertListed(t, repo, ids, test.query, test.want)
		})
	}
}

// A method stored in any case matches only its stored case, unless the
// pattern ignores case.
func TestTrafficRepo_ListTrafficQueryRegexMethodStoredInAnyCase(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	ids := seedQueryPairs(t, repo, []queryPair{
		{name: "l", scheme: "https", method: "post", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200},
		{name: "m", scheme: "https", method: "PoSt", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200},
		{name: "g", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200},
	})
	for query, want := range map[string]string{
		`regex(method, "POST")`:         "",
		`regex(method, "post")`:         "l",
		`regex(method, "(?i)^post$")`:   "ml",
		`NOT regex(method, "(?i)pOsT")`: "g",
	} {
		t.Run("should list "+strconv.Quote(want)+" for "+query, func(t *testing.T) {
			assertListed(t, repo, ids, query, want)
		})
	}
}

// A regex on a metadata key matches the key's value only when it is a JSON
// string. A missing key and any other JSON value do not match.
func TestTrafficRepo_ListTrafficQueryRegexMetadata(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	ids := seedQueryPairs(t, repo, []queryPair{
		{name: "d", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": "1234"}},
		{name: "w", scheme: "https", method: "POST", host: "b.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": "workshop", "nested": map[string]any{"k": "v42"}}},
		// Each JSON type that is not a string, in a value that a pattern
		// would match if it were read as text.
		{name: "n", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": 1234}},
		{name: "f", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": 12.5}},
		{name: "t", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": true}},
		// In flight: a null in the response metadata would delete the key.
		{name: "z", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at,
			metadata: map[string]any{"extension": nil}},
		{name: "o", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": map[string]any{"k": "1234"}}},
		{name: "a", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"extension": []any{"1234"}}},
		{name: "m", scheme: "https", method: "GET", host: "a.example.com", path: "/", requestedAt: at, statusCode: 200,
			metadata: map[string]any{"other": "1234"}},
	})
	for query, want := range map[string]string{
		`regex(metadata.extension, "^\\d+$")`:                                 "d",
		`regex(metadata.extension, "\\d")`:                                    "d",
		`regex(metadata.extension, "")`:                                       "wd",
		`regex(metadata.extension, "true|null")`:                              "",
		`regex(metadata.extension, "k|\\[|\\{")`:                              "w",
		`regex(metadata.extension, "(?i)SHOP$")`:                              "w",
		`regex(metadata.missing, "")`:                                         "",
		`regex(metadata."extension", "^work")`:                                "w",
		`regex(metadata.nested.k, "^v\\d+$")`:                                 "w",
		`regex(metadata.extension.k, "1234")`:                                 "o",
		`NOT regex(metadata.extension, "^\\d+$")`:                             "maoztfnw",
		`NOT regex(metadata.missing, "")`:                                     "maoztfnwd",
		`regex(metadata.extension, "") AND method = "POST"`:                   "w",
		`regex(metadata.extension, "^\\d") OR regex(host, "^b\\.")`:           "wd",
		`regex(metadata.extension, "") AND NOT regex(metadata.nested.k, "v")`: "d",
		`metadata.extension = 1234 OR regex(metadata.extension, "^1")`:        "nd",
	} {
		t.Run("should list "+strconv.Quote(want)+" for "+query, func(t *testing.T) {
			assertListed(t, repo, ids, query, want)
		})
	}
}
