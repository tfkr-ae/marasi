package service

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ownedRule is a rule as GET /scope lists it, with its owner's id.
type ownedRule struct {
	listedRule
	OwnerID string `json:"owner_id"`
}

// installPackagedExtension installs and approves a packaged extension over the
// control API and returns its installation id.
func (s *upstreamProxyService) installPackagedExtension(t *testing.T, files map[string]string) string {
	t.Helper()
	return installAndApproveTestPackage(t, s.server, files).ID.String()
}

func (s *upstreamProxyService) ownedRules(t *testing.T) []ownedRule {
	t.Helper()
	return decodeJSON[struct {
		Rules []ownedRule `json:"rules"`
	}](t, s.mustCall(t, http.MethodGet, "/scope", "")).Rules
}

// extensionLogs is what the extension of id printed, one entry per print.
func (s *upstreamProxyService) extensionLogs(t *testing.T, id string) []string {
	t.Helper()
	logs := decodeJSON[struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
	}](t, s.mustCall(t, http.MethodGet, "/extensions/"+id+"/logs", ""))
	texts := make([]string, len(logs.Items))
	for i, item := range logs.Items {
		texts[i] = item.Text
	}
	return texts
}

// callExtensionRoute calls the named route of the extension of id.
func (s *upstreamProxyService) callExtensionRoute(t *testing.T, id, name string) (int, string) {
	t.Helper()
	return s.call(t, http.MethodPost, "/extensions/"+id+"/fn/"+name, `{}`)
}

// reconPackageFiles builds a packaged extension whose "add" route adds one
// include rule each time it runs and prints its id.
func reconPackageFiles(pkgID, name string) map[string]string {
	return map[string]string{
		"manifest.json": fmt.Sprintf(`{"id":%q,"name":%q,"version":"1.0.0","permissions":["scope:read","scope:write"]}`, pkgID, name),
		"index.json":    `{"hooks":[],"routes":{"add":{}}}`,
		"routes.lua": `return {
  add = function()
    local scope = marasi:scope()
    local id = scope:add_rule{action = "include", host = "api\\.example\\.com"}
    print("rule " .. id)
    return { id = id }
  end
}`,
	}
}

