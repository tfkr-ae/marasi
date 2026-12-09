package db

import (
	"database/sql/driver"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/tfkr-ae/marasi/domain"
	"modernc.org/sqlite"
)

// scopeStatusFunction is the SQL function behind the in_scope query field
// (GLOSSARY Scope status). marasi_in_scope(handle, scheme, host, path)
// returns 1 when the stored pair with scheme, host and path is in scope
// under the live scope of the repository registered as handle, and 0 when
// it is not. A repository with no scope, handle 0, has every pair in scope.
//
// Status is never stored on a pair: the function asks the scope each time,
// and the scope works it out once per distinct scheme, host and path until
// its rules change, so a query issued after a change reflects it.
const scopeStatusFunction = "marasi_in_scope"

// scopeStatusCondition is the in_scope condition; its ? is the handle.
const scopeStatusCondition = scopeStatusFunction + "(?, scheme, host, path)"

// hostScopeFunction is marasi_host_scope(handle, host): 1 or 0 when host
// alone decides the scope status of every stored pair with that host, and
// NULL when its pairs must be judged one by one.
const hostScopeFunction = "marasi_host_scope"

// storedHosts lists each distinct stored host whose marasi_host_scope
// result, for the handle in its ?, satisfies the test that follows it. It
// costs one index seek per host.
const storedHosts = `WITH RECURSIVE stored_host(host) AS (
	SELECT min(host) FROM request
	UNION ALL SELECT (SELECT min(host) FROM request WHERE host > stored_host.host) FROM stored_host WHERE stored_host.host IS NOT NULL)
SELECT host FROM stored_host WHERE host IS NOT NULL AND ` + hostScopeFunction + `(?, host) `

// inScopeByHostCondition and notInScopeByHostCondition are the in_scope
// and NOT in_scope conditions for a count. They ask the scope once per
// host, and read only the pairs of the hosts decided the asked way, through
// the host index, plus the pairs of the undecided hosts, which they judge
// one by one. Each is written as a plain OR of host lists so SQLite can
// read each list's hosts by index; each ? is the handle.
const (
	inScopeByHostCondition    = `host IN (` + storedHosts + `= 1) OR (host IN (` + storedHosts + `IS NULL) AND ` + scopeStatusCondition + `)`
	notInScopeByHostCondition = `host IN (` + storedHosts + `= 0) OR (host IN (` + storedHosts + `IS NULL) AND NOT ` + scopeStatusCondition + `)`
)

// hostsCanDecide reports whether the scope of handle may decide some
// host's pairs by the host alone, so a count gains from
// scopeStatusByHostCondition.
func hostsCanDecide(handle scopeRef) bool {
	status, ok := scopeStatuses.Load(handle)
	return ok && status.(domain.ScopeStatus).HostsCanDecide()
}

// scopeRef is a repository's handle in scopeStatuses, or noScope.
type scopeRef int64

// noScope is the handle of a repository with no scope.
const noScope scopeRef = 0

var (
	scopeStatuses   sync.Map // scopeRef -> domain.ScopeStatus
	lastScopeHandle atomic.Int64
)

func init() {
	// Not deterministic: the same arguments give another answer after the
	// scope changes.
	sqlite.MustRegisterScalarFunction(scopeStatusFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		handle, ok := args[0].(int64)
		if !ok {
			return nil, fmt.Errorf("%s: handle is %T, not an integer", scopeStatusFunction, args[0])
		}
		status, ok := scopeStatuses.Load(scopeRef(handle))
		if !ok {
			return int64(1), nil
		}
		scheme, _ := args[1].(string)
		host, _ := args[2].(string)
		path, _ := args[3].(string)
		if status.(domain.ScopeStatus).StoredInScope(scheme, host, path) {
			return int64(1), nil
		}
		return int64(0), nil
	})
	sqlite.MustRegisterScalarFunction(hostScopeFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		handle, ok := args[0].(int64)
		if !ok {
			return nil, fmt.Errorf("%s: handle is %T, not an integer", hostScopeFunction, args[0])
		}
		status, ok := scopeStatuses.Load(scopeRef(handle))
		if !ok {
			return int64(1), nil
		}
		host, _ := args[1].(string)
		inScope, decided := status.(domain.ScopeStatus).HostInScope(host)
		switch {
		case !decided:
			return nil, nil
		case inScope:
			return int64(1), nil
		}
		return int64(0), nil
	})
}

// SetScopeStatus makes status the scope the in_scope query field judges
// this repository's pairs against. Until it is called, every pair is in
// scope.
func (repo *Repository) SetScopeStatus(status domain.ScopeStatus) {
	handle := scopeRef(repo.scopeHandle.Load())
	if handle == noScope {
		handle = scopeRef(lastScopeHandle.Add(1))
		repo.scopeHandle.Store(int64(handle))
	}
	scopeStatuses.Store(handle, status)
}

// scope is the repository's handle for the in_scope query field.
func (repo *Repository) scope() scopeRef {
	return scopeRef(repo.scopeHandle.Load())
}

// forgetScope drops the repository's scope when it closes.
func (repo *Repository) forgetScope() {
	if handle := repo.scope(); handle != noScope {
		scopeStatuses.Delete(handle)
	}
}
