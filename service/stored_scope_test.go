package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// listedRule is a rule as GET /scope lists it.
type listedRule struct {
	ID      int64  `json:"id"`
	Action  string `json:"action"`
	Scheme  string `json:"scheme"`
	Host    string `json:"host"`
	Port    string `json:"port"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
	Note    string `json:"note"`
	Owner   string `json:"owner"`
}

// listedScope is GET /scope.
type listedScope struct {
	Enabled bool         `json:"enabled"`
	Default string       `json:"default"`
	Rules   []listedRule `json:"rules"`
}

func (s *upstreamProxyService) scope(t *testing.T) listedScope {
	t.Helper()
	return decodeJSON[listedScope](t, s.mustCall(t, http.MethodGet, "/scope", ""))
}

// addRule creates a project rule and returns it.
func (s *upstreamProxyService) addRule(t *testing.T, body string) listedRule {
	t.Helper()
	return decodeJSON[listedRule](t, s.mustCall(t, http.MethodPost, "/scope/rules", body))
}

// originParts are the test origin's host and port.
func (s *upstreamProxyService) originParts(t *testing.T) (string, string) {
	t.Helper()
	u, err := url.Parse(s.origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func ruleJSON(fields map[string]any) string {
	encoded, _ := json.Marshal(fields)
	return string(encoded)
}

func TestStoredScope(t *testing.T) {
	t.Parallel()

	t.Run("should start a new project with scope on, the default policy in scope and no rules", func(t *testing.T) {
		service := newUpstreamProxyService(t)

		got := service.scope(t)
		if !got.Enabled || got.Default != "in" || got.Rules == nil || len(got.Rules) != 0 {
			t.Fatalf("\nwanted:\nenabled, default in, rules []\ngot:\n%+v", got)
		}
	})
}

// waitStored waits until the pair for path is stored, and returns the stored
// paths then. Pairs are stored in order, so a pair sent before path that is
// not among them was not stored.
func (s *upstreamProxyService) waitStored(t *testing.T, path string) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		paths := s.storedPaths(t)
		if slices.Contains(paths, path) {
			return paths
		}
		if time.Now().After(deadline) {
			t.Fatalf("\nwanted:\n%s stored\ngot:\n%v", path, paths)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// fetch GETs path on the test origin through the listener and checks the
// origin answered.
func (s *upstreamProxyService) fetch(t *testing.T, path string) {
	t.Helper()
	if response, body := s.get(t, s.origin.URL+path); response.StatusCode != http.StatusOK || body != "origin "+path {
		t.Fatalf("\nwanted:\n200 origin %s\ngot:\n%d %s", path, response.StatusCode, body)
	}
}

// assertStored checks whether each path is among the stored paths.
func assertStored(t *testing.T, stored []string, want map[string]bool) {
	t.Helper()
	for path, wanted := range want {
		if got := slices.Contains(stored, path); got != wanted {
			t.Errorf("\nwanted:\n%s stored: %t\ngot:\nstored %v", path, wanted, stored)
		}
	}
}

// scopeCheck posts url to POST /scope/check.
func (s *upstreamProxyService) scopeCheck(t *testing.T, rawURL string) scopeCheckBody {
	t.Helper()
	return decodeJSON[scopeCheckBody](t, s.mustCall(t, http.MethodPost, "/scope/check", ruleJSON(map[string]any{"url": rawURL})))
}

type scopeCheckBody struct {
	InScope      bool        `json:"in_scope"`
	TestedURL    string      `json:"tested_url"`
	Rule         *listedRule `json:"rule"`
	ScopeEnabled bool        `json:"scope_enabled"`
}

func (c scopeCheckBody) ruleID() int64 {
	if c.Rule == nil {
		return 0
	}
	return c.Rule.ID
}

func TestStoredScopeRules(t *testing.T) {
	t.Parallel()

	t.Run("should apply a new rule to the next request and stop applying it once deleted", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, port := service.originParts(t)
		rule := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": regexp.QuoteMeta(host), "port": port, "note": "noise"}))
		want := listedRule{ID: rule.ID, Action: "exclude", Host: regexp.QuoteMeta(host), Port: port, Enabled: true, Note: "noise", Owner: "project"}
		if rule != want || rule.ID == 0 {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, rule)
		}
		if got := service.scope(t).Rules; !reflect.DeepEqual(got, []listedRule{want}) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", []listedRule{want}, got)
		}

		service.fetch(t, "/excluded")
		service.mustCall(t, http.MethodDelete, "/scope/rules/"+strconv.FormatInt(rule.ID, 10), "")
		service.fetch(t, "/included")

		assertStored(t, service.waitStored(t, "/included"), map[string]bool{"/excluded": false})
		if got := service.scope(t).Rules; len(got) != 0 {
			t.Fatalf("\nwanted:\nno rules\ngot:\n%+v", got)
		}
	})

	t.Run("should apply an updated rule and take no part once disabled", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, _ := service.originParts(t)
		rule := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": regexp.QuoteMeta(host)}))
		id := strconv.FormatInt(rule.ID, 10)

		updated := decodeJSON[listedRule](t, service.mustCall(t, http.MethodPost, "/scope/rules/"+id, `{"path":"/private.*","note":"private only"}`))
		if updated.Path != "/private.*" || updated.Note != "private only" || updated.Host != regexp.QuoteMeta(host) || !updated.Enabled {
			t.Fatalf("\nwanted:\nthe path and note changed, the rest kept\ngot:\n%+v", updated)
		}
		service.fetch(t, "/private/one")
		service.fetch(t, "/public")
		service.mustCall(t, http.MethodPost, "/scope/rules/"+id, `{"enabled":false}`)
		service.fetch(t, "/private/two")

		assertStored(t, service.waitStored(t, "/private/two"), map[string]bool{"/private/one": false, "/public": true})
	})

	t.Run("should refuse a pattern that does not compile with the reason and its position", func(t *testing.T) {
		service := newUpstreamProxyService(t)

		code, body := service.call(t, http.MethodPost, "/scope/rules", `{"action":"include","host":"target\\.test","path":"/x["}`)
		want := `{"error":"invalid_scope_rule","message":"invalid scope rule: path pattern: error parsing regexp: missing closing ]: ` + "`[`" + `","patterns":[{"part":"path","message":"error parsing regexp: missing closing ]: ` + "`[`" + `","position":2}]}` + "\n"
		if code != http.StatusBadRequest || body != want {
			t.Fatalf("\nwanted:\n400 %s\ngot:\n%d %s", want, code, body)
		}
		code, body = service.call(t, http.MethodPost, "/scope/rules", `{"action":"allow","host":"target\\.test"}`)
		if code != http.StatusBadRequest || !strings.Contains(body, `"error":"invalid_scope_rule"`) || !strings.Contains(body, `unknown action \"allow\"`) {
			t.Fatalf("\nwanted:\n400 invalid_scope_rule naming the action\ngot:\n%d %s", code, body)
		}

		rule := service.addRule(t, `{"action":"include","host":"target\\.test"}`)
		id := strconv.FormatInt(rule.ID, 10)
		if code, body := service.call(t, http.MethodPost, "/scope/rules/"+id, `{"host":"(target"}`); code != http.StatusBadRequest || !strings.Contains(body, `"part":"host"`) {
			t.Fatalf("\nwanted:\n400 naming the host pattern\ngot:\n%d %s", code, body)
		}
		if got := service.scope(t).Rules; len(got) != 1 || got[0] != rule {
			t.Fatalf("\nwanted:\nthe rule unchanged\ngot:\n%+v", got)
		}
		for _, request := range []struct{ method, path, body string }{
			{http.MethodPost, "/scope/rules/999", `{"enabled":false}`},
			{http.MethodDelete, "/scope/rules/999", ""},
		} {
			if code, body := service.call(t, request.method, request.path, request.body); code != http.StatusNotFound || body != `{"error":"scope_rule_not_found"}`+"\n" {
				t.Fatalf("%s %s\nwanted:\n404 scope_rule_not_found\ngot:\n%d %s", request.method, request.path, code, body)
			}
		}
		if code, body := service.call(t, http.MethodDelete, "/scope/rules/one", ""); code != http.StatusBadRequest || body != `{"error":"invalid_scope_rule_id"}`+"\n" {
			t.Fatalf("\nwanted:\n400 invalid_scope_rule_id\ngot:\n%d %s", code, body)
		}
		if code, body := service.call(t, http.MethodPost, "/scope/rules", `{"action":"include","priority":1}`); code != http.StatusBadRequest || body != `{"error":"invalid_scope_request"}`+"\n" {
			t.Fatalf("\nwanted:\n400 invalid_scope_request\ngot:\n%d %s", code, body)
		}
	})

	t.Run("should let an exclude win, then an include, then the default policy, naming the lowest id", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		include := service.addRule(t, `{"action":"include","host":"target\\.test"}`)
		admin := service.addRule(t, `{"action":"exclude","path":"/admin.*"}`)
		adminTarget := service.addRule(t, `{"action":"exclude","host":"target\\.test","path":"/admin/.*"}`)
		disabled := service.addRule(t, `{"action":"exclude","host":"target\\.test","path":"/off"}`)
		service.mustCall(t, http.MethodPost, "/scope/rules/"+strconv.FormatInt(disabled.ID, 10), `{"enabled":false}`)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)

		for _, test := range []struct {
			url     string
			inScope bool
			rule    int64
		}{
			{"https://target.test/", true, include.ID},
			{"https://target.test/admin/users", false, admin.ID},
			{"https://other.test/admin", false, admin.ID},
			{"https://target.test/off", true, include.ID},
			{"https://other.test/", false, 0},
		} {
			got := service.scopeCheck(t, test.url)
			if got.InScope != test.inScope || got.ruleID() != test.rule || !got.ScopeEnabled {
				t.Errorf("%s\nwanted:\nin_scope %t, rule %d, scope_enabled\ngot:\n%+v", test.url, test.inScope, test.rule, got)
			}
		}
		_ = adminTarget
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"in"}`)
		if got := service.scopeCheck(t, "https://other.test/"); !got.InScope || got.Rule != nil {
			t.Fatalf("\nwanted:\nin scope by the default policy\ngot:\n%+v", got)
		}
		if code, body := service.call(t, http.MethodPost, "/scope/default", `{"default":"maybe"}`); code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", code, body)
		}
	})

	t.Run("should match each pattern against the whole of its part and never the query", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		service.addRule(t, `{"action":"include","scheme":"https","host":"target\\.test","port":"443","path":"/api"}`)
		service.addRule(t, `{"action":"include","host":"(.*\\.)?wide\\.test","path":"/v1/.*"}`)
		service.addRule(t, `{"action":"exclude","path":".*secret.*"}`)

		for _, test := range []struct {
			url     string
			inScope bool
		}{
			{"https://target.test/api", true},
			{"target.test/api", true},
			{"https://target.test:443/api?next=/elsewhere", true},
			{"https://TARGET.test/api", true},
			{"https://target.test.evil.net/api", false},
			{"https://xtarget.test/api", false},
			{"https://target.test/api/v2", false},
			{"https://target.test:8443/api", false},
			{"http://target.test/api", false},
			{"https://a.b.wide.test/v1/x", true},
			{"https://wide.test/v1/x", true},
			{"https://wide.test/v1", false},
			{"https://wide.test/v1/x?q=secret", true},
			{"https://wide.test/v1/secret", false},
		} {
			if got := service.scopeCheck(t, test.url); got.InScope != test.inScope {
				t.Errorf("%s\nwanted:\nin_scope %t\ngot:\n%+v", test.url, test.inScope, got)
			}
		}
	})

	t.Run("should put everything in scope while switched off, and say so in a check", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, _ := service.originParts(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": regexp.QuoteMeta(host)}))
		service.fetch(t, "/on")
		state := decodeJSON[listedScope](t, service.mustCall(t, http.MethodPost, "/scope/enabled", `{"enabled":false}`))
		if state.Enabled || len(state.Rules) != 1 {
			t.Fatalf("\nwanted:\nswitched off with the rule kept\ngot:\n%+v", state)
		}
		service.fetch(t, "/off")
		assertStored(t, service.waitStored(t, "/off"), map[string]bool{"/on": false})

		got := service.scopeCheck(t, service.origin.URL+"/x")
		if got.InScope || got.Rule == nil || got.ScopeEnabled {
			t.Fatalf("\nwanted:\nthe rules' answer, out of scope, with scope_enabled false\ngot:\n%+v", got)
		}
		if code, body := service.call(t, http.MethodPost, "/scope/enabled", `{}`); code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", code, body)
		}
	})

	t.Run("should capture only what an include names when the default policy is out", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, port := service.originParts(t)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		service.addRule(t, ruleJSON(map[string]any{"action": "include", "host": regexp.QuoteMeta(host), "port": port, "path": "/in/.*"}))
		service.fetch(t, "/out")
		service.fetch(t, "/in/one")
		assertStored(t, service.waitStored(t, "/in/one"), map[string]bool{"/out": false})
	})

	t.Run("should decide once per pair, when its request arrives", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		arrived, release := make(chan struct{}), make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				close(arrived)
				<-release
			}
			_, _ = io.WriteString(w, "slow "+r.URL.Path)
		}))
		t.Cleanup(slow.Close)
		done := make(chan string, 1)
		go func() {
			_, body := service.get(t, slow.URL+"/slow")
			done <- body
		}()
		<-arrived
		u, _ := url.Parse(slow.URL)
		host, port, _ := net.SplitHostPort(u.Host)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": regexp.QuoteMeta(host), "port": port}))
		close(release)
		if body := <-done; body != "slow /slow" {
			t.Fatalf("\nwanted:\nslow /slow\ngot:\n%s", body)
		}
		service.waitStored(t, "/slow")
		id := service.pairID(t, "/slow")
		var pair struct {
			Response *struct {
				StatusCode int `json:"status_code"`
			} `json:"response"`
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			pair = decodeJSON[struct {
				Response *struct {
					StatusCode int `json:"status_code"`
				} `json:"response"`
			}](t, service.mustCall(t, http.MethodGet, "/traffic/"+id, ""))
			if (pair.Response != nil && pair.Response.StatusCode == http.StatusOK) || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if pair.Response == nil || pair.Response.StatusCode != http.StatusOK {
			t.Fatalf("\nwanted:\nthe response stored with its request\ngot:\n%+v", pair)
		}
	})

	t.Run("should try a draft rule without storing it", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		got := service.mustCall(t, http.MethodPost, "/scope/rules/check", `{"action":"include","host":"(.*\\.)?target\\.test","path":"/a(","url":"target.test/a"}`)
		want := `{"valid":false,"patterns":[{"part":"path","message":"error parsing regexp: missing closing ): ` + "`/a(`" + `","position":0}],"tested_url":"https://target.test/a","matches":false}` + "\n"
		if got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
		for _, test := range []struct {
			body string
			want string
		}{
			{`{"host":"(.*\\.)?target\\.test","url":"https://www.target.test/x?y=1"}`, `{"valid":true,"patterns":[],"tested_url":"https://www.target.test/x?y=1","matches":true}` + "\n"},
			{`{"host":"target\\.test","url":"https://target.test.evil.net/"}`, `{"valid":true,"patterns":[],"tested_url":"https://target.test.evil.net/","matches":false}` + "\n"},
			{`{"scheme":"ht(tp","port":"[0-9"}`, `{"valid":false,"patterns":[{"part":"scheme","message":"error parsing regexp: missing closing ): ` + "`ht(tp`" + `","position":0},{"part":"port","message":"error parsing regexp: missing closing ]: ` + "`[0-9`" + `","position":0}]}` + "\n"},
		} {
			if got := service.mustCall(t, http.MethodPost, "/scope/rules/check", test.body); got != test.want {
				t.Errorf("%s\nwanted:\n%s\ngot:\n%s", test.body, test.want, got)
			}
		}
		if rules := service.scope(t).Rules; len(rules) != 0 {
			t.Fatalf("\nwanted:\nnothing stored\ngot:\n%+v", rules)
		}
	})

	t.Run("should still judge a draft's patterns while its URL is half typed", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		for _, url := range []string{"http://%zz", "target.test/%", " "} {
			body := ruleJSON(map[string]any{"host": "(target", "url": url})
			code, got := service.call(t, http.MethodPost, "/scope/rules/check", body)
			want := `{"valid":false,"patterns":[{"part":"host","message":"error parsing regexp: missing closing ): ` + "`(target`" + `","position":0}]}` + "\n"
			if code != http.StatusOK || got != want {
				t.Errorf("%q\nwanted:\n200 %s\ngot:\n%d %s", url, want, code, got)
			}
		}
		if code, got := service.call(t, http.MethodPost, "/scope/rules/check", `{"host":`); code != http.StatusBadRequest || !strings.Contains(got, "invalid_scope_request") {
			t.Fatalf("\nwanted:\n400 invalid_scope_request for a malformed body\ngot:\n%d %s", code, got)
		}
	})
}

func TestStoredScopeReopen(t *testing.T) {
	t.Parallel()

	t.Run("should keep the rules, the default policy and the switch across reopening the project", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, port := service.originParts(t)
		service.addRule(t, `{"action":"include","host":"target\\.test","note":"target"}`)
		disabled := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": regexp.QuoteMeta(host), "port": port}))
		service.mustCall(t, http.MethodPost, "/scope/rules/"+strconv.FormatInt(disabled.ID, 10), `{"enabled":false}`)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		before := service.scope(t)

		other := canonicalProjectPath(t, filepath.Join(t.TempDir(), "other.marasi"))
		if err := service.lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if got := service.scope(t); !got.Enabled || got.Default != "in" || len(got.Rules) != 0 {
			t.Fatalf("\nwanted:\nthe other project's own, new scope\ngot:\n%+v", got)
		}
		if err := service.lifecycle.Open(context.Background(), service.project); err != nil {
			t.Fatal(err)
		}
		if got := service.scope(t); !reflect.DeepEqual(got, before) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", before, got)
		}
		// The reopened scope applies: the disabled exclude takes no part
		// and the default policy is out, so the origin is not captured.
		service.fetch(t, "/after-reopen")
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"in"}`)
		service.fetch(t, "/marker")
		assertStored(t, service.waitStored(t, "/marker"), map[string]bool{"/after-reopen": false})

		service.mustCall(t, http.MethodPost, "/scope/enabled", `{"enabled":false}`)
		if err := service.lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := service.lifecycle.Open(context.Background(), service.project); err != nil {
			t.Fatal(err)
		}
		if got := service.scope(t); got.Enabled {
			t.Fatalf("\nwanted:\nscope still switched off\ngot:\n%+v", got)
		}
	})
}

