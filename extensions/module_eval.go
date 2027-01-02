package extensions

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/domain"
)

// DefaultModuleEvalBudget bounds pure Lua module evaluation for hooks.lua,
// routes.lua, and lib/**/*.lua (1 second CPU debug-hook budget).
const DefaultModuleEvalBudget = time.Second

const packageLoadedRegistryKey = "marasi_package_loaded"

type moduleEvalConfig struct {
	budget time.Duration
}

// ModuleEvalOption customizes pure module evaluation behavior.
type ModuleEvalOption func(*moduleEvalConfig)

// WithModuleEvalBudget overrides the default 1-second CPU budget for pure
// module evaluation.
func WithModuleEvalBudget(d time.Duration) ModuleEvalOption {
	return func(cfg *moduleEvalConfig) {
		if d > 0 {
			cfg.budget = d
		}
	}
}

// EvaluatedModules holds the extracted exports and diagnostics from pure
// evaluation of an extension package's Lua modules.
type EvaluatedModules struct {
	Hooks     []domain.ExtensionHook
	Routes    map[string]domain.ExtensionIndexRoute
	OnLoad    bool
	HasHooks  bool
	HasRoutes bool
	Errors    []domain.ExtensionValidationDiagnostic
	Warnings  []domain.ExtensionValidationDiagnostic
}

// Index returns the computed ExtensionIndex when hooks.lua or routes.lua is
// present (or nil for packages with no Lua entry modules).
func (e *EvaluatedModules) Index() *domain.ExtensionIndex {
	if e == nil || (!e.HasHooks && !e.HasRoutes) {
		return nil
	}
	hooks := e.Hooks
	if hooks == nil {
		hooks = []domain.ExtensionHook{}
	}
	routes := e.Routes
	if routes == nil {
		routes = map[string]domain.ExtensionIndexRoute{}
	}
	return &domain.ExtensionIndex{
		Hooks:  slices.Clone(hooks),
		Routes: cloneRoutes(routes),
		OnLoad: e.OnLoad,
	}
}

func cloneRoutes(in map[string]domain.ExtensionIndexRoute) map[string]domain.ExtensionIndexRoute {
	out := make(map[string]domain.ExtensionIndexRoute, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ResolvePackageModulePath maps a Lua require("a.b") module name strictly to
// "lib/a/b.lua", rejecting path traversal, absolute paths, slashes, empty
// segments, and NUL bytes.
func ResolvePackageModulePath(moduleName string) (string, error) {
	if moduleName == "" {
		return "", fmt.Errorf("invalid module name %q: must not be empty", moduleName)
	}
	if strings.ContainsAny(moduleName, "/\\\x00:") {
		return "", fmt.Errorf("invalid module name %q: path separators and special characters are not allowed", moduleName)
	}
	if strings.HasPrefix(moduleName, ".") || strings.HasSuffix(moduleName, ".") {
		return "", fmt.Errorf("invalid module name %q: leading or trailing dot is not allowed", moduleName)
	}
	segments := strings.Split(moduleName, ".")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid module name %q: invalid segment", moduleName)
		}
	}
	filePath := "lib/" + strings.Join(segments, "/") + ".lua"
	if err := domain.ValidateExtensionPackagePath(filePath); err != nil {
		return "", fmt.Errorf("invalid module name %q: %v", moduleName, err)
	}
	return filePath, nil
}

// RegisterPackageRequire installs package-local require(name) and per-VM
// package.loaded caching on l, resolving require("a.b") strictly to
// lib/a/b.lua from libFiles and rejecting traversal, absolute paths, missing
// modules, and circular requires.
func RegisterPackageRequire(l *lua.State, libFiles map[string][]byte) {
	registerPackageRequire(l, libFiles, nil)
}

