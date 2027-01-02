package extensions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	// DefaultHooksBudget is the Lua-run execution budget for one Hooks VM
	// invocation (2 seconds, excluding lock wait time).
	DefaultHooksBudget = 2 * time.Second
	// DefaultRoutesBudget is the execution budget for one Routes VM
	// invocation (30 seconds, also cancelled on client disconnect).
	DefaultRoutesBudget = 30 * time.Second
	// DefaultOnLoadBudget is the startup execution budget for routes.lua's
	// optional on_load lifecycle hook (5 seconds).
	DefaultOnLoadBudget = 5 * time.Second
	// DefaultRoutesMaxWaiters caps queued callers waiting for a busy Routes VM.
	DefaultRoutesMaxWaiters = 16
	// MaxConcurrentAsyncRequests caps concurrent in-flight send_async requests
	// per Extension across its Hooks and Routes VMs.
	MaxConcurrentAsyncRequests = 32

	hooksExportsRegistryKey  = "marasi_hooks_exports"
	routesExportsRegistryKey = "marasi_routes_exports"
	routesOnLoadRegistryKey  = "marasi_routes_on_load"

	// Registry integer slots 1 and 2 are reserved by go-lua (main thread and
	// globals). Sequential integer slots starting at 3 land in the registry's
	// array slice so RawGetInt performs an O(1) slice load with zero allocations.
	vmInstanceRegistrySlot = 3
	hookRegistrySlotBase   = 4
)

const (
	hookSlotRequest = iota
	hookSlotResponse
	hookSlotWSMessage
	hookSlotStreamMessage
	hookSlotCount
)

func canonicalHookIndex(hook domain.ExtensionHook) int {
	switch hook {
	case domain.ExtensionHookRequest:
		return hookSlotRequest
	case domain.ExtensionHookResponse:
		return hookSlotResponse
	case domain.ExtensionHookWSMessage:
		return hookSlotWSMessage
	case domain.ExtensionHookStreamMessage:
		return hookSlotStreamMessage
	default:
		return -1
	}
}

func hookMetatableName(hook domain.ExtensionHook) string {
	switch hook {
	case domain.ExtensionHookRequest:
		return "req"
	case domain.ExtensionHookResponse:
		return "res"
	case domain.ExtensionHookWSMessage:
		return "wsmsg"
	case domain.ExtensionHookStreamMessage:
		return streamMessageType
	default:
		return ""
	}
}

var (
	// ErrExtensionBusy is returned when all DefaultRoutesMaxWaiters queue slots
	// on an extension's Routes VM are occupied.
	ErrExtensionBusy = errors.New("extension routes VM is busy")
	// ErrRouteNotFound is returned when an invoked extension route name is not
	// exported by the extension's routes.lua.
	ErrRouteNotFound = errors.New("extension route not found")
	// ErrIndexMismatch is returned when an extension package's live Lua exports
	// (hooks, route names, or readonly flags) do not match its index.json.
	ErrIndexMismatch = errors.New("extension exports do not match index.json")
	// ErrMissingHookPermission is returned when a package ships hooks.lua
	// without declaring hooks:read or hooks:write in manifest.json.
	ErrMissingHookPermission = errors.New("hooks.lua requires hooks:read or hooks:write permission")
	// ErrHookInterrupted is matched by errors.Is on *HookInterruptedError when
	// a packaged hook is interrupted by timeout, caller cancellation, or
	// extension/project teardown.
	ErrHookInterrupted = errors.New("extension hook interrupted")
)

// HookInterruptedError is returned when a packaged hook invocation is
// interrupted by its Hooks VM execution budget timeout, request/caller
// cancellation, or extension/project teardown. FailClosed is true when the
// extension holds hooks:write, and false when it holds only hooks:read.
type HookInterruptedError struct {
	Hook       domain.ExtensionHook
	FailClosed bool
	Err        error
}

func (e *HookInterruptedError) Error() string {
	action := "failed open under hooks:read"
	if e.FailClosed {
		action = "failed closed under hooks:write"
	}
	if e.Err != nil {
		return fmt.Sprintf("extension hook %s interrupted (%s): %s", e.Hook, action, e.Err.Error())
	}
	return fmt.Sprintf("extension hook %s interrupted (%s)", e.Hook, action)
}

func (e *HookInterruptedError) Unwrap() error {
	return e.Err
}

func (e *HookInterruptedError) Is(target error) bool {
	return target == ErrHookInterrupted
}

// IndexMismatchError wraps ErrIndexMismatch with the specific index parity
// diagnostics discovered during load.
type IndexMismatchError struct {
	Diagnostics []domain.ExtensionValidationDiagnostic
}

func (e *IndexMismatchError) Error() string {
	if e == nil || len(e.Diagnostics) == 0 {
		return ErrIndexMismatch.Error()
	}
	msgs := make([]string, len(e.Diagnostics))
	for i, d := range e.Diagnostics {
		msgs[i] = d.Message
	}
	return fmt.Sprintf("%s: %s", ErrIndexMismatch.Error(), strings.Join(msgs, "; "))
}

func (e *IndexMismatchError) Unwrap() error {
	return ErrIndexMismatch
}

// PackageSpec supplies the verified package inputs needed to lazily initialize
// or transactionally reload a packaged extension's Dual-VM runtime.
type PackageSpec struct {
	PackageID          string
	HooksLua           *string
	RoutesLua          *string
	LibFiles           map[string][]byte
	Index              *domain.ExtensionIndex
	Permissions        []domain.ExtensionPermission
	GrantedPermissions []domain.ExtensionPermission
	DeclaredSecrets    []string
	Settings           domain.ExtensionSettings
	// SkipOnLoad skips running routes.lua's on_load lifecycle hook and starting
	// the dispatch worker. Used for dry-run load probes of disabled rigs.
	SkipOnLoad bool
}

// ExecutionContext holds the Go-owned identity, permissions, VM kind, and
// readonly mode for an active packaged VM invocation.
type ExecutionContext struct {
	InstallationID     uuid.UUID
	PackageID          string
	GrantedPermissions map[domain.ExtensionPermission]bool
	DeclaredSecrets    map[string]bool
	VMKind             VMScope
	ReadOnly           bool
	Context            context.Context
	State              *ExtensionState
	SenderChain        []uuid.UUID
	interrupted        bool
	interruptErr       error
	routeErr           *RouteError
	routeErrMarker     string
	callerCtx          context.Context
	deadline           time.Time
	derivedCancel      context.CancelFunc
	stopParent         func() bool
}