func TestExtensionScopeRules(t *testing.T) {
	t.Parallel()

	t.Run("should store a rule an extension adds, owned by the extension", func(t *testing.T) {
		service := newUpstreamProxyService(t)

		id := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/recon","name":"recon","version":"1.0.0","permissions":["scope:read","scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"add":{}}}`,
			"routes.lua": `return {
  add = function()
    local scope = marasi:scope()
    local id = scope:add_rule{action = "include", host = "api\\.example\\.com", path = "/v1/.*", note = "found by recon"}
    return { id = id }
  end
}`,
		})
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add: %d %s", code, body)
		}

		rules := service.ownedRules(t)
		if len(rules) != 1 {
			t.Fatalf("\nwanted:\none rule\ngot:\n%+v", rules)
		}
		got := rules[0]
		if got.Action != "include" || got.Scheme != "" || got.Host != `api\.example\.com` || got.Port != "" || got.Path != "/v1/.*" ||
			!got.Enabled || got.Note != "found by recon" || got.Owner != "extension" || got.OwnerID != id {
			t.Fatalf("\nwanted:\nan enabled include rule owned by extension %s\ngot:\n%+v", id, got)
		}
	})

	t.Run("should keep the rule across a reopen, under the same id, without a duplicate", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		id := service.installPackagedExtension(t, reconPackageFiles("tfkr/recon", "recon"))
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add: %d %s", code, body)
		}
		before := service.ownedRules(t)

		service.reopen(t)
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add after reopen: %d %s", code, body)
		}

		if after := service.ownedRules(t); len(before) != 1 || !slices.Equal(after, before) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", before, after)
		}
		if logs := service.extensionLogs(t, id); !slices.Equal(logs, []string{fmt.Sprintf("rule %d", before[0].ID)}) {
			t.Fatalf("\nwanted:\nthe rerun to get the stored rule's id %d\ngot:\n%v", before[0].ID, logs)
		}
	})

	t.Run("should keep a rule the tester disabled disabled when the extension runs again", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		id := service.installPackagedExtension(t, reconPackageFiles("tfkr/recon", "recon"))
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add: %d %s", code, body)
		}
		rule := service.ownedRules(t)[0]

		disabled := decodeJSON[ownedRule](t, service.mustCall(t, http.MethodPost, fmt.Sprintf("/scope/rules/%d", rule.ID), `{"enabled":false}`))
		if disabled.Enabled || disabled.Owner != "extension" || disabled.OwnerID != id {
			t.Fatalf("\nwanted:\nthe rule disabled, still the extension's\ngot:\n%+v", disabled)
		}
		service.reopen(t)
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add after reopen: %d %s", code, body)
		}

		if got := service.ownedRules(t); len(got) != 1 || got[0] != disabled {
			t.Fatalf("\nwanted:\n[%+v]\ngot:\n%+v", disabled, got)
		}
	})

	t.Run("should give back the id of an identical rule another owner has, changing nothing", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		project := service.addRule(t, `{"action":"include","host":"api\\.example\\.com","note":"mine"}`)
		service.mustCall(t, http.MethodPost, fmt.Sprintf("/scope/rules/%d", project.ID), `{"enabled":false}`)
		project.Enabled = false

		id := service.installPackagedExtension(t, reconPackageFiles("tfkr/recon", "recon"))
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add: %d %s", code, body)
		}

		if got := service.ownedRules(t); len(got) != 1 || got[0].listedRule != project || got[0].OwnerID != "" {
			t.Fatalf("\nwanted:\nonly the project's rule, unchanged: %+v\ngot:\n%+v", project, got)
		}
		if logs := service.extensionLogs(t, id); !slices.Equal(logs, []string{fmt.Sprintf("rule %d", project.ID)}) {
			t.Fatalf("\nwanted:\nrule %d\ngot:\n%v", project.ID, logs)
		}
	})

	t.Run("should let the tester enable or disable an extension's rule but not edit or delete it", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		id := service.installPackagedExtension(t, reconPackageFiles("tfkr/recon", "recon"))
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("add: %d %s", code, body)
		}
		rule := service.ownedRules(t)[0]
		path := fmt.Sprintf("/scope/rules/%d", rule.ID)

		for _, enabled := range []bool{false, true} {
			if got := decodeJSON[ownedRule](t, service.mustCall(t, http.MethodPost, path, fmt.Sprintf(`{"enabled":%t}`, enabled))); got.Enabled != enabled {
				t.Fatalf("\nwanted:\nenabled %t\ngot:\n%+v", enabled, got)
			}
		}
		for _, refused := range []struct{ method, body string }{
			{http.MethodPost, `{"host":"other\\.example\\.com"}`},
			{http.MethodPost, `{"note":"mine now","enabled":false}`},
			{http.MethodDelete, ""},
		} {
			code, body := service.call(t, refused.method, path, refused.body)
			if code != http.StatusForbidden || !strings.Contains(body, `"error":"scope_rule_owner_forbids"`) {
				t.Fatalf("%s %s\nwanted:\n403 scope_rule_owner_forbids\ngot:\n%d %s", refused.method, refused.body, code, body)
			}
		}
		if got := service.ownedRules(t); len(got) != 1 || got[0] != rule {
			t.Fatalf("\nwanted:\n[%+v]\ngot:\n%+v", rule, got)
		}
	})

	t.Run("should let an extension update and remove only the rules it owns", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		project := service.addRule(t, `{"action":"include","host":"project\\.example\\.com"}`)
		other := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/other","name":"other","version":"1.0.0","permissions":["scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"add":{}}}`,
			"routes.lua":    `return { add = function() marasi:scope():add_rule{action = "exclude", host = "other\\.example\\.com"} return { ok = true } end }`,
		})
		if code, body := service.callExtensionRoute(t, other, "add"); code != http.StatusOK {
			t.Fatalf("other add: %d %s", code, body)
		}
		otherRule := service.ownedRules(t)[1]

		id := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/recon","name":"recon","version":"1.0.0","permissions":["scope:read","scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"setup":{},"edit_mine":{},"disable_mine":{},"remove_mine":{},"edit_project":{},"remove_project":{},"edit_other":{},"remove_other":{},"edit_unknown":{}}}`,
			"routes.lua": fmt.Sprintf(`local mine = nil