func registerPackageRequire(l *lua.State, libFiles map[string][]byte, visited map[string]bool) {
	// Store the loaded table in the Lua registry and expose the same table at
	// global package.loaded so per-VM caching is visible to Lua code.
	l.NewTable()
	l.PushValue(-1)
	l.SetField(lua.RegistryIndex, packageLoadedRegistryKey)

	l.NewTable()
	l.PushValue(-2)
	l.SetField(-2, "loaded")
	l.SetGlobal("package")
	l.Pop(1)

	loading := make(map[string]bool)
	var stack []string

	l.Register("require", func(l *lua.State) int {
		name := lua.CheckString(l, 1)
		filePath, err := ResolvePackageModulePath(name)
		if err != nil {
			lua.Errorf(l, "%s", fmt.Sprintf("require: %s", err.Error()))
			return 0
		}

		// Return cached module if already loaded in this VM.
		l.Field(lua.RegistryIndex, packageLoadedRegistryKey)
		l.Field(-1, name)
		if !l.IsNil(-1) && l.ToBoolean(-1) {
			l.Remove(-2)
			return 1
		}
		l.Pop(2)

		if loading[name] {
			chain := append(slices.Clone(stack), name)
			lua.Errorf(l, "%s", fmt.Sprintf("require: circular require detected: %s", strings.Join(chain, " -> ")))
			return 0
		}

		src, exists := libFiles[filePath]
		if !exists {
			lua.Errorf(l, "%s", fmt.Sprintf("require: module %q not found (%s)", name, filePath))
			return 0
		}

		if visited != nil {
			visited[filePath] = true
		}

		loading[name] = true
		stack = append(stack, name)
		defer func() {
			delete(loading, name)
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}()

		if err := lua.LoadBuffer(l, string(src), "@"+filePath, "t"); err != nil {
			luaErr := popLuaError(l, err)
			lua.Errorf(l, "%s", "syntax error: "+luaErr.Error())
			return 0
		}

		l.PushString(name)
		l.Call(1, 1)

		// Cache returned value (or true when module returned nil) in package.loaded.
		l.Field(lua.RegistryIndex, packageLoadedRegistryKey)
		if !l.IsNil(-2) {
			l.PushValue(-2)
			l.SetField(-2, name)
		} else {
			l.Field(-1, name)
			if l.IsNil(-1) {
				l.Pop(1)
				l.PushBoolean(true)
				l.SetField(-2, name)
			} else {
				l.Pop(1)
			}
		}
		l.Field(-1, name)
		l.Remove(-2) // pop loaded table
		l.Remove(-2) // pop original return value
		return 1
	})
}

// openPureModuleLibraries opens the sandboxed pure Lua stdlib subset plus the
// pure marasi.* helper libraries (strings, regex, encoding.*, crypto.*, pure
// utils, random, null, empty_object, bytes), with no privileged marasi methods
// and no print function.
func openPureModuleLibraries(l *lua.State) {
	openStandardLibraries(l)
	l.PushNil()
	l.SetGlobal("print")
	registerPureMarasiLibrary(l)
}

// registerPureMarasiLibrary binds the read-only pure marasi.* libraries for
// top-level module evaluation (both pack-time validation and VM load) so
// idioms like `local S = marasi.strings` and `marasi.regex:compile(...)` work
// at module top level while privileged APIs remain unavailable.
func registerPureMarasiLibrary(l *lua.State) {
	registerJSONSentinelMetatables(l)
	temp := &Runtime{regState: l}
	RegisterRegexType(temp)
	RegisterURLType(temp)
	RegisterCookieType(temp)

	temp.newLibrary("marasi", []APIFunction{
		{Name: "empty_object", Signature: "() -> any", Summary: "Returns a sentinel value that serializes to JSON {} (since an empty Lua table {} serializes to []).", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			pushEmptyObjectSentinel(l)
			return 1
		}},
		{Name: "bytes", Signature: "(data: string) -> any", Summary: "Wraps raw bytes as a JSON sentinel that encodes to a standard base64 string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			argIdx := 1
			if isMarasiSelf(l, 1) {
				argIdx = 2
			}
			raw := lua.CheckString(l, argIdx)
			pushBytesSentinel(l, []byte(raw))
			return 1
		}},
	})
	pushNullSentinel(l)
	l.SetField(-2, "null")
	l.SetGlobal("marasi")

	registerEncodingLibrary(temp)
	registerCryptoLibrary(temp)
	registerPureUtilsLibrary(temp)
	registerStringsLibrary(temp)
	registerRegexLibrary(temp)
	registerRandomLibrary(temp)

	wrapMarasiReadOnlyProxy(l)
}

