//go:build bench1m

// The ledger benchmarks measure the targets of the ledger-redesign-support
// spec against a reference project from the fixture package. They are a
// manual release step, behind the bench1m build tag; CI never runs them.
//
// # Running
//
// Build a fixture once, outside the repository:
//
//	go run ./internal/ledgerbench/cmd/ledgerfixture -pairs 1000000 -seed 1 -out ~/fixtures/ledger-1m.marasi
//
// Then run every case, or narrow with -bench:
//
//	MARASI_BENCH_FIXTURE=~/fixtures/ledger-1m.marasi \
//	  go test -tags bench1m -run '^$' -bench . -benchtime 30x -timeout 3h ./internal/ledgerbench/
//
// The fixture is opened with db.New, so a fixture built by an older binary
// is migrated in place on the first run. Rebuild it after a schema change
// for a clean steady-state baseline.
//
// Each case reports p50-ms and p95-ms; p95 is what passes or fails against
// target-ms, and pass is 1 or 0. Set MARASI_BENCH_GATE=1 to make a miss fail
// the run. A case stops sampling after MARASI_BENCH_CASE_BUDGET (default 2m)
// with at least 5 samples, so a slow case reports fewer samples than 30;
// samples says how many. The first benchmark prints the run environment.
//
// OS-cold runs (case 28) purge the OS cache before every run with
// `sudo -n purge`, so they need passwordless sudo for purge and are skipped
// unless MARASI_BENCH_OS_COLD=1. They are reported, never gated.
//
// # Policy
//
// Cases measure through the Repository, and where a route exists through
// the service handler too, never raw SQL, so row scanning, UUID and time
// parsing, metadata decoding and the completeness check all count. Pages
// are 200 pairs.
//
//   - Warm (ledgerbench.Measure): one Repository for every run; the first
//     run is discarded.
//   - Connection-cold (ledgerbench.MeasureCold): a new sql.DB and Repository
//     on every run, with the OS cache warm. The mode for opening a project
//     and the first query.
//   - Write cases run on ledgerbench.CloneProject copies, never the fixture.
//
// # Adding a case
//
// A ticket that makes a case runnable adds it here, named with its number in
// the ticket 01 list so -bench can pick it out:
//
//   - A query case is one more queryCase in queryCases: a domain.TrafficQuery
//     built from the manifest's planted facts, and its target. It runs warm
//     through the Repository (repo) and GET /traffic (service).
//   - Any other case is a sub-benchmark of the Benchmark function for its
//     area, or a new Benchmark function: get the project with
//     benchProject(b), open what it needs, and call Measure or MeasureCold
//     with the case's ledgerbench.Target. Mark (P) cases Pathological.
//   - When the case needs a fact the fixture does not plant yet, add it to
//     fixture.Manifest and plant it in the generator.
//
// Every case lists traffic through listPage and trafficURL; a change to
// ListTraffic or GET /traffic changes those two.
//
// Then record the case's baseline in the spec's benchmarks.md.
package ledgerbench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/ledgerbench"
	"github.com/tfkr-ae/marasi/internal/ledgerbench/fixture"
	"github.com/tfkr-ae/marasi/service"
)

const (
	fixtureEnv = "MARASI_BENCH_FIXTURE"
	osColdEnv  = "MARASI_BENCH_OS_COLD"
	pageSize   = 200
)

// project is the fixture a run measures, with facts read from it once.
type project struct {
	path     string
	manifest *fixture.Manifest
	// deepCursor continues a list from the pair halfway back.
	deepCursor string
	// contentTypes is every content type the project has, for excluding
	// every pair.
	contentTypes []string
	// unindexed is a copy whose traffic index job was rebuilt and has not
	// run, standing in for a project just upgraded.
	unindexed string
}

var (
	projectOnce sync.Once
	theProject  *project
	projectErr  error
)

// benchProject returns the fixture named by MARASI_BENCH_FIXTURE, and prints
// the run environment the first time.
func benchProject(b *testing.B) *project {
	b.Helper()
	path := os.Getenv(fixtureEnv)
	if path == "" {
		b.Skipf("set %s to a fixture built by ledgerfixture", fixtureEnv)
	}
	projectOnce.Do(func() { theProject, projectErr = loadProject(path) })
	if projectErr != nil {
		b.Fatal(projectErr)
	}
	return theProject
}

func loadProject(path string) (*project, error) {
	env, err := ledgerbench.ProbeEnvironment(path)
	if err != nil {
		return nil, err
	}
	manifest, err := fixture.ReadManifest(path)
	if err != nil {
		return nil, err
	}
	fmt.Printf("fixture: %s (%d pairs, seed %d)\n%s", path, manifest.Pairs, manifest.Seed, env)

	conn, err := db.New(path, quiet())
	if err != nil {
		return nil, err
	}
	repo := db.NewProxyRepo(conn)
	defer repo.Close()
	p := &project{path: path, manifest: manifest}
	middle := manifest.MiddleID
	page, err := repo.ListTraffic(domain.TrafficQuery{AsOf: &middle, Limit: 1})
	if err != nil {
		return nil, err
	}
	if page.NextCursor == nil {
		return nil, fmt.Errorf("no pairs older than the middle pair %s", middle)
	}
	p.deepCursor = *page.NextCursor
	counts, err := repo.CountContentTypes()
	if err != nil {
		return nil, err
	}
	for _, count := range counts.Counts {
		if count.ContentType != "" {
			p.contentTypes = append(p.contentTypes, count.ContentType)
		}
	}
	return p, nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var unindexedOnce sync.Once

// unindexedProject returns a copy of the fixture whose traffic index job has
// been rebuilt and not run again, made once per run.
func unindexedProject(b *testing.B, p *project) string {
	b.Helper()
	unindexedOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ledgerbench-unindexed-")
		if err != nil {
			projectErr = err
			return
		}
		clone, err := ledgerbench.CloneProject(p.path, dir)
		if err != nil {
			projectErr = err
			return
		}
		conn, err := db.New(clone, quiet())
		if err != nil {
			projectErr = err
			return
		}
		repo := db.NewProxyRepo(conn)
		defer repo.Close()
		if err := repo.RebuildJob(domain.JobTrafficIndex); err != nil {
			projectErr = fmt.Errorf("rebuilding the traffic index: %w", err)
			return
		}
		p.unindexed = clone
	})
	if projectErr != nil {
		b.Fatal(projectErr)
	}
	return p.unindexed
}

