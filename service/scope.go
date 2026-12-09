package service

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

// scopeRuleBody is a scope rule on the control API. OwnerID is the global's
// or the extension's id, and absent for a project rule.
type scopeRuleBody struct {
	ID      int64              `json:"id"`
	Action  domain.ScopeAction `json:"action"`
	Scheme  string             `json:"scheme"`
	Host    string             `json:"host"`
	Port    string             `json:"port"`
	Path    string             `json:"path"`
	Enabled bool               `json:"enabled"`
	Note    string             `json:"note"`
	Owner   domain.ScopeOwner  `json:"owner"`
	OwnerID string             `json:"owner_id,omitempty"`
	// Orphaned is set on a global's copy in a listing: true when this
	// machine has no global with its owner_id.
	Orphaned *bool `json:"orphaned,omitempty"`
	// Builtin is set on a global's copy: true when owner_id is a shipped
	// built-in's.
	Builtin *bool `json:"builtin,omitempty"`
}

// scopeBody is GET /scope and the scope.updated event: the rules by id, the
// default policy and the switch.
type scopeBody struct {
	Enabled bool               `json:"enabled"`
	Default domain.ScopePolicy `json:"default"`
	Rules   []scopeRuleBody    `json:"rules"`
}

type scopeCheckResponse struct {
	InScope      bool           `json:"in_scope"`
	TestedURL    string         `json:"tested_url"`
	Rule         *scopeRuleBody `json:"rule"`
	ScopeEnabled bool           `json:"scope_enabled"`
}

// scopeRuleFields are the fields a client sends to create, update or try a
// rule. Absent fields are nil.
type scopeRuleFields struct {
	Action  *domain.ScopeAction `json:"action"`
	Scheme  *string             `json:"scheme"`
	Host    *string             `json:"host"`
	Port    *string             `json:"port"`
	Path    *string             `json:"path"`
	Enabled *bool               `json:"enabled"`
	Note    *string             `json:"note"`
}

func (f scopeRuleFields) change() scope.RuleChange {
	return scope.RuleChange{Action: f.Action, Scheme: f.Scheme, Host: f.Host, Port: f.Port, Path: f.Path, Enabled: f.Enabled, Note: f.Note}
}

// draft is the rule f describes, enabled unless it says otherwise.
func (f scopeRuleFields) draft() domain.ScopeRule {
	return f.change().Apply(domain.ScopeRule{Enabled: true, Owner: domain.ScopeOwnedByProject})
}

type scopePatternError struct {
	Part     scope.Part `json:"part"`
	Message  string     `json:"message"`
	Position int        `json:"position"`
}

func scopePatternErrors(errs []scope.PatternError) []scopePatternError {
	out := make([]scopePatternError, len(errs))
	for i, err := range errs {
		out[i] = scopePatternError(err)
	}
	return out
}

// scopeRuleBodyIn is rule as scope list gives it, with a global copy's
// orphaned status judged against state and whether it is a built-in's.
func scopeRuleBodyIn(state scope.State, rule domain.ScopeRule) scopeRuleBody {
	body := scopeRuleBody{
		ID: rule.ID, Action: rule.Action, Scheme: rule.Scheme, Host: rule.Host, Port: rule.Port, Path: rule.Path,
		Enabled: rule.Enabled, Note: rule.Note, Owner: rule.Owner, OwnerID: rule.OwnerID,
	}
	if rule.Owner == domain.ScopeOwnedByGlobal {
		orphaned := state.Orphaned(rule)
		builtin := marasi.IsBuiltinScopeRule(rule.OwnerID)
		body.Orphaned, body.Builtin = &orphaned, &builtin
	}
	return body
}

// scopeBodyFromState is the body of GET /scope and of scope.updated.
func scopeBodyFromState(state scope.State) scopeBody {
	rules := make([]scopeRuleBody, len(state.Rules))
	for i, rule := range state.Rules {
		rules[i] = scopeRuleBodyIn(state, rule)
	}
	return scopeBody{Enabled: state.Settings.Enabled, Default: state.Settings.Default, Rules: rules}
}

