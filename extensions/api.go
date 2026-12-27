package extensions

import (
	"fmt"
	"sort"
	"sync"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/domain"
)

// Hook names are the global functions the proxy calls in an extension's Lua.
const (
	hookStartup                   = "startup"
	hookProcessRequest            = "processRequest"
	hookProcessResponse           = "processResponse"
	hookProcessWebSocketMessage   = "processWebSocketMessage"
	hookProcessStreamMessage      = "processStreamMessage"
	hookInterceptRequest          = "interceptRequest"
	hookInterceptResponse         = "interceptResponse"
	hookInterceptWebSocketMessage = "interceptWebSocketMessage"
	hookInterceptStreamMessage    = "interceptStreamMessage"
)

// hooks documents every hook constant above. Hooks are looked up by name, so
// they are the one part of the reference that is not recorded at registration.
var hooks = []Entry{
	{Name: hookStartup, Signature: "()", Summary: "Called once after the extension's source runs. An error stops the extension from loading."},
	{Name: hookProcessRequest, Signature: "(request: req)", Summary: "Called for each in-scope request before it is sent upstream. Change the request in place, or call request:drop() or request:skip(). An out-of-scope request never reaches it. Not called in checkpoint."},
	{Name: hookProcessResponse, Signature: "(response: res)", Summary: "Called for each response to an in-scope request before it reaches the client. Change the response in place, or call response:drop() or response:skip(). Not called in checkpoint."},
	{Name: hookProcessWebSocketMessage, Signature: "(message: wsmsg)", Summary: "Called for each WebSocket message in either direction. Change the message in place, or call message:drop() or message:skip(). Called in enabled extensions other than checkpoint."},
	{Name: hookProcessStreamMessage, Signature: "(message: streammsg)", Summary: "Called for each stream message of a streamed pair, such as each gRPC message, in either direction, before it is forwarded. Change the message in place, or call message:drop() or message:skip(). On a direction whose head declares a length, a change to the length is ignored. Called in enabled extensions other than checkpoint."},
	{Name: hookInterceptRequest, Signature: "(request: req) -> boolean", Summary: "Called only in checkpoint. Return true to hold the request for review."},
	{Name: hookInterceptResponse, Signature: "(response: res) -> boolean", Summary: "Called only in checkpoint. Return true to hold the response for review."},
	{Name: hookInterceptWebSocketMessage, Signature: "(message: wsmsg) -> boolean", Summary: "Called only in checkpoint. Return true to hold the WebSocket message for review."},
	{Name: hookInterceptStreamMessage, Signature: "(message: streammsg) -> boolean", Summary: "Called only in checkpoint, after processStreamMessage, for each stream message of a streamed pair. Return true to hold the message for review; nothing more is read from its sender while it is held."},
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
	// Hooks are the global functions the proxy calls when an extension defines them.
	Hooks []Entry `json:"hooks"`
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

// Reference returns the Lua API reference. It records what a new extension
// runtime registers, so it matches the running code.
var Reference = sync.OnceValue(func() APIReference {
	ref := APIReference{Hooks: hooks}

	// Registration only stores the proxy in closures, so a nil proxy is safe
	// in a runtime that never runs Lua.
	extension := &Runtime{Data: &domain.Extension{}, LuaState: lua.NewState(), reference: &ref}
	registerAPI(extension, nil)
	// A service instance adds marasi.gui as an option, so record it the same way.
	_ = WithGUI(GUI{Type: ServiceGUIType})(extension)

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

// registerAPI adds Marasi's globals, types, and libraries to a legacy extension's state.
func registerAPI(extension *Runtime, proxy ProxyService) {
	l := extension.regLuaState()
	l.PushString(extension.Data.ID.String())
	l.SetGlobal("extension_id")
	extension.recordGlobal(Entry{Name: "extension_id", Summary: "This extension's UUID, as a string."})

	registerCommonAPI(extension, proxy, false)
}

// registerPackagedAPI adds Marasi's packaged Dual-VM types and libraries to vm's
// state. It omits the mutable extension_id global and marasi:config(), exposes
// read-only marasi.id(), and enforces APIFunction.Effect for readonly routes.
func registerPackagedAPI(extension *Runtime, _ *vmInstance, proxy ProxyService) {
	registerCommonAPI(extension, proxy, true)
}

func registerCommonAPI(extension *Runtime, proxy ProxyService, packaged bool) {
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
	RegisterStateType(extension)
	RegisterSecretsType(extension, proxy)
	RegisterDocumentsType(extension, proxy)
	RegisterTrafficType(extension, proxy)
	RegisterLogbookType(extension, proxy)
	RegisterLaunchpadType(extension, proxy)

	registerMarasiLibrary(extension, proxy, packaged)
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
