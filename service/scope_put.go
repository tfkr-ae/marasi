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
	TestedURL string             `json:"tested_url"`
	Status    domain.ScopePolicy `json:"status"`
	InScope   bool               `json:"in_scope"`
	Deleted   *scopeRuleBody     `json:"deleted"`
	Added     *scopeRuleBody     `json:"added"`
	Enabled   *scopeRuleBody     `json:"enabled"`
	BlockedBy *scopeRuleBody     `json:"blocked_by"`
}

func optionalScopeRuleBody(rule *domain.ScopeRule) *scopeRuleBody {
	if rule == nil {
		return nil
	}
	body := scopeRuleBodyFromDomain(*rule)
	return &body
}

// addScopePutRoute registers POST /scope/url, which puts a URL (such as a
// sitemap node) in or out of scope by changing the project's rules.
func addScopePutRoute(mux routeMux, proxy *marasi.Proxy) {
	mux.HandleFunc("POST /scope/url", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URL    *string             `json:"url"`
			Status *domain.ScopePolicy `json:"status"`
		}
		if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.URL == nil || body.Status == nil {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "")
			return
		}
		if *body.Status != domain.ScopeIn && *body.Status != domain.ScopeOut {
			writeScopeError(w, r, http.StatusBadRequest, "invalid_scope_request", "the status is in or out")
			return
		}
		parsed, ok := scope.ParseCheckURL(*body.URL)
		if !ok {
			writeScopeError(w, r, http.StatusBadRequest, "bad_request", "")
			return
		}
		if proxy == nil || proxy.Scope == nil {
			writeScopeError(w, r, http.StatusNotFound, "not_found", "")
			return
		}
		result, err := proxy.Scope.PutURL(parsed, *body.Status == domain.ScopeIn)
		if err != nil {
			writeScopeWriteError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, scopePutResponse{
			TestedURL: parsed.String(), Status: *body.Status, InScope: result.InScope,
			Deleted: optionalScopeRuleBody(result.Deleted), Added: optionalScopeRuleBody(result.Added),
			Enabled: optionalScopeRuleBody(result.Enabled), BlockedBy: optionalScopeRuleBody(result.BlockedBy),
		})
	})
}
