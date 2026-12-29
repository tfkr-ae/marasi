package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/localstore"
)

const (
	// workshopJSONMaxBytes bounds snippet and run JSON bodies (1 MiB code + envelope slack).
	workshopJSONMaxBytes = domain.MaxWorkshopSnippetCodeBytes + (64 << 10)
)

var (
	errInvalidWorkshopRequest = errors.New("invalid workshop request")
	errWorkshopRunExists      = errors.New("workshop run id is already active")
)

type workshopSnippetListResponse struct {
	Items []domain.WorkshopSnippet `json:"items"`
}

type workshopSnippetCreateRequest struct {
	Name string                     `json:"name" jsonschema:"display name, at most 128 characters"`
	Kind domain.WorkshopSnippetKind `json:"kind" jsonschema:"script runs once with workshop_run, hook attaches to live traffic with workshop_hook_attach"`
	Code string                     `json:"code" jsonschema:"Lua source, at most 1 MiB; a hook must return a table of functions"`
}

type workshopSnippetUpdateRequest struct {
	Name *string                     `json:"name,omitempty" jsonschema:"new name; leave out to keep it"`
	Kind *domain.WorkshopSnippetKind `json:"kind,omitempty" jsonschema:"new kind; leave out to keep it"`
	Code *string                     `json:"code,omitempty" jsonschema:"the whole new Lua source; leave out to keep it"`
}

type workshopSnippetEvent struct {
	Scope   domain.WorkshopScope   `json:"scope"`
	Snippet domain.WorkshopSnippet `json:"snippet"`
}

type workshopSnippetDeletedEvent struct {
	Scope domain.WorkshopScope `json:"scope"`
	ID    uuid.UUID            `json:"id"`
}

type workshopSnippetDeletedResponse struct {
	ID uuid.UUID `json:"id"`
}

type workshopRunRequest struct {
	ID          string               `json:"id,omitempty" jsonschema:"new UUID for this run, so workshop_run_stop can end it while it runs; generated when left out"`
	Code        *string              `json:"code,omitempty" jsonschema:"Lua source to run, at most 1 MiB; required without snippet_id, and runs instead of the saved code with it"`
	SnippetID   string               `json:"snippet_id,omitempty" jsonschema:"id of a saved snippet of kind script, from workshop_snippet_list or workshop_library_snippet_list"`
	Scope       domain.WorkshopScope `json:"scope,omitempty" jsonschema:"where snippet_id is saved: project (the default) or library"`
	SnippetName string               `json:"snippet_name,omitempty" jsonschema:"label for the run in the history"`
	TimeoutMS   int                  `json:"timeout_ms,omitempty" jsonschema:"time limit in milliseconds, 30000 by default and at most 300000"`
}

type workshopRunResponse struct {
	Run domain.WorkshopRun `json:"run"`
}

type workshopRunListResponse struct {
	Items []domain.WorkshopRun `json:"items"`
}

type workshopRunStopResponse struct {
	ID     uuid.UUID `json:"id"`
	Status string    `json:"status"`
}

type workshopClearedResponse struct {
	Deleted int64 `json:"deleted"`
}

// workshopRunsTracker tracks in-flight POST /workshop/run executions so
// POST /workshop/run/{id}/stop and project close can cancel them immediately.
type workshopRunsTracker struct {
	mu     sync.Mutex
	active map[uuid.UUID]context.CancelFunc
}

func newWorkshopRunsTracker() *workshopRunsTracker {
	return &workshopRunsTracker{active: make(map[uuid.UUID]context.CancelFunc)}
}

func (t *workshopRunsTracker) register(id uuid.UUID, cancel context.CancelFunc) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		t.active = make(map[uuid.UUID]context.CancelFunc)
	}
	if _, exists := t.active[id]; exists {
		return false
	}
	t.active[id] = cancel
	return true
}

func (t *workshopRunsTracker) unregister(id uuid.UUID) {
	t.mu.Lock()
	delete(t.active, id)
	t.mu.Unlock()
}

