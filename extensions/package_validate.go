package extensions

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// CheckIndexParity compares an index.json declaration against live evaluated
// exports from hooks.lua and routes.lua. Exact parity is required on exported
// hook names, route names, and route readonly flags.
func CheckIndexParity(declared, live *domain.ExtensionIndex) []domain.ExtensionValidationDiagnostic {
	if declared == nil {
		return nil
	}
	var liveHooks []string
	var liveRoutes map[string]domain.ExtensionIndexRoute
	if live != nil {
		liveHooks = live.Hooks
		liveRoutes = live.Routes
	}

	var diags []domain.ExtensionValidationDiagnostic

	declaredHooks := slices.Clone(declared.Hooks)
	slices.Sort(declaredHooks)
	sortedLiveHooks := slices.Clone(liveHooks)
	slices.Sort(sortedLiveHooks)

	declaredHookSet := make(map[string]struct{}, len(declaredHooks))
	for _, h := range declaredHooks {
		declaredHookSet[h] = struct{}{}
	}
	liveHookSet := make(map[string]struct{}, len(sortedLiveHooks))
	for _, h := range sortedLiveHooks {
		liveHookSet[h] = struct{}{}
	}
	for _, h := range sortedLiveHooks {
		if _, ok := declaredHookSet[h]; !ok {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "index.json",
				Code:    "index_mismatch",
				Message: fmt.Sprintf("hooks.lua exports hook %q which is missing from index.json", h),
			})
		}
	}
	for _, h := range declaredHooks {
		if _, ok := liveHookSet[h]; !ok {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "index.json",
				Code:    "index_mismatch",
				Message: fmt.Sprintf("index.json declares hook %q which is not exported by hooks.lua", h),
			})
		}
	}

	declaredRouteNames := make([]string, 0, len(declared.Routes))
	for name := range declared.Routes {
		declaredRouteNames = append(declaredRouteNames, name)
	}
	slices.Sort(declaredRouteNames)

	liveRouteNames := make([]string, 0, len(liveRoutes))
	for name := range liveRoutes {
		liveRouteNames = append(liveRouteNames, name)
	}
	slices.Sort(liveRouteNames)

	for _, name := range liveRouteNames {
		declRoute, ok := declared.Routes[name]
		if !ok {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "index.json",
				Code:    "index_mismatch",
				Message: fmt.Sprintf("routes.lua exports route %q which is missing from index.json", name),
			})
			continue
		}
		liveRoute := liveRoutes[name]
		if declRoute.ReadOnly != liveRoute.ReadOnly {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "index.json",
				Code:    "index_mismatch",
				Message: fmt.Sprintf("route %q readonly mismatch: index.json declares readonly=%v but routes.lua exports readonly=%v", name, declRoute.ReadOnly, liveRoute.ReadOnly),
			})
		}
	}
	for _, name := range declaredRouteNames {
		if _, ok := liveRoutes[name]; !ok {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "index.json",
				Code:    "index_mismatch",
				Message: fmt.Sprintf("index.json declares route %q which is not exported by routes.lua", name),
			})
		}
	}

	sortDiagnostics(diags)
	return diags
}

