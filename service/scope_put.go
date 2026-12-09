package service

import (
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