func (t *workshopRunsTracker) stop(id uuid.UUID) bool {
	t.mu.Lock()
	cancel, ok := t.active[id]
	t.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

func (t *workshopRunsTracker) cancelAll() {
	t.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(t.active))
	for _, cancel := range t.active {
		cancels = append(cancels, cancel)
	}
	t.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

type workshopSnippetListInput struct {
	Kind domain.WorkshopSnippetKind `json:"kind,omitempty" jsonschema:"list only snippets of this kind"`
	optionalProjectToken
}

type workshopSnippetGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the snippet, from workshop_snippet_list"`
	optionalProjectToken
}

type workshopSnippetCreateInput struct {
	workshopSnippetCreateRequest
	requiredProjectToken
}

type workshopSnippetUpdateInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the snippet, from workshop_snippet_list"`
	workshopSnippetUpdateRequest
	requiredProjectToken
}

type workshopSnippetDeleteInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the snippet, from workshop_snippet_list"`
	requiredProjectToken
}

type workshopLibrarySnippetListInput struct {
	Kind domain.WorkshopSnippetKind `json:"kind,omitempty" jsonschema:"list only snippets of this kind"`
}

// workshopLibrarySnippetInput names one library snippet.
type workshopLibrarySnippetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the library snippet, from workshop_library_snippet_list"`
}

type workshopLibrarySnippetUpdateInput struct {
	workshopLibrarySnippetInput
	workshopSnippetUpdateRequest
	requiredProjectToken
}

type workshopLibrarySnippetDeleteInput struct {
	workshopLibrarySnippetInput
	requiredProjectToken
}

type workshopRunInput struct {
	workshopRunRequest
	requiredProjectToken
}

type workshopRunStopInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id the run was started with"`
	requiredProjectToken
}

type workshopHistoryRunsInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"runs to return, newest first: 1 to 100, all by default"`
	optionalProjectToken
}

// workshopClearInput is the input of a tool that clears a Workshop history.
type workshopClearInput struct {
	requiredProjectToken
}

// The values Workshop's responses can hold.
var (
	_ = typeSchema[domain.WorkshopSnippetKind](&jsonschema.Schema{Type: "string", Enum: []any{
		string(domain.WorkshopSnippetKindScript), string(domain.WorkshopSnippetKindHook),
	}})
	_ = typeSchema[domain.WorkshopScope](&jsonschema.Schema{Type: "string", Enum: []any{
		string(domain.WorkshopScopeProject), string(domain.WorkshopScopeLibrary),
	}})
	_ = typeSchema[domain.WorkshopRunStatus](&jsonschema.Schema{Type: "string", Enum: []any{
		string(domain.WorkshopRunStatusOK), string(domain.WorkshopRunStatusError), string(domain.WorkshopRunStatusStopped),
	}})
	_ = typeSchema[domain.WorkshopLogLevel](&jsonschema.Schema{Type: "string", Enum: []any{
		string(domain.WorkshopLogLevelInfo), string(domain.WorkshopLogLevelWarn), string(domain.WorkshopLogLevelError),
	}})
	// A script shares the runtime of a rig's routes, whose send_async
	// callbacks log their errors with the source route.
	_ = typeSchema[domain.WorkshopLogSource](&jsonschema.Schema{Type: "string", Enum: []any{
		string(domain.WorkshopLogSourcePrint), string(domain.WorkshopLogSourceHook), string(domain.WorkshopLogSourceScript),
		string(extensions.ExtensionLogSourceRoute),
	}})
)

const libraryNeedsNoToken = "changes only the machine's Workshop library, which every project shares"

var _ = declareTool(routeTool[workshopSnippetListInput, workshopSnippetListResponse](toolSpec{
	name:   "workshop_snippet_list",
	route:  "GET /workshop/snippets",
	effect: toolReads,
	description: `List Workshop snippets: the Lua scripts and Bench hooks saved in the open project, with their code. ` +
		`The machine's own snippets, shared by every project, are in workshop_library_snippet_list.`,
}))

