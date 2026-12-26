package scope

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/tfkr-ae/marasi/domain"
)

// DefaultSettings are a new project's: scope on, unmatched traffic in scope.
var DefaultSettings = domain.ScopeSettings{Enabled: true, Default: domain.ScopeIn}

// State is the scope as listed: every rule by id, and the settings.
type State struct {
	Rules    []domain.ScopeRule
	Settings domain.ScopeSettings
	// isGlobal reports whether this machine has the global of an id; nil
	// when the store was given no check.
	isGlobal func(id string) bool
}

// Actor is who asks for a change: the project (the control API), a global
// scope rule's sync, or an extension. An actor may change any field of a
// rule it owns; the project may also enable or disable any rule.
type Actor struct {
	Owner domain.ScopeOwner
	ID    string
}

// ProjectActor is the tester, through the control API or the CLI.
var ProjectActor = Actor{Owner: domain.ScopeOwnedByProject}

func (a Actor) owns(rule domain.ScopeRule) bool {
	return rule.Owner == a.Owner && rule.OwnerID == a.ID
}

// RuleChange is a partial update of a rule; nil fields are kept.
type RuleChange struct {
	Action  *domain.ScopeAction
	Scheme  *string
	Host    *string
	Port    *string
	Path    *string
	Enabled *bool
	Note    *string
}

// onlyEnabled reports whether change touches nothing but the enabled flag.
func (c RuleChange) onlyEnabled() bool {
	return c.Action == nil && c.Scheme == nil && c.Host == nil && c.Port == nil && c.Path == nil && c.Note == nil
}

// Apply is rule with change made.
func (c RuleChange) Apply(rule domain.ScopeRule) domain.ScopeRule {
	set := func(dst *string, src *string) {
		if src != nil {
			*dst = *src
		}
	}
	if c.Action != nil {
		rule.Action = *c.Action
	}
	set(&rule.Scheme, c.Scheme)
	set(&rule.Host, c.Host)
	set(&rule.Port, c.Port)
	set(&rule.Path, c.Path)
	set(&rule.Note, c.Note)
	if c.Enabled != nil {
		rule.Enabled = *c.Enabled
	}
	return rule
}

// Store is one project's scope. Reads take the current compiled snapshot
// without locking. Every write is persisted first, then the snapshot is
// swapped, then the change callback runs, so the next request sees it.
type Store struct {
	repo     domain.ScopeRepository // nil for a scope kept in memory only
	mu       sync.Mutex             // serialises writes
	current  atomic.Pointer[snapshot]
	nextID   int64 // for a memory scope
	onChange atomic.Pointer[func(*Store, State)]
	status   atomic.Pointer[statusMemo] // see StoredInScope
	isGlobal atomic.Pointer[func(id string) bool]
	// orphaned are the ids of the copies orphaned in the state last given
	// to the change callback, under mu (see SyncOrphaned).
	orphaned []int64
}

// NewMemory is a scope with the default settings and no rules, kept in
// memory. The proxy holds one until a project opens.
func NewMemory() *Store {
	store := &Store{}
	snap, _ := compile(nil, DefaultSettings)
	store.current.Store(snap)
	return store
}

// Open loads the scope stored in repo.
func Open(repo domain.ScopeRepository) (*Store, error) {
	rules, settings, err := repo.GetScope()
	if err != nil {
		return nil, fmt.Errorf("loading the project scope: %w", err)
	}
	snap, err := compile(rules, settings)
	if err != nil {
		return nil, fmt.Errorf("compiling the project scope: %w", err)
	}
	store := &Store{repo: repo}
	store.current.Store(snap)
	return store, nil
}

// OnChange sets the callback run after each write, with the store and the
// new state. It replaces any earlier callback.
func (s *Store) OnChange(callback func(*Store, State)) {
	s.onChange.Store(&callback)
}

// Decide is where a request with parts falls: in scope while the switch is
// off, otherwise by the rules, otherwise by the default policy.
func (s *Store) Decide(parts Parts) Decision {
	return s.current.Load().decide(parts)
}

