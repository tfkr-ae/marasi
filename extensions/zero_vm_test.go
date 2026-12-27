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

	t.Run("should have no VM before load and refuse execution without panicking", func(t *testing.T) {
		rt := &Runtime{Data: &domain.Extension{ID: uuid.Must(uuid.NewV7()), Name: "unloaded", Enabled: true}}
		if rt.HasVM() {
			t.Fatal("\nwanted:\nHasVM() == false before load\ngot:\ntrue")
		}
		if rt.CheckGlobalFunction("processRequest") {
			t.Fatal("\nwanted:\nCheckGlobalFunction false when unloaded\ngot:\ntrue")
		}
		if got := rt.GetGlobal("x"); got != nil {
			t.Fatalf("\nwanted:\nGetGlobal nil when unloaded\ngot:\n%v", got)
		}
		if err := rt.ExecuteLua(`x = 1`); !errors.Is(err, ErrExtensionVMNotLoaded) {
			t.Fatalf("\nwanted:\nErrExtensionVMNotLoaded\ngot:\n%v", err)
		}
		if err := rt.CallFunction("foo"); !errors.Is(err, ErrExtensionVMNotLoaded) {
			t.Fatalf("\nwanted:\nErrExtensionVMNotLoaded\ngot:\n%v", err)
		}
	})

	t.Run("should leave zero VM when PrepareStateWithCode fails", func(t *testing.T) {
		rt := &Runtime{Data: &domain.Extension{ID: uuid.Must(uuid.NewV7()), Name: "broken", Enabled: true}}
		if err := rt.PrepareStateWithCode(context.Background(), &mockProxyService{}, nil, `this is not lua`); err == nil {
			t.Fatal("\nwanted:\nsyntax error\ngot:\nnil")
		}
		if rt.HasVM() {
			t.Fatal("\nwanted:\nHasVM() == false after failed PrepareStateWithCode\ngot:\ntrue")
		}
	})

	t.Run("should tear down VM immediately on UnloadVM and allow clean reload after parent context reset", func(t *testing.T) {
		parent := context.Background()
		rt := &Runtime{Data: &domain.Extension{ID: uuid.Must(uuid.NewV7()), Name: "reloadable", Enabled: true}}
		rt.SetParentExecutionContext(parent)

		if err := rt.PrepareStateWithCode(context.Background(), &mockProxyService{}, nil, `
function spin()
  while true do end
end
function ping()
  pong = true
end
`); err != nil {
			t.Fatalf("PrepareStateWithCode: %v", err)
		}
		if !rt.HasVM() {
			t.Fatal("\nwanted:\nHasVM() == true\ngot:\nfalse")
		}

		// Start infinite Lua loop and tear down VM concurrently; UnloadVM must
		// cancel the loop, wait for it to stop, and leave HasVM() == false.
		done := make(chan error, 1)
		go func() {
			done <- rt.CallFunction("spin")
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
		if err := rt.PrepareStateWithCode(context.Background(), &mockProxyService{}, nil, `function ping() pong = "ok" end`); err != nil {
			t.Fatalf("reload after UnloadVM: %v", err)
		}
		if err := rt.CallFunction("ping"); err != nil {
			t.Fatalf("calling ping after reload: %v", err)
		}
		if got := rt.GetGlobal("pong"); got != "ok" {
			t.Fatalf("\nwanted:\npong=ok\ngot:\n%v", got)
		}
	})

	t.Run("should check Lua syntax without executing side effects", func(t *testing.T) {
		if err := CheckLuaSyntax("routes.lua", `function export() return { ok = true } end`); err != nil {
			t.Fatalf("valid lua rejected: %v", err)
		}
		if err := CheckLuaSyntax("routes.lua", `function broken(`); err == nil {
			t.Fatal("\nwanted:\nsyntax error\ngot:\nnil")
		}
	})
}
