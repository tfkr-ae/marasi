//go:build bench1m

package ledgerbench_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/ledgerbench"
	"github.com/tfkr-ae/marasi/scope"
	"github.com/tfkr-ae/marasi/service"
)

// benchScopeRules are the 10 rules of the scope status cases: a tester on
// *.example.com, default out, with the usual excludes. About half the
// fixture's pairs are in scope, so both in_scope and NOT in_scope pages
// are dense.
var benchScopeRules = []domain.ScopeRule{
	{Action: domain.ScopeInclude, Host: `(.*\.)?example\.com`},
	{Action: domain.ScopeInclude, Host: `.*\.internal\.corp`},
	{Action: domain.ScopeInclude, Host: `old\.sparse\.test`},
	{Action: domain.ScopeExclude, Host: `cdn\.example\.com`},
	{Action: domain.ScopeExclude, Host: `static\.example\.com`},
	{Action: domain.ScopeExclude, Host: `files\.example\.com`},
	{Action: domain.ScopeExclude, Host: `partners\.example\.com`},
	{Action: domain.ScopeExclude, Host: `m\.example\.com`},
	{Action: domain.ScopeExclude, Host: `auth\.example\.com`, Path: `/oauth/.*`},
	{Action: domain.ScopeExclude, Path: `.*\.(png|jpe?g|gif|css|js|woff2?|svg)`},
}

// benchScope is a memory scope with benchScopeRules, default out. It
// returns the id of the cdn exclude, which the rule edit case toggles.
func benchScope(b *testing.B) (*scope.Store, int64) {
	b.Helper()
	store := scope.NewMemory()
	if err := store.SetDefault(domain.ScopeOut); err != nil {
		b.Fatal(err)
	}
	var cdn int64
	for _, rule := range benchScopeRules {
		rule.Enabled = true
		created, err := store.CreateRule(rule)
		if err != nil {
			b.Fatal(err)
		}
		if rule.Host == `cdn\.example\.com` {
			cdn = created.ID
		}
	}
	return store, cdn
}

// BenchmarkScopeStatus measures the in_scope query field and sitemap scope
// status on the fixture with benchScopeRules, through the Repository and
// the service handler:
//
//   - in_scope and NOT in_scope first pages, newest first: 150 ms.
//   - the in_scope count, against the existing dense-host and unfiltered
//     counts measured in the same run: no worse.
//   - a rule edit until the next NOT in_scope page reflects it: (P) 500 ms.
//   - sitemap levels with scope status through POST /traffic/sitemap/levels,
//     against the same levels read through the Repository with no status,
//     and case 21's 50 ms: no regression.
func BenchmarkScopeStatus(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	store, cdn := benchScope(b)
	repo.SetScopeStatus(store)
	server := service.NewServer(&marasi.Proxy{TrafficRepo: repo, Scope: store}, nil, nil, func() {}, "bench", "bench", p.path)

	for _, text := range []string{"in_scope", "NOT in_scope"} {
		page, err := repo.ListTraffic(domain.TrafficQuery{Text: text, Limit: pageSize})
		if err != nil || len(page.Items) != pageSize {
			b.Fatalf("%s pre-check: %d items, %v", text, len(page.Items), err)
		}
		count, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text})
		if err != nil {
			b.Fatal(err)
		}
		fmt.Printf("%s: count %d capped %v\n", text, count.Count, count.Capped)
	}

	pages := []struct {
		name string
		text string
	}{
		{"scope-in-first-page", "in_scope"},
		{"scope-not-in-first-page", "NOT in_scope"},
	}
	for _, c := range pages {
		target := ledgerbench.Target{Max: ms(150)}
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, target, func() error {
				_, err := listPage(repo, domain.TrafficQuery{Text: c.text})
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			path := trafficURL(domain.TrafficQuery{Text: c.text})
			ledgerbench.Measure(b, target, func() error {
				return serve(server, http.MethodGet, path, "")
			})
		})
	}

	// Counts: in_scope has no absolute target; it is compared with the
	// existing count shapes measured here.
	for _, c := range []struct{ name, text string }{
		{"scope-in-count", "in_scope"},
		{"scope-not-in-count", "NOT in_scope"},
		{"baseline-count-unfiltered", ""},
		{"baseline-count-dense-host", `host = "*.example.com"`},
	} {
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, ledgerbench.Target{}, func() error {
				_, err := repo.CountTraffic(domain.TrafficCountQuery{Text: c.text})
				return err
			})
		})
		b.Run(c.name+"/service", func(b *testing.B) {
			path := "/traffic/count?" + url.Values{"q": {c.text}}.Encode()
			ledgerbench.Measure(b, ledgerbench.Target{}, func() error {
				return serve(server, http.MethodGet, path, "")
			})
		})
	}

	// Rule edit: toggle the cdn exclude, then read the NOT in_scope first
	// page, as a client does after scope.updated, then check the edit
	// shows: with the exclude on, no cdn pair is in scope; with it off,
	// some are.
	b.Run("scope-rule-edit-to-query", func(b *testing.B) {
		enabled := true
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(500), Pathological: true}, func() error {
			enabled = !enabled
			if _, err := store.UpdateRule(scope.ProjectActor, cdn, scope.RuleChange{Enabled: &enabled}); err != nil {
				return err
			}
			if _, err := listPage(repo, domain.TrafficQuery{Text: "NOT in_scope"}); err != nil {
				return err
			}
			page, err := repo.ListTraffic(domain.TrafficQuery{Text: `in_scope AND host = "cdn.example.com"`, Limit: 1})
			if err != nil {
				return err
			}
			if (len(page.Items) == 0) != enabled {
				return fmt.Errorf("cdn exclude enabled %v, but in_scope found %d cdn pairs", enabled, len(page.Items))
			}
			return nil
		})
	})

	// Sitemap levels: the origins and the dominant origin's children.
	levels := fmt.Sprintf(`{"nodes":["",%q],"limit":%d}`, "https://"+p.manifest.DominantHost, domain.MaxSitemapPage)
	levelsQuery := domain.SitemapLevelsQuery{Nodes: []string{"", "https://" + p.manifest.DominantHost}, Limit: domain.MaxSitemapPage}
	check, err := repo.ListSitemapLevels(context.Background(), levelsQuery)
	if err != nil || len(check.Levels) != 2 || len(check.Levels[0].Children) == 0 || len(check.Levels[1].Children) == 0 {
		b.Fatalf("sitemap levels pre-check: %+v, %v", check, err)
	}
	fmt.Printf("sitemap complete %v, origins %d, %s children %d\n", check.Complete[domain.JobSitemap],
		len(check.Levels[0].Children), p.manifest.DominantHost, len(check.Levels[1].Children))
	b.Run("scope-sitemap-levels/service", func(b *testing.B) {
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(50)}, func() error {
			return serve(server, http.MethodPost, "/traffic/sitemap/levels", levels)
		})
	})
	b.Run("baseline-sitemap-levels/repo", func(b *testing.B) {
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(50)}, func() error {
			_, err := repo.ListSitemapLevels(context.Background(), levelsQuery)
			return err
		})
	})
	b.Run("baseline-sitemap-levels-switched-off/service", func(b *testing.B) {
		off := scope.NewMemory()
		if err := off.SetEnabled(false); err != nil {
			b.Fatal(err)
		}
		offServer := service.NewServer(&marasi.Proxy{TrafficRepo: repo, Scope: off}, nil, nil, func() {}, "bench", "bench", p.path)
		ledgerbench.Measure(b, ledgerbench.Target{Max: ms(50)}, func() error {
			return serve(offServer, http.MethodPost, "/traffic/sitemap/levels", levels)
		})
	})
}