// cloneOf returns a throwaway copy of the project at path, removed when b ends.
func cloneOf(b *testing.B, path string) string {
	b.Helper()
	clone, err := ledgerbench.CloneProject(path, b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	return clone
}

func openRepo(b *testing.B, path string) *db.Repository {
	b.Helper()
	conn, err := db.New(path, quiet())
	if err != nil {
		b.Fatal(err)
	}
	repo := db.NewProxyRepo(conn)
	b.Cleanup(func() { repo.Close() })
	return repo
}

// listPage reads one page of q, the way every case lists traffic, and
// reports whether the traffic index was complete.
func listPage(repo *db.Repository, q domain.TrafficQuery) (complete bool, err error) {
	q.Limit = pageSize
	page, err := repo.ListTraffic(q)
	return page.Complete[domain.JobTrafficIndex], err
}

// trafficURL is the GET /traffic request for q.
func trafficURL(q domain.TrafficQuery) string {
	values := url.Values{"limit": {fmt.Sprint(pageSize)}}
	if q.Text != "" {
		values.Set("q", q.Text)
	}
	for _, excluded := range q.Exclusion {
		values.Add("exclude", excluded)
	}
	if q.Cursor != "" {
		values.Set("cursor", q.Cursor)
	}
	if q.AsOf != nil {
		values.Set("as_of", q.AsOf.String())
	}
	if q.OrderBy != "" {
		values.Set("order_by", q.OrderBy)
	}
	if q.Direction == domain.Backward {
		values.Set("direction", "backward")
	}
	return "/traffic?" + values.Encode()
}

// queryCase is one warm list benchmark.
type queryCase struct {
	name   string
	query  func(p *project) domain.TrafficQuery
	target ledgerbench.Target
}

func text(format string, facts ...func(m *fixture.Manifest) any) func(*project) domain.TrafficQuery {
	return func(p *project) domain.TrafficQuery {
		args := make([]any, len(facts))
		for i, fact := range facts {
			args[i] = fact(p.manifest)
		}
		return domain.TrafficQuery{Text: fmt.Sprintf(format, args...)}
	}
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// commonBodyPattern matches the e-mail addresses in every fixture JSON
// body, about 37% of bodies.
func commonBodyPattern(*fixture.Manifest) any { return `\w+\.\w+@example\.com` }

// stretchTypes are the content types of the fixture's excluded stretches,
// exact and in major/* form.
var (
	stretchTypes = []string{
		"image/png", "image/jpeg", "image/gif", "image/webp", "image/svg+xml",
		"font/woff2", "font/woff", "text/css", "application/javascript", "application/octet-stream",
	}
	stretchMajorForms = []string{"image/*", "font/*", "text/css", "application/javascript", "application/octet-stream"}
)

// excludedStretch reads as of the newest pair of the excluded stretch with
// the given number of pairs, so the newest pairs a page can see are all
// excluded.
func excludedStretch(fraction int, exclusion []string) func(*project) domain.TrafficQuery {
	return func(p *project) domain.TrafficQuery {
		stretch := p.manifest.ExcludedStretches[0]
		for _, s := range p.manifest.ExcludedStretches {
			if s.Pairs == p.manifest.Pairs/fraction {
				stretch = s
			}
		}
		newest := stretch.Newest
		return domain.TrafficQuery{Exclusion: exclusion, AsOf: &newest}
	}
}

// queryCases are the list cases the code can run. Numbers are the ticket 01
// list.
var queryCases = []queryCase{
	{"03-unfiltered", text(""), ledgerbench.Target{Max: ms(20)}},
	{"03-deep-cursor", func(p *project) domain.TrafficQuery { return domain.TrafficQuery{Cursor: p.deepCursor} },
		ledgerbench.Target{Max: ms(20)}},
	{"04-seed-exclusion", func(*project) domain.TrafficQuery { return domain.TrafficQuery{Exclusion: fixture.SeedExclusion} },
		ledgerbench.Target{Max: ms(30)}},
	// Case 5: the newest 1% (10k at 1M) and 10% (100k at 1M) all excluded.
	{"05-newest-1pct-excluded-exact", excludedStretch(100, stretchTypes), ledgerbench.Target{Max: ms(150)}},
	{"05-newest-1pct-excluded-major", excludedStretch(100, stretchMajorForms), ledgerbench.Target{Max: ms(150)}},
	{"05-newest-10pct-excluded-exact", excludedStretch(10, stretchTypes), ledgerbench.Target{Max: ms(500), Pathological: true}},
	{"05-newest-10pct-excluded-major", excludedStretch(10, stretchMajorForms), ledgerbench.Target{Max: ms(500), Pathological: true}},
	// Case 6: pairs with no content type are never excluded, so
	// status_code >= 0 leaves out the in-flight ones and the result is empty.
	{"06-every-pair-excluded", func(p *project) domain.TrafficQuery {
		return domain.TrafficQuery{Text: "status_code >= 0", Exclusion: p.contentTypes}
	}, ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
	{"07-sparse-host-spread", text("host = %q", func(m *fixture.Manifest) any { return m.SpreadHost }), ledgerbench.Target{Max: ms(150)}},
	{"08-sparse-host-old", text("host = %q", func(m *fixture.Manifest) any { return m.OldHost }), ledgerbench.Target{Max: ms(150)}},
	{"08-sparse-host-old-under-a-page", text("host = %q", func(m *fixture.Manifest) any { return m.RareOldHost }),
		ledgerbench.Target{Max: ms(150)}},
	{"09-path-wildcard-dense", text("path = %q", func(m *fixture.Manifest) any { return m.GraphQLPattern }), ledgerbench.Target{Max: ms(150)}},
	{"09-host-wildcard-dense", text("host = %q", func(m *fixture.Manifest) any { return m.DenseHostPattern }), ledgerbench.Target{Max: ms(150)}},
	{"09-host-negation-dense", text("host != %q", func(m *fixture.Manifest) any { return m.DominantHost }), ledgerbench.Target{Max: ms(150)}},
	{"09-host-wildcard-sparse", text("host = %q", func(m *fixture.Manifest) any { return m.SparseHostPattern }),
		ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
	{"10-server-errors", text("status_code >= 500"), ledgerbench.Target{Max: ms(150)}},
	{"11-highlight-old-cluster", text("highlight = %d", func(m *fixture.Manifest) any { return m.OldHighlight }),
		ledgerbench.Target{Max: ms(50)}},
	{"12-launchpad-big", text("launchpad = %q", func(m *fixture.Manifest) any { return m.BigLaunchpad }), ledgerbench.Target{Max: ms(150)}},
	{"12-launchpad-old", text("launchpad = %q", func(m *fixture.Manifest) any { return m.OldLaunchpad }), ledgerbench.Target{Max: ms(150)}},
	{"12-launchpad-any", text("launchpad:*"), ledgerbench.Target{Max: ms(150)}},
	{"12-finding-small", text("finding = %q", func(m *fixture.Manifest) any { return m.SmallFinding }), ledgerbench.Target{Max: ms(150)}},
	{"12-test-case-large", text("test_case = %q", func(m *fixture.Manifest) any { return m.LargeTestCase }), ledgerbench.Target{Max: ms(150)}},
	// Case 14: the day before the newest pair. requested_at adds only a lower
	// id bound (ticket 07), so this is (P) at 500 ms.
	{"14-requested-at-yesterday", text("requested_at >= %q AND requested_at < %q",
		func(m *fixture.Manifest) any { return m.Newest.Add(-48 * time.Hour).Format(time.RFC3339) },
		func(m *fixture.Manifest) any { return m.Newest.Add(-24 * time.Hour).Format(time.RFC3339) }),
		ledgerbench.Target{Max: ms(500), Pathological: true}},
	{"13-metadata-extension", text("metadata.extension = %q", func(m *fixture.Manifest) any { return m.RareExtension }),
		ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
	{"15-rare-text", text("%q", func(m *fixture.Manifest) any { return m.RareTerm }), ledgerbench.Target{Max: ms(50)}},
	{"16-common-text-term", text("%s", func(m *fixture.Manifest) any { return m.CommonTerm }),
		ledgerbench.Target{Max: ms(500), Pathological: true}},
	{"16-common-text-phrase", text("response_head:%q", func(m *fixture.Manifest) any { return m.CommonPhrase }),
		ledgerbench.Target{Max: ms(500), Pathological: true}},
	{"17-text-and-sparse-host", text("%s AND host = %q",
		func(m *fixture.Manifest) any { return m.CommonTerm }, func(m *fixture.Manifest) any { return m.OldHost }),
		ledgerbench.Target{Max: time.Second, Pathological: true}},
	{"17-not-text", text("NOT %s", func(m *fixture.Manifest) any { return m.CommonTerm }),
		ledgerbench.Target{Max: time.Second, Pathological: true}},
	{"17-text-and-exclusion", func(p *project) domain.TrafficQuery {
		return domain.TrafficQuery{Text: p.manifest.CommonTerm, Exclusion: fixture.SeedExclusion}
	}, ledgerbench.Target{Max: time.Second, Pathological: true}},
	// Ticket 07 makes a top-level OR of index-driven branches a UNION.
	{"18-host-or-note", text("host = %q OR note:%q",
		func(m *fixture.Manifest) any { return m.RareOldHost }, func(m *fixture.Manifest) any { return m.RareNoteTerm }),
		ledgerbench.Target{Max: ms(150)}},

	// regex(...) on a structured text field, from the regex-in-queries
	// spec. Nothing indexes a regex, so each pair is checked newest first
	// until a page fills: the dense case stops early, and the sparse case
	// checks every pair.
	{"regex-structured-dense", text("regex(host, %q)", func(m *fixture.Manifest) any {
		return regexp.QuoteMeta(strings.TrimPrefix(m.DenseHostPattern, "*")) + "$"
	}), ledgerbench.Target{Max: ms(150)}},
	{"regex-structured-sparse", text("regex(host, %q)", func(m *fixture.Manifest) any {
		return regexp.QuoteMeta(strings.TrimPrefix(m.SparseHostPattern, "*")) + "$"
	}), ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
	// A metadata key is not indexed either, so a rare value checks every
	// pair, as 13-metadata-extension does.
	{"regex-metadata-rare", text("regex(metadata.extension, %q)", func(m *fixture.Manifest) any {
		return "^" + regexp.QuoteMeta(m.RareExtension) + "$"
	}), ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
	// regex(...) on a body: the trigram index finds the candidates, and
	// the pattern settles each one over its decoded body.
	{"regex-body-rare", text("regex(response_body, %q)", func(m *fixture.Manifest) any {
		return regexp.QuoteMeta(m.RareTerm) + `\w*`
	}), ledgerbench.Target{Max: ms(150)}},
	// The manifest's common term is in heads, not bodies. Every fixture JSON
	// body has e-mail addresses at example.com: about 37% of bodies.
	{"regex-body-common", text("regex(response_body, %q)", commonBodyPattern),
		ledgerbench.Target{Max: ms(500), Pathological: true}},
	{"regex-body-not", text("NOT regex(response_body, %q)", commonBodyPattern),
		ledgerbench.Target{Max: time.Second, Pathological: true}},
	{"regex-body-large-program", text("regex(response_body, %q)", func(m *fixture.Manifest) any {
		return regexp.QuoteMeta(m.RareTerm) + `(a|b){1000}`
	}), ledgerbench.Target{Max: ms(500), Pathological: true}},

	// Universal Ledger search (bare text across all sources, explicit finding,
	// test_case, websocket_message, stream_message, and multi-source matched_in).
	{"universal-bare-rare-finding", text("%q", func(m *fixture.Manifest) any { return m.RareFindingTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"universal-bare-rare-ws", text("%q", func(m *fixture.Manifest) any { return m.RareWSTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"universal-bare-rare-ws-late", text("%q", func(m *fixture.Manifest) any { return m.LongLivedWSTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"universal-bare-rare-stream-proto", text("%q", func(m *fixture.Manifest) any { return m.RareStreamTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"universal-bare-multisource-matched-in", text("%q", func(m *fixture.Manifest) any { return m.MultiSourceTerm }),
		ledgerbench.Target{Max: ms(150)}},
	{"finding-text", text("finding:%q", func(m *fixture.Manifest) any { return m.RareFindingTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"finding-severity", text(`finding.severity = "high"`),
		ledgerbench.Target{Max: ms(150)}},
	{"finding-cvss-score", text(`finding.cvss_score >= 7.0`),
		ledgerbench.Target{Max: ms(150)}},
	{"test-case-text", text("test_case:%q", func(m *fixture.Manifest) any { return m.RareTestCaseTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"test-case-tags", text("test_case.tags:%q", func(m *fixture.Manifest) any { return m.RareTestCaseTag }),
		ledgerbench.Target{Max: ms(150)}},
	{"websocket-message-text", text("websocket_message:%q", func(m *fixture.Manifest) any { return m.RareWSTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"websocket-message-regex", text("regex(websocket_message, %q)", func(m *fixture.Manifest) any { return m.WSRegexPattern }),
		ledgerbench.Target{Max: ms(150)}},
	{"stream-message-text", text("stream_message:%q", func(m *fixture.Manifest) any { return m.RareStreamTerm }),
		ledgerbench.Target{Max: ms(50)}},
	{"stream-message-regex", text("regex(stream_message, %q)", func(m *fixture.Manifest) any { return m.StreamRegexPattern }),
		ledgerbench.Target{Max: ms(150)}},
}

// BenchmarkQuery runs every list case warm, through the Repository and
// through GET /traffic.
func BenchmarkQuery(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo}, nil, nil, func() {}, "bench", "bench", p.path)
	for _, c := range queryCases {
		query := c.query(p)
		if strings.HasPrefix(c.name, "universal-") || strings.HasPrefix(c.name, "finding-") ||
			strings.HasPrefix(c.name, "test-case-") || strings.HasPrefix(c.name, "websocket-message-") ||
			strings.HasPrefix(c.name, "stream-message-") {
			checkQuery := query
			checkQuery.Limit = pageSize
			page, err := repo.ListTraffic(checkQuery)
			if err != nil {
				b.Fatalf("%s pre-check: %v", c.name, err)
			}
			if len(page.Items) == 0 {
				b.Fatalf("%s pre-check: query %q returned 0 items", c.name, checkQuery.Text)
			}
			if c.name == "universal-bare-multisource-matched-in" {
				if len(page.Items) < pageSize {
					b.Fatalf("%s pre-check: got %d items, want full %d-pair page", c.name, len(page.Items), pageSize)
				}
				seen := map[string]bool{}
				for _, item := range page.Items {
					for _, src := range item.MatchedIn {
						seen[src] = true
					}
				}
				for _, src := range []string{
					"finding", "metadata", "note",
					"request_body", "request_head", "response_body", "response_head",
					"stream_message", "test_case", "websocket_message",
				} {
					if !seen[src] {
						b.Fatalf("%s pre-check: missing matched_in source %q on first page (saw %v)", c.name, src, seen)
					}
				}
			}
		}
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, c.target, func() error {
				_, err := listPage(repo, query)
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			target := trafficURL(query)
			ledgerbench.Measure(b, c.target, func() error {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK {
					return fmt.Errorf("GET %s: %d %s", target, response.Code, response.Body)
				}
				return nil
			})
		})
	}
}

// BenchmarkScopedMessageQuery measures warm scoped modal message queries on the
// fixture's high-volume WebSocket connection and large protobuf/SSE streamed
// pairs, through both the Repository and the control API HTTP routes.
func BenchmarkScopedMessageQuery(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	server := service.NewServer(&marasi.Proxy{
		TrafficRepo:   repo,
		WebSocketRepo: repo,
		StreamRepo:    repo,
	}, nil, nil, func() {}, "bench", "bench", p.path)
	m := p.manifest

	type wsCase struct {
		name   string
		query  string
		target ledgerbench.Target
	}
	wsCases := []wsCase{
		{"ws-unfiltered", "", ledgerbench.Target{Max: ms(20)}},
		{"ws-bare-rare", fmt.Sprintf("%q", m.RareWSTerm), ledgerbench.Target{Max: ms(50)}},
		{"ws-bare-common", fmt.Sprintf("%q", m.CommonWSTerm), ledgerbench.Target{Max: ms(100)}},
		{"ws-payload-regex", fmt.Sprintf("regex(payload, %q)", m.WSRegexPattern), ledgerbench.Target{Max: ms(100)}},
		{"ws-structured", `direction = "server" AND opcode = "text"`, ledgerbench.Target{Max: ms(50)}},
		{"ws-metadata-key", `metadata.channel = "orders"`, ledgerbench.Target{Max: ms(100)}},
	}
	for _, c := range wsCases {
		q := domain.WebSocketMessageQuery{Text: c.query, Limit: pageSize}
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, c.target, func() error {
				page, err := repo.QueryMessages(m.HighVolumeWSConnection, q)
				if err == nil && len(page.Items) == 0 {
					return fmt.Errorf("scoped ws query %q returned no items", c.query)
				}
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			values := url.Values{"limit": {fmt.Sprint(pageSize)}}
			if c.query != "" {
				values.Set("q", c.query)
			}
			target := fmt.Sprintf("/websocket/%s/message?%s", m.HighVolumeWSConnection, values.Encode())
			ledgerbench.Measure(b, c.target, func() error {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK {
					return fmt.Errorf("GET %s: %d %s", target, response.Code, response.Body)
				}
				return nil
			})
		})
	}

	type streamCase struct {
		name   string
		pairID uuid.UUID
		query  string
		target ledgerbench.Target
	}
	streamCases := []streamCase{
		{"stream-proto-unfiltered", m.LargeProtoStreamPair, "", ledgerbench.Target{Max: ms(20)}},
		{"stream-proto-bare-rare", m.LargeProtoStreamPair, fmt.Sprintf("%q", m.RareStreamTerm), ledgerbench.Target{Max: ms(50)}},
		{"stream-proto-bare-common", m.LargeProtoStreamPair, fmt.Sprintf("%q", m.CommonStreamTerm), ledgerbench.Target{Max: ms(100)}},
		{"stream-proto-payload-regex", m.LargeProtoStreamPair, fmt.Sprintf("regex(payload, %q)", m.StreamRegexPattern), ledgerbench.Target{Max: ms(150)}},
		{"stream-proto-structured", m.LargeProtoStreamPair, `direction = "response" AND framing = "grpc"`, ledgerbench.Target{Max: ms(50)}},
		{"stream-sse-bare-rare", m.LargeSSEStreamPair, fmt.Sprintf("%q", m.RareStreamSSETerm), ledgerbench.Target{Max: ms(50)}},
		{"stream-sse-bare-common", m.LargeSSEStreamPair, fmt.Sprintf("%q", m.CommonStreamTerm), ledgerbench.Target{Max: ms(100)}},
	}
	for _, c := range streamCases {
		q := domain.StreamMessageQuery{Text: c.query, Limit: pageSize}
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, c.target, func() error {
				page, err := repo.QueryStreamMessages(c.pairID, q)
				if err == nil && len(page.Items) == 0 {
					return fmt.Errorf("scoped stream query %q returned no items", c.query)
				}
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			values := url.Values{"limit": {fmt.Sprint(pageSize)}}
			if c.query != "" {
				values.Set("q", c.query)
			}
			target := fmt.Sprintf("/stream/%s/message?%s", c.pairID, values.Encode())
			ledgerbench.Measure(b, c.target, func() error {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK {
					return fmt.Errorf("GET %s: %d %s", target, response.Code, response.Body)
				}
				return nil
			})
		})
	}
}

// BenchmarkSort is cases 29 to 32: sorted traffic lists (ticket 20). Each
// case runs warm through the Repository and through GET /traffic.
func BenchmarkSort(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo, LaunchpadRepo: repo}, nil, nil, func() {}, "bench", "bench", p.path)
	// cursorAfter is the cursor after the first n pairs of q.
	cursorAfter := func(q domain.TrafficQuery, n int) string {
		q.Limit = n
		page, err := repo.ListTraffic(q)
		if err != nil {
			b.Fatal(err)
		}
		if page.NextCursor == nil {
			b.Fatalf("%+v has no more than %d pairs", q, n)
		}
		return *page.NextCursor
	}
	type sortCase struct {
		name   string
		query  domain.TrafficQuery
		target ledgerbench.Target
	}
	within := ledgerbench.Target{Max: ms(150)}
	var cases []sortCase

	// Case 29: the first page and a page from halfway, for every sort key
	// in both directions, with and without the seed exclusion.
	middle := p.manifest.MiddleID
	for _, key := range []string{"method", "host", "path", "status_code", "content_type", "length"} {
		for _, orderBy := range []string{key, key + " desc"} {
			for _, exclusion := range []struct {
				name   string
				values []string
			}{{"", nil}, {"-seed-exclusion", fixture.SeedExclusion}} {
				q := domain.TrafficQuery{OrderBy: orderBy, Exclusion: exclusion.values}
				name := "29-" + strings.ReplaceAll(orderBy, " ", "-") + exclusion.name
				cases = append(cases, sortCase{name + "-first", q, within})
				deep := q
				deep.AsOf = &middle
				deep.Cursor = cursorAfter(deep, p.manifest.Pairs/4)
				cases = append(cases, sortCase{name + "-deep", deep, within})
			}
		}
	}

	// Case 30: a sort with a filter.
	denseType := ""
	if counts, err := repo.CountContentTypes(); err == nil {
		top := 0
		for _, count := range counts.Counts {
			if count.ContentType != "" && count.Count > top {
				denseType, top = count.ContentType, count.Count
			}
		}
	}
	cases = append(cases,
		sortCase{"30-status-asc-sparse-host", domain.TrafficQuery{OrderBy: "status_code", Text: fmt.Sprintf("host = %q", p.manifest.SpreadHost)}, within},
		sortCase{"30-length-desc-dense-type", domain.TrafficQuery{OrderBy: "length desc", Text: fmt.Sprintf("content_type = %q", denseType)}, within},
		sortCase{"30-host-asc-highlight-any", domain.TrafficQuery{OrderBy: "host", Text: "highlight:*"}, within},
		sortCase{"30-length-desc-common-text", domain.TrafficQuery{OrderBy: "length desc", Text: p.manifest.CommonTerm},
			ledgerbench.Target{Max: ms(500), Pathological: true}},
	)

	// Case 31: a backward page from an anchor halfway through a sorted
	// result made under an older as_of, read under a new one.
	for _, orderBy := range []string{"host", "length desc"} {
		anchor := cursorAfter(domain.TrafficQuery{OrderBy: orderBy, AsOf: &middle}, p.manifest.Pairs/4)
		cases = append(cases, sortCase{"31-backward-from-anchor-" + strings.ReplaceAll(orderBy, " ", "-"),
			domain.TrafficQuery{OrderBy: orderBy, Cursor: anchor, Direction: domain.Backward}, within})
	}

	// Case 32: status_code asc reaching the pairs with no response, the
	// second phase of the walk: a page that crosses into it and the last
	// page.
	var unvalued int
	if count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: "NOT status_code >= 0"}); err != nil {
		b.Fatal(err)
	} else {
		unvalued = count.Count
	}
	statusAsc := domain.TrafficQuery{OrderBy: "status_code"}
	crossing := statusAsc
	crossing.Cursor = cursorAfter(statusAsc, p.manifest.Pairs-unvalued-pageSize/2)
	last := statusAsc
	last.Cursor = cursorAfter(statusAsc, p.manifest.Pairs-pageSize/2)
	cases = append(cases,
		sortCase{"32-status-asc-into-no-response", crossing, within},
		sortCase{"32-status-asc-last-page", last, within})

	for _, c := range cases {
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, c.target, func() error {
				_, err := listPage(repo, c.query)
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			target := trafficURL(c.query)
			ledgerbench.Measure(b, c.target, func() error {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK {
					return fmt.Errorf("GET %s: %d %s", target, response.Code, response.Body)
				}
				return nil
			})
		})
	}
}

// openAndList opens the project at path with a new sql.DB and Repository and
// reads the first page of q: a connection-cold run.
func openAndList(path string, q domain.TrafficQuery) func() (func(), error) {
	return func() (func(), error) {
		conn, err := db.New(path, quiet())
		if err != nil {
			return nil, err
		}
		repo := db.NewProxyRepo(conn)
		_, err = listPage(repo, q)
		return func() { repo.Close() }, err
	}
}

// BenchmarkOpen measures opening a project and showing its first page,
// connection-cold.
func BenchmarkOpen(b *testing.B) {
	p := benchProject(b)
	seed := domain.TrafficQuery{Exclusion: fixture.SeedExclusion}
	b.Run("01-steady-state", func(b *testing.B) {
		ledgerbench.MeasureCold(b, ledgerbench.Target{Max: ms(300)}, openAndList(p.path, seed))
	})
	// Case 2: the traffic index job was reset, as an upgrade that changes a
	// job's version resets it. Migrations are already applied.
	b.Run("02-after-upgrade", func(b *testing.B) {
		ledgerbench.MeasureCold(b, ledgerbench.Target{Max: ms(500), Pathological: true}, openAndList(unindexedProject(b, p), seed))
	})
	// Case 3, connection-cold: the first query of a session.
	b.Run("03-unfiltered-cold", func(b *testing.B) {
		ledgerbench.MeasureCold(b, ledgerbench.Target{Max: ms(300)}, openAndList(p.path, domain.TrafficQuery{}))
	})
}

// BenchmarkCountContentTypes is case 20: the project's content-type counts,
// read from the sitemap's buckets, through the Repository and through
// GET /traffic/content-types. It first checks that the counts equal a
// GROUP BY over the pairs, and that the sitemap was complete.
func BenchmarkCountContentTypes(b *testing.B) {
	p := benchProject(b)
	conn, err := db.New(p.path, quiet())
	if err != nil {
		b.Fatal(err)
	}
	repo := db.NewProxyRepo(conn)
	b.Cleanup(func() { repo.Close() })
	counts, err := repo.CountContentTypes()
	if err != nil {
		b.Fatal(err)
	}
	if !counts.Complete[domain.JobSitemap] {
		b.Fatal("the fixture's sitemap job is incomplete, so case 20 would not read the sitemap")
	}
	var grouped []domain.ContentTypeCount
	err = conn.Reader().Select(&grouped, `SELECT coalesce(content_type, '') AS contenttype, count(*) AS count
		FROM request GROUP BY coalesce(content_type, '') ORDER BY count DESC, contenttype ASC`)
	if err != nil {
		b.Fatal(err)
	}
	got := make([]domain.ContentTypeCount, len(counts.Counts))
	for i, count := range counts.Counts {
		got[i] = *count
	}
	if !slices.Equal(got, grouped) {
		b.Fatalf("\nwanted the GROUP BY counts:\n%v\ngot:\n%v", grouped, got)
	}

	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo}, nil, nil, func() {}, "bench", "bench", p.path)
	b.Run("20-count-content-types/repo", func(b *testing.B) {
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(150)}, func() error {
			_, err := repo.CountContentTypes()
			return err
		})
	})
	b.Run("20-count-content-types/service", func(b *testing.B) {
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(150)}, func() error {
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/traffic/content-types", nil))
			if response.Code != http.StatusOK {
				return fmt.Errorf("GET /traffic/content-types: %d %s", response.Code, response.Body)
			}
			return nil
		})
	})
}

// BenchmarkRegexCount counts the pairs a common-literal regex on a body
// matches, and counts them by status_code. A count reads every match, so
// it keeps the index plan: a walk could not stop early. It decodes and
// checks every candidate, about 37% of pairs: 520 ms p50 at 100k pairs
// (Apple M2), so about 5 s at 1M. The target, (P) at 10 s, is a proposal
// until a 1M run confirms it.
func BenchmarkRegexCount(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo}, nil, nil, func() {}, "bench", "bench", p.path)
	text := fmt.Sprintf("regex(response_body, %q)", commonBodyPattern(p.manifest))
	target := ledgerbench.Target{Max: 10 * time.Second, Pathological: true}
	for _, c := range []struct {
		name string
		repo func() error
		url  string
	}{
		{"regex-count-common", func() error {
			_, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text})
			return err
		}, "/traffic/count?" + url.Values{"q": {text}}.Encode()},
		{"regex-count-by-field-common", func() error {
			_, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Text: text, Field: "status_code"})
			return err
		}, "/traffic/count/by-field?" + url.Values{"q": {text}, "field": {"status_code"}}.Encode()},
		{"regex-count-by-path-common", func() error {
			_, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{Text: text})
			return err
		}, "/traffic/count/by-path?" + url.Values{"q": {text}}.Encode()},
	} {
		b.Run(c.name+"/repo", func(b *testing.B) { ledgerbench.Measure(b, target, c.repo) })
		b.Run(c.name+"/service", func(b *testing.B) {
			ledgerbench.Measure(b, target, func() error {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, c.url, nil))
				if response.Code != http.StatusOK {
					return fmt.Errorf("GET %s: %d %s", c.url, response.Code, response.Body)
				}
				return nil
			})
		})
	}
}

