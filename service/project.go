package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/internal/filelock"
	"github.com/tfkr-ae/marasi/localstore"
	"github.com/tfkr-ae/marasi/report"
	"github.com/tfkr-ae/marasi/scope"
	"github.com/tfkr-ae/marasi/stream"
	"github.com/tfkr-ae/marasi/wordlist"
)

const (
	// waitReportDelay is how long a switch waits on project work before it
	// reports what it is waiting for.
	waitReportDelay = 500 * time.Millisecond
	// waitReportInterval is how often a waiting switch checks for a change.
	waitReportInterval = 100 * time.Millisecond
)

var (
	// ErrProjectAlreadyOpen means another service instance owns the target.
	ErrProjectAlreadyOpen = errors.New("project already open")
	// ErrProjectBusy means project-bound work prevents a safe handoff.
	ErrProjectBusy = errors.New("project busy")
	// ErrProjectCleanup means the target was published but old cleanup failed.
	ErrProjectCleanup = errors.New("project cleanup failed")
)

type openProject struct {
	path      string
	projectID uuid.UUID
	resources marasi.ProjectResources
	// packageMu serializes installing, approving, enabling, replacing and
	// uninstalling extension packages, so the digest an approval checks is the
	// one it records and loads. Take it before extensionsMu and fingerprintMu.
	packageMu sync.Mutex
	// extensionsMu guards resources.Extensions and extStates, which change when
	// an extension is added, updated, approved, revoked, or removed.
	extensionsMu sync.Mutex
	// fingerprintMu serializes data_fingerprint recomputation and marasi.db
	// updates so concurrent local writes cannot persist a stale fingerprint.
	fingerprintMu sync.Mutex
	// workshopMu serializes Bench hook attach/detach operations on the open project.
	workshopMu   sync.Mutex
	extStates    map[uuid.UUID]*extensionEvalState
	workshopHook *workshopHookState
	workshopRuns *workshopRunsTracker
	unlock       func() error
	// cancelJobs stops the project's background jobs, and jobsDone closes
	// when they have returned. They are set and used only with
	// ProjectLifecycle.mu held.
	cancelJobs context.CancelFunc
	jobsDone   <-chan struct{}
}

// ProjectLifecycle owns the one open project of a service instance.
type ProjectLifecycle struct {
	mu               sync.Mutex
	statusMu         sync.RWMutex
	proxy            *marasi.Proxy
	configDir        string
	wordlists        wordlist.Provider
	logger           *slog.Logger
	open             *openProject
	gate             *projectGate
	prepare          func(context.Context, string) (marasi.ProjectResources, error)
	lock             func(string) (func() error, error)
	flushOpenProject func() error
	// opening, backingUp, upgrading and openingFailed announce a switch from
	// its start: every opening ends in opened or openingFailed.
	opening       func(target string)
	backingUp     func(target string)
	upgrading     func(target string, step db.MigrationStep)
	openingFailed func(target string, err error)
	opened        func(path string, generation uint64)
	// waiting receives what a switch to the target project is still waiting
	// for. waitReportDelay is how long a switch waits before it reports.
	waiting         func(target string, waits []ProjectWait)
	waitReportDelay time.Duration
	logAdded        func(*domain.Log)
	// scopeChanged is called after each write to the live project's scope.
	scopeChanged func(scope.State)
	// globalScope merges the machine's global scope rules into each
	// project it opens.
	globalScope      *globalScope
	localStore       *localStoreHandle
	armoryRunUpdated func(*domain.ArmoryRun)
	// armoryFailedAttemptRecorded announces each failed attempt a run stores.
	armoryFailedAttemptRecorded func(*domain.ArmoryFailedAttempt)
	// publishEvent publishes control API SSE events triggered by Lua project APIs.
	publishEvent func(name string, payload any)
	// publishLiveEvent publishes bounded live-only SSE events (such as workshop.hook.log).
	publishLiveEvent func(id uuid.UUID, name string, payload any)
	// workshopHooksBudget overrides the default 2s Hooks VM timeout for Bench hooks in tests.
	workshopHooksBudget time.Duration
	extensionOptions    []func(*extensions.Runtime) error
	jobEvents           jobEvents
	jobBatch            func(ctx context.Context, path string, runner jobRunner, name domain.JobName) (int, bool, error)
	// jobProgressInterval is the shortest time between two progress
	// reports for one job.
	jobProgressInterval time.Duration
	executionContext    context.Context
	cancelExecution     context.CancelFunc
	// preparedMeta transfers per-project metadata (project_id and evaluated
	// extension states) from prepareProject to Open/reopen under lifecycle.mu
	// without changing the prepare hook signature used by tests.
	preparedMeta map[string]preparedProjectMeta
}

// NewProjectLifecycle creates a lifecycle with no open project. Open must
// succeed before the service instance starts accepting work. Every project it
// opens applies extensionOptions to each extension before that extension's
// code runs, so an embedder's hooks are in place for top-level code and startup.
func NewProjectLifecycle(proxy *marasi.Proxy, configDir string, wordlists wordlist.Provider, logger *slog.Logger, extensionOptions ...func(*extensions.Runtime) error) *ProjectLifecycle {
	executionContext, cancelExecution := context.WithCancel(context.Background())
	localStore := newLocalStoreHandle(configDir)
	lifecycle := &ProjectLifecycle{
		executionContext: executionContext,
		cancelExecution:  cancelExecution,
		proxy:            proxy,
		configDir:        configDir,
		wordlists:        wordlists,
		logger:           logger,
		extensionOptions: extensionOptions,
		lock:             acquireProjectOwnership,
		gate:             newProjectGate(),
		globalScope:      newGlobalScope(configDir, localStore),
		localStore:       localStore,
	}
	lifecycle.prepare = lifecycle.prepareProject
	lifecycle.jobBatch = runJobBatch
	lifecycle.jobProgressInterval = jobProgressInterval
	lifecycle.waitReportDelay = waitReportDelay
	lifecycle.flushOpenProject = proxy.CloseLiveTrafficAndFlush
	if proxy != nil && strings.TrimSpace(configDir) != "" {
		proxy.SetLocalStoreProvider(localStore.get)
	}
	_ = proxy.WithOptions(marasi.WithWorkAdmission(lifecycle.gate.admit))
	return lifecycle
}

// Path returns the canonical path of the open project.
func (lifecycle *ProjectLifecycle) Path() string {
	lifecycle.statusMu.RLock()
	defer lifecycle.statusMu.RUnlock()
	if lifecycle.open == nil {
		return ""
	}
	return lifecycle.open.path
}