return {
  setup = function()
    mine = marasi:scope():add_rule{action = "include", host = "a\\.example\\.com"}
    return { id = mine }
  end,
  edit_mine = function() marasi:scope():update_rule(mine, {host = "b\\.example\\.com", note = "moved"}) return { ok = true } end,
  disable_mine = function() marasi:scope():update_rule(mine, {enabled = false}) return { ok = true } end,
  remove_mine = function() marasi:scope():remove_rule(mine) return { ok = true } end,
  edit_project = function() marasi:scope():update_rule(%[1]d, {enabled = false}) return { ok = true } end,
  remove_project = function() marasi:scope():remove_rule(%[1]d) return { ok = true } end,
  edit_other = function() marasi:scope():update_rule(%[2]d, {note = "taken"}) return { ok = true } end,
  remove_other = function() marasi:scope():remove_rule(%[2]d) return { ok = true } end,
  edit_unknown = function() marasi:scope():update_rule(999, {note = "nobody"}) return { ok = true } end,
}`, project.ID, otherRule.ID),
		})
		if code, body := service.callExtensionRoute(t, id, "setup"); code != http.StatusOK {
			t.Fatalf("setup: %d %s", code, body)
		}

		for _, name := range []string{"disable_mine", "edit_project", "remove_project", "edit_other", "remove_other", "edit_unknown"} {
			if code, body := service.callExtensionRoute(t, id, name); code != http.StatusBadRequest || !strings.Contains(body, `"lua_error"`) {
				t.Fatalf("%s\nwanted:\n400 lua_error\ngot:\n%d %s", name, code, body)
			}
		}
		if code, body := service.callExtensionRoute(t, id, "edit_mine"); code != http.StatusOK {
			t.Fatalf("edit_mine: %d %s", code, body)
		}
		rules := service.ownedRules(t)
		if len(rules) != 3 || rules[0].listedRule != project || rules[1] != otherRule {
			t.Fatalf("\nwanted:\nthe project's and the other extension's rules unchanged\ngot:\n%+v", rules)
		}
		if mine := rules[2]; mine.Host != `b\.example\.com` || mine.Note != "moved" || !mine.Enabled || mine.OwnerID != id {
			t.Fatalf("\nwanted:\nthe extension's rule edited\ngot:\n%+v", mine)
		}
		if code, body := service.callExtensionRoute(t, id, "remove_mine"); code != http.StatusOK {
			t.Fatalf("remove_mine: %d %s", code, body)
		}
		if got := service.ownedRules(t); len(got) != 2 || got[1].OwnerID != other {
			t.Fatalf("\nwanted:\nthe extension's rule gone\ngot:\n%+v", got)
		}
	})

	t.Run("should refuse a rule whose pattern does not compile", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		id := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/broken","name":"broken","version":"1.0.0","permissions":["scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"bad":{}}}`,
			"routes.lua":    `return { bad = function() marasi:scope():add_rule{action = "include", host = "("} return { ok = true } end }`,
		})

		code, body := service.callExtensionRoute(t, id, "bad")

		if code != http.StatusBadRequest || !strings.Contains(body, `"lua_error"`) || !strings.Contains(body, "host") {
			t.Fatalf("\nwanted:\n400 lua_error naming the host pattern\ngot:\n%d %s", code, body)
		}
		if got := service.ownedRules(t); len(got) != 0 {
			t.Fatalf("\nwanted:\nno rules\ngot:\n%+v", got)
		}
	})

	t.Run("should delete the rules an extension owns when it is removed", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		project := service.addRule(t, `{"action":"include","host":"project\\.example\\.com"}`)
		kept := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/kept","name":"kept","version":"1.0.0","permissions":["scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"add":{}}}`,
			"routes.lua":    `return { add = function() marasi:scope():add_rule{action = "exclude", host = "kept\\.example\\.com"} return { ok = true } end }`,
		})
		if code, body := service.callExtensionRoute(t, kept, "add"); code != http.StatusOK {
			t.Fatalf("kept add: %d %s", code, body)
		}
		id := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/recon","name":"recon","version":"1.0.0","permissions":["scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"add":{}}}`,
			"routes.lua": `return {
  add = function()
    local scope = marasi:scope()
    scope:add_rule{action = "include", host = "api\\.example\\.com"}
    scope:add_rule{action = "exclude", path = "/logout"}
    return { ok = true }
  end
}`,
		})
		if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
			t.Fatalf("recon add: %d %s", code, body)
		}
		if got := service.ownedRules(t); len(got) != 4 {
			t.Fatalf("\nwanted:\nfour rules\ngot:\n%+v", got)
		}

		removed := decodeJSON[struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}](t, service.mustCall(t, http.MethodDelete, "/extensions/"+id+"?delete_data=true", ""))

		if removed.ID != id || removed.Name != "recon" {
			t.Fatalf("\nwanted:\nrecon %s\ngot:\n%+v", id, removed)
		}
		rules := service.ownedRules(t)
		if len(rules) != 2 || rules[0].listedRule != project || rules[1].OwnerID != kept {
			t.Fatalf("\nwanted:\nthe project's rule and the kept extension's\ngot:\n%+v", rules)
		}
		if list := service.mustCall(t, http.MethodGet, "/extensions", ""); strings.Contains(list, id) {
			t.Fatalf("\nwanted:\nno extension %s\ngot:\n%s", id, list)
		}
		if code, _ := service.call(t, http.MethodGet, "/extensions/"+id, ""); code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 for the removed extension\ngot:\n%d", code)
		}
		service.reopen(t)
		if got := service.ownedRules(t); len(got) != 2 {
			t.Fatalf("\nwanted:\ntwo rules after a reopen\ngot:\n%+v", got)
		}
	})
}

