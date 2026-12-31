package service

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi"
)

// listedGlobal is a global scope rule as GET /scope/globals lists it.
type listedGlobal struct {
	ID      string `json:"id"`
	Action  string `json:"action"`
	Scheme  string `json:"scheme"`
	Host    string `json:"host"`
	Port    string `json:"port"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
	Note    string `json:"note"`
	Builtin bool   `json:"builtin"`
}

// listedCopyRule is a rule as GET /scope lists it, with the fields a
// global's copy carries.
type listedCopyRule struct {
	listedRule
	OwnerID  string `json:"owner_id"`
	Orphaned *bool  `json:"orphaned"`
	Builtin  *bool  `json:"builtin"`
}

// nextNamedEvent is the next event called name, skipping others.
func nextNamedEvent(t *testing.T, subscriber *eventSubscriber, name string) string {
	t.Helper()
	for {
		got := nextEvent(subscriber, 5*time.Second)
		if got == "" {
			t.Fatalf("\nwanted:\na %s event\ngot:\nnone", name)
		}
		if strings.HasPrefix(got, name+" ") {
			return got
		}
	}
}

// globalsEvent is the scope.globals.updated event the globals as listed
// now would give.
func (s *upstreamProxyService) globalsEvent(t *testing.T) string {
	t.Helper()
	return "scope.globals.updated " + strings.TrimSuffix(s.mustCall(t, http.MethodGet, "/scope/globals", ""), "\n")
}

func (s *upstreamProxyService) globals(t *testing.T) []listedGlobal {
	t.Helper()
	return decodeJSON[struct {
		Items []listedGlobal `json:"items"`
	}](t, s.mustCall(t, http.MethodGet, "/scope/globals", "")).Items
}

func (s *upstreamProxyService) addGlobal(t *testing.T, body string) listedGlobal {
	t.Helper()
	return decodeJSON[listedGlobal](t, s.mustCall(t, http.MethodPost, "/scope/globals", body))
}

// copies are the open project's rules as GET /scope lists them.
func (s *upstreamProxyService) copies(t *testing.T) []listedCopyRule {
	t.Helper()
	return decodeJSON[struct {
		Rules []listedCopyRule `json:"rules"`
	}](t, s.mustCall(t, http.MethodGet, "/scope", "")).Rules
}

// copyOf is the open project's copy of the global of id.
func (s *upstreamProxyService) copyOf(t *testing.T, id string) (listedCopyRule, bool) {
	t.Helper()
	rules := s.copies(t)
	i := slices.IndexFunc(rules, func(rule listedCopyRule) bool { return rule.Owner == "global" && rule.OwnerID == id })
	if i < 0 {
		return listedCopyRule{}, false
	}
	return rules[i], true
}

// reopen opens another project and then the instance's own project again.
func (s *upstreamProxyService) reopen(t *testing.T) {
	t.Helper()
	s.openProject(t, canonicalProjectPath(t, filepath.Join(t.TempDir(), "elsewhere.marasi")))
	s.openProject(t, s.project)
}

func (s *upstreamProxyService) openProject(t *testing.T, path string) {
	t.Helper()
	if err := s.lifecycle.Open(context.Background(), path); err != nil {
		t.Fatal(err)
	}
}

func TestGlobalScopeRules(t *testing.T) {
	t.Parallel()

	t.Run("should copy a new global into the open project and the other instance's project on its next open", func(t *testing.T) {
		configDir := t.TempDir()
		first := newUpstreamProxyServiceIn(t, configDir)
		second := newUpstreamProxyServiceIn(t, configDir)

		global := first.addGlobal(t, `{"action":"exclude","host":"noise\\.test","note":"noise"}`)
		if global.ID == "" || global.Action != "exclude" || global.Host != `noise\.test` || !global.Enabled || global.Note != "noise" {
			t.Fatalf("\nwanted:\nan enabled exclude of noise\\.test with an id\ngot:\n%+v", global)
		}
		if got := second.globals(t); len(got) != 1 || got[0] != global {
			t.Fatalf("\nwanted:\nthe second instance lists %+v\ngot:\n%+v", global, got)
		}

		copied, ok := first.copyOf(t, global.ID)
		if !ok || copied.Action != "exclude" || copied.Host != `noise\.test` || !copied.Enabled || copied.Note != "noise" || copied.Orphaned == nil || *copied.Orphaned {
			t.Fatalf("\nwanted:\nan enabled, not orphaned copy of %+v\ngot:\n%+v (found %t)", global, copied, ok)
		}
		if _, ok := second.copyOf(t, global.ID); ok {
			t.Fatalf("\nwanted:\nno copy in the second instance's project before it reopens\ngot:\n%+v", second.copies(t))
		}
		second.reopen(t)
		if copied, ok := second.copyOf(t, global.ID); !ok || !copied.Enabled || copied.Host != `noise\.test` {
			t.Fatalf("\nwanted:\nan enabled copy after reopening\ngot:\n%+v", second.copies(t))
		}
	})

	t.Run("should give a copy's orphaned status in every single-rule response, as GET /scope does", func(t *testing.T) {
		service := newUpstreamProxyServiceIn(t, t.TempDir())
		global := service.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		copied, _ := service.copyOf(t, global.ID)
		id := strconv.FormatInt(copied.ID, 10)

		updated := decodeJSON[listedCopyRule](t, service.mustCall(t, http.MethodPost, "/scope/rules/"+id, `{"enabled":false}`))
		service.mustCall(t, http.MethodPost, "/scope/rules/"+id, `{"enabled":true}`)
		checked := decodeJSON[struct {
			Rule listedCopyRule `json:"rule"`
		}](t, service.mustCall(t, http.MethodPost, "/scope/check", `{"url":"https://noise.test/"}`)).Rule
		blocking := decodeJSON[struct {
			BlockedBy listedCopyRule `json:"blocked_by"`
		}](t, service.mustCall(t, http.MethodPost, "/scope/url", `{"url":"https://noise.test/","status":"in"}`)).BlockedBy

		for name, rule := range map[string]listedCopyRule{"update": updated, "check": checked, "put url blocked_by": blocking} {
			if rule.ID != copied.ID || rule.Orphaned == nil || *rule.Orphaned {
				t.Fatalf("\nwanted:\n%s to give the copy with orphaned false\ngot:\n%+v", name, rule)
			}
		}
	})

	t.Run("should update a copy's content on the next open and keep the project's enabled flag", func(t *testing.T) {
		configDir := t.TempDir()
		first := newUpstreamProxyServiceIn(t, configDir)
		second := newUpstreamProxyServiceIn(t, configDir)
		global := first.addGlobal(t, `{"action":"exclude","host":"noise\\.test","note":"noise"}`)
		second.reopen(t)
		copied, _ := second.copyOf(t, global.ID)
		second.mustCall(t, http.MethodPost, "/scope/rules/"+strconv.FormatInt(copied.ID, 10), `{"enabled":false}`)

		first.mustCall(t, http.MethodPost, "/scope/globals/"+global.ID, `{"action":"include","host":"quiet\\.test","path":"/api","note":"changed"}`)
		if got, _ := first.copyOf(t, global.ID); got.Action != "include" || got.Host != `quiet\.test` || got.Path != "/api" || got.Note != "changed" || !got.Enabled {
			t.Fatalf("\nwanted:\nthe first instance's copy updated at once and still enabled\ngot:\n%+v", got)
		}
		if got, _ := second.copyOf(t, global.ID); got.Host != `noise\.test` {
			t.Fatalf("\nwanted:\nthe second instance's copy unchanged before it reopens\ngot:\n%+v", got)
		}
		second.reopen(t)
		got, _ := second.copyOf(t, global.ID)
		if got.ID != copied.ID || got.Action != "include" || got.Host != `quiet\.test` || got.Path != "/api" || got.Note != "changed" || got.Enabled {
			t.Fatalf("\nwanted:\nthe same copy updated and still disabled\ngot:\n%+v", got)
		}
	})

	t.Run("should delete a global's copy from the open project only, and leave the other project's copy orphaned", func(t *testing.T) {
		configDir := t.TempDir()
		first := newUpstreamProxyServiceIn(t, configDir)
		second := newUpstreamProxyServiceIn(t, configDir)
		global := first.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		second.reopen(t)

		first.mustCall(t, http.MethodDelete, "/scope/globals/"+global.ID, "")
		if got := first.globals(t); len(got) != 0 {
			t.Fatalf("\nwanted:\nno globals\ngot:\n%+v", got)
		}
		if _, ok := first.copyOf(t, global.ID); ok {
			t.Fatalf("\nwanted:\nthe copy gone from the open project\ngot:\n%+v", first.copies(t))
		}
		// The merge never deletes, so the second project keeps its copy,
		// now orphaned.
		second.reopen(t)
		got, ok := second.copyOf(t, global.ID)
		if !ok || got.Orphaned == nil || !*got.Orphaned {
			t.Fatalf("\nwanted:\nan orphaned copy\ngot:\n%+v (found %t)", got, ok)
		}
		// Deleting the first project's copy was for good: reopening adds
		// nothing back.
		first.reopen(t)
		if _, ok := first.copyOf(t, global.ID); ok {
			t.Fatalf("\nwanted:\nno copy after reopening\ngot:\n%+v", first.copies(t))
		}
	})

	t.Run("should carry copies to another tester, orphaned there, and let that tester delete them", func(t *testing.T) {
		mine := newUpstreamProxyServiceIn(t, t.TempDir())
		theirs := newUpstreamProxyServiceIn(t, t.TempDir())
		global := mine.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		theirGlobal := theirs.addGlobal(t, `{"action":"exclude","host":"their\\.test"}`)
		// The project file moves from one tester to the other.
		mine.openProject(t, canonicalProjectPath(t, filepath.Join(t.TempDir(), "elsewhere.marasi")))
		theirs.openProject(t, mine.project)

		carried, ok := theirs.copyOf(t, global.ID)
		if !ok || carried.Orphaned == nil || !*carried.Orphaned || !carried.Enabled {
			t.Fatalf("\nwanted:\nmy global carried, enabled and orphaned\ngot:\n%+v (found %t)", carried, ok)
		}
		if own, ok := theirs.copyOf(t, theirGlobal.ID); !ok || own.Orphaned == nil || *own.Orphaned {
			t.Fatalf("\nwanted:\ntheir own global merged in, not orphaned\ngot:\n%+v (found %t)", own, ok)
		}
		if code, body := theirs.call(t, http.MethodPost, "/scope/rules/"+strconv.FormatInt(carried.ID, 10), `{"host":"x"}`); code != http.StatusForbidden || !strings.Contains(body, "scope_rule_owner_forbids") {
			t.Fatalf("\nwanted:\n403 scope_rule_owner_forbids for editing an orphaned copy\ngot:\n%d %s", code, body)
		}
		theirs.mustCall(t, http.MethodDelete, "/scope/rules/"+strconv.FormatInt(carried.ID, 10), "")
		if _, ok := theirs.copyOf(t, global.ID); ok {
			t.Fatalf("\nwanted:\nthe orphaned copy deleted\ngot:\n%+v", theirs.copies(t))
		}

		// Back with me, the project keeps their global's copy, orphaned
		// for me, and gets my global back.
		theirs.openProject(t, canonicalProjectPath(t, filepath.Join(t.TempDir(), "elsewhere.marasi")))
		mine.openProject(t, mine.project)
		if got, ok := mine.copyOf(t, theirGlobal.ID); !ok || got.Orphaned == nil || !*got.Orphaned {
			t.Fatalf("\nwanted:\ntheir global's copy kept, orphaned for me\ngot:\n%+v (found %t)", got, ok)
		}
		if got, ok := mine.copyOf(t, global.ID); !ok || got.Orphaned == nil || *got.Orphaned {
			t.Fatalf("\nwanted:\nmy global's copy added back\ngot:\n%+v (found %t)", got, ok)
		}
	})

	t.Run("should let a copy of a global this machine has be disabled but not edited or deleted", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		global := service.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		copied, _ := service.copyOf(t, global.ID)
		path := "/scope/rules/" + strconv.FormatInt(copied.ID, 10)

		for _, refused := range []struct{ method, body string }{
			{http.MethodPost, `{"host":"other\\.test"}`},
			{http.MethodPost, `{"enabled":false,"note":"mine"}`},
			{http.MethodDelete, ""},
		} {
			if code, body := service.call(t, refused.method, path, refused.body); code != http.StatusForbidden || !strings.Contains(body, `"error":"scope_rule_owner_forbids"`) {
				t.Fatalf("%s %s\nwanted:\n403 scope_rule_owner_forbids\ngot:\n%d %s", refused.method, refused.body, code, body)
			}
		}
		service.mustCall(t, http.MethodPost, path, `{"enabled":false}`)
		if got, _ := service.copyOf(t, global.ID); got.Enabled || got.Host != `noise\.test` {
			t.Fatalf("\nwanted:\nthe copy disabled and otherwise unchanged\ngot:\n%+v", got)
		}
	})

	t.Run("should refuse an invalid global and an unknown id", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		if code, body := service.call(t, http.MethodPost, "/scope/globals", `{"action":"exclude","host":"("}`); code != http.StatusBadRequest || !strings.Contains(body, `"error":"invalid_scope_rule"`) {
			t.Fatalf("\nwanted:\n400 invalid_scope_rule\ngot:\n%d %s", code, body)
		}
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			body := ""
			if method == http.MethodPost {
				body = `{"note":"x"}`
			}
			if code, got := service.call(t, method, "/scope/globals/00000000-0000-0000-0000-000000000000", body); code != http.StatusNotFound || !strings.Contains(got, `"error":"global_scope_rule_not_found"`) {
				t.Fatalf("%s\nwanted:\n404 global_scope_rule_not_found\ngot:\n%d %s", method, code, got)
			}
		}
		if got := service.globals(t); len(got) != 0 {
			t.Fatalf("\nwanted:\nno globals\ngot:\n%+v", got)
		}
	})

	t.Run("should publish scope.updated when a global change alters the open project, and not otherwise", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		subscriber := service.server.events.subscribe()
		t.Cleanup(func() { service.server.events.unsubscribe(subscriber) })

		global := service.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		if got := nextNamedEvent(t, subscriber, "scope.updated"); !strings.HasPrefix(got, "scope.updated ") || !strings.Contains(got, `"owner_id":"`+global.ID+`","orphaned":false`) {
			t.Fatalf("\nwanted:\nscope.updated with the copy\ngot:\n%s", got)
		}
		// An update that changes only the global's enabled flag changes no
		// copy.
		service.mustCall(t, http.MethodPost, "/scope/globals/"+global.ID, `{"enabled":false}`)
		service.mustCall(t, http.MethodPost, "/scope/globals/"+global.ID, `{"note":"changed"}`)
		if got := nextNamedEvent(t, subscriber, "scope.updated"); !strings.HasPrefix(got, "scope.updated ") || !strings.Contains(got, `"note":"changed"`) {
			t.Fatalf("\nwanted:\nscope.updated with the changed note\ngot:\n%s", got)
		}
		service.mustCall(t, http.MethodDelete, "/scope/globals/"+global.ID, "")
		if got := nextNamedEvent(t, subscriber, "scope.updated"); got != `scope.updated {"enabled":true,"default":"in","rules":[]}` {
			t.Fatalf("\nwanted:\nscope.updated with no rules\ngot:\n%s", got)
		}
	})

	t.Run("should publish scope.globals.updated with the list on every change to the globals, even one no copy shows", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		subscriber := service.server.events.subscribe()
		t.Cleanup(func() { service.server.events.unsubscribe(subscriber) })

		global := service.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		if got, want := nextEvent(subscriber, 5*time.Second), service.globalsEvent(t); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
		nextNamedEvent(t, subscriber, "scope.updated")

		// The global's enabled flag changes no copy: the globals event
		// comes, and no scope.updated before the next change's.
		service.mustCall(t, http.MethodPost, "/scope/globals/"+global.ID, `{"enabled":false}`)
		if got, want := nextEvent(subscriber, 5*time.Second), service.globalsEvent(t); got != want || !strings.Contains(got, `"enabled":false`) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
		service.mustCall(t, http.MethodDelete, "/scope/globals/"+global.ID, "")
		if got, want := nextEvent(subscriber, 5*time.Second), `scope.globals.updated {"items":[]}`; got != want {
			t.Fatalf("\nwanted:\n%s straight after the toggle's\ngot:\n%s", want, got)
		}
		nextNamedEvent(t, subscriber, "scope.updated")

		service.mustCall(t, http.MethodPost, "/scope/globals/reset", "")
		if got := nextEvent(subscriber, 5*time.Second); got != service.globalsEvent(t) || !strings.Contains(got, `"builtin":true`) {
			t.Fatalf("\nwanted:\nthe reset's built-ins in scope.globals.updated\ngot:\n%s", got)
		}
	})

	t.Run("should publish scope.globals.updated when an open gives a built-in", func(t *testing.T) {
		configDir := builtinConfigDir(t)
		service := newUpstreamProxyServiceIn(t, configDir)
		// A later release ships the GCM built-in: the config was given every
		// built-in but it.
		given := slices.DeleteFunc(builtinIDs(), func(id string) bool { return id == builtinGCM })
		cfg, err := marasi.ReadConfig(configDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveBuiltinScopeRules(nil, given); err != nil {
			t.Fatal(err)
		}
		subscriber := service.server.events.subscribe()
		t.Cleanup(func() { service.server.events.unsubscribe(subscriber) })

		service.reopen(t)

		got := nextNamedEvent(t, subscriber, "scope.globals.updated")
		if want := service.globalsEvent(t); got != want || !strings.Contains(got, builtinGCM) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})
}