// Open prepares target before publishing it as the open project.
func (lifecycle *ProjectLifecycle) Open(ctx context.Context, target string) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lifecycle.executionContext, cancel)
	defer stop()
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()

	path, err := ResolveProjectPath(target)
	if err != nil {
		return err
	}
	if lifecycle.Path() == path {
		return nil
	}
	if lifecycle.opening != nil {
		lifecycle.opening(path)
	}
	defer func() {
		// A cleanup failure comes after the target was published as opened,
		// and is logged where it happens.
		if err == nil || errors.Is(err, ErrProjectCleanup) {
			return
		}
		if lifecycle.openingFailed != nil {
			lifecycle.openingFailed(path, err)
		}
		// The caller gets only an error code, so log the cause. Another
		// owner, busy work and a cancelled request are not faults.
		if !errors.Is(err, ErrProjectAlreadyOpen) && !errors.Is(err, ErrProjectBusy) && !errors.Is(err, context.Canceled) {
			lifecycle.logError("Failed to open project", path, err)
		}
	}()

	existed := true
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		existed = false
	} else if err != nil {
		return fmt.Errorf("checking project %s: %w", path, err)
	}

	unlock, err := lifecycle.lock(path)
	if err != nil {
		return err
	}
	resources, err := lifecycle.prepare(ctx, path)
	if err != nil {
		removeCreated := !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
		return errors.Join(err, cleanupPreparedProject(path, existed || !removeCreated, resources, nil, unlock))
	}
	targetProject := lifecycle.newOpenProject(path, resources, unlock)

	// A launch held at Checkpoint or an in-flight Workshop script keeps the
	// project busy. Interrupt both first so they finish in the project they started in.
	lifecycle.proxy.InterruptLaunches()
	lifecycle.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
	old := lifecycle.openProject()
	if old != nil && old.workshopRuns != nil {
		old.workshopRuns.cancelAll()
	}
	stopReporting := lifecycle.reportWaits(path)
	defer stopReporting()
	unblock, err := lifecycle.waitForHandoff(ctx, old)
	if err != nil {
		return errors.Join(err, cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
	}
	defer unblock()
	// Interrupt any launch, launch connection, or Workshop script that started
	// while waitForHandoff was draining earlier admitted handlers.
	lifecycle.proxy.InterruptLaunches()
	lifecycle.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
	if old != nil && old.workshopRuns != nil {
		old.workshopRuns.cancelAll()
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
	}
	flushed := make(chan error, 1)
	flush := lifecycle.flushOpenProject
	go func() { flushed <- flush() }()
	select {
	case err := <-flushed:
		if err != nil {
			return errors.Join(err, cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
		}
	case <-ctx.Done():
		return errors.Join(ctx.Err(), cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
	}
	// Closing a WebSocket can run Lua on its peer's final frame. Drain that
	// work, its nested requests, and any Checkpoint item it held before
	// replacing repositories.
	if lifecycle.armoryBusy(old) {
		return errors.Join(ErrProjectBusy, cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
	}
	if err := lifecycle.gate.seal(ctx); err != nil {
		return errors.Join(err, cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
	}
	stopReporting()
	// The late nested requests may have queued persistence after the first
	// flush. The seal keeps anything else from queuing more.
	if err := lifecycle.flushOpenProject(); err != nil {
		return errors.Join(err, cleanupPreparedProject(path, true, resources, targetProject.workshopHook, unlock))
	}

	lifecycle.proxy.SetProjectResources(resources)
	generation := lifecycle.gate.publish()
	lifecycle.setOpen(targetProject)
	lifecycle.stopUntrustedExtensions(ctx, targetProject)
	lifecycle.stopUntrustedCheckpoint(ctx, targetProject)
	if old != nil && lifecycle.opened != nil {
		lifecycle.opened(path, generation)
	}
	lifecycle.announceWorkshopHookOnOpen(targetProject)
	if repository, ok := resources.Repository.(*eventLogRepository); ok {
		repository.startPublishing()
	}
	lifecycle.startJobs(targetProject)
	if old == nil {
		return nil
	}
	if err := closeProject(old); err != nil {
		lifecycle.logError("Failed to clean up previous project", old.path, err)
		return errors.Join(ErrProjectCleanup, err)
	}
	return nil
}

// eventLogRepository is the repository the proxy holds for an open project.
// It wraps the project's *db.Repository to publish log.added once a log is
// stored, holding events until startPublishing. It embeds the interface, so
// only RepositoryProvider methods pass through: a type assertion on it to
// *db.Repository, or to an interface with any other method, fails. Service
// code that needs such a method unwraps it, as projectJobRunner does.
type eventLogRepository struct {
	marasi.RepositoryProvider
	mu         sync.Mutex
	onStored   func(*domain.Log)
	publishing bool
	pending    []*domain.Log
}

func (repository *eventLogRepository) InsertLog(entry *domain.Log) error {
	if err := repository.RepositoryProvider.InsertLog(entry); err != nil {
		return err
	}
	repository.mu.Lock()
	if !repository.publishing {
		repository.pending = append(repository.pending, entry)
		repository.mu.Unlock()
		return nil
	}
	repository.mu.Unlock()
	repository.onStored(entry)
	return nil
}

func (repository *eventLogRepository) startPublishing() {
	repository.mu.Lock()
	repository.publishing = true
	pending := repository.pending
	repository.pending = nil
	repository.mu.Unlock()
	for _, entry := range pending {
		repository.onStored(entry)
	}
}

// waitForHandoff blocks admission until in-flight work finishes, including
// held Checkpoint items. Checkpoint routes are not admitted, so a held item
// can still be forwarded or dropped while admission is blocked (docs/adr/2026-10-17-project-switch-waits-for-held-checkpoint-items.md).
func (lifecycle *ProjectLifecycle) waitForHandoff(ctx context.Context, project *openProject) (func(), error) {
	if lifecycle.armoryBusy(project) {
		return nil, ErrProjectBusy
	}
	// A held WebSocket message is not admitted work, so it is waited on here.
	unblock, err := lifecycle.gate.block(ctx, func() bool { return !lifecycle.proxy.HasPendingCheckpoint() })
	if err != nil {
		return nil, err
	}
	if lifecycle.armoryBusy(project) {
		unblock()
		return nil, ErrProjectBusy
	}
	if err := ctx.Err(); err != nil {
		unblock()
		return nil, err
	}
	return unblock, nil
}

// armoryBusy reports an active Armory run, which a switch refuses rather than
// waits for: the run's client owns it.
func (lifecycle *ProjectLifecycle) armoryBusy(project *openProject) bool {
	return project != nil && project.resources.Armory != nil && len(project.resources.Armory.ActiveRunIDs()) != 0
}

// ProjectWait is one thing a project switch is still waiting for.
type ProjectWait struct {
	// Kind is checkpoint, extension, or work.
	Kind string `json:"kind"`
	// ID is the Checkpoint item's id.
	ID string `json:"id,omitempty"`
	// Type is the Checkpoint item's type: request, response, or websocket.
	Type string `json:"type,omitempty"`
	// Summary is the first line of a held HTTP item, or a WebSocket message's direction.
	Summary string `json:"summary,omitempty"`
	// Name is the name of an extension whose Lua is running.
	Name string `json:"name,omitempty"`
	// Count is the number of other admitted requests and control calls.
	Count int `json:"count,omitempty"`
}

// checkpointSummary names a held Checkpoint item: a WebSocket frame's
// direction, or the first line of an HTTP request or response.
func checkpointSummary(item domain.CheckpointItem) string {
	if item.Type == domain.CheckpointTypeWebSocket {
		return item.Direction
	}
	line, _, _ := strings.Cut(string(item.Raw), "\n")
	return strings.TrimSuffix(line, "\r")
}

// projectWaits lists the project work a switch is waiting for: held
// Checkpoint items, running extensions, then other admitted work.
func (lifecycle *ProjectLifecycle) projectWaits() []ProjectWait {
	var waits []ProjectWait
	heldHTTP := 0
	for _, item := range lifecycle.proxy.CheckpointItems() {
		switch item.Type {
		case domain.CheckpointTypeWebSocket, domain.CheckpointTypeStream, domain.CheckpointTypeTrailer:
			// Not admitted work: a streamed pair releases its admission once
			// its heads are out (docs/adr/2026-11-21-project-switch-and-shutdown-cancel-live-streamed-pairs.md).
		default:
			heldHTTP++
		}
		waits = append(waits, ProjectWait{Kind: "checkpoint", ID: item.ID.String(), Type: item.Type, Summary: checkpointSummary(item)})
	}
	active, running := lifecycle.gate.snapshot()
	for _, name := range running {
		waits = append(waits, ProjectWait{Kind: "rig", Name: name})
	}
	// A held HTTP item is admitted work, so it is counted once, as the item.
	if other := active - heldHTTP; other > 0 {
		waits = append(waits, ProjectWait{Kind: "work", Count: other})
	}
	return waits
}

// reportWaits reports what a switch to target waits for once it has waited
// waitReportDelay, then again each time that changes. The returned stop is
// idempotent and returns once reporting has ended.
func (lifecycle *ProjectLifecycle) reportWaits(target string) func() {
	if lifecycle.waiting == nil {
		return func() {}
	}
	done, finished := make(chan struct{}), make(chan struct{})
	delay := lifecycle.waitReportDelay
	go func() {
		defer close(finished)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
		}
		ticker := time.NewTicker(waitReportInterval)
		defer ticker.Stop()
		var last []ProjectWait
		for {
			if waits := lifecycle.projectWaits(); len(waits) != 0 && !slices.Equal(waits, last) {
				lifecycle.waiting(target, waits)
				last = waits
			}
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(done)
		<-finished
	})
}

// Admit admits project-bound work and returns its matching release operation
// and the open-project generation it runs in.
func (lifecycle *ProjectLifecycle) Admit(ctx context.Context) (func(), uint64, error) {
	return lifecycle.gate.admit(ctx, false)
}

// Generation returns the open project's current generation without blocking on
// the project gate.
func (lifecycle *ProjectLifecycle) Generation() uint64 {
	return lifecycle.gate.currentGeneration()
}

// LocalStore returns the instance machine's local SQLite store (configDir/marasi.db),
// opening it on first use.
func (lifecycle *ProjectLifecycle) LocalStore(ctx context.Context) (*localstore.Store, error) {
	return lifecycle.localStore.get(ctx)
}

// Shutdown flushes, closes, and releases the open project and closes the
// machine-local store if opened.
func (lifecycle *ProjectLifecycle) Shutdown() error {
	// Interrupt before taking mu: an open may be waiting for running Lua.
	lifecycle.cancelExecution()
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	project := lifecycle.openProject()
	if project == nil {
		return lifecycle.localStore.close()
	}
	lifecycle.proxy.InterruptLaunches()
	lifecycle.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
	if project.workshopRuns != nil {
		project.workshopRuns.cancelAll()
	}
	unblock, err := lifecycle.gate.block(context.Background(), nil)
	if err != nil {
		return errors.Join(err, lifecycle.localStore.close())
	}
	defer unblock()
	flushErr := lifecycle.proxy.CloseLiveTrafficAndFlush()
	cleanupErr := closeProject(project)
	if cleanupErr == nil {
		lifecycle.setOpen(nil)
	}
	localStoreErr := lifecycle.localStore.close()
	return errors.Join(flushErr, cleanupErr, localStoreErr)
}

// projectRelease is an open project given up for a restart. Until reopen or
// abandon, no project can open and no project work is admitted.
type projectRelease struct {
	path string
	// reopen takes the project back and admits work again. It is nil when
	// nothing was released.
	reopen func(context.Context) error
	// abandon leaves the project closed, for an instance about to exit.
	abandon func()
}

// release ends launches and Armory runs, waits for admitted work, then
// flushes, closes, and unlocks the open project so a successor can own it
// (docs/adr/2026-10-18-restart-hands-over-and-rolls-back.md). dropHeld is called while waiting, so an item held during the
// wait does not keep the project busy; when it fails instead, the release
// stops and returns its error with nothing released.
func (lifecycle *ProjectLifecycle) release(ctx context.Context, dropHeld func() error) (projectRelease, error) {
	lifecycle.mu.Lock()
	project := lifecycle.openProject()
	if project == nil {
		lifecycle.mu.Unlock()
		return projectRelease{}, errors.New("no open project")
	}
	lifecycle.proxy.InterruptLaunches()
	lifecycle.proxy.CloseLaunchConnections(domain.LaunchConnectionReasonInterrupted)
	if project.workshopRuns != nil {
		project.workshopRuns.cancelAll()
	}
	if project.resources.Armory != nil {
		project.resources.Armory.Shutdown()
	}
	blockCtx, cancelBlock := context.WithCancelCause(ctx)
	defer cancelBlock(nil)
	unblock, err := lifecycle.gate.block(blockCtx, func() bool {
		if err := dropHeld(); err != nil {
			cancelBlock(err)
			return false
		}
		return !lifecycle.proxy.HasPendingCheckpoint()
	})
	if err != nil {
		lifecycle.mu.Unlock()
		if cause := context.Cause(blockCtx); cause != nil && ctx.Err() == nil {
			err = cause
		}
		return projectRelease{}, err
	}
	finished := false
	finish := func() {
		if !finished {
			finished = true
			lifecycle.mu.Unlock()
		}
	}
	path := project.path
	reopen := func(ctx context.Context) error {
		defer finish()
		defer unblock()
		unlock, err := lifecycle.lock(path)
		if err != nil {
			return err
		}
		resources, err := lifecycle.prepare(ctx, path)
		if err != nil {
			return errors.Join(err, cleanupPreparedProject(path, true, resources, nil, unlock))
		}
		target := lifecycle.newOpenProject(path, resources, unlock)
		lifecycle.proxy.SetProjectResources(resources)
		lifecycle.gate.publish()
		lifecycle.setOpen(target)
		lifecycle.stopUntrustedExtensions(ctx, target)
		lifecycle.stopUntrustedCheckpoint(ctx, target)
		if repository, ok := resources.Repository.(*eventLogRepository); ok {
			repository.startPublishing()
		}
		lifecycle.startJobs(target)
		return nil
	}
	// An abandoned project is never reopened here: a switch that was waiting
	// for the restart fails rather than open a project in an exiting instance.
	abandon := func() {
		lifecycle.cancelExecution()
		lifecycle.gate.close()
		finish()
	}
	released := projectRelease{path: path, reopen: reopen, abandon: abandon}
	flushErr := lifecycle.proxy.CloseLiveTrafficAndFlush()
	closeErr := closeProject(project)
	lifecycle.setOpen(nil)
	return released, errors.Join(flushErr, closeErr)
}

func (lifecycle *ProjectLifecycle) openProject() *openProject {
	lifecycle.statusMu.RLock()
	defer lifecycle.statusMu.RUnlock()
	return lifecycle.open
}

func (lifecycle *ProjectLifecycle) setOpen(project *openProject) {
	lifecycle.statusMu.Lock()
	lifecycle.open = project
	lifecycle.statusMu.Unlock()
}

func (lifecycle *ProjectLifecycle) newOpenProject(path string, resources marasi.ProjectResources, unlock func() error) *openProject {
	meta := lifecycle.preparedMeta[path]
	delete(lifecycle.preparedMeta, path)
	if meta.projectID == uuid.Nil && resources.Repository != nil {
		if id, err := resources.Repository.GetProjectID(); err == nil {
			meta.projectID = id
		}
	}
	if meta.extStates == nil {
		meta.extStates = make(map[uuid.UUID]*extensionEvalState)
	}
	hookState := meta.workshopHook
	if hookState == nil {
		hookState = newDetachedWorkshopHookState()
	}
	return &openProject{
		path:         path,
		projectID:    meta.projectID,
		resources:    resources,
		extStates:    meta.extStates,
		workshopHook: hookState,
		workshopRuns: newWorkshopRunsTracker(),
		unlock:       unlock,
	}
}

func (lifecycle *ProjectLifecycle) announceWorkshopHookOnOpen(project *openProject) {
	if lifecycle == nil || lifecycle.publishEvent == nil || project == nil || project.workshopHook == nil {
		return
	}
	snap := project.workshopHook.statusSnapshot()
	switch snap.Status {
	case domain.WorkshopHookStatusUntrustedPending:
		lifecycle.publishEvent("workshop.hook.pending", snap)
	case domain.WorkshopHookStatusAttached:
		lifecycle.publishEvent("workshop.hook.attached", snap)
	}
}

func (lifecycle *ProjectLifecycle) prepareProject(ctx context.Context, path string) (marasi.ProjectResources, error) {
	isNewProject := false
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		isNewProject = true
	} else if err != nil {
		return marasi.ProjectResources{}, fmt.Errorf("checking project %s: %w", path, err)
	}

	var options []db.Option
	if lifecycle.backingUp != nil {
		options = append(options, db.WithMigrationBackup(func() {
			lifecycle.backingUp(path)
		}))
	}
	if lifecycle.upgrading != nil {
		options = append(options, db.WithMigrationProgress(func(step db.MigrationStep) {
			lifecycle.upgrading(path, step)
		}))
	}
	connection, err := db.New(path, lifecycle.logger, options...)
	if errors.Is(err, domain.ErrNewerMarasi) {
		// Shown to the user as it is, and it already names the project.
		return marasi.ProjectResources{}, err
	}
	if err != nil {
		return marasi.ProjectResources{}, fmt.Errorf("opening project: %w", err)
	}
	repository := db.NewProxyRepo(connection)
	logRepository := &eventLogRepository{
		RepositoryProvider: repository,
		onStored:           lifecycle.publishLogAdded,
	}
	resources := marasi.ProjectResources{Repository: logRepository}
	fail := func(err error) (marasi.ProjectResources, error) {
		delete(lifecycle.preparedMeta, path)
		return resources, err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}

	projectID, err := repository.GetProjectID()
	if err != nil {
		return fail(fmt.Errorf("reading project id: %w", err))
	}

	var store *localstore.Store
	if s, err := lifecycle.localStore.getIfExists(ctx); err == nil {
		store = s
	} else if !errors.Is(err, errLocalStoreUnavailable) {
		return fail(fmt.Errorf("opening local store: %w", err))
	}

	if isNewProject && store != nil {
		if err := lifecycle.snapshotAutoIncludePackages(ctx, path, projectID, logRepository, store); err != nil {
			return fail(err)
		}
	}

	resources.Scope, err = scope.Open(repository)
	if err != nil {
		return fail(err)
	}
	// The in_scope query field judges stored pairs against this scope.
	repository.SetScopeStatus(resources.Scope)
	// Before the change callback: clients reread the merged scope on
	// project.opened.
	if err := lifecycle.globalScope.open(ctx, resources.Scope); err != nil {
		return fail(err)
	}
	// Only the live scope is announced: a project that is still opening
	// goes live only if the open succeeds, and clients reread the scope on
	// project.opened.
	resources.Scope.OnChange(func(store *scope.Store, state scope.State) {
		if lifecycle.proxy.Scope == store && lifecycle.scopeChanged != nil {
			lifecycle.scopeChanged(state)
		}
	})

	waypointText, err := repository.GetWaypointText()
	if err != nil {
		return fail(fmt.Errorf("loading project waypoints: %w", err))
	}
	waypointSnap, err := domain.CompileWaypoints(waypointText)
	if err != nil {
		return fail(fmt.Errorf("compiling project waypoints: %w", err))
	}
	resources.WaypointSnapshot = waypointSnap
	resources.Waypoints = waypointSnap.Map()
	if err := ctx.Err(); err != nil {
		return fail(err)
	}

	// A local read: opening a project never waits on the network, and a
	// selection this machine lacks still opens and fails its traffic closed.
	selection, err := marasi.LoadUpstreamProxySelection(repository)
	if errors.Is(err, marasi.ErrInvalidUpstreamProxy) {
		// The selection is the raw value, which no list entry matches, so
		// the project opens and its traffic fails closed.
		err = nil
	}
	if err != nil {
		return fail(fmt.Errorf("loading the upstream proxy selection: %w", err))
	}
	resources.UpstreamProxy = selection

	storedExtensions, err := repository.GetExtensions()
	if err != nil {
		return fail(fmt.Errorf("loading project extensions: %w", err))
	}
	extensionService := lifecycle.newStagedExtensionService(logRepository, resources.Scope)
	resources.Extensions = make([]*extensions.Runtime, 0, len(storedExtensions))
	extStates := make(map[uuid.UUID]*extensionEvalState, len(storedExtensions))
	for _, stored := range storedExtensions {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if stored.State == domain.ExtensionStateRemoved {
			extStates[stored.ID] = &extensionEvalState{
				ID:     stored.ID,
				State:  domain.ExtensionStateRemoved,
				Status: domain.ExtensionStatusRemoved,
			}
			continue
		}
		runtime := lifecycle.newExtensionRuntime(stored)
		resources.Extensions = append(resources.Extensions, runtime)
		st, err := lifecycle.evaluateAndLoadExtension(ctx, path, projectID, logRepository, extensionService, store, stored, runtime)
		if err != nil {
			return fail(fmt.Errorf("evaluating project extension %s: %w", stored.Name, err))
		}
		extStates[stored.ID] = st
	}

	checkpointCfg, err := repository.GetCheckpointConfig()
	if err != nil {
		return fail(fmt.Errorf("loading checkpoint config: %w", err))
	}
	resources.Checkpoint, err = lifecycle.prepareCheckpoint(ctx, *checkpointCfg, logRepository)
	if err != nil {
		return fail(fmt.Errorf("preparing checkpoint: %w", err))
	}

	workshopHook, err := lifecycle.prepareWorkshopHook(ctx, path, projectID, logRepository, extensionService, store)
	if err != nil {
		return fail(fmt.Errorf("preparing workshop hook: %w", err))
	}
	resources.WorkshopHook = workshopHook.runtime

	resources.ReportGenerator, err = report.NewGenerator(repository, report.WithConfigDir(lifecycle.configDir))
	if err != nil {
		return fail(fmt.Errorf("preparing report generator: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// No run of this project executes yet: the lock is held and the Armory
	// manager is not created, so an in-progress or paused run outlived an instance that
	// stopped mid-run.
	if err := repository.CancelInterruptedArmoryRuns(); err != nil {
		return fail(err)
	}
	armoryManager, err := armory.NewManager(repository, lifecycle.wordlists, lifecycle.proxy.SendArmoryRequest)
	if err != nil {
		return fail(fmt.Errorf("preparing armory manager: %w", err))
	}
	armoryManager.SetRunUpdated(lifecycle.armoryRunUpdated)
	armoryManager.SetFailedAttemptRecorded(lifecycle.armoryFailedAttemptRecorded)
	armoryManager.SetProtoSchemas(lifecycle.proxy.ProtoSchemas())
	resources.Armory = armoryManager
	if lifecycle.preparedMeta == nil {
		lifecycle.preparedMeta = make(map[string]preparedProjectMeta)
	}
	lifecycle.preparedMeta[path] = preparedProjectMeta{
		projectID:    projectID,
		extStates:    extStates,
		workshopHook: workshopHook,
	}
	return resources, nil
}

func (lifecycle *ProjectLifecycle) publishLogAdded(entry *domain.Log) {
	if lifecycle.logAdded != nil {
		lifecycle.logAdded(entry)
	}
}

type stagedExtensionService struct {
	proxy             *marasi.Proxy
	client            *http.Client
	repository        marasi.RepositoryProvider
	scope             *scope.Store
	isOpen            func() bool
	getSecret         func(ctx context.Context, packageID, key string) (string, bool, error)
	documentLimits    func() domain.DocumentLimits
	onDocumentMutated func(ctx context.Context, ownerID string) error
	publishEvent      func(name string, payload any)
}

func (lifecycle *ProjectLifecycle) newStagedExtensionService(repo marasi.RepositoryProvider, scopeStore *scope.Store) stagedExtensionService {
	return stagedExtensionService{
		proxy:      lifecycle.proxy,
		client:     lifecycle.proxy.Client,
		repository: repo,
		scope:      scopeStore,
		isOpen: func() bool {
			project := lifecycle.openProject()
			return project != nil && project.resources.Repository == repo
		},
		getSecret: lifecycle.getExtensionSecretValue,
		documentLimits: func() domain.DocumentLimits {
			return lifecycle.proxy.DocumentLimits()
		},
		onDocumentMutated: func(ctx context.Context, ownerID string) error {
			extID, err := uuid.Parse(ownerID)
			if err != nil {
				return nil
			}
			project := lifecycle.openProject()
			if project == nil || project.resources.Repository != repo {
				return nil
			}
			return lifecycle.refreshProjectExtensionDataFingerprint(ctx, project, extID)
		},
		publishEvent: func(name string, payload any) {
			if lifecycle.publishEvent != nil {
				lifecycle.publishEvent(name, payload)
			}
		},
	}
}

func (service stagedExtensionService) GetDocumentRepo() (domain.DocumentRepository, error) {
	if service.repository == nil {
		return nil, marasi.ErrDocumentRepoNotFound
	}
	return service.repository, nil
}

func (service stagedExtensionService) DocumentLimits() domain.DocumentLimits {
	if service.documentLimits != nil {
		return service.documentLimits()
	}
	return domain.DefaultDocumentLimits()
}

func (service stagedExtensionService) OnDocumentCreated(ctx context.Context, meta domain.DocumentMetadata) error {
	if service.onDocumentMutated != nil {
		if err := service.onDocumentMutated(ctx, meta.OwnerID); err != nil {
			return err
		}
	}
	if service.publishEvent != nil {
		service.publishEvent("document.created", meta)
	}
	return nil
}

func (service stagedExtensionService) OnDocumentUpdated(ctx context.Context, meta domain.DocumentMetadata) error {
	if service.onDocumentMutated != nil {
		if err := service.onDocumentMutated(ctx, meta.OwnerID); err != nil {
			return err
		}
	}
	if service.publishEvent != nil {
		service.publishEvent("document.updated", meta)
	}
	return nil
}

func (service stagedExtensionService) OnDocumentDeleted(ctx context.Context, meta domain.DocumentMetadata) error {
	if service.onDocumentMutated != nil {
		if err := service.onDocumentMutated(ctx, meta.OwnerID); err != nil {
			return err
		}
	}
	if service.publishEvent != nil {
		service.publishEvent("document.deleted", newDocumentDeletedEvent(meta))
	}
	return nil
}

func (service stagedExtensionService) OnDocumentAttachmentCreated(ctx context.Context, change domain.DocumentAttachmentChange) error {
	if service.onDocumentMutated != nil {
		if err := service.onDocumentMutated(ctx, change.OwnerID); err != nil {
			return err
		}
	}
	if service.publishEvent != nil {
		service.publishEvent("document.attachment.created", documentAttachmentCreatedEvent{
			ID:         change.ID,
			DocumentID: change.DocumentID,
			OwnerType:  change.OwnerType,
			OwnerID:    change.OwnerID,
			Kind:       change.Kind,
			Filename:   change.Filename,
			MimeType:   change.MimeType,
			Size:       change.Size,
			CreatedAt:  change.CreatedAt,
		})
	}
	return nil
}

func (service stagedExtensionService) OnDocumentAttachmentDeleted(ctx context.Context, change domain.DocumentAttachmentChange) error {
	if service.onDocumentMutated != nil {
		if err := service.onDocumentMutated(ctx, change.OwnerID); err != nil {
			return err
		}
	}
	if service.publishEvent != nil {
		service.publishEvent("document.attachment.deleted", documentAttachmentDeletedEvent{
			ID:         change.ID,
			DocumentID: change.DocumentID,
			OwnerType:  change.OwnerType,
			OwnerID:    change.OwnerID,
			Kind:       change.Kind,
		})
	}
	return nil
}

func (service stagedExtensionService) OnTrafficMetadataUpdated(id uuid.UUID, metadata map[string]any) {
	if service.publishEvent != nil {
		service.publishEvent("metadata.updated", struct {
			ID       uuid.UUID      `json:"id"`
			Metadata map[string]any `json:"metadata"`
		}{ID: id, Metadata: metadata})
	}
}

func (service stagedExtensionService) OnTrafficNoteUpdated(id uuid.UUID, note string) {
	if service.publishEvent != nil {
		service.publishEvent("note.updated", noteBody{ID: id, Note: note})
	}
}

func (service stagedExtensionService) OnTrafficNoteDeleted(id uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("note.deleted", struct {
			ID uuid.UUID `json:"id"`
		}{ID: id})
	}
}

func (service stagedExtensionService) OnTrafficHighlightChanged(id uuid.UUID, count int) {
	if service.publishEvent != nil {
		sel, err := json.Marshal(struct {
			IDs []uuid.UUID `json:"ids"`
		}{IDs: []uuid.UUID{id}})
		if err != nil {
			return
		}
		service.publishEvent("traffic.changed", trafficChanged{
			Change:    changeHighlight,
			Count:     count,
			Selection: sel,
		})
	}
}

func (service stagedExtensionService) GetReportingRepo() (domain.ReportingRepository, error) {
	if service.repository == nil {
		return nil, marasi.ErrReportingRepoNotFound
	}
	return service.repository, nil
}

func (service stagedExtensionService) OnTestCaseCreated(tc *domain.TestCase, requests []uuid.UUID) {
	if service.publishEvent == nil {
		return
	}
	service.publishEvent("test-case.created", testCaseResponseFromDomain(tc))
	for _, reqID := range requests {
		service.publishEvent("test-case.linked", testCaseTrafficResponse{TestCaseID: tc.ID, ID: reqID})
	}
}

func (service stagedExtensionService) OnTestCaseUpdated(tc *domain.TestCase) {
	if service.publishEvent != nil {
		service.publishEvent("test-case.updated", testCaseResponseFromDomain(tc))
	}
}

func (service stagedExtensionService) OnTestCaseDeleted(id uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("test-case.deleted", struct {
			ID uuid.UUID `json:"id"`
		}{ID: id})
	}
}

func (service stagedExtensionService) OnTestCaseLinked(testCaseID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("test-case.linked", testCaseTrafficResponse{TestCaseID: testCaseID, ID: requestID})
	}
}

func (service stagedExtensionService) OnTestCaseUnlinked(testCaseID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("test-case.unlinked", testCaseTrafficResponse{TestCaseID: testCaseID, ID: requestID})
	}
}

func (service stagedExtensionService) OnFindingCreated(f *domain.Finding, requests []uuid.UUID) {
	if service.publishEvent == nil {
		return
	}
	service.publishEvent("finding.created", findingResponseFromDomain(f))
	for _, reqID := range requests {
		service.publishEvent("finding.linked", findingTrafficResponse{FindingID: f.ID, ID: reqID})
	}
}

func (service stagedExtensionService) OnFindingUpdated(f *domain.Finding) {
	if service.publishEvent != nil {
		service.publishEvent("finding.updated", findingResponseFromDomain(f))
	}
}

func (service stagedExtensionService) OnFindingDeleted(id uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("finding.deleted", struct {
			ID uuid.UUID `json:"id"`
		}{ID: id})
	}
}