var _ = declareTool(routeTool[workshopSnippetGetInput, domain.WorkshopSnippet](toolSpec{
	name:        "workshop_snippet_get",
	route:       "GET /workshop/snippets/{id}",
	effect:      toolReads,
	description: `Read one Workshop snippet saved in the open project, with its Lua code.`,
}))

var _ = declareTool(routeTool[workshopSnippetCreateInput, domain.WorkshopSnippet](toolSpec{
	name:   "workshop_snippet_create",
	route:  "POST /workshop/snippets",
	effect: toolChanges,
	description: `Save a Workshop snippet, a Lua script or Bench hook, in the open project so it can be run or attached again. ` +
		`Saving does not run or compile it, so errors in the Lua show only then. To run code once, workshop_run takes it without saving.`,
}))

var _ = declareTool(routeTool[workshopSnippetUpdateInput, domain.WorkshopSnippet](toolSpec{
	name:   "workshop_snippet_update",
	route:  "PUT /workshop/snippets/{id}",
	effect: toolDestroys,
	description: `Edit a Workshop snippet saved in the open project: its name, kind or Lua code. Send at least one. ` +
		`New code replaces all of the old, which is not kept. An attached hook keeps running its old code until you attach it again with workshop_hook_attach, and is detached if you change its kind to script.`,
}))

var _ = declareTool(routeTool[workshopSnippetDeleteInput, workshopSnippetDeletedResponse](toolSpec{
	name:        "workshop_snippet_delete",
	route:       "DELETE /workshop/snippets/{id}",
	effect:      toolDestroys,
	description: `Delete a Workshop snippet from the open project. It cannot be undone. If the snippet is the attached Bench hook, the hook is detached too.`,
}))

var _ = declareTool(routeTool[workshopLibrarySnippetListInput, workshopSnippetListResponse](toolSpec{
	name:   "workshop_library_snippet_list",
	route:  "GET /workshop/library/snippets",
	effect: toolReads,
	description: `List the Workshop library: the Lua scripts and Bench hooks saved on the instance's machine for use in any project, with their code. ` +
		`Run or attach one by passing its id as snippet_id with scope library.`,
}))

var _ = declareTool(routeTool[workshopLibrarySnippetInput, domain.WorkshopSnippet](toolSpec{
	name:        "workshop_library_snippet_get",
	route:       "GET /workshop/library/snippets/{id}",
	effect:      toolReads,
	description: `Read one snippet of the machine's Workshop library, with its Lua code.`,
}))

var _ = declareTool(routeTool[workshopSnippetCreateRequest, domain.WorkshopSnippet](toolSpec{
	name:           "workshop_library_snippet_create",
	route:          "POST /workshop/library/snippets",
	effect:         toolChanges,
	noProjectToken: libraryNeedsNoToken,
	description: `Save a Lua script or Bench hook to the machine's Workshop library, so any project can use it. ` +
		`Saving does not run or compile it. Use workshop_snippet_create to keep it with the open project instead.`,
}))

var _ = declareTool(routeTool[workshopLibrarySnippetUpdateInput, domain.WorkshopSnippet](toolSpec{
	name:   "workshop_library_snippet_update",
	route:  "PUT /workshop/library/snippets/{id}",
	effect: toolDestroys,
	description: `Edit a snippet of the machine's Workshop library: its name, kind or Lua code. Send at least one. ` +
		`New code replaces all of the old, which is not kept, for every project that uses it. ` +
		`An attached hook keeps running its old code until you attach it again, and is detached if you change its kind to script.`,
}))

var _ = declareTool(routeTool[workshopLibrarySnippetDeleteInput, workshopSnippetDeletedResponse](toolSpec{
	name:   "workshop_library_snippet_delete",
	route:  "DELETE /workshop/library/snippets/{id}",
	effect: toolDestroys,
	description: `Delete a snippet from the machine's Workshop library, for every project. It cannot be undone. ` +
		`If it is the Bench hook attached to the open project, the hook is detached too.`,
}))

