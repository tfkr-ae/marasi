package service

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"
)

// captureTwoHosts stores /api/a and /admin/c on the test origin under two
// hosts, 127.0.0.1 and localhost, and returns the two host patterns.
func (s *upstreamProxyService) captureTwoHosts(t *testing.T) (ip, local string) {
	t.Helper()
	_, port := s.originParts(t)
	for _, host := range []string{"127.0.0.1", "localhost"} {
		for _, path := range []string{"/api/a", "/admin/c"} {
			target := "http://" + host + ":" + port + path
			if response, body := s.get(t, target); response.StatusCode != http.StatusOK || body != "origin "+path {
				t.Fatalf("\nwanted:\n200 origin %s\ngot:\n%d %s", path, response.StatusCode, body)
			}
		}
	}
	s.waitCount(t, "", 4)
	return regexp.QuoteMeta("127.0.0.1"), "localhost"
}

// waitCount waits until query counts want pairs.
func (s *upstreamProxyService) waitCount(t *testing.T, query string, want int) {
	t.Helper()
	for range 500 {
		if s.queriedCount(t, query) == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("\nwanted:\n%q counting %d\ngot:\n%d", query, want, s.queriedCount(t, query))
}

// queriedOrigins lists "host path" of each pair a traffic query matches.
func (s *upstreamProxyService) queriedOrigins(t *testing.T, query string) []string {
	t.Helper()
	list := decodeJSON[struct {
		Items []struct {
			Host string `json:"host"`
			Path string `json:"path"`
		} `json:"items"`
	}](t, s.mustCall(t, http.MethodGet, "/traffic?"+url.Values{"q": {query}}.Encode(), ""))
	out := []string{}
	for _, item := range list.Items {
		out = append(out, item.Host+" "+item.Path)
	}
	return out
}

// assertScopeCounts checks the in_scope and NOT in_scope counts against
// want, and against the pairs the same queries list.
func (s *upstreamProxyService) assertScopeCounts(t *testing.T, what string, in, notIn int) {
	t.Helper()
	for _, c := range []struct {
		query string
		want  int
	}{{"in_scope", in}, {"NOT in_scope", notIn}, {"in_scope = false", notIn}} {
		got := s.queriedCount(t, c.query)
		listed := s.queriedOrigins(t, c.query)
		if got != c.want || len(listed) != c.want {
			t.Errorf("%s:\nwanted:\n%s count %d and %d listed\ngot:\ncount %d, listed %v", what, c.query, c.want, c.want, got, listed)
		}
	}
}

func TestScopeStatusCount(t *testing.T) {
	t.Parallel()

	t.Run("should count by host when only host rules apply", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		_, local := service.captureTwoHosts(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": local}))

		service.assertScopeCounts(t, "exclude localhost", 2, 2)
	})

	t.Run("should count each pair when a path rule on any host splits a host", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		ip, _ := service.captureTwoHosts(t)
		service.mustCall(t, http.MethodPost, "/scope/default", `{"default":"out"}`)
		service.addRule(t, ruleJSON(map[string]any{"action": "include", "host": ip}))
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "path": "/admin/.*"}))

		service.assertScopeCounts(t, "include 127.0.0.1, exclude /admin on any host", 1, 3)
	})

	t.Run("should count each pair of a host a path rule names, and by host for the rest", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		ip, local := service.captureTwoHosts(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": local, "path": "/admin/.*"}))
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": ip}))

		service.assertScopeCounts(t, "exclude localhost /admin, exclude 127.0.0.1", 1, 3)
	})

	t.Run("should count each pair when a scheme or port rule applies", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		ip, local := service.captureTwoHosts(t)
		_, port := service.originParts(t)
		scheme := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": local, "scheme": "http"}))
		service.assertScopeCounts(t, "exclude http on localhost", 2, 2)

		service.mustCall(t, http.MethodDelete, fmt.Sprintf("/scope/rules/%d", scheme.ID), "")
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": ip, "port": "1"}))
		service.assertScopeCounts(t, "exclude port 1 on 127.0.0.1", 4, 0)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "port": port}))
		service.assertScopeCounts(t, "exclude the origin's port on any host", 0, 4)
	})

	t.Run("should count every pair in scope while scope is switched off", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		_, local := service.captureTwoHosts(t)
		service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": local}))
		service.mustCall(t, http.MethodPost, "/scope/enabled", `{"enabled":false}`)

		service.assertScopeCounts(t, "switched off", 4, 0)
	})

	t.Run("should reflect a rule edit in the next count", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		ip, local := service.captureTwoHosts(t)
		rule := service.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": local}))
		service.assertScopeCounts(t, "exclude localhost", 2, 2)

		service.mustCall(t, http.MethodPost, fmt.Sprintf("/scope/rules/%d", rule.ID), `{"path":"/admin/.*"}`)
		service.assertScopeCounts(t, "exclude localhost /admin", 3, 1)

		service.mustCall(t, http.MethodPost, fmt.Sprintf("/scope/rules/%d", rule.ID), ruleJSON(map[string]any{"path": "", "host": ip + "|" + local}))
		service.assertScopeCounts(t, "exclude both hosts", 0, 4)

		service.mustCall(t, http.MethodPost, fmt.Sprintf("/scope/rules/%d", rule.ID), `{"enabled":false}`)
		service.assertScopeCounts(t, "rule disabled", 4, 0)
	})
}
