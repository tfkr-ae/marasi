package extensions

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/Shopify/go-lua"
)

const (
	// MaxStateBytes caps the total serialized JSON size of an extension's
	// shared ephemeral state (marasi:state()) at 1 MiB.
	MaxStateBytes = 1 << 20
	// MaxStateKeys caps the number of keys in an extension's shared ephemeral
	// state at 1,024.
	MaxStateKeys = 1024
	// MaxStateCASRetries bounds the optimistic compare-and-swap retry loop in
	// state:update(key, fn).
	MaxStateCASRetries = 16
)

var (
	// ErrStateKeyLimitExceeded is returned when inserting a key would exceed MaxStateKeys.
	ErrStateKeyLimitExceeded = errors.New("state limit exceeded: maximum 1024 keys")
	// ErrStateSizeLimitExceeded is returned when a mutation would push serialized JSON past MaxStateBytes.
	ErrStateSizeLimitExceeded = errors.New("state limit exceeded: serialized JSON exceeds 1048576 bytes")
	// ErrStateUpdateConflict is returned when state:update exhausts MaxStateCASRetries.
	ErrStateUpdateConflict = errors.New("state update conflict: exceeded 16 CAS retry attempts")
)

type stateEntry struct {
	keyJSON []byte
	valJSON []byte
	version uint64
}

// ExtensionState is the Go-owned ephemeral key-value store shared between an
// extension installation's Hooks VM and Routes VM. Every stored value is held
// as canonical serialized JSON so reads/writes are deep-copied and exact byte
// bounds are enforced.
type ExtensionState struct {
	mu          sync.Mutex
	entries     map[string]stateEntry
	seq         uint64
	absentEpoch uint64
}

// NewExtensionState allocates an empty ExtensionState.
func NewExtensionState() *ExtensionState {
	return &ExtensionState{
		entries: make(map[string]stateEntry),
	}
}

// SerializedSize returns the exact byte length of the serialized JSON object
// representing the current state map. Caller holds s.mu.
func (s *ExtensionState) serializedSizeLocked() int {
	n := len(s.entries)
	if n == 0 {
		return 2 // "{}"
	}
	total := 2 + (n - 1) // '{', '}', and (n-1) commas
	for _, entry := range s.entries {
		total += len(entry.keyJSON) + 1 + len(entry.valJSON) // key + ':' + value
	}
	return total
}

// projectedSizeLocked computes the exact serialized JSON object size if key
// were set to (keyJSON, valJSON). Caller holds s.mu.
func (s *ExtensionState) projectedSizeLocked(key string, keyJSON, valJSON []byte) int {
	curSize := s.serializedSizeLocked()
	if existing, ok := s.entries[key]; ok {
		return curSize - len(existing.valJSON) + len(valJSON)
	}
	entryBytes := len(keyJSON) + 1 + len(valJSON)
	if len(s.entries) == 0 {
		return 2 + entryBytes
	}
	return curSize + 1 + entryBytes // +1 for comma
}

// GetRaw returns a detached copy of the canonical JSON bytes stored at key.
func (s *ExtensionState) GetRaw(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), entry.valJSON...), true
}

// SetRaw stores pre-serialized canonical JSON bytes under key, enforcing
// MaxStateKeys and MaxStateBytes.
func (s *ExtensionState) SetRaw(key string, valJSON []byte) error {
	keyJSON, err := marshalJSONNoEscape(key)
	if err != nil {
		return fmt.Errorf("encoding state key: %w", err)
	}
	copied := append([]byte(nil), valJSON...)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[key]; !exists && len(s.entries) >= MaxStateKeys {
		return ErrStateKeyLimitExceeded
	}
	if s.projectedSizeLocked(key, keyJSON, copied) > MaxStateBytes {
		return ErrStateSizeLimitExceeded
	}
	s.seq++
	s.entries[key] = stateEntry{
		keyJSON: keyJSON,
		valJSON: copied,
		version: s.seq,
	}
	return nil
}

// SetValue marshals value to JSON and stores it under key.
func (s *ExtensionState) SetValue(key string, value any) error {
	raw, err := marshalJSONNoEscape(value)
	if err != nil {
		return fmt.Errorf("non-JSON state value: %w", err)
	}
	return s.SetRaw(key, raw)
}

// Delete removes key from state if present.
func (s *ExtensionState) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[key]; exists {
		delete(s.entries, key)
		s.seq++
		s.absentEpoch++
	}
}