// matchedInGroups are the six source groups the Ledger's facet bar counts.
var matchedInGroups = [][]string{
	{"request_head", "request_body"},
	{"response_head", "response_body"},
	{"note", "metadata"},
	{"finding"},
	{"test_case"},
	{"websocket_message", "stream_message"},
}

// BenchmarkMatchedInCount counts a bare common term and a bare rare term,
// alone and with the six matched_in groups the Ledger's facet bar asks for
// (docs/adr/2026-12-04-traffic-counts-count-matched-in-groups.md). The
// groups must keep the whole request inside the count's own budget: a
// common term counts, like a query-mode sitemap read of it, every match,
// (P) at 3 s; a rare term is 150 ms.
func BenchmarkMatchedInCount(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo}, nil, nil, func() {}, "bench", "bench", p.path)
	common := ledgerbench.Target{Max: 3 * time.Second, Pathological: true}
	rare := ledgerbench.Target{Max: ms(150)}
	for _, c := range []struct {
		name   string
		text   string
		groups [][]string
		target ledgerbench.Target
	}{
		{"count-common-text", p.manifest.CommonTerm, nil, common},
		{"count-common-text-matched-in", p.manifest.CommonTerm, matchedInGroups, common},
		{"count-rare-text", fmt.Sprintf("%q", p.manifest.RareTerm), nil, rare},
		{"count-rare-text-matched-in", fmt.Sprintf("%q", p.manifest.RareTerm), matchedInGroups, rare},
	} {
		check, err := repo.CountTraffic(domain.TrafficCountQuery{Text: c.text, MatchedIn: c.groups})
		if err != nil {
			b.Fatalf("%s pre-check: %v", c.name, err)
		}
		if check.Count == 0 || len(check.MatchedIn) != len(c.groups) {
			b.Fatalf("%s pre-check: %q counted %d with groups %+v", c.name, c.text, check.Count, check.MatchedIn)
		}
		fmt.Printf("%s: count %d capped %v matched_in %+v\n", c.name, check.Count, check.Capped, check.MatchedIn)
		values := url.Values{"q": {c.text}}
		for _, group := range c.groups {
			values.Add("matched_in", strings.Join(group, ","))
		}
		target := "/traffic/count?" + values.Encode()
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, c.target, func() error {
				_, err := repo.CountTraffic(domain.TrafficCountQuery{Text: c.text, MatchedIn: c.groups})
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			ledgerbench.Measure(b, c.target, func() error {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
				if response.Code != http.StatusOK {
					return fmt.Errorf("GET %s: %d %s", target, response.Code, response.Body)
				}
				return nil
			})
		})
	}
}

