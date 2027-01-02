package extensions

import (
	"fmt"
	"sort"
	"sync"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/domain"
)

// hooks documents every canonical hooks.lua export and the optional routes.lua
// on_load startup lifecycle hook that Marasi calls on an enabled packaged rig.
var hooks = []Entry{
	{Name: string(domain.ExtensionHookRequest), Signature: "(request: req)", Summary: "Exported from hooks.lua and called for each in-scope request before it is sent upstream. Read-only inspection and own-pair metadata/highlight annotations require hooks:read; wire mutations, request:drop(), and request:skip() require hooks:write.", VM: VMHooks, Permission: domain.PermissionHooksRead},
	{Name: string(domain.ExtensionHookResponse), Signature: "(response: res)", Summary: "Exported from hooks.lua and called for each response to an in-scope request before it reaches the client. Read-only inspection and own-pair metadata/highlight annotations require hooks:read; wire mutations, response:drop(), and response:skip() require hooks:write.", VM: VMHooks, Permission: domain.PermissionHooksRead},
	{Name: string(domain.ExtensionHookWSMessage), Signature: "(message: wsmsg)", Summary: "Exported from hooks.lua and called for each WebSocket message in either direction. Read-only inspection and metadata require hooks:read; wire mutations, message:drop(), and message:skip() require hooks:write.", VM: VMHooks, Permission: domain.PermissionHooksRead},
	{Name: string(domain.ExtensionHookStreamMessage), Signature: "(message: streammsg)", Summary: "Exported from hooks.lua and called for each stream message of a streamed pair, such as each gRPC message, in either direction before it is forwarded. Read-only inspection and metadata require hooks:read; wire mutations, message:drop(), and message:skip() require hooks:write.", VM: VMHooks, Permission: domain.PermissionHooksRead},
	{Name: domain.ExtensionLifecycleOnLoad, Signature: "()", Summary: "Optional startup lifecycle hook exported from routes.lua (not externally callable via rig_call). Runs inside the Routes VM with full marasi:documents() and marasi:state() access before traffic hooks activate on project open, rig approve, rig enable, or rig reload (bounded by a 5s startup timeout; errors are logged to rig logs without failing project open).", VM: VMRoutes},
}

// Effect classifies the side-effect class of a host Lua API function.
// Every registered APIFunction must declare a non-unset Effect; readonly=true
// extension routes allow only EffectPure, EffectRead, EffectStateRead, and EffectLog.
type Effect string

const (
	EffectUnset      Effect = ""
	EffectPure       Effect = "pure"
	EffectRead       Effect = "read"
	EffectWrite      Effect = "write"
	EffectNetwork    Effect = "network"
	EffectEmit       Effect = "emit"
	EffectLog        Effect = "log"
	EffectStateRead  Effect = "state_read"
	EffectStateWrite Effect = "state_write"
)

// Valid reports whether e is an explicit, known Effect value.
func (e Effect) Valid() bool {
	switch e {
	case EffectPure,
		EffectRead,
		EffectWrite,
		EffectNetwork,
		EffectEmit,
		EffectLog,
		EffectStateRead,
		EffectStateWrite:
		return true
	default:
		return false
	}
}

// AllowedInReadOnly reports whether e is permitted inside a readonly=true
// extension route.
func (e Effect) AllowedInReadOnly() bool {
	switch e {
	case EffectPure, EffectRead, EffectStateRead, EffectLog:
		return true
	default:
		return false
	}
}

// VMScope identifies which Dual-VM runtime VM(s) expose a host Lua API function.
type VMScope string

const (
	VMUnset  VMScope = ""
	VMBoth   VMScope = "both"
	VMHooks  VMScope = "hooks"
	VMRoutes VMScope = "routes"
)

// Valid reports whether v is an explicit, known VMScope value.
func (v VMScope) Valid() bool {
	switch v {
	case VMBoth, VMHooks, VMRoutes:
		return true
	default:
		return false
	}
}

// APIFunction is a Lua function registered together with its reference entry
// and runtime metadata. Signature lists parameters and results in the form
// "(name: type, optional?: type) -> type".
type APIFunction struct {
	Name             string
	Signature        string
	Summary          string
	VM               VMScope
	Permission       domain.ExtensionPermission
	ExtraPermissions []domain.ExtensionPermission
	Effect           Effect
	Function         lua.Function
}

