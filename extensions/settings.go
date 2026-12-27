package extensions

import (
	"fmt"

	"github.com/Shopify/go-lua"
	"github.com/Shopify/goluago/util"
	"github.com/google/uuid"
)

func registerSettingsLibrary(extension *Runtime, proxy ProxyService) {
	l := extension.regLuaState()
	l.Global("marasi")

	extension.newLibrary("marasi.settings", settingsLibrary(extension, proxy))

	l.SetField(-2, "settings")

	l.Pop(1)
}

// settingsLibrary returns a list of Lua functions for managing extension
// settings. These functions are available under the `marasi.settings` table
// in Lua scripts.
func settingsLibrary(extension *Runtime, proxy ProxyService) []APIFunction {
	return []APIFunction{
		{Name: "get", Signature: "() -> table", Summary: "Returns the settings for the current extension.", VM: VMRoutes, Effect: EffectRead, Function: func(l *lua.State) int {
			repo, err := proxy.GetExtensionRepo()
			if err != nil {
				lua.Errorf(l, "getting extension repo: %s", err.Error())
				return 0
			}

			extID := extension.currentInstallationID(l)
			if extID == uuid.Nil {
				lua.Errorf(l, "extension ID is nil")
				return 0
			}

			settings, err := repo.GetExtensionSettingsByUUID(extID)
			if err != nil {
				lua.Errorf(l, "getting extension %s settings: %s", extID.String(), err.Error())
				return 0
			}

			util.DeepPush(l, settings)
			return 1
		}},
		{Name: "set", Signature: "(settings: table) -> boolean", Summary: "Updates the settings for the current extension.", VM: VMRoutes, Effect: EffectWrite, Function: func(l *lua.State) int {
			// util.PullTable cannot handle mixed keys
			val := GoValue(l, 2)

			// empty tables in lua are cast as []any, need to convert this to map
			settingsMap := asMap(val)
			if settingsMap == nil {
				lua.Errorf(l, "getting table(map) got: %s", fmt.Sprintf("%T", val))
				return 0
			}

			repo, err := proxy.GetExtensionRepo()
			if err != nil {
				lua.Errorf(l, "getting extension repo: %s", err.Error())
				return 0
			}

			extID := extension.currentInstallationID(l)
			if extID == uuid.Nil {
				lua.Errorf(l, "extension ID is nil")
				return 0
			}

			err = repo.SetExtensionSettingsByUUID(extID, settingsMap)
			if err != nil {
				lua.Errorf(l, "updating settings for extension %s: %s", extID.String(), err.Error())
				return 0
			}

			l.PushBoolean(true)
			return 1
		}},
	}
}
