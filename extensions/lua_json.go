package extensions

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/Shopify/go-lua"
)

var routeErrorSeq uint64

const (
	emptyObjectMetaName = "marasi_empty_object"
	nullMetaName        = "marasi_null"
	bytesMetaName       = "marasi_bytes"
)

type emptyObjectSentinel struct{}

func (emptyObjectSentinel) MarshalJSON() ([]byte, error) {
	return []byte("{}"), nil
}

type nullSentinel struct{}

func (nullSentinel) MarshalJSON() ([]byte, error) {
	return []byte("null"), nil
}

type bytesSentinel struct {
	data []byte
}

func (b bytesSentinel) MarshalJSON() ([]byte, error) {
	return json.Marshal(base64.StdEncoding.EncodeToString(b.data))
}

// RouteError represents a structured HTTP error raised by a Lua route via
// marasi.error(code, message, status?).
type RouteError struct {
	Code    string
	Message string
	Status  int
}

func (e *RouteError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// registerJSONSentinelMetatables installs lightweight metatables for
// marasi.empty_object(), marasi.null, marasi.bytes(), and marasi.error()
// sentinels so tostring(v) is readable and they are excluded from user-facing
// type documentation (no __index GoFunction).
func registerJSONSentinelMetatables(l *lua.State) {
	registerSimpleSentinel := func(name string, toString func(*lua.State) int) {
		if lua.NewMetaTable(l, name) {
			l.PushGoFunction(toString)
			l.SetField(-2, "__tostring")
		}
		l.Pop(1)
	}
	registerSimpleSentinel(emptyObjectMetaName, func(l *lua.State) int {
		l.PushString("{}")
		return 1
	})
	registerSimpleSentinel(nullMetaName, func(l *lua.State) int {
		l.PushString("null")
		return 1
	})
	registerSimpleSentinel(bytesMetaName, func(l *lua.State) int {
		if ud, ok := l.ToUserData(1).(bytesSentinel); ok {
			l.PushString(base64.StdEncoding.EncodeToString(ud.data))
			return 1
		}
		l.PushString("")
		return 1
	})
}

func pushEmptyObjectSentinel(l *lua.State) {
	l.PushUserData(emptyObjectSentinel{})
	lua.SetMetaTableNamed(l, emptyObjectMetaName)
}

func pushNullSentinel(l *lua.State) {
	l.PushUserData(nullSentinel{})
	lua.SetMetaTableNamed(l, nullMetaName)
}

func pushBytesSentinel(l *lua.State, raw []byte) {
	copied := append([]byte(nil), raw...)
	l.PushUserData(bytesSentinel{data: copied})
	lua.SetMetaTableNamed(l, bytesMetaName)
}

// isMarasiSelf reports whether stack index 1 is the global marasi table (so
// functions like marasi.bytes / marasi.error accept both dot and colon calls).
func isMarasiSelf(l *lua.State, idx int) bool {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeTable {
		return false
	}
	l.Global("marasi")
	same := l.RawEqual(idx, -1)
	l.Pop(1)
	return same
}

// luaToJSONValue converts a Lua value at index into a JSON-compatible Go value.
// Empty tables convert to []any{} (JSON []), contiguous 1..N integer tables to
// []any, string-keyed tables to map[string]any, and JSON sentinels to their
// json.Marshaler wrappers. Functions, threads, unknown userdata, cyclic tables,
// and non-string/non-sequence keys return an error. When rejectNonFinite is
// true, NaN and +/-Inf return an error immediately; when false, they remain
// float64 so buffered JSON marshaling reports them cleanly.
func luaToJSONValue(l *lua.State, index int, rejectNonFinite bool) (any, error) {
	absIdx := index
	if index < 0 {
		absIdx = l.Top() + index + 1
	}
	// Allocate a Lua table on the stack to detect reference cycles in O(1).
	l.NewTable()
	visitingIdx := l.Top()
	defer l.Pop(1)

	return luaToJSONValueRec(l, absIdx, visitingIdx, rejectNonFinite, 0)
}

const maxLuaJSONDepth = 128

func luaToJSONValueRec(l *lua.State, absIdx, visitingIdx int, rejectNonFinite bool, depth int) (any, error) {
	if depth > maxLuaJSONDepth {
		return nil, errors.New("value exceeds maximum nesting depth")
	}

	switch l.TypeOf(absIdx) {
	case lua.TypeNil, lua.TypeNone:
		return nil, nil
	case lua.TypeBoolean:
		return l.ToBoolean(absIdx), nil
	case lua.TypeNumber:
		f, _ := l.ToNumber(absIdx)
		if rejectNonFinite && (math.IsNaN(f) || math.IsInf(f, 0)) {
			return nil, fmt.Errorf("non-JSON number: %v", f)
		}
		return f, nil
	case lua.TypeString:
		s, _ := l.ToString(absIdx)
		return s, nil
	case lua.TypeUserData:
		ud := l.ToUserData(absIdx)
		switch v := ud.(type) {
		case emptyObjectSentinel, nullSentinel, bytesSentinel:
			return v, nil
		default:
			return nil, errors.New("non-JSON value of type userdata")
		}
	case lua.TypeTable:
		// Check cycle via table identity in visiting table.
		l.PushValue(absIdx)
		l.RawGet(visitingIdx)
		seen := !l.IsNil(-1)
		l.Pop(1)
		if seen {
			return nil, errors.New("non-JSON cyclic table")
		}

		l.PushValue(absIdx)
		l.PushBoolean(true)
		l.RawSet(visitingIdx)
		defer func() {
			l.PushValue(absIdx)
			l.PushNil()
			l.RawSet(visitingIdx)
		}()

		var (
			intMap = make(map[int]any)
			strMap = make(map[string]any)
			maxInt = 0
			hasStr = false
			hasInt = false
		)

		l.PushNil()
		for l.Next(absIdx) {
			valIdx := l.Top()
			keyIdx := valIdx - 1

			val, err := luaToJSONValueRec(l, valIdx, visitingIdx, rejectNonFinite, depth+1)
			if err != nil {
				l.Pop(2) // pop value and key
				return nil, err
			}

			switch l.TypeOf(keyIdx) {
			case lua.TypeNumber:
				num, _ := l.ToNumber(keyIdx)
				if math.IsNaN(num) || math.IsInf(num, 0) || num != math.Trunc(num) {
					l.Pop(2)
					return nil, fmt.Errorf("non-JSON table key: %v", num)
				}
				intKey := int(num)
				if float64(intKey) != num {
					l.Pop(2)
					return nil, fmt.Errorf("non-JSON table key: %v", num)
				}
				if intKey >= 1 {
					hasInt = true
					intMap[intKey] = val
					if intKey > maxInt {
						maxInt = intKey
					}
				} else {
					hasStr = true
					strMap[strconv.Itoa(intKey)] = val
				}
			case lua.TypeString:
				hasStr = true
				k, _ := l.ToString(keyIdx)
				strMap[k] = val
			default:
				keyType := l.TypeOf(keyIdx).String()
				l.Pop(2)
				return nil, fmt.Errorf("non-JSON table key of type %s", keyType)
			}

			l.Pop(1) // pop value, keep key for Next
		}

		// Empty table {} encodes as JSON [] (use marasi.empty_object() for {}).
		if !hasStr && !hasInt {
			return []any{}, nil
		}

		// Pure contiguous 1..N sequence encodes as JSON array.
		if !hasStr && len(intMap) == maxInt {
			arr := make([]any, maxInt)
			for i := 1; i <= maxInt; i++ {
				arr[i-1] = intMap[i]
			}
			return arr, nil
		}

		// Otherwise encode as JSON object with string keys.
		for k, v := range intMap {
			strMap[strconv.Itoa(k)] = v
		}
		return strMap, nil

	default:
		return nil, fmt.Errorf("non-JSON value of type %s", l.TypeOf(absIdx).String())
	}
}

// pushJSONValue pushes a decoded Go JSON value onto the Lua stack.
func pushJSONValue(l *lua.State, v any) {
	switch val := v.(type) {
	case nil:
		l.PushNil()
	case bool:
		l.PushBoolean(val)
	case float64:
		l.PushNumber(val)
	case int:
		l.PushInteger(val)
	case int64:
		l.PushNumber(float64(val))
	case json.Number:
		if f, err := val.Float64(); err == nil {
			l.PushNumber(f)
		} else {
			l.PushString(val.String())
		}
	case string:
		l.PushString(val)
	case emptyObjectSentinel:
		pushEmptyObjectSentinel(l)
	case nullSentinel:
		pushNullSentinel(l)
	case bytesSentinel:
		pushBytesSentinel(l, val.data)
	case []any:
		l.CreateTable(len(val), 0)
		for i, elem := range val {
			pushJSONValue(l, elem)
			l.RawSetInt(-2, i+1)
		}
	case map[string]any:
		l.CreateTable(0, len(val))
		for k, elem := range val {
			pushJSONValue(l, elem)
			l.SetField(-2, k)
		}
	default:
		l.PushNil()
	}
}

// marshalJSONNoEscape encodes val to compact JSON without HTML escaping.
func marshalJSONNoEscape(val any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(val); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