// HasPermission reports whether the active execution holds perm (with
// hooks:write implying hooks:read).
func (ec *ExecutionContext) HasPermission(perm domain.ExtensionPermission) bool {
	if ec == nil {
		return false
	}
	if ec.GrantedPermissions[perm] {
		return true
	}
	if perm == domain.PermissionHooksRead && ec.GrantedPermissions[domain.PermissionHooksWrite] {
		return true
	}
	return false
}

// vmLock is a cancellable one-slot semaphore with an optional bounded waiter queue.
type vmLock struct {
	slot       chan struct{}
	maxWaiters int
	waiters    atomic.Int32
}

func newVMLock(maxWaiters int) *vmLock {
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return &vmLock{slot: ch, maxWaiters: maxWaiters}
}

func (l *vmLock) acquire(ctx context.Context, parentDone <-chan struct{}) (func(), error) {
	if err := l.lock(ctx, parentDone); err != nil {
		return nil, err
	}
	return l.unlock, nil
}

func (l *vmLock) acquireUnbounded(ctx context.Context, parentDone <-chan struct{}) (func(), error) {
	if err := l.lockUnbounded(ctx, parentDone); err != nil {
		return nil, err
	}
	return l.unlock, nil
}

func (l *vmLock) lock(ctx context.Context, parentDone <-chan struct{}) error {
	return l.lockInternal(ctx, parentDone, true)
}

func (l *vmLock) lockUnbounded(ctx context.Context, parentDone <-chan struct{}) error {
	return l.lockInternal(ctx, parentDone, false)
}

func (l *vmLock) unlock() {
	l.slot <- struct{}{}
}

func (l *vmLock) lockInternal(ctx context.Context, parentDone <-chan struct{}, enforceMaxWaiters bool) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if parentDone != nil {
		select {
		case <-parentDone:
			return context.Canceled
		default:
		}
	}

	// Fast path: acquire immediately without entering the wait queue.
	select {
	case <-l.slot:
		return nil
	default:
	}

	// Contended path: enforce bounded waiter queue when configured.
	if enforceMaxWaiters && l.maxWaiters > 0 {
		for {
			cur := l.waiters.Load()
			if int(cur) >= l.maxWaiters {
				return ErrExtensionBusy
			}
			if l.waiters.CompareAndSwap(cur, cur+1) {
				break
			}
		}
		defer l.waiters.Add(-1)
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	select {
	case <-l.slot:
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				l.slot <- struct{}{}
				return err
			}
		}
		if parentDone != nil {
			select {
			case <-parentDone:
				l.slot <- struct{}{}
				return context.Canceled
			default:
			}
		}
		return nil
	case <-ctxDone:
		return ctx.Err()
	case <-parentDone:
		return context.Canceled
	}
}

func contextDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	return ctx.Done()
}

// drain waits unconditionally for any active holder to release the slot.
func (l *vmLock) drain() {
	if l == nil {
		return
	}
	<-l.slot
	l.slot <- struct{}{}
}

func (l *vmLock) isLocked() bool {
	if l == nil {
		return false
	}
	return len(l.slot) == 0
}

func (l *vmLock) waiterCount() int {
	if l == nil {
		return 0
	}
	return int(l.waiters.Load())
}

type vmInstance struct {
	runtime *Runtime
	gen     *vmGeneration
	kind    VMScope
	state   *lua.State
	lock    *vmLock
	// active points to execEC while lock is held by the executing goroutine,
	// and is nil otherwise.
	active *ExecutionContext
	execEC ExecutionContext
	// debugHook is bound once per vmInstance so each invocation avoids
	// allocating a closure for lua.SetDebugHook.
	debugHook lua.Hook
	// hookSlots and hookMetaSlots hold pre-resolved Lua registry integer slots
	// for the four canonical hooks and their userdata metatables.
	hookSlots     [hookSlotCount]int
	hookMetaSlots [hookSlotCount]int
	// hookEpoch and activeHookEpoch provide zero-alloc invocation-scoped
	// handle revocation for packaged Hooks VM invocations.
	hookEpoch       atomic.Uint64
	activeHookEpoch atomic.Uint64
}

func (vm *vmInstance) initHooks() {
	if vm.debugHook == nil {
		vm.debugHook = vm.onDebugHook
	}
}

