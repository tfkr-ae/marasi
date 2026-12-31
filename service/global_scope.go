package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
	"github.com/tfkr-ae/marasi/scope"
)

// errGlobalScopeRuleNotFound means this machine has no global of the id.
var (
	errGlobalScopeRuleNotFound = errors.New("global scope rule not found")
	errRetryAfterProjectSwitch = errors.New("retry after project switch")
)

// globalScope keeps the machine's global scope rules in marasi.db and the open
// project's copies of them in step. Every service instance on the config
// directory shares the rules. A change reaches the open project of the
// instance that made it at once, and another instance's project when it next
// opens.
//
// A change is made in two steps, so that neither waits holding what the
// other needs (CODING_STANDARDS.md "Release before waiting"): the store
// transaction commits and releases SQLite's write lock, and the open
// project's copies are brought up to date as admitted project work (apply).
// A tool's change is one step, so that a project switch cannot land inside it
// (toolAdmission).
type globalScope struct {
	configDir  string
	localStore *localStoreHandle
	// rules are the globals as last read, which decide whether a copy is
	// orphaned and what apply brings a copy up to.
	rules atomic.Pointer[[]marasi.GlobalScopeRuleConfig]
	// changed is called with the globals each time this instance changes
	// them. It is set before the first open.
	changed func([]marasi.GlobalScopeRuleConfig)
}

func newGlobalScope(configDir string, localStore *localStoreHandle) *globalScope {
	return &globalScope{configDir: configDir, localStore: localStore}
}

// has reports whether the machine had the global of id when the config was
// last read.
func (g *globalScope) has(id string) bool {
	rules := g.rules.Load()
	return rules == nil || marasi.GlobalScopeRuleIndex(*rules, id) >= 0
}

// change mutates global scope rules inside one SQLite write transaction.
// A tool's change is admitted as project work inside the transaction once it
// holds the write lock, and stays admitted until the caller releases
// admission. It never waits for a project switch while holding SQLite's write
// lock: when a switch is under way it rolls back and waits until the switch
// ends before retrying.
func (g *globalScope) change(
	ctx context.Context,
	admission *toolAdmission,
	operation func(rules []marasi.GlobalScopeRuleConfig, given []string) (nextRules []marasi.GlobalScopeRuleConfig, nextGiven []string, write bool, err error),
) error {
	for {
		var (
			switching  <-chan struct{}
			wroteRules []marasi.GlobalScopeRuleConfig
			didWrite   bool
		)
		err := withLocalStore(ctx, g.localStore, g.configDir, func(store *localstore.Store) error {
			return store.MutateGlobalScopeRules(ctx, func(rawRules []localstore.GlobalScopeRuleRecord, given []string) ([]localstore.GlobalScopeRuleRecord, []string, bool, error) {
				rules := marasi.GlobalScopeRulesFromRecords(rawRules)
				g.remember(rules)
				var admitErr error
				if switching, admitErr = admission.try(); switching != nil {
					return nil, nil, false, errRetryAfterProjectSwitch
				} else if admitErr != nil {
					return nil, nil, false, admitErr
				}
				nextRules, nextGiven, write, opErr := operation(rules, given)
				if opErr != nil || !write {
					return nil, nil, false, opErr
				}
				wroteRules = slices.Clone(nextRules)
				didWrite = true
				return marasi.GlobalScopeRulesToRecords(nextRules), nextGiven, true, nil
			})
		})
		if errors.Is(err, errRetryAfterProjectSwitch) && switching != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-switching:
				continue
			}
		}
		if err != nil {
			return err
		}
		if didWrite {
			g.saved(wroteRules)
		}
		return nil
	}
}

// toolAdmission admits one tool call's change of the globals and checks its
// project token under the same admission. It is nil for any other client,
// whose token these routes have never read.
type toolAdmission struct {
	projects *ProjectLifecycle
	runID    func() string
	request  *http.Request
	release  func() // nil until admitted
}