// ValidateExtensionPackage performs a full, side-effect-free dry-run validation
// of an extension package file map: archive path/size bounds, manifest.json,
// min_api_level, hooks.lua permission requirement, pure Lua module evaluation
// (with package-local require), exact index.json parity when present,
// manifest actions[].route verification, and static string.* / string-method
// warnings.
func ValidateExtensionPackage(ctx context.Context, files map[string][]byte, apiLevel int, opts ...ModuleEvalOption) domain.ExtensionValidationResult {
	res := domain.ExtensionValidationResult{
		Errors:   []domain.ExtensionValidationDiagnostic{},
		Warnings: []domain.ExtensionValidationDiagnostic{},
	}

	if len(files) == 0 {
		res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
			File:    "manifest.json",
			Code:    "empty_package",
			Message: "package contains no files",
		})
		return res
	}

	// 1. Validate paths, collisions, and size limits; compute digest when clean.
	pathErrs := validatePackageStructure(files)
	res.Errors = append(res.Errors, pathErrs...)
	if len(pathErrs) == 0 {
		if digest, err := domain.ComputePackageDigest(files); err == nil {
			res.Digest = digest
		}
	}

	// 2. Validate manifest.json and min_api_level.
	var (
		manifest   domain.ExtensionManifest
		hasValidMF bool
	)
	if mfRaw, ok := files["manifest.json"]; !ok {
		res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
			File:    "manifest.json",
			Code:    "missing_manifest",
			Message: "manifest.json is required",
		})
	} else {
		parsed, err := domain.ParseExtensionManifest(mfRaw)
		if err != nil {
			res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
				File:    "manifest.json",
				Code:    "invalid_extension_manifest",
				Message: err.Error(),
			})
		} else {
			manifest = parsed
			hasValidMF = true
			if apiLevel > 0 && !manifest.CompatibleWithAPILevel(apiLevel) {
				res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
					File:    "manifest.json",
					Code:    "incompatible_api_level",
					Message: fmt.Sprintf("extension requires API level %d, but this service speaks API level %d", *manifest.MinAPILevel, apiLevel),
				})
			}
		}
	}

	// 3. Reject hooks.lua without hooks:read or hooks:write in manifest.json.
	_, hasHooksFile := files["hooks.lua"]
	if hasHooksFile && hasValidMF && !manifestHasHookPermission(manifest) {
		res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
			File:    "manifest.json",
			Code:    "missing_hook_permission",
			Message: "packages shipping hooks.lua must declare hooks:read or hooks:write in manifest.json permissions",
		})
	}

	// 4. Evaluate Lua modules in a pure sandbox with package-local require().
	eval := EvaluatePackageModules(ctx, files, opts...)
	res.Errors = append(res.Errors, eval.Errors...)
	if len(eval.Errors) == 0 {
		res.Index = eval.Index()
	}

	// 5. Verify index.json syntax, canonical hook names, and exact parity when present.
	if indexRaw, hasIndex := files["index.json"]; hasIndex {
		parsedIdx, err := domain.ParseExtensionIndex(indexRaw)
		if err != nil {
			res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
				File:    "index.json",
				Code:    "invalid_extension_index",
				Message: err.Error(),
			})
		} else {
			canonicalOK := true
			for _, h := range parsedIdx.Hooks {
				if !domain.ValidExtensionHook(h) {
					canonicalOK = false
					res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
						File:    "index.json",
						Code:    "invalid_extension_index",
						Message: fmt.Sprintf("index.json contains non-canonical hook %q; allowed hooks are %s", h, strings.Join(domain.CanonicalExtensionHooks(), ", ")),
					})
				}
			}
			if canonicalOK && len(eval.Errors) == 0 {
				live := eval.Index()
				if live == nil {
					live = &domain.ExtensionIndex{
						Hooks:  []string{},
						Routes: map[string]domain.ExtensionIndexRoute{},
					}
				}
				res.Errors = append(res.Errors, CheckIndexParity(&parsedIdx, live)...)
			}
		}
	}

	// 6. Verify every manifest actions[].route exists in live exported routes.
	if hasValidMF && len(manifest.Actions) > 0 && len(eval.Errors) == 0 {
		for _, action := range manifest.Actions {
			if _, exists := eval.Routes[action.Route]; !exists {
				res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
					File:    "manifest.json",
					Code:    "unknown_action_route",
					Message: fmt.Sprintf("action %q references unknown route %q", action.ID, action.Route),
				})
			}
		}
	}

	// 7. Scan all Lua files for string.* and string method warnings.
	luaPaths := make([]string, 0)
	for p := range files {
		if p == "hooks.lua" || p == "routes.lua" || (strings.HasPrefix(p, "lib/") && strings.HasSuffix(p, ".lua")) {
			luaPaths = append(luaPaths, p)
		}
	}
	slices.Sort(luaPaths)
	for _, p := range luaPaths {
		res.Warnings = append(res.Warnings, scanLuaStringWarnings(p, files[p])...)
	}

	sortDiagnostics(res.Errors)
	sortDiagnostics(res.Warnings)
	res.Valid = len(res.Errors) == 0
	return res
}