// ValidateAPIFunction checks that fn carries explicit, valid Effect, VM, and
// Permission annotations.
func ValidateAPIFunction(fn APIFunction) error {
	if fn.Effect == EffectUnset || !fn.Effect.Valid() {
		return fmt.Errorf("APIFunction %q has invalid or unset Effect %q", fn.Name, fn.Effect)
	}
	if fn.VM == VMUnset || !fn.VM.Valid() {
		return fmt.Errorf("APIFunction %q has invalid or unset VM %q", fn.Name, fn.VM)
	}
	if fn.Permission != "" && !domain.ValidExtensionPermission(fn.Permission) {
		return fmt.Errorf("APIFunction %q has unknown Permission %q", fn.Name, fn.Permission)
	}
	for _, extra := range fn.ExtraPermissions {
		if extra == "" || !domain.ValidExtensionPermission(extra) {
			return fmt.Errorf("APIFunction %q has unknown ExtraPermission %q", fn.Name, extra)
		}
	}
	return nil
}

// Entry documents one Lua hook, global, function, or method.
type Entry struct {
	Name        string                       `json:"name"`
	Signature   string                       `json:"signature,omitempty"`
	Summary     string                       `json:"summary"`
	VM          VMScope                      `json:"vm,omitempty"`
	Permission  domain.ExtensionPermission   `json:"permission,omitempty"`
	Permissions []domain.ExtensionPermission `json:"permissions,omitempty"`
	Effect      Effect                       `json:"effect,omitempty"`
}

// Library documents a table of functions. Name is its full Lua path, such as marasi.crypto.aes.
type Library struct {
	Name      string  `json:"name"`
	Functions []Entry `json:"functions"`
}

// Type documents an object type that the proxy passes to Lua and its methods.
type Type struct {
	Name    string  `json:"name"`
	Summary string  `json:"summary"`
	Methods []Entry `json:"methods"`
}

// APIReference documents what an extension's Lua can call.
type APIReference struct {
	// Hooks are the functions exported from hooks.lua that the proxy calls on in-scope traffic.
	Hooks []Entry `json:"hooks"`
	// Actions are the input, result and open shapes of Extension actions.
	Actions []Entry `json:"actions"`
	// Events are the Extension event names Marasi reserves.
	Events []Entry `json:"events"`
	// Globals are the non-library globals Marasi adds.
	Globals []Entry `json:"globals"`
	// Libraries are the tables under the marasi global.
	Libraries []Library `json:"libraries"`
	// Types are the object types passed to hooks or returned by functions.
	Types []Type `json:"types"`
	// Standard lists the Lua standard library names left in the sandbox.
	// The library named base holds the standard global functions.
	Standard []Library `json:"standard"`
}

// Reference returns the Lua API reference. It records what a new packaged
// extension runtime registers, so it matches the running code.
var Reference = sync.OnceValue(func() APIReference {
	ref := APIReference{Hooks: hooks, Actions: actionShapes, Events: reservedEvents}

	// Registration only stores the proxy in closures, so a nil proxy is safe
	// in a runtime that never runs Lua.
	extension := &Runtime{Data: &domain.Extension{}, regState: lua.NewState(), reference: &ref}
	registerPackagedAPI(extension, nil)

	bare := lua.NewState()
	openStandardLibraries(bare)
	ref.Standard = standardLibraries(bare, ref.Globals)

	sort.Slice(ref.Libraries, func(i, j int) bool { return ref.Libraries[i].Name < ref.Libraries[j].Name })
	sort.Slice(ref.Types, func(i, j int) bool { return ref.Types[i].Name < ref.Types[j].Name })
	return ref
})

// openStandardLibraries opens the sandboxed subset of the Lua standard library.
func openStandardLibraries(l *lua.State) {
	lua.BaseOpen(l)
	l.Pop(1)

	lua.TableOpen(l)
	l.SetGlobal("table")

	lua.MathOpen(l)
	l.SetGlobal("math")

	lua.Bit32Open(l)
	l.SetGlobal("bit32")

	for _, name := range []string{"loadfile", "dofile", "load", "require", "collectgarbage"} {
		l.PushNil()
		l.SetGlobal(name)
	}
}

