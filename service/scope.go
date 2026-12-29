package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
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

// scopeRuleCheckResponse is POST /scope/rules/check. TestedURL and Matches are
// absent without a URL that parses.
type scopeRuleCheckResponse struct {
	Valid     bool                `json:"valid"`
	Patterns  []scopePatternError `json:"patterns"`
	TestedURL *string             `json:"tested_url,omitempty"`
	Matches   *bool               `json:"matches,omitempty"`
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

var (
	_ = typeSchema[domain.ScopeAction](&jsonschema.Schema{Type: "string", Enum: []any{"include", "exclude"}})
	_ = typeSchema[domain.ScopePolicy](&jsonschema.Schema{Type: "string", Enum: []any{"in", "out"}})
	_ = typeSchema[domain.ScopeOwner](&jsonschema.Schema{Type: "string", Enum: []any{"project", "global", "rig"}})
	_ = typeSchema[scope.Status](&jsonschema.Schema{Type: "string", Enum: []any{"in", "out"}})
	_ = typeSchema[scope.Part](&jsonschema.Schema{Type: "string", Enum: []any{"scheme", "host", "port", "path"}})
)

// scopePatternInputs are the patterns of a scope rule a tool takes.
type scopePatternInputs struct {
	Scheme string `json:"scheme,omitempty" jsonschema:"pattern for the scheme, such as https; empty matches any"`
	Host   string `json:"host,omitempty" jsonschema:"pattern for the host without its port, such as (.*\\.)?target\\.com; empty matches any"`
	Port   string `json:"port,omitempty" jsonschema:"pattern for the effective port, such as 8443; 443 for https and 80 for http when the URL names none; empty matches any"`
	Path   string `json:"path,omitempty" jsonschema:"pattern for the path without the query string, such as /api/.*; empty matches any"`
}

// scopeRuleAddInput is the body of POST /scope/rules and /scope/globals.
type scopeRuleAddInput struct {
	Action string `json:"action" enum:"include,exclude" jsonschema:"include puts a matching request in scope; exclude puts it out, whatever else matches"`
	scopePatternInputs
	Enabled *bool  `json:"enabled,omitempty" jsonschema:"false adds the rule disabled; default true"`
	Note    string `json:"note,omitempty" jsonschema:"why the rule exists"`
	requiredProjectToken
}

// scopeRuleChangeInputs are the fields of a scope rule an update can change.
type scopeRuleChangeInputs struct {
	Action string `json:"action,omitempty" enum:"include,exclude" jsonschema:"new action"`
	scopePatternInputs
	Enabled *bool  `json:"enabled,omitempty" jsonschema:"false disables the rule, so it takes no part in matching; true enables it"`
	Note    string `json:"note,omitempty" jsonschema:"new note"`
	requiredProjectToken
}

type scopeRuleUpdateInput struct {
	ID int64 `json:"id" jsonschema:"id of the rule, from scope_list"`
	scopeRuleChangeInputs
}

type scopeRuleRemoveInput struct {
	ID int64 `json:"id" jsonschema:"id of the rule, from scope_list"`
	requiredProjectToken
}

type scopeRuleCheckInput struct {
	Action string `json:"action,omitempty" enum:"include,exclude" jsonschema:"the draft's action; it does not affect the answer"`
	scopePatternInputs
	URL string `json:"url,omitempty" jsonschema:"URL to try the draft on; https if it names no scheme"`
	optionalProjectToken
}

type scopeDefaultInput struct {
	Default string `json:"default" enum:"in,out" jsonschema:"in stores every request no exclude matches; out stores only what an include matches"`
	requiredProjectToken
}

type scopeCheckInput struct {
	URL string `json:"url" jsonschema:"URL to check; https if it names no scheme"`
	optionalProjectToken
}

// scopePatternHelp is what every tool that takes scope patterns says of them.
const scopePatternHelp = `Each pattern is a Go regular expression (RE2) that must match the whole of one URL part, never the full URL: host (.*\.)?target\.com, not https://target\.com/.*. `

var _ = declareTool(routeTool[struct{ optionalProjectToken }, scopeBody](toolSpec{
	name:   "scope_list",
	route:  "GET /scope",
	effect: toolReads,
	description: `List the scope of the open project: whether it is switched on, the default policy, and every include and exclude rule. Read it before you browse, because out-of-scope traffic is never stored. ` +
		`A rule's owner is project, global (a copy of a machine-wide rule, see scope_global_list) or rig, and owner_id names the global or rig. A global copy with orphaned true has no global on this machine.`,
}))

var _ = declareTool(routeTool[scopeRuleAddInput, scopeRuleBody](toolSpec{
	name:   "scope_rule_add",
	route:  "POST /scope/rules",
	effect: toolChanges,
	description: `Add a scope rule to the open project by pattern, to include or exclude the traffic it matches. To put one URL and everything below it in or out, scope_include and scope_exclude write the pattern for you. ` +
		scopePatternHelp +
		`An enabled exclude that matches wins, then an enabled include, then the default policy; rules have no order. An include alone keeps nothing out while the default policy is in: set scope_default to out as well. Out-of-scope requests still reach the origin, but are not stored.`,
}))

var _ = declareTool(routeTool[scopeRuleUpdateInput, scopeRuleBody](toolSpec{
	name:   "scope_rule_update",
	route:  "POST /scope/rules/{id}",
	effect: toolDestroys,
	description: `Change, enable or disable a scope rule of the open project. Only the fields you give change; an empty pattern matches anything. ` +
		scopePatternHelp +
		`A rule with owner global or rig can only be enabled or disabled here; change a global itself with scope_global_update.`,
}))

var _ = declareTool(routeTool[scopeRuleRemoveInput, scopeRuleBody](toolSpec{
	name:   "scope_rule_remove",
	route:  "DELETE /scope/rules/{id}",
	effect: toolDestroys,
	description: `Remove a scope rule from the open project, and return it. To pause a rule instead, disable it with scope_rule_update. ` +
		`A rig's rule, or a global's copy that is not orphaned, is refused with scope_rule_owner_forbids: disable it here, or remove the global with scope_global_remove.`,
}))

var _ = declareTool(routeTool[scopeRuleCheckInput, scopeRuleCheckResponse](toolSpec{
	name:   "scope_rule_check",
	route:  "POST /scope/rules/check",
	effect: toolReads,
	description: `Test a draft scope rule before you add it: whether its patterns compile, and whether they match a URL. Nothing is stored, and the project's own rules are not consulted; use scope_check for those. ` +
		scopePatternHelp +
		`A pattern that does not compile is a result with valid false, not an error. tested_url and matches are left out when url is missing or does not parse.`,
}))

var _ = declareTool(routeTool[scopeDefaultInput, scopeBody](toolSpec{
	name:   "scope_default",
	route:  "POST /scope/default",
	effect: toolChanges,
	description: `Set the scope default policy of the open project: whether a request that no enabled rule matches is in or out of scope. A new project starts with in. ` +
		`Set out, with include rules for the targets, to store only the targets. Returns the whole scope.`,
}))

var _ = declareTool(customTool(toolSpec{
	name:   "scope_enable",
	route:  "POST /scope/enabled",
	effect: toolChanges,
	description: `Switch scope on for the open project, so its rules and default policy decide which traffic is stored. A new project starts with it on. ` +
		`Out-of-scope requests still reach the origin, but skip rigs and Checkpoint and are not stored. Returns the whole scope.`,
}, scopeSwitchTool(true)))

var _ = declareTool(customTool(toolSpec{
	name:   "scope_disable",
	route:  "POST /scope/enabled",
	effect: toolChanges,
	description: `Switch scope off for the open project: all traffic is in scope and stored, and the rules are kept for scope_enable. ` +
		`scope_check still answers by the rules while it is off. Returns the whole scope.`,
}, scopeSwitchTool(false)))

type scopeSwitchInput struct{ requiredProjectToken }

// scopeSwitchTool sets the scope switch to enabled.
func scopeSwitchTool(enabled bool) customToolFunc[scopeSwitchInput, scopeBody] {
	return func(ctx context.Context, call *toolCall, _ scopeSwitchInput) (scopeBody, error) {
		return sendToolBody[scopeBody](ctx, call, map[string]bool{"enabled": enabled})
	}
}

var _ = declareTool(routeTool[scopeCheckInput, scopeCheckResponse](toolSpec{
	name:   "scope_check",
	route:  "POST /scope/check",
	effect: toolReads,
	description: `Check whether a URL is in scope, and which rule decides. It sends no traffic. ` +
		`rule is null when the default policy decides. The answer is the rules' own even while scope is switched off; scope_enabled says whether it applies to traffic.`,
}))

// sendToolBody calls the tool's route with body as its JSON body, for a tool
// whose name stands for a field of it.
func sendToolBody[Out any](ctx context.Context, call *toolCall, body any) (Out, error) {
	var none Out
	request, err := call.request()
	if err != nil {
		return none, err
	}
	if request.body, err = encodeToolJSON(body); err != nil {
		return none, err
	}
	request.header.Set("Content-Type", "application/json")
	return sendToolRequest[Out](ctx, call, request)
}

// sendToolRequest sends request and decodes the answer.
func sendToolRequest[Out any](ctx context.Context, call *toolCall, request *controlRequest) (Out, error) {
	var out Out
	response, err := call.send(ctx, request)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(response.body.Bytes(), &out)
	return out, err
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
		response := scopeRuleCheckResponse{Patterns: scopePatternErrors(scope.ValidatePatterns(draft))}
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