func manifestHasHookPermission(m domain.ExtensionManifest) bool {
	for _, perm := range m.Permissions {
		if perm == domain.PermissionHooksRead || perm == domain.PermissionHooksWrite {
			return true
		}
	}
	return false
}

func validatePackageStructure(files map[string][]byte) []domain.ExtensionValidationDiagnostic {
	var diags []domain.ExtensionValidationDiagnostic
	if len(files) > domain.MaxExtensionArchiveFiles {
		diags = append(diags, domain.ExtensionValidationDiagnostic{
			File:    "",
			Code:    "too_many_files",
			Message: fmt.Sprintf("package contains %d files, exceeding limit of %d", len(files), domain.MaxExtensionArchiveFiles),
		})
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	seenLower := make(map[string]string, len(paths))
	parentDirsLower := make(map[string]struct{})
	var totalBytes int64

	for _, p := range paths {
		if err := domain.ValidateExtensionPackagePath(p); err != nil {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    p,
				Code:    "invalid_package_path",
				Message: err.Error(),
			})
			continue
		}
		lower := strings.ToLower(p)
		if prev, dup := seenLower[lower]; dup {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    p,
				Code:    "path_collision",
				Message: fmt.Sprintf("case-insensitive path collision between %q and %q", prev, p),
			})
		} else {
			seenLower[lower] = p
		}
		parts := strings.Split(lower, "/")
		for i := 1; i < len(parts); i++ {
			parentDirsLower[strings.Join(parts[:i], "/")] = struct{}{}
		}
		content := files[p]
		if int64(len(content)) > domain.MaxExtensionArchiveFileBytes {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    p,
				Code:    "file_too_large",
				Message: fmt.Sprintf("file %q exceeds %d byte limit", p, domain.MaxExtensionArchiveFileBytes),
			})
		}
		totalBytes += int64(len(content))
	}

	for lower, orig := range seenLower {
		if _, collides := parentDirsLower[lower]; collides {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    orig,
				Code:    "path_collision",
				Message: fmt.Sprintf("path %q collides with a directory prefix", orig),
			})
		}
	}

	if totalBytes > domain.MaxExtensionArchiveTotalBytes {
		diags = append(diags, domain.ExtensionValidationDiagnostic{
			File:    "",
			Code:    "archive_too_large",
			Message: fmt.Sprintf("package total size %d bytes exceeds %d byte limit", totalBytes, domain.MaxExtensionArchiveTotalBytes),
		})
	}
	return diags
}

type luaTokenKind int

const (
	luaTokIdent luaTokenKind = iota
	luaTokString
	luaTokPunct
)

type luaToken struct {
	kind luaTokenKind
	text string
	line int
	col  int
}

var warnedStringMethods = map[string]struct{}{
	"match":  {},
	"gsub":   {},
	"gmatch": {},
	"find":   {},
	"lower":  {},
	"upper":  {},
	"sub":    {},
}