// Case 21 adds a node with wideChildren children, one pair each, to a copy
// of the fixture, under wideHost.
const (
	wideHost     = "wide.example.com"
	wideNode     = "https://" + wideHost + "/items"
	wideChildren = 50_000
)

// BenchmarkSitemap is case 21: expanding a node of the stored sitemap over
// all traffic, a page of domain.MaxSitemapPage children at a time, with and
// without the seed exclusion. It expands the origins of the fixture and a
// node of 50,000 children added to a copy of it.
func BenchmarkSitemap(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, cloneOf(b, p.path))
	for {
		_, remaining, err := repo.RunJobBatch(domain.JobSitemap, 1<<20)
		if err != nil {
			b.Fatal(err)
		}
		if !remaining {
			break
		}
	}
	for i, pair := range fixture.NewPairs(p.manifest.Seed+21, wideChildren, p.manifest.Newest, 0) {
		pair.Request.Host = wideHost
		pair.Request.Path = fmt.Sprintf("/items/item-%d-x", i)
		if err := repo.InsertRequest(pair.Request); err != nil {
			b.Fatal(err)
		}
		if pair.Response != nil {
			if err := repo.InsertResponse(pair.Response); err != nil {
				b.Fatal(err)
			}
		}
	}
	// cursorAfter is the cursor of node's page after pages full pages.
	cursorAfter := func(node string, pages int) string {
		cursor := ""
		for range pages {
			page, err := repo.ListSitemapChildren(context.Background(), domain.SitemapQuery{Node: node, Cursor: cursor, Limit: domain.MaxSitemapPage})
			if err != nil {
				b.Fatal(err)
			}
			if page.NextCursor == nil {
				b.Fatalf("%s has fewer than %d pages", node, pages+1)
			}
			cursor = *page.NextCursor
		}
		return cursor
	}
	cases := []struct {
		name      string
		node      string
		exclusion []string
		cursor    string
	}{
		{"21-root", "", nil, ""},
		{"21-root-seed-exclusion", "", fixture.SeedExclusion, ""},
		{"21-50k-children", wideNode, nil, ""},
		{"21-50k-children-seed-exclusion", wideNode, fixture.SeedExclusion, ""},
		{"21-50k-children-page-50", wideNode, nil, cursorAfter(wideNode, 49)},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			ledgerbench.Measure(b, ledgerbench.Target{Max: ms(50)}, func() error {
				page, err := repo.ListSitemapChildren(context.Background(), domain.SitemapQuery{Node: c.node, Exclusion: c.exclusion, Cursor: c.cursor, Limit: domain.MaxSitemapPage})
				if err == nil && len(page.Children) == 0 {
					err = fmt.Errorf("%q has no children", c.node)
				}
				return err
			})
		})
	}

	// Query mode (ticket 15) counts the matches as of the newest pair.
	newest, err := repo.ListTraffic(domain.TrafficQuery{Limit: 1})
	if err != nil {
		b.Fatal(err)
	}
	spread := p.manifest.SpreadHost
	queryCases := []struct {
		name   string
		node   string
		text   string
		target ledgerbench.Target
	}{
		{"21-query-sparse-host-root", "", fmt.Sprintf("host = %q", spread), ledgerbench.Target{Max: ms(500), Pathological: true}},
		{"21-query-sparse-host-origin", domain.SitemapLeaf("https", spread, "/"), fmt.Sprintf("host = %q", spread),
			ledgerbench.Target{Max: ms(500), Pathological: true}},
		{"21-query-common-text-root", "", p.manifest.CommonTerm, ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
	}
	for _, c := range queryCases {
		b.Run(c.name, func(b *testing.B) {
			query := domain.SelectionQuery{Text: c.text, AsOf: *newest.AsOf}
			ledgerbench.Measure(b, c.target, func() error {
				page, err := repo.ListSitemapChildren(context.Background(), domain.SitemapQuery{Node: c.node, Query: &query, Limit: domain.MaxSitemapPage})
				if err == nil && len(page.Children) == 0 {
					err = fmt.Errorf("%q has no children matching %s", c.node, c.text)
				}
				return err
			})
		})
	}
	// The common-text read, cancelled 50 ms in: the time to return is the
	// time the read keeps going after the client leaves, plus 50 ms.
	b.Run("21-query-common-text-cancelled", func(b *testing.B) {
		query := domain.SelectionQuery{Text: p.manifest.CommonTerm, AsOf: *newest.AsOf}
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(100), Pathological: true}, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), ms(50))
			defer cancel()
			_, err := repo.ListSitemapChildren(ctx, domain.SitemapQuery{Query: &query, Limit: domain.MaxSitemapPage})
			if !errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("wanted the read cancelled, got %v", err)
			}
			return nil
		})
	})
}

