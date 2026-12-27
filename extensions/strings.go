package extensions

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Shopify/go-lua"
	"github.com/Shopify/goluago/util"
)

// MaxStringOutputBytes bounds the output size of amplifying string helpers
// such as marasi.strings["repeat"] and marasi.strings:format (1 MiB).
const MaxStringOutputBytes = 1 << 20

func registerStringsLibrary(extension *Runtime) {
	l := extension.regLuaState()
	l.Global("marasi")

	extension.newLibrary("marasi.strings", stringsLibrary())

	l.SetField(-2, "strings")

	l.Pop(1)
}

// stringsLibrary returns a list of Lua functions for string manipulation.
// These functions are available under the `marasi.strings` table in Lua scripts.
func stringsLibrary() []APIFunction {
	return []APIFunction{
		{Name: "upper", Signature: "(input: string) -> string", Summary: "Converts a string to uppercase.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)

			l.PushString(strings.ToUpper(inputString))
			return 1
		}},
		{Name: "lower", Signature: "(input: string) -> string", Summary: "Converts a string to lowercase.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)

			l.PushString(strings.ToLower(inputString))
			return 1
		}},
		{Name: "reverse", Signature: "(input: string) -> string", Summary: "Reverses a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			runes := []rune(inputString)
			slices.Reverse(runes)

			l.PushString(string(runes))
			return 1
		}},
		{Name: "len", Signature: "(input: string) -> integer", Summary: "Returns the length of a string in bytes.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)

			l.PushInteger(len(inputString))
			return 1
		}},
		{Name: "replace", Signature: "(input: string, target: string, replacement?: string, n?: integer) -> string", Summary: "Replaces the first n occurrences of target, or every occurrence when n is omitted. replacement defaults to an empty string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			target := lua.CheckString(l, 3)
			replacement := lua.OptString(l, 4, "")
			occurences := lua.OptInteger(l, 5, -1)

			l.PushString(strings.Replace(inputString, target, replacement, occurences))
			return 1
		}},
		{Name: "contains", Signature: "(input: string, subString: string) -> boolean", Summary: "Checks if a string contains a substring.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			subString := lua.CheckString(l, 3)

			l.PushBoolean(strings.Contains(inputString, subString))
			return 1
		}},
		{Name: "has_prefix", Signature: "(input: string, prefix: string) -> boolean", Summary: "Checks if a string starts with a prefix.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			prefix := lua.CheckString(l, 3)

			l.PushBoolean(strings.HasPrefix(inputString, prefix))
			return 1
		}},
		{Name: "has_suffix", Signature: "(input: string, suffix: string) -> boolean", Summary: "Checks if a string ends with a suffix.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			suffix := lua.CheckString(l, 3)

			l.PushBoolean(strings.HasSuffix(inputString, suffix))
			return 1
		}},
		{Name: "split", Signature: "(input: string, separator: string) -> table", Summary: "Splits a string by a separator.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			separator := lua.CheckString(l, 3)

			parts := strings.Split(inputString, separator)
			util.DeepPush(l, parts)
			return 1
		}},
		{Name: "trim", Signature: "(input: string) -> string", Summary: "Removes leading and trailing whitespace from a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)

			l.PushString(strings.TrimSpace(inputString))
			return 1
		}},
		{Name: "substring", Signature: "(input: string, start: integer, end?: integer) -> string", Summary: "Returns the characters from start up to, but not including, end. Indices count characters from 0, unlike Lua's string.sub. end defaults to the length in characters.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			inputString := lua.CheckString(l, 2)
			runes := []rune(inputString)
			lenRunes := len(runes)

			start := lua.CheckInteger(l, 3)
			end := lua.OptInteger(l, 4, lenRunes)

			if start < 0 {
				start = 0
			} else if start > lenRunes {
				start = lenRunes
			}

			if end < start {
				end = start
			}
			if end > lenRunes {
				end = lenRunes
			}

			l.PushString(string(runes[start:end]))
			return 1
		}},
		{Name: "index", Signature: "(input: string, substr: string) -> integer", Summary: "Returns the 0-based byte index of the first occurrence of substr in input, or -1 if not present.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			input := lua.CheckString(l, 2)
			substr := lua.CheckString(l, 3)

			l.PushInteger(strings.Index(input, substr))
			return 1
		}},
		{Name: "last_index", Signature: "(input: string, substr: string) -> integer", Summary: "Returns the 0-based byte index of the last occurrence of substr in input, or -1 if not present.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			input := lua.CheckString(l, 2)
			substr := lua.CheckString(l, 3)

			l.PushInteger(strings.LastIndex(input, substr))
			return 1
		}},
		{Name: "join", Signature: "(items: table, separator?: string) -> string", Summary: "Joins an array table of strings (or numbers) with separator, which defaults to an empty string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			lua.CheckType(l, 2, lua.TypeTable)
			sep := lua.OptString(l, 3, "")

			n := l.RawLength(2)
			parts := make([]string, 0, n)
			for i := 1; i <= n; i++ {
				l.RawGetInt(2, i)
				typ := l.TypeOf(-1)
				if typ != lua.TypeString && typ != lua.TypeNumber {
					l.Pop(1)
					lua.ArgumentError(l, 2, fmt.Sprintf("item %d must be a string or number", i))
					return 0
				}
				s, _ := l.ToString(-1)
				l.Pop(1)
				parts = append(parts, s)
			}

			l.PushString(strings.Join(parts, sep))
			return 1
		}},
		{Name: "trim_prefix", Signature: "(input: string, prefix: string) -> string", Summary: "Removes prefix from the start of input if present.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			input := lua.CheckString(l, 2)
			prefix := lua.CheckString(l, 3)

			l.PushString(strings.TrimPrefix(input, prefix))
			return 1
		}},
		{Name: "trim_suffix", Signature: "(input: string, suffix: string) -> string", Summary: "Removes suffix from the end of input if present.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			input := lua.CheckString(l, 2)
			suffix := lua.CheckString(l, 3)

			l.PushString(strings.TrimSuffix(input, suffix))
			return 1
		}},
		{Name: "repeat", Signature: "(input: string, count: integer) -> string", Summary: "Repeats input count times, capped at 1 MiB output. Because repeat is a Lua keyword, call via marasi.strings[\"repeat\"](marasi.strings, input, count) or marasi.strings[\"repeat\"](input, count).", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			argOffset := 2
			if l.TypeOf(1) == lua.TypeString {
				argOffset = 1
			}
			input := lua.CheckString(l, argOffset)
			count := lua.CheckInteger(l, argOffset+1)

			if count < 0 {
				lua.ArgumentError(l, argOffset+1, "count must be non-negative")
				return 0
			}
			if count == 0 || len(input) == 0 {
				l.PushString("")
				return 1
			}
			if len(input) > MaxStringOutputBytes || count > MaxStringOutputBytes/len(input) {
				lua.Errorf(l, "%s", fmt.Sprintf("repeat output exceeds %d byte limit", MaxStringOutputBytes))
				return 0
			}

			l.PushString(strings.Repeat(input, count))
			return 1
		}},
		{Name: "format", Signature: "(format: string, ...: any) -> string", Summary: "Formats values using safe specifiers (%s, %d, %f, %x, %X, %q, %%), capped at 1 MiB output.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			formatted, err := safeLuaFormat(l)
			if err != nil {
				lua.Errorf(l, "%s", err.Error())
				return 0
			}
			l.PushString(formatted)
			return 1
		}},
	}
}