func TestExtensionScopeReads(t *testing.T) {
	t.Parallel()

	t.Run("should read the rules, the default policy, the switch and decisions from Lua", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		host, port := service.originParts(t)
		project := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/out", "note": "no"}))
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		id := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/reader","name":"reader","version":"1.0.0","permissions":["scope:read","scope:write","hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"setup":{},"read":{}}}`,
			"routes.lua": fmt.Sprintf(`return {
  setup = function()
    marasi:scope():add_rule{action = "include", host = %q, port = %q}
    return { ok = true }
  end,
  read = function()
    local scope = marasi:scope()
    for _, rule in ipairs(scope:rules()) do
      print(table.concat({rule.id, rule.action, "[" .. rule.scheme .. "]", "[" .. rule.host .. "]", "[" .. rule.port .. "]", "[" .. rule.path .. "]",
        tostring(rule.enabled), rule.note, rule.owner, "[" .. rule.owner_id .. "]", tostring(rule.orphaned)}, " "))
    end
    print("default " .. scope:default_policy() .. " enabled " .. tostring(scope:enabled()))
    for _, url in ipairs({%q, %q, "https://elsewhere.example/"}) do
      local in_scope, rule = scope:check(url)
      print(url .. " " .. tostring(in_scope) .. " " .. tostring(rule))
    end
    return { ok = true }
  end
}`, regexp.QuoteMeta(host), port, service.origin.URL+"/in", service.origin.URL+"/out"),
			"hooks.lua": `return {
  request = function(request)
    local in_scope, rule = marasi:scope():matches(request)
    print("matches " .. request:path() .. " " .. tostring(in_scope) .. " " .. tostring(rule))
  end
}`,
		})
		if code, body := service.callExtensionRoute(t, id, "setup"); code != http.StatusOK {
			t.Fatalf("setup: %d %s", code, body)
		}
		mine := service.ownedRules(t)[1].ID

		if code, body := service.callExtensionRoute(t, id, "read"); code != http.StatusOK {
			t.Fatalf("read: %d %s", code, body)
		}
		service.fetch(t, "/matched")

		want := []string{
			fmt.Sprintf("%d exclude [] [] [] [/out] true no project [] false", project.ID),
			fmt.Sprintf("%d include [] [%s] [%s] [] true  extension [%s] false", mine, regexp.QuoteMeta(host), port, id),
			"default out enabled true",
			fmt.Sprintf("%s/in true %d", service.origin.URL, mine),
			fmt.Sprintf("%s/out false %d", service.origin.URL, project.ID),
			"https://elsewhere.example/ false nil",
			fmt.Sprintf("matches /matched true %d", mine),
		}
		if got := service.extensionLogs(t, id); !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", strings.Join(want, "\n"), strings.Join(got, "\n"))
		}
	})

	t.Run("should mark a global's copy orphaned when this machine no longer has the global", func(t *testing.T) {
		configDir := t.TempDir()
		first := newUpstreamProxyServiceIn(t, configDir)
		second := newUpstreamProxyServiceIn(t, configDir)
		kept := first.addGlobal(t, `{"action":"exclude","host":"kept\\.test"}`)
		gone := first.addGlobal(t, `{"action":"exclude","host":"gone\\.test"}`)
		second.reopen(t)
		first.mustCall(t, http.MethodDelete, "/scope/globals/"+gone.ID, "")
		second.reopen(t)

		id := second.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/reader","name":"reader","version":"1.0.0","permissions":["scope:read"]}`,
			"index.json":    `{"hooks":[],"routes":{"read":{}}}`,
			"routes.lua": `return {
  read = function()
    for _, rule in ipairs(marasi:scope():rules()) do
      print(rule.owner .. " " .. rule.owner_id .. " " .. tostring(rule.orphaned))
    end
    return { ok = true }
  end
}`,
		})
		if code, body := second.callExtensionRoute(t, id, "read"); code != http.StatusOK {
			t.Fatalf("read: %d %s", code, body)
		}

		want := []string{"global " + kept.ID + " false", "global " + gone.ID + " true"}
		if got := second.extensionLogs(t, id); !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should not expose set_default from Lua", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		id := service.installPackagedExtension(t, map[string]string{
			"manifest.json": `{"id":"tfkr/policy","name":"policy","version":"1.0.0","permissions":["scope:write"]}`,
			"index.json":    `{"hooks":[],"routes":{"out":{}}}`,
			"routes.lua":    `return { out = function() marasi:scope():set_default("out") return { ok = true } end }`,
		})
		if code, body := service.callExtensionRoute(t, id, "out"); code != http.StatusBadRequest || !strings.Contains(body, `"lua_error"`) {
			t.Fatalf("\nwanted:\n400 lua_error because set_default is removed\ngot:\n%d %s", code, body)
		}
		if got := service.scope(t); got.Default != "in" {
			t.Fatalf("\nwanted:\ndefault policy unchanged (in)\ngot:\n%+v", got)
		}
	})
}