// Incr atomically increments the numeric value at key by delta (initializing a
// missing key to 0 before adding delta) and returns the resulting number.
func (s *ExtensionState) Incr(key string, delta float64) (float64, error) {
	if math.IsNaN(delta) || math.IsInf(delta, 0) {
		return 0, fmt.Errorf("invalid delta: %v", delta)
	}
	keyJSON, err := marshalJSONNoEscape(key)
	if err != nil {
		return 0, fmt.Errorf("encoding state key: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var current float64
	if entry, exists := s.entries[key]; exists {
		if err := json.Unmarshal(entry.valJSON, &current); err != nil {
			return 0, fmt.Errorf("state key %q is not a number", key)
		}
	} else if len(s.entries) >= MaxStateKeys {
		return 0, ErrStateKeyLimitExceeded
	}

	next := current + delta
	if math.IsNaN(next) || math.IsInf(next, 0) {
		return 0, fmt.Errorf("increment result is not finite: %v", next)
	}
	valJSON, err := marshalJSONNoEscape(next)
	if err != nil {
		return 0, err
	}
	if s.projectedSizeLocked(key, keyJSON, valJSON) > MaxStateBytes {
		return 0, ErrStateSizeLimitExceeded
	}

	s.seq++
	s.entries[key] = stateEntry{
		keyJSON: keyJSON,
		valJSON: valJSON,
		version: s.seq,
	}
	return next, nil
}

// UpdateRaw performs an optimistic compare-and-swap update on key, retrying up
// to MaxStateCASRetries times. transform is always invoked WITHOUT holding the
// Go mutex. If transform returns (nextJSON, true, nil), nextJSON is committed;
// if it returns (_, false, nil), key is deleted; if it returns an error, the
// loop aborts immediately with that error.
func (s *ExtensionState) UpdateRaw(key string, transform func(cur []byte, exists bool) (next []byte, keep bool, err error)) error {
	keyJSON, err := marshalJSONNoEscape(key)
	if err != nil {
		return fmt.Errorf("encoding state key: %w", err)
	}

	for range MaxStateCASRetries {
		s.mu.Lock()
		entry, exists := s.entries[key]
		var (
			readRaw   []byte
			readVer   uint64
			readEpoch uint64
		)
		if exists {
			readRaw = append([]byte(nil), entry.valJSON...)
			readVer = entry.version
		} else {
			readEpoch = s.absentEpoch
		}
		s.mu.Unlock()

		nextRaw, keep, err := transform(readRaw, exists)
		if err != nil {
			return err
		}

		s.mu.Lock()
		cur, curExists := s.entries[key]
		unchanged := false
		if exists {
			unchanged = curExists && cur.version == readVer
		} else {
			unchanged = !curExists && s.absentEpoch == readEpoch
		}
		if !unchanged {
			s.mu.Unlock()
			continue
		}

		if !keep {
			if curExists {
				delete(s.entries, key)
				s.seq++
				s.absentEpoch++
			}
			s.mu.Unlock()
			return nil
		}

		if !curExists && len(s.entries) >= MaxStateKeys {
			s.mu.Unlock()
			return ErrStateKeyLimitExceeded
		}
		copied := append([]byte(nil), nextRaw...)
		if s.projectedSizeLocked(key, keyJSON, copied) > MaxStateBytes {
			s.mu.Unlock()
			return ErrStateSizeLimitExceeded
		}
		s.seq++
		s.entries[key] = stateEntry{
			keyJSON: keyJSON,
			valJSON: copied,
			version: s.seq,
		}
		s.mu.Unlock()
		return nil
	}

	return ErrStateUpdateConflict
}

// Keys returns all current keys in sorted order.
func (s *ExtensionState) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.entries))
	for k := range s.entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Clear removes every entry from the state store atomically.
func (s *ExtensionState) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.entries)
	s.seq++
	s.absentEpoch++
}