// BenchmarkWrite is case 22: the cost of capturing one pair, InsertRequest
// then InsertResponse, and capturing WebSocket and stream messages into a copy
// of the fixture. It has no absolute target: it is compared with its baseline.
func BenchmarkWrite(b *testing.B) {
	p := benchProject(b)
	b.Run("22-capture-pair", func(b *testing.B) {
		repo := openRepo(b, cloneOf(b, p.path))
		pairs := fixture.NewPairs(p.manifest.Seed+22, b.N+1, p.manifest.Newest, 0)
		next := 0
		ledgerbench.Measure(b, ledgerbench.Target{}, func() error {
			pair := pairs[next]
			next++
			if err := repo.InsertRequest(pair.Request); err != nil {
				return err
			}
			if pair.Response == nil {
				return nil
			}
			return repo.InsertResponse(pair.Response)
		})
	})
	b.Run("22-capture-ws-message", func(b *testing.B) {
		repo := openRepo(b, cloneOf(b, p.path))
		connID := p.manifest.HighVolumeWSConnection
		pairID := p.manifest.HighVolumeWSPair
		seq := 0
		ledgerbench.Measure(b, ledgerbench.Target{}, func() error {
			seq++
			return repo.InsertMessage(&domain.WebSocketMessage{
				ID:           uuid.Must(uuid.NewV7()),
				ConnectionID: connID,
				RequestID:    pairID,
				Direction:    "server",
				Opcode:       1,
				FrameCount:   1,
				Payload:      fmt.Appendf(nil, `{"type":"event","seq":%d,"body":"live capture frame"}`, seq),
				CreatedAt:    time.Now().UTC(),
				Metadata:     map[string]any{},
			})
		})
	})
	b.Run("22-capture-stream-message", func(b *testing.B) {
		repo := openRepo(b, cloneOf(b, p.path))
		pairID := p.manifest.LargeProtoStreamPair
		zero := uint8(0)
		seq := 0
		ledgerbench.Measure(b, ledgerbench.Target{}, func() error {
			seq++
			return repo.InsertStreamMessage(&domain.StreamMessage{
				ID:        uuid.Must(uuid.NewV7()),
				PairID:    pairID,
				Direction: domain.StreamDirectionResponse,
				Framing:   "grpc",
				Flags:     &zero,
				Payload:   fmt.Appendf(nil, "\x0a\x05event\x10\x01\x1a\x16live capture msg %05d", seq),
				CreatedAt: time.Now().UTC(),
				Metadata:  map[string]any{},
			})
		})
	})
}

