package extensions

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// WorkshopScriptOptions configures one ad-hoc Workshop Bench script execution.
type WorkshopScriptOptions struct {
	Timeout        time.Duration
	TrackExecution func() func()
}

// WorkshopScriptResult is the outcome of one Workshop Bench script run.
type WorkshopScriptResult struct {
	Status    domain.WorkshopRunStatus
	Result    any
	Error     string
	Logs      []domain.WorkshopLogEntry
	Duration  time.Duration
	StartedAt time.Time
}

// WorkshopHookOptions configures an ephemeral Bench hook runtime.
type WorkshopHookOptions struct {
	ID             uuid.UUID
	ParentContext  context.Context
	TrackExecution func() func()
	OnLog          func(ExtensionLog) error
	OnHookResult   func(domain.ExtensionHook, error)
	HooksBudget    time.Duration
}

func allWorkshopScriptPermissions() map[domain.ExtensionPermission]bool {
	perms := make(map[domain.ExtensionPermission]bool)
	for _, info := range domain.ExtensionPermissionCatalog() {
		perms[info.Key] = true
	}
	return perms
}

func workshopHookPermissions() map[domain.ExtensionPermission]bool {
	return map[domain.ExtensionPermission]bool{
		domain.PermissionHooksRead:     true,
		domain.PermissionHooksWrite:    true,
		domain.PermissionNetwork:       true,
		domain.PermissionScopeRead:     true,
		domain.PermissionWaypointsRead: true,
	}
}

// RunWorkshopScript executes code in a fresh, cancellable Routes-like VM with
// full project and network permissions, capturing print/log output and the
// JSON-compatible return value.
func RunWorkshopScript(ctx context.Context, proxy ProxyService, code string, opts WorkshopScriptOptions) WorkshopScriptResult {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = domain.DefaultWorkshopRunTimeout
	}

	startedAt := time.Now().UTC()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var logsMu sync.Mutex
	logs := make([]domain.WorkshopLogEntry, 0)
	appendLog := func(entry domain.WorkshopLogEntry) {
		logsMu.Lock()
		defer logsMu.Unlock()
		if len(logs) >= domain.MaxWorkshopRunLogs {
			return
		}
		if entry.Time.IsZero() {
			entry.Time = time.Now().UTC()
		}
		entry.Text = truncateUTF8Bytes(entry.Text, MaxExtensionLogLineBytes)
		logs = append(logs, entry)
	}

	rt := &Runtime{
		Data:           &domain.Extension{ID: uuid.Nil, Name: "workshop", Enabled: true},
		service:        proxy,
		workshop:       true,
		TrackExecution: opts.TrackExecution,
		OnLog: func(entry ExtensionLog) error {
			appendLog(domain.WorkshopLogEntry{
				Time:   entry.Time,
				Level:  domain.WorkshopLogLevel(entry.Level),
				Source: domain.WorkshopLogSource(entry.Source),
				Text:   entry.Text,
			})
			return nil
		},
	}
	rt.SetParentExecutionContext(runCtx)

	l := lua.NewState()
	openStandardLibraries(l)

	gen := &vmGeneration{
		installationID: uuid.Nil,
		packageID:      "workshop",
		grantedPerms:   allWorkshopScriptPermissions(),
		ctx:            runCtx,
		cancel:         cancel,
		state:          NewExtensionState(),
	}
	vm := &vmInstance{
		runtime: rt,
		gen:     gen,
		kind:    VMRoutes,
		state:   l,
		lock:    newVMLock(0),
	}
	gen.routesVM = vm
	rt.registerPackagedVMAPI(vm, proxy)
	rt.swapGeneration(gen)

	finish := func(status domain.WorkshopRunStatus, result any, errMsg string) WorkshopScriptResult {
		// Allow any in-flight send_async callbacks spawned by the script to complete
		// before tearing down the generation when the run succeeded.
		if status == domain.WorkshopRunStatusOK {
			rt.WaitExecution()
		}
		cancel()
		rt.UnloadVM()
		logsMu.Lock()
		copiedLogs := make([]domain.WorkshopLogEntry, len(logs))
		copy(copiedLogs, logs)
		logsMu.Unlock()
		return WorkshopScriptResult{
			Status:    status,
			Result:    result,
			Error:     errMsg,
			Logs:      copiedLogs,
			Duration:  time.Since(startedAt),
			StartedAt: startedAt,
		}
	}

	if err := lua.LoadBuffer(l, code, "@workshop.lua", "t"); err != nil {
		luaErr := popLuaError(l, err)
		appendLog(domain.WorkshopLogEntry{
			Level:  domain.WorkshopLogLevelError,
			Source: domain.WorkshopLogSourceScript,
			Text:   luaErr.Error(),
		})
		return finish(domain.WorkshopRunStatusError, nil, luaErr.Error())
	}

	endExec := rt.beginVMExecution(runCtx, vm, false)
	callErr := l.ProtectedCall(0, 1, 0)
	wasInterrupted := (vm.active != nil && vm.active.interrupted) || runCtx.Err() != nil
	endExec()

	if ctx.Err() != nil {
		return finish(domain.WorkshopRunStatusStopped, nil, "script run stopped")
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		msg := fmt.Sprintf("script run timed out after %s", timeout)
		appendLog(domain.WorkshopLogEntry{
			Level:  domain.WorkshopLogLevelError,
			Source: domain.WorkshopLogSourceScript,
			Text:   msg,
		})
		return finish(domain.WorkshopRunStatusError, nil, msg)
	}
	if callErr != nil {
		luaErr := popLuaError(l, callErr)
		if wasInterrupted && ctx.Err() != nil {
			return finish(domain.WorkshopRunStatusStopped, nil, "script run stopped")
		}
		appendLog(domain.WorkshopLogEntry{
			Level:  domain.WorkshopLogLevelError,
			Source: domain.WorkshopLogSourceScript,
			Text:   luaErr.Error(),
		})
		return finish(domain.WorkshopRunStatusError, nil, luaErr.Error())
	}

	val, err := luaToJSONValue(l, -1, false)
	if err != nil {
		msg := fmt.Sprintf("script returned non-JSON value: %s", err.Error())
		appendLog(domain.WorkshopLogEntry{
			Level:  domain.WorkshopLogLevelError,
			Source: domain.WorkshopLogSourceScript,
			Text:   msg,
		})
		return finish(domain.WorkshopRunStatusError, nil, msg)
	}
	return finish(domain.WorkshopRunStatusOK, val, "")
}