// registerPackagedAPI adds Marasi's packaged Dual-VM types and libraries to the
// runtime's registration state. It exposes read-only marasi.id() and enforces
// APIFunction.Effect for readonly routes.
func registerPackagedAPI(extension *Runtime, proxy ProxyService) {
	registerJSONSentinelMetatables(extension.regLuaState())
	RegisterCustomPrint(extension)
	RegisterRequestType(extension)
	RegisterResponseType(extension)
	RegisterWebSocketMessageType(extension)
	RegisterStreamMessageType(extension)
	RegisterURLType(extension)
	RegisterHeaderType(extension)
	RegisterCookieType(extension)
	RegisterRequestBuilderType(extension)
	RegisterRegexType(extension)
	RegisterScopeType(extension)
	RegisterWaypointsType(extension)
	RegisterStateType(extension)
	RegisterSecretsType(extension, proxy)
	RegisterSettingsType(extension)
	RegisterDocumentsType(extension, proxy)
	RegisterTrafficType(extension, proxy)
	RegisterWebSocketType(extension, proxy)
	RegisterStreamsType(extension, proxy)
	RegisterLogbookType(extension, proxy)
	RegisterLaunchpadType(extension, proxy)

	registerMarasiLibrary(extension, proxy)
}

// standardLibraries lists the globals of a state that has only the standard
// libraries open, leaving out the globals Marasi replaces.
func standardLibraries(l *lua.State, replaced []Entry) []Library {
	skip := map[string]bool{}
	for _, global := range replaced {
		skip[global.Name] = true
	}
	base := Library{Name: "base"}
	var libraries []Library
	l.PushGlobalTable()
	l.PushNil()
	for l.Next(-2) {
		name, _ := l.ToString(-2)
		if l.IsTable(-1) && name != "_G" {
			library := Library{Name: name}
			l.PushNil()
			for l.Next(-2) {
				function, _ := l.ToString(-2)
				library.Functions = append(library.Functions, Entry{Name: function})
				l.Pop(1)
			}
			sortEntries(library.Functions)
			libraries = append(libraries, library)
		} else if !skip[name] {
			base.Functions = append(base.Functions, Entry{Name: name})
		}
		l.Pop(1)
	}
	l.Pop(1)
	sortEntries(base.Functions)
	sort.Slice(libraries, func(i, j int) bool { return libraries[i].Name < libraries[j].Name })
	return append([]Library{base}, libraries...)
}

// newLibrary pushes a table holding functions. When the reference is being
// built, it records the functions under path.
func (extension *Runtime) newLibrary(path string, functions []APIFunction) {
	registry := make([]lua.RegistryFunction, len(functions))
	for i, function := range functions {
		if err := ValidateAPIFunction(function); err != nil {
			panic(fmt.Sprintf("registering %s:%s: %v", path, function.Name, err))
		}
		registry[i] = lua.RegistryFunction{
			Name:     function.Name,
			Function: wrapAPIFunction(extension.regVM, path, function),
		}
	}
	lua.NewLibrary(extension.regLuaState(), registry)
	if extension.reference != nil {
		extension.reference.Libraries = append(extension.reference.Libraries, Library{Name: path, Functions: entries(functions)})
	}
}

func (extension *Runtime) recordLibraryEntry(path string, entry Entry) {
	if extension.reference == nil {
		return
	}
	for i := range extension.reference.Libraries {
		if extension.reference.Libraries[i].Name == path {
			extension.reference.Libraries[i].Functions = append(extension.reference.Libraries[i].Functions, entry)
			sortEntries(extension.reference.Libraries[i].Functions)
			return
		}
	}
	extension.reference.Libraries = append(extension.reference.Libraries, Library{Name: path, Functions: []Entry{entry}})
}

func (extension *Runtime) recordGlobal(entry Entry) {
	if extension.reference != nil {
		extension.reference.Globals = append(extension.reference.Globals, entry)
	}
}

func (extension *Runtime) recordType(name, summary string, methods []APIFunction) {
	if extension.reference != nil {
		extension.reference.Types = append(extension.reference.Types, Type{Name: name, Summary: summary, Methods: entries(methods)})
	}
}

func entries(functions []APIFunction) []Entry {
	out := make([]Entry, len(functions))
	for i, function := range functions {
		var perms []domain.ExtensionPermission
		if len(function.ExtraPermissions) > 0 {
			if function.Permission != "" {
				perms = append(perms, function.Permission)
			}
			perms = append(perms, function.ExtraPermissions...)
		}
		out[i] = Entry{
			Name:        function.Name,
			Signature:   function.Signature,
			Summary:     function.Summary,
			VM:          function.VM,
			Permission:  function.Permission,
			Permissions: perms,
			Effect:      function.Effect,
		}
	}
	sortEntries(out)
	return out
}

func sortEntries(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
}