// RegisterStateType registers the "state" userdata type returned by
// marasi:state(), providing shared atomic ephemeral key-value operations
// across Hooks VM and Routes VM.
func RegisterStateType(extension *Runtime) {
	checkState := func(l *lua.State) *ExtensionState {
		return lua.CheckUserData(l, 1, "state").(*ExtensionState)
	}

	methods := []APIFunction{
		{
			Name:      "get",
			Signature: "(key: string) -> any",
			Summary:   "Returns a deep copy of the JSON value stored at key, or nil if absent.",
			VM:        VMBoth,
			Effect:    EffectStateRead,
			Function: func(l *lua.State) int {
				st := checkState(l)
				key := lua.CheckString(l, 2)
				raw, ok := st.GetRaw(key)
				if !ok {
					l.PushNil()
					return 1
				}
				var decoded any
				if err := json.Unmarshal(raw, &decoded); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("state:get %q: %s", key, err.Error()))
					return 0
				}
				pushJSONValue(l, decoded)
				return 1
			},
		},
		{
			Name:      "set",
			Signature: "(key: string, value: any)",
			Summary:   "Stores a JSON-compatible value at key (or deletes key when value is nil). Enforces the 1,024-key and 1 MiB serialized JSON limits.",
			VM:        VMBoth,
			Effect:    EffectStateWrite,
			Function: func(l *lua.State) int {
				st := checkState(l)
				key := lua.CheckString(l, 2)
				if l.IsNoneOrNil(3) {
					st.Delete(key)
					return 0
				}
				val, err := luaToJSONValue(l, 3, true)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("state:set %q: %s", key, err.Error()))
					return 0
				}
				if err := st.SetValue(key, val); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("state:set %q: %s", key, err.Error()))
					return 0
				}
				return 0
			},
		},
		{
			Name:      "delete",
			Signature: "(key: string)",
			Summary:   "Deletes key from shared extension state if present.",
			VM:        VMBoth,
			Effect:    EffectStateWrite,
			Function: func(l *lua.State) int {
				st := checkState(l)
				key := lua.CheckString(l, 2)
				st.Delete(key)
				return 0
			},
		},
		{
			Name:      "incr",
			Signature: "(key: string, delta?: number) -> number",
			Summary:   "Atomically increments the numeric value at key by delta (default 1, initializing absent keys from 0) and returns the new value.",
			VM:        VMBoth,
			Effect:    EffectStateWrite,
			Function: func(l *lua.State) int {
				st := checkState(l)
				key := lua.CheckString(l, 2)
				delta := 1.0
				if !l.IsNoneOrNil(3) {
					delta = lua.CheckNumber(l, 3)
				}
				next, err := st.Incr(key, delta)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("state:incr %q: %s", key, err.Error()))
					return 0
				}
				l.PushNumber(next)
				return 1
			},
		},
		{
			Name:      "update",
			Signature: "(key: string, fn: function) -> any",
			Summary:   "Atomically updates key using optimistic compare-and-swap (up to 16 attempts) without holding the Go state lock while fn runs, returning the committed value.",
			VM:        VMBoth,
			Effect:    EffectStateWrite,
			Function: func(l *lua.State) int {
				st := checkState(l)
				key := lua.CheckString(l, 2)
				lua.CheckType(l, 3, lua.TypeFunction)

				var (
					finalRaw  []byte
					finalKeep bool
				)
				err := st.UpdateRaw(key, func(cur []byte, exists bool) ([]byte, bool, error) {
					l.PushValue(3) // push fn
					if exists {
						var decoded any
						if err := json.Unmarshal(cur, &decoded); err != nil {
							l.Pop(1)
							return nil, false, err
						}
						pushJSONValue(l, decoded)
					} else {
						l.PushNil()
					}
					if callErr := l.ProtectedCall(1, 1, 0); callErr != nil {
						return nil, false, popLuaError(l, callErr)
					}
					defer l.Pop(1)
					if l.IsNil(-1) {
						finalRaw = nil
						finalKeep = false
						return nil, false, nil
					}
					val, convErr := luaToJSONValue(l, -1, true)
					if convErr != nil {
						return nil, false, convErr
					}
					raw, encErr := marshalJSONNoEscape(val)
					if encErr != nil {
						return nil, false, encErr
					}
					finalRaw = raw
					finalKeep = true
					return raw, true, nil
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("state:update %q: %s", key, err.Error()))
					return 0
				}
				if !finalKeep {
					l.PushNil()
					return 1
				}
				var decoded any
				if err := json.Unmarshal(finalRaw, &decoded); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("state:update %q: %s", key, err.Error()))
					return 0
				}
				pushJSONValue(l, decoded)
				return 1
			},
		},
		{
			Name:      "keys",
			Signature: "() -> table",
			Summary:   "Returns a sorted array of all keys currently in shared extension state.",
			VM:        VMBoth,
			Effect:    EffectStateRead,
			Function: func(l *lua.State) int {
				st := checkState(l)
				keys := st.Keys()
				l.CreateTable(len(keys), 0)
				for i, k := range keys {
					l.PushString(k)
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:      "clear",
			Signature: "()",
			Summary:   "Removes all keys from shared extension state atomically.",
			VM:        VMBoth,
			Effect:    EffectStateWrite,
			Function: func(l *lua.State) int {
				st := checkState(l)
				st.Clear()
				return 0
			},
		},
	}

	RegisterType(extension, "state", "Go-owned ephemeral key-value state shared between an extension's Hooks VM and Routes VM, from marasi:state(). Cleared on reload or unload.", methods, func(l *lua.State) int {
		st := checkState(l)
		l.PushString(fmt.Sprintf("ExtensionState { keys: %d }", len(st.Keys())))
		return 1
	})
}
