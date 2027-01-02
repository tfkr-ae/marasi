package extensions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
)

// registerMarasiLibrary registers the read-only `marasi` global library and its
// sub-libraries into the packaged Lua VM state.
func registerMarasiLibrary(extension *Runtime, proxy ProxyService) {
	l := extension.regLuaState()
	funcs := []APIFunction{
		{Name: "id", Signature: "() -> string", Summary: "Returns this rig installation's Go-bound UUID as a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			id := extension.currentInstallationID(l)
			l.PushString(id.String())
			return 1
		}},
		{Name: "state", Signature: "() -> state", Summary: "Returns the Go-owned ephemeral key-value state shared between this rig's Hooks VM and Routes VM.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			st := extension.currentState(l)
			l.PushUserData(st)
			lua.SetMetaTableNamed(l, "state")
			return 1
		}},
		{Name: "secrets", Signature: "() -> secrets", Summary: "Returns the live read-only handle for reading Rig secrets declared in manifest.json.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&secretsHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "secrets")
			return 1
		}},
		{Name: "settings", Signature: "() -> settings", Summary: "Returns the read-only handle for reading Rig settings declared in manifest.json.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&settingsHandle{})
			lua.SetMetaTableNamed(l, "settings")
			return 1
		}},
		{Name: "documents", Signature: "() -> documents", Summary: "Returns this rig's owner-scoped Project Document Store handle (Routes VM only).", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&documentsHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "documents")
			return 1
		}},
		{Name: "traffic", Signature: "() -> traffic", Summary: "Returns the Routes-VM-only handle for querying stored traffic and updating annotations.", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&trafficHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "traffic")
			return 1
		}},
		{Name: "websocket", Signature: "() -> websocket", Summary: "Returns the Routes-VM-only handle for reading stored WebSocket connections and messages.", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&webSocketHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "websocket")
			return 1
		}},
		{Name: "streams", Signature: "() -> streams", Summary: "Returns the Routes-VM-only handle for reading stored stream messages of streamed pairs.", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&streamsHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "streams")
			return 1
		}},
		{Name: "logbook", Signature: "() -> logbook", Summary: "Returns the Routes-VM-only handle for reading and managing test cases and findings.", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&logbookHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "logbook")
			return 1
		}},
		{Name: "launchpad", Signature: "() -> launchpad", Summary: "Returns the Routes-VM-only handle for reading, organizing, and launching from Launchpads.", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&launchpadHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "launchpad")
			return 1
		}},
		{Name: "emit", Signature: "(event: string, payload?: any)", Summary: "Emits a live-only rig event with an optional JSON-compatible payload (capped at 64 KiB encoded). The event names notify and badge are reserved and validate their payloads; see marasi rig api events.", VM: VMBoth, Effect: EffectEmit, Function: func(l *lua.State) int {
			base := 1
			if isMarasiSelf(l, 1) {
				base = 2
			}
			eventName := lua.CheckString(l, base)
			if eventName == "" {
				lua.ArgumentError(l, base, "event name must not be empty")
				return 0
			}
			var payload any
			if !l.IsNoneOrNil(base + 1) {
				var err error
				payload, err = luaToJSONValue(l, base+1, true)
				if err != nil {
					lua.ArgumentError(l, base+1, err.Error())
					return 0
				}
			}
			encoded, err := marshalJSONNoEscape(payload)
			if err != nil {
				lua.ArgumentError(l, base+1, err.Error())
				return 0
			}
			if len(encoded) > MaxExtensionEmitBytes {
				lua.ArgumentError(l, base+1, fmt.Sprintf("payload exceeds maximum size of %d bytes", MaxExtensionEmitBytes))
				return 0
			}
			switch eventName {
			case domain.ExtensionEventNotify:
				notification := domain.ParseExtensionActionResult(encoded)
				if notification.Message == "" {
					lua.ArgumentError(l, base+1, "notify needs a message")
					return 0
				}
				payload = notification
			case domain.ExtensionEventBadge:
				badgeRaw := encoded
				// An empty Lua table {} converts to JSON [] via luaToJSONValue;
				// treat it as an empty badge object {} so marasi:emit("badge", {}) clears.
				if !l.IsNoneOrNil(base+1) && l.IsTable(base+1) && bytes.Equal(encoded, []byte("[]")) {
					badgeRaw = []byte("{}")
				}
				badge, err := domain.ParseExtensionBadge(badgeRaw)
				if err != nil {
					lua.ArgumentError(l, base+1, err.Error())
					return 0
				}
				payload = badge
			}
			if onEmit := extension.emitHandler(); onEmit != nil {
				if err := onEmit(eventName, payload); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("emitting event %q: %s", eventName, err.Error()))
					return 0
				}
			}
			return 0
		}},
		{Name: "dispatch", Signature: "(route_name: string, payload?: any) -> boolean", Summary: "Asynchronously dispatches a JSON-compatible payload (capped at 256 KiB encoded, defaults to {}) from hooks.lua (or its send_async callbacks) to a named route in routes.lua without blocking proxied traffic. Uses a bounded per-rig queue (64 items); returns true if queued, or false and logs a warning on overflow (drop-newest).", VM: VMHooks, Effect: EffectEmit, Function: func(l *lua.State) int {
			base := 1
			if isMarasiSelf(l, 1) {
				base = 2
			}
			routeName := lua.CheckString(l, base)
			if routeName == "" {
				lua.ArgumentError(l, base, "route name must not be empty")
				return 0
			}
			vm := vmFromLua(l)
			if vm == nil || vm.gen == nil || vm.gen.routesVM == nil {
				lua.ArgumentError(l, base, fmt.Sprintf("unknown route %q", routeName))
				return 0
			}
			if _, ok := vm.gen.routesMeta[routeName]; !ok {
				lua.ArgumentError(l, base, fmt.Sprintf("unknown route %q", routeName))
				return 0
			}
			var payload any = map[string]any{}
			if !l.IsNoneOrNil(base + 1) {
				val, err := luaToJSONValue(l, base+1, true)
				if err != nil {
					lua.ArgumentError(l, base+1, err.Error())
					return 0
				}
				encoded, err := marshalJSONNoEscape(val)
				if err != nil {
					lua.ArgumentError(l, base+1, err.Error())
					return 0
				}
				if len(encoded) > MaxExtensionDispatchBytes {
					lua.ArgumentError(l, base+1, fmt.Sprintf("payload exceeds maximum size of %d bytes", MaxExtensionDispatchBytes))
					return 0
				}
				var decoded any
				if err := json.Unmarshal(encoded, &decoded); err != nil {
					lua.ArgumentError(l, base+1, err.Error())
					return 0
				}
				payload = decoded
			}
			enqueued, overflow := extension.enqueueDispatch(vm.gen, routeName, payload, extension.currentSenderChain(l))
			if overflow {
				extension.RecordLog(ExtensionLog{
					Time:   time.Now().UTC(),
					Level:  ExtensionLogLevelWarn,
					Source: ExtensionLogSourceHook,
					Text:   fmt.Sprintf("marasi:dispatch(%q) dropped: dispatch queue full (limit %d)", routeName, MaxExtensionDispatchQueueDepth),
				})
			}
			l.PushBoolean(enqueued)
			return 1
		}},
		{Name: "empty_object", Signature: "() -> any", Summary: "Returns a sentinel value that serializes to JSON {} (since an empty Lua table {} serializes to []).", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			pushEmptyObjectSentinel(l)
			return 1
		}},
		{Name: "bytes", Signature: "(data: string) -> any", Summary: "Wraps raw bytes as a JSON sentinel that encodes to a standard base64 string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			argIdx := 1
			if isMarasiSelf(l, 1) {
				argIdx = 2
			}
			raw := lua.CheckString(l, argIdx)
			pushBytesSentinel(l, []byte(raw))
			return 1
		}},
		{Name: "error", Signature: "(code: string, message: string, status?: integer)", Summary: "Aborts the current rig route with a structured {error, message} HTTP refusal. status defaults to 400 and must be in 400..599 excluding 401.", VM: VMRoutes, Effect: EffectPure, Function: func(l *lua.State) int {
			base := 1
			if isMarasiSelf(l, 1) {
				base = 2
			}
			code := lua.CheckString(l, base)
			if code == "" {
				lua.ArgumentError(l, base, "error code must not be empty")
				return 0
			}
			message := lua.CheckString(l, base+1)
			status := 400
			if !l.IsNoneOrNil(base + 2) {
				status = lua.CheckInteger(l, base+2)
			}
			if status < 400 || status > 599 || status == 401 {
				lua.ArgumentError(l, base+2, "status must be between 400 and 599 and must not be 401")
				return 0
			}
			routeErr := &RouteError{Code: code, Message: message, Status: status}
			marker := fmt.Sprintf("[marasi.error:%d]", atomic.AddUint64(&routeErrorSeq, 1))
			if vm := vmFromLua(l); vm != nil && vm.active != nil {
				vm.active.routeErr = routeErr
				vm.active.routeErrMarker = marker
			}
			l.PushString(fmt.Sprintf("%s %s", marker, routeErr.Error()))
			l.Error()
			return 0
		}},
		{Name: "log", Signature: "(message: string, level?: string)", Summary: "Writes a message to the proxy's log. level is \"INFO\" (the default), \"WARN\", or \"ERROR\".", VM: VMBoth, Effect: EffectLog, Function: func(l *lua.State) int {
			message := lua.CheckString(l, 2)
			level := lua.OptString(l, 3, "INFO")
			if extension.isWorkshopRuntime() {
				logLevel := ExtensionLogLevelInfo
				switch level {
				case "WARN":
					logLevel = ExtensionLogLevelWarn
				case "ERROR", "FATAL":
					logLevel = ExtensionLogLevelError
				}
				extension.RecordLog(ExtensionLog{
					Level:  logLevel,
					Source: ExtensionLogSourcePrint,
					Text:   message,
				})
			}
			if proxy == nil {
				return 0
			}
			if extID := extension.currentInstallationID(l); extID != uuid.Nil && !extension.isWorkshopRuntime() {
				err := proxy.WriteLog(level, message, core.LogWithExtensionID(extID))
				if err != nil {
					lua.Errorf(l, "writing log : %s", err.Error())
					return 0
				}
			} else {
				err := proxy.WriteLog(level, message)
				if err != nil {
					lua.Errorf(l, "writing log : %s", err.Error())
					return 0
				}
			}
			return 0
		}},
		{Name: "scope", Signature: "() -> scope", Summary: "Returns the proxy's current scope.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			scope, err := proxy.GetScope()
			if err != nil {
				lua.Errorf(l, "getting scope : %s", err.Error())
				return 0
			}
			l.PushUserData(scope)
			lua.SetMetaTableNamed(l, "scope")
			return 1
		}},
		{Name: "waypoints", Signature: "() -> waypoints", Summary: "Returns the open project's hosts-style waypoints handle.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushUserData(&waypointsHandle{proxy: proxy})
			lua.SetMetaTableNamed(l, "waypoints")
			return 1
		}},
		{Name: "request_builder", Signature: "(request?: req) -> RequestBuilder", Summary: "Creates a new request builder, optionally cloned from an in-flight request.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectNetwork, Function: newRequestBuilderLua(proxy)},
	}

	extension.newLibrary("marasi", funcs)
	pushNullSentinel(l)
	l.SetField(-2, "null")
	extension.recordLibraryEntry("marasi", Entry{
		Name:    "null",
		Summary: "Sentinel value that serializes to JSON null inside tables or return values.",
		VM:      VMBoth,
		Effect:  EffectPure,
	})
	l.SetGlobal("marasi")

	registerEncodingLibrary(extension)
	registerCryptoLibrary(extension)
	registerUtilsLibrary(extension)
	registerStringsLibrary(extension)
	registerRegexLibrary(extension)
	registerRandomLibrary(extension)

	// Wrap the global marasi table in a read-only proxy so Lua cannot
	// overwrite marasi.id or inject/replace host functions.
	wrapMarasiReadOnlyProxy(l)
}