func (vm *vmInstance) executionInterruptErr() error {
	ec := vm.active
	if ec == nil {
		return nil
	}
	if ec.interrupted {
		if ec.interruptErr != nil {
			return ec.interruptErr
		}
		return context.Canceled
	}
	if ec.callerCtx != nil {
		if err := ec.callerCtx.Err(); err != nil {
			return err
		}
	}
	if vm.gen != nil && vm.gen.ctx != nil {
		if err := vm.gen.ctx.Err(); err != nil {
			return err
		}
	}
	if !ec.deadline.IsZero() && !time.Now().Before(ec.deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func (vm *vmInstance) onDebugHook(l *lua.State, _ lua.Debug) {
	if err := vm.executionInterruptErr(); err != nil {
		if vm.active != nil {
			vm.active.interrupted = true
			if vm.active.interruptErr == nil {
				vm.active.interruptErr = err
			}
		}
		lua.SetDebugHook(l, vm.debugHook, lua.MaskCount, 1)
		lua.Errorf(l, "extension execution: %s", err.Error())
	}
}

// activeContext lazily materializes a combined context carrying caller
// cancellation, generation teardown cancellation, and any per-invocation
// deadline. Must only be called by the goroutine holding vm.lock.
func (vm *vmInstance) activeContext() context.Context {
	ec := vm.active
	if ec == nil {
		return context.Background()
	}
	if ec.Context != nil {
		return ec.Context
	}
	base := ec.callerCtx
	if base == nil {
		base = context.Background()
	}
	var (
		runCtx     context.Context
		cancel     context.CancelFunc
		stopParent func() bool
	)
	needGenLink := vm.gen != nil && vm.gen.ctx != nil && vm.gen.ctx != base
	if !ec.deadline.IsZero() {
		runCtx, cancel = context.WithDeadline(base, ec.deadline)
		if needGenLink {
			stopParent = context.AfterFunc(vm.gen.ctx, cancel)
			if vm.gen.ctx.Err() != nil {
				cancel()
			}
		}
	} else if needGenLink {
		runCtx, cancel = context.WithCancel(base)
		stopParent = context.AfterFunc(vm.gen.ctx, cancel)
		if vm.gen.ctx.Err() != nil {
			cancel()
		}
	} else {
		runCtx = base
	}
	ec.Context = runCtx
	ec.derivedCancel = cancel
	ec.stopParent = stopParent
	return runCtx
}

// cacheHookRegistrySlots resolves canonical hook functions and their metatables
// into sequential Lua registry integer slots once at VM load time.
func (vm *vmInstance) cacheHookRegistrySlots() {
	l := vm.state
	top := l.Top()
	defer l.SetTop(top)

	nextSlot := hookRegistrySlotBase
	l.Field(lua.RegistryIndex, hooksExportsRegistryKey)
	if l.IsTable(-1) {
		for _, h := range domain.CanonicalExtensionHooks() {
			idx := canonicalHookIndex(h)
			if idx < 0 {
				continue
			}
			l.Field(-1, string(h))
			if l.IsFunction(-1) {
				l.RawSetInt(lua.RegistryIndex, nextSlot)
				vm.hookSlots[idx] = nextSlot
				nextSlot++
			} else {
				l.Pop(1)
			}
		}
	}
	l.Pop(1)

	for _, h := range domain.CanonicalExtensionHooks() {
		idx := canonicalHookIndex(h)
		if idx < 0 || vm.hookSlots[idx] == 0 {
			continue
		}
		meta := hookMetatableName(h)
		if meta == "" {
			continue
		}
		lua.MetaTableNamed(l, meta)
		if l.IsTable(-1) {
			l.RawSetInt(lua.RegistryIndex, nextSlot)
			vm.hookMetaSlots[idx] = nextSlot
			nextSlot++
		} else {
			l.Pop(1)
		}
	}
}

type dispatchItem struct {
	routeName   string
	payload     any
	senderChain []uuid.UUID
	done        func()
}

type vmGeneration struct {
	installationID  uuid.UUID
	packageID       string
	grantedPerms    map[domain.ExtensionPermission]bool
	failClosed      bool
	declaredSecrets map[string]bool
	settings        domain.ExtensionSettings
	ctx             context.Context
	done            <-chan struct{}
	cancel          context.CancelFunc
	hooksVM         *vmInstance
	routesVM        *vmInstance
	routesMeta      map[string]domain.ExtensionIndexRoute
	hasOnLoad       bool
	state           *ExtensionState
	asyncInFlight   atomic.Int32
	dispatchMu      sync.Mutex
	dispatchCh      chan dispatchItem
	dispatchClosed  bool
	dispatchDone    chan struct{}
}

func (g *vmGeneration) teardown() {
	if g == nil {
		return
	}
	if g.cancel != nil {
		g.cancel()
	}
	if g.dispatchDone != nil {
		<-g.dispatchDone
	}
	if g.hooksVM != nil {
		g.hooksVM.lock.drain()
	}
	if g.routesVM != nil {
		g.routesVM.lock.drain()
	}
	if g.state != nil {
		g.state.Clear()
	}
}

func vmFromLua(l *lua.State) *vmInstance {
	if l == nil {
		return nil
	}
	l.RawGetInt(lua.RegistryIndex, vmInstanceRegistrySlot)
	vm, _ := l.ToUserData(-1).(*vmInstance)
	l.Pop(1)
	return vm
}

func (extension *Runtime) currentGeneration() *vmGeneration {
	return extension.gen.Load()
}

// HasPackageGeneration reports whether a packaged extension has been loaded
// (including UI-only packages that intentionally allocate zero VMs).
func (extension *Runtime) HasPackageGeneration() bool {
	return extension.currentGeneration() != nil
}

// HasHooksVM reports whether a packaged Hooks VM is currently loaded.
func (extension *Runtime) HasHooksVM() bool {
	return extension.hasHooksVM.Load()
}

// HasRoutesVM reports whether a packaged Routes VM is currently loaded.
func (extension *Runtime) HasRoutesVM() bool {
	return extension.hasRoutesVM.Load()
}

// VMCount returns the number of live Lua VMs owned by this runtime (0, 1, or 2).
func (extension *Runtime) VMCount() int {
	count := 0
	if extension.hasHooksVM.Load() {
		count++
	}
	if extension.hasRoutesVM.Load() {
		count++
	}
	return count
}

// HasRoute reports whether the loaded Routes VM exports route name.
func (extension *Runtime) HasRoute(name string) bool {
	gen := extension.currentGeneration()
	if gen == nil || gen.routesVM == nil {
		return false
	}
	_, ok := gen.routesMeta[name]
	return ok
}

// SetHooksBudget overrides the default 2-second Hooks VM Lua-run budget.
func (extension *Runtime) SetHooksBudget(d time.Duration) {
	extension.hooksBudgetOverride.Store(int64(d))
}

// SetRoutesBudget overrides the default 30-second Routes VM budget.
func (extension *Runtime) SetRoutesBudget(d time.Duration) {
	extension.routesBudgetOverride.Store(int64(d))
}

// SetOnLoadBudget overrides the default 5-second on_load startup budget.
func (extension *Runtime) SetOnLoadBudget(d time.Duration) {
	extension.onLoadBudgetOverride.Store(int64(d))
}

func (extension *Runtime) hooksBudget() time.Duration {
	if d := time.Duration(extension.hooksBudgetOverride.Load()); d > 0 {
		return d
	}
	return DefaultHooksBudget
}

func (extension *Runtime) routesBudget() time.Duration {
	if d := time.Duration(extension.routesBudgetOverride.Load()); d > 0 {
		return d
	}
	return DefaultRoutesBudget
}

func (extension *Runtime) onLoadBudget() time.Duration {
	if d := time.Duration(extension.onLoadBudgetOverride.Load()); d > 0 {
		return d
	}
	return DefaultOnLoadBudget
}

// RoutesLockState reports whether the Routes VM lock is currently held and how
// many RPC callers are parked in its bounded wait queue.
func (extension *Runtime) RoutesLockState() (locked bool, waiters int) {
	gen := extension.currentGeneration()
	if gen == nil || gen.routesVM == nil {
		return false, 0
	}
	return gen.routesVM.lock.isLocked(), gen.routesVM.lock.waiterCount()
}

// PreparePackage lazily initializes a packaged extension's Dual-VM runtime
// (0, 1, or 2 VMs) after pure module evaluation and exact index.json parity
// verification. On failure, zero VMs are left running.
func (extension *Runtime) PreparePackage(ctx context.Context, proxy ProxyService, options []func(*Runtime) error, spec PackageSpec) error {
	extension.reloadMu.Lock()
	defer extension.reloadMu.Unlock()

	extension.Mu.Lock()
	extension.service = proxy
	extension.options = options
	extension.Mu.Unlock()

	nextGen, err := extension.buildPackageGenerationLocked(ctx, proxy, spec)
	if err != nil {
		extension.unloadGeneration()
		return err
	}

	extension.Mu.Lock()
	extension.logsMu.Lock()
	extension.OnLog = nil
	if len(options) > 0 {
		extension.OnEmit = nil
	}
	extension.logsMu.Unlock()
	for _, option := range options {
		if err := option(extension); err != nil {
			extension.logsMu.Lock()
			extension.OnLog = nil
			if len(options) > 0 {
				extension.OnEmit = nil
			}
			extension.logsMu.Unlock()
			extension.Mu.Unlock()
			nextGen.teardown()
			return fmt.Errorf("applying option for extension %s: %w", extension.MetadataSnapshot().Name, err)
		}
	}
	extension.Mu.Unlock()

	if err := nextGen.ctx.Err(); err != nil {
		nextGen.teardown()
		return err
	}
	return extension.activateGenerationLocked(ctx, nextGen, spec.SkipOnLoad)
}

// ReloadPackage transactionally builds a new Dual-VM generation and fresh
// ExtensionState for spec, executes commit (when non-nil), and swaps both VMs
// and state atomically. If module evaluation, parity checks, or commit fails,
// the previous working VM generation and state remain untouched.
func (extension *Runtime) ReloadPackage(ctx context.Context, spec PackageSpec, commit func() error) error {
	extension.Mu.Lock()
	proxy := extension.service
	options := extension.options
	extension.Mu.Unlock()
	return extension.SwapPackage(ctx, proxy, options, spec, commit)
}

// SwapPackage is ReloadPackage with the proxy and options to build the new
// generation with. The runtime may have no generation loaded yet.
func (extension *Runtime) SwapPackage(ctx context.Context, proxy ProxyService, options []func(*Runtime) error, spec PackageSpec, commit func() error) error {
	extension.reloadMu.Lock()
	defer extension.reloadMu.Unlock()

	nextGen, err := extension.buildPackageGenerationLocked(ctx, proxy, spec)
	if err != nil {
		return err
	}
	if commit != nil {
		if err := commit(); err != nil {
			nextGen.teardown()
			return err
		}
	}

	extension.Mu.Lock()
	extension.service = proxy
	extension.options = options
	extension.logsMu.Lock()
	prevOnLog, prevOnEmit := extension.OnLog, extension.OnEmit
	extension.OnLog = nil
	if len(options) > 0 {
		extension.OnEmit = nil
	}
	extension.logsMu.Unlock()
	for _, option := range options {
		if err := option(extension); err != nil {
			extension.logsMu.Lock()
			extension.OnLog, extension.OnEmit = prevOnLog, prevOnEmit
			extension.logsMu.Unlock()
			extension.Mu.Unlock()
			nextGen.teardown()
			return fmt.Errorf("applying option for extension %s: %w", extension.MetadataSnapshot().Name, err)
		}
	}
	extension.Mu.Unlock()

	if err := nextGen.ctx.Err(); err != nil {
		nextGen.teardown()
		return err
	}
	return extension.activateGenerationLocked(ctx, nextGen, spec.SkipOnLoad)
}

func (extension *Runtime) swapGeneration(next *vmGeneration) {
	if old := extension.publishGeneration(next); old != nil {
		old.teardown()
	}
}

func (extension *Runtime) publishGeneration(next *vmGeneration) *vmGeneration {
	extension.genMu.Lock()
	old := extension.gen.Swap(next)
	extension.hasHooksVM.Store(next != nil && next.hooksVM != nil)
	extension.hasRoutesVM.Store(next != nil && next.routesVM != nil)
	extension.hasVM.Store(extension.VMCount() > 0)
	extension.genMu.Unlock()
	return old
}

// activateGenerationLocked runs routes.lua's optional on_load lifecycle hook
// (unless skipOnLoad is set) before publishing next so traffic hooks see
// hydrated state on their very first invocation, then starts the per-generation
// dispatch worker and tears down any replaced generation. Caller holds reloadMu.
func (extension *Runtime) activateGenerationLocked(ctx context.Context, next *vmGeneration, skipOnLoad bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var routesLocked bool
	if !skipOnLoad && next.routesVM != nil && next.hasOnLoad {
		if err := next.routesVM.lock.lockUnbounded(ctx, contextDone(next.ctx)); err != nil {
			next.teardown()
			return err
		}
		routesLocked = true

		// Run on_load with Routes VM lock held; errors/timeouts are logged to
		// rig logs without failing load unless the parent context was cancelled.
		if cancelErr := extension.runOnLoadLocked(ctx, next); cancelErr != nil {
			next.routesVM.lock.unlock()
			next.teardown()
			return cancelErr
		}
	}

	if err := next.ctx.Err(); err != nil {
		if routesLocked {
			next.routesVM.lock.unlock()
		}
		next.teardown()
		return err
	}

	if !skipOnLoad && next.dispatchCh != nil {
		next.dispatchDone = make(chan struct{})
		go extension.runDispatchWorker(next)
	}

	old := extension.publishGeneration(next)
	if routesLocked {
		// Release Routes VM lock after publishing next so any send_async
		// callback started during on_load observes currentGeneration() == next.
		next.routesVM.lock.unlock()
	}
	if old != nil {
		old.teardown()
	}
	return nil
}

// runOnLoadLocked executes routes.lua's on_load lifecycle hook in next.routesVM.
// Caller holds next.routesVM.lock. Returns a non-nil error only when ctx or
// next.ctx was cancelled; Lua errors and on_load budget timeouts are recorded
// to rig logs and return nil so project open/rig activation proceeds.
func (extension *Runtime) runOnLoadLocked(ctx context.Context, gen *vmGeneration) error {
	onLoadCtx, cancel := context.WithTimeout(ctx, extension.onLoadBudget())
	defer cancel()

	vm := gen.routesVM
	releaseExec := extension.startVMExecution(onLoadCtx, vm, false, 0)
	defer extension.finishVMExecution(vm, releaseExec)

	l := vm.state
	top := l.Top()
	defer l.SetTop(top)

	l.Field(lua.RegistryIndex, routesOnLoadRegistryKey)
	if !l.IsFunction(-1) {
		return nil
	}

	callErr := l.ProtectedCall(0, 0, 0)
	wasInterrupted := (vm.active != nil && vm.active.interrupted) || onLoadCtx.Err() != nil || gen.ctx.Err() != nil
	if callErr != nil {
		luaErr := popLuaError(l, callErr)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if gen.ctx.Err() != nil {
			return gen.ctx.Err()
		}
		msg := luaErr.Error()
		if !wasInterrupted && vm.active != nil && vm.active.routeErr != nil && vm.active.routeErrMarker != "" &&
			strings.Contains(msg, vm.active.routeErrMarker) {
			msg = vm.active.routeErr.Error()
		} else if wasInterrupted && onLoadCtx.Err() != nil {
			msg = fmt.Sprintf("on_load timed out after %s: %s", extension.onLoadBudget(), onLoadCtx.Err().Error())
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceRoute,
			Text:   fmt.Sprintf("running on_load: %s", msg),
		})
		return nil
	}
	if wasInterrupted {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if gen.ctx.Err() != nil {
			return gen.ctx.Err()
		}
		cause := onLoadCtx.Err()
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceRoute,
			Text:   fmt.Sprintf("running on_load: timed out after %s: %s", extension.onLoadBudget(), cause.Error()),
		})
	}
	return nil
}