// storedScopeMigration is the migration that makes scope stored data.
const storedScopeMigration = 40

// downgradeToCompass turns the closed project at path back into one made
// before storedScopeMigration: no scope/document/checkpoint/package tables,
// no launchpad entry names, the Compass extension seeded with its noise rules,
// and migrations >= storedScopeMigration not applied.
func downgradeToCompass(t *testing.T, path string) {
	t.Helper()
	conn, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, statement := range []string{
		`DROP TABLE IF EXISTS rig_files`,
		`DROP TABLE IF EXISTS extension_files`,
		`DROP TABLE IF EXISTS checkpoint_config`,
		`DROP TABLE IF EXISTS document_attachments`,
		`DROP TABLE IF EXISTS documents`,
		`DROP TABLE IF EXISTS scope_rule`,
		`DROP TABLE IF EXISTS scope_setting`,
		`DROP TABLE IF EXISTS rigs`,
		`DROP TABLE IF EXISTS extensions`,
		`CREATE TABLE extensions (
			id TEXT PRIMARY KEY,
			name TEXT UNIQUE NOT NULL,
			source_url TEXT NOT NULL,
			author TEXT NOT NULL,
			lua_content TEXT NOT NULL,
			update_at DATETIME NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			description TEXT,
			settings JSON
		)`,
		`ALTER TABLE logs RENAME COLUMN rig_id TO extension_id`,
		`ALTER TABLE launchpad_request DROP COLUMN name`,
		`ALTER TABLE app DROP COLUMN project_id`,
		`INSERT INTO extensions (id, name, source_url, author, lua_content, update_at, enabled, description, settings)
			VALUES ('01937d13-9632-72aa-83b9-c10ea1abbdd6', 'compass', 'marasi-internal', 'Steris',
			'local scope = marasi:scope()
scope:clear_rules()
scope:add_rule("-.*\.gstatic\.com", "host")
function processRequest(request)
  if not scope:matches(request) then request:skip() end
end', CURRENT_TIMESTAMP, 1, 'Scope Management Extension', '{}')`,
		`INSERT INTO logs (id, timestamp, level, message, extension_id) VALUES ('0193802f-f0e7-73d9-a764-06d21e3678aa', CURRENT_TIMESTAMP, 'INFO', 'from compass', '01937d13-9632-72aa-83b9-c10ea1abbdd6')`,
		fmt.Sprintf(`DELETE FROM goose_db_version WHERE version_id >= %d`, storedScopeMigration),
	} {
		if _, err := conn.Exec(statement); err != nil {
			t.Fatalf("downgrading: %v\n%s", err, statement)
		}
	}
}

