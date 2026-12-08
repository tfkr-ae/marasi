package scope

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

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

// PutURL puts u in scope (inScope) or out of it by changing the project's
// rules, the same way for the sitemap and the CLI. It deletes the project
// rule of the opposite action identical to RuleForURL(u); if u still lacks
// the status asked for, it adds RuleForURL(u), or enables an identical
// disabled project rule. It never edits or deletes a global or
// extension-owned rule. Each change persists and runs the change callback.
func (s *Store) PutURL(u *url.URL, inScope bool) (PutResult, error) {
	action, opposite := domain.ScopeInclude, domain.ScopeExclude
	if !inScope {
		action, opposite = opposite, action
	}
	wanted := RuleForURL(u, action)
	parts := PartsOfURL(u)
	var result PutResult

	reverse := wanted
	reverse.Action = opposite
	for _, rule := range s.State().Rules {
		if rule.Owner == domain.ScopeOwnedByProject && identical(rule, reverse) {
			deleted, err := s.DeleteRule(ProjectActor, rule.ID)
			if err != nil {
				return PutResult{}, err
			}
			result.Deleted = &deleted
			break
		}
	}

	if s.Check(parts).InScope != inScope {
		var existing *domain.ScopeRule
		for _, rule := range s.State().Rules {
			if rule.Owner == domain.ScopeOwnedByProject && identical(rule, wanted) {
				existing = &rule
				break
			}
		}
		switch {
		case existing == nil:
			added, err := s.CreateRule(wanted)
			if err != nil {
				return PutResult{}, err
			}
			result.Added = &added
		case !existing.Enabled:
			enabled := true
			updated, err := s.UpdateRule(ProjectActor, existing.ID, RuleChange{Enabled: &enabled})
			if err != nil {
				return PutResult{}, err
			}
			result.Enabled = &updated
		}
	}

	decision := s.Check(parts)
	result.InScope = decision.InScope
	if decision.InScope != inScope {
		result.BlockedBy = decision.Rule
	}
	return result, nil
}