func (service stagedExtensionService) OnFindingLinked(findingID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("finding.linked", findingTrafficResponse{FindingID: findingID, ID: requestID})
	}
}

func (service stagedExtensionService) OnFindingUnlinked(findingID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("finding.unlinked", findingTrafficResponse{FindingID: findingID, ID: requestID})
	}
}

func (service stagedExtensionService) OnFindingRetestCreated(retest *domain.Retest, requests []uuid.UUID) {
	if service.publishEvent == nil {
		return
	}
	service.publishEvent("finding.retest.created", findingRetestResponseFromDomain(retest))
	for _, reqID := range requests {
		service.publishEvent("finding.retest.linked", findingRetestTrafficResponse{
			FindingID: retest.FindingID,
			RetestID:  retest.ID,
			ID:        reqID,
		})
	}
}

func (service stagedExtensionService) OnFindingRetestUpdated(retest *domain.Retest) {
	if service.publishEvent != nil {
		service.publishEvent("finding.retest.updated", findingRetestResponseFromDomain(retest))
	}
}

func (service stagedExtensionService) OnFindingRetestDeleted(findingID, retestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("finding.retest.deleted", findingRetestDeletedResponse{FindingID: findingID, ID: retestID})
	}
}

func (service stagedExtensionService) OnFindingRetestLinked(findingID, retestID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("finding.retest.linked", findingRetestTrafficResponse{
			FindingID: findingID,
			RetestID:  retestID,
			ID:        requestID,
		})
	}
}