func TestStoredScopeMigration(t *testing.T) {
	t.Parallel()

	t.Run("should drop the Compass extension and start scope on, in scope, with no rules", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		other := canonicalProjectPath(t, filepath.Join(t.TempDir(), "other.marasi"))
		if err := service.lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		downgradeToCompass(t, service.project)

		if err := service.lifecycle.Open(context.Background(), service.project); err != nil {
			t.Fatalf("opening the old project: %v", err)
		}
		list := decodeJSON[struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
		}](t, service.mustCall(t, http.MethodGet, "/rigs", ""))
		if len(list.Items) != 0 {
			t.Fatalf("\nwanted:\nno legacy compass or workshop extensions after migration\ngot:\n%+v", list.Items)
		}
		if got := service.scope(t); !got.Enabled || got.Default != "in" || len(got.Rules) != 0 {
			t.Fatalf("\nwanted:\nscope on, default in, no rules\ngot:\n%+v", got)
		}
		service.fetch(t, "/after-migration")
		service.waitStored(t, "/after-migration")
	})

	t.Run("should give a new project no compass extension", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		if code, body := service.call(t, http.MethodGet, "/rigs", ""); code != http.StatusOK || strings.Contains(body, `"compass"`) {
			t.Fatalf("\nwanted:\nno compass extension\ngot:\n%d %s", code, body)
		}
	})
}
