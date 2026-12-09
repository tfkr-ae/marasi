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