// Check is Decide, except it reports what the rules say even while the
// switch is off, as a scope check does
// (docs/adr/2026-10-06-scope-check-tests-rules-when-compass-is-disabled.md).
func (s *Store) Check(parts Parts) Decision {
	return s.current.Load().match(parts)
}

// State is every rule by id and the settings.
func (s *Store) State() State {
	return s.state(s.current.Load())
}

// Rule is the rule of id.
func (s *Store) Rule(id int64) (domain.ScopeRule, bool) {
	snap := s.current.Load()
	i, ok := slices.BinarySearchFunc(snap.rules, id, func(rule domain.ScopeRule, id int64) int { return cmp.Compare(rule.ID, id) })
	if !ok {
		return domain.ScopeRule{}, false
	}
	return snap.rules[i], true
}

// CreateRule stores rule, with its owner as given, under a new id.
func (s *Store) CreateRule(rule domain.ScopeRule) (domain.ScopeRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createLocked(rule)
}

// AddRule is CreateRule, unless a rule with the same action and the same
// four patterns exists, whoever owns it: then it is that rule, unchanged,
// and added is false. Running an extension's script again thus neither
// duplicates its rules nor enables one the tester disabled.
func (s *Store) AddRule(rule domain.ScopeRule) (stored domain.ScopeRule, added bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.current.Load().rules {
		if existing.Action == rule.Action && existing.Scheme == rule.Scheme && existing.Host == rule.Host &&
			existing.Port == rule.Port && existing.Path == rule.Path {
			return existing, false, nil
		}
	}
	created, err := s.createLocked(rule)
	return created, err == nil, err
}

// DeleteOwnedRules removes every rule actor owns, and returns them.
func (s *Store) DeleteOwnedRules(actor Actor) ([]domain.ScopeRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.ContainsFunc(s.current.Load().rules, actor.owns) {
		return nil, nil // nothing to publish
	}
	var deleted []domain.ScopeRule
	var deleteErr error
	err := s.writeLocked(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		kept := make([]domain.ScopeRule, 0, len(snap.rules))
		for _, rule := range snap.rules {
			if !actor.owns(rule) || deleteErr != nil {
				kept = append(kept, rule)
				continue
			}
			if s.repo != nil {
				if err := s.repo.DeleteScopeRule(rule.ID); err != nil && !errors.Is(err, domain.ErrScopeRuleNotFound) {
					// Keep the rest, so the snapshot still matches the
					// project; the rules already deleted are gone.
					deleteErr = err
					kept = append(kept, rule)
					continue
				}
			}
			deleted = append(deleted, rule)
		}
		if len(deleted) == 0 && deleteErr != nil {
			return nil, domain.ScopeSettings{}, deleteErr
		}
		return kept, snap.settings, nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, deleteErr
}

func (s *Store) createLocked(rule domain.ScopeRule) (domain.ScopeRule, error) {
	if err := Validate(rule); err != nil {
		return domain.ScopeRule{}, err
	}
	if rule.Owner == "" {
		rule.Owner = domain.ScopeOwnedByProject
	}
	var created domain.ScopeRule
	err := s.writeLocked(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		if s.repo != nil {
			id, err := s.repo.InsertScopeRule(rule)
			if err != nil {
				return nil, domain.ScopeSettings{}, err
			}
			rule.ID = id
		} else {
			s.nextID++
			rule.ID = s.nextID
		}
		created = rule
		return append(slices.Clone(snap.rules), rule), snap.settings, nil
	})
	return created, err
}

// UpdateRule applies change to the rule of id, as actor asks.
func (s *Store) UpdateRule(actor Actor, id int64, change RuleChange) (domain.ScopeRule, error) {
	var updated domain.ScopeRule
	err := s.write(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		i := slices.IndexFunc(snap.rules, func(rule domain.ScopeRule) bool { return rule.ID == id })
		if i < 0 {
			return nil, domain.ScopeSettings{}, domain.ErrScopeRuleNotFound
		}
		current := snap.rules[i]
		if !actor.owns(current) && !(actor.Owner == domain.ScopeOwnedByProject && change.onlyEnabled()) {
			return nil, domain.ScopeSettings{}, ErrOwnerForbids
		}
		updated = change.Apply(current)
		if err := Validate(updated); err != nil {
			return nil, domain.ScopeSettings{}, err
		}
		if s.repo != nil {
			if err := s.repo.UpdateScopeRule(updated); err != nil {
				return nil, domain.ScopeSettings{}, err
			}
		}
		rules := slices.Clone(snap.rules)
		rules[i] = updated
		return rules, snap.settings, nil
	})
	return updated, err
}

