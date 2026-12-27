package extensions

import (
	"encoding/json"
	"errors"
	"maps"
	"sync"

	"github.com/Shopify/go-lua"
)

// ServiceGUIType is marasi.gui.type in a service instance.
const ServiceGUIType = "marasi-service"

// ToastTarget is the marasi.gui:render target that shows a toast. A toast is
// shown once, so it is not kept as what the extension last drew.
const ToastTarget = "toast"

// guiMemory is what an extension last drew: the schema per render target and
// the value per UI state key. A client that joins later draws it rather than
// an empty page until the extension draws again.
type guiMemory struct {
	mu      sync.Mutex
	renders map[string]any
	state   map[string]any
}

// KeepRender records schema as what the extension last drew at target. A
// toast is not kept.
func (extension *Runtime) KeepRender(target string, schema any) {
	if target == ToastTarget {
		return
	}
	extension.gui.mu.Lock()
	defer extension.gui.mu.Unlock()
	if extension.gui.renders == nil {
		extension.gui.renders = make(map[string]any)
	}
	extension.gui.renders[target] = schema
}

// KeepUpdate records value as the extension's last UI state for key.
func (extension *Runtime) KeepUpdate(key string, value any) {
	extension.gui.mu.Lock()
	defer extension.gui.mu.Unlock()
	if extension.gui.state == nil {
		extension.gui.state = make(map[string]any)
	}
	extension.gui.state[key] = value
}

// GUISnapshot returns the kept renders by target and state by key. Neither
// map is nil.
func (extension *Runtime) GUISnapshot() (renders, state map[string]any) {
	extension.gui.mu.Lock()
	defer extension.gui.mu.Unlock()
	renders, state = maps.Clone(extension.gui.renders), maps.Clone(extension.gui.state)
	if renders == nil {
		renders = map[string]any{}
	}
	if state == nil {
		state = map[string]any{}
	}
	return renders, state
}

// ForgetGUI drops what the extension last drew.
func (extension *Runtime) ForgetGUI() {
	extension.gui.mu.Lock()
	defer extension.gui.mu.Unlock()
	extension.gui.renders, extension.gui.state = nil, nil
}

// GUI receives an extension's marasi.gui calls on behalf of the embedder that
// draws the extension's UI.
type GUI struct {
	// Type is marasi.gui.type, which tells Lua which embedder it runs in.
	Type string
	// Render receives marasi.gui:render(target, schema).
	Render func(target string, schema any)
	// Update receives marasi.gui:update(key, value).
	Update func(key string, value any)
}

// WithGUI returns an option that registers marasi.gui. It is an option rather
// than part of registerAPI because each embedder registers its own, and two
// would collide.
func WithGUI(gui GUI) func(*Runtime) error {
	return func(extension *Runtime) error {
		l := extension.LuaState
		if l == nil {
			// Packaged Dual-VM extensions do not expose legacy marasi.gui.
			return nil
		}
		l.Global("marasi")
		defer l.Pop(1)
		if !l.IsTable(-1) {
			return errors.New("registering gui: the marasi global is missing")
		}
		l.Field(-1, "gui")
		registered := !l.IsNil(-1)
		l.Pop(1)
		if registered {
			return errors.New("extension already has a gui library")
		}

		extension.newLibrary("marasi.gui", guiLibrary(gui))
		l.PushString(gui.Type)
		l.SetField(-2, "type")
		l.SetField(-2, "gui")
		return nil
	}
}

// checkDrawable raises an argument error for a value JSON cannot hold, such as
// 0/0. Clients read what an extension drew as JSON, so keeping one such value
// would lose them all of it.
func checkDrawable(l *lua.State, index int, value any) {
	if _, err := json.Marshal(value); err != nil {
		lua.ArgumentError(l, index, err.Error())
	}
}

func guiLibrary(gui GUI) []APIFunction {
	return []APIFunction{
		{Name: "render", Signature: "(target: string, schema: table)", Summary: "Sends schema for the client to draw at target. \"toast\" shows a toast; any other target, such as \"menu\", \"main\" or \"panel\", replaces what this extension last drew there. marasi.gui.type is \"" + ServiceGUIType + "\" in a service instance, which announces the call as extension.gui.rendered on /events.", VM: VMRoutes, Effect: EffectEmit, Function: func(l *lua.State) int {
			target := lua.CheckString(l, 2)
			lua.CheckType(l, 3, lua.TypeTable)
			schema := ParseTable(l, 3, GoValue)
			checkDrawable(l, 3, schema)
			gui.Render(target, schema)
			return 0
		}},
		{Name: "update", Signature: "(key: string, value: any)", Summary: "Sends a new value for key in this extension's UI state. A service instance announces the call as extension.gui.updated on /events.", VM: VMRoutes, Effect: EffectEmit, Function: func(l *lua.State) int {
			key := lua.CheckString(l, 2)
			value := GoValue(l, 3)
			checkDrawable(l, 3, value)
			gui.Update(key, value)
			return 0
		}},
	}
}