// enqueueDispatch adds an asynchronous route call to gen's bounded queue
// without blocking. Returns (true, false) when enqueued, (false, true) when
// dropped due to queue overflow, or (false, false) when tearing down.
func (extension *Runtime) enqueueDispatch(gen *vmGeneration, routeName string, payload any, senderChain []uuid.UUID) (enqueued bool, overflow bool) {
	if gen == nil || gen.dispatchCh == nil {
		return false, false
	}
	gen.dispatchMu.Lock()
	if gen.dispatchClosed || gen.ctx.Err() != nil {
		gen.dispatchMu.Unlock()
		return false, false
	}
	if len(gen.dispatchCh) >= cap(gen.dispatchCh) {
		gen.dispatchMu.Unlock()
		return false, true
	}
	release := func() {}
	if extension.TrackExecution != nil {
		release = extension.TrackExecution()
	}
	extension.asyncExecutions.Add(1)
	gen.dispatchCh <- dispatchItem{
		routeName:   routeName,
		payload:     payload,
		senderChain: senderChain,
		done: func() {
			release()
			extension.asyncExecutions.Done()
		},
	}
	gen.dispatchMu.Unlock()
	return true, false
}

func (extension *Runtime) runDispatchWorker(gen *vmGeneration) {
	defer close(gen.dispatchDone)
	drain := func() {
		for {
			select {
			case item := <-gen.dispatchCh:
				if item.done != nil {
					item.done()
				}
			default:
				return
			}
		}
	}
	for {
		select {
		case <-gen.ctx.Done():
			gen.dispatchMu.Lock()
			gen.dispatchClosed = true
			gen.dispatchMu.Unlock()
			drain()
			return
		case item := <-gen.dispatchCh:
			if gen.ctx.Err() != nil {
				if item.done != nil {
					item.done()
				}
				continue
			}
			extension.executeDispatchedRoute(gen, item)
			if item.done != nil {
				item.done()
			}
		}
	}
}

