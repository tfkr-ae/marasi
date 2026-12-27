package extensions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestRuntimeZeroVMInvariant(t *testing.T) {
	t.Parallel()

	t.Run("should have no VM before load and refuse route calls without panicking", func(t *testing.T) {
		pkgID := "tfkr/unloaded"
		rt := &Runtime{Data: &domain.Extension{ID: uuid.Must(uuid.NewV7()), PackageID: &pkgID, Name: "unloaded", Enabled: true}}
		if rt.HasVM() || rt.VMCount() != 0 {
			t.Fatalf("\nwanted:\n0 VMs before load\ngot:\nHasVM=%v VMCount=%d", rt.HasVM(), rt.VMCount())
		}
		if rt.HasRoute("ping") {
			t.Fatal("\nwanted:\nHasRoute false when unloaded\ngot:\ntrue")
		}
		if _, err := rt.CallRoute(context.Background(), "ping", nil); !errors.Is(err, ErrRouteNotFound) {
			t.Fatalf("\nwanted:\nErrRouteNotFound\ngot:\n%v", err)
		}
	})

	t.Run("should leave zero VM when PreparePackage fails", func(t *testing.T) {
		pkgID := "tfkr/broken"
		bad := `this is not lua`
		rt := &Runtime{Data: &domain.Extension{ID: uuid.Must(uuid.NewV7()), PackageID: &pkgID, Name: "broken", Enabled: true}}
		rt.SetParentExecutionContext(context.Background())
		if err := rt.PreparePackage(context.Background(), &mockProxyService{}, nil, PackageSpec{
			PackageID: pkgID,
			RoutesLua: &bad,
			Index:     &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{}, Routes: map[string]domain.ExtensionIndexRoute{}},
		}); err == nil {
			t.Fatal("\nwanted:\nsyntax error\ngot:\nnil")
		}
		if rt.HasVM() || rt.VMCount() != 0 {
			t.Fatalf("\nwanted:\n0 VMs after failed PreparePackage\ngot:\nHasVM=%v VMCount=%d", rt.HasVM(), rt.VMCount())
		}
	})

	t.Run("should tear down VM immediately on UnloadVM and allow clean reload after parent context reset", func(t *testing.T) {
		parent := context.Background()
		pkgID := "tfkr/reloadable"
		spinSrc := `return { spin = function() while true do end end }`
		rt := &Runtime{Data: &domain.Extension{ID: uuid.Must(uuid.NewV7()), PackageID: &pkgID, Name: "reloadable", Enabled: true}}
		rt.SetParentExecutionContext(parent)

		if err := rt.PreparePackage(context.Background(), &mockProxyService{}, nil, PackageSpec{
			PackageID: pkgID,
			RoutesLua: &spinSrc,
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"spin": {}},
			},
		}); err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}
		if !rt.HasVM() {
			t.Fatal("\nwanted:\nHasVM() == true\ngot:\nfalse")
		}

		// Start infinite Lua loop and tear down VM concurrently; UnloadVM must
		// cancel the loop, wait for it to stop, and leave HasVM() == false.
		done := make(chan error, 1)
		go func() {
			_, err := rt.CallRoute(context.Background(), "spin", nil)
			done <- err
		}()
		time.Sleep(15 * time.Millisecond)
		rt.UnloadVM()

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("\nwanted:\ncancelled spin error\ngot:\nnil")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("spin did not stop on UnloadVM")
		}
		if rt.HasVM() {
			t.Fatal("\nwanted:\nHasVM() == false after UnloadVM\ngot:\ntrue")
		}

		// Re-loading after UnloadVM must reset the child execution context so
		// the new VM is not born cancelled.
		rt.SetParentExecutionContext(parent)
		pingSrc := `return { ping = function() return "ok" end }`
		if err := rt.PreparePackage(context.Background(), &mockProxyService{}, nil, PackageSpec{
			PackageID: pkgID,
			RoutesLua: &pingSrc,
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"ping": {}},
			},
		}); err != nil {
			t.Fatalf("reload after UnloadVM: %v", err)
		}
		got, err := rt.CallRoute(context.Background(), "ping", nil)
		if err != nil {
			t.Fatalf("calling ping after reload: %v", err)
		}
		if got != "ok" {
			t.Fatalf("\nwanted:\nok\ngot:\n%v", got)
		}
	})
}