// addScopeRoutes registers the scope routes. Every write goes through the
// project's scope.Store, which persists it, applies it to the next request
// and publishes scope.updated.
func addScopeRoutes(mux routeMux, proxy *marasi.Proxy) {
	store := func(w http.ResponseWriter, r *http.Request) (*scope.Store, bool) {
		return scopeStore(proxy, w, r)
	}

	mux.HandleFunc("GET /scope", func(w http.ResponseWriter, r *http.Request) {
		if s, ok := store(w, r); ok {
			writeJSON(w, r, http.StatusOK, scopeBodyFromState(s.State()))
		}
	})

	mux.HandleFunc("POST /scope/rules", func(w http.ResponseWriter, r *http.Request) {
		var fields scopeRuleFields
		if r.Body == nil || !decodeStrictJSON(r.Body, &fields) {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		s, ok := store(w, r)
		if !ok {
			return
		}
		rule, err := s.CreateRule(fields.draft())
		if err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, scopeRuleBodyIn(s.State(), rule))
	})

	mux.HandleFunc("POST /scope/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseScopeRuleID(w, r)
		if !ok {
			return
		}
		var fields scopeRuleFields
		if r.Body == nil || !decodeStrictJSON(r.Body, &fields) {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		s, ok := store(w, r)
		if !ok {
			return
		}
		rule, err := s.UpdateRule(scope.ProjectActor, id, fields.change())
		if err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, scopeRuleBodyIn(s.State(), rule))
	})

	mux.HandleFunc("DELETE /scope/rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseScopeRuleID(w, r)
		if !ok {
			return
		}
		s, ok := store(w, r)
		if !ok {
			return
		}
		rule, err := s.DeleteRule(scope.ProjectActor, id)
		if err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, scopeRuleBodyIn(s.State(), rule))
	})

	// Checks a draft rule and stores nothing. Compass calls it as the
	// tester types, so RE2 stays the only judge of a pattern. Only a
	// malformed body is refused.
	mux.HandleFunc("POST /scope/rules/check", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			scopeRuleFields
			URL *string `json:"url"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Enabled != nil || body.Note != nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		draft := body.draft()
		response := struct {
			Valid     bool                `json:"valid"`
			Patterns  []scopePatternError `json:"patterns"`
			TestedURL *string             `json:"tested_url,omitempty"`
			Matches   *bool               `json:"matches,omitempty"`
		}{Patterns: scopePatternErrors(scope.ValidatePatterns(draft))}
		response.Valid = len(response.Patterns) == 0
		// A URL that does not parse yet, as one half typed, leaves out
		// tested_url and matches but still judges the patterns.
		if parsed, ok := parseOptionalCheckURL(body.URL); ok {
			tested := parsed.String()
			matches := response.Valid && scope.Matches(draft, scope.PartsOfURL(parsed))
			response.TestedURL, response.Matches = &tested, &matches
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /scope/default", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Default *domain.ScopePolicy `json:"default"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Default == nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		s, ok := store(w, r)
		if !ok {
			return
		}
		if err := s.SetDefault(*body.Default); err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, scopeBodyFromState(s.State()))
	})

	mux.HandleFunc("POST /scope/enabled", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Enabled == nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		s, ok := store(w, r)
		if !ok {
			return
		}
		if err := s.SetEnabled(*body.Enabled); err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, scopeBodyFromState(s.State()))
	})

	mux.HandleFunc("POST /scope/check", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URL *string `json:"url"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.URL == nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		parsed, ok := scope.ParseCheckURL(*body.URL)
		if !ok {
			writeScopeError(w, r, http.StatusBadRequest, "bad_request", "")
			return
		}
		s, ok := store(w, r)
		if !ok {
			return
		}
		// The rules' answer even while the switch is off
		// (docs/adr/2026-10-06-scope-check-tests-rules-when-compass-is-disabled.md).
		decision := s.Check(scope.PartsOfURL(parsed))
		response := scopeCheckResponse{InScope: decision.InScope, TestedURL: parsed.String(), ScopeEnabled: s.State().Settings.Enabled}
		if decision.Rule != nil {
			rule := scopeRuleBodyIn(s.State(), *decision.Rule)
			response.Rule = &rule
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	addScopePutRoute(mux, proxy)
}

// parseOptionalCheckURL parses rawURL as a scope check does, and reports
// false when it is absent or does not parse.
func parseOptionalCheckURL(rawURL *string) (*url.URL, bool) {
	if rawURL == nil {
		return nil, false
	}
	return scope.ParseCheckURL(*rawURL)
}

// scopeStore is the open project's scope, or answers not_found.
func scopeStore(proxy *marasi.Proxy, w http.ResponseWriter, r *http.Request) (*scope.Store, bool) {
	if proxy == nil || proxy.Scope == nil {
		writeScopeError(w, r, http.StatusNotFound, "not_found", "")
		return nil, false
	}
	return proxy.Scope, true
}

func parseScopeRuleID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_rule_id", "")
		return 0, false
	}
	return id, true
}

// writeScopeWriteError answers a refused or failed scope write with a stable
// code and the reason.
func writeScopeWriteError(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *scope.InvalidRuleError
	switch {
	case errors.As(err, &invalid):
		writeJSON(w, r, http.StatusBadRequest, struct {
			Error    string              `json:"error"`
			Message  string              `json:"message"`
			Patterns []scopePatternError `json:"patterns"`
		}{Error: "invalid_scope_rule", Message: invalid.Error(), Patterns: scopePatternErrors(invalid.Patterns)})
	case errors.Is(err, scope.ErrInvalidStatus):
		writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", err.Error())
	case errors.Is(err, domain.ErrScopeRuleNotFound):
		writeScopeError(w, r, http.StatusNotFound, "scope_rule_not_found", "")
	case errors.Is(err, scope.ErrOwnerForbids):
		writeScopeError(w, r, http.StatusForbidden, "scope_rule_owner_forbids", err.Error())
	default:
		writeScopeError(w, r, http.StatusInternalServerError, "internal_server_error", "")
	}
}

func writeScopeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeJSON(w, r, status, struct {
		Error   string `json:"error"`
		Message string `json:"message,omitempty"`
	}{Error: code, Message: message})
}