// wrapMarasiReadOnlyProxy wraps the current global `marasi` table in a
// read-only proxy metatable backed by `marasi_backing_table` in the registry.
func wrapMarasiReadOnlyProxy(l *lua.State) {
	l.Global("marasi")
	backingKey := "marasi_backing_table"
	l.PushValue(-1)
	l.SetField(lua.RegistryIndex, backingKey)

	l.NewTable() // proxy table
	l.NewTable() // metatable
	l.PushValue(-3)
	l.SetField(-2, "__index")
	l.PushGoFunction(func(l *lua.State) int {
		lua.Errorf(l, "marasi table is read-only")
		return 0
	})
	l.SetField(-2, "__newindex")
	l.PushGoFunction(func(l *lua.State) int {
		l.Global("next")
		l.Field(lua.RegistryIndex, backingKey)
		l.PushNil()
		return 3
	})
	l.SetField(-2, "__pairs")
	l.PushBoolean(false)
	l.SetField(-2, "__metatable")
	l.SetMetaTable(-2)
	l.SetGlobal("marasi")
	l.Pop(1) // pop backing table
}

func newRequestBuilderLua(proxy ProxyService) lua.Function {
	return func(l *lua.State) int {
		client, err := proxy.GetClient()
		if err != nil {
			lua.Errorf(l, "getting marasi client : %s", err.Error())
			return 0
		}
		builder := NewRequestBuilder(client)
		if !l.IsNoneOrNil(2) {
			hookReq, ok := tryRequestHandle(l, 2)
			if !ok {
				lua.ArgumentError(l, 2, "expected request object")
				return 0
			}
			req := hookReq.Request
			builder.method = req.Method

			if req.URL != nil {
				u := *req.URL
				builder.url = &u
			} else {
				builder.url = &url.URL{}
			}

			for name, values := range req.Header {
				if strings.EqualFold(name, "Accept-Encoding") {
					continue
				}
				builder.headers[name] = slices.Clone(values)
			}

			builder.takeCookies()

			if req.Body != nil {
				bodyBytes, err := io.ReadAll(req.Body)
				if err != nil {
					lua.Errorf(l, "reading request body : %s", err.Error())
					return 0
				}
				builder.body = string(bodyBytes)
				req.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
			}
		}

		l.PushUserData(builder)
		lua.SetMetaTableNamed(l, "RequestBuilder")
		return 1
	}
}