// EvaluatePackageModules evaluates hooks.lua, routes.lua, and all lib/**/*.lua
// modules in fresh sandboxed Lua states with pure marasi.* libraries under a
// shared CPU debug-hook budget (default 1s).
func EvaluatePackageModules(ctx context.Context, files map[string][]byte, opts ...ModuleEvalOption) *EvaluatedModules {
	cfg := moduleEvalConfig{budget: DefaultModuleEvalBudget}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	evalCtx, cancel := context.WithTimeout(ctx, cfg.budget)
	defer cancel()

	result := &EvaluatedModules{
		Hooks:    []domain.ExtensionHook{},
		Routes:   map[string]domain.ExtensionIndexRoute{},
		Errors:   []domain.ExtensionValidationDiagnostic{},
		Warnings: []domain.ExtensionValidationDiagnostic{},
	}

	libFiles := make(map[string][]byte)
	var libPaths []string
	for p, content := range files {
		if strings.HasPrefix(p, "lib/") && strings.HasSuffix(p, ".lua") {
			libFiles[p] = content
			libPaths = append(libPaths, p)
		}
	}
	slices.Sort(libPaths)

	visitedLib := make(map[string]bool, len(libPaths))

	if hooksSrc, ok := files["hooks.lua"]; ok {
		result.HasHooks = true
		hooks, errs := evalHooksModule(evalCtx, hooksSrc, libFiles, visitedLib)
		result.Hooks = hooks
		result.Errors = append(result.Errors, errs...)
	}

	if routesSrc, ok := files["routes.lua"]; ok {
		result.HasRoutes = true
		routes, onLoad, errs := evalRoutesModule(evalCtx, routesSrc, libFiles, visitedLib)
		result.Routes = routes
		result.OnLoad = onLoad
		result.Errors = append(result.Errors, errs...)
	}

	// Evaluate any lib/**/*.lua module that was not already executed via require().
	for _, libPath := range libPaths {
		if visitedLib[libPath] {
			continue
		}
		errs := evalLibModule(evalCtx, libPath, libFiles, visitedLib)
		result.Errors = append(result.Errors, errs...)
	}

	return result
}

// evalPureModuleChunk executes a pure Lua chunk in a fresh sandboxed state
// (no marasi global, package-local require, CPU debug-hook budget) and returns
// the state with the chunk's return value on top of the stack.
func evalPureModuleChunk(ctx context.Context, file string, src []byte, libFiles map[string][]byte, visited map[string]bool) (l *lua.State, loadErr bool, timedOut bool, err error) {
	l = lua.NewState()
	openPureModuleLibraries(l)
	registerPackageRequire(l, libFiles, visited)

	var tripped bool
	lua.SetDebugHook(l, func(l *lua.State, _ lua.Debug) {
		if err := ctx.Err(); err != nil {
			tripped = true
			// Tighten hook frequency so pcall cannot swallow the timeout.
			lua.SetDebugHook(l, lua.DebugHook(l), lua.MaskCount, 1)
			lua.Errorf(l, "module evaluation interrupted: %s", err.Error())
		}
	}, lua.MaskCount, 1000)
	defer lua.SetDebugHook(l, nil, 0, 0)

	if err := lua.LoadBuffer(l, string(src), "@"+file, "t"); err != nil {
		return nil, true, false, popLuaError(l, err)
	}
	if err := l.ProtectedCall(0, 1, 0); err != nil {
		luaErr := popLuaError(l, err)
		return nil, false, tripped || ctx.Err() != nil, luaErr
	}
	if tripped || ctx.Err() != nil {
		return nil, false, true, nil
	}
	return l, false, false, nil
}

func runSandboxedChunk(ctx context.Context, file string, src []byte, libFiles map[string][]byte, visited map[string]bool, inspect func(*lua.State) []domain.ExtensionValidationDiagnostic) []domain.ExtensionValidationDiagnostic {
	l, loadErr, timedOut, err := evalPureModuleChunk(ctx, file, src, libFiles, visited)
	if timedOut {
		msg := "module evaluation exceeded CPU budget"
		if err != nil {
			msg = fmt.Sprintf("module evaluation exceeded CPU budget: %s", err.Error())
		}
		return []domain.ExtensionValidationDiagnostic{{
			File:    file,
			Code:    "eval_timeout",
			Message: msg,
		}}
	}
	if err != nil {
		rawMsg := err.Error()
		code := "lua_runtime_error"
		if loadErr || strings.Contains(rawMsg, "syntax error:") {
			code = "lua_syntax_error"
		} else if strings.Contains(rawMsg, "require:") {
			code = "require_error"
		}
		return []domain.ExtensionValidationDiagnostic{
			luaDiagnostic(file, code, rawMsg),
		}
	}
	if inspect != nil {
		return inspect(l)
	}
	return nil
}