var _ = declareTool(routeTool[workshopRunInput, workshopRunResponse](toolSpec{
	name:   "workshop_run",
	route:  "POST /workshop/run",
	effect: toolDestroys,
	description: `Run a Lua script in Marasi, with full access to the open project and the network, and return its result and logs. ` +
		`Use it for work that needs Marasi's own Lua API, which rig_api describes, such as reading many pairs or sending requests in a loop without passing each through you. ` +
		`Send code, or snippet_id for a saved script. The script's return value must be JSON-compatible and comes back in run.result; print and marasi:log lines are in run.logs, up to 500. ` +
		`A script that fails or times out is not a tool error: check run.status, which is ok, error or stopped, and run.error. ` +
		`The call waits until the script ends. Closing its HTTP request stops the script, but a cancel message alone may not: to be sure, choose the id here and call workshop_run_stop. What the script already changed stays. The history keeps the 100 newest runs.`,
}))

var _ = declareTool(routeTool[workshopRunStopInput, workshopRunStopResponse](toolSpec{
	name:   "workshop_run_stop",
	route:  "POST /workshop/run/{id}/stop",
	effect: toolDestroys,
	description: `Stop a running Workshop script. It needs the id that was passed to workshop_run, so choose one there if you may want to stop the script. ` +
		`It answers at once with stopping, and the workshop_run call then returns with status stopped. It does not undo what the script did. Fails with not_found once the script has ended.`,
}))

var _ = declareTool(routeTool[workshopHistoryRunsInput, workshopRunListResponse](toolSpec{
	name:   "workshop_history_runs",
	route:  "GET /workshop/runs",
	effect: toolReads,
	description: `List past Workshop script runs in the open project, newest first, each with its code, result, error and logs. ` +
		`It holds the 100 newest runs. Each can be large, so set limit when you need only the latest.`,
}))

var _ = declareTool(routeTool[workshopClearInput, workshopClearedResponse](toolSpec{
	name:        "workshop_history_runs_clear",
	route:       "DELETE /workshop/runs",
	effect:      toolDestroys,
	description: `Clear the Workshop run history: delete every past script run of the open project, with its results and logs. It cannot be undone. Saved snippets stay.`,
}))

