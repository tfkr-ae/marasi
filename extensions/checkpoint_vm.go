package extensions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// Checkpoint predicate hook names exist solely inside the isolated Checkpoint
// predicate VM and are never called on Extensions.
const (
	checkpointHookInterceptRequest          = "interceptRequest"
	checkpointHookInterceptResponse         = "interceptResponse"
	checkpointHookInterceptWebSocketMessage = "interceptWebSocketMessage"
	checkpointHookInterceptStreamMessage    = "interceptStreamMessage"
)

// DefaultCheckpointPredicateBudget bounds a single Checkpoint predicate
// evaluation or script compilation (~1 s).
const DefaultCheckpointPredicateBudget = time.Second

// ErrCheckpointInterrupted is returned when a Checkpoint predicate exceeds its
// execution budget or its request/project context is cancelled; callers fail closed.
var ErrCheckpointInterrupted = errors.New("checkpoint predicate interrupted")

// ErrCheckpointScriptChanged is returned when an approval names a digest that
// does not match the open project's current Checkpoint script.
var ErrCheckpointScriptChanged = errors.New("the Checkpoint script is not the one that was reviewed")

// CheckpointSnapshot is a detached view of Checkpoint's persisted configuration
// and runtime script trust/compile state.
type CheckpointSnapshot struct {
	Enabled      bool
	LuaContent   string
	UpdatedAt    time.Time
	ScriptStatus domain.CheckpointScriptStatus
	ScriptError  string
	Digest       string
	IsDefault    bool
}

// CheckpointRuntime runs Checkpoint predicates (interceptRequest,
// interceptResponse, interceptWebSocketMessage, interceptStreamMessage) inside
// an isolated, time-bounded, read-only Lua VM decoupled from Extensions.
type CheckpointRuntime struct {
	// Mu serializes Lua VM creation, replacement, teardown, and predicate calls.
	Mu sync.Mutex
	// LuaState is nil unless the script is ready (default or locally trusted),
	// compiled cleanly, and Checkpoint is enabled.
	LuaState *lua.State

	stateMu      sync.RWMutex
	config       domain.CheckpointConfig
	scriptStatus domain.CheckpointScriptStatus
	scriptError  string

	// Budget bounds each predicate evaluation and script compilation.
	// Zero defaults to DefaultCheckpointPredicateBudget.
	Budget time.Duration
	// ExecutionContext and CancelExecution belong to the open project.
	ExecutionContext context.Context
	CancelExecution  context.CancelFunc
	// TrackExecution records active predicate execution as project work.
	TrackExecution func() func()
	// OnPredicateEnter, when non-nil, is called right before invoking a
	// predicate function in Lua (used in deterministic interruption tests).
	OnPredicateEnter func()
}

// NewCheckpointRuntime constructs a CheckpointRuntime for cfg without creating
// a Lua VM until Load or Approve runs.
func NewCheckpointRuntime(cfg domain.CheckpointConfig) *CheckpointRuntime {
	return &CheckpointRuntime{
		config:       cfg,
		scriptStatus: domain.CheckpointScriptStatusReady,
	}
}

// Snapshot returns a detached snapshot of Checkpoint's config and script status.
func (r *CheckpointRuntime) Snapshot() CheckpointSnapshot {
	r.stateMu.RLock()
	cfg := r.config
	status := r.scriptStatus
	errMsg := r.scriptError
	r.stateMu.RUnlock()
	return CheckpointSnapshot{
		Enabled:      cfg.Enabled,
		LuaContent:   cfg.LuaContent,
		UpdatedAt:    cfg.UpdatedAt,
		ScriptStatus: status,
		ScriptError:  errMsg,
		Digest:       domain.CheckpointScriptDigest(cfg.LuaContent),
		IsDefault:    cfg.LuaContent == domain.DefaultCheckpointScript,
	}
}

// Enabled reports whether Checkpoint is enabled for the open project.
func (r *CheckpointRuntime) Enabled() bool {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.config.Enabled
}

// ScriptStatus returns the current script trust/compile status.
func (r *CheckpointRuntime) ScriptStatus() domain.CheckpointScriptStatus {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.scriptStatus
}

// ScriptError returns the compilation error when ScriptStatus is script_error.
func (r *CheckpointRuntime) ScriptError() string {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.scriptError
}

// SetUntrusted quarantines Checkpoint with zero Lua VM allocated.
func (r *CheckpointRuntime) SetUntrusted() {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	r.LuaState = nil
	r.setState(domain.CheckpointScriptStatusUntrusted, "")
}

