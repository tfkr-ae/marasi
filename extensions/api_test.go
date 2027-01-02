package extensions

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// TestReferenceMatchesLiveState walks the packaged Lua VM state an extension
// runs in and compares every name it finds with Reference, in both directions.
func TestReferenceMatchesLiveState(t *testing.T) {
	pkgID := "tfkr/contract-check"
	routesLua := `return { noop = function() return nil end }`
	ext := &Runtime{
		Data: &domain.Extension{
			ID:        uuid.Must(uuid.NewV7()),
			PackageID: &pkgID,
			Name:      "contract-check",
			Enabled:   true,
			RoutesLua: &routesLua,
		},
	}
	ext.SetParentExecutionContext(context.Background())
	t.Cleanup(ext.UnloadVM)
	if err := ext.PreparePackage(context.Background(), &mockProxyService{}, nil, PackageSpec{
		PackageID: pkgID,
		RoutesLua: &routesLua,
		Index: &domain.ExtensionIndex{
			Hooks:  []domain.ExtensionHook{},
			Routes: map[string]domain.ExtensionIndexRoute{"noop": {}},
		},
	}); err != nil {
		t.Fatalf("PreparePackage: %v", err)
	}
	l := ext.currentGeneration().routesVM.state
	ref := Reference()

	documented := map[string]bool{}
	for _, library := range ref.Libraries {
		for _, function := range library.Functions {
			documented[library.Name+":"+function.Name] = true
		}
	}
	live := map[string]bool{}
	l.Field(lua.RegistryIndex, "marasi_backing_table")
	walkLibrary(l, "marasi", live)
	l.Pop(1)
	compareNames(t, "library function", live, documented)

	documented = map[string]bool{}
	for _, global := range ref.Globals {
		documented[global.Name] = true
	}
	standard := map[string]bool{"marasi": true, "require": true, "package": true}
	for _, library := range ref.Standard {
		if library.Name == "base" {
			for _, function := range library.Functions {
				standard[function.Name] = true
			}
			continue
		}
		standard[library.Name] = true
	}
	live = map[string]bool{}
	l.PushGlobalTable()
	l.PushNil()
	for l.Next(-2) {
		if name, ok := l.ToString(-2); ok && !standard[name] {
			live[name] = true
		}
		l.Pop(1)
	}
	l.Pop(1)
	compareNames(t, "global", live, documented)

	documented = map[string]bool{}
	for _, typ := range ref.Types {
		documented[typ.Name] = true
		for _, method := range typ.Methods {
			if !hasMethod(l, typ.Name, method.Name) {
				t.Errorf("\nwanted:\n%s:%s in the live state\ngot:\nno such method", typ.Name, method.Name)
			}
		}
	}
	live = map[string]bool{}
	l.PushValue(lua.RegistryIndex)
	l.PushNil()
	for l.Next(-2) {
		if l.TypeOf(-2) == lua.TypeString && l.IsTable(-1) {
			name, _ := l.ToString(-2)
			l.Field(-1, "__index")
			if l.IsGoFunction(-1) {
				live[name] = true
			}
			l.Pop(1)
		}
		l.Pop(1)
	}
	l.Pop(1)
	compareNames(t, "type", live, documented)
}

func TestReferenceOmitsRemovedLegacySurfaces(t *testing.T) {
	ref := Reference()

	var hookNames []string
	for _, h := range ref.Hooks {
		hookNames = append(hookNames, h.Name)
	}
	wantHooks := []string{"request", "response", "ws_message", "stream_message", "on_load"}
	if !slices.Equal(hookNames, wantHooks) {
		t.Fatalf("\nwanted:\ncanonical hooks %v\ngot:\n%v", wantHooks, hookNames)
	}

	for _, g := range ref.Globals {
		if g.Name == "extension_id" {
			t.Errorf("\nwanted:\nextension_id global removed from Reference\ngot:\npresent")
		}
	}
	for _, lib := range ref.Libraries {
		for _, forbidden := range []string{"marasi.gui", "marasi.repo", "marasi.settings"} {
			if lib.Name == forbidden {
				t.Errorf("\nwanted:\nlegacy library %s removed from Reference\ngot:\npresent", forbidden)
			}
		}
		if lib.Name == "marasi" {
			for _, fn := range lib.Functions {
				if fn.Name == "config" || fn.Name == "builder" {
					t.Errorf("\nwanted:\nlegacy marasi:%s removed from Reference\ngot:\npresent", fn.Name)
				}
			}
		}
	}
}