func canonicalHookNamesJoined() string {
	hooks := domain.CanonicalExtensionHooks()
	names := make([]string, len(hooks))
	for i, h := range hooks {
		names[i] = string(h)
	}
	return strings.Join(names, ", ")
}

// inspectHooksExportTable validates the table on top of l returned by hooks.lua.
// Both hooks and diagnostics are returned in deterministic sorted order.
func inspectHooksExportTable(l *lua.State) ([]domain.ExtensionHook, []domain.ExtensionValidationDiagnostic) {
	if l.TypeOf(-1) != lua.TypeTable {
		return []domain.ExtensionHook{}, []domain.ExtensionValidationDiagnostic{{
			File:    "hooks.lua",
			Code:    "invalid_hooks_export",
			Message: fmt.Sprintf("hooks.lua must return a table, got %s", l.TypeOf(-1).String()),
		}}
	}
	hooks := []domain.ExtensionHook{}
	var diags []domain.ExtensionValidationDiagnostic
	tableIdx := l.Top()
	l.PushNil()
	for l.Next(tableIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "hooks.lua",
				Code:    "invalid_hook_key",
				Message: fmt.Sprintf("hooks.lua keys must be strings, got %s", l.TypeOf(-2).String()),
			})
			l.Pop(1)
			continue
		}
		rawKey, _ := l.ToString(-2)
		hook := domain.ExtensionHook(rawKey)
		if !domain.ValidExtensionHook(hook) {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "hooks.lua",
				Code:    "unknown_hook",
				Message: fmt.Sprintf("unknown hook %q; allowed hooks are %s", rawKey, canonicalHookNamesJoined()),
			})
			l.Pop(1)
			continue
		}
		if l.TypeOf(-1) != lua.TypeFunction {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "hooks.lua",
				Code:    "invalid_hook_handler",
				Message: fmt.Sprintf("hook %q must be a function, got %s", rawKey, l.TypeOf(-1).String()),
			})
			l.Pop(1)
			continue
		}
		hooks = append(hooks, hook)
		l.Pop(1)
	}
	slices.Sort(hooks)
	sortDiagnostics(diags)
	return hooks, diags
}

// inspectRoutesExportTable validates the table at tableIdx returned by routes.lua.
// When handlersIdx > 0, valid route handler functions are stored into the table
// at handlersIdx keyed by route name, and an optional on_load lifecycle handler
// is stored in the Lua registry under routesOnLoadRegistryKey (excluded from
// handlersIdx and routes). Diagnostics are returned sorted deterministically.
func inspectRoutesExportTable(l *lua.State, tableIdx, handlersIdx int) (map[string]domain.ExtensionIndexRoute, bool, []domain.ExtensionValidationDiagnostic) {
	routes := map[string]domain.ExtensionIndexRoute{}
	hasOnLoad := false
	if l.TypeOf(tableIdx) != lua.TypeTable {
		return routes, false, []domain.ExtensionValidationDiagnostic{{
			File:    "routes.lua",
			Code:    "invalid_routes_export",
			Message: fmt.Sprintf("routes.lua must return a table, got %s", l.TypeOf(tableIdx).String()),
		}}
	}
	var diags []domain.ExtensionValidationDiagnostic
	l.PushNil()
	for l.Next(tableIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "routes.lua",
				Code:    "invalid_route_name",
				Message: fmt.Sprintf("routes.lua keys must be strings, got %s", l.TypeOf(-2).String()),
			})
			l.Pop(1)
			continue
		}
		name, _ := l.ToString(-2)
		if name == domain.ExtensionLifecycleOnLoad {
			valType := l.TypeOf(-1)
			if valType != lua.TypeFunction {
				diags = append(diags, domain.ExtensionValidationDiagnostic{
					File:    "routes.lua",
					Code:    "invalid_lifecycle_handler",
					Message: fmt.Sprintf("lifecycle hook %q must be a function, got %s", name, valType.String()),
				})
			} else {
				hasOnLoad = true
				if handlersIdx > 0 {
					l.PushValue(-1)
					l.SetField(lua.RegistryIndex, routesOnLoadRegistryKey)
				}
			}
			l.Pop(1)
			continue
		}
		if err := domain.ValidateExtensionRouteName(name); err != nil {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "routes.lua",
				Code:    "invalid_route_name",
				Message: err.Error(),
			})
			l.Pop(1)
			continue
		}

		valType := l.TypeOf(-1)
		switch valType {
		case lua.TypeFunction:
			routes[name] = domain.ExtensionIndexRoute{ReadOnly: false, Description: ""}
			if handlersIdx > 0 {
				l.PushValue(-1)
				l.SetField(handlersIdx, name)
			}
		case lua.TypeTable:
			routeDef, routeErrs := parseRouteDescriptorTable(l, name, l.Top())
			if len(routeErrs) > 0 {
				diags = append(diags, routeErrs...)
			} else {
				routes[name] = routeDef
				if handlersIdx > 0 {
					l.Field(-1, "handler")
					l.SetField(handlersIdx, name)
				}
			}
		default:
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "routes.lua",
				Code:    "invalid_route_definition",
				Message: fmt.Sprintf("route %q must be a function or route definition table, got %s", name, valType.String()),
			})
		}
		l.Pop(1)
	}
	sortDiagnostics(diags)
	return routes, hasOnLoad, diags
}

