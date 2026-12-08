package service

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
)

// queriedPaths lists the stored paths a traffic query matches, sorted.
func (s *upstreamProxyService) queriedPaths(t *testing.T, query string) []string {
	t.Helper()
	list := decodeJSON[struct {
		Items []trafficSummary `json:"items"`
	}](t, s.mustCall(t, http.MethodGet, "/traffic?"+url.Values{"q": {query}}.Encode(), ""))
	paths := []string{}
	for _, item := range list.Items {
		paths = append(paths, item.Path)
	}
	slices.Sort(paths)
	return paths
}

// queriedCount is the count of the pairs a traffic query matches.
func (s *upstreamProxyService) queriedCount(t *testing.T, query string) int {
	t.Helper()
	return decodeJSON[struct {
		Count int `json:"count"`
	}](t, s.mustCall(t, http.MethodGet, "/traffic/count?"+url.Values{"q": {query}}.Encode(), "")).Count
}

// captureScopeTraffic stores /api/a, /static/b and /admin/c, captured while
// everything is in scope.
func (s *upstreamProxyService) captureScopeTraffic(t *testing.T) {
	t.Helper()
	for _, path := range []string{"/api/a", "/static/b", "/admin/c"} {
		s.fetch(t, path)
	}
	s.waitStored(t, "/admin/c")
	s.waitStored(t, "/api/a")
	s.waitStored(t, "/static/b")
}

func assertPaths(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("\nwanted %s:\n%v\ngot:\n%v", what, want, got)
	}
}

func TestScopeStatus(t *testing.T) {
	t.Parallel()

	t.Run("should filter stored pairs by the live scope with in_scope and NOT in_scope", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.captureScopeTraffic(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/static/.*"}))

		assertPaths(t, "in_scope", service.queriedPaths(t, "in_scope"), "/admin/c", "/api/a")
		assertPaths(t, "NOT in_scope", service.queriedPaths(t, "NOT in_scope"), "/static/b")
		assertPaths(t, "in_scope = false", service.queriedPaths(t, "in_scope = false"), "/static/b")
		assertPaths(t, "in_scope AND path", service.queriedPaths(t, `in_scope AND path = "/admin/c"`), "/admin/c")
		assertPaths(t, "NOT in_scope OR path", service.queriedPaths(t, `NOT in_scope OR path = "/api/a"`), "/api/a", "/static/b")
		if got := service.queriedCount(t, "in_scope"); got != 2 {
			t.Errorf("\nwanted:\nin_scope count 2\ngot:\n%d", got)
		}
		if got := service.queriedCount(t, "NOT in_scope"); got != 1 {
			t.Errorf("\nwanted:\nNOT in_scope count 1\ngot:\n%d", got)
		}
	})

	t.Run("should reject in_scope compared with anything but true or false", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		for _, query := range []string{`in_scope = "yes"`, `in_scope > true`, `in_scope:*`} {
			code, body := service.call(t, http.MethodGet, "/traffic?"+url.Values{"q": {query}}.Encode(), "")
			if code != http.StatusBadRequest {
				t.Errorf("\nwanted:\n%s refused with 400\ngot:\n%d %s", query, code, body)
			}
		}
	})

	t.Run("should count every pair in scope while scope is switched off", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.captureScopeTraffic(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/static/.*"}))
		service.mustCall(t, http.MethodPost, "/scope/enabled", `{"enabled":false}`)

		assertPaths(t, "in_scope", service.queriedPaths(t, "in_scope"), "/admin/c", "/api/a", "/static/b")
		assertPaths(t, "NOT in_scope", service.queriedPaths(t, "NOT in_scope"))
	})

	t.Run("should reflect a rule edit in the next query", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.captureScopeTraffic(t)
		rule := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/static/.*"}))
		assertPaths(t, "NOT in_scope before the edit", service.queriedPaths(t, "NOT in_scope"), "/static/b")

		service.mustCall(t, http.MethodPost, fmt.Sprintf("/scope/rules/%d", rule.ID), `{"path":"/admin/.*"}`)
		assertPaths(t, "NOT in_scope after the edit", service.queriedPaths(t, "NOT in_scope"), "/admin/c")

		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		service.mustCall(t, http.MethodDelete, fmt.Sprintf("/scope/rules/%d", rule.ID), "")
		assertPaths(t, "in_scope after default out", service.queriedPaths(t, "in_scope"))
	})

	t.Run("should report each sitemap node's scope status", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.captureScopeTraffic(t)
		host, _ := service.originParts(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/static(/.*)?"}))

		origin := "http://" + service.originHost()
		levels := decodeJSON[struct {
			Levels []struct {
				Items []struct {
					Name    string `json:"name"`
					InScope *bool  `json:"in_scope"`
				} `json:"items"`
			} `json:"levels"`
		}](t, service.mustCall(t, http.MethodPost, "/traffic/sitemap/levels", fmt.Sprintf(`{"nodes":["",%q]}`, origin)))
		got := map[string]string{}
		for _, level := range levels.Levels {
			for _, item := range level.Items {
				status := "missing"
				if item.InScope != nil {
					status = fmt.Sprint(*item.InScope)
				}
				got[item.Name] = status
			}
		}
		want := map[string]string{origin: "true", origin + "/api": "true", origin + "/admin": "true", origin + "/static": "false"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		// Excluding the host takes the origin and every node below it out.
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": host}))
		levels.Levels = nil
		levels = decodeJSON[struct {
			Levels []struct {
				Items []struct {
					Name    string `json:"name"`
					InScope *bool  `json:"in_scope"`
				} `json:"items"`
			} `json:"levels"`
		}](t, service.mustCall(t, http.MethodPost, "/traffic/sitemap/levels", fmt.Sprintf(`{"nodes":["",%q]}`, origin)))
		for _, level := range levels.Levels {
			for _, item := range level.Items {
				if item.InScope == nil || *item.InScope {
					t.Errorf("\nwanted:\n%s out of scope after excluding its host\ngot:\n%v", item.Name, item.InScope)
				}
			}
		}
	})
}