func addWorkshopRoutes(projectRoutes routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster, localStore *localStoreHandle) {
	fallbackRuns := newWorkshopRunsTracker()
	activeRuns := func() *workshopRunsTracker {
		if projects != nil {
			if p := projects.openProject(); p != nil && p.workshopRuns != nil {
				return p.workshopRuns
			}
		}
		return fallbackRuns
	}

	// Project snippets (admitted, X-Marasi-Project-Token).
	projectRoutes.HandleFunc("GET /workshop/snippets", func(w http.ResponseWriter, r *http.Request) {
		kindFilter, err := parseOptionalSnippetKindQuery(r)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		items, err := repo.ListWorkshopSnippets(r.Context())
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		items = filterSnippetsByKind(items, kindFilter)
		writeJSON(w, r, http.StatusOK, workshopSnippetListResponse{Items: items})
	})

	projectRoutes.HandleFunc("GET /workshop/snippets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		snippet, err := repo.GetWorkshopSnippet(r.Context(), id)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, snippet)
	})

	projectRoutes.HandleFunc("POST /workshop/snippets", func(w http.ResponseWriter, r *http.Request) {
		var req workshopSnippetCreateRequest
		if err := decodeWorkshopJSON(w, r, &req); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		name, err := domain.ValidateWorkshopSnippet(req.Name, req.Kind, req.Code)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		snippet := &domain.WorkshopSnippet{
			ID:        id,
			Name:      name,
			Kind:      req.Kind,
			Code:      req.Code,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := repo.CreateWorkshopSnippet(r.Context(), snippet); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.snippet.created", workshopSnippetEvent{
			Scope:   domain.WorkshopScopeProject,
			Snippet: *snippet,
		})
		writeJSON(w, r, http.StatusOK, snippet)
	})

	projectRoutes.HandleFunc("PUT /workshop/snippets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		var req workshopSnippetUpdateRequest
		if err := decodeWorkshopJSON(w, r, &req); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if req.Name == nil && req.Kind == nil && req.Code == nil {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		existing, err := repo.GetWorkshopSnippet(r.Context(), id)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		updated := *existing
		if req.Name != nil {
			updated.Name = *req.Name
		}
		if req.Kind != nil {
			updated.Kind = *req.Kind
		}
		if req.Code != nil {
			updated.Code = *req.Code
		}
		name, err := domain.ValidateWorkshopSnippet(updated.Name, updated.Kind, updated.Code)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		updated.Name = name
		updated.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
		if err := repo.UpdateWorkshopSnippet(r.Context(), &updated); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if existing.Kind == domain.WorkshopSnippetKindHook && updated.Kind != domain.WorkshopSnippetKindHook && projects != nil {
			if status, detached := projects.detachWorkshopHookIfSnippet(r.Context(), domain.WorkshopScopeProject, id); detached {
				events.publish("workshop.hook.detached", status)
			}
		}
		events.publish("workshop.snippet.updated", workshopSnippetEvent{
			Scope:   domain.WorkshopScopeProject,
			Snippet: updated,
		})
		writeJSON(w, r, http.StatusOK, updated)
	})

	projectRoutes.HandleFunc("DELETE /workshop/snippets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if !emptyRequestBody(r) {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if projects != nil {
			if status, detached := projects.detachWorkshopHookIfSnippet(r.Context(), domain.WorkshopScopeProject, id); detached {
				events.publish("workshop.hook.detached", status)
			}
		}
		if err := repo.DeleteWorkshopSnippet(r.Context(), id); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.snippet.deleted", workshopSnippetDeletedEvent{
			Scope: domain.WorkshopScopeProject,
			ID:    id,
		})
		writeJSON(w, r, http.StatusOK, workshopSnippetDeletedResponse{ID: id})
	})

	// Library snippets (marasi.db), unadmitted except for a tool's change of
	// one that may be the attached Bench hook (admitToolWork).
	raw.HandleFunc("GET /workshop/library/snippets", func(w http.ResponseWriter, r *http.Request) {
		kindFilter, err := parseOptionalSnippetKindQuery(r)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		store, ok := resolveExistingLocalStore(w, r, localStore)
		if !ok {
			return
		}
		if store == nil {
			writeJSON(w, r, http.StatusOK, workshopSnippetListResponse{Items: []domain.WorkshopSnippet{}})
			return
		}
		items, err := store.ListWorkshopLibrarySnippets(r.Context())
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		items = filterSnippetsByKind(items, kindFilter)
		writeJSON(w, r, http.StatusOK, workshopSnippetListResponse{Items: items})
	})

	raw.HandleFunc("GET /workshop/library/snippets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		store, ok := resolveExistingLocalStore(w, r, localStore)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		snippet, err := store.GetWorkshopLibrarySnippet(r.Context(), id)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, snippet)
	})

	raw.HandleFunc("POST /workshop/library/snippets", func(w http.ResponseWriter, r *http.Request) {
		var req workshopSnippetCreateRequest
		if err := decodeWorkshopJSON(w, r, &req); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		name, err := domain.ValidateWorkshopSnippet(req.Name, req.Kind, req.Code)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		store, ok := resolveLocalStore(w, r, localStore)
		if !ok {
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		snippet := &domain.WorkshopSnippet{
			ID:        id,
			Name:      name,
			Kind:      req.Kind,
			Code:      req.Code,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := store.CreateWorkshopLibrarySnippet(r.Context(), snippet); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.snippet.created", workshopSnippetEvent{
			Scope:   domain.WorkshopScopeLibrary,
			Snippet: *snippet,
		})
		writeJSON(w, r, http.StatusOK, snippet)
	})

	raw.HandleFunc("PUT /workshop/library/snippets/{id}", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitToolWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		var req workshopSnippetUpdateRequest
		if err := decodeWorkshopJSON(w, r, &req); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if req.Name == nil && req.Kind == nil && req.Code == nil {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		store, ok := resolveExistingLocalStore(w, r, localStore)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		existing, err := store.GetWorkshopLibrarySnippet(r.Context(), id)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		updated := *existing
		if req.Name != nil {
			updated.Name = *req.Name
		}
		if req.Kind != nil {
			updated.Kind = *req.Kind
		}
		if req.Code != nil {
			updated.Code = *req.Code
		}
		name, err := domain.ValidateWorkshopSnippet(updated.Name, updated.Kind, updated.Code)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		updated.Name = name
		updated.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
		if err := store.UpdateWorkshopLibrarySnippet(r.Context(), &updated); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if existing.Kind == domain.WorkshopSnippetKindHook && updated.Kind != domain.WorkshopSnippetKindHook && projects != nil {
			if status, detached := projects.detachWorkshopHookIfSnippet(r.Context(), domain.WorkshopScopeLibrary, id); detached {
				events.publish("workshop.hook.detached", status)
			}
		}
		events.publish("workshop.snippet.updated", workshopSnippetEvent{
			Scope:   domain.WorkshopScopeLibrary,
			Snippet: updated,
		})
		writeJSON(w, r, http.StatusOK, updated)
	})

	raw.HandleFunc("DELETE /workshop/library/snippets/{id}", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitToolWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if !emptyRequestBody(r) {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		store, ok := resolveExistingLocalStore(w, r, localStore)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if projects != nil {
			if status, detached := projects.detachWorkshopHookIfSnippet(r.Context(), domain.WorkshopScopeLibrary, id); detached {
				events.publish("workshop.hook.detached", status)
			}
		}
		if err := store.DeleteWorkshopLibrarySnippet(r.Context(), id); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.snippet.deleted", workshopSnippetDeletedEvent{
			Scope: domain.WorkshopScopeLibrary,
			ID:    id,
		})
		writeJSON(w, r, http.StatusOK, workshopSnippetDeletedResponse{ID: id})
	})

	// Script execution and Run History.
	raw.HandleFunc("POST /workshop/run", func(w http.ResponseWriter, r *http.Request) {
		// Read the body before admission so a slow client cannot hold up a
		// project switch, while deferring decodeErr until after admission so a
		// stale X-Marasi-Project-Token still returns 409 project_changed first.
		var req workshopRunRequest
		decodeErr := decodeWorkshopJSON(w, r, &req)

		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()

		if decodeErr != nil {
			writeWorkshopError(w, r, decodeErr)
			return
		}

		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}

		resolved, err := resolveWorkshopRunInput(r.Context(), repo, localStore, req)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}

		runCtx, cancelRun := context.WithCancel(r.Context())
		defer cancelRun()
		if projects != nil && projects.executionContext != nil {
			stopExec := context.AfterFunc(projects.executionContext, cancelRun)
			defer stopExec()
		}

		tracker := activeRuns()
		if !tracker.register(resolved.id, cancelRun) {
			writeWorkshopError(w, r, errWorkshopRunExists)
			return
		}
		defer tracker.unregister(resolved.id)

		extService := resolveWorkshopProxyService(projects, proxy)
		var trackExec func() func()
		if projects != nil {
			trackExec = func() func() { return projects.gate.trackExtension("workshop") }
		}

		outcome := extensions.RunWorkshopScript(runCtx, extService, resolved.code, extensions.WorkshopScriptOptions{
			Timeout:        resolved.timeout,
			TrackExecution: trackExec,
		})

		runRecord := domain.WorkshopRun{
			ID:           resolved.id,
			SnippetID:    resolved.snippetID,
			SnippetName:  resolved.snippetName,
			Scope:        resolved.scope,
			CodeSnapshot: resolved.code,
			Status:       outcome.Status,
			DurationMS:   outcome.Duration.Milliseconds(),
			Result:       outcome.Result,
			Error:        outcome.Error,
			Logs:         outcome.Logs,
			StartedAt:    outcome.StartedAt,
		}
		if runRecord.Logs == nil {
			runRecord.Logs = []domain.WorkshopLogEntry{}
		}

		// Persist even when the caller cancelled or stopped the run so History records it.
		persistCtx := context.WithoutCancel(r.Context())
		if err := repo.InsertWorkshopRun(persistCtx, &runRecord, domain.MaxWorkshopRunHistory); err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.run.completed", workshopRunResponse{Run: runRecord})
		writeJSON(w, r, http.StatusOK, workshopRunResponse{Run: runRecord})
	})

	// Stop is unadmitted (just checking project token) so a running script or
	// waiting project switch never blocks stopping an active script run.
	raw.HandleFunc("POST /workshop/run/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if err := decodeOptionalEmptyJSONObject(r); err != nil {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		if !activeRuns().stop(id) {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		writeJSON(w, r, http.StatusOK, workshopRunStopResponse{
			ID:     id,
			Status: "stopping",
		})
	})

	projectRoutes.HandleFunc("GET /workshop/runs", func(w http.ResponseWriter, r *http.Request) {
		limit, err := parseWorkshopHistoryLimit(r, domain.MaxWorkshopRunHistory)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		items, err := repo.ListWorkshopRuns(r.Context(), limit)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, workshopRunListResponse{Items: items})
	})

	projectRoutes.HandleFunc("DELETE /workshop/runs", func(w http.ResponseWriter, r *http.Request) {
		if !emptyRequestBody(r) {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		deleted, err := repo.ClearWorkshopRuns(r.Context())
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, workshopClearedResponse{Deleted: deleted})
	})

	addWorkshopHookRoutes(projectRoutes, raw, projects, runID, proxy, events, localStore)
}