func evalHooksModule(ctx context.Context, src []byte, libFiles map[string][]byte, visited map[string]bool) ([]domain.ExtensionHook, []domain.ExtensionValidationDiagnostic) {
	hooks := []domain.ExtensionHook{}
	errs := runSandboxedChunk(ctx, "hooks.lua", src, libFiles, visited, func(l *lua.State) []domain.ExtensionValidationDiagnostic {
		var diags []domain.ExtensionValidationDiagnostic
		hooks, diags = inspectHooksExportTable(l)
		return diags
	})
	return hooks, errs
}

func evalRoutesModule(ctx context.Context, src []byte, libFiles map[string][]byte, visited map[string]bool) (map[string]domain.ExtensionIndexRoute, bool, []domain.ExtensionValidationDiagnostic) {
	routes := map[string]domain.ExtensionIndexRoute{}
	hasOnLoad := false
	errs := runSandboxedChunk(ctx, "routes.lua", src, libFiles, visited, func(l *lua.State) []domain.ExtensionValidationDiagnostic {
		var diags []domain.ExtensionValidationDiagnostic
		routes, hasOnLoad, diags = inspectRoutesExportTable(l, l.Top(), 0)
		return diags
	})
	return routes, hasOnLoad, errs
}

func parseRouteDescriptorTable(l *lua.State, routeName string, tableIdx int) (domain.ExtensionIndexRoute, []domain.ExtensionValidationDiagnostic) {
	var (
		def        domain.ExtensionIndexRoute
		hasHandler bool
		diags      []domain.ExtensionValidationDiagnostic
	)

	l.PushNil()
	for l.Next(tableIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "routes.lua",
				Code:    "invalid_route_definition",
				Message: fmt.Sprintf("route %q definition keys must be strings, got %s", routeName, l.TypeOf(-2).String()),
			})
			l.Pop(1)
			continue
		}
		field, _ := l.ToString(-2)
		switch field {
		case "handler":
			if l.TypeOf(-1) != lua.TypeFunction {
				diags = append(diags, domain.ExtensionValidationDiagnostic{
					File:    "routes.lua",
					Code:    "invalid_route_handler",
					Message: fmt.Sprintf("route %q field \"handler\" must be a function, got %s", routeName, l.TypeOf(-1).String()),
				})
			} else {
				hasHandler = true
			}
		case "readonly":
			if l.TypeOf(-1) != lua.TypeBoolean {
				diags = append(diags, domain.ExtensionValidationDiagnostic{
					File:    "routes.lua",
					Code:    "invalid_route_definition",
					Message: fmt.Sprintf("route %q field \"readonly\" must be a boolean, got %s", routeName, l.TypeOf(-1).String()),
				})
			} else {
				def.ReadOnly = l.ToBoolean(-1)
			}
		case "description":
			if l.TypeOf(-1) != lua.TypeString {
				diags = append(diags, domain.ExtensionValidationDiagnostic{
					File:    "routes.lua",
					Code:    "invalid_route_definition",
					Message: fmt.Sprintf("route %q field \"description\" must be a string, got %s", routeName, l.TypeOf(-1).String()),
				})
			} else {
				desc, _ := l.ToString(-1)
				def.Description = desc
			}
		default:
			diags = append(diags, domain.ExtensionValidationDiagnostic{
				File:    "routes.lua",
				Code:    "unknown_route_key",
				Message: fmt.Sprintf("route %q has unknown field %q; allowed fields are handler, readonly, description", routeName, field),
			})
		}
		l.Pop(1)
	}

	if !hasHandler {
		diags = append(diags, domain.ExtensionValidationDiagnostic{
			File:    "routes.lua",
			Code:    "missing_route_handler",
			Message: fmt.Sprintf("route %q definition table must include a \"handler\" function", routeName),
		})
	}
	sortDiagnostics(diags)
	return def, diags
}