func (extension *Runtime) executeDispatchedRoute(gen *vmGeneration, item dispatchItem) {
	if gen == nil || gen.routesVM == nil || gen.ctx.Err() != nil {
		return
	}
	meta, ok := gen.routesMeta[item.routeName]
	if !ok {
		return
	}

	baseCtx := gen.ctx
	if len(item.senderChain) > 0 {
		baseCtx = core.WithExtensionChain(baseCtx, item.senderChain)
	}
	routeCtx, cancel := context.WithTimeout(baseCtx, extension.routesBudget())
	defer cancel()

	vm := gen.routesVM
	// Concurrency is bounded to one dispatch worker per rig; bypass the 16-waiter
	// RPC queue so dispatched persistence work does not fail with ErrExtensionBusy.
	if err := vm.lock.lockUnbounded(routeCtx, gen.done); err != nil {
		return
	}
	defer vm.lock.unlock()
	if gen.ctx.Err() != nil {
		return
	}

	releaseExec := extension.startVMExecution(routeCtx, vm, meta.ReadOnly, 0)
	defer extension.finishVMExecution(vm, releaseExec)

	l := vm.state
	top := l.Top()
	defer l.SetTop(top)

	l.Field(lua.RegistryIndex, routesExportsRegistryKey)
	l.Field(-1, item.routeName)
	if !l.IsFunction(-1) {
		return
	}

	pushJSONValue(l, item.payload)
	callErr := l.ProtectedCall(1, 0, 0)
	wasInterrupted := (vm.active != nil && vm.active.interrupted) || routeCtx.Err() != nil || gen.ctx.Err() != nil
	if callErr != nil {
		luaErr := popLuaError(l, callErr)
		if gen.ctx.Err() != nil {
			return
		}
		msg := luaErr.Error()
		if !wasInterrupted && vm.active != nil && vm.active.routeErr != nil && vm.active.routeErrMarker != "" &&
			strings.Contains(msg, vm.active.routeErrMarker) {
			msg = vm.active.routeErr.Error()
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceRoute,
			Text:   fmt.Sprintf("running dispatched route %s: %s", item.routeName, msg),
		})
		return
	}
	if wasInterrupted && gen.ctx.Err() == nil {
		cause := routeCtx.Err()
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceRoute,
			Text:   fmt.Sprintf("running dispatched route %s: %s", item.routeName, cause.Error()),
		})
	}
}

func (extension *Runtime) unloadGeneration() {
	old := extension.publishGeneration(nil)
	if old != nil {
		old.teardown()
	}
}

