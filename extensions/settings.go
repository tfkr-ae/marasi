package extensions

import (
	"errors"
	"fmt"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

type settingsHandle struct{}

// SetSavedSettings replaces the saved Extension setting values that
// marasi:settings():get reads, starting with the next read. The loaded package
// decides which of them are declared and valid. The caller must not change
// saved afterwards.
func (extension *Runtime) SetSavedSettings(saved map[string]any) {
	extension.savedSettings.Store(&saved)
}

// currentSetting returns the value of the setting that vm's package declares
// under key.
func (extension *Runtime) currentSetting(vm *vmInstance, key string) (any, bool) {
	if vm == nil || vm.gen == nil {
		return nil, false
	}
	setting, ok := vm.gen.settings.Lookup(key)
	if !ok {
		return nil, false
	}
	if saved := extension.savedSettings.Load(); saved != nil {
		if value, ok := (*saved)[key]; ok && setting.CheckValue(value) == nil {
			return value, true
		}
	}
	return setting.Default, true
}

// RegisterSettingsType registers the "settings" userdata type returned by
// marasi:settings(). It has no write method: only the researcher sets a value
// (docs/adr/2026-12-28-extension-settings-are-declared-and-read-only-from-lua.md).
func RegisterSettingsType(extension *Runtime) {
	methods := []APIFunction{
		{
			Name:      "get",
			Signature: "(key: string) -> string|number|boolean",
			Summary:   "Returns the value the researcher saved for a setting declared in manifest.json, or its default. A change applies on the next read. Raises an error if key is not declared.",
			VM:        VMBoth,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				lua.CheckUserData(l, 1, "settings")
				key := lua.CheckString(l, 2)
				value, ok := extension.currentSetting(vmFromLua(l), key)
				if !ok {
					lua.Errorf(l, "%s", fmt.Sprintf("setting %q is not declared in manifest.json", key))
					return 0
				}
				pushJSONValue(l, value)
				return 1
			},
		},
	}

	RegisterType(extension, "settings", "Read-only access to Extension settings declared in manifest.json, from marasi:settings().", methods, func(l *lua.State) int {
		lua.CheckUserData(l, 1, "settings")
		l.PushString("ExtensionSettings")
		return 1
	})
}

// refuseSettingsKind raises an error if kind is the one that holds Extension
// settings.
func refuseSettingsKind(l *lua.State, kind string) {
	if kind == domain.ExtensionSettingsDocumentKind {
		lua.Errorf(l, "only the researcher can change extension settings")
	}
}

// refuseSettingsDocument raises an error if owner's document id holds its
// Extension settings. A document's kind never changes, so the answer cannot go
// stale before the write that follows, which reports a missing document.
func refuseSettingsDocument(l *lua.State, extension *Runtime, repo domain.DocumentRepository, owner domain.DocumentOwner, id uuid.UUID) {
	doc, err := repo.GetDocumentContext(extension.currentContext(l), owner, id)
	if err != nil && !errors.Is(err, domain.ErrDocumentNotFound) {
		lua.Errorf(l, "%s", fmt.Sprintf("checking document %s: %s", id, err.Error()))
	}
	refuseSettingsKind(l, doc.Kind)
}