// serve runs one control API request on server and fails on any status but
// 200.
func serve(server http.Handler, method, path, body string) error {
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
	if response.Code != http.StatusOK {
		return fmt.Errorf("%s %s: %d %s", method, path, response.Code, response.Body)
	}
	return nil
}

// BenchmarkHostRulesScopeCount measures the in_scope and NOT in_scope
// counts under benchScopeRules without the any-host path exclude, so every
// host but auth.example.com is decided by its host alone. Before timing,
// it checks each count against the same count of the pairs after the nil
// id, which judges every pair one by one.
func BenchmarkHostRulesScopeCount(b *testing.B) {
	p := benchProject(b)
	repo := openRepo(b, p.path)
	store, _ := benchScope(b)
	last := store.State().Rules[len(store.State().Rules)-1]
	if last.Path == "" || last.Host != "" {
		b.Fatalf("last bench rule is not the any-host path exclude: %+v", last)
	}
	if _, err := store.DeleteRule(scope.ProjectActor, last.ID); err != nil {
		b.Fatal(err)
	}
	repo.SetScopeStatus(store)

	for _, text := range []string{"in_scope", "NOT in_scope"} {
		byHost, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text})
		if err != nil {
			b.Fatal(err)
		}
		nilID := uuid.Nil
		perRow, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text, After: &nilID})
		if err != nil {
			b.Fatal(err)
		}
		if byHost.Count != perRow.Count || byHost.Capped != perRow.Capped {
			b.Fatalf("%s: count %d capped %v, but one by one %d capped %v", text, byHost.Count, byHost.Capped, perRow.Count, perRow.Capped)
		}
		fmt.Printf("host rules %s: count %d capped %v (one by one the same)\n", text, byHost.Count, byHost.Capped)
	}
	for _, c := range []struct{ name, text string }{
		{"scope-in-count", "in_scope"},
		{"scope-not-in-count", "NOT in_scope"},
	} {
		b.Run(c.name+"/repo", func(b *testing.B) {
			ledgerbench.Measure(b, ledgerbench.Target{}, func() error {
				_, err := repo.CountTraffic(domain.TrafficCountQuery{Text: c.text})
				return err
			})
		})
	}
}
