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
	"github.com/tfkr-ae/marasi/internal/filelock"
	"github.com/tfkr-ae/marasi/scope"
)

// errGlobalScopeRuleNotFound means this machine has no global of the id.
var errGlobalScopeRuleNotFound = errors.New("global scope rule not found")

// globalScope keeps the machine's global scope rules in marasi_config.yaml
// and the open project's copies of them in step. Every service instance on
// the config directory shares the rules. A change reaches the open project
// of the instance that made it at once, and another instance's project when
// it next opens.
type globalScope struct {
	configDir string
	// known are the ids of the globals as last read, which decide whether
	// a copy is orphaned.
	known atomic.Pointer[map[string]struct{}]
}

func newGlobalScope(configDir string) *globalScope {
	return &globalScope{configDir: configDir}
}

// has reports whether the machine had the global of id when the config was
// last read.
func (g *globalScope) has(id string) bool {
	known := g.known.Load()
	if known == nil {
		return true
	}
	_, ok := (*known)[id]
	return ok
}

// withConfig rereads marasi_config.yaml under the config lock
// (docs/adr/2026-10-06-chrome-config-lock-reread.md), remembers its
// globals, and runs operation.
func (g *globalScope) withConfig(ctx context.Context, operation func(*marasi.Config) error) (resultErr error) {
	lock, err := acquireConfigLock(ctx, g.configDir)
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, filelock.Unlock(lock), lock.Close())
	}()
	cfg, err := marasi.ReadConfig(g.configDir)
	if err != nil {
		return err
	}
	g.remember(cfg.GlobalScopeRules)
	return operation(cfg)
}

// save writes rules to cfg and remembers them before the open project's
// copies change, so the scope.updated that follows judges orphans by them.
func (g *globalScope) save(cfg *marasi.Config, rules []marasi.GlobalScopeRuleConfig) error {
	if err := cfg.SaveGlobalScopeRules(rules); err != nil {
		return err
	}
	g.remember(rules)
	return nil
}

func (g *globalScope) remember(rules []marasi.GlobalScopeRuleConfig) {
	known := make(map[string]struct{}, len(rules))
	for _, rule := range rules {
		known[rule.ID] = struct{}{}
	}
	g.known.Store(&known)
}

// open merges the globals into store, the scope of a project being opened,
// and has it judge orphaned copies by this machine's globals.
func (g *globalScope) open(ctx context.Context, store *scope.Store) error {
	store.SetGlobalCheck(g.has)
	if g.configDir == "" {
		return nil
	}
	err := g.withConfig(ctx, func(cfg *marasi.Config) error {
		rules, given, changed := marasi.GiveBuiltinScopeRules(cfg.GlobalScopeRules, cfg.GivenBuiltinScopeRules)
		if changed {
			if err := cfg.SaveBuiltinScopeRules(rules, given); err != nil {
				return fmt.Errorf("adding the built-in scope rules: %w", err)
			}
			g.remember(rules)
		}
		_, err := store.MergeGlobals(globalRules(rules))
		return err
	})
	if err != nil {
		return fmt.Errorf("merging the global scope rules: %w", err)
	}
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
	err := g.withConfig(ctx, func(cfg *marasi.Config) error {
		rules = cfg.GlobalScopeRules
		return nil
	})
	return rules, err
}

// Add stores rule as a new global with a random id and copies it into
// open, the open project's scope, when there is one.
func (g *globalScope) Add(ctx context.Context, open *scope.Store, rule domain.ScopeRule) (marasi.GlobalScopeRuleConfig, error) {
	rule.Owner, rule.OwnerID = domain.ScopeOwnedByGlobal, uuid.NewString()
	if err := scope.Validate(rule); err != nil {
		return marasi.GlobalScopeRuleConfig{}, err
	}
	entry := marasi.GlobalScopeRuleFromRule(rule)
	err := g.withConfig(ctx, func(cfg *marasi.Config) error {
		if err := g.save(cfg, append(slices.Clone(cfg.GlobalScopeRules), entry)); err != nil {
			return err
		}
		return mergeInto(open, rule)
	})
	return entry, err
}

// Update changes the global of id and brings open's copy up to date. The
// copy keeps the project's enabled flag.
func (g *globalScope) Update(ctx context.Context, open *scope.Store, id string, change scope.RuleChange) (marasi.GlobalScopeRuleConfig, error) {
	var entry marasi.GlobalScopeRuleConfig
	err := g.withConfig(ctx, func(cfg *marasi.Config) error {
		i := marasi.GlobalScopeRuleIndex(cfg.GlobalScopeRules, id)
		if i < 0 {
			return errGlobalScopeRuleNotFound
		}
		rule := change.Apply(cfg.GlobalScopeRules[i].Rule())
		if err := scope.Validate(rule); err != nil {
			return err
		}
		entry = marasi.GlobalScopeRuleFromRule(rule)
		rules := slices.Clone(cfg.GlobalScopeRules)
		rules[i] = entry
		if err := g.save(cfg, rules); err != nil {
			return err
		}
		return mergeInto(open, rule)
	})
	return entry, err
}

