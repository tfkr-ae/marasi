package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
	_ "modernc.org/sqlite"
)

func TestMCPScopeTools(t *testing.T) {
	t.Parallel()

	server := newUpstreamProxyServiceIn(t, builtinConfigDir(t)).server
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}

	t.Run("should add, update, list and remove a project rule", func(t *testing.T) {
		rule := mcpCall[scopeRuleBody](t, client, "scope_rule_add", with(map[string]any{"action": "include", "host": `rules\.test`, "path": "/api/.*", "note": "the API"}))
		if rule.Action != domain.ScopeInclude || rule.Host != `rules\.test` || rule.Owner != domain.ScopeOwnedByProject || !rule.Enabled {
			t.Fatalf("\nwanted:\nan enabled project include for rules.test\ngot:\n%+v", rule)
		}
		rule = mcpCall[scopeRuleBody](t, client, "scope_rule_update", with(map[string]any{"id": rule.ID, "path": "", "enabled": false}))
		if rule.Path != "" || rule.Enabled || rule.Note != "the API" {
			t.Fatalf("\nwanted:\nthe path cleared, the rule disabled and the note kept\ngot:\n%+v", rule)
		}
		listed := mcpCall[scopeBody](t, client, "scope_list", with(map[string]any{}))
		if !slices.Contains(listed.Rules, rule) {
			t.Fatalf("\nwanted:\n%+v listed\ngot:\n%+v", rule, listed.Rules)
		}
		if !slices.ContainsFunc(listed.Rules, func(rule scopeRuleBody) bool { return rule.Builtin != nil && *rule.Builtin }) {
			t.Fatalf("\nwanted:\nthe copies of the built-in globals listed\ngot:\n%+v", listed.Rules)
		}
		if removed := mcpCall[scopeRuleBody](t, client, "scope_rule_remove", with(map[string]any{"id": rule.ID})); removed != rule {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", rule, removed)
		}
		client.refuse(t, "scope_rule_remove", with(map[string]any{"id": rule.ID}), "scope_rule_not_found")
	})

	t.Run("should switch scope and set the default policy", func(t *testing.T) {
		if got := mcpCall[scopeBody](t, client, "scope_disable", with(map[string]any{})); got.Enabled {
			t.Fatalf("\nwanted:\nscope off\ngot:\n%+v", got)
		}
		if got := mcpCall[scopeBody](t, client, "scope_enable", with(map[string]any{})); !got.Enabled {
			t.Fatalf("\nwanted:\nscope on\ngot:\n%+v", got)
		}
		if got := mcpCall[scopeBody](t, client, "scope_default", with(map[string]any{"default": "out"})); got.Default != domain.ScopeOut {
			t.Fatalf("\nwanted:\nout\ngot:\n%s", got.Default)
		}
		mcpCall[scopeBody](t, client, "scope_default", with(map[string]any{"default": "in"}))
	})

	t.Run("should put a URL out of scope, check it, and put it back", func(t *testing.T) {
		out := mcpCall[scopePutResponse](t, client, "scope_exclude", with(map[string]any{"url": "https://put.test/admin?a=1&b=<2>"}))
		if out.Status != scope.StatusOut || out.InScope || out.Added == nil {
			t.Fatalf("\nwanted:\nout of scope by an added rule\ngot:\n%+v", out)
		}
		check := mcpCall[scopeCheckResponse](t, client, "scope_check", map[string]any{"url": "put.test/admin/users"})
		if check.InScope || check.Rule == nil || *check.Rule != *out.Added || check.TestedURL != "https://put.test/admin/users" {
			t.Fatalf("\nwanted:\nout of scope by %+v\ngot:\n%+v", out.Added, check)
		}
		in := mcpCall[scopePutResponse](t, client, "scope_include", with(map[string]any{"url": "https://put.test/admin"}))
		if in.Status != scope.StatusIn || !in.InScope || in.Deleted == nil || in.Deleted.ID != out.Added.ID {
			t.Fatalf("\nwanted:\nin scope with the exclude deleted\ngot:\n%+v", in)
		}
		check = mcpCall[scopeCheckResponse](t, client, "scope_check", map[string]any{"url": "https://put.test/admin"})
		if !check.InScope || check.Rule != nil {
			t.Fatalf("\nwanted:\nin scope by the default policy\ngot:\n%+v", check)
		}
	})

	t.Run("should check a draft rule and store nothing", func(t *testing.T) {
		before := mcpCall[scopeBody](t, client, "scope_list", nil)
		got := mcpCall[scopeRuleCheckResponse](t, client, "scope_rule_check", map[string]any{"host": `draft\.test`, "url": "https://draft.test/"})
		if !got.Valid || got.Matches == nil || !*got.Matches {
			t.Fatalf("\nwanted:\na valid draft that matches\ngot:\n%+v", got)
		}
		got = mcpCall[scopeRuleCheckResponse](t, client, "scope_rule_check", map[string]any{"host": "a("})
		if got.Valid || len(got.Patterns) != 1 || got.Patterns[0].Part != scope.PartHost || got.Matches != nil {
			t.Fatalf("\nwanted:\none host pattern error and no match\ngot:\n%+v", got)
		}
		if after := mcpCall[scopeBody](t, client, "scope_list", nil); len(after.Rules) != len(before.Rules) {
			t.Fatalf("\nwanted:\n%d rules\ngot:\n%d", len(before.Rules), len(after.Rules))
		}
	})

	t.Run("should mark scope checks and lists read-only", func(t *testing.T) {
		for _, name := range []string{"scope_check", "scope_rule_check", "scope_list", "scope_global_list"} {
			if tool := client.tools[name]; tool == nil || !tool.published.Annotations.ReadOnlyHint {
				t.Errorf("\nwanted:\n%s read-only\ngot:\nit is not", name)
			}
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		message := client.refuse(t, "scope_rule_add", with(map[string]any{"action": "include", "host": "a("}), "invalid_scope_rule")
		if !strings.Contains(message, "host") {
			t.Fatalf("\nwanted:\na message naming the host pattern\ngot:\n%s", message)
		}
		client.refuse(t, "scope_check", map[string]any{"url": "://"}, "bad_request")
		listed := mcpCall[scopeBody](t, client, "scope_list", nil)
		copied := listed.Rules[slices.IndexFunc(listed.Rules, func(rule scopeRuleBody) bool { return rule.Owner == domain.ScopeOwnedByGlobal })]
		client.refuse(t, "scope_rule_remove", with(map[string]any{"id": copied.ID}), "scope_rule_owner_forbids")
	})
}