// bulkCase is one bulk highlight benchmark: before every run, prepare puts
// sel back in a known state, untimed; then the run sets highlight h on sel,
// or clears it when h is nil.
type bulkCase struct {
	name    string
	sel     domain.Selection
	prepare func(repo *db.Repository, sel domain.Selection) error
	h       *int
	target  ledgerbench.Target
}

func highlightOf(h int) *int { return &h }

// bulkHighlight runs c through the Repository.
func bulkHighlight(repo *db.Repository, c bulkCase) (int, error) {
	if c.h == nil {
		return repo.ClearHighlight(c.sel)
	}
	return repo.SetHighlight(c.sel, *c.h)
}

// bulkHighlightRequest is c's POST /traffic/bulk/highlight body.
func bulkHighlightRequest(b *testing.B, c bulkCase) []byte {
	b.Helper()
	selection := map[string]any{"ids": c.sel.IDs}
	if c.sel.Query != nil {
		selection = map[string]any{"query": c.sel.Query.Text, "as_of": c.sel.Query.AsOf}
	}
	body, err := json.Marshal(map[string]any{"selection": selection, "highlight": c.h})
	if err != nil {
		b.Fatal(err)
	}
	return body
}

// spreadIDs returns count ids of pairs with no highlight, spread evenly over
// the project, oldest first.
func spreadIDs(b *testing.B, path string, count int) []uuid.UUID {
	b.Helper()
	conn, err := db.New(path, quiet())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	var ids []uuid.UUID
	if err := conn.Reader().Select(&ids, `SELECT id FROM request
		WHERE id NOT IN (SELECT request_id FROM pair_highlight) ORDER BY id`); err != nil {
		b.Fatal(err)
	}
	step := max(1, len(ids)/count)
	out := make([]uuid.UUID, 0, count)
	for i := 0; i < len(ids) && len(out) < count; i += step {
		out = append(out, ids[i])
	}
	return out
}