func (service stagedExtensionService) OnFindingRetestUnlinked(findingID, retestID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("finding.retest.unlinked", findingRetestTrafficResponse{
			FindingID: findingID,
			RetestID:  retestID,
			ID:        requestID,
		})
	}
}

func (service stagedExtensionService) OnArtifactCreated(artifact *domain.Artifact) {
	if service.publishEvent != nil {
		service.publishEvent("artifact.created", artifactResponseFromDomain(artifact))
	}
}

func (service stagedExtensionService) OnArtifactDeleted(id uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("artifact.deleted", artifactDeletedResponse{ID: id})
	}
}

func (service stagedExtensionService) GetLaunchpadRepo() (domain.LaunchpadRepository, error) {
	if service.repository == nil {
		return nil, marasi.ErrLaunchpadRepoNotFound
	}
	return service.repository, nil
}

func (service stagedExtensionService) DeleteLaunchpad(id uuid.UUID) error {
	if service.proxy == nil {
		return marasi.ErrLaunchpadRepoNotFound
	}
	return service.proxy.DeleteLaunchpad(id)
}

func (service stagedExtensionService) UnlinkRequestFromLaunchpad(requestID, launchpadID uuid.UUID) error {
	if service.proxy == nil {
		return marasi.ErrLaunchpadRepoNotFound
	}
	return service.proxy.UnlinkRequestFromLaunchpad(requestID, launchpadID)
}

