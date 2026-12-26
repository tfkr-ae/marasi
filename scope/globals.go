package scope

import (
	"errors"
	"slices"

	"github.com/tfkr-ae/marasi/domain"
)

// errUnchanged ends a write that changes nothing: no snapshot swap and no
// change callback.
var errUnchanged = errors.New("scope unchanged")

// GlobalActor is the sync of the global scope rule of id, the only actor
// that may edit or delete that global's copy.
func GlobalActor(id string) Actor {
	return Actor{Owner: domain.ScopeOwnedByGlobal, ID: id}
}

// GlobalCopy is the project's copy of the global of id.
func (s *Store) GlobalCopy(id string) (domain.ScopeRule, bool) {
	snap := s.current.Load()
	i := slices.IndexFunc(snap.rules, func(rule domain.ScopeRule) bool { return isCopyOf(rule, id) })
	if i < 0 {
		return domain.ScopeRule{}, false
	}
	return snap.rules[i], true
}

func isCopyOf(rule domain.ScopeRule, id string) bool {
	return rule.Owner == domain.ScopeOwnedByGlobal && rule.OwnerID == id
}

// MergeGlobals brings the project's copies up to date with globals, each a
// rule whose OwnerID is the global's id. A global the project has no copy
// of is added with the global's enabled flag. A copy whose action,
// patterns or note differ is updated, and keeps the project's enabled
// flag. No copy is deleted, and a global that is not a valid rule is
// skipped. It is one write, so the change callback runs once, and only
// when something changed. A storage failure ends the merge and keeps the
// copies already stored. It returns whether anything changed.
func (s *Store) MergeGlobals(globals []domain.ScopeRule) (bool, error) {
	changed := false
	// A failure after an earlier global was stored keeps that one, so the
	// snapshot still matches the project; it is returned after the write.
	var laterErr error
	err := s.write(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		rules := snap.rules
		cloned := false
		for _, global := range globals {
			if global.OwnerID == "" || Validate(global) != nil {
				continue
			}
			global.Owner = domain.ScopeOwnedByGlobal
			i := slices.IndexFunc(rules, func(rule domain.ScopeRule) bool { return isCopyOf(rule, global.OwnerID) })
			if !cloned {
				rules, cloned = slices.Clone(rules), true
			}
			if i < 0 {
				if s.repo != nil {
					id, err := s.repo.InsertScopeRule(global)
					if err != nil {
						laterErr = err
						break
					}
					global.ID = id
				} else {
					s.nextID++
					global.ID = s.nextID
				}
				rules = append(rules, global)
				changed = true
				continue
			}
			current := rules[i]
			if sameContent(current, global) {
				continue
			}
			updated := current
			updated.Action, updated.Scheme, updated.Host, updated.Port, updated.Path, updated.Note =
				global.Action, global.Scheme, global.Host, global.Port, global.Path, global.Note
			if s.repo != nil {
				if err := s.repo.UpdateScopeRule(updated); err != nil {
					laterErr = err
					break
				}
			}
			rules[i] = updated
			changed = true
		}
		if !changed {
			if laterErr != nil {
				return nil, domain.ScopeSettings{}, laterErr
			}
			return nil, domain.ScopeSettings{}, errUnchanged
		}
		return rules, snap.settings, nil
	})
	if err == nil {
		err = laterErr
	}
	return changed, err
}

// sameContent reports whether a and b have the same action, patterns and
// note.
func sameContent(a, b domain.ScopeRule) bool {
	return a.Action == b.Action && a.Scheme == b.Scheme && a.Host == b.Host && a.Port == b.Port && a.Path == b.Path && a.Note == b.Note
}

// SetGlobalCheck sets how the store learns whether this machine has the
// global of an id, which decides whether a copy is orphaned.
func (s *Store) SetGlobalCheck(isGlobal func(id string) bool) {
	s.isGlobal.Store(&isGlobal)
}

// Orphaned reports whether rule is a copy of a global this machine does
// not have. It is false for every other rule, and for every rule of a
// store given no global check.
func (s *Store) Orphaned(rule domain.ScopeRule) bool {
	return s.state(nil).Orphaned(rule)
}

// state is snap as listed, with the store's global check. A nil snap has
// no rules.
func (s *Store) state(snap *snapshot) State {
	state := State{}
	if check := s.isGlobal.Load(); check != nil {
		state.isGlobal = *check
	}
	if snap != nil {
		state.Rules, state.Settings = slices.Clone(snap.rules), snap.settings
	}
	return state
}

// Orphaned reports whether rule is a copy of a global this machine does
// not have, by the global check of the store the state came from.
func (st State) Orphaned(rule domain.ScopeRule) bool {
	return rule.Owner == domain.ScopeOwnedByGlobal && st.isGlobal != nil && !st.isGlobal(rule.OwnerID)
}