// RevokeIfDigest tears down the Checkpoint VM and transitions script_status to
// untrusted_script when the runtime holds a non-default script whose digest
// matches digest.
func (r *CheckpointRuntime) RevokeIfDigest(digest string) bool {
	if r == nil {
		return false
	}
	r.Mu.Lock()
	defer r.Mu.Unlock()

	r.stateMu.RLock()
	luaContent := r.config.LuaContent
	r.stateMu.RUnlock()

	if luaContent == domain.DefaultCheckpointScript {
		return false
	}
	if domain.CheckpointScriptDigest(luaContent) != digest {
		return false
	}
	r.LuaState = nil
	r.setState(domain.CheckpointScriptStatusUntrusted, "")
	return true
}

// SetScriptError quarantines Checkpoint in script_error with zero Lua VM.
func (r *CheckpointRuntime) SetScriptError(errMsg string) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	r.LuaState = nil
	r.setState(domain.CheckpointScriptStatusError, errMsg)
}

// Load compiles the current script into a fresh predicate VM when enabled.
// If compilation fails, Checkpoint enters script_error with LuaState nil and
// returns the compile error so the caller can log it without blocking open.
func (r *CheckpointRuntime) Load(ctx context.Context) error {
	r.Mu.Lock()
	defer r.Mu.Unlock()

	r.stateMu.RLock()
	cfg := r.config
	r.stateMu.RUnlock()

	if !cfg.Enabled {
		r.LuaState = nil
		r.setState(domain.CheckpointScriptStatusReady, "")
		return nil
	}

	state, err := r.compilePredicateState(ctx, cfg.LuaContent)
	if err != nil {
		r.LuaState = nil
		r.setState(domain.CheckpointScriptStatusError, err.Error())
		return err
	}
	r.LuaState = state
	r.setState(domain.CheckpointScriptStatusReady, "")
	return nil
}

// Approve verifies that the current script matches expectedDigest, trusts it
// via trust (when non-nil and the script is not the shipped default), and
// compiles the same script into the predicate VM in one locked step.
//
// If the current script's digest differs from expectedDigest, Approve returns
// ErrCheckpointScriptChanged in err without calling trust or changing runtime
// state. A trust error leaves runtime state untouched and is returned in err.
// When compilation fails after trust succeeds, Checkpoint transitions to
// script_error with zero VM and returns the compile error in compileErr along
// with the updated snapshot.
func (r *CheckpointRuntime) Approve(ctx context.Context, expectedDigest string, trust func(digest string) error) (snap CheckpointSnapshot, compileErr error, err error) {
	r.Mu.Lock()
	defer r.Mu.Unlock()

	r.stateMu.RLock()
	cfg := r.config
	r.stateMu.RUnlock()

	digest := domain.CheckpointScriptDigest(cfg.LuaContent)
	if digest != expectedDigest {
		return CheckpointSnapshot{}, nil, ErrCheckpointScriptChanged
	}
	if cfg.LuaContent != domain.DefaultCheckpointScript && trust != nil {
		if err := trust(digest); err != nil {
			return CheckpointSnapshot{}, nil, err
		}
	}

	state, cErr := r.compilePredicateState(ctx, cfg.LuaContent)
	if cErr != nil {
		r.LuaState = nil
		r.setState(domain.CheckpointScriptStatusError, cErr.Error())
		return r.Snapshot(), cErr, nil
	}
	if cfg.Enabled {
		r.LuaState = state
	} else {
		r.LuaState = nil
	}
	r.setState(domain.CheckpointScriptStatusReady, "")
	return r.Snapshot(), nil, nil
}

// Reload compiles code into a fresh predicate VM without persisting.
func (r *CheckpointRuntime) Reload(ctx context.Context, code string) error {
	return r.ReloadAndStore(ctx, code, func() (*domain.CheckpointConfig, error) {
		r.stateMu.RLock()
		cfg := r.config
		r.stateMu.RUnlock()
		cfg.LuaContent = code
		return &cfg, nil
	})
}

// ReloadAndStore transactionally compiles code into a fresh isolated predicate
// VM, persists via store, and swaps the VM only if both succeed. On any error
// the previous working VM and config stay untouched.
func (r *CheckpointRuntime) ReloadAndStore(ctx context.Context, code string, store func() (*domain.CheckpointConfig, error)) error {
	r.Mu.Lock()
	defer r.Mu.Unlock()

	nextState, err := r.compilePredicateState(ctx, code)
	if err != nil {
		return err
	}
	updated, err := store()
	if err != nil {
		return err
	}

	r.stateMu.Lock()
	if updated != nil {
		r.config = *updated
	} else {
		r.config.LuaContent = code
	}
	enabled := r.config.Enabled
	r.scriptStatus = domain.CheckpointScriptStatusReady
	r.scriptError = ""
	r.stateMu.Unlock()

	if enabled {
		r.LuaState = nextState
	} else {
		r.LuaState = nil
	}
	return nil
}

