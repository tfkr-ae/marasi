package extensions

import (
	"bytes"
	"io"
	"net/url"
	"slices"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
)

// registerMarasiLibrary registers the `marasi` global library and its sub-libraries
// into the Lua state. This is the main entry point for exposing the proxy's
// functionality to Lua scripts.
func registerMarasiLibrary(extension *Runtime, proxy ProxyService) {
	l := extension.LuaState
	funcs := []APIFunction{
		{Name: "log", Signature: "(message: string, level?: string)", Summary: "Writes a message to the proxy's log. level is \"INFO\" (the default), \"WARN\", or \"ERROR\".", VM: VMBoth, Effect: EffectLog, Function: func(l *lua.State) int {
			message := lua.CheckString(l, 2)
			level := lua.OptString(l, 3, "INFO")
			if extID := GetExtensionID(l); extID != uuid.Nil {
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
		{Name: "config", Signature: "() -> string", Summary: "Returns the path to the proxy's configuration directory.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			config, err := proxy.GetConfigDir()
			if err != nil {
				l.PushString("")
				return 1
			}
			l.PushString(config)
			return 1
		}},
		{Name: "scope", Signature: "() -> scope", Summary: "Returns the proxy's current scope.", VM: VMBoth, Permission: domain.PermissionScopeRead, Effect: EffectRead, Function: func(l *lua.State) int {
			scope, err := proxy.GetScope()
			if err != nil {
				lua.Errorf(l, "getting scope : %s", err.Error())
				return 0
			}
			l.PushUserData(scope)
			lua.SetMetaTableNamed(l, "scope")
			return 1
		}},
		{Name: "builder", Signature: "(request?: req) -> RequestBuilder", Summary: "Creates a new request builder.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
			nargs := l.Top()
			client, err := proxy.GetClient()

			if err == nil {
				builder := NewRequestBuilder(client)

				if nargs >= 2 {
					if hookReq, ok := l.ToUserData(2).(*Request); ok {
						req := hookReq.Request
						builder.method = req.Method

						if req.URL != nil {
							u := *req.URL
							builder.url = &u
						} else {
							builder.url = &url.URL{}
						}

						for name, values := range req.Header {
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
					} else {
						lua.ArgumentError(l, 2, "expected request object")
						return 0
					}
				}

				l.PushUserData(builder)
				lua.SetMetaTableNamed(l, "RequestBuilder")
				return 1
			}
			lua.Errorf(l, "getting marasi client : %s", err.Error())
			return 0
		}},
	}

	extension.newLibrary("marasi", funcs)
	l.SetGlobal("marasi")

	registerSettingsLibrary(extension, proxy)
	registerEncodingLibrary(extension)
	registerCryptoLibrary(extension)
	registerUtilsLibrary(extension)
	registerStringsLibrary(extension)
	registerRegexLibrary(extension)
	registerRandomLibrary(extension)
	registerRepoLibrary(extension, proxy)
}