// buildPackageGenerationLocked evaluates hooks.lua and routes.lua in fresh
// pure sandboxes (no marasi global, 1 s CPU budget), checks hooks permission
// and exact index.json parity, and installs packaged runtime APIs onto the
// surviving VM(s). Caller holds extension.reloadMu.
func (extension *Runtime) buildPackageGenerationLocked(ctx context.Context, proxy ProxyService, spec PackageSpec) (*vmGeneration, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Enforce hooks.lua permission requirement on load.
	if spec.HooksLua != nil {
		hasHookPerm := false
		for _, p := range spec.Permissions {
			if p == domain.PermissionHooksRead || p == domain.PermissionHooksWrite {
				hasHookPerm = true
				break
			}
		}
		if !hasHookPerm {
			for _, p := range spec.GrantedPermissions {
				if p == domain.PermissionHooksRead || p == domain.PermissionHooksWrite {
					hasHookPerm = true
					break
				}
			}
		}
		if !hasHookPerm {
			return nil, ErrMissingHookPermission
		}
	}

	evalCtx, evalCancel := context.WithTimeout(ctx, DefaultModuleEvalBudget)
	defer evalCancel()

	var (
		hooksState  *lua.State
		liveHooks   = []domain.ExtensionHook{}
		routesState *lua.State
		liveRoutes  = map[string]domain.ExtensionIndexRoute{}
		liveOnLoad  bool
	)

	if spec.HooksLua != nil {
		var err error
		hooksState, liveHooks, err = loadHooksModuleIntoVM(evalCtx, *spec.HooksLua, spec.LibFiles)
		if err != nil {
			return nil, err
		}
	}

	if spec.RoutesLua != nil {
		var err error
		routesState, liveRoutes, liveOnLoad, err = loadRoutesModuleIntoVM(evalCtx, *spec.RoutesLua, spec.LibFiles)
		if err != nil {
			return nil, err
		}
	}

	// Verify exact index.json parity (hooks, route names, readonly flags, on_load).
	liveIndex := &domain.ExtensionIndex{
		Hooks:  liveHooks,
		Routes: liveRoutes,
		OnLoad: liveOnLoad,
	}
	if spec.Index != nil {
		if diags := CheckIndexParity(spec.Index, liveIndex); len(diags) > 0 {
			return nil, &IndexMismatchError{Diagnostics: diags}
		}
	} else if spec.HooksLua != nil || spec.RoutesLua != nil {
		return nil, &IndexMismatchError{
			Diagnostics: []domain.ExtensionValidationDiagnostic{{
				File:    "index.json",
				Code:    "index_mismatch",
				Message: "index.json is required when hooks.lua or routes.lua is present",
			}},
		}
	}

	parent := extension.parentExecutionContext()
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	genCtx, genCancel := context.WithCancel(parent)

	granted := make(map[domain.ExtensionPermission]bool, len(spec.GrantedPermissions))
	for _, p := range spec.GrantedPermissions {
		granted[p] = true
	}
	declaredSecrets := make(map[string]bool, len(spec.DeclaredSecrets))
	for _, key := range spec.DeclaredSecrets {
		if key != "" {
			declaredSecrets[key] = true
		}
	}

	pkgID := spec.PackageID
	if pkgID == "" && extension.Data != nil && extension.Data.PackageID != nil {
		pkgID = *extension.Data.PackageID
	}

	var installID uuid.UUID
	if extension.Data != nil {
		installID = extension.Data.ID
	}

	gen := &vmGeneration{
		installationID:  installID,
		packageID:       pkgID,
		grantedPerms:    granted,
		failClosed:      granted[domain.PermissionHooksWrite],
		declaredSecrets: declaredSecrets,
		settings:        spec.Settings,
		ctx:             genCtx,
		done:            genCtx.Done(),
		cancel:          genCancel,
		routesMeta:      liveRoutes,
		hasOnLoad:       liveOnLoad,
		state:           NewExtensionState(),
	}

	if hooksState != nil {
		vm := &vmInstance{
			runtime: extension,
			gen:     gen,
			kind:    VMHooks,
			state:   hooksState,
			lock:    newVMLock(0),
		}
		extension.registerPackagedVMAPI(vm, proxy)
		gen.hooksVM = vm
	}

	if routesState != nil {
		vm := &vmInstance{
			runtime: extension,
			gen:     gen,
			kind:    VMRoutes,
			state:   routesState,
			lock:    newVMLock(DefaultRoutesMaxWaiters),
		}
		extension.registerPackagedVMAPI(vm, proxy)
		gen.routesVM = vm
	}

	if gen.hooksVM != nil && gen.routesVM != nil {
		gen.dispatchCh = make(chan dispatchItem, MaxExtensionDispatchQueueDepth)
	}

	return gen, nil
}

func loadHooksModuleIntoVM(ctx context.Context, src string, libFiles map[string][]byte) (*lua.State, []domain.ExtensionHook, error) {
	l, _, timedOut, err := evalPureModuleChunk(ctx, "hooks.lua", []byte(src), libFiles, nil)
	if timedOut {
		if err != nil {
			return nil, nil, fmt.Errorf("evaluating hooks.lua timed out: %w", err)
		}
		return nil, nil, errors.New("evaluating hooks.lua exceeded CPU budget")
	}
	if err != nil {
		return nil, nil, err
	}

	hooks, diags := inspectHooksExportTable(l)
	if len(diags) > 0 {
		return nil, nil, &LuaError{Message: diags[0].Message}
	}

	// Retain the exported table in the VM's registry.
	l.SetField(lua.RegistryIndex, hooksExportsRegistryKey)
	return l, hooks, nil
}

func loadRoutesModuleIntoVM(ctx context.Context, src string, libFiles map[string][]byte) (*lua.State, map[string]domain.ExtensionIndexRoute, bool, error) {
	l, _, timedOut, err := evalPureModuleChunk(ctx, "routes.lua", []byte(src), libFiles, nil)
	if timedOut {
		if err != nil {
			return nil, nil, false, fmt.Errorf("evaluating routes.lua timed out: %w", err)
		}
		return nil, nil, false, errors.New("evaluating routes.lua exceeded CPU budget")
	}
	if err != nil {
		return nil, nil, false, err
	}

	tableIdx := l.Top()
	// Build a normalized { [routeName] = handlerFn } table in the registry.
	l.NewTable()
	handlersIdx := l.Top()

	routes, hasOnLoad, diags := inspectRoutesExportTable(l, tableIdx, handlersIdx)
	if len(diags) > 0 {
		return nil, nil, false, &LuaError{Message: diags[0].Message}
	}

	l.SetField(lua.RegistryIndex, routesExportsRegistryKey)
	l.Pop(1) // pop returned routes table
	return l, routes, hasOnLoad, nil
}