// SetEnabled persists the enabled flag via store and either tears down the VM
// (when disabling) or compiles the script if ready (when enabling). A store
// error leaves runtime state untouched; a compile failure while enabling
// quarantines Checkpoint into script_error and returns nil storeErr with the
// compile error in compileErr.
func (r *CheckpointRuntime) SetEnabled(ctx context.Context, enabled bool, store func() (*domain.CheckpointConfig, error)) (compileErr error, storeErr error) {
	r.Mu.Lock()
	defer r.Mu.Unlock()

	updated, err := store()
	if err != nil {
		return nil, err
	}

	r.stateMu.Lock()
	if updated != nil {
		r.config = *updated
	} else {
		r.config.Enabled = enabled
	}
	status := r.scriptStatus
	code := r.config.LuaContent
	r.stateMu.Unlock()

	if !enabled {
		r.LuaState = nil
		return nil, nil
	}
	if status != domain.CheckpointScriptStatusReady {
		r.LuaState = nil
		return nil, nil
	}
	if r.LuaState != nil {
		return nil, nil
	}
	state, err := r.compilePredicateState(ctx, code)
	if err != nil {
		r.LuaState = nil
		r.setState(domain.CheckpointScriptStatusError, err.Error())
		return err, nil
	}
	r.LuaState = state
	r.setState(domain.CheckpointScriptStatusReady, "")
	return nil, nil
}

// Close cancels any active predicate execution, waits for it to return, and
// releases the Lua VM.
func (r *CheckpointRuntime) Close() {
	if r == nil {
		return
	}
	if r.CancelExecution != nil {
		r.CancelExecution()
	}
	r.Mu.Lock()
	r.LuaState = nil
	r.Mu.Unlock()
}

// ShouldInterceptRequest evaluates interceptRequest(request) in the isolated VM.
func (r *CheckpointRuntime) ShouldInterceptRequest(req *Request) (bool, error) {
	ctx := context.Background()
	if req != nil && req.Request != nil {
		ctx = req.Request.Context()
	}
	return r.callPredicate(ctx, checkpointHookInterceptRequest, "req", req)
}

// ShouldInterceptResponse evaluates interceptResponse(response) in the isolated VM.
func (r *CheckpointRuntime) ShouldInterceptResponse(res *http.Response) (bool, error) {
	return r.callPredicate(responseContext(res), checkpointHookInterceptResponse, "res", res)
}

// ShouldInterceptWebSocketMessage evaluates interceptWebSocketMessage(message)
// in the isolated VM.
func (r *CheckpointRuntime) ShouldInterceptWebSocketMessage(message *marasiws.Message) (bool, error) {
	return r.callPredicate(context.Background(), checkpointHookInterceptWebSocketMessage, "wsmsg", message)
}

// ShouldInterceptStreamMessage evaluates interceptStreamMessage(message) in
// the isolated VM.
func (r *CheckpointRuntime) ShouldInterceptStreamMessage(message *stream.LiveMessage) (bool, error) {
	return r.callPredicate(context.Background(), checkpointHookInterceptStreamMessage, streamMessageType, message)
}

func (r *CheckpointRuntime) setState(status domain.CheckpointScriptStatus, errMsg string) {
	r.stateMu.Lock()
	r.scriptStatus = status
	r.scriptError = errMsg
	r.stateMu.Unlock()
}

func (r *CheckpointRuntime) predicateBudget() time.Duration {
	if r.Budget > 0 {
		return r.Budget
	}
	return DefaultCheckpointPredicateBudget
}