// try admits the call, unless a project switch is under way: then it returns
// a channel that closes when that may have changed.
func (a *toolAdmission) try() (switching <-chan struct{}, err error) {
	if a == nil {
		return nil, nil
	}
	release, generation, switching, err := a.projects.gate.tryAdmit(false)
	if release == nil {
		return switching, err
	}
	if !checkProjectToken(a.request, resolveRunID(a.runID), generation) {
		release()
		return nil, errProjectTokenChanged
	}
	a.release = release
	return nil, nil
}

// end releases the admission, if there is one.
func (a *toolAdmission) end() {
	if a != nil && a.release != nil {
		a.release()
	}
}

// saved remembers rules, just written, and announces them.
func (g *globalScope) saved(rules []marasi.GlobalScopeRuleConfig) {
	g.remember(rules)
	if g.changed != nil {
		g.changed(slices.Clone(rules))
	}
}

func (g *globalScope) remember(rules []marasi.GlobalScopeRuleConfig) {
	rules = slices.Clone(rules)
	g.rules.Store(&rules)
}

// open merges the globals into store, the scope of a project being opened,
// and has it judge orphaned copies by this machine's globals.
func (g *globalScope) open(ctx context.Context, store *scope.Store) error {
	store.SetGlobalCheck(g.has)
	if g.configDir == "" {
		return nil
	}
	var merged []marasi.GlobalScopeRuleConfig
	err := g.change(ctx, nil, func(rules []marasi.GlobalScopeRuleConfig, given []string) ([]marasi.GlobalScopeRuleConfig, []string, bool, error) {
		nextRules, nextGiven, changed := marasi.GiveBuiltinScopeRules(rules, given)
		merged = nextRules
		if !changed {
			return nil, nil, false, nil
		}
		return nextRules, nextGiven, true, nil
	})
	if err != nil {
		return fmt.Errorf("merging the global scope rules: %w", err)
	}
	if _, err := store.MergeGlobals(globalRules(merged)); err != nil {
		return fmt.Errorf("merging the global scope rules: %w", err)
	}
	store.SyncOrphaned()
	return nil
}

// apply brings open's copies of the globals of ids up to date with the
// globals as last read: a global this machine has is merged, which keeps
// the project's enabled flag, and the copy of one it no longer has is
// deleted. It then publishes scope.updated if only a copy's orphaned status
// changed. The caller has admitted it as project work.
func (g *globalScope) apply(open *scope.Store, ids []string) error {
	if open == nil {
		return nil
	}
	var rules []marasi.GlobalScopeRuleConfig
	if remembered := g.rules.Load(); remembered != nil {
		rules = *remembered
	}
	var merge []domain.ScopeRule
	for _, id := range ids {
		if i := marasi.GlobalScopeRuleIndex(rules, id); i >= 0 {
			merge = append(merge, rules[i].Rule())
			continue
		}
		if copied, ok := open.GlobalCopy(id); ok {
			if _, err := open.DeleteRule(scope.GlobalActor(id), copied.ID); err != nil && !errors.Is(err, domain.ErrScopeRuleNotFound) {
				return err
			}
		}
	}
	if _, err := open.MergeGlobals(merge); err != nil {
		return err
	}
	open.SyncOrphaned()
	return nil
}

func globalRules(entries []marasi.GlobalScopeRuleConfig) []domain.ScopeRule {
	rules := make([]domain.ScopeRule, len(entries))
	for i, entry := range entries {
		rules[i] = entry.Rule()
	}
	return rules
}

// List returns the globals in config order.
func (g *globalScope) List(ctx context.Context) ([]marasi.GlobalScopeRuleConfig, error) {
	var rules []marasi.GlobalScopeRuleConfig
	err := withLocalStore(ctx, g.localStore, g.configDir, func(store *localstore.Store) error {
		records, err := store.ListGlobalScopeRules(ctx)
		if err != nil {
			return err
		}
		rules = marasi.GlobalScopeRulesFromRecords(records)
		g.remember(rules)
		return nil
	})
	return rules, err
}