// requestedAtBack returns when the pair back pairs from the newest was
// requested.
func requestedAtBack(b *testing.B, path string, back int) time.Time {
	b.Helper()
	conn, err := db.New(path, quiet())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	var at time.Time
	if err := conn.Reader().Get(&at, `SELECT requested_at FROM request ORDER BY id DESC LIMIT 1 OFFSET ?`, back-1); err != nil {
		b.Fatal(err)
	}
	return at.UTC()
}

// BenchmarkBulkHighlight is cases 23 and 24: bulk highlights on a copy of
// the fixture, through the Repository and POST /traffic/bulk/highlight.
// The id and dense query sizes are the ticket's 10k and 50k pairs at any
// fixture size from 100k up; the sparse query is the big launchpad, 1% of
// pairs, which is 10k at the reference size.
func BenchmarkBulkHighlight(b *testing.B) {
	p := benchProject(b)
	path := cloneOf(b, p.path)
	repo := openRepo(b, path)
	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo}, nil, nil, func() {}, "bench", "bench", path)
	n := p.manifest.Pairs

	clear := func(repo *db.Repository, sel domain.Selection) error { _, err := repo.ClearHighlight(sel); return err }
	setTo := func(h int) func(*db.Repository, domain.Selection) error {
		return func(repo *db.Repository, sel domain.Selection) error { _, err := repo.SetHighlight(sel, h); return err }
	}

	// Case 24's dense query matches the newest 10k pairs, a contiguous run;
	// its sparse query matches the big launchpad, spread over the whole
	// project.
	page, err := repo.ListTraffic(domain.TrafficQuery{Limit: 1})
	if err != nil {
		b.Fatal(err)
	}
	asOf := *page.AsOf
	denseFrom := requestedAtBack(b, path, min(10_000, n/2))

	ids10k := spreadIDs(b, path, min(10_000, n/2))
	ids50k := spreadIDs(b, path, min(50_000, n/2))
	byIDs := func(ids []uuid.UUID) domain.Selection { return domain.Selection{IDs: ids} }
	byQuery := func(text string) domain.Selection {
		return domain.Selection{Query: &domain.SelectionQuery{Text: text, AsOf: asOf}}
	}
	cases := []bulkCase{
		{"23-ids-first-time", byIDs(ids10k), clear, highlightOf(5), ledgerbench.Target{Max: ms(500)}},
		{"23-ids-rehighlight", byIDs(ids10k), setTo(5), highlightOf(6), ledgerbench.Target{Max: ms(500)}},
		{"23-ids-clear", byIDs(ids10k), setTo(5), nil, ledgerbench.Target{Max: ms(500)}},
		{"24-query-dense", byQuery(fmt.Sprintf("requested_at >= %q", denseFrom.Format(time.RFC3339Nano))), clear, highlightOf(5),
			ledgerbench.Target{Max: ms(500)}},
		{"24-query-sparse", byQuery(fmt.Sprintf("launchpad = %q", p.manifest.BigLaunchpad)), clear, highlightOf(5),
			ledgerbench.Target{Max: 3 * time.Second, Pathological: true}},
		{"24-ids-50k", byIDs(ids50k), clear, highlightOf(5), ledgerbench.Target{Max: ms(500)}},
	}
	for _, c := range cases {
		prepare := func() error { return c.prepare(repo, c.sel) }
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.MeasurePrepared(b, c.target, prepare, func() (func(), error) {
				_, err := bulkHighlight(repo, c)
				return nil, err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			body := bulkHighlightRequest(b, c)
			ledgerbench.MeasurePrepared(b, c.target, prepare, func() (func(), error) {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/traffic/bulk/highlight", bytes.NewReader(body)))
				if response.Code != http.StatusOK {
					return nil, fmt.Errorf("POST /traffic/bulk/highlight: %d %s", response.Code, response.Body)
				}
				return nil, nil
			})
		})
	}
}

// BenchmarkUnderLoad is case 26: the first page while capture runs at 100
// pairs a second with 50 KB bodies and the index build runs, on a copy whose
// index job was reset. It also reports the longest capture stall. The
// second variant is the first page while case 23 runs over and over.
func BenchmarkUnderLoad(b *testing.B) {
	p := benchProject(b)
	b.Run("26-capture-and-index-build", func(b *testing.B) {
		repo := openRepo(b, cloneOf(b, unindexedProject(b, p)))
		ctx, stop := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { buildIndex(ctx, repo) })
		var stall time.Duration
		wg.Go(func() { stall = capture(ctx, repo, p.manifest, 100, 50_000) })

		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(300)}, func() error {
			_, err := listPage(repo, domain.TrafficQuery{Exclusion: fixture.SeedExclusion})
			return err
		})
		stop()
		wg.Wait()
		b.ReportMetric(float64(stall)/float64(time.Millisecond), "capture-stall-ms")
	})
	b.Run("26-bulk-highlight", func(b *testing.B) {
		path := cloneOf(b, p.path)
		repo := openRepo(b, path)
		sel := domain.Selection{IDs: spreadIDs(b, path, min(10_000, p.manifest.Pairs/2))}
		ctx, stop := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		var bulkErr error
		wg.Go(func() {
			for h := 1; ctx.Err() == nil; h = h%domain.MaxHighlight + 1 {
				if _, bulkErr = repo.SetHighlight(sel, h); bulkErr != nil {
					return
				}
			}
		})

		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(300)}, func() error {
			_, err := listPage(repo, domain.TrafficQuery{Exclusion: fixture.SeedExclusion})
			return err
		})
		stop()
		wg.Wait()
		if bulkErr != nil {
			b.Fatal(bulkErr)
		}
	})
}

