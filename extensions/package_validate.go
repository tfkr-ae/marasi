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
	var liveHooks []domain.ExtensionHook
	var liveRoutes map[string]domain.ExtensionIndexRoute
	var liveOnLoad bool
	if live != nil {
		liveHooks = live.Hooks
		liveRoutes = live.Routes
		liveOnLoad = live.OnLoad
	}

	var diags []domain.ExtensionValidationDiagnostic

	declaredHooks := slices.Clone(declared.Hooks)
	slices.Sort(declaredHooks)
	sortedLiveHooks := slices.Clone(liveHooks)
	slices.Sort(sortedLiveHooks)

	declaredHookSet := make(map[domain.ExtensionHook]struct{}, len(declaredHooks))
	for _, h := range declaredHooks {
		declaredHookSet[h] = struct{}{}
	}
	liveHookSet := make(map[domain.ExtensionHook]struct{}, len(sortedLiveHooks))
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

	if liveOnLoad && !declared.OnLoad {
		diags = append(diags, domain.ExtensionValidationDiagnostic{
			File:    "index.json",
			Code:    "index_mismatch",
			Message: "routes.lua exports on_load lifecycle hook which is missing from index.json",
		})
	} else if !liveOnLoad && declared.OnLoad {
		diags = append(diags, domain.ExtensionValidationDiagnostic{
			File:    "index.json",
			Code:    "index_mismatch",
			Message: "index.json declares on_load lifecycle hook which is not exported by routes.lua",
		})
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
				Code:    "invalid_rig_manifest",
				Message: err.Error(),
			})
		} else {
			manifest = parsed
			hasValidMF = true
			res.Manifest = &manifest
			if apiLevel > 0 && !manifest.CompatibleWithAPILevel(apiLevel) {
				res.Errors = append(res.Errors, domain.ExtensionValidationDiagnostic{
					File:    "manifest.json",
					Code:    "incompatible_api_level",
					Message: fmt.Sprintf("rig requires API level %d, but this service speaks API level %d", *manifest.MinAPILevel, apiLevel),
				})
			}
		}
	}

	// 3. Reject hooks.lua without hooks:read or hooks:write in manifest.json.
	_, hasHooksFile := files["hooks.lua"]
	if hasHooksFile && hasValidMF && !manifest.HasHookPermission() {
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
				Code:    "invalid_rig_index",
				Message: err.Error(),
			})
		} else if len(eval.Errors) == 0 {
			live := eval.Index()
			if live == nil {
				live = &domain.ExtensionIndex{
					Hooks:  []domain.ExtensionHook{},
					Routes: map[string]domain.ExtensionIndexRoute{},
				}
			}
			res.Errors = append(res.Errors, CheckIndexParity(&parsedIdx, live)...)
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

	stringsAliases, regexAliases, regexVars := collectLuaHelperBindings(tokens)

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
				isStandaloneLuaIdent(tokens, i-3) && tokens[i-3].text == "marasi" &&
				tokens[i-2].kind == luaTokPunct && tokens[i-2].text == "." &&
				tokens[i-1].kind == luaTokIdent && (tokens[i-1].text == "strings" || tokens[i-1].text == "regex") {
				continue
			}
			// Ignore valid calls on local aliases of marasi.strings or marasi.regex.
			if i >= 1 && isStandaloneLuaIdent(tokens, i-1) &&
				(stringsAliases[tokens[i-1].text] || regexAliases[tokens[i-1].text]) {
				continue
			}
			// Ignore :match / :find on a local variable compiled with marasi.regex:compile
			// (directly or via pcall/xpcall).
			if (methodTok.text == "match" || methodTok.text == "find") &&
				i >= 1 && isStandaloneLuaIdent(tokens, i-1) && regexVars[tokens[i-1].text] {
				continue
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

func isStandaloneLuaIdent(tokens []luaToken, idx int) bool {
	if idx < 0 || idx >= len(tokens) || tokens[idx].kind != luaTokIdent {
		return false
	}
	if idx > 0 && tokens[idx-1].kind == luaTokPunct && (tokens[idx-1].text == "." || tokens[idx-1].text == ":") {
		return false
	}
	return true
}

// collectLuaHelperBindings tracks local/variable aliases to marasi.strings and
// marasi.regex, as well as variables assigned compiled regexes directly or via
// pcall/xpcall, so scanLuaStringWarnings avoids false positives on them.
func collectLuaHelperBindings(tokens []luaToken) (stringsAliases, regexAliases, regexVars map[string]bool) {
	stringsAliases = make(map[string]bool)
	regexAliases = make(map[string]bool)
	regexCompileAliases := make(map[string]bool)
	regexVars = make(map[string]bool)

	// Pass 1: collect aliases of marasi.strings, marasi.regex, and marasi.regex.compile.
	for i := 0; i < len(tokens); i++ {
		if tokens[i].kind != luaTokPunct || tokens[i].text != "=" {
			continue
		}
		// Skip relational operators (==, ~=, <=, >=) where '=' is adjacent to another '=' or '~'/'<'/'>'.
		if i > 0 && tokens[i-1].kind == luaTokPunct && (tokens[i-1].text == "=" || tokens[i-1].text == "~" || tokens[i-1].text == "<" || tokens[i-1].text == ">") {
			continue
		}
		if i+1 < len(tokens) && tokens[i+1].kind == luaTokPunct && tokens[i+1].text == "=" {
			continue
		}
		lhs := parseSimpleAssignmentLHS(tokens, i)
		if len(lhs) == 0 {
			continue
		}
		rhsStarts := splitAssignmentRHSStarts(tokens, i+1, len(lhs))
		for k, name := range lhs {
			if k >= len(rhsStarts) {
				break
			}
			pos := rhsStarts[k]
			switch {
			case matchMarasiSublibAlias(tokens, pos, "strings"):
				stringsAliases[name] = true
			case matchMarasiSublibAlias(tokens, pos, "regex"):
				regexAliases[name] = true
			case matchRegexCompileRef(tokens, pos, regexAliases, false):
				regexCompileAliases[name] = true
			}
		}
	}

	// Pass 2: collect compiled regex variables (direct or wrapped in pcall/xpcall).
	for i := 0; i < len(tokens); i++ {
		if tokens[i].kind != luaTokPunct || tokens[i].text != "=" {
			continue
		}
		if i > 0 && tokens[i-1].kind == luaTokPunct && (tokens[i-1].text == "=" || tokens[i-1].text == "~" || tokens[i-1].text == "<" || tokens[i-1].text == ">") {
			continue
		}
		if i+1 < len(tokens) && tokens[i+1].kind == luaTokPunct && tokens[i+1].text == "=" {
			continue
		}
		lhs := parseSimpleAssignmentLHS(tokens, i)
		if len(lhs) == 0 {
			continue
		}
		rhsPos := i + 1
		if rhsPos >= len(tokens) {
			continue
		}

		// Pattern A: `local ok, re = pcall(...)` / `ok, re = xpcall(...)`
		if len(lhs) >= 2 && isStandaloneLuaIdent(tokens, rhsPos) &&
			(tokens[rhsPos].text == "pcall" || tokens[rhsPos].text == "xpcall") &&
			rhsPos+1 < len(tokens) && tokens[rhsPos+1].kind == luaTokPunct && tokens[rhsPos+1].text == "(" {
			if closeIdx := findMatchingParen(tokens, rhsPos+1); closeIdx > rhsPos+1 {
				inner := tokens[rhsPos+2 : closeIdx]
				if pcallReturnsCompiledRegex(inner, regexAliases, regexCompileAliases) {
					regexVars[lhs[1]] = true
				}
			}
			continue
		}

		// Pattern B: direct assignment `[local] re = marasi.regex:compile(...)` or alias form
		rhsStarts := splitAssignmentRHSStarts(tokens, rhsPos, len(lhs))
		for k, name := range lhs {
			if k >= len(rhsStarts) {
				break
			}
			if matchRegexCompileCall(tokens, rhsStarts[k], regexAliases, regexCompileAliases) {
				regexVars[name] = true
			}
		}
	}

	return stringsAliases, regexAliases, regexVars
}

// parseSimpleAssignmentLHS walks backward from an '=' token at eqIdx and
// returns the ordered simple identifier names on the LHS (e.g. `local ok, re`
// -> ["ok", "re"]). Returns nil if the LHS contains non-identifier expressions.
func parseSimpleAssignmentLHS(tokens []luaToken, eqIdx int) []string {
	var rev []string
	j := eqIdx - 1
	for j >= 0 {
		if !isStandaloneLuaIdent(tokens, j) {
			return nil
		}
		rev = append(rev, tokens[j].text)
		j--
		if j >= 0 && tokens[j].kind == luaTokPunct && tokens[j].text == "," {
			j--
			continue
		}
		break
	}
	slices.Reverse(rev)
	return rev
}

// splitAssignmentRHSStarts finds the starting token index of up to maxExprs
// comma-separated top-level RHS expressions beginning at startIdx.
func splitAssignmentRHSStarts(tokens []luaToken, startIdx, maxExprs int) []int {
	if startIdx >= len(tokens) || maxExprs <= 0 {
		return nil
	}
	starts := []int{startIdx}
	if maxExprs == 1 {
		return starts
	}
	depth := 0
	for i := startIdx; i < len(tokens) && len(starts) < maxExprs; i++ {
		tok := tokens[i]
		if tok.kind == luaTokPunct {
			switch tok.text {
			case "(", "{", "[":
				depth++
			case ")", "}", "]":
				if depth == 0 {
					return starts
				}
				depth--
			case ",":
				if depth == 0 && i+1 < len(tokens) {
					starts = append(starts, i+1)
				}
			case ";":
				if depth == 0 {
					return starts
				}
			}
		} else if depth == 0 && tok.kind == luaTokIdent {
			switch tok.text {
			case "local", "return", "if", "for", "while", "repeat", "end", "else", "elseif", "until":
				return starts
			}
		}
	}
	return starts
}

func matchMarasiSublibAlias(tokens []luaToken, pos int, sublib string) bool {
	if pos+2 >= len(tokens) {
		return false
	}
	if !isStandaloneLuaIdent(tokens, pos) || tokens[pos].text != "marasi" ||
		tokens[pos+1].kind != luaTokPunct || tokens[pos+1].text != "." ||
		tokens[pos+2].kind != luaTokIdent || tokens[pos+2].text != sublib {
		return false
	}
	if pos+3 < len(tokens) && tokens[pos+3].kind == luaTokPunct {
		switch tokens[pos+3].text {
		case ".", ":", "(", "[", "{":
			return false
		}
	}
	return true
}

// matchRegexCompileRef checks if tokens[pos:] references marasi.regex.compile /
// marasi.regex:compile / <regexAlias>.compile / <regexAlias>:compile.
// When requireCall is true, the reference must be immediately invoked.
func matchRegexCompileRef(tokens []luaToken, pos int, regexAliases map[string]bool, requireCall bool) bool {
	afterIdx := -1
	if pos+4 < len(tokens) &&
		isStandaloneLuaIdent(tokens, pos) && tokens[pos].text == "marasi" &&
		tokens[pos+1].kind == luaTokPunct && tokens[pos+1].text == "." &&
		tokens[pos+2].kind == luaTokIdent && tokens[pos+2].text == "regex" &&
		tokens[pos+3].kind == luaTokPunct && (tokens[pos+3].text == ":" || tokens[pos+3].text == ".") &&
		tokens[pos+4].kind == luaTokIdent && tokens[pos+4].text == "compile" {
		afterIdx = pos + 5
	} else if pos+2 < len(tokens) &&
		isStandaloneLuaIdent(tokens, pos) && regexAliases[tokens[pos].text] &&
		tokens[pos+1].kind == luaTokPunct && (tokens[pos+1].text == ":" || tokens[pos+1].text == ".") &&
		tokens[pos+2].kind == luaTokIdent && tokens[pos+2].text == "compile" {
		afterIdx = pos + 3
	}
	if afterIdx < 0 {
		return false
	}
	isCall := afterIdx < len(tokens) && (tokens[afterIdx].kind == luaTokString ||
		(tokens[afterIdx].kind == luaTokPunct && (tokens[afterIdx].text == "(" || tokens[afterIdx].text == "{")))
	if requireCall {
		return isCall
	}
	return !isCall
}

func matchRegexCompileCall(tokens []luaToken, pos int, regexAliases, regexCompileAliases map[string]bool) bool {
	if matchRegexCompileRef(tokens, pos, regexAliases, true) {
		return true
	}
	if pos+1 < len(tokens) &&
		isStandaloneLuaIdent(tokens, pos) && regexCompileAliases[tokens[pos].text] &&
		(tokens[pos+1].kind == luaTokString || (tokens[pos+1].kind == luaTokPunct && (tokens[pos+1].text == "(" || tokens[pos+1].text == "{"))) {
		return true
	}
	return false
}

func findMatchingParen(tokens []luaToken, openIdx int) int {
	if openIdx < 0 || openIdx >= len(tokens) || tokens[openIdx].kind != luaTokPunct || tokens[openIdx].text != "(" {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		if tokens[i].kind != luaTokPunct {
			continue
		}
		switch tokens[i].text {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func pcallReturnsCompiledRegex(inner []luaToken, regexAliases, regexCompileAliases map[string]bool) bool {
	if len(inner) == 0 {
		return false
	}
	// Direct function argument: pcall(marasi.regex.compile, marasi.regex, pat)
	// or pcall(R.compile, R, pat) or pcall(compileFn, marasi.regex, pat).
	if matchRegexCompileRef(inner, 0, regexAliases, false) {
		return true
	}
	if isStandaloneLuaIdent(inner, 0) && regexCompileAliases[inner[0].text] {
		return true
	}
	// Anonymous function wrapper: pcall(function() ... return marasi.regex:compile(pat) end)
	if inner[0].kind == luaTokIdent && inner[0].text == "function" {
		for i := 1; i+1 < len(inner); i++ {
			if inner[i].kind == luaTokIdent && inner[i].text == "return" {
				if matchRegexCompileCall(inner, i+1, regexAliases, regexCompileAliases) {
					return true
				}
			}
		}
	}
	return false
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