// TestReferenceEntriesAreDescribed checks that no entry has an empty summary or
// a signature that does not start with its parameter list.
func TestReferenceEntriesAreDescribed(t *testing.T) {
	ref := Reference()
	check := func(where string, entry Entry) {
		if strings.TrimSpace(entry.Summary) == "" {
			t.Errorf("\nwanted:\na summary for %s\ngot:\nnone", where)
		}
		if !strings.HasPrefix(entry.Signature, "(") {
			t.Errorf("\nwanted:\na signature starting with ( for %s\ngot:\n%q", where, entry.Signature)
		}
	}
	for _, hook := range ref.Hooks {
		check("hook "+hook.Name, hook)
	}
	for _, global := range ref.Globals {
		if global.Signature == "" {
			continue
		}
		check("global "+global.Name, global)
	}
	for _, library := range ref.Libraries {
		for _, function := range library.Functions {
			if function.Signature == "" {
				if strings.TrimSpace(function.Summary) == "" {
					t.Errorf("\nwanted:\na summary for %s.%s\ngot:\nnone", library.Name, function.Name)
				}
				continue
			}
			check(library.Name+":"+function.Name, function)
		}
	}
	for _, typ := range ref.Types {
		if strings.TrimSpace(typ.Summary) == "" {
			t.Errorf("\nwanted:\na summary for type %s\ngot:\nnone", typ.Name)
		}
		for _, method := range typ.Methods {
			check(typ.Name+":"+method.Name, method)
		}
	}
}

// TestReferenceCallsUseColon calls one function from each library with the
// colon form the reference documents, so a function that reads its first
// argument at index 1 fails here.
func TestReferenceCallsUseColon(t *testing.T) {
	ext, _ := setupTestExtension(t, "")
	calls := []string{
		`assert(marasi.strings:upper("abc") == "ABC")`,
		`assert(marasi.regex:match("^a+$", "aaa") == true)`,
		`assert(marasi.encoding.hex:encode("a") == "61")`,
		`assert(marasi.crypto:md5("a") == "0cc175b9c0f1b6a831c399e269772661")`,
		`assert(type(marasi.utils:uuid()) == "string")`,
		`assert(type(marasi.random:int(1, 2)) == "number")`,
	}
	for _, call := range calls {
		if _, err := evalInVM(ext, VMRoutes, call); err != nil {
			t.Errorf("\nwanted:\n%s to run\ngot:\n%v", call, err)
		}
	}
}