func safeLuaFormat(l *lua.State) (string, error) {
	formatStr := lua.CheckString(l, 2)
	nargs := l.Top()
	argIdx := 3

	var out strings.Builder
	writeLimited := func(s string) error {
		if len(s) > MaxStringOutputBytes-out.Len() {
			return fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
		}
		out.WriteString(s)
		return nil
	}

	for i := 0; i < len(formatStr); {
		next := strings.IndexByte(formatStr[i:], '%')
		if next == -1 {
			if err := writeLimited(formatStr[i:]); err != nil {
				return "", err
			}
			break
		}
		if next > 0 {
			if err := writeLimited(formatStr[i : i+next]); err != nil {
				return "", err
			}
		}
		specStart := i + next
		i = specStart + 1
		if i >= len(formatStr) {
			return "", fmt.Errorf("invalid format: trailing '%%'")
		}
		if formatStr[i] == '%' {
			if err := writeLimited("%"); err != nil {
				return "", err
			}
			i++
			continue
		}

		// Optional flags: '-', '+', ' ', '0'
		for i < len(formatStr) {
			c := formatStr[i]
			if c == '-' || c == '+' || c == ' ' || c == '0' {
				i++
				continue
			}
			break
		}

		// Optional width
		width := 0
		for i < len(formatStr) && formatStr[i] >= '0' && formatStr[i] <= '9' {
			d := int(formatStr[i] - '0')
			if width > (MaxStringOutputBytes-d)/10 {
				return "", fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
			}
			width = width*10 + d
			i++
		}
		if width > MaxStringOutputBytes-out.Len() {
			return "", fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
		}

		// Optional precision
		hasPrecision := false
		precision := 0
		if i < len(formatStr) && formatStr[i] == '.' {
			hasPrecision = true
			i++
			for i < len(formatStr) && formatStr[i] >= '0' && formatStr[i] <= '9' {
				d := int(formatStr[i] - '0')
				if precision > (MaxStringOutputBytes-d)/10 {
					return "", fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
				}
				precision = precision*10 + d
				i++
			}
		}

		if i >= len(formatStr) {
			return "", fmt.Errorf("invalid format: trailing '%%'")
		}

		verb := formatStr[i]
		i++
		spec := formatStr[specStart:i]

		switch verb {
		case 's', 'd', 'f', 'x', 'X', 'q':
		default:
			return "", fmt.Errorf("unsupported format specifier %q", spec)
		}

		if argIdx > nargs {
			return "", fmt.Errorf("missing argument for format specifier %q", spec)
		}

		var piece string
		switch verb {
		case 's':
			s, _ := lua.ToStringMeta(l, argIdx)
			l.Pop(1)
			if !hasPrecision && len(s) > MaxStringOutputBytes-out.Len() {
				return "", fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
			}
			piece = fmt.Sprintf(spec, s)
		case 'q':
			if l.TypeOf(argIdx) != lua.TypeString {
				return "", fmt.Errorf("format specifier %q expects a string argument", spec)
			}
			s, _ := l.ToString(argIdx)
			if len(s)+2 > MaxStringOutputBytes-out.Len() {
				return "", fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
			}
			piece = fmt.Sprintf(spec, s)
		case 'd', 'x', 'X':
			if l.TypeOf(argIdx) != lua.TypeNumber {
				return "", fmt.Errorf("format specifier %q expects a number argument", spec)
			}
			num, _ := l.ToNumber(argIdx)
			if math.IsNaN(num) || math.IsInf(num, 0) || num < -9223372036854775808 || num >= 9223372036854775808 {
				return "", fmt.Errorf("format specifier %q requires a finite integer", spec)
			}
			piece = fmt.Sprintf(spec, int64(num))
		case 'f':
			if l.TypeOf(argIdx) != lua.TypeNumber {
				return "", fmt.Errorf("format specifier %q expects a number argument", spec)
			}
			num, _ := l.ToNumber(argIdx)
			if hasPrecision && precision > MaxStringOutputBytes-out.Len() {
				return "", fmt.Errorf("format output exceeds %d byte limit", MaxStringOutputBytes)
			}
			piece = fmt.Sprintf(spec, num)
		}

		if err := writeLimited(piece); err != nil {
			return "", err
		}
		argIdx++
	}

	return out.String(), nil
}
