package service

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

// putBody is POST /scope/url: what changed and where the URL falls after.
type putBody struct {
	TestedURL string        `json:"tested_url"`
	Status    string        `json:"status"`
	InScope   bool          `json:"in_scope"`
	Deleted   *listedRule   `json:"deleted"`
	Added     *listedRule   `json:"added"`
	Enabled   *listedRule   `json:"enabled"`
	BlockedBy *blockingRule `json:"blocked_by"`
}

// blockingRule is a rule as listed, with the global's or extension's id.
type blockingRule struct {
	listedRule
	OwnerID string `json:"owner_id"`
}

func (p putBody) ruleID() int64 {
	if p.Added == nil {
		return 0
	}
	return p.Added.ID
}

// putURL asks POST /scope/url to put rawURL in ("in") or out ("out") of scope.
func (s *upstreamProxyService) putURL(t *testing.T, rawURL, status string) putBody {
	t.Helper()
	return decodeJSON[putBody](t, s.mustCall(t, http.MethodPost, "/scope/url", ruleJSON(map[string]any{"url": rawURL, "status": status})))
}

func TestScopePutURL(t *testing.T) {
	t.Parallel()

	t.Run("should delete the project rule of the opposite action that matches the URL exactly", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		include := service.addRule(t, `{"action":"include","host":"target\\.test","path":"/api(/.*)?"}`)

		got := service.putURL(t, "https://target.test/api", "out")

		if got.Deleted == nil || *got.Deleted != include || got.Added != nil || got.InScope || got.BlockedBy != nil {
			t.Fatalf("\nwanted:\nrule %d deleted, out of scope\ngot:\n%+v", include.ID, got)
		}
		if rules := service.scope(t).Rules; len(rules) != 0 {
			t.Fatalf("\nwanted:\nno rules\ngot:\n%+v", rules)
		}
	})

	t.Run("should add a rule for the path and everything below it under a broader rule, and leave the broader rule", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, _ := service.originParts(t)
		broader := service.addRule(t, ruleJSON(map[string]any{"action": "include", "host": regexp.QuoteMeta(host)}))

		got := service.putURL(t, service.origin.URL+"/admin?tab=1", "out")

		want := listedRule{ID: got.ruleID(), Action: "exclude", Host: regexp.QuoteMeta(host), Path: "/admin(/.*)?", Enabled: true, Owner: "project"}
		if got.Added == nil || *got.Added != want || got.Deleted != nil || got.InScope || got.BlockedBy != nil {
			t.Fatalf("\nwanted:\n%+v added, out of scope\ngot:\n%+v", want, got)
		}
		if rules := service.scope(t).Rules; !reflect.DeepEqual(rules, []listedRule{broader, want}) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", []listedRule{broader, want}, rules)
		}
		service.fetch(t, "/admin")
		service.fetch(t, "/admin/users")
		service.fetch(t, "/administrator")
		service.fetch(t, "/other")
		assertStored(t, service.waitStored(t, "/other"), map[string]bool{"/admin": false, "/admin/users": false, "/administrator": true})
	})

	t.Run("should add a host-only rule for a URL with no path", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)

		for _, rawURL := range []string{"https://target.test", "target.test/", "http://target.test:8080/"} {
			got := service.putURL(t, rawURL, "in")
			if got.Added != nil && (got.Added.Host != `target\.test` || got.Added.Path != "" || got.Added.Scheme != "" || got.Added.Port != "" || got.Added.Action != "include") {
				t.Fatalf("%s\nwanted:\na host-only include\ngot:\n%+v", rawURL, got.Added)
			}
			if !got.InScope {
				t.Fatalf("%s\nwanted:\nin scope\ngot:\n%+v", rawURL, got)
			}
		}
		if rules := service.scope(t).Rules; len(rules) != 1 {
			t.Fatalf("\nwanted:\none host-only include, added once\ngot:\n%+v", rules)
		}
		if check := service.scopeCheck(t, "https://target.test/any/path"); !check.InScope {
			t.Fatalf("\nwanted:\nevery path of the host in scope\ngot:\n%+v", check)
		}
	})

	t.Run("should escape special characters in the host and path", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, _ := service.originParts(t)

		got := service.putURL(t, service.origin.URL+"/v1.0/a+b(c)[d]/", "out")

		wantHost, wantPath := strings.ReplaceAll(host, ".", `\.`), `/v1\.0/a\+b\(c\)\[d\](/.*)?`
		if got.Added == nil || got.Added.Host != wantHost || got.Added.Path != wantPath {
			t.Fatalf("\nwanted:\nhost %s path %s\ngot:\n%+v", wantHost, wantPath, got.Added)
		}
		service.fetch(t, "/v1.0/a+b(c)[d]/x")
		service.fetch(t, "/v1x0/a+b(c)[d]")
		assertStored(t, service.waitStored(t, "/v1x0/a+b(c)[d]"), map[string]bool{"/v1.0/a+b(c)[d]/x": false})
		if check := service.scopeCheck(t, "https://127x0x0x1/v1.0/a+b(c)[d]"); !check.InScope {
			t.Fatalf("\nwanted:\nthe dots in the host matched literally\ngot:\n%+v", check)
		}
	})

	t.Run("should delete the exact opposite rule and add the requested one when the default policy still decides against it", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		include := service.addRule(t, `{"action":"include","host":"target\\.test","path":"/api(/.*)?"}`)

		got := service.putURL(t, "https://target.test/api/", "out")

		if got.Deleted == nil || got.Deleted.ID != include.ID || got.Added == nil || got.Added.Action != "exclude" || got.Added.Path != "/api(/.*)?" || got.InScope {
			t.Fatalf("\nwanted:\ninclude deleted, exclude added, out of scope\ngot:\n%+v", got)
		}
	})

	t.Run("should enable an identical disabled rule instead of adding a second one", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		exclude := service.addRule(t, `{"action":"exclude","host":"target\\.test","enabled":false}`)

		got := service.putURL(t, "https://target.test", "out")

		if got.Enabled == nil || got.Enabled.ID != exclude.ID || !got.Enabled.Enabled || got.Added != nil || got.InScope {
			t.Fatalf("\nwanted:\nrule %d enabled\ngot:\n%+v", exclude.ID, got)
		}
		if rules := service.scope(t).Rules; len(rules) != 1 {
			t.Fatalf("\nwanted:\none rule\ngot:\n%+v", rules)
		}
	})

	t.Run("should add the rule even when the default policy already gives the status asked for", func(t *testing.T) {
		service := newUpstreamProxyService(t)

		got := service.putURL(t, "https://target.test/a", "in")

		want := listedRule{ID: got.ruleID(), Action: "include", Host: `target\.test`, Path: "/a(/.*)?", Enabled: true, Owner: "project"}
		if got.Added == nil || *got.Added != want || got.Deleted != nil || got.Enabled != nil || !got.InScope || got.BlockedBy != nil || got.TestedURL != "https://target.test/a" || got.Status != "in" {
			t.Fatalf("\nwanted:\n%+v added, in scope\ngot:\n%+v", want, got)
		}
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		if check := service.scopeCheck(t, "https://target.test/a/b"); !check.InScope {
			t.Fatalf("\nwanted:\nthe tester's include kept the URL in scope under a changed default\ngot:\n%+v", check)
		}
	})

	t.Run("should change nothing when an identical enabled project rule exists", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		include := service.addRule(t, `{"action":"include","host":"target\\.test","path":"/a(/.*)?"}`)

		got := service.putURL(t, "https://target.test/a", "in")

		if got.Added != nil || got.Deleted != nil || got.Enabled != nil || !got.InScope || got.BlockedBy != nil {
			t.Fatalf("\nwanted:\nno change, in scope\ngot:\n%+v", got)
		}
		if rules := service.scope(t).Rules; !reflect.DeepEqual(rules, []listedRule{include}) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", []listedRule{include}, rules)
		}
	})

	t.Run("should name the rule that still blocks the change, and never edit or delete a global or extension rule", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		global, err := service.proxy.Scope.CreateRule(domain.ScopeRule{Action: domain.ScopeExclude, Host: `target\.test`, Enabled: true, Owner: domain.ScopeOwnedByGlobal, OwnerID: "7"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.proxy.Scope.CreateRule(domain.ScopeRule{Action: domain.ScopeInclude, Host: `other\.test`, Enabled: true, Owner: domain.ScopeOwnedByExtension, OwnerID: "ext-1"}); err != nil {
			t.Fatal(err)
		}
		before := service.scope(t).Rules

		blocked := service.putURL(t, "https://target.test/", "in")
		if blocked.InScope || blocked.BlockedBy == nil || blocked.BlockedBy.ID != global.ID || blocked.BlockedBy.Owner != "global" || blocked.BlockedBy.OwnerID != "7" || blocked.BlockedBy.Host != `target\.test` || blocked.Deleted != nil {
			t.Fatalf("\nwanted:\nblocked by global rule %d\ngot:\n%+v blocked by %+v", global.ID, blocked, blocked.BlockedBy)
		}
		if blocked.Added == nil || blocked.Added.Action != "include" || blocked.Added.Owner != "project" {
			t.Fatalf("\nwanted:\nthe project include added anyway\ngot:\n%+v", blocked.Added)
		}
		out := service.putURL(t, "https://other.test", "out")
		if out.InScope || out.Deleted != nil || out.Added == nil || out.Added.Owner != "project" {
			t.Fatalf("\nwanted:\na project exclude added, the extension's include kept\ngot:\n%+v", out)
		}

		after := service.scope(t).Rules
		for _, kept := range before {
			if !slices.Contains(after, kept) {
				t.Fatalf("\nwanted:\n%+v kept unchanged\ngot:\n%+v", kept, after)
			}
		}
	})

	t.Run("should refuse a request without a URL or with an unknown status", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		for _, body := range []string{`{"status":"in"}`, `{"url":"https://target.test"}`, `{"url":"https://target.test","status":"maybe"}`, `{"url":" ","status":"in"}`} {
			if code, _ := service.call(t, http.MethodPost, "/scope/url", body); code != http.StatusBadRequest {
				t.Errorf("%s\nwanted:\n400\ngot:\n%d", body, code)
			}
		}
		if rules := service.scope(t).Rules; len(rules) != 0 {
			t.Fatalf("\nwanted:\nnothing stored\ngot:\n%+v", rules)
		}
	})

	t.Run("should keep the change across reopening the project", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.putURL(t, "https://target.test/admin", "out")
		before := service.scope(t)

		other := canonicalProjectPath(t, filepath.Join(t.TempDir(), "other.marasi"))
		if err := service.lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := service.lifecycle.Open(context.Background(), service.project); err != nil {
			t.Fatal(err)
		}
		if got := service.scope(t); !reflect.DeepEqual(got, before) || len(got.Rules) != 1 {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", before, got)
		}
	})
}