// TestReferenceAnnotationsAreExplicit verifies that every registered library
// function, type method, and callable global declares an explicit non-unset
// Effect, valid VM scope, and valid Permission (empty or known permission key).
func TestReferenceAnnotationsAreExplicit(t *testing.T) {
	ref := Reference()

	check := func(where string, entry Entry) {
		if entry.Effect == EffectUnset || !entry.Effect.Valid() {
			t.Errorf("%s: wanted explicit valid Effect, got %q", where, entry.Effect)
		}
		if entry.VM == VMUnset || !entry.VM.Valid() {
			t.Errorf("%s: wanted explicit valid VM, got %q", where, entry.VM)
		}
		if entry.Permission != "" && !domain.ValidExtensionPermission(entry.Permission) {
			t.Errorf("%s: wanted valid Permission or empty, got %q", where, entry.Permission)
		}
		for _, perm := range entry.Permissions {
			if !domain.ValidExtensionPermission(perm) {
				t.Errorf("%s: wanted valid Permissions entry, got %q", where, perm)
			}
		}
	}

	for _, library := range ref.Libraries {
		for _, fn := range library.Functions {
			check(library.Name+":"+fn.Name, fn)
		}
	}
	for _, typ := range ref.Types {
		for _, method := range typ.Methods {
			check(typ.Name+":"+method.Name, method)
		}
	}
	for _, global := range ref.Globals {
		if global.Signature == "" {
			continue
		}
		check("global "+global.Name, global)
	}

	// Verify readonly effect policy matches ADR.
	for _, allowed := range []Effect{EffectPure, EffectRead, EffectStateRead, EffectLog} {
		if !allowed.AllowedInReadOnly() {
			t.Errorf("expected %q to be allowed in readonly routes", allowed)
		}
	}
	for _, blocked := range []Effect{EffectUnset, EffectWrite, EffectNetwork, EffectEmit, EffectStateWrite} {
		if blocked.AllowedInReadOnly() {
			t.Errorf("expected %q to be blocked in readonly routes", blocked)
		}
	}
}

// TestRegisterAPIFunctionRejectsEffectUnset verifies that registering any
// library function or type method without an explicit Effect is rejected.
func TestRegisterAPIFunctionRejectsEffectUnset(t *testing.T) {
	t.Run("should reject EffectUnset in ValidateAPIFunction", func(t *testing.T) {
		err := ValidateAPIFunction(APIFunction{
			Name:      "bad",
			Signature: "()",
			Summary:   "missing effect",
			VM:        VMBoth,
			Effect:    EffectUnset,
			Function:  func(*lua.State) int { return 0 },
		})
		if err == nil {
			t.Fatal("\nwanted:\nerror rejecting EffectUnset\ngot:\nnil")
		}
	})

	t.Run("should panic when registering a library function with EffectUnset", func(t *testing.T) {
		rt := &Runtime{regState: lua.NewState()}
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("\nwanted:\npanic on EffectUnset in newLibrary\ngot:\nno panic")
			}
		}()
		rt.newLibrary("marasi.bad", []APIFunction{
			{Name: "oops", Signature: "()", Summary: "no effect", VM: VMBoth, Function: func(*lua.State) int { return 0 }},
		})
	})

	t.Run("should panic when registering a type method with EffectUnset", func(t *testing.T) {
		rt := &Runtime{regState: lua.NewState()}
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("\nwanted:\npanic on EffectUnset in RegisterType\ngot:\nno panic")
			}
		}()
		RegisterType(rt, "badtype", "bad", []APIFunction{
			{Name: "oops", Signature: "()", Summary: "no effect", VM: VMBoth, Function: func(*lua.State) int { return 0 }},
		}, func(*lua.State) int { return 0 })
	})
}

func walkLibrary(l *lua.State, path string, found map[string]bool) {
	l.PushNil()
	for l.Next(-2) {
		name, _ := l.ToString(-2)
		switch {
		case l.IsGoFunction(-1), l.IsUserData(-1):
			found[path+":"+name] = true
		case l.IsTable(-1):
			walkLibrary(l, path+"."+name, found)
		}
		l.Pop(1)
	}
}

func hasMethod(l *lua.State, typ, method string) bool {
	lua.MetaTableNamed(l, typ)
	defer l.Pop(1)
	l.Field(-1, "__index")
	l.PushNil()
	l.PushString(method)
	l.Call(2, 1)
	defer l.Pop(1)
	return l.IsGoFunction(-1)
}

func compareNames(t *testing.T, kind string, live, documented map[string]bool) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if !documented[name] {
			t.Errorf("\nwanted:\na reference entry for %s %s\ngot:\nnone", kind, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(documented)) {
		if !live[name] {
			t.Errorf("\nwanted:\n%s %s in the live state\ngot:\nonly in the reference", kind, name)
		}
	}
}
