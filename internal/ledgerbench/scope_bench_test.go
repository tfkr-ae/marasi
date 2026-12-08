//go:build bench1m

package ledgerbench_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/ledgerbench"
	"github.com/tfkr-ae/marasi/scope"
)

// BenchmarkScopeDecision measures the request-time scope decision
// (scope.Store.Decide on a request's parts) at 10, 100 and 1000 enabled
// rules with host and path patterns. Only the 100-rule case has a target,
// a p95 of 5 µs; the others are reported. It needs no fixture.
//
// The rules mix literal hosts, suffix hosts such as (.*\.)?h7\.test, and
// path patterns, half of them excludes. Most requests match no rule, so the
// decision scans every rule before the default policy decides: the worst
// case.
func BenchmarkScopeDecision(b *testing.B) {
	for _, count := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("rules=%d", count), func(b *testing.B) {
			store := scope.NewMemory()
			for i := range count {
				rule := domain.ScopeRule{Action: domain.ScopeInclude, Enabled: true}
				if i%2 == 1 {
					rule.Action = domain.ScopeExclude
				}
				switch i % 4 {
				case 0:
					rule.Host = fmt.Sprintf(`app%d\.example\.com`, i)
				case 1:
					rule.Host = fmt.Sprintf(`(.*\.)?h%d\.test`, i)
				case 2:
					rule.Host = fmt.Sprintf(`api%d\.example\.com`, i)
					rule.Path = fmt.Sprintf(`/v%d/.*`, i)
				default:
					rule.Path = fmt.Sprintf(`/admin%d.*`, i)
				}
				if _, err := store.CreateRule(rule); err != nil {
					b.Fatal(err)
				}
			}
			var requests []*http.Request
			for i := range 64 {
				target := fmt.Sprintf("https://www.unlisted%d.example.org/assets/app.js?v=%d", i, i)
				if i%8 == 0 {
					target = fmt.Sprintf("https://cdn.h%d.test/x", (i%count)|1)
				}
				requests = append(requests, httptest.NewRequest(http.MethodGet, target, nil))
			}
			target := ledgerbench.Target{}
			if count == 100 {
				target.Max = 5 * time.Microsecond
			}
			next := 0
			ledgerbench.Measure(b, target, func() error {
				request := requests[next%len(requests)]
				next++
				_ = store.Decide(scope.PartsOfRequest(request))
				return nil
			})
		})
	}
}
