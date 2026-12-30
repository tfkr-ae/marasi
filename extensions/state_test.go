package extensions

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestExtensionState_CRUDAndIncr(t *testing.T) {
	t.Run("should store, retrieve, increment, list sorted keys, delete, and clear values", func(t *testing.T) {
		st := NewExtensionState()

		if _, ok := st.GetRaw("missing"); ok {
			t.Fatal("expected missing key to be absent")
		}

		if err := st.SetValue("beta", map[string]any{"n": float64(2)}); err != nil {
			t.Fatalf("SetValue beta: %v", err)
		}
		if err := st.SetValue("alpha", []any{"x", true}); err != nil {
			t.Fatalf("SetValue alpha: %v", err)
		}

		raw, ok := st.GetRaw("beta")
		if !ok || string(raw) != `{"n":2}` {
			t.Fatalf("\nwanted:\n{\"n\":2}\ngot:\n%q (ok=%v)", string(raw), ok)
		}

		got, err := st.Incr("counter", 1)
		if err != nil || got != 1 {
			t.Fatalf("first Incr: got=%v err=%v", got, err)
		}
		got, err = st.Incr("counter", 2.5)
		if err != nil || got != 3.5 {
			t.Fatalf("second Incr: got=%v err=%v", got, err)
		}

		keys := st.Keys()
		wantKeys := []string{"alpha", "beta", "counter"}
		if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantKeys, keys)
		}

		st.Delete("beta")
		if _, ok := st.GetRaw("beta"); ok {
			t.Fatal("expected beta to be deleted")
		}

		st.Clear()
		if len(st.Keys()) != 0 {
			t.Fatalf("\nwanted:\nempty state after Clear\ngot:\n%v", st.Keys())
		}
	})

	t.Run("should reject incr on non-numeric existing values", func(t *testing.T) {
		st := NewExtensionState()
		if err := st.SetValue("name", "alice"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Incr("name", 1); err == nil {
			t.Fatal("\nwanted:\nerror incrementing non-numeric key\ngot:\nnil")
		}
	})
}

func TestExtensionState_BoundsAndValidation(t *testing.T) {
	t.Run("should enforce 1024-key cap and allow updating existing keys at cap", func(t *testing.T) {
		st := NewExtensionState()
		for i := range MaxStateKeys {
			if err := st.SetValue(fmt.Sprintf("k%04d", i), i); err != nil {
				t.Fatalf("setting key %d: %v", i, err)
			}
		}
		// 1025th distinct key must fail.
		if err := st.SetValue("overflow", 1); err == nil {
			t.Fatal("\nwanted:\nerror exceeding 1024 keys\ngot:\nnil")
		}
		// Updating an existing key at 1024 keys must still succeed.
		if err := st.SetValue("k0000", 999); err != nil {
			t.Fatalf("\nwanted:\nupdate of existing key at cap to succeed\ngot:\n%v", err)
		}
		// Deleting a key frees a slot.
		st.Delete("k0000")
		if err := st.SetValue("replacement", 1); err != nil {
			t.Fatalf("\nwanted:\ninsert after delete to succeed\ngot:\n%v", err)
		}
	})

	t.Run("should enforce 1 MiB serialized JSON cap and keep prior state intact on overflow", func(t *testing.T) {
		st := NewExtensionState()
		chunk := strings.Repeat("a", 500*1024)
		if err := st.SetValue("a", chunk); err != nil {
			t.Fatalf("first 500 KiB chunk: %v", err)
		}
		if err := st.SetValue("b", chunk); err != nil {
			t.Fatalf("second 500 KiB chunk: %v", err)
		}
		// Pushing total serialized JSON past 1 MiB must fail and leave existing keys intact.
		if err := st.SetValue("c", strings.Repeat("c", 100*1024)); err == nil {
			t.Fatal("\nwanted:\nerror exceeding 1 MiB serialized JSON\ngot:\nnil")
		}
		if _, ok := st.GetRaw("c"); ok {
			t.Fatal("overflow key c must not be stored")
		}
		if raw, ok := st.GetRaw("a"); !ok || len(raw) != len(chunk)+2 {
			t.Fatalf("existing key a should remain intact, ok=%v len=%d", ok, len(raw))
		}
	})
}

func TestExtensionState_OptimisticCAS(t *testing.T) {
	t.Run("should converge concurrent updates without holding Go mutex during transform", func(t *testing.T) {
		st := NewExtensionState()
		const workers = 4
		const perWorker = 25

		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for done := 0; done < perWorker; {
					err := st.UpdateRaw("count", func(cur []byte, exists bool) ([]byte, bool, error) {
						// Reading another key inside the callback proves the Go mutex is NOT held.
						_ = st.Keys()
						var n int
						if exists {
							if err := json.Unmarshal(cur, &n); err != nil {
								return nil, false, err
							}
						}
						next, err := json.Marshal(n + 1)
						return next, true, err
					})
					// One worker can lose every retry to the others. That update
					// was not stored, so try it again.
					if errors.Is(err, ErrStateUpdateConflict) {
						continue
					}
					if err != nil {
						t.Errorf("concurrent UpdateRaw failed: %v", err)
						return
					}
					done++
				}
			}()
		}
		wg.Wait()

		raw, ok := st.GetRaw("count")
		if !ok {
			t.Fatal("expected count to exist")
		}
		var got int
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got != workers*perWorker {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", workers*perWorker, got)
		}
	})

	t.Run("should fail after 16 CAS retries when key changes on every attempt", func(t *testing.T) {
		st := NewExtensionState()
		var attempts atomic.Int32
		err := st.UpdateRaw("contended", func(_ []byte, _ bool) ([]byte, bool, error) {
			n := attempts.Add(1)
			// Mutate the same key from inside the callback (allowed because lock is released),
			// forcing every CAS attempt to conflict.
			if setErr := st.SetValue("contended", int(n)); setErr != nil {
				return nil, false, setErr
			}
			return []byte("999"), true, nil
		})
		if err == nil {
			t.Fatal("\nwanted:\nCAS conflict error after 16 attempts\ngot:\nnil")
		}
		if got := attempts.Load(); got != MaxStateCASRetries {
			t.Fatalf("\nwanted:\n%d attempts\ngot:\n%d", MaxStateCASRetries, got)
		}
	})
}