type resolvedWorkshopRun struct {
	id          uuid.UUID
	snippetID   *uuid.UUID
	snippetName string
	scope       domain.WorkshopScope
	code        string
	timeout     time.Duration
}

func resolveWorkshopRunInput(ctx context.Context, repo domain.WorkshopRepository, localStore *localStoreHandle, req workshopRunRequest) (resolvedWorkshopRun, error) {
	var runID uuid.UUID
	if strings.TrimSpace(req.ID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(req.ID))
		if err != nil {
			return resolvedWorkshopRun{}, fmt.Errorf("%w: invalid run id", errInvalidWorkshopRequest)
		}
		runID = parsed
	} else {
		var err error
		runID, err = uuid.NewV7()
		if err != nil {
			return resolvedWorkshopRun{}, fmt.Errorf("generating run id: %w", err)
		}
	}

	timeout := domain.DefaultWorkshopRunTimeout
	if req.TimeoutMS < 0 || time.Duration(req.TimeoutMS)*time.Millisecond > domain.MaxWorkshopRunTimeout {
		return resolvedWorkshopRun{}, fmt.Errorf("%w: timeout_ms must be between 0 and %d", errInvalidWorkshopRequest, int(domain.MaxWorkshopRunTimeout/time.Millisecond))
	}
	if req.TimeoutMS > 0 {
		timeout = time.Duration(req.TimeoutMS) * time.Millisecond
	}

	scope := req.Scope
	if scope == "" {
		scope = domain.WorkshopScopeProject
	}
	if !scope.Valid() {
		return resolvedWorkshopRun{}, fmt.Errorf("%w: scope must be project or library", errInvalidWorkshopRequest)
	}

	var snippetID *uuid.UUID
	var snippet *domain.WorkshopSnippet
	if strings.TrimSpace(req.SnippetID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(req.SnippetID))
		if err != nil {
			return resolvedWorkshopRun{}, fmt.Errorf("%w: invalid snippet_id", errInvalidWorkshopRequest)
		}
		snippetID = &parsed
		snippet, err = lookupWorkshopSnippet(ctx, repo, localStore, scope, parsed)
		if err != nil {
			return resolvedWorkshopRun{}, err
		}
		if snippet.Kind != domain.WorkshopSnippetKindScript {
			return resolvedWorkshopRun{}, fmt.Errorf("%w: snippet %s is a hook, not a script", errInvalidWorkshopRequest, snippet.ID)
		}
	}

	if req.Code == nil && snippet == nil {
		return resolvedWorkshopRun{}, fmt.Errorf("%w: either code or snippet_id is required", errInvalidWorkshopRequest)
	}

	code := ""
	if req.Code != nil {
		code = *req.Code
	} else if snippet != nil {
		code = snippet.Code
	}
	if len(code) > domain.MaxWorkshopSnippetCodeBytes {
		return resolvedWorkshopRun{}, fmt.Errorf("%w: code exceeds %d bytes", domain.ErrInvalidWorkshopSnippet, domain.MaxWorkshopSnippetCodeBytes)
	}

	snippetName := strings.TrimSpace(req.SnippetName)
	if snippetName == "" && snippet != nil {
		snippetName = snippet.Name
	}

	return resolvedWorkshopRun{
		id:          runID,
		snippetID:   snippetID,
		snippetName: snippetName,
		scope:       scope,
		code:        code,
		timeout:     timeout,
	}, nil
}