func evalLibModule(ctx context.Context, libPath string, libFiles map[string][]byte, visited map[string]bool) []domain.ExtensionValidationDiagnostic {
	if modName, ok := moduleNameFromLibPath(libPath); ok {
		// Load via require(modName) so circular requires starting from this
		// un-required module are also detected.
		bootstrap := fmt.Sprintf("return require(%q)", modName)
		return runSandboxedChunk(ctx, libPath, []byte(bootstrap), libFiles, visited, nil)
	}
	visited[libPath] = true
	return runSandboxedChunk(ctx, libPath, libFiles[libPath], libFiles, visited, nil)
}

func moduleNameFromLibPath(libPath string) (string, bool) {
	rest, ok := strings.CutPrefix(libPath, "lib/")
	if !ok {
		return "", false
	}
	rest, ok = strings.CutSuffix(rest, ".lua")
	if !ok || rest == "" {
		return "", false
	}
	// If any segment contains a literal '.', dot-separated require cannot
	// round-trip back to the exact file path.
	if strings.ContainsRune(rest, '.') {
		return "", false
	}
	modName := strings.ReplaceAll(rest, "/", ".")
	resolved, err := ResolvePackageModulePath(modName)
	if err != nil || resolved != libPath {
		return "", false
	}
	return modName, true
}

func luaDiagnostic(defaultFile, code, rawMsg string) domain.ExtensionValidationDiagnostic {
	file := defaultFile
	line := 0
	msg := rawMsg

	// Strip outer bootstrap wrapper prefix if an inner chunk error (like
	// "syntax error: lib/broken.lua:1: ...") is embedded inside it.
	if idx := strings.Index(msg, "syntax error: "); idx >= 0 {
		msg = strings.TrimSpace(msg[idx+len("syntax error: "):])
	}

	// go-lua formats chunk errors loaded with "@<path>" as "<path>:<line>: <msg>".
	if firstColon := strings.IndexByte(msg, ':'); firstColon > 0 {
		candidateFile := msg[:firstColon]
		rest := msg[firstColon+1:]
		if secondColon := strings.IndexByte(rest, ':'); secondColon > 0 {
			if parsedLine, err := strconv.Atoi(rest[:secondColon]); err == nil && parsedLine > 0 {
				if candidateFile == "hooks.lua" || candidateFile == "routes.lua" || strings.HasPrefix(candidateFile, "lib/") {
					file = candidateFile
					line = parsedLine
					msg = strings.TrimSpace(rest[secondColon+1:])
				}
			}
		}
	}

	return domain.ExtensionValidationDiagnostic{
		File:    file,
		Line:    line,
		Code:    code,
		Message: msg,
	}
}

func sortDiagnostics(diags []domain.ExtensionValidationDiagnostic) {
	slices.SortFunc(diags, func(a, b domain.ExtensionValidationDiagnostic) int {
		if a.File != b.File {
			return strings.Compare(a.File, b.File)
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		if a.Column != b.Column {
			return a.Column - b.Column
		}
		if a.Code != b.Code {
			return strings.Compare(a.Code, b.Code)
		}
		return strings.Compare(a.Message, b.Message)
	})
}