// Add stores rule as a new global with a random id.
func (g *globalScope) Add(ctx context.Context, admission *toolAdmission, rule domain.ScopeRule) (marasi.GlobalScopeRuleConfig, error) {
	rule.Owner, rule.OwnerID = domain.ScopeOwnedByGlobal, uuid.NewString()
	if err := scope.Validate(rule); err != nil {
		return marasi.GlobalScopeRuleConfig{}, err
	}
	entry := marasi.GlobalScopeRuleFromRule(rule)
	err := g.change(ctx, admission, func(rules []marasi.GlobalScopeRuleConfig, _ []string) ([]marasi.GlobalScopeRuleConfig, []string, bool, error) {
		return append(slices.Clone(rules), entry), nil, true, nil
	})
	return entry, err
}

// Update changes the global of id.
func (g *globalScope) Update(ctx context.Context, admission *toolAdmission, id string, change scope.RuleChange) (marasi.GlobalScopeRuleConfig, error) {
	var entry marasi.GlobalScopeRuleConfig
	err := g.change(ctx, admission, func(rules []marasi.GlobalScopeRuleConfig, _ []string) ([]marasi.GlobalScopeRuleConfig, []string, bool, error) {
		i := marasi.GlobalScopeRuleIndex(rules, id)
		if i < 0 {
			return nil, nil, false, errGlobalScopeRuleNotFound
		}
		rule := change.Apply(rules[i].Rule())
		if err := scope.Validate(rule); err != nil {
			return nil, nil, false, err
		}
		entry = marasi.GlobalScopeRuleFromRule(rule)
		next := slices.Clone(rules)
		next[i] = entry
		return next, nil, true, nil
	})
	return entry, err
}

// Remove deletes the global of id. Copies in other projects stay, and are
// orphaned there.
func (g *globalScope) Remove(ctx context.Context, admission *toolAdmission, id string) (marasi.GlobalScopeRuleConfig, error) {
	var entry marasi.GlobalScopeRuleConfig
	err := g.change(ctx, admission, func(rules []marasi.GlobalScopeRuleConfig, _ []string) ([]marasi.GlobalScopeRuleConfig, []string, bool, error) {
		i := marasi.GlobalScopeRuleIndex(rules, id)
		if i < 0 {
			return nil, nil, false, errGlobalScopeRuleNotFound
		}
		entry = rules[i]
		return slices.Delete(slices.Clone(rules), i, i+1), nil, true, nil
	})
	return entry, err
}

// Reset restores every built-in to its shipped state and adds back the ones
// deleted. The tester's own globals are left alone. It returns the globals
// after the reset.
func (g *globalScope) Reset(ctx context.Context, admission *toolAdmission) ([]marasi.GlobalScopeRuleConfig, error) {
	var result []marasi.GlobalScopeRuleConfig
	err := g.change(ctx, admission, func(rules []marasi.GlobalScopeRuleConfig, given []string) ([]marasi.GlobalScopeRuleConfig, []string, bool, error) {
		nextRules, nextGiven := marasi.ResetBuiltinScopeRules(rules, given)
		result = nextRules
		return nextRules, nextGiven, true, nil
	})
	return result, err
}

// globalScopeRuleBody is a global scope rule on the control API.
type globalScopeRuleBody struct {
	ID      string             `json:"id"`
	Action  domain.ScopeAction `json:"action"`
	Scheme  string             `json:"scheme"`
	Host    string             `json:"host"`
	Port    string             `json:"port"`
	Path    string             `json:"path"`
	Enabled bool               `json:"enabled"`
	Note    string             `json:"note"`
	// Builtin is true for a shipped built-in.
	Builtin bool `json:"builtin"`
}

func globalScopeRuleBodyFromConfig(entry marasi.GlobalScopeRuleConfig) globalScopeRuleBody {
	return globalScopeRuleBody{
		ID: entry.ID, Action: entry.Action, Scheme: entry.Scheme, Host: entry.Host, Port: entry.Port, Path: entry.Path,
		Enabled: entry.Enabled, Note: entry.Note, Builtin: marasi.IsBuiltinScopeRule(entry.ID),
	}
}