// lookupWorkshopSnippet reads snippet id from either the open project or the
// machine-local library, mapping absent local store or missing rows to
// domain.ErrWorkshopSnippetNotFound.
func lookupWorkshopSnippet(ctx context.Context, repo domain.WorkshopRepository, localStore *localStoreHandle, scope domain.WorkshopScope, id uuid.UUID) (*domain.WorkshopSnippet, error) {
	if scope == domain.WorkshopScopeLibrary {
		if localStore == nil {
			return nil, domain.ErrWorkshopSnippetNotFound
		}
		store, err := localStore.getIfExists(ctx)
		if err != nil {
			return nil, err
		}
		if store == nil {
			return nil, domain.ErrWorkshopSnippetNotFound
		}
		snippet, err := store.GetWorkshopLibrarySnippet(ctx, id)
		if errors.Is(err, localstore.ErrNotFound) {
			return nil, domain.ErrWorkshopSnippetNotFound
		}
		return snippet, err
	}
	return repo.GetWorkshopSnippet(ctx, id)
}

func resolveWorkshopRepo(proxy *marasi.Proxy) (domain.WorkshopRepository, error) {
	if proxy == nil {
		return nil, errNoOpenProject
	}
	return proxy.GetWorkshopRepo()
}

func resolveWorkshopProxyService(projects *ProjectLifecycle, proxy *marasi.Proxy) extensions.ProxyService {
	if projects != nil {
		if project := projects.openProject(); project != nil {
			return projects.openExtensionService(project)
		}
	}
	return proxy
}

func decodeWorkshopJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if err := decodeStrictBoundedJSON(w, r, workshopJSONMaxBytes, dst); err != nil {
		return errInvalidWorkshopRequest
	}
	return nil
}

func parseOptionalSnippetKindQuery(r *http.Request) (domain.WorkshopSnippetKind, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("kind"))
	if raw == "" {
		return "", nil
	}
	kind := domain.WorkshopSnippetKind(raw)
	if !kind.Valid() {
		return "", fmt.Errorf("%w: kind must be script or hook", errInvalidWorkshopRequest)
	}
	return kind, nil
}

func filterSnippetsByKind(items []domain.WorkshopSnippet, kind domain.WorkshopSnippetKind) []domain.WorkshopSnippet {
	if items == nil {
		return []domain.WorkshopSnippet{}
	}
	if kind == "" {
		return items
	}
	filtered := make([]domain.WorkshopSnippet, 0, len(items))
	for _, item := range items {
		if item.Kind == kind {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func parseWorkshopHistoryLimit(r *http.Request, maxLimit int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return maxLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxLimit {
		return 0, fmt.Errorf("%w: limit must be between 1 and %d", errInvalidWorkshopRequest, maxLimit)
	}
	return n, nil
}

func writeWorkshopError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrWorkshopSnippetNotFound),
		errors.Is(err, localstore.ErrNotFound),
		errors.Is(err, errNoOpenProject),
		errors.Is(err, errLocalStoreUnavailable):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, errWorkshopRunExists), errors.Is(err, domain.ErrWorkshopRunExists):
		writeRefusal(w, r, http.StatusConflict, "workshop_run_exists", err.Error())
	case errors.Is(err, domain.ErrInvalidWorkshopSnippet),
		errors.Is(err, errInvalidWorkshopRequest):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_workshop_request", err.Error())
	default:
		if _, ok := errors.AsType[*extensions.LuaError](err); ok {
			writeLuaRefusal(w, r, err)
			return
		}
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
