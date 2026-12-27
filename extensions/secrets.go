package extensions

import (
	"context"
	"fmt"

	"github.com/Shopify/go-lua"
)

// SecretProvider supplies live reads of instance-local Extension secrets keyed
// by (packageID, key). Control API handlers never expose raw secret values;
// only an Extension's own Hooks and Routes VMs can read secrets declared in
// its manifest.json.
type SecretProvider interface {
	GetExtensionSecret(ctx context.Context, packageID, key string) (value string, found bool, err error)
}

type secretsHandle struct {
	proxy ProxyService
}

// RegisterSecretsType registers the "secrets" userdata type returned by
// marasi:secrets(), exposing live local-store secret reads in both Hooks and
// Routes VMs.
func RegisterSecretsType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:      "get",
			Signature: "(key: string) -> string|nil",
			Summary:   "Reads the live value of a declared Extension secret from the instance machine's local store, returning nil if unset. Raises a permission error if key is not declared in manifest.json secrets.",
			VM:        VMBoth,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "secrets").(*secretsHandle)
				key := lua.CheckString(l, 2)
				if key == "" {
					lua.ArgumentError(l, 2, "secret key must not be empty")
					return 0
				}

				vm := vmFromLua(l)
				var packageID string
				if vm != nil && vm.active != nil {
					if !vm.active.DeclaredSecrets[key] {
						lua.Errorf(l, "%s", fmt.Sprintf("permission denied: secret %q is not declared in manifest.json", key))
						return 0
					}
					packageID = vm.active.PackageID
				} else if extension.Data != nil && extension.Data.PackageID != nil {
					packageID = *extension.Data.PackageID
				}

				if packageID == "" {
					lua.Errorf(l, "secrets:get: extension has no package_id")
					return 0
				}

				provider, ok := handle.proxy.(SecretProvider)
				if !ok || provider == nil {
					l.PushNil()
					return 1
				}

				val, found, err := provider.GetExtensionSecret(extension.currentContext(l), packageID, key)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("secrets:get %q: %s", key, err.Error()))
					return 0
				}
				if !found {
					l.PushNil()
					return 1
				}
				l.PushString(val)
				return 1
			},
		},
	}

	RegisterType(extension, "secrets", "Live read-only access to Extension secrets declared in manifest.json, from marasi:secrets().", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "secrets").(*secretsHandle)
		l.PushString("ExtensionSecrets")
		return 1
	})
}