func scanLuaStringWarnings(file string, src []byte) []domain.ExtensionValidationDiagnostic {
	tokens := tokenizeLua(string(src))
	var warnings []domain.ExtensionValidationDiagnostic

	// Track simple local regex variables: `local re = marasi.regex:compile(...)`
	// so re:match(...) / re:find(...) do not emit false warnings.
	regexVars := make(map[string]bool)
	for i := 0; i+6 < len(tokens); i++ {
		if tokens[i].kind == luaTokIdent && tokens[i].text == "local" &&
			tokens[i+1].kind == luaTokIdent &&
			tokens[i+2].kind == luaTokPunct && tokens[i+2].text == "=" &&
			tokens[i+3].kind == luaTokIdent && tokens[i+3].text == "marasi" &&
			tokens[i+4].kind == luaTokPunct && tokens[i+4].text == "." &&
			tokens[i+5].kind == luaTokIdent && tokens[i+5].text == "regex" &&
			tokens[i+6].kind == luaTokPunct && (tokens[i+6].text == ":" || tokens[i+6].text == ".") {
			if i+7 < len(tokens) && tokens[i+7].kind == luaTokIdent && tokens[i+7].text == "compile" {
				regexVars[tokens[i+1].text] = true
			}
		}
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]

		// 1. Detect `string.<member>` (or `string:<member>` / `string[...]`) when
		// `string` is a standalone global identifier, not a field/method like
		// `marasi.random:string(...)` or `url:string()`.
		if tok.kind == luaTokIdent && tok.text == "string" {
			if i > 0 && tokens[i-1].kind == luaTokPunct && (tokens[i-1].text == "." || tokens[i-1].text == ":") {
				continue
			}
			if i+1 < len(tokens) && tokens[i+1].kind == luaTokPunct {
				switch tokens[i+1].text {
				case ".", ":":
					member := ""
					if i+2 < len(tokens) && tokens[i+2].kind == luaTokIdent {
						member = tokens[i+1].text + tokens[i+2].text
					}
					warnings = append(warnings, domain.ExtensionValidationDiagnostic{
						File:    file,
						Line:    tok.line,
						Column:  tok.col,
						Code:    "lua_string_stdlib",
						Message: fmt.Sprintf("Lua's string library (string%s) is omitted in Marasi; use marasi.strings or marasi.regex instead", member),
					})
				case "[":
					warnings = append(warnings, domain.ExtensionValidationDiagnostic{
						File:    file,
						Line:    tok.line,
						Column:  tok.col,
						Code:    "lua_string_stdlib",
						Message: "Lua's string library (string[...]) is omitted in Marasi; use marasi.strings or marasi.regex instead",
					})
				}
			}
			continue
		}

		// 2. Detect string method calls `:match`, `:gsub`, `:gmatch`, `:find`,
		// `:lower`, `:upper`, `:sub` followed by `(`, `{`, or a string literal.
		if tok.kind == luaTokPunct && tok.text == ":" && i+2 < len(tokens) {
			methodTok := tokens[i+1]
			callTok := tokens[i+2]
			if methodTok.kind != luaTokIdent {
				continue
			}
			if _, warned := warnedStringMethods[methodTok.text]; !warned {
				continue
			}
			isCall := callTok.kind == luaTokString || (callTok.kind == luaTokPunct && (callTok.text == "(" || callTok.text == "{"))
			if !isCall {
				continue
			}
			// Ignore valid calls on marasi.strings:* and marasi.regex:*.
			if i >= 3 &&
				tokens[i-3].kind == luaTokIdent && tokens[i-3].text == "marasi" &&
				tokens[i-2].kind == luaTokPunct && tokens[i-2].text == "." &&
				tokens[i-1].kind == luaTokIdent && (tokens[i-1].text == "strings" || tokens[i-1].text == "regex") {
				continue
			}
			// Ignore :match / :find on a local variable compiled with marasi.regex:compile.
			if (methodTok.text == "match" || methodTok.text == "find") &&
				i >= 1 && tokens[i-1].kind == luaTokIdent && regexVars[tokens[i-1].text] {
				if i < 2 || tokens[i-2].kind != luaTokPunct || (tokens[i-2].text != "." && tokens[i-2].text != ":") {
					continue
				}
			}

			warnings = append(warnings, domain.ExtensionValidationDiagnostic{
				File:    file,
				Line:    tok.line,
				Column:  tok.col,
				Code:    "lua_string_method",
				Message: fmt.Sprintf("Lua string method :%s() is unavailable because Lua's string library is omitted; use marasi.strings or marasi.regex instead", methodTok.text),
			})
		}
	}

	return warnings
}

