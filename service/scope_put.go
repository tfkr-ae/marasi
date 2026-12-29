package service

import (
	"context"
	"net/http"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

// scopePutResponse is POST /scope/url: the rule deleted, added or enabled,
// where the URL falls by the rules afterwards, and the rule that still
// blocks the status asked for.
type scopePutResponse struct {
	TestedURL string         `json:"tested_url"`
	Status    scope.Status   `json:"status"`
	InScope   bool           `json:"in_scope"`
	Deleted   *scopeRuleBody `json:"deleted"`
	Added     *scopeRuleBody `json:"added"`
	Enabled   *scopeRuleBody `json:"enabled"`
	BlockedBy *scopeRuleBody `json:"blocked_by"`
}

func optionalScopeRuleBody(state scope.State, rule *domain.ScopeRule) *scopeRuleBody {
	if rule == nil {
		return nil
	}
	body := scopeRuleBodyIn(state, *rule)
	return &body
}

type scopePutInput struct {
	URL string `json:"url" jsonschema:"URL to put in or out of scope, with everything below its path; https if it names no scheme"`
	requiredProjectToken
}

// scopePutHelp is what scope_include and scope_exclude share.
const scopePutHelp = `The rule covers the URL's host, and its path with everything below it; a URL with no path covers the whole host. Scheme, port and query string do not matter. ` +
	`It never touches a global's or a rig's rule: when one still decides otherwise, blocked_by names it, and scope_rule_update can disable it. deleted, added and enabled say which project rule changed; all null means none had to.`

var _ = declareTool(customTool(toolSpec{
	name:   "scope_include",
	route:  "POST /scope/url",
	effect: toolDestroys, // it can delete an exclude rule
	description: `Put a URL in scope: add a target to the open project without writing a pattern. It deletes the project exclude rule for exactly this URL if there is one, and otherwise adds an include rule. ` +
		`An include keeps nothing else out while the default policy is in; see scope_default. ` + scopePutHelp,
}, scopePutTool(scope.StatusIn)))

var _ = declareTool(customTool(toolSpec{
	name:   "scope_exclude",
	route:  "POST /scope/url",
	effect: toolDestroys, // it can delete an include rule
	description: `Put a URL out of scope, so its traffic is no longer stored: exclude noise or an off-limits host from the open project without writing a pattern. ` +
		`It deletes the project include rule for exactly this URL, and adds an exclude rule if that is not enough. Traffic already stored stays. ` + scopePutHelp,
}, scopePutTool(scope.StatusOut)))

// scopePutTool puts the URL in or out of scope, as status says.
func scopePutTool(status scope.Status) customToolFunc[scopePutInput, scopePutResponse] {
	return func(ctx context.Context, call *toolCall, input scopePutInput) (scopePutResponse, error) {
		return sendToolBody[scopePutResponse](ctx, call, map[string]string{"url": input.URL, "status": string(status)})
	}
}

// addScopePutRoute registers POST /scope/url, which puts a URL (such as a
// sitemap node) in or out of scope by changing the project's rules.
func addScopePutRoute(mux routeMux, proxy *marasi.Proxy) {
	mux.HandleFunc("POST /scope/url", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URL    *string `json:"url"`
			Status *string `json:"status"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.URL == nil || body.Status == nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		status, err := scope.ParseStatus(*body.Status)
		if err != nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", err.Error())
			return
		}
		parsed, ok := scope.ParseCheckURL(*body.URL)
		if !ok {
			writeScopeError(w, r, http.StatusBadRequest, "bad_request", "")
			return
		}
		store, ok := scopeStore(proxy, w, r)
		if !ok {
			return
		}
		result, err := store.PutURL(parsed, status)
		if err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		state := store.State()
		writeJSON(w, r, http.StatusOK, scopePutResponse{
			TestedURL: parsed.String(), Status: status, InScope: result.InScope,
			Deleted: optionalScopeRuleBody(state, result.Deleted), Added: optionalScopeRuleBody(state, result.Added),
			Enabled: optionalScopeRuleBody(state, result.Enabled), BlockedBy: optionalScopeRuleBody(state, result.BlockedBy),
		})
	})
}