// Remove deletes the global of id and open's copy of it. Copies in other
// projects stay, and are orphaned there.
func (g *globalScope) Remove(ctx context.Context, open *scope.Store, id string) (marasi.GlobalScopeRuleConfig, error) {
	var entry marasi.GlobalScopeRuleConfig
	err := g.withConfig(ctx, func(cfg *marasi.Config) error {
		i := marasi.GlobalScopeRuleIndex(cfg.GlobalScopeRules, id)
		if i < 0 {
			return errGlobalScopeRuleNotFound
		}
		entry = cfg.GlobalScopeRules[i]
		if err := g.save(cfg, slices.Delete(slices.Clone(cfg.GlobalScopeRules), i, i+1)); err != nil {
			return err
		}
		if open == nil {
			return nil
		}
		copied, ok := open.GlobalCopy(id)
		if !ok {
			return nil
		}
		_, err := open.DeleteRule(scope.GlobalActor(id), copied.ID)
		return err
	})
	return entry, err
}

// Reset restores every built-in to its shipped state, adds back the ones
// deleted, and brings open's copies up to date; each copy keeps the
// project's enabled flag. The tester's own globals are left alone. It
// returns the globals after the reset.
func (g *globalScope) Reset(ctx context.Context, open *scope.Store) ([]marasi.GlobalScopeRuleConfig, error) {
	var rules []marasi.GlobalScopeRuleConfig
	err := g.withConfig(ctx, func(cfg *marasi.Config) error {
		var given []string
		rules, given = marasi.ResetBuiltinScopeRules(cfg.GlobalScopeRules, cfg.GivenBuiltinScopeRules)
		if err := cfg.SaveBuiltinScopeRules(rules, given); err != nil {
			return err
		}
		g.remember(rules)
		if open == nil {
			return nil
		}
		_, err := open.MergeGlobals(globalRules(marasi.BuiltinScopeRules()))
		return err
	})
	return rules, err
}

func mergeInto(open *scope.Store, rule domain.ScopeRule) error {
	if open == nil {
		return nil
	}
	_, err := open.MergeGlobals([]domain.ScopeRule{rule})
	return err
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
}

func globalScopeRuleBodyFromConfig(entry marasi.GlobalScopeRuleConfig) globalScopeRuleBody {
	return globalScopeRuleBody(entry)
}

// addGlobalScopeRoutes registers the machine's global scope rules. Each
// write also changes the open project's copy, so the routes are admitted
// as project work and never land while a project is switching.
func addGlobalScopeRoutes(mux routeMux, proxy *marasi.Proxy, projects *ProjectLifecycle) {
	globals := func(w http.ResponseWriter, r *http.Request) (*globalScope, bool) {
		if projects == nil || projects.globalScope == nil || projects.globalScope.configDir == "" {
			writeScopeError(w, r, http.StatusNotFound, "not_found", "")
			return nil, false
		}
		return projects.globalScope, true
	}
	open := func() *scope.Store {
		if proxy == nil {
			return nil
		}
		return proxy.Scope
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
		g, ok := globals(w, r)
		if !ok {
			return
		}
		entry, err := g.Add(r.Context(), open(), fields.draft())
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
		g, ok := globals(w, r)
		if !ok {
			return
		}
		rules, err := g.Reset(r.Context(), open())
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
		g, ok := globals(w, r)
		if !ok {
			return
		}
		entry, err := g.Update(r.Context(), open(), r.PathValue("id"), fields.change())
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
		g, ok := globals(w, r)
		if !ok {
			return
		}
		entry, err := g.Remove(r.Context(), open(), r.PathValue("id"))
		if err != nil {
			writeGlobalScopeError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, globalScopeRuleBodyFromConfig(entry))
	})
}

func writeGlobalScopeRuleList(w http.ResponseWriter, r *http.Request, rules []marasi.GlobalScopeRuleConfig) {
	items := make([]globalScopeRuleBody, len(rules))
	for i, rule := range rules {
		items[i] = globalScopeRuleBodyFromConfig(rule)
	}
	writeJSON(w, r, http.StatusOK, struct {
		Items []globalScopeRuleBody `json:"items"`
	}{Items: items})
}

func writeGlobalScopeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errGlobalScopeRuleNotFound) {
		writeScopeError(w, r, http.StatusNotFound, "global_scope_rule_not_found", "")
		return
	}
	writeScopeWriteError(w, r, err)
}