func (service stagedExtensionService) MoveLaunchpadEntries(move domain.LaunchpadMove) ([]uuid.UUID, error) {
	if service.proxy == nil {
		return nil, marasi.ErrLaunchpadRepoNotFound
	}
	return service.proxy.MoveLaunchpadEntries(move)
}

func (service stagedExtensionService) LaunchWithOptions(options domain.LaunchOptions) (uuid.UUID, error) {
	if service.proxy == nil {
		return uuid.Nil, marasi.ErrLaunchpadRepoNotFound
	}
	return service.proxy.LaunchWithOptions(options)
}

func (service stagedExtensionService) OnLaunchpadCreated(lp *domain.Launchpad) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.created", launchpadSummaryFromDomain(lp))
	}
}

func (service stagedExtensionService) OnLaunchpadUpdated(lp *domain.Launchpad) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.updated", launchpadSummaryFromDomain(lp))
	}
}

func (service stagedExtensionService) OnLaunchpadDeleted(id uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.deleted", struct {
			ID uuid.UUID `json:"id"`
		}{ID: id})
	}
}

func (service stagedExtensionService) OnLaunchpadLinked(launchpadID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.linked", launchpadLink{LaunchpadID: launchpadID, RequestID: requestID})
	}
}

func (service stagedExtensionService) OnLaunchpadUnlinked(launchpadID, requestID uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.unlinked", launchpadLink{LaunchpadID: launchpadID, RequestID: requestID})
	}
}

