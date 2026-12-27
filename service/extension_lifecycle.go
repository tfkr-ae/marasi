package service

import (
	"errors"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

// errNoOpenProject refuses an extension change while no project is open.
var errNoOpenProject = errors.New("no project is open")

// newExtensionRuntime is the runtime of stored in the project lifecycle
// opens: its Lua stops when the project closes, and its executions count as
// project work.
func (lifecycle *ProjectLifecycle) newExtensionRuntime(stored *domain.Extension) *extensions.Runtime {
	copied := *stored
	rt := &extensions.Runtime{
		Data: &copied,
	}
	rt.TrackExecution = func() func() { return lifecycle.gate.trackExtension(rt.MetadataSnapshot().Name) }
	rt.SetParentExecutionContext(lifecycle.executionContext)
	return rt
}