func tokenizeLua(src string) []luaToken {
	var tokens []luaToken
	n := len(src)
	i := 0
	line := 1
	col := 1

	advance := func() byte {
		ch := src[i]
		i++
		if ch == '\n' {
			line++
			col = 1
		} else {
			col++
		}
		return ch
	}

	// matchLongBracket checks if src[i:] begins with `[=*[` and returns the
	// number of `=` signs (or -1 if not a long bracket opener).
	matchLongBracket := func(pos int) int {
		if pos >= n || src[pos] != '[' {
			return -1
		}
		j := pos + 1
		for j < n && src[j] == '=' {
			j++
		}
		if j < n && src[j] == '[' {
			return j - (pos + 1)
		}
		return -1
	}

	skipLongBracket := func(eqCount int) {
		// Consume opening `[=*[`
		for range eqCount + 2 {
			if i < n {
				advance()
			}
		}
		for i < n {
			if src[i] == ']' {
				j := i + 1
				for j < n && src[j] == '=' && j-(i+1) < eqCount {
					j++
				}
				if j-(i+1) == eqCount && j < n && src[j] == ']' {
					for range eqCount + 2 {
						advance()
					}
					return
				}
			}
			advance()
		}
	}

	for i < n {
		ch := src[i]

		// Whitespace
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' || ch == '\v' {
			advance()
			continue
		}

		// Comments: `--` or `--[=*[...]=*]`
		if ch == '-' && i+1 < n && src[i+1] == '-' {
			advance()
			advance()
			if eq := matchLongBracket(i); eq >= 0 {
				skipLongBracket(eq)
			} else {
				for i < n && src[i] != '\n' {
					advance()
				}
			}
			continue
		}

		// Short string literals: "..." or '...'
		if ch == '"' || ch == '\'' {
			startLine, startCol := line, col
			quote := advance()
			for i < n {
				c := advance()
				if c == '\\' && i < n {
					advance()
					continue
				}
				if c == quote || c == '\n' {
					break
				}
			}
			tokens = append(tokens, luaToken{kind: luaTokString, line: startLine, col: startCol})
			continue
		}

		// Long bracket strings: [=*[...]=*]
		if eq := matchLongBracket(i); eq >= 0 {
			startLine, startCol := line, col
			skipLongBracket(eq)
			tokens = append(tokens, luaToken{kind: luaTokString, line: startLine, col: startCol})
			continue
		}

		// Identifiers
		if isLuaIdentStart(ch) {
			start := i
			startLine, startCol := line, col
			advance()
			for i < n && isLuaIdentContinue(src[i]) {
				advance()
			}
			tokens = append(tokens, luaToken{
				kind: luaTokIdent,
				text: src[start:i],
				line: startLine,
				col:  startCol,
			})
			continue
		}

		// Multi-char or single-char punctuation
		startLine, startCol := line, col
		if ch == '.' && i+1 < n && src[i+1] == '.' {
			advance()
			advance()
			if i < n && src[i] == '.' {
				advance()
				tokens = append(tokens, luaToken{kind: luaTokPunct, text: "...", line: startLine, col: startCol})
			} else {
				tokens = append(tokens, luaToken{kind: luaTokPunct, text: "..", line: startLine, col: startCol})
			}
			continue
		}
		advance()
		tokens = append(tokens, luaToken{kind: luaTokPunct, text: string(ch), line: startLine, col: startCol})
	}

	return tokens
}

func isLuaIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isLuaIdentContinue(ch byte) bool {
	return isLuaIdentStart(ch) || (ch >= '0' && ch <= '9')
}