func (service stagedExtensionService) OnLaunchpadEntryRenamed(launchpadID, requestID uuid.UUID, name string) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.entry_renamed", launchpadEntryRenamed{
			launchpadLink: launchpadLink{LaunchpadID: launchpadID, RequestID: requestID},
			Name:          name,
		})
	}
}

func (service stagedExtensionService) OnLaunchpadEntriesMoved(sourceID, targetID uuid.UUID, requestIDs []uuid.UUID) {
	if service.publishEvent != nil {
		service.publishEvent("launchpad.entries_moved", launchpadEntriesMoved{
			SourceLaunchpadID: sourceID,
			TargetLaunchpadID: targetID,
			RequestIDs:        requestIDs,
		})
	}
}

func (service stagedExtensionService) WaypointSnapshot() *domain.WaypointSnapshot {
	if service.proxy == nil {
		return domain.EmptyWaypointSnapshot()
	}
	return service.proxy.WaypointSnapshot()
}

func (service stagedExtensionService) ApplyWaypointChange(change func(domain.WaypointRepository) (bool, error)) (bool, error) {
	if service.proxy == nil {
		return false, marasi.ErrWaypointRepoNotFound
	}
	return service.proxy.ApplyWaypointChange(change)
}

func (service stagedExtensionService) OnWaypointAdded(snap *domain.WaypointSnapshot) {
	if service.publishEvent != nil {
		service.publishEvent("waypoint.added", waypointListFromSnapshot(snap))
	}
}