func (r *CheckpointRuntime) beginPredicateExecution(ctx context.Context, l *lua.State) (interrupted *bool, finish func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	execCtx, cancel := context.WithTimeout(ctx, r.predicateBudget())
	stop := func() bool { return false }
	if r.ExecutionContext != nil {
		stop = context.AfterFunc(r.ExecutionContext, cancel)
		if r.ExecutionContext.Err() != nil {
			cancel()
		}
	}
	release := func() {}
	if r.TrackExecution != nil {
		release = r.TrackExecution()
	}
	var tripped bool
	lua.SetDebugHook(l, func(l *lua.State, _ lua.Debug) {
		if err := execCtx.Err(); err != nil {
			tripped = true
			// If pcall catches this error, interrupt again on the very next instruction.
			lua.SetDebugHook(l, lua.DebugHook(l), lua.MaskCount, 1)
			lua.Errorf(l, "checkpoint predicate interrupted: %s", err.Error())
		}
	}, lua.MaskCount, 1000)

	return &tripped, func() {
		lua.SetDebugHook(l, nil, 0, 0)
		stop()
		cancel()
		release()
	}
}

func (r *CheckpointRuntime) compilePredicateState(ctx context.Context, code string) (*lua.State, error) {
	l := lua.NewState()
	openCheckpointStandardLibraries(l)
	registerCheckpointPredicateAPI(l)

	tripped, finish := r.beginPredicateExecution(ctx, l)
	defer finish()

	if err := lua.DoString(l, code); err != nil {
		luaErr := popLuaError(l, err)
		if *tripped {
			return nil, fmt.Errorf("%w: %w", ErrCheckpointInterrupted, luaErr)
		}
		return nil, luaErr
	}
	if *tripped {
		return nil, ErrCheckpointInterrupted
	}
	return l, nil
}

func (r *CheckpointRuntime) callPredicate(ctx context.Context, hook, metatable string, value any) (bool, error) {
	r.Mu.Lock()
	defer r.Mu.Unlock()

	if r.LuaState == nil {
		return false, nil
	}
	l := r.LuaState
	top := l.Top()
	defer l.SetTop(top)

	tripped, finish := r.beginPredicateExecution(ctx, l)
	defer finish()

	l.Global(hook)
	if !l.IsFunction(-1) {
		return false, nil
	}
	if r.OnPredicateEnter != nil {
		r.OnPredicateEnter()
	}

	l.PushUserData(value)
	lua.SetMetaTableNamed(l, metatable)
	if err := l.ProtectedCall(1, 1, 0); err != nil {
		luaErr := popLuaError(l, err)
		if *tripped {
			return false, fmt.Errorf("%w: calling %s: %w", ErrCheckpointInterrupted, hook, luaErr)
		}
		return false, fmt.Errorf("calling %s: %w", hook, luaErr)
	}
	if *tripped {
		return false, fmt.Errorf("%w: calling %s", ErrCheckpointInterrupted, hook)
	}
	return l.ToBoolean(-1), nil
}

// openCheckpointStandardLibraries opens only sandboxed pure Lua stdlib tables
// (base, table, math, bit32) and removes load/loadfile/dofile/require/
// collectgarbage/print.
func openCheckpointStandardLibraries(l *lua.State) {
	openStandardLibraries(l)
	l.PushNil()
	l.SetGlobal("print")
}

// registerCheckpointPredicateAPI populates the isolated Checkpoint VM with
// read-only inspection userdata types and the pure-helper-only marasi subset.
func registerCheckpointPredicateAPI(l *lua.State) {
	temp := &Runtime{regState: l}

	registerReadOnlyType := func(name string, methods []APIFunction, toString func(*lua.State) int) {
		RegisterType(temp, name, "", methods, toString)
	}

	cookieMethods, cookieToString := cookieReadOnlyMethods()
	registerReadOnlyType("cookie", cookieMethods, cookieToString)

	headerMethods, headerToString := headerReadOnlyMethods()
	registerReadOnlyType("header", headerMethods, headerToString)

	urlMethods, urlToString := urlReadOnlyMethods()
	registerReadOnlyType("url", urlMethods, urlToString)

	reqMethods, reqToString := requestReadOnlyMethods()
	registerReadOnlyType("req", reqMethods, reqToString)

	wsMethods, wsToString := webSocketMessageReadOnlyMethods()
	registerReadOnlyType("wsmsg", wsMethods, wsToString)

	streamMethods, streamToString := streamMessageReadOnlyMethods()
	registerReadOnlyType(streamMessageType, streamMethods, streamToString)

	resMethods, resToString := responseReadOnlyMethods()
	registerReadOnlyType("res", resMethods, resToString)

	RegisterRegexType(temp)

	// Pure-helper-only marasi table: zero top-level privileged methods.
	l.NewTable()
	l.SetGlobal("marasi")

	registerStringsLibrary(temp)
	registerRegexLibrary(temp)
	registerEncodingLibrary(temp)
	registerCryptoLibrary(temp)
	registerPureUtilsLibrary(temp)
}