type globalScopeUpdateInput struct {
	ID string `json:"id" jsonschema:"id of the global, from scope_global_list, or owner_id of its copy in scope_list"`
	scopeRuleChangeInputs
}

type globalScopeRemoveInput struct {
	ID string `json:"id" jsonschema:"id of the global, from scope_global_list, or owner_id of its copy in scope_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[noInput, globalScopeListBody](toolSpec{
	name:   "scope_global_list",
	route:  "GET /scope/globals",
	effect: toolReads,
	description: `List the global scope rules of this machine, which every project opened here gets a copy of. builtin marks those Marasi ships, excludes for Chrome's background traffic. ` +
		`Whether a copy is enabled is up to each project; scope_list shows the open project's copies.`,
}))

var _ = declareTool(routeTool[scopeRuleAddInput, globalScopeRuleBody](toolSpec{
	name:   "scope_global_add",
	route:  "POST /scope/globals",
	effect: toolChanges,
	description: `Add a global scope rule: a machine-wide include or exclude, such as for tracking noise, that every project gets. For the open project alone use scope_rule_add. ` +
		scopePatternHelp +
		`The open project gets its copy at once, and any other when it next opens.`,
}))

var _ = declareTool(routeTool[globalScopeUpdateInput, globalScopeRuleBody](toolSpec{
	name:   "scope_global_update",
	route:  "POST /scope/globals/{id}",
	effect: toolDestroys,
	description: `Change a global scope rule of this machine, for every project. Only the fields you give change; an empty pattern matches anything. ` +
		scopePatternHelp +
		`enabled only decides how a project that lacks the global first gets its copy: to enable or disable the open project's copy, use scope_rule_update.`,
}))

var _ = declareTool(routeTool[globalScopeRemoveInput, globalScopeRuleBody](toolSpec{
	name:   "scope_global_remove",
	route:  "DELETE /scope/globals/{id}",
	effect: toolDestroys,
	description: `Remove a global scope rule from this machine, and its copy from the open project. Returns the removed global. ` +
		`Copies in other projects stay and show as orphaned there, where scope_rule_remove removes them. A built-in stays removed until scope_global_reset.`,
}))

var _ = declareTool(routeTool[struct{ requiredProjectToken }, globalScopeListBody](toolSpec{
	name:   "scope_global_reset",
	route:  "POST /scope/globals/reset",
	effect: toolDestroys,
	description: `Reset the built-in global scope rules of this machine to how Marasi ships them, and add back any that were removed. Globals someone added are left alone. ` +
		`It undoes every change made to a built-in. The open project's copies keep their enabled state. Returns all globals.`,
}))