func TestMCPGlobalScopeTools(t *testing.T) {
	t.Parallel()

	server := newUpstreamProxyServiceIn(t, builtinConfigDir(t)).server
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}
	projectCopy := func(t *testing.T, id string) *scopeRuleBody {
		t.Helper()
		for _, rule := range mcpCall[scopeBody](t, client, "scope_list", nil).Rules {
			if rule.OwnerID == id {
				return &rule
			}
		}
		return nil
	}

	t.Run("should add, update and remove a global and the open project's copy", func(t *testing.T) {
		added := mcpCall[globalScopeRuleBody](t, client, "scope_global_add", with(map[string]any{"action": "exclude", "host": `noise\.test`}))
		if added.Builtin || added.Host != `noise\.test` {
			t.Fatalf("\nwanted:\na global of the tester's own for noise.test\ngot:\n%+v", added)
		}
		if copied := projectCopy(t, added.ID); copied == nil || copied.Host != added.Host {
			t.Fatalf("\nwanted:\na copy in the open project\ngot:\n%+v", copied)
		}
		updated := mcpCall[globalScopeRuleBody](t, client, "scope_global_update", with(map[string]any{"id": added.ID, "note": "tracking"}))
		if updated.Note != "tracking" || updated.Host != added.Host {
			t.Fatalf("\nwanted:\nonly the note changed\ngot:\n%+v", updated)
		}
		mcpCall[globalScopeRuleBody](t, client, "scope_global_remove", with(map[string]any{"id": added.ID}))
		if copied := projectCopy(t, added.ID); copied != nil {
			t.Fatalf("\nwanted:\nno copy left\ngot:\n%+v", copied)
		}
		client.refuse(t, "scope_global_remove", with(map[string]any{"id": added.ID}), "global_scope_rule_not_found")
	})

	t.Run("should reset the built-ins", func(t *testing.T) {
		builtins := mcpCall[globalScopeListBody](t, client, "scope_global_list", nil)
		if len(builtins.Items) == 0 || !builtins.Items[0].Builtin {
			t.Fatalf("\nwanted:\nthe built-in globals\ngot:\n%+v", builtins)
		}
		mcpCall[globalScopeRuleBody](t, client, "scope_global_remove", with(map[string]any{"id": builtins.Items[0].ID}))
		reset := mcpCall[globalScopeListBody](t, client, "scope_global_reset", with(map[string]any{}))
		if !slices.Contains(reset.Items, builtins.Items[0]) {
			t.Fatalf("\nwanted:\n%+v back\ngot:\n%+v", builtins.Items[0], reset.Items)
		}
	})
}

// holdLocalStoreWriteLock opens a separate SQLite connection to configDir/marasi.db
// and holds a write lock until the returned release func runs.
func holdLocalStoreWriteLock(t *testing.T, configDir string) func() {
	t.Helper()
	dbPath := filepath.Join(configDir, "marasi.db")
	conn, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("opening marasi.db: %v", err)
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("beginning transaction: %v", err)
	}
	if _, err := tx.Exec(`UPDATE machine_settings SET updated_at = updated_at WHERE id = 1`); err != nil {
		_ = tx.Rollback()
		_ = conn.Close()
		t.Fatalf("acquiring sqlite write lock: %v", err)
	}
	return func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}
}