// registerPackagedVMAPI binds vm into vm.state's registry and registers the
// packaged runtime API (without extension_id global or marasi:config(), with
// Go-enforced readonly effect checks and read-only marasi table).
func (extension *Runtime) registerPackagedVMAPI(vm *vmInstance, proxy ProxyService) {
	vm.initHooks()
	if vm.gen != nil {
		if vm.gen.done == nil && vm.gen.ctx != nil {
			vm.gen.done = vm.gen.ctx.Done()
		}
		vm.gen.failClosed = vm.gen.grantedPerms[domain.PermissionHooksWrite]
	}

	l := vm.state
	l.PushUserData(vm)
	l.RawSetInt(lua.RegistryIndex, vmInstanceRegistrySlot)

	extension.regState = l
	extension.regVM = vm
	defer func() {
		extension.regState = nil
		extension.regVM = nil
	}()

	registerPackagedAPI(extension, proxy)
	if vm.kind == VMHooks {
		vm.cacheHookRegistrySlots()
	}
}

// startVMExecution installs the embedded ExecutionContext and reusable
// cancellation debug hook on vm without allocating per-call contexts or
// closures. Caller holds vm.lock and must pair every call with
// finishVMExecution.
func (extension *Runtime) startVMExecution(ctx context.Context, vm *vmInstance, readOnly bool, budget time.Duration) func() {
	if ctx == nil {
		ctx = context.Background()
	}
	vm.initHooks()

	ec := &vm.execEC
	*ec = ExecutionContext{
		VMKind:      vm.kind,
		ReadOnly:    readOnly,
		SenderChain: core.ExtensionChainFromContext(ctx),
		callerCtx:   ctx,
	}
	if vm.gen != nil {
		ec.InstallationID = vm.gen.installationID
		ec.PackageID = vm.gen.packageID
		ec.GrantedPermissions = vm.gen.grantedPerms
		ec.DeclaredSecrets = vm.gen.declaredSecrets
		ec.State = vm.gen.state
	}
	if budget > 0 {
		ec.deadline = time.Now().Add(budget)
	}
	vm.active = ec

	var release func()
	if extension.TrackExecution != nil {
		release = extension.TrackExecution()
	}

	lua.SetDebugHook(vm.state, vm.debugHook, lua.MaskCount, 1000)
	return release
}

// finishVMExecution removes the debug hook, resets every field on the embedded
// ExecutionContext so no state leaks across invocations, and releases any
// lazily derived context or execution tracker. Caller holds vm.lock.
func (extension *Runtime) finishVMExecution(vm *vmInstance, releaseTrack func()) {
	lua.SetDebugHook(vm.state, nil, 0, 0)
	ec := &vm.execEC
	stopParent := ec.stopParent
	derivedCancel := ec.derivedCancel
	vm.active = nil
	*ec = ExecutionContext{}
	if stopParent != nil {
		stopParent()
	}
	if derivedCancel != nil {
		derivedCancel()
	}
	if releaseTrack != nil {
		releaseTrack()
	}
}

// beginVMExecution installs the active ExecutionContext and cancellation debug
// hook on vm. Caller holds vm.lock.
func (extension *Runtime) beginVMExecution(ctx context.Context, vm *vmInstance, readOnly bool) func() {
	release := extension.startVMExecution(ctx, vm, readOnly, 0)
	return func() {
		extension.finishVMExecution(vm, release)
	}
}

// CallRoute executes the named exported route in the packaged Routes VM with
// input decoded as a Lua value, enforcing the 30-second budget (cancelled on
// ctx disconnect), the 16-waiter queue limit (returning ErrExtensionBusy), and
// Go-level readonly effect enforcement when the route declares readonly = true.
func (extension *Runtime) CallRoute(ctx context.Context, name string, input any) (any, error) {
	gen := extension.currentGeneration()
	if gen == nil || gen.routesVM == nil {
		return nil, ErrRouteNotFound
	}
	meta, ok := gen.routesMeta[name]
	if !ok {
		return nil, ErrRouteNotFound
	}

	if ctx == nil {
		ctx = context.Background()
	}
	routeCtx, cancel := context.WithTimeout(ctx, extension.routesBudget())
	defer cancel()

	vm := gen.routesVM
	if err := vm.lock.lock(routeCtx, gen.done); err != nil {
		return nil, err
	}
	defer vm.lock.unlock()

	releaseExec := extension.startVMExecution(routeCtx, vm, meta.ReadOnly, 0)
	defer extension.finishVMExecution(vm, releaseExec)

	l := vm.state
	top := l.Top()
	defer l.SetTop(top)

	l.Field(lua.RegistryIndex, routesExportsRegistryKey)
	l.Field(-1, name)
	if !l.IsFunction(-1) {
		return nil, ErrRouteNotFound
	}

	pushJSONValue(l, input)
	callErr := l.ProtectedCall(1, 1, 0)
	wasInterrupted := (vm.active != nil && vm.active.interrupted) || routeCtx.Err() != nil || gen.ctx.Err() != nil
	if callErr != nil {
		luaErr := popLuaError(l, callErr)
		if !wasInterrupted && vm.active != nil && vm.active.routeErr != nil && vm.active.routeErrMarker != "" &&
			strings.Contains(luaErr.Error(), vm.active.routeErrMarker) {
			return nil, vm.active.routeErr
		}
		if wasInterrupted {
			cause := ctx.Err()
			if cause == nil {
				cause = routeCtx.Err()
			}
			if cause == nil {
				cause = gen.ctx.Err()
			}
			if cause != nil {
				if ctx.Err() == nil {
					extension.RecordLog(ExtensionLog{
						Time:   time.Now().UTC(),
						Level:  ExtensionLogLevelError,
						Source: ExtensionLogSourceRoute,
						Text:   luaErr.Error(),
					})
				}
				return nil, fmt.Errorf("running route %s: %w", name, cause)
			}
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceRoute,
			Text:   luaErr.Error(),
		})
		return nil, luaErr
	}
	if wasInterrupted {
		cause := ctx.Err()
		if cause == nil {
			cause = routeCtx.Err()
		}
		if cause == nil {
			cause = gen.ctx.Err()
		}
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		if ctx.Err() == nil {
			extension.RecordLog(ExtensionLog{
				Time:   time.Now().UTC(),
				Level:  ExtensionLogLevelError,
				Source: ExtensionLogSourceRoute,
				Text:   fmt.Sprintf("running route %s: %s", name, cause.Error()),
			})
		}
		return nil, fmt.Errorf("running route %s: %w", name, cause)
	}

	val, err := luaToJSONValue(l, -1, false)
	if err != nil {
		luaErr := &LuaError{Message: fmt.Sprintf("route %q returned non-JSON value: %s", name, err.Error()), Err: err}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceRoute,
			Text:   luaErr.Error(),
		})
		return nil, luaErr
	}
	return val, nil
}