// addGlobalScopeRoutes registers the machine's global scope rules on mux,
// unadmitted: a read or write of the config is not project work, and the
// config lock may wait on another instance. A write then brings the open
// project's copies up to date as admitted project work, after the lock is
// released, so it never lands while a project is switching. A tool's write is
// admitted from the write of the config on (toolAdmission).
func addGlobalScopeRoutes(mux *http.ServeMux, proxy *marasi.Proxy, projects *ProjectLifecycle, runID func() string) {
	globals := func(w http.ResponseWriter, r *http.Request) (*globalScope, bool) {
		if projects == nil || projects.globalScope == nil || projects.globalScope.configDir == "" {
			writeScopeError(w, r, http.StatusNotFound, "not_found", "")
			return nil, false
		}
		return projects.globalScope, true
	}
	// changing is globals for a write. The caller ends the admission. A token
	// that is already stale is refused here, before the wait for the config.
	changing := func(w http.ResponseWriter, r *http.Request) (*globalScope, *toolAdmission, bool) {
		g, ok := globals(w, r)
		if !ok || !fromTool(r) {
			return g, nil, ok
		}
		if !checkOpenProjectToken(projects, runID, w, r) {
			return nil, nil, false
		}
		return g, &toolAdmission{projects: projects, runID: runID, request: r}, true
	}
	// apply brings the open project's copies of ids up to date.
	apply := func(r *http.Request, g *globalScope, admission *toolAdmission, ids ...string) error {
		if admission == nil {
			release, _, err := projects.Admit(r.Context())
			if err != nil {
				return err
			}
			defer release()
		}
		var open *scope.Store
		if proxy != nil {
			open = proxy.Scope
		}
		return g.apply(open, ids)
	}

	mux.HandleFunc("GET /scope/globals", func(w http.ResponseWriter, r *http.Request) {
		g, ok := globals(w, r)
		if !ok {
			return
		}
		rules, err := g.List(r.Context())
		if err != nil {
			writeGlobalScopeError(w, r, err)
			return
		}
		writeGlobalScopeRuleList(w, r, rules)
	})

	mux.HandleFunc("POST /scope/globals", func(w http.ResponseWriter, r *http.Request) {
		var fields scopeRuleFields
		if r.Body == nil || !decodeStrictJSON(r.Body, &fields) {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		g, admission, ok := changing(w, r)
		if !ok {
			return
		}
		defer admission.end()
		entry, err := g.Add(r.Context(), admission, fields.draft())
		if err == nil {
			err = apply(r, g, admission, entry.ID)
		}
		if err != nil {
			writeGlobalScopeError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, globalScopeRuleBodyFromConfig(entry))
	})

	mux.HandleFunc("POST /scope/globals/reset", func(w http.ResponseWriter, r *http.Request) {
		if !emptyRequestBody(r) {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		g, admission, ok := changing(w, r)
		if !ok {
			return
		}
		defer admission.end()
		rules, err := g.Reset(r.Context(), admission)
		if err == nil {
			var ids []string
			for _, builtin := range marasi.BuiltinScopeRules() {
				ids = append(ids, builtin.ID)
			}
			err = apply(r, g, admission, ids...)
		}
		if err != nil {
			writeGlobalScopeError(w, r, err)
			return
		}
		writeGlobalScopeRuleList(w, r, rules)
	})

	mux.HandleFunc("POST /scope/globals/{id}", func(w http.ResponseWriter, r *http.Request) {
		var fields scopeRuleFields
		if r.Body == nil || !decodeStrictJSON(r.Body, &fields) {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		g, admission, ok := changing(w, r)
		if !ok {
			return
		}
		defer admission.end()
		entry, err := g.Update(r.Context(), admission, r.PathValue("id"), fields.change())
		if err == nil {
			err = apply(r, g, admission, entry.ID)
		}
		if err != nil {
			writeGlobalScopeError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, globalScopeRuleBodyFromConfig(entry))
	})

	mux.HandleFunc("DELETE /scope/globals/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !emptyRequestBody(r) {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		g, admission, ok := changing(w, r)
		if !ok {
			return
		}
		defer admission.end()
		entry, err := g.Remove(r.Context(), admission, r.PathValue("id"))
		if err == nil {
			err = apply(r, g, admission, entry.ID)
		}
		if err != nil {
			writeGlobalScopeError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, globalScopeRuleBodyFromConfig(entry))
	})
}

// globalScopeListBody is the body of GET /scope/globals and of
// scope.globals.updated.
type globalScopeListBody struct {
	Items []globalScopeRuleBody `json:"items"`
}

func globalScopeListFromConfig(rules []marasi.GlobalScopeRuleConfig) globalScopeListBody {
	items := make([]globalScopeRuleBody, len(rules))
	for i, rule := range rules {
		items[i] = globalScopeRuleBodyFromConfig(rule)
	}
	return globalScopeListBody{Items: items}
}

func writeGlobalScopeRuleList(w http.ResponseWriter, r *http.Request, rules []marasi.GlobalScopeRuleConfig) {
	writeJSON(w, r, http.StatusOK, globalScopeListFromConfig(rules))
}

func writeGlobalScopeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errProjectTokenChanged) {
		writeProjectChanged(w, r)
		return
	}
	if errors.Is(err, errGlobalScopeRuleNotFound) {
		writeScopeError(w, r, http.StatusNotFound, "global_scope_rule_not_found", "")
		return
	}
	writeScopeWriteError(w, r, err)
}