func TestExtensionHooksSeeOnlyInScopePairs(t *testing.T) {
	t.Parallel()

	service := newUpstreamProxyService(t)
	service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/out.*"}))
	id := service.installPackagedExtension(t, map[string]string{
		"manifest.json": `{"id":"tfkr/watcher","name":"watcher","version":"1.0.0","permissions":["hooks:read"]}`,
		"index.json":    `{"hooks":["request","response"],"routes":{}}`,
		"hooks.lua": `return {
  request = function(request) print("request " .. request:path()) end,
  response = function(response) print("response " .. response:url():path()) end,
}`,
	})

	for _, path := range []string{"/in", "/out", "/out/deeper", "/in-again"} {
		service.fetch(t, path)
	}
	service.waitStored(t, "/in-again")

	want := []string{"request /in", "response /in", "request /in-again", "response /in-again"}
	if got := service.extensionLogs(t, id); !slices.Equal(got, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
	}
}

func TestExtensionScopeEvents(t *testing.T) {
	t.Parallel()

	service := newUpstreamProxyService(t)
	id := service.installPackagedExtension(t, reconPackageFiles("tfkr/recon", "recon"))
	reader := connectServiceEvents(t, service.server)

	if code, body := service.callExtensionRoute(t, id, "add"); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	rule := service.ownedRules(t)[0]
	added := fmt.Sprintf(`{"enabled":true,"default":"in","rules":[{"id":%d,"action":"include","scheme":"","host":"api\\.example\\.com","port":"","path":"","enabled":true,"note":"","owner":"extension","owner_id":%q}]}`, rule.ID, id)
	if got := nextHTTPServiceEvent(t, reader); got.name != "scope.updated" || !strings.Contains(string(got.data), added) {
		t.Fatalf("\nwanted:\nscope.updated with %s\ngot:\n%s %s", added, got.name, got.data)
	}

	service.mustCall(t, http.MethodDelete, "/extensions/"+id, "")
	for _, want := range []struct{ name, data string }{{"scope.updated", `"rules":[]`}, {"extension.removed", id}} {
		if got := nextHTTPServiceEvent(t, reader); got.name != want.name || !strings.Contains(string(got.data), want.data) {
			t.Fatalf("\nwanted:\n%s with %s\ngot:\n%s %s", want.name, want.data, got.name, got.data)
		}
	}
}
