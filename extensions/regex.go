package extensions

import (
	"fmt"
	"regexp"

	"github.com/Shopify/go-lua"
)

// MaxRegexPatternBytes bounds the byte length of regular expression patterns
// compiled through marasi.regex (4 KiB).
const MaxRegexPatternBytes = 4 << 10

func registerRegexLibrary(extension *Runtime) {
	l := extension.regLuaState()
	l.Global("marasi")

	extension.newLibrary("marasi.regex", regexLibrary())

	l.SetField(-2, "regex")
	l.Pop(1)
}

func compileBoundedRegex(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > MaxRegexPatternBytes {
		return nil, fmt.Errorf("regex pattern exceeds %d byte limit", MaxRegexPatternBytes)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("compiling regex: %s", err.Error())
	}
	return re, nil
}

// regexLibrary returns Go RE2 linear-time regular expression helpers exposed
// under `marasi.regex` in both Extension VMs and Checkpoint's predicate VM.
func regexLibrary() []APIFunction {
	return []APIFunction{
		{Name: "compile", Signature: "(pattern: string) -> regexp", Summary: "Compiles a Go RE2 regular expression pattern (capped at 4 KiB) into a reusable regexp object.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			pattern := lua.CheckString(l, 2)
			re, err := compileBoundedRegex(pattern)
			if err != nil {
				lua.Errorf(l, "%s", err.Error())
				return 0
			}
			l.PushUserData(re)
			lua.SetMetaTableNamed(l, "regexp")
			return 1
		}},
		{Name: "match", Signature: "(pattern: string, input: string) -> boolean", Summary: "Compiles pattern as a Go RE2 regular expression (capped at 4 KiB) and reports whether it matches input.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			pattern := lua.CheckString(l, 2)
			input := lua.CheckString(l, 3)
			re, err := compileBoundedRegex(pattern)
			if err != nil {
				lua.Errorf(l, "%s", err.Error())
				return 0
			}
			l.PushBoolean(re.MatchString(input))
			return 1
		}},
	}
}
