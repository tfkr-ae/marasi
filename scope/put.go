package scope

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// Status is where a URL falls, or is asked to fall: in scope or out of it.
// A default policy names one too.
type Status string

const (
	// StatusIn is in scope.
	StatusIn Status = "in"
	// StatusOut is out of scope.
	StatusOut Status = "out"
)

// ErrInvalidStatus means a status or default policy is neither in nor out.
var ErrInvalidStatus = errors.New("the status is in or out")

// ParseStatus is the status s names, "in" or "out". It is the one parser of
// both a requested status and a default policy.
func ParseStatus(s string) (Status, error) {
	switch status := Status(s); status {
	case StatusIn, StatusOut:
		return status, nil
	}
	return "", ErrInvalidStatus
}

// opposite is the other status.
func (status Status) opposite() Status {
	if status == StatusIn {
		return StatusOut
	}
	return StatusIn
}

// action is the rule action that gives a URL status.
func (status Status) action() domain.ScopeAction {
	if status == StatusIn {
		return domain.ScopeInclude
	}
	return domain.ScopeExclude
}

// PutResult is what PutURL changed and where the URL falls afterwards.
type PutResult struct {
	// Deleted is the project rule of the opposite action that matched the
	// URL exactly, which PutURL removed.
	Deleted *domain.ScopeRule
	// Added is the project rule PutURL created.
	Added *domain.ScopeRule
	// Enabled is the disabled project rule, identical to the one PutURL
	// would have added, that it enabled instead.
	Enabled *domain.ScopeRule
	// InScope is where the URL falls by the rules after the change.
	InScope bool
	// BlockedBy is the rule that still gives the URL the other status, or
	// nil when it has the status asked for or the default policy decides.
	BlockedBy *domain.ScopeRule
}

// RuleForURL is the project rule PutURL writes for u: its host and path as
// escaped literals, the path pattern covering that path and everything below
// it. A URL with no path, or the path "/", gives a host-only rule.
func RuleForURL(u *url.URL, action domain.ScopeAction) domain.ScopeRule {
	parts := PartsOfURL(u)
	rule := domain.ScopeRule{Action: action, Host: regexp.QuoteMeta(parts.Host), Enabled: true, Owner: domain.ScopeOwnedByProject}
	if path := strings.TrimRight(parts.Path, "/"); path != "" {
		rule.Path = regexp.QuoteMeta(path) + "(/.*)?"
	}
	return rule
}

// identical reports whether a and b have the same action and patterns.
func identical(a, b domain.ScopeRule) bool {
	return a.Action == b.Action && a.Scheme == b.Scheme && a.Host == b.Host && a.Port == b.Port && a.Path == b.Path
}

// PutURL puts u in or out of scope, as status asks, by changing the
// project's rules, the same way for the sitemap and the CLI. When a project
// rule of the opposite action is identical to RuleForURL(u), it deletes it,
// and adds RuleForURL(u) only if u still lacks the status. Otherwise it
// records the tester's intent by adding RuleForURL(u) even when the default
// policy already gives u the status: an identical enabled project rule is
// left as it is, and an identical disabled one is enabled. It never edits or
// deletes a global or extension-owned rule. The change is one write, so the
// change callback runs once.
func (s *Store) PutURL(u *url.URL, status Status) (PutResult, error) {
	wanted := RuleForURL(u, status.action())
	reverse := wanted
	reverse.Action = status.opposite().action()
	parts := PartsOfURL(u)
	var result PutResult
	// A failure after the delete keeps the delete, so the snapshot still
	// matches the project; it is returned after the write.
	var laterErr error
	err := s.write(func(snap *snapshot) ([]domain.ScopeRule, domain.ScopeSettings, error) {
		rules := slices.Clone(snap.rules)
		if i := slices.IndexFunc(rules, func(rule domain.ScopeRule) bool {
			return rule.Owner == domain.ScopeOwnedByProject && identical(rule, reverse)
		}); i >= 0 {
			if s.repo != nil {
				if err := s.repo.DeleteScopeRule(rules[i].ID); err != nil {
					return nil, domain.ScopeSettings{}, err
				}
			}
			deleted := rules[i]
			result.Deleted = &deleted
			rules = slices.Delete(rules, i, i+1)
			after, err := compile(rules, snap.settings)
			if err != nil {
				return nil, domain.ScopeSettings{}, err
			}
			if after.match(parts).InScope == (status == StatusIn) {
				return rules, snap.settings, nil
			}
		}

		i := slices.IndexFunc(rules, func(rule domain.ScopeRule) bool {
			return rule.Owner == domain.ScopeOwnedByProject && identical(rule, wanted)
		})
		switch {
		case i < 0:
			added := wanted
			if s.repo != nil {
				id, err := s.repo.InsertScopeRule(added)
				if err != nil {
					return keepDelete(result, rules, snap, err, &laterErr)
				}
				added.ID = id
			} else {
				s.nextID++
				added.ID = s.nextID
			}
			result.Added = &added
			rules = append(rules, added)
		case !rules[i].Enabled:
			enabled := rules[i]
			enabled.Enabled = true
			if s.repo != nil {
				if err := s.repo.UpdateScopeRule(enabled); err != nil {
					return keepDelete(result, rules, snap, err, &laterErr)
				}
			}
			result.Enabled = &enabled
			rules[i] = enabled
		case result.Deleted == nil:
			return nil, domain.ScopeSettings{}, errUnchanged
		}
		return rules, snap.settings, nil
	})
	if err != nil {
		return PutResult{}, err
	}
	if laterErr != nil {
		return PutResult{}, laterErr
	}

	decision := s.Check(parts)
	result.InScope = decision.InScope
	if decision.InScope != (status == StatusIn) {
		result.BlockedBy = decision.Rule
	}
	return result, nil
}

// keepDelete ends a PutURL write that failed after deleting a rule: the
// delete is kept, as it is in the project, and err is returned through
// laterErr. With nothing deleted, the write fails with err.
func keepDelete(result PutResult, rules []domain.ScopeRule, snap *snapshot, err error, laterErr *error) ([]domain.ScopeRule, domain.ScopeSettings, error) {
	if result.Deleted == nil {
		return nil, domain.ScopeSettings{}, err
	}
	*laterErr = err
	return rules, snap.settings, nil
}