// TestMCPGlobalScopeSwitch checks a project switch that lands after a tool's
// token was first read and before its write.
func TestMCPGlobalScopeSwitch(t *testing.T) {
	t.Parallel()

	service := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
	client := newMCPTestClient(t, service.server)
	global := mcpCall[globalScopeListBody](t, client, "scope_global_list", nil).Items[0].ID

	for name, arguments := range map[string]map[string]any{
		"scope_global_add":    {"action": "exclude", "host": `late\.test`},
		"scope_global_update": {"id": global, "note": "late"},
		"scope_global_remove": {"id": global},
		"scope_global_reset":  {},
	} {
		t.Run("should refuse "+name+" when the project switches while it waits for the config", func(t *testing.T) {
			before := client.call(t, "scope_global_list", nil)
			arguments["project_token"] = mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
			releaseLock := holdLocalStoreWriteLock(t, service.configDir)
			result := make(chan string, 1)
			go func() {
				answer, err := client.session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
				if err != nil {
					result <- err.Error()
					return
				}
				encoded, _ := json.Marshal(answer.Content)
				result <- string(encoded)
			}()
			select {
			case got := <-result:
				releaseLock()
				t.Fatalf("\nwanted:\n%s waiting for the config\ngot:\n%s", name, got)
			case <-time.After(200 * time.Millisecond):
			}
			service.lifecycle.gate.publish() // as a switch does; a whole one needs the config too
			releaseLock()
			if got := <-result; !strings.Contains(got, "project_changed") {
				t.Fatalf("\nwanted:\nproject_changed\ngot:\n%s", got)
			}
			if after := client.call(t, "scope_global_list", nil); !sameJSON(t, after, before) {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", before, after)
			}
		})
	}

	t.Run("should wait for a switch that is under way without holding the config", func(t *testing.T) {
		token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
		unblock, err := service.lifecycle.gate.block(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			answer, err := client.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "scope_global_reset", Arguments: map[string]any{"project_token": token}})
			if err == nil && answer.IsError {
				err = errors.New("the reset was refused")
			}
			result <- err
		}()
		select {
		case err := <-result:
			t.Fatalf("\nwanted:\nthe reset waiting for the switch\ngot:\nits end, %v", err)
		case <-time.After(200 * time.Millisecond):
		}
		releaseLock := holdLocalStoreWriteLock(t, service.configDir)
		releaseLock()
		unblock() // the switch failed, so the project is still the token's
		if err := <-result; err != nil {
			t.Fatalf("\nwanted:\nthe reset done\ngot:\n%v", err)
		}
	})

	t.Run("should still ignore the token of a client that calls the route itself", func(t *testing.T) {
		stale := map[string]string{projectTokenHeader: "stale.0"}
		if got := requestControlAPIWithHeaders(service.server, http.MethodPost, "/scope/globals/reset", "", stale); got.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", got.Code, got.Body)
		}
	})
}

// TestMCPScopeProjectToken checks every tool of this area that changes the
// open project.
func TestMCPScopeProjectToken(t *testing.T) {
	t.Parallel()

	service := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
	client := newMCPTestClient(t, service.server)
	stale := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	service.openProject(t, canonicalProjectPath(t, filepath.Join(t.TempDir(), "next.marasi")))
	scopeBefore := client.call(t, "scope_list", nil)
	globalsBefore := client.call(t, "scope_global_list", nil)
	global := mcpCall[globalScopeListBody](t, client, "scope_global_list", nil).Items[0].ID

	for name, arguments := range map[string]map[string]any{
		"scope_rule_add":      {"action": "include"},
		"scope_rule_update":   {"id": 1, "note": "x"},
		"scope_rule_remove":   {"id": 1},
		"scope_default":       {"default": "out"},
		"scope_enable":        {},
		"scope_disable":       {},
		"scope_include":       {"url": "https://a.test"},
		"scope_exclude":       {"url": "https://a.test"},
		"scope_global_add":    {"action": "exclude"},
		"scope_global_update": {"id": global, "note": "x"},
		"scope_global_remove": {"id": global},
		"scope_global_reset":  {},
	} {
		t.Run("should refuse "+name+" with a missing or stale token", func(t *testing.T) {
			client.refuse(t, name, arguments, "invalid_arguments")
			arguments["project_token"] = stale
			client.refuse(t, name, arguments, "project_changed")
		})
	}

	t.Run("should have changed nothing", func(t *testing.T) {
		if after := client.call(t, "scope_list", nil); !sameJSON(t, after, scopeBefore) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", scopeBefore, after)
		}
		if after := client.call(t, "scope_global_list", nil); !sameJSON(t, after, globalsBefore) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", globalsBefore, after)
		}
	})
}
