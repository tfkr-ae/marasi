package extensions

import (
	"net/http"
	"net/url"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
)

func registerUtilsLibrary(extension *Runtime) {
	l := extension.regLuaState()
	l.Global("marasi")

	extension.newLibrary("marasi.utils", utilsLibrary(extension))

	l.SetField(-2, "utils")
	l.Pop(1)
}

func registerPureUtilsLibrary(extension *Runtime) {
	l := extension.regLuaState()
	l.Global("marasi")

	extension.newLibrary("marasi.utils", pureUtilsLibrary())

	l.SetField(-2, "utils")
	l.Pop(1)
}

// pureUtilsLibrary returns the stateless subset of marasi.utils exposed to
// Checkpoint's isolated predicate VM (explicitly excluding sleep).
func pureUtilsLibrary() []APIFunction {
	return []APIFunction{
		{Name: "uuid", Signature: "() -> string", Summary: "Generates a new UUIDv7 and returns it as a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			id, err := uuid.NewV7()
			if err != nil {
				lua.Errorf(l, "generating uuid: %s", err.Error())
				return 0
			}
			l.PushString(id.String())
			return 1
		}},
		{Name: "timestamp", Signature: "() -> number", Summary: "Returns the current time as a Unix timestamp in milliseconds.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			l.PushNumber(float64(time.Now().UnixMilli()))
			return 1
		}},
		{Name: "cookie", Signature: "(name: string, value: string) -> cookie", Summary: "Creates a new cookie object.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			name := lua.CheckString(l, 2)
			value := lua.CheckString(l, 3)

			cookie := &http.Cookie{
				Name:  name,
				Value: value,
				Path:  "/",
			}

			l.PushUserData(cookie)
			lua.SetMetaTableNamed(l, "cookie")
			return 1
		}},
		{Name: "url", Signature: "(url: string) -> url", Summary: "Creates a new URL object from a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			parsed, err := url.Parse(inputString)

			if err != nil {
				lua.Errorf(l, "parsing URL: %s", err.Error())
				return 0
			}

			l.PushUserData(parsed)
			lua.SetMetaTableNamed(l, "url")
			return 1
		}},
	}
}

// utilsLibrary returns a list of Lua functions that provide utility
// functionalities. These functions are available under the `marasi.utils`
// table in Lua scripts.
func utilsLibrary(extension *Runtime) []APIFunction {
	return append(pureUtilsLibrary(), APIFunction{
		Name:      "sleep",
		Signature: "(milliseconds: integer, limit?: integer)",
		Summary:   "Pauses for a given number of milliseconds. Returns at once if milliseconds is not below limit, which defaults to 60000.",
		VM:        VMRoutes,
		Effect:    EffectPure,
		Function: func(l *lua.State) int {
			milliseconds := lua.CheckInteger(l, 2)
			limit := lua.OptInteger(l, 3, 60000)

			if milliseconds < limit {
				ctx := extension.currentContext(l)
				timer := time.NewTimer(time.Duration(milliseconds) * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					lua.Errorf(l, "extension execution: %s", ctx.Err().Error())
				}
			}
			return 0
		},
	})
}