func (service stagedExtensionService) OnWaypointUpdated(snap *domain.WaypointSnapshot) {
	if service.publishEvent != nil {
		service.publishEvent("waypoint.updated", waypointListFromSnapshot(snap))
	}
}

func (service stagedExtensionService) OnWaypointRemoved(snap *domain.WaypointSnapshot) {
	if service.publishEvent != nil {
		service.publishEvent("waypoint.removed", waypointListFromSnapshot(snap))
	}
}

var (
	_ extensions.SecretProvider         = stagedExtensionService{}
	_ extensions.DocumentProvider       = stagedExtensionService{}
	_ extensions.TrafficEventObserver   = stagedExtensionService{}
	_ extensions.WebSocketProvider      = stagedExtensionService{}
	_ extensions.StreamsProvider        = stagedExtensionService{}
	_ extensions.LogbookProvider        = stagedExtensionService{}
	_ extensions.LogbookEventObserver   = stagedExtensionService{}
	_ extensions.LaunchpadProvider      = stagedExtensionService{}
	_ extensions.LaunchpadEventObserver = stagedExtensionService{}
	_ extensions.WaypointsProvider      = stagedExtensionService{}
	_ extensions.WaypointsEventObserver = stagedExtensionService{}
)

func (service stagedExtensionService) GetExtensionSecret(ctx context.Context, packageID, key string) (string, bool, error) {
	if service.getSecret == nil {
		return "", false, nil
	}
	return service.getSecret(ctx, packageID, key)
}

func (lifecycle *ProjectLifecycle) getExtensionSecretValue(ctx context.Context, packageID, key string) (string, bool, error) {
	if lifecycle == nil || lifecycle.localStore == nil {
		return "", false, nil
	}
	store, err := lifecycle.localStore.getIfExists(ctx)
	if errors.Is(err, errLocalStoreUnavailable) || (err == nil && store == nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	val, err := store.GetExtensionSecretValue(ctx, packageID, key)
	if errors.Is(err, localstore.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

func (service stagedExtensionService) GetScope() (*scope.Store, error)  { return service.scope, nil }
func (service stagedExtensionService) GetClient() (*http.Client, error) { return service.client, nil }
func (service stagedExtensionService) GetExtensionRepo() (domain.ExtensionRepository, error) {
	return service.repository, nil
}
func (service stagedExtensionService) GetTrafficRepo() (domain.TrafficRepository, error) {
	return service.repository, nil
}
func (service stagedExtensionService) GetWebSocketRepo() (domain.WebSocketRepository, error) {
	if service.repository == nil {
		return nil, marasi.ErrWebSocketRepositoryNotSet
	}
	return service.repository, nil
}
func (service stagedExtensionService) GetStreamRepo() (domain.StreamRepository, error) {
	if service.repository == nil {
		return nil, marasi.ErrStreamRepositoryNotSet
	}
	return service.repository, nil
}
func (service stagedExtensionService) ProtoSchemas() stream.ProtoSchemas {
	if service.proxy == nil {
		return nil
	}
	return service.proxy.ProtoSchemas()
}
func (service stagedExtensionService) WriteLog(level, message string, options ...func(*domain.Log) error) error {
	// Once the project is open and the background DB writer is running, delegate
	// to proxy.WriteLog so level validation and asynchronous DBWriteChannel
	// queueing run without blocking Hooks VM on SQLite.
	if service.proxy != nil && service.isOpen != nil && service.isOpen() && service.proxy.DBWriterRunning() {
		return service.proxy.WriteLog(level, message, options...)
	}
	switch level {
	case "DEBUG", "INFO", "WARN", "ERROR", "FATAL":
	default:
		return fmt.Errorf("level should be either: debug, info, warn, error, fatal")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	entry := &domain.Log{ID: id, Level: level, Message: message, Timestamp: time.Now()}
	for _, option := range options {
		if err := option(entry); err != nil {
			return err
		}
	}
	return service.repository.InsertLog(entry)
}

func (lifecycle *ProjectLifecycle) newCheckpointRuntime(cfg domain.CheckpointConfig) *extensions.CheckpointRuntime {
	executionContext, cancel := context.WithCancel(lifecycle.executionContext)
	rt := extensions.NewCheckpointRuntime(cfg)
	rt.ExecutionContext = executionContext
	rt.CancelExecution = cancel
	rt.TrackExecution = func() func() { return lifecycle.gate.trackExtension("checkpoint") }
	return rt
}

func (lifecycle *ProjectLifecycle) prepareCheckpoint(ctx context.Context, cfg domain.CheckpointConfig, logRepo domain.LogRepository) (*extensions.CheckpointRuntime, error) {
	rt := lifecycle.newCheckpointRuntime(cfg)
	if cfg.LuaContent != domain.DefaultCheckpointScript {
		trusted, err := lifecycle.isCheckpointScriptTrusted(ctx, domain.CheckpointScriptDigest(cfg.LuaContent))
		if err != nil {
			return nil, err
		}
		if !trusted {
			rt.SetUntrusted()
			return rt, nil
		}
	}
	if err := rt.Load(ctx); err != nil {
		writeCheckpointScriptErrorLog(logRepo, err)
	}
	return rt, nil
}

func (lifecycle *ProjectLifecycle) isCheckpointScriptTrusted(ctx context.Context, digest string) (bool, error) {
	store, err := lifecycle.localStore.getIfExists(ctx)
	if err != nil {
		if errors.Is(err, errLocalStoreUnavailable) {
			return false, nil
		}
		return false, err
	}
	if store == nil {
		return false, nil
	}
	return store.IsCheckpointScriptTrusted(ctx, digest)
}

func writeCheckpointScriptErrorLog(logRepo domain.LogRepository, err error) {
	if logRepo == nil || err == nil {
		return
	}
	id, idErr := uuid.NewV7()
	if idErr != nil {
		return
	}
	_ = logRepo.InsertLog(&domain.Log{
		ID:        id,
		Level:     "ERROR",
		Message:   fmt.Sprintf("Loading Checkpoint script: %s", err.Error()),
		Timestamp: time.Now(),
	})
}

func cleanupPreparedProject(path string, existed bool, resources marasi.ProjectResources, workshopHook *workshopHookState, unlock func() error) error {
	if resources.Checkpoint != nil {
		resources.Checkpoint.Close()
	}
	if workshopHook != nil {
		workshopHook.closeForProjectTeardown(context.Background(), resources.Repository)
	} else if resources.WorkshopHook != nil {
		resources.WorkshopHook.UnloadVM()
	}
	for _, runtime := range resources.Extensions {
		if runtime.CancelExecution != nil {
			runtime.CancelExecution()
		}
		runtime.WaitExecution()
	}
	var closeErr error
	if resources.Repository != nil {
		closeErr = resources.Repository.Close()
	}
	removeErr := error(nil)
	if !existed {
		removeErr = os.Remove(path)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
	}
	return errors.Join(closeErr, unlock(), removeErr)
}

func closeProject(project *openProject) error {
	stopJobs(project)
	if project.workshopRuns != nil {
		project.workshopRuns.cancelAll()
	}
	if project.workshopHook != nil {
		project.workshopHook.closeForProjectTeardown(context.Background(), project.resources.Repository)
	}
	if project.resources.Checkpoint != nil {
		project.resources.Checkpoint.Close()
	}
	project.extensionsMu.Lock()
	loaded := project.resources.Extensions
	project.extensionsMu.Unlock()
	for _, runtime := range loaded {
		if runtime.CancelExecution != nil {
			runtime.CancelExecution()
		}
		runtime.WaitExecution()
	}
	return errors.Join(project.resources.Repository.Close(), project.unlock())
}

func acquireProjectOwnership(path string) (func() error, error) {
	lockPath := path + ".lock"
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening project lock %s: %w", lockPath, err)
	}
	if err := filelock.TryLock(lock); err != nil {
		lock.Close()
		if filelock.IsUnavailable(err) {
			return nil, fmt.Errorf("%w: %s", ErrProjectAlreadyOpen, path)
		}
		return nil, fmt.Errorf("locking project %s: %w", path, err)
	}
	return func() error {
		return errors.Join(filelock.Unlock(lock), lock.Close())
	}, nil
}

// ResolveProjectPath returns the canonical absolute path for a project file.
func ResolveProjectPath(path string) (string, error) {
	if !strings.HasSuffix(path, ".marasi") {
		return "", errors.New("invalid project path: must end in .marasi")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving project path: %w", err)
	}
	if _, err := os.Lstat(absolutePath); err == nil {
		canonicalPath, err := filepath.EvalSymlinks(absolutePath)
		if err != nil {
			return "", fmt.Errorf("resolving project path: %w", err)
		}
		if !strings.HasSuffix(canonicalPath, ".marasi") {
			return "", errors.New("invalid project path: canonical path must end in .marasi")
		}
		return canonicalPath, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("checking project path: %w", err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolutePath))
	if err != nil {
		return "", fmt.Errorf("resolving project parent directory: %w", err)
	}
	return filepath.Join(parent, filepath.Base(absolutePath)), nil
}

var _ extensions.ProxyService = stagedExtensionService{}

type projectGate struct {
	mu      sync.Mutex
	changed chan struct{}
	blocked bool
	// sealed refuses all admission, nested Lua work included, from the
	// moment a handoff sees no project work until it publishes or gives up.
	sealed bool
	// closed refuses all admission for good, once the project is abandoned
	// to a restart's successor and nothing will ever unblock the gate.
	closed bool
	active int
	// extensions counts in-flight extension executions by extension name.
	extensions          map[string]int
	extensionExecutions int
	// generation counts published open projects. Work records the generation
	// it was admitted in, and work admitted again in another generation
	// belongs to a project that is no longer open (docs/adr/2026-10-17-project-switch-never-waits-on-the-network.md).
	generation uint64
}

func newProjectGate() *projectGate {
	return &projectGate{changed: make(chan struct{}), extensions: make(map[string]int)}
}

func (gate *projectGate) signal() {
	close(gate.changed)
	gate.changed = make(chan struct{})
}

// trackExtension counts an in-flight execution of the named extension as
// project-owned work. The returned release is idempotent.
func (gate *projectGate) trackExtension(name string) func() {
	gate.mu.Lock()
	gate.extensionExecutions++
	gate.extensions[name]++
	gate.signal()
	gate.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			gate.mu.Lock()
			gate.extensionExecutions--
			if gate.extensions[name]--; gate.extensions[name] == 0 {
				delete(gate.extensions, name)
			}
			gate.signal()
			gate.mu.Unlock()
		})
	}
}