func TestScopePutURLEvents(t *testing.T) {
	t.Parallel()

	t.Run("should publish scope.updated once for the whole change", func(t *testing.T) {
		server, _, _, reader := openExtensionEventServer(t)
		for _, write := range []string{`{"action":"include","host":"target\\.test","path":"/api(/.*)?"}`} {
			if response := requestControlAPI(server, http.MethodPost, "/scope/rules", write); response.Code != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
			}
			nextHTTPServiceEvent(t, reader)
		}

		if response := requestControlAPI(server, http.MethodPost, "/scope/url", `{"url":"https://target.test/api","status":"out"}`); response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		want := `{"enabled":true,"default":"in","rules":[{"id":2,"action":"exclude","scheme":"","host":"target\\.test","port":"","path":"/api(/.*)?","enabled":true,"note":"","owner":"project"}]}`
		if got := nextHTTPServiceEvent(t, reader); got.name != "scope.updated" || string(got.data) != want {
			t.Fatalf("\nwanted:\none scope.updated %s\ngot:\n%s %s", want, got.name, got.data)
		}
		if response := requestControlAPI(server, http.MethodPost, "/scope/enabled", `{"enabled":false}`); response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		if got := nextHTTPServiceEvent(t, reader); got.name != "scope.updated" || !strings.HasPrefix(string(got.data), `{"enabled":false`) {
			t.Fatalf("\nwanted:\nthe switch's scope.updated next, after one for the URL\ngot:\n%s %s", got.name, got.data)
		}
	})
}
