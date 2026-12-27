// Package h2origin is the conformance harness's HTTP/2 origin-leg suite.
// The harness's own client sends each h2 origin fixture case's requests
// over TLS inside CONNECT with ALPN h2, and the case's recording holds what
// the client received and what the origin received, decoded to stream
// meaning (package h2).
//
// The suite is a required check on all four conformance runs.
package h2origin

import (
	"context"

	"github.com/tfkr-ae/marasi/internal/conformance"
	"github.com/tfkr-ae/marasi/internal/conformance/h2"
)

// Name is the suite's name and its baselines directory.
const Name = "h2-origin"

// Target is the suite's one target and baseline file.
const Target = "fixtures"

// OriginHost is the name the client gives the origin in :authority and
// CONNECT. The direct run dials loopback; Marasi in its container resolves
// the name to loopback through an /etc/hosts entry.
const OriginHost = "origin.test"

// Suite is the h2-origin conformance suite.
type Suite struct{}

var _ conformance.Suite = Suite{}

// Name is "h2-origin".
func (s Suite) Name() string { return Name }

// Runs is all four proxied runs: Checkpoint holds and resolves each HTTP/2
// request and response, and the extension run edits each body to itself.
func (s Suite) Runs() []conformance.RunName { return conformance.BaseRuns }

// Approaches is TLS inside CONNECT, with ALPN h2.
func (s Suite) Approaches() []conformance.Approach {
	return []conformance.Approach{conformance.ApproachConnectTLS}
}

// Targets is the fixtures.
func (s Suite) Targets() []string { return []string{Target} }

// Setup runs Marasi in a container that resolves the origin's name to
// loopback. The went-through check is the intercepted TLS: through the
// proxy the client trusts only the proxy's CA, which a proxy speaking only
// HTTP/1.1, and so recording no h2 traffic, still shows. The Checkpoint
// and extension runs hold and edit HTTP as an HTTP/1.1 suite does. Non-extension
// runs install the packaged redirect extension, and the extension run installs
// the packaged extension that redirects and sets each body to itself.
func (s Suite) Setup() conformance.Setup {
	setup := conformance.HTTPSetup()
	setup.Traffic = conformance.TrafficTLS
	setup.Container = true
	setup.Hosts = []string{OriginHost}
	setup.Lua = redirectLua
	setup.Extension = extensionLua
	return setup
}

// Execute runs every selected case, one at a time.
func (s Suite) Execute(ctx context.Context, job conformance.Job) (conformance.Recordings, error) {
	approaches := s.Approaches()
	return conformance.RecordCatalogue(ctx, job, s.caseIDs(), func(ctx context.Context, i int) (any, error) {
		return s.record(ctx, Catalogue[i/len(approaches)], job)
	})
}

// Compare compares the recordings with the baseline in catalogue order.
// What belongs to one leg (SETTINGS, flow control, frame boundaries,
// padding, HPACK, stream IDs) is never recorded, so it needs no leg rule.
func (s Suite) Compare(_ string, baseline, got conformance.Recordings) (conformance.Comparison, error) {
	return conformance.CompareCases(baseline, got, conformance.CaseComparison{
		Less: conformance.CatalogueOrder(s.caseIDs()),
		Diff: h2.Compare,
	})
}

// caseIDs lists every case on every approach, in catalogue order.
func (s Suite) caseIDs() []string {
	var ids []string
	for _, c := range Catalogue {
		for _, approach := range s.Approaches() {
			ids = append(ids, conformance.CaseID(c.ID, approach))
		}
	}
	return ids
}