// BenchmarkIncompleteIndex is case 27: a text query while the index build
// runs. The target is 150 ms plus the wait for the batch in flight.
func BenchmarkIncompleteIndex(b *testing.B) {
	p := benchProject(b)
	b.Run("27-text-while-indexing", func(b *testing.B) {
		repo := openRepo(b, cloneOf(b, unindexedProject(b, p)))
		// Time a few batches first, to know the wait for one.
		var batches ledgerbench.Latencies
		for range 5 {
			started := time.Now()
			if _, _, err := repo.RunJobBatch(domain.JobTrafficIndex, 1<<20); err != nil {
				b.Fatal(err)
			}
			batches = append(batches, time.Since(started))
		}
		ctx, stop := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { buildIndex(ctx, repo) })
		query := domain.TrafficQuery{Text: fmt.Sprintf("%q", p.manifest.RareTerm)}
		sawIncomplete := false
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(150) + batches.Percentile(95)}, func() error {
			complete, err := listPage(repo, query)
			sawIncomplete = sawIncomplete || !complete
			return err
		})
		stop()
		wg.Wait()
		if !sawIncomplete {
			b.Error("the traffic index was never reported incomplete while its job ran")
		}
		b.ReportMetric(float64(batches.Percentile(95))/float64(time.Millisecond), "batch-p95-ms")
	})
}

// BenchmarkOSCold is case 28: cases 1, 4, 7 and 15 with the OS cache purged
// before every run. Manual and report-only.
func BenchmarkOSCold(b *testing.B) {
	p := benchProject(b)
	if os.Getenv(osColdEnv) != "1" {
		b.Skipf("set %s=1, with passwordless sudo for purge, to run OS-cold cases", osColdEnv)
	}
	purge := func() error { return exec.Command("sudo", "-n", "purge").Run() }
	cases := map[string]struct {
		query  domain.TrafficQuery
		target time.Duration
	}{
		"01-open-steady-state":  {domain.TrafficQuery{Exclusion: fixture.SeedExclusion}, ms(300)},
		"04-seed-exclusion":     {domain.TrafficQuery{Exclusion: fixture.SeedExclusion}, ms(30)},
		"07-sparse-host-spread": {domain.TrafficQuery{Text: fmt.Sprintf("host = %q", p.manifest.SpreadHost)}, ms(150)},
		"15-rare-text":          {domain.TrafficQuery{Text: fmt.Sprintf("%q", p.manifest.RareTerm)}, ms(50)},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		c := cases[name]
		b.Run("28-"+name, func(b *testing.B) {
			// The OS-cold target is 3 to 5 times looser; report against 5.
			target := ledgerbench.Target{Max: 5 * c.target, ReportOnly: true}
			ledgerbench.MeasurePrepared(b, target, purge, openAndList(p.path, c.query))
		})
	}
}

// buildIndex runs the traffic index job until it finishes or ctx ends, as
// the service's job runner does.
func buildIndex(ctx context.Context, repo *db.Repository) {
	for ctx.Err() == nil {
		_, remaining, err := repo.RunJobBatch(domain.JobTrafficIndex, 1<<20)
		if err == nil && !remaining {
			return
		}
	}
}

// capture writes perSecond new pairs a second with bodies of bodyBytes until
// ctx ends, and returns the longest single write.
func capture(ctx context.Context, repo *db.Repository, manifest *fixture.Manifest, perSecond, bodyBytes int) time.Duration {
	var longest time.Duration
	after := manifest.Newest
	tick := time.NewTicker(time.Second / time.Duration(perSecond))
	defer tick.Stop()
	for batch := uint64(0); ; batch++ {
		pairs := fixture.NewPairs(manifest.Seed+1000+batch, perSecond, after, bodyBytes)
		after = pairs[len(pairs)-1].Request.RequestedAt
		for _, pair := range pairs {
			select {
			case <-ctx.Done():
				return longest
			case <-tick.C:
			}
			writes := []func() error{func() error { return repo.InsertRequest(pair.Request) }}
			if pair.Response != nil {
				writes = append(writes, func() error { return repo.InsertResponse(pair.Response) })
			}
			for _, write := range writes {
				started := time.Now()
				if err := write(); err != nil {
					return longest
				}
				longest = max(longest, time.Since(started))
			}
		}
	}
}

// BenchmarkMetadataKey is case 34 (P): marasi-app's one-time clear of every
// old metadata.highlight, ClearMetadataKey("highlight") on the selection
// metadata.highlight:*. The has-key read cannot use an index, so it parses
// every pair's metadata. It runs warm on one copy of the fixture: before
// every run, outside the timing, the highlights the last run cleared are
// written back, so every run clears the same pairs.
func BenchmarkMetadataKey(b *testing.B) {
	p := benchProject(b)
	b.Run("34-clear-every-highlight", func(b *testing.B) {
		repo := openRepo(b, cloneOf(b, p.path))
		highlighted := highlightedPairs(b, repo)
		var asOf uuid.UUID
		restore := func() error {
			for id, metadata := range highlighted {
				if err := repo.UpdateMetadata(maps.Clone(metadata), id); err != nil {
					return err
				}
			}
			page, err := repo.ListTraffic(domain.TrafficQuery{Limit: 1})
			if err != nil {
				return err
			}
			asOf = page.Items[0].ID
			return nil
		}
		ledgerbench.MeasurePrepared(b, ledgerbench.Target{Max: 3 * time.Second, Pathological: true}, restore, func() (func(), error) {
			sel := domain.Selection{Query: &domain.SelectionQuery{Text: `metadata.highlight:*`, AsOf: asOf}}
			count, err := repo.ClearMetadataKey(sel, "highlight")
			if err == nil && count != len(highlighted) {
				err = fmt.Errorf("cleared %d highlights, want %d", count, len(highlighted))
			}
			return nil, err
		})
	})
}

// highlightedPairs returns the metadata of every pair with a
// metadata.highlight, by id.
func highlightedPairs(b *testing.B, repo *db.Repository) map[uuid.UUID]map[string]any {
	b.Helper()
	highlighted := make(map[uuid.UUID]map[string]any)
	q := domain.TrafficQuery{Text: `metadata.highlight:*`, Limit: pageSize}
	for {
		page, err := repo.ListTraffic(q)
		if err != nil {
			b.Fatal(err)
		}
		for _, item := range page.Items {
			metadata, err := repo.GetMetadata(item.ID)
			if err != nil {
				b.Fatal(err)
			}
			highlighted[item.ID] = metadata
		}
		if page.NextCursor == nil {
			break
		}
		q.Cursor = *page.NextCursor
	}
	if len(highlighted) == 0 {
		b.Fatal("the fixture has no metadata.highlight")
	}
	return highlighted
}