// callPackagedHook invokes a canonical exported hook ("request", "response",
// "ws_message", "stream_message") in the packaged Hooks VM under its
// cancellable one-slot lock and 2-second Lua-run budget (excluding lock wait).
func (extension *Runtime) callPackagedHook(ctx context.Context, hookName domain.ExtensionHook, metatable string, value any) error {
	gen := extension.currentGeneration()
	if gen == nil || gen.hooksVM == nil {
		return nil
	}
	hookIdx := canonicalHookIndex(hookName)
	if hookIdx < 0 {
		return nil
	}
	vm := gen.hooksVM
	hookSlot := vm.hookSlots[hookIdx]
	if hookSlot == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	failClosed := gen.failClosed
	if err := vm.lock.lock(ctx, gen.done); err != nil {
		return &HookInterruptedError{
			Hook:       hookName,
			FailClosed: failClosed,
			Err:        fmt.Errorf("acquiring hooks VM for %s: %w", hookName, err),
		}
	}
	defer vm.lock.unlock()

	// The 2-second Hooks VM budget measures Lua run time only (excluding lock wait).
	releaseExec := extension.startVMExecution(ctx, vm, false, extension.hooksBudget())
	defer extension.finishVMExecution(vm, releaseExec)

	l := vm.state
	top := l.Top()
	defer l.SetTop(top)

	l.RawGetInt(lua.RegistryIndex, hookSlot)
	if !l.IsFunction(-1) {
		return nil
	}

	epoch := vm.hookEpoch.Add(1)
	vm.activeHookEpoch.Store(epoch)
	defer vm.activeHookEpoch.Store(0)

	metaSlot := 0
	if metatable == hookMetatableName(hookName) {
		metaSlot = vm.hookMetaSlots[hookIdx]
	}
	pushHookValueWithMetaSlot(l, metatable, metaSlot, value, hookInvocationScope{
		active: &vm.activeHookEpoch,
		epoch:  epoch,
	})
	callErr := l.ProtectedCall(1, 0, 0)
	interruptErr := vm.executionInterruptErr()
	wasInterrupted := interruptErr != nil
	var retErr error
	if callErr != nil {
		luaErr := popLuaError(l, callErr)
		if wasInterrupted {
			retErr = &HookInterruptedError{
				Hook:       hookName,
				FailClosed: failClosed,
				Err:        luaErr,
			}
		} else {
			retErr = fmt.Errorf("calling %s: %w", hookName, luaErr)
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceHook,
			Text:   retErr.Error(),
		})
	} else if wasInterrupted {
		retErr = &HookInterruptedError{
			Hook:       hookName,
			FailClosed: failClosed,
			Err:        interruptErr,
		}
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceHook,
			Text:   retErr.Error(),
		})
	}
	if extension.OnHookResult != nil {
		extension.OnHookResult(hookName, retErr)
	}
	return retErr
}

// wrapAPIFunction enforces Go-level VM scope, invocation-scoped handle
// revocation, permission, and readonly effect checks on every registered
// APIFunction in packaged Extension VMs.
func wrapAPIFunction(vm *vmInstance, owner string, fn APIFunction) lua.Function {
	if vm == nil {
		return fn.Function
	}
	return func(l *lua.State) int {
		if fn.VM == VMHooks && vm.kind != VMHooks {
			lua.Errorf(l, "%s", fmt.Sprintf("%s:%s is only available in the Hooks VM", owner, fn.Name))
			return 0
		}
		if fn.VM == VMRoutes && vm.kind != VMRoutes {
			lua.Errorf(l, "%s", fmt.Sprintf("%s:%s is only available in the Routes VM (not available in the Hooks VM)", owner, fn.Name))
			return 0
		}
		checkNotRevokedUserData(l, 1, owner)
		if active := vm.active; active != nil {
			// Permission and readonly checks for req, header, and url depend on
			// handle ownership:
			//   - live hook handles (from req/res in hooks.lua) require hook
			//     permissions (hooks:read / hooks:write);
			//   - RequestBuilder-owned header/url handles require network (not
			//     hooks:write);
			//   - detached handles (e.g. marasi.utils:url(), or resp:request()
			//     from RequestBuilder:send()) need no hook permission and may
			//     be mutated inside readonly routes.
			ownerKind := userDataOwnership(l, 1)
			requiredPerm := fn.Permission
			switch owner {
			case "header", "url":
				if fn.Permission == domain.PermissionHooksWrite {
					switch ownerKind {
					case handleOwnerBuilder:
						requiredPerm = domain.PermissionNetwork
					case handleOwnerDetached:
						requiredPerm = ""
					}
				}
			case "req":
				if ownerKind != handleOwnerLiveHook &&
					(fn.Permission == domain.PermissionHooksRead || fn.Permission == domain.PermissionHooksWrite) {
					requiredPerm = ""
				}
			}
			if requiredPerm != "" && !active.HasPermission(requiredPerm) {
				lua.Errorf(l, "%s", fmt.Sprintf("permission denied: %s:%s requires permission %q", owner, fn.Name, string(requiredPerm)))
				return 0
			}
			for _, extra := range fn.ExtraPermissions {
				if !active.HasPermission(extra) {
					lua.Errorf(l, "%s", fmt.Sprintf("permission denied: %s:%s requires permission %q", owner, fn.Name, string(extra)))
					return 0
				}
			}
			skipReadOnlyEffect := (owner == "header" || owner == "url") &&
				fn.Effect == EffectWrite &&
				ownerKind != handleOwnerLiveHook
			if active.ReadOnly && !skipReadOnlyEffect && !fn.Effect.AllowedInReadOnly() {
				lua.Errorf(l, "%s", fmt.Sprintf("readonly route cannot call %s:%s (effect %s is forbidden in readonly routes)", owner, fn.Name, string(fn.Effect)))
				return 0
			}
		}
		return fn.Function(l)
	}
}