// snapshot returns the admitted work count and the sorted names of the
// extensions whose Lua is running.
func (gate *projectGate) snapshot() (int, []string) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	names := make([]string, 0, len(gate.extensions))
	for name := range gate.extensions {
		names = append(names, name)
	}
	slices.Sort(names)
	return gate.active, names
}

// errProjectGateClosed refuses work in an instance that handed its project
// to a restart's successor.
var errProjectGateClosed = errors.New("project handed over to a restart's successor")

// admit waits until project-bound work may run and returns its release and
// the generation of the open project it runs in.
func (gate *projectGate) admit(ctx context.Context, internal bool) (func(), uint64, error) {
	for {
		release, generation, changed, err := gate.tryAdmit(internal)
		if release != nil || err != nil {
			return release, generation, err
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-changed:
		}
	}
}

// tryAdmit is admit without the wait: while work may not run, release is nil
// and changed is closed when that may have changed.
func (gate *projectGate) tryAdmit(internal bool) (release func(), generation uint64, changed <-chan struct{}, err error) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.closed {
		return nil, 0, nil, errProjectGateClosed
	}
	// Only the self-client can finish nested Lua requests during a handoff.
	if gate.sealed || gate.blocked && (!internal || gate.extensionExecutions == 0) {
		return nil, 0, gate.changed, nil
	}
	gate.active++
	return sync.OnceFunc(func() {
		gate.mu.Lock()
		gate.active--
		gate.signal()
		gate.mu.Unlock()
	}), gate.generation, nil, nil
}

// block stops new admission and waits for admitted work to finish and, when
// idle is non-nil, for idle to report true.
func (gate *projectGate) block(ctx context.Context, idle func() bool) (func(), error) {
	gate.mu.Lock()
	gate.blocked = true
	gate.signal()
	gate.mu.Unlock()
	if err := gate.drain(ctx, idle, false); err != nil {
		gate.mu.Lock()
		gate.blocked = false
		gate.signal()
		gate.mu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			gate.mu.Lock()
			gate.blocked = false
			gate.sealed = false
			gate.signal()
			gate.mu.Unlock()
		})
	}, nil
}

// close refuses all admission for good, so work waiting to be admitted
// ends instead of holding up the exit of an instance that handed over.
func (gate *projectGate) close() {
	gate.mu.Lock()
	gate.closed = true
	gate.signal()
	gate.mu.Unlock()
}

// seal waits for project work to finish, then refuses all admission until
// publish or unblock. Work cannot start between the wait and the seal, so a
// flush after seal is the last write to the open project.
func (gate *projectGate) seal(ctx context.Context) error {
	return gate.drain(ctx, nil, true)
}

// publish starts the next generation, lifts the seal, and returns the
// published generation. Admission stays blocked until unblock.
func (gate *projectGate) publish() uint64 {
	gate.mu.Lock()
	gate.generation++
	generation := gate.generation
	gate.sealed = false
	gate.signal()
	gate.mu.Unlock()
	return generation
}

// currentGeneration returns the current published generation without blocking.
func (gate *projectGate) currentGeneration() uint64 {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.generation
}

// idlePoll is how often drain rechecks an idle condition the gate is not
// signalled about.
const idlePoll = 10 * time.Millisecond

func (gate *projectGate) drain(ctx context.Context, idle func() bool, seal bool) error {
	var poll <-chan time.Time
	if idle != nil {
		ticker := time.NewTicker(idlePoll)
		defer ticker.Stop()
		poll = ticker.C
	}
	for {
		// idle is checked outside the lock: it reads Checkpoint, not the gate.
		idleNow := idle == nil || idle()
		gate.mu.Lock()
		if idleNow && gate.active == 0 && gate.extensionExecutions == 0 {
			if seal {
				gate.sealed = true
			}
			gate.mu.Unlock()
			return nil
		}
		changed := gate.changed
		gate.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-poll:
		}
	}
}
