package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/scope"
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

// addExtension stores stored in the open project, trusts and activates it on
// this instance machine, and loads it, running its Lua as opening the project
// would. Lua that fails leaves nothing behind: neither the extension nor a
// scope rule its Lua added. The caller holds project work admission.
func (lifecycle *ProjectLifecycle) addExtension(ctx context.Context, stored *domain.Extension) (*extensions.Runtime, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, errNoOpenProject
	}
	repository := project.resources.Repository
	if err := repository.InsertExtension(stored); err != nil {
		return nil, err
	}
	runtime := lifecycle.newExtensionRuntime(stored)
	service := lifecycle.openExtensionService(project)
	if err := runtime.PrepareState(service, lifecycle.extensionOptions); err != nil {
		cleanup := lifecycle.unloadExtension(project, runtime)
		return nil, errors.Join(err, cleanup)
	}
	if _, err := lifecycle.trustAndActivateLocalLegacyExtension(ctx, project, stored); err != nil {
		cleanup := lifecycle.unloadExtension(project, runtime)
		return nil, errors.Join(err, cleanup)
	}
	project.extensionsMu.Lock()
	project.resources.Extensions = append(slices.Clip(project.resources.Extensions), runtime)
	project.extensionsMu.Unlock()
	lifecycle.proxy.AddExtension(runtime)
	return runtime, nil
}

// removeExtension unloads runtime from the open project and deletes it,
// its logs, its local activation, and the scope rules it owns. The caller holds
// project work admission.
func (lifecycle *ProjectLifecycle) removeExtension(ctx context.Context, runtime *extensions.Runtime) error {
	project := lifecycle.openProject()
	if project == nil {
		return errNoOpenProject
	}
	lifecycle.proxy.RemoveExtension(runtime)
	project.extensionsMu.Lock()
	project.resources.Extensions = slices.DeleteFunc(slices.Clone(project.resources.Extensions), func(loaded *extensions.Runtime) bool { return loaded == runtime })
	delete(project.extStates, runtime.Data.ID)
	project.extensionsMu.Unlock()
	if store, err := lifecycle.localStore.getIfExists(ctx); err == nil && store != nil {
		_ = store.DeleteProjectActivation(ctx, project.path, project.projectID.String(), runtime.Data.ID.String())
	}
	return lifecycle.unloadExtension(project, runtime)
}

// unloadExtension stops runtime's Lua, then deletes the scope rules it owns
// and the extension itself. Its Lua is stopped first, so it cannot add a
// rule after its rules are deleted: a scope write from a stopped extension
// is refused.
func (lifecycle *ProjectLifecycle) unloadExtension(project *openProject, runtime *extensions.Runtime) error {
	runtime.UnloadVM()
	id := runtime.Data.ID
	if _, err := project.resources.Scope.DeleteOwnedRules(scope.ExtensionActor(id.String())); err != nil {
		return fmt.Errorf("deleting the scope rules of extension %s: %w", id, err)
	}
	return deleteExtension(project, id)
}

func deleteExtension(project *openProject, id uuid.UUID) error {
	if err := project.resources.Repository.DeleteExtensionByUUID(id); err != nil {
		return fmt.Errorf("deleting extension %s: %w", id, err)
	}
	return nil
}