// DeleteRule removes the rule of id, as actor asks. Only a rule's owner may
// delete it, except that the project may delete an orphaned copy.
func (s *Store) DeleteRule(actor Actor, id int64) (domain.ScopeRule, error) {
	var deleted domain.ScopeRule
	err := s.write(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		i := slices.IndexFunc(snap.rules, func(rule domain.ScopeRule) bool { return rule.ID == id })
		if i < 0 {
			return nil, domain.ScopeSettings{}, domain.ErrScopeRuleNotFound
		}
		deleted = snap.rules[i]
		if !actor.owns(deleted) && !(actor.Owner == domain.ScopeOwnedByProject && s.Orphaned(deleted)) {
			return nil, domain.ScopeSettings{}, ErrOwnerForbids
		}
		if s.repo != nil {
			if err := s.repo.DeleteScopeRule(id); err != nil {
				return nil, domain.ScopeSettings{}, err
			}
		}
		return slices.Delete(slices.Clone(snap.rules), i, i+1), snap.settings, nil
	})
	return deleted, err
}

// SetDefault sets the default policy, in or out (ParseStatus).
func (s *Store) SetDefault(policy domain.ScopePolicy) error {
	if _, err := ParseStatus(string(policy)); err != nil {
		return err
	}
	return s.setSettings(func(settings *domain.ScopeSettings) { settings.Default = policy })
}

// SetEnabled switches scope on or off.
func (s *Store) SetEnabled(enabled bool) error {
	return s.setSettings(func(settings *domain.ScopeSettings) { settings.Enabled = enabled })
}

func (s *Store) setSettings(change func(*domain.ScopeSettings)) error {
	return s.write(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		settings := snap.settings
		change(&settings)
		if s.repo != nil {
			if err := s.repo.SetScopeSettings(settings); err != nil {
				return nil, domain.ScopeSettings{}, err
			}
		}
		return snap.rules, settings, nil
	})
}

// write runs change under the write lock; change persists and returns the
// new rules and settings, which become the snapshot.
func (s *Store) write(change func(*snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(change)
}

// writeLocked is write for a caller that holds the write lock.
func (s *Store) writeLocked(change func(*snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error)) error {
	rules, settings, err := change(s.current.Load())
	if errors.Is(err, errUnchanged) {
		return nil
	}
	if err != nil {
		return err
	}
	snap, err := compile(rules, settings)
	if err != nil {
		return err
	}
	s.current.Store(snap)
	s.announceLocked(s.state(snap))
	return nil
}

// SyncOrphaned runs the change callback when a copy's orphaned status
// differs from the state last given to it, as when this machine's globals
// change but no copy does. Orphaned status is worked out when listed, so no
// write runs the callback for it.
func (s *Store) SyncOrphaned() {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state(s.current.Load())
	if !slices.Equal(orphanedIDs(state), s.orphaned) {
		s.announceLocked(state)
	}
}

// announceLocked gives state to the change callback. It runs under the
// write lock, so callbacks see the writes in order. A callback must not
// write to the store.
func (s *Store) announceLocked(state State) {
	s.orphaned = orphanedIDs(state)
	if callback := s.onChange.Load(); callback != nil && *callback != nil {
		(*callback)(s, state)
	}
}

// orphanedIDs are the ids of state's orphaned copies, in id order.
func orphanedIDs(state State) []int64 {
	var ids []int64
	for _, rule := range state.Rules {
		if state.Orphaned(rule) {
			ids = append(ids, rule.ID)
		}
	}
	return ids
}

// ExtensionActor is the extension of id, from its Lua.
func ExtensionActor(id string) Actor {
	return Actor{Owner: domain.ScopeOwnedByExtension, ID: id}
}