// NewWorkshopHookRuntime evaluates a Bench hook Lua chunk expecting a returned
// { request, response, ws_message, stream_message } table and returns a live
// ephemeral Hook VM runtime granted full hook capabilities (hooks:write + network).
func NewWorkshopHookRuntime(ctx context.Context, proxy ProxyService, code string, opts WorkshopHookOptions) (*Runtime, []domain.ExtensionHook, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	evalCtx, evalCancel := context.WithTimeout(ctx, DefaultModuleEvalBudget)
	defer evalCancel()

	hooksState, liveHooks, err := loadHooksModuleIntoVM(evalCtx, code, nil)
	if err != nil {
		return nil, nil, err
	}

	hookID := opts.ID
	if hookID == uuid.Nil {
		hookID, err = uuid.NewV7()
		if err != nil {
			return nil, nil, fmt.Errorf("generating workshop hook id: %w", err)
		}
	}

	parent := opts.ParentContext
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	genCtx, genCancel := context.WithCancel(parent)

	hooksExports := make(map[domain.ExtensionHook]bool, len(liveHooks))
	for _, h := range liveHooks {
		hooksExports[h] = true
	}

	rt := &Runtime{
		Data:           &domain.Extension{ID: hookID, Name: "workshop", Enabled: true},
		service:        proxy,
		workshop:       true,
		TrackExecution: opts.TrackExecution,
		OnLog:          opts.OnLog,
		OnHookResult:   opts.OnHookResult,
	}
	if opts.HooksBudget > 0 {
		rt.SetHooksBudget(opts.HooksBudget)
	}
	rt.SetParentExecutionContext(parent)

	gen := &vmGeneration{
		installationID: hookID,
		packageID:      "workshop",
		grantedPerms:   workshopHookPermissions(),
		ctx:            genCtx,
		cancel:         genCancel,
		hooksExports:   hooksExports,
		routesMeta:     map[string]domain.ExtensionIndexRoute{},
		state:          NewExtensionState(),
	}
	vm := &vmInstance{
		runtime: rt,
		gen:     gen,
		kind:    VMHooks,
		state:   hooksState,
		lock:    newVMLock(0),
	}
	rt.registerPackagedVMAPI(vm, proxy)
	gen.hooksVM = vm
	rt.swapGeneration(gen)
	return rt, liveHooks, nil
}
