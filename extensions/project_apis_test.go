package extensions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

func TestScopeAndPermissions(t *testing.T) {
	t.Run("should omit legacy marasi.repo and scope:set_default in packaged extensions", func(t *testing.T) {
		rt, proxy := newPackagedTestRuntime(t, "tfkr/no-legacy")
		scopeStore := scope.NewMemory()
		proxy.GetScopeFunc = func() (*scope.Store, error) { return scopeStore, nil }

		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/no-legacy",
			RoutesLua: strPtr(`
return {
	inspect = function()
		return {
			has_repo = (marasi.repo ~= nil),
			has_set_default = (marasi:scope().set_default ~= nil),
		}
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"inspect": {}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionScopeRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionScopeRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		res, err := rt.CallRoute(context.Background(), "inspect", map[string]any{})
		if err != nil {
			t.Fatalf("CallRoute inspect: %v", err)
		}
		got := res.(map[string]any)
		if got["has_repo"] != false || got["has_set_default"] != false {
			t.Fatalf("\nwanted:\nhas_repo=false has_set_default=false\ngot:\n%#v", got)
		}
	})

	t.Run("should enforce scope:read in both VMs and scope:write strictly in Routes VM on own rules", func(t *testing.T) {
		scopeStore := scope.NewMemory()
		projRule, _, err := scopeStore.AddRule(domain.ScopeRule{
			Action:  domain.ScopeInclude,
			Host:    `proj\.example`,
			Enabled: true,
			Owner:   domain.ScopeOwnedByProject,
		})
		if err != nil {
			t.Fatalf("AddRule project: %v", err)
		}

		// 1. Extension with hooks:read + scope:read ONLY: can read in Hooks & Routes, cannot write in either.
		readOnlyRT, readOnlyProxy := newPackagedTestRuntime(t, "tfkr/scope-reader")
		readOnlyProxy.GetScopeFunc = func() (*scope.Store, error) { return scopeStore, nil }
		err = readOnlyRT.PreparePackage(context.Background(), readOnlyProxy, nil, PackageSpec{
			PackageID: "tfkr/scope-reader",
			HooksLua: strPtr(`
return {
	request = function(req)
		local in_scope = marasi:scope():matches(req)
		local checked = marasi:scope():check("https://proj.example/a")
		local pol = marasi:scope():default_policy()
		local en = marasi:scope():enabled()
		local rules = marasi:scope():rules()
		marasi:state():set("hook_read", { in_scope = in_scope, checked = checked, pol = pol, en = en, count = #rules })
		local ok = pcall(function() marasi:scope():add_rule({ action = "include", host = "hook\\.test" }) end)
		marasi:state():set("hook_write_ok", ok)
	end,
}
`),
			RoutesLua: strPtr(`
return {
	read = {
		readonly = true,
		handler = function()
			return {
				rules = marasi:scope():rules(),
				pol = marasi:scope():default_policy(),
				en = marasi:scope():enabled(),
				checked = marasi:scope():check("https://proj.example/a"),
				hook_read = marasi:state():get("hook_read"),
				hook_write_ok = marasi:state():get("hook_write_ok"),
			}
		end,
	},
	try_write = function()
		return marasi:scope():add_rule({ action = "include", host = "denied\\.test" })
	end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"read":      {ReadOnly: true},
					"try_write": {ReadOnly: false},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionScopeRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionScopeRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage reader: %v", err)
		}

		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://proj.example/x", nil), Metadata: map[string]any{}}
		if err := readOnlyRT.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		res, err := readOnlyRT.CallRoute(context.Background(), "read", map[string]any{})
		if err != nil {
			t.Fatalf("CallRoute read: %v", err)
		}
		got := res.(map[string]any)
		if got["checked"] != true || got["hook_write_ok"] != false {
			t.Fatalf("\nwanted:\nchecked=true hook_write_ok=false\ngot:\n%#v", got)
		}

		// Writing without scope:write must fail with permission error.
		_, err = readOnlyRT.CallRoute(context.Background(), "try_write", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied for scope:add_rule without scope:write\ngot:\n%v", err)
		}

		// 2. Extension with ONLY scope:write + hooks:read (no scope:read!):
		//    - Can write own rules in Routes VM (add_rule, update_rule, remove_rule)
		//    - Cannot write in Hooks VM (Routes VM only!)
		//    - Cannot read scope (missing scope:read!)
		//    - Cannot update/remove project-owned rule!
		writerRT, writerProxy := newPackagedTestRuntime(t, "tfkr/scope-writer")
		writerProxy.GetScopeFunc = func() (*scope.Store, error) { return scopeStore, nil }
		err = writerRT.PreparePackage(context.Background(), writerProxy, nil, PackageSpec{
			PackageID: "tfkr/scope-writer",
			HooksLua: strPtr(`
return {
	request = function(req)
		local ok, err = pcall(function() marasi:scope():add_rule({ action = "include", host = "from-hook\\.test" }) end)
		marasi:state():set("hook_write_err", ok and "" or tostring(err))
	end,
}
`),
			RoutesLua: strPtr(`
return {
	try_read = {
		readonly = true,
		handler = function() return marasi:scope():rules() end,
	},
	manage_own = function()
		local id = marasi:scope():add_rule({ action = "include", host = "own\\.test", note = "v1" })
		marasi:scope():update_rule(id, { note = "v2" })
		marasi:scope():remove_rule(id)
		return { id = id }
	end,
	touch_project = function(input)
		marasi:scope():remove_rule(input.id)
	end,
	hook_err = {
		readonly = true,
		handler = function() return { err = marasi:state():get("hook_write_err") } end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"try_read":      {ReadOnly: true},
					"manage_own":    {ReadOnly: false},
					"touch_project": {ReadOnly: false},
					"hook_err":      {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionScopeWrite},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionScopeWrite},
		})
		if err != nil {
			t.Fatalf("PreparePackage writer: %v", err)
		}

		// Hooks VM must reject scope:add_rule even when scope:write is granted!
		if err := writerRT.CallRequestHandler(req); err != nil {
			t.Fatalf("writer hook: %v", err)
		}
		hookErrRes, err := writerRT.CallRoute(context.Background(), "hook_err", map[string]any{})
		if err != nil {
			t.Fatalf("hook_err: %v", err)
		}
		if errMsg, _ := hookErrRes.(map[string]any)["err"].(string); !strings.Contains(errMsg, "Routes VM") {
			t.Fatalf("\nwanted:\nRoutes VM error for scope:add_rule in Hooks VM\ngot:\n%q", errMsg)
		}

		// Write-only extension must NOT be able to read scope (independent permissions).
		if _, err := writerRT.CallRoute(context.Background(), "try_read", map[string]any{}); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied for scope:rules without scope:read\ngot:\n%v", err)
		}

		// Write-only extension CAN add/update/remove its own rule in Routes VM!
		if _, err := writerRT.CallRoute(context.Background(), "manage_own", map[string]any{}); err != nil {
			t.Fatalf("manage_own failed: %v", err)
		}

		// Cannot delete project-owned rule.
		if _, err := writerRT.CallRoute(context.Background(), "touch_project", map[string]any{"id": projRule.ID}); err == nil {
			t.Fatal("\nwanted:\nerror deleting project-owned rule\ngot:\nnil")
		}
	})
}

func TestProjectAPIContractAnnotations(t *testing.T) {
	ref := Reference()
	typesByName := make(map[string]map[string]Entry, len(ref.Types))
	for _, typ := range ref.Types {
		methods := make(map[string]Entry, len(typ.Methods))
		for _, m := range typ.Methods {
			methods[m.Name] = m
		}
		typesByName[typ.Name] = methods
	}

	type wantMeta struct {
		vm     VMScope
		perm   domain.ExtensionPermission
		perms  []domain.ExtensionPermission
		effect Effect
	}
	expected := map[string]map[string]wantMeta{
		"documents": {
			"list":              {vm: VMRoutes, effect: EffectRead},
			"get":               {vm: VMRoutes, effect: EffectRead},
			"batch_get":         {vm: VMRoutes, effect: EffectRead},
			"create":            {vm: VMRoutes, effect: EffectWrite},
			"update":            {vm: VMRoutes, effect: EffectWrite},
			"rename":            {vm: VMRoutes, effect: EffectWrite},
			"delete":            {vm: VMRoutes, effect: EffectWrite},
			"list_attachments":  {vm: VMRoutes, effect: EffectRead},
			"get_attachment":    {vm: VMRoutes, effect: EffectRead},
			"create_attachment": {vm: VMRoutes, effect: EffectWrite},
			"delete_attachment": {vm: VMRoutes, effect: EffectWrite},
		},
		"secrets": {
			"get": {vm: VMBoth, effect: EffectRead},
		},
		"settings": {
			"get": {vm: VMBoth, effect: EffectRead},
		},
		"traffic": {
			"get":           {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"list":          {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"count":         {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"get_metadata":  {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"get_note":      {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"set_metadata":  {vm: VMRoutes, perm: domain.PermissionTrafficWrite, effect: EffectWrite},
			"set_note":      {vm: VMRoutes, perm: domain.PermissionTrafficWrite, effect: EffectWrite},
			"set_highlight": {vm: VMRoutes, perm: domain.PermissionTrafficWrite, effect: EffectWrite},
		},
		"websocket": {
			"list":           {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"get":            {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"get_by_request": {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"messages":       {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"message":        {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
		},
		"streams": {
			"messages": {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
			"message":  {vm: VMRoutes, perm: domain.PermissionTrafficRead, effect: EffectRead},
		},
		"logbook": {
			"list_test_cases":           {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"get_test_case":             {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"list_findings":             {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"get_finding":               {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"create_test_case":          {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"update_test_case":          {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"delete_test_case":          {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"link_test_case":            {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"unlink_test_case":          {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"create_finding":            {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"update_finding":            {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"delete_finding":            {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"link_finding":              {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"unlink_finding":            {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"list_finding_retests":      {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"get_finding_retest":        {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"create_finding_retest":     {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"update_finding_retest":     {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"delete_finding_retest":     {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"link_finding_retest":       {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"unlink_finding_retest":     {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"get_artifact":              {vm: VMRoutes, perm: domain.PermissionLogbookRead, effect: EffectRead},
			"create_finding_artifact":   {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"create_test_case_artifact": {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
			"delete_artifact":           {vm: VMRoutes, perm: domain.PermissionLogbookWrite, effect: EffectWrite},
		},
		"launchpad": {
			"list":         {vm: VMRoutes, perm: domain.PermissionLaunchpadRead, effect: EffectRead},
			"get":          {vm: VMRoutes, perm: domain.PermissionLaunchpadRead, effect: EffectRead},
			"create":       {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"update":       {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"delete":       {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"link":         {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"unlink":       {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"rename_entry": {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"move_entries": {vm: VMRoutes, perm: domain.PermissionLaunchpadWrite, effect: EffectWrite},
			"launch": {
				vm:     VMRoutes,
				perm:   domain.PermissionLaunchpadWrite,
				perms:  []domain.ExtensionPermission{domain.PermissionLaunchpadWrite, domain.PermissionNetwork},
				effect: EffectNetwork,
			},
		},
		"scope": {
			"rules":          {vm: VMBoth, perm: domain.PermissionScopeRead, effect: EffectRead},
			"default_policy": {vm: VMBoth, perm: domain.PermissionScopeRead, effect: EffectRead},
			"enabled":        {vm: VMBoth, perm: domain.PermissionScopeRead, effect: EffectRead},
			"matches":        {vm: VMBoth, perm: domain.PermissionScopeRead, effect: EffectRead},
			"check":          {vm: VMBoth, perm: domain.PermissionScopeRead, effect: EffectRead},
			"add_rule":       {vm: VMRoutes, perm: domain.PermissionScopeWrite, effect: EffectWrite},
			"update_rule":    {vm: VMRoutes, perm: domain.PermissionScopeWrite, effect: EffectWrite},
			"remove_rule":    {vm: VMRoutes, perm: domain.PermissionScopeWrite, effect: EffectWrite},
		},
	}

	for typeName, methods := range expected {
		gotMethods, ok := typesByName[typeName]
		if !ok {
			t.Fatalf("missing type %q in Reference()", typeName)
		}
		if len(gotMethods) != len(methods) {
			t.Errorf("type %q: wanted %d methods, got %d", typeName, len(methods), len(gotMethods))
		}
		for methodName, want := range methods {
			got, ok := gotMethods[methodName]
			if !ok {
				t.Errorf("%s:%s missing from Reference()", typeName, methodName)
				continue
			}
			if got.VM != want.vm || got.Permission != want.perm || got.Effect != want.effect {
				t.Errorf("%s:%s: wanted (vm=%q, perm=%q, effect=%q), got (vm=%q, perm=%q, effect=%q)",
					typeName, methodName, want.vm, want.perm, want.effect, got.VM, got.Permission, got.Effect)
			}
			if len(want.perms) != len(got.Permissions) {
				t.Errorf("%s:%s: wanted permissions %v, got %v", typeName, methodName, want.perms, got.Permissions)
			} else {
				for i := range want.perms {
					if want.perms[i] != got.Permissions[i] {
						t.Errorf("%s:%s: wanted permissions %v, got %v", typeName, methodName, want.perms, got.Permissions)
						break
					}
				}
			}
		}
	}

	for _, methodName := range []string{"list", "get"} {
		if got := typesByName["launchpad"][methodName]; !strings.Contains(got.Summary, "hosts") {
			t.Errorf("launchpad:%s summary should document hosts, got %q", methodName, got.Summary)
		}
	}
}
