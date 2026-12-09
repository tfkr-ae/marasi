package domain

import "errors"

// ErrScopeRuleNotFound means no scope rule has the id asked for.
var ErrScopeRuleNotFound = errors.New("scope rule not found")

// ScopeAction is what a scope rule does to a request it matches.
type ScopeAction string

const (
	// ScopeInclude puts a matching request in scope, unless an exclude
	// matches it too.
	ScopeInclude ScopeAction = "include"
	// ScopeExclude puts a matching request out of scope, whatever else
	// matches it.
	ScopeExclude ScopeAction = "exclude"
)

// ScopePolicy is the default policy (GLOSSARY): where a request no enabled
// rule matches falls.
type ScopePolicy string

const (
	// ScopeIn puts unmatched requests in scope.
	ScopeIn ScopePolicy = "in"
	// ScopeOut puts unmatched requests out of scope.
	ScopeOut ScopePolicy = "out"
)

// ScopeOwner is who decides whether a scope rule exists. The project
// always decides whether it is enabled.
type ScopeOwner string

const (
	// ScopeOwnedByProject is a rule the tester added to the project.
	ScopeOwnedByProject ScopeOwner = "project"
	// ScopeOwnedByGlobal is a project's copy of a global scope rule; its
	// OwnerID is the global's id.
	ScopeOwnedByGlobal ScopeOwner = "global"
	// ScopeOwnedByExtension is a rule an extension added; its OwnerID is
	// the extension's id.
	ScopeOwnedByExtension ScopeOwner = "extension"
)

// ScopeRule is a stored scope rule (GLOSSARY). Each pattern is a Go regular
// expression that must match the whole of its URL part; an empty pattern
// matches anything. The query string is never matched.
type ScopeRule struct {
	// ID is unique in the project. The lowest id among the matching rules
	// is the one a scope check names.
	ID     int64
	Action ScopeAction
	Scheme string
	Host   string
	Port   string
	Path   string
	// Enabled is false for a rule that takes no part in matching.
	Enabled bool
	Note    string
	Owner   ScopeOwner
	// OwnerID names the global or the extension that owns the rule, and
	// is "" for a project rule.
	OwnerID string
}

// ScopeSettings are the project's scope switch and default policy.
type ScopeSettings struct {
	// Enabled is the scope switch: while it is off, everything is in scope.
	Enabled bool
	Default ScopePolicy
}

// ScopeRepository stores the open project's scope.
type ScopeRepository interface {
	// GetScope is every scope rule, by id, and the scope settings.
	GetScope() ([]ScopeRule, ScopeSettings, error)
	// InsertScopeRule stores rule under a new id, which it returns.
	// rule.ID is ignored.
	InsertScopeRule(rule ScopeRule) (int64, error)
	// UpdateScopeRule replaces the stored rule of rule.ID, or fails with
	// ErrScopeRuleNotFound.
	UpdateScopeRule(rule ScopeRule) error
	// DeleteScopeRule removes the rule of id, or fails with
	// ErrScopeRuleNotFound.
	DeleteScopeRule(id int64) error
	// SetScopeSettings stores the scope switch and default policy.
	SetScopeSettings(settings ScopeSettings) error
}

// ScopeStatus judges stored pairs against the live scope (GLOSSARY Scope
// status). Traffic queries ask it for their in_scope field.
type ScopeStatus interface {
	// StoredInScope reports whether a stored pair with scheme, host (which
	// may carry a port) and path (which may carry a query) is in scope
	// under the scope as it is now.
	StoredInScope(scheme, host, path string) bool
	// HostInScope reports the status every stored pair with host shares,
	// with decided false when the host alone does not decide it.
	HostInScope(host string) (inScope, decided bool)
	// HostsCanDecide is false when HostInScope decides no host, because
	// an enabled rule for any host has a scheme, port or path pattern.
	HostsCanDecide() bool
}
