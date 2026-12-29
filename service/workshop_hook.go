package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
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

type workshopSnippetRef struct {
	ID    *uuid.UUID
	Name  string
	Scope domain.WorkshopScope
}

func (r workshopSnippetRef) clone() workshopSnippetRef {
	out := r
	if r.ID != nil {
		id := *r.ID
		out.ID = &id
	}
	return out
}

type workshopHookAttachRequest struct {
	SnippetID   string               `json:"snippet_id,omitempty" jsonschema:"id of a saved snippet of kind hook, from workshop_snippet_list or workshop_library_snippet_list"`
	Scope       domain.WorkshopScope `json:"scope,omitempty" jsonschema:"where snippet_id is saved: project (the default) or library"`
	Code        *string              `json:"code,omitempty" jsonschema:"Lua source of the hook, at most 1 MiB; required without snippet_id, and runs instead of the saved code with it"`
	SnippetName string               `json:"snippet_name,omitempty" jsonschema:"label in the hook history for code sent without snippet_id"`
}

type workshopHookStatusResponse struct {
	Status      domain.WorkshopHookStatus   `json:"status"`
	SnippetID   *uuid.UUID                  `json:"snippet_id,omitempty"`
	SnippetName string                      `json:"snippet_name,omitempty"`
	Scope       domain.WorkshopScope        `json:"scope,omitempty"`
	CodeDigest  string                      `json:"code_digest,omitempty"`
	Code        string                      `json:"code,omitempty"`
	Hooks       []domain.ExtensionHook      `json:"hooks,omitempty"`
	Session     *domain.WorkshopHookSession `json:"session,omitempty"`
}

type workshopHookSessionListResponse struct {
	Items []domain.WorkshopHookSession `json:"items"`
}

type workshopHookLogEvent struct {
	SessionID   uuid.UUID                `json:"session_id"`
	SnippetID   *uuid.UUID               `json:"snippet_id,omitempty"`
	SnippetName string                   `json:"snippet_name"`
	Scope       domain.WorkshopScope     `json:"scope"`
	Time        time.Time                `json:"time"`
	Level       domain.WorkshopLogLevel  `json:"level"`
	Source      domain.WorkshopLogSource `json:"source"`
	Text        string                   `json:"text"`
}

type workshopLogRing struct {
	entries [domain.MaxWorkshopHookSessionLogs]domain.WorkshopLogEntry
	head    int
	count   int
}

func (r *workshopLogRing) add(entry domain.WorkshopLogEntry) {
	if r.count < domain.MaxWorkshopHookSessionLogs {
		r.entries[(r.head+r.count)%domain.MaxWorkshopHookSessionLogs] = entry
		r.count++
		return
	}
	r.entries[r.head] = entry
	r.head = (r.head + 1) % domain.MaxWorkshopHookSessionLogs
}

func (r *workshopLogRing) snapshot() []domain.WorkshopLogEntry {
	if r == nil || r.count == 0 {
		return []domain.WorkshopLogEntry{}
	}
	out := make([]domain.WorkshopLogEntry, r.count)
	for i := range r.count {
		out[i] = r.entries[(r.head+i)%domain.MaxWorkshopHookSessionLogs]
	}
	return out
}

// workshopHookState holds the open project's live Bench hook VM, trust/pending
// state, and active session counters + bounded log ring.
type workshopHookState struct {
	mu               sync.Mutex
	status           domain.WorkshopHookStatus
	ref              workshopSnippetRef
	codeDigest       string
	pendingCode      string
	hooks            []domain.ExtensionHook
	runtime          *extensions.Runtime
	session          *domain.WorkshopHookSession
	sessionLogs      *workshopLogRing
	sessionPersisted bool
}

func newDetachedWorkshopHookState() *workshopHookState {
	return &workshopHookState{
		status: domain.WorkshopHookStatusDetached,
	}
}

func (s *workshopHookState) statusSnapshot() workshopHookStatusResponse {
	if s == nil {
		return workshopHookStatusResponse{Status: domain.WorkshopHookStatusDetached}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusSnapshotLocked()
}

func (s *workshopHookState) statusSnapshotLocked() workshopHookStatusResponse {
	ref := s.ref.clone()
	resp := workshopHookStatusResponse{
		Status:      s.status,
		SnippetID:   ref.ID,
		SnippetName: ref.Name,
		Scope:       ref.Scope,
		CodeDigest:  s.codeDigest,
		Hooks:       slices.Clone(s.hooks),
	}
	if s.status == domain.WorkshopHookStatusUntrustedPending {
		resp.Code = s.pendingCode
	}
	if s.session != nil {
		copied := s.sessionSnapshotLocked()
		resp.Session = &copied
	}
	return resp
}

func (s *workshopHookState) sessionSnapshotLocked() domain.WorkshopHookSession {
	sess := *s.session
	if s.session.SnippetID != nil {
		id := *s.session.SnippetID
		sess.SnippetID = &id
	}
	if s.session.DetachedAt != nil {
		t := *s.session.DetachedAt
		sess.DetachedAt = &t
	}
	sess.Logs = s.sessionLogs.snapshot()
	return sess
}

func (s *workshopHookState) recordHookLog(sessionID uuid.UUID, entry domain.WorkshopLogEntry, publishLive func(uuid.UUID, string, any)) {
	s.mu.Lock()
	if s.session == nil || s.session.ID != sessionID {
		s.mu.Unlock()
		return
	}
	if s.sessionLogs == nil {
		s.sessionLogs = &workshopLogRing{}
	}
	s.sessionLogs.add(entry)
	ref := s.ref.clone()
	s.mu.Unlock()

	if publishLive != nil {
		publishLive(sessionID, "workshop.hook.log", workshopHookLogEvent{
			SessionID:   sessionID,
			SnippetID:   ref.ID,
			SnippetName: ref.Name,
			Scope:       ref.Scope,
			Time:        entry.Time,
			Level:       entry.Level,
			Source:      entry.Source,
			Text:        entry.Text,
		})
	}
}

func (s *workshopHookState) recordHookResult(sessionID uuid.UUID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil || s.session.ID != sessionID {
		return
	}
	s.session.Hits++
	if err != nil {
		s.session.Errors++
	}
}

// overlayActiveSession replaces the matching session in items with the latest
// live in-memory hits, errors, and logs while the Bench hook is still attached.
func (s *workshopHookState) overlayActiveSession(items []domain.WorkshopHookSession) []domain.WorkshopHookSession {
	if s == nil {
		return items
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil || !s.sessionPersisted {
		return items
	}
	live := s.sessionSnapshotLocked()
	for i := range items {
		if items[i].ID == live.ID {
			items[i] = live
			break
		}
	}
	return items
}

func (s *workshopHookState) markSessionsCleared() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.sessionPersisted = false
	s.mu.Unlock()
}

// detachAndCloseSession unloads any live Bench hook VM, closes the active
// session with detached_at, persists final counters and logs to repo, and
// returns the closed session snapshot (or nil if none was open).
func (s *workshopHookState) detachAndCloseSession(ctx context.Context, repo domain.WorkshopRepository) (*domain.WorkshopHookSession, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	rt := s.runtime
	s.runtime = nil
	s.mu.Unlock()

	if rt != nil {
		rt.UnloadVM()
	}

	s.mu.Lock()
	var closed *domain.WorkshopHookSession
	if s.session != nil && s.sessionPersisted {
		now := time.Now().UTC().Truncate(time.Millisecond)
		s.session.DetachedAt = &now
		copied := s.sessionSnapshotLocked()
		closed = &copied
		s.sessionPersisted = false
	}
	s.status = domain.WorkshopHookStatusDetached
	s.hooks = nil
	s.pendingCode = ""
	s.mu.Unlock()

	if closed != nil && repo != nil {
		if err := repo.UpdateWorkshopHookSession(ctx, closed); err != nil {
			return closed, err
		}
	}
	return closed, nil
}

// closeForProjectTeardown unloads any live Bench hook VM and flushes the final
// session counters and logs with detached_at before the project repository closes.
// It preserves active_hook and local trust markers so trusted projects auto-reattach on reopen.
func (s *workshopHookState) closeForProjectTeardown(ctx context.Context, repo domain.WorkshopRepository) {
	_, _ = s.detachAndCloseSession(ctx, repo)
}

type workshopHookStatusInput struct {
	optionalProjectToken
}

type workshopHookAttachInput struct {
	workshopHookAttachRequest
	requiredProjectToken
}

type workshopHookDetachInput struct {
	requiredProjectToken
}

type workshopHistoryHooksInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"sessions to return, newest first: 1 to 50, all by default"`
	optionalProjectToken
}

var _ = typeSchema[domain.WorkshopHookStatus](&jsonschema.Schema{Type: "string", Enum: []any{
	string(domain.WorkshopHookStatusAttached), string(domain.WorkshopHookStatusDetached), string(domain.WorkshopHookStatusUntrustedPending),
}})

var _ = declareTool(routeTool[workshopHookStatusInput, workshopHookStatusResponse](toolSpec{
	name:   "workshop_hook_status",
	route:  "GET /workshop/hook",
	effect: toolReads,
	description: `Bench hook status: whether a Lua hook is attached to the open project's live traffic, with its hits, errors and logs in session. ` +
		`untrusted_pending means the project came with a hook from another machine. None of its Lua has run, and code holds its source: show that to the user, and attach it only if they ask you to.`,
}))

var _ = declareTool(routeTool[workshopHookAttachInput, workshopHookStatusResponse](toolSpec{
	name:   "workshop_hook_attach",
	route:  "POST /workshop/hook/attach",
	effect: toolDestroys,
	description: `Attach a Bench hook: Lua that reads, changes or drops live proxied traffic as it passes. ` +
		`The code must return a table with any of the functions request, response, ws_message and stream_message, for example ` +
		`return { request = function(req) req:headers():set("X-Test", "1") end }. ` +
		`There is one hook at a time, so this replaces the attached one, unless the new code does not compile. ` +
		`It affects all of the user's traffic and stays after you disconnect, so call workshop_hook_detach when you are done. ` +
		`A hook attached by snippet_id is trusted and attaches again when the project opens; one sent as code is not.`,
}))

var _ = declareTool(routeTool[workshopHookDetachInput, workshopHookStatusResponse](toolSpec{
	name:   "workshop_hook_detach",
	route:  "POST /workshop/hook/detach",
	effect: toolDestroys,
	description: `Detach the Bench hook from live traffic, and stop it from attaching again when the project opens. ` +
		`The result's session holds its final hits, errors and logs, and is missing when no hook was attached. The saved snippet stays.`,
}))

var _ = declareTool(routeTool[workshopHistoryHooksInput, workshopHookSessionListResponse](toolSpec{
	name:   "workshop_history_hooks",
	route:  "GET /workshop/hook/sessions",
	effect: toolReads,
	description: `List past Bench hook sessions in the open project, newest first: when each hook was attached and detached, its hits and errors, and up to 500 log lines. ` +
		`detached_at is null for the hook that is still attached. It holds the 50 newest sessions.`,
}))

var _ = declareTool(routeTool[workshopClearInput, workshopClearedResponse](toolSpec{
	name:   "workshop_history_hooks_clear",
	route:  "DELETE /workshop/hook/sessions",
	effect: toolDestroys,
	description: `Clear the Bench hook history: delete every past hook session of the open project, with its logs. It cannot be undone. ` +
		`An attached hook keeps running, but its current session is not kept in the history.`,
}))

func addWorkshopHookRoutes(projectRoutes routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster, localStore *localStoreHandle) {
	projectRoutes.HandleFunc("GET /workshop/hook", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeJSON(w, r, http.StatusOK, workshopHookStatusResponse{Status: domain.WorkshopHookStatusDetached})
			return
		}
		project := projects.openProject()
		if project == nil || project.workshopHook == nil {
			writeJSON(w, r, http.StatusOK, workshopHookStatusResponse{Status: domain.WorkshopHookStatusDetached})
			return
		}
		writeJSON(w, r, http.StatusOK, project.workshopHook.statusSnapshot())
	})

	raw.HandleFunc("POST /workshop/hook/attach", func(w http.ResponseWriter, r *http.Request) {
		var req workshopHookAttachRequest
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
		if projects == nil {
			writeWorkshopError(w, r, errNoOpenProject)
			return
		}
		status, err := projects.attachWorkshopHook(r.Context(), req, localStore)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.hook.attached", status)
		writeJSON(w, r, http.StatusOK, status)
	})

	raw.HandleFunc("POST /workshop/hook/detach", func(w http.ResponseWriter, r *http.Request) {
		decodeErr := decodeOptionalEmptyJSONObject(r)
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()

		if decodeErr != nil {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		if projects == nil {
			writeWorkshopError(w, r, errNoOpenProject)
			return
		}
		status, err := projects.detachWorkshopHook(r.Context(), localStore)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		events.publish("workshop.hook.detached", status)
		writeJSON(w, r, http.StatusOK, status)
	})

	projectRoutes.HandleFunc("GET /workshop/hook/sessions", func(w http.ResponseWriter, r *http.Request) {
		limit, err := parseWorkshopHistoryLimit(r, domain.MaxWorkshopHookSessions)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		items, err := repo.ListWorkshopHookSessions(r.Context(), limit)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if projects != nil {
			if project := projects.openProject(); project != nil && project.workshopHook != nil {
				items = project.workshopHook.overlayActiveSession(items)
			}
		}
		writeJSON(w, r, http.StatusOK, workshopHookSessionListResponse{Items: items})
	})

	projectRoutes.HandleFunc("DELETE /workshop/hook/sessions", func(w http.ResponseWriter, r *http.Request) {
		if !emptyRequestBody(r) {
			writeWorkshopError(w, r, errInvalidWorkshopRequest)
			return
		}
		repo, err := resolveWorkshopRepo(proxy)
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		deleted, err := repo.ClearWorkshopHookSessions(r.Context())
		if err != nil {
			writeWorkshopError(w, r, err)
			return
		}
		if projects != nil {
			if project := projects.openProject(); project != nil && project.workshopHook != nil {
				project.workshopHook.markSessionsCleared()
			}
		}
		writeJSON(w, r, http.StatusOK, workshopClearedResponse{Deleted: deleted})
	})
}

// prepareWorkshopHook evaluates any persisted active project hook or
// machine-local library hook on project open. Untrusted active project hooks
// execute zero Lua and return status = untrusted_pending.
func (lifecycle *ProjectLifecycle) prepareWorkshopHook(
	ctx context.Context,
	projectPath string,
	projectID uuid.UUID,
	repo marasi.RepositoryProvider,
	extService stagedExtensionService,
	store *localstore.Store,
) (*workshopHookState, error) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := repo.CloseOpenWorkshopHookSessions(ctx, now); err != nil {
		return nil, fmt.Errorf("closing stale workshop hook sessions: %w", err)
	}

	activeProjectSnippet, err := repo.GetActiveWorkshopHookSnippet(ctx)
	if err != nil {
		return nil, fmt.Errorf("checking active workshop hook snippet: %w", err)
	}
	if activeProjectSnippet != nil {
		digest := domain.WorkshopHookCodeDigest(activeProjectSnippet.Code)
		trusted := false
		if store != nil {
			trusted, err = store.IsProjectWorkshopHookTrusted(ctx, projectPath, projectID.String(), activeProjectSnippet.ID.String(), digest)
			if err != nil {
				return nil, fmt.Errorf("checking workshop hook trust: %w", err)
			}
		}
		snippetID := activeProjectSnippet.ID
		ref := workshopSnippetRef{
			ID:    &snippetID,
			Name:  activeProjectSnippet.Name,
			Scope: domain.WorkshopScopeProject,
		}
		if !trusted {
			return &workshopHookState{
				status:      domain.WorkshopHookStatusUntrustedPending,
				ref:         ref,
				codeDigest:  digest,
				pendingCode: activeProjectSnippet.Code,
			}, nil
		}
		state, attachErr := lifecycle.mountWorkshopHookState(ctx, repo, extService, ref, activeProjectSnippet.Code)
		if attachErr != nil {
			lifecycle.logError("Failed to auto-reattach trusted project Bench hook", projectPath, attachErr)
			return newDetachedWorkshopHookState(), nil
		}
		return state, nil
	}

	if store == nil {
		return newDetachedWorkshopHookState(), nil
	}
	libID, hasLibHook, err := store.GetActiveLibraryWorkshopHook(ctx, projectPath, projectID.String())
	if err != nil {
		return nil, fmt.Errorf("checking active library workshop hook: %w", err)
	}
	if !hasLibHook {
		return newDetachedWorkshopHookState(), nil
	}
	libSnippet, err := store.GetWorkshopLibrarySnippet(ctx, libID)
	if errors.Is(err, localstore.ErrNotFound) || (err == nil && libSnippet.Kind != domain.WorkshopSnippetKindHook) {
		_ = store.ClearActiveLibraryWorkshopHook(ctx, projectPath, projectID.String())
		return newDetachedWorkshopHookState(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading active library workshop hook %s: %w", libID, err)
	}
	snippetID := libSnippet.ID
	ref := workshopSnippetRef{
		ID:    &snippetID,
		Name:  libSnippet.Name,
		Scope: domain.WorkshopScopeLibrary,
	}
	state, attachErr := lifecycle.mountWorkshopHookState(ctx, repo, extService, ref, libSnippet.Code)
	if attachErr != nil {
		lifecycle.logError("Failed to auto-reattach library Bench hook", projectPath, attachErr)
		return newDetachedWorkshopHookState(), nil
	}
	return state, nil
}

// buildWorkshopHookState compiles code into a fresh Hook VM and builds an
// unpersisted workshopHookState (not yet inserted into workshop_hook_sessions).
func (lifecycle *ProjectLifecycle) buildWorkshopHookState(
	ctx context.Context,
	extService extensions.ProxyService,
	ref workshopSnippetRef,
	code string,
) (*workshopHookState, error) {
	sessionID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("generating workshop hook session id: %w", err)
	}
	hookID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("generating workshop hook runtime id: %w", err)
	}

	state := newDetachedWorkshopHookState()
	rt, hooks, err := extensions.NewWorkshopHookRuntime(ctx, extService, code, extensions.WorkshopHookOptions{
		ID:            hookID,
		ParentContext: lifecycle.executionContext,
		TrackExecution: func() func() {
			return lifecycle.gate.trackExtension("workshop")
		},
		OnLog: func(entry extensions.ExtensionLog) error {
			state.recordHookLog(sessionID, domain.WorkshopLogEntry{
				Time:   entry.Time,
				Level:  domain.WorkshopLogLevel(entry.Level),
				Source: domain.WorkshopLogSource(entry.Source),
				Text:   entry.Text,
			}, lifecycle.publishLiveEvent)
			return nil
		},
		OnHookResult: func(_ domain.ExtensionHook, hookErr error) {
			state.recordHookResult(sessionID, hookErr)
		},
		HooksBudget: lifecycle.workshopHooksBudget,
	})
	if err != nil {
		return nil, err
	}

	clonedRef := ref.clone()
	state.status = domain.WorkshopHookStatusAttached
	state.ref = clonedRef
	state.codeDigest = domain.WorkshopHookCodeDigest(code)
	state.hooks = hooks
	state.runtime = rt
	state.session = &domain.WorkshopHookSession{
		ID:          sessionID,
		SnippetID:   clonedRef.ID,
		SnippetName: clonedRef.Name,
		Scope:       clonedRef.Scope,
		AttachedAt:  time.Now().UTC().Truncate(time.Millisecond),
		Logs:        []domain.WorkshopLogEntry{},
	}
	state.sessionLogs = &workshopLogRing{}
	return state, nil
}

func (lifecycle *ProjectLifecycle) mountWorkshopHookState(
	ctx context.Context,
	repo domain.WorkshopRepository,
	extService extensions.ProxyService,
	ref workshopSnippetRef,
	code string,
) (*workshopHookState, error) {
	state, err := lifecycle.buildWorkshopHookState(ctx, extService, ref, code)
	if err != nil {
		return nil, err
	}
	if err := repo.InsertWorkshopHookSession(ctx, state.session, domain.MaxWorkshopHookSessions); err != nil {
		state.runtime.UnloadVM()
		return nil, err
	}
	state.sessionPersisted = true
	return state, nil
}

func (lifecycle *ProjectLifecycle) attachWorkshopHook(ctx context.Context, req workshopHookAttachRequest, localStore *localStoreHandle) (workshopHookStatusResponse, error) {
	project := lifecycle.openProject()
	if project == nil {
		return workshopHookStatusResponse{}, errNoOpenProject
	}
	project.workshopMu.Lock()
	defer project.workshopMu.Unlock()

	repo := project.resources.Repository
	scope := req.Scope
	if scope == "" {
		scope = domain.WorkshopScopeProject
	}
	if !scope.Valid() {
		return workshopHookStatusResponse{}, fmt.Errorf("%w: scope must be project or library", errInvalidWorkshopRequest)
	}

	var (
		ref                workshopSnippetRef
		code               string
		persistAutoAttach  bool
		attachProjectScope bool
	)
	ref.Scope = scope

	if strings.TrimSpace(req.SnippetID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(req.SnippetID))
		if err != nil {
			return workshopHookStatusResponse{}, fmt.Errorf("%w: invalid snippet_id", errInvalidWorkshopRequest)
		}
		snippet, err := lookupWorkshopSnippet(ctx, repo, localStore, scope, parsed)
		if err != nil {
			return workshopHookStatusResponse{}, err
		}
		if snippet.Kind != domain.WorkshopSnippetKindHook {
			return workshopHookStatusResponse{}, fmt.Errorf("%w: snippet %s is a script, not a hook", errInvalidWorkshopRequest, snippet.ID)
		}
		ref.ID = &parsed
		ref.Name = snippet.Name
		if req.Code == nil {
			code = snippet.Code
			persistAutoAttach = true
			attachProjectScope = scope == domain.WorkshopScopeProject
		} else {
			code = *req.Code
			if code == snippet.Code {
				persistAutoAttach = true
				attachProjectScope = scope == domain.WorkshopScopeProject
			}
		}
	} else if req.Code != nil {
		code = *req.Code
		ref.Name = strings.TrimSpace(req.SnippetName)
		if ref.Name == "" {
			ref.Name = "inline"
		}
	} else {
		return workshopHookStatusResponse{}, fmt.Errorf("%w: either snippet_id or code is required", errInvalidWorkshopRequest)
	}

	if len(code) > domain.MaxWorkshopSnippetCodeBytes {
		return workshopHookStatusResponse{}, fmt.Errorf("%w: code exceeds %d bytes", domain.ErrInvalidWorkshopSnippet, domain.MaxWorkshopSnippetCodeBytes)
	}

	// Build and validate the new Hook VM BEFORE detaching any previous hook so
	// a compile error leaves the currently running Bench hook untouched.
	nextState, err := lifecycle.buildWorkshopHookState(ctx, lifecycle.openExtensionService(project), ref, code)
	if err != nil {
		return workshopHookStatusResponse{}, err
	}

	// Record local trust / active-reattach state before swapping the live VM.
	if persistAutoAttach {
		if attachProjectScope {
			if localStore != nil {
				store, err := localStore.get(ctx)
				if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
					nextState.runtime.UnloadVM()
					return workshopHookStatusResponse{}, err
				}
				if store != nil {
					if err := store.TrustProjectWorkshopHook(ctx, project.path, project.projectID.String(), ref.ID.String(), nextState.codeDigest); err != nil {
						nextState.runtime.UnloadVM()
						return workshopHookStatusResponse{}, err
					}
				}
			}
			if err := repo.SetActiveWorkshopHookSnippet(ctx, ref.ID); err != nil {
				nextState.runtime.UnloadVM()
				return workshopHookStatusResponse{}, err
			}
		} else {
			if err := repo.SetActiveWorkshopHookSnippet(ctx, nil); err != nil {
				nextState.runtime.UnloadVM()
				return workshopHookStatusResponse{}, err
			}
			if localStore != nil {
				store, err := localStore.get(ctx)
				if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
					nextState.runtime.UnloadVM()
					return workshopHookStatusResponse{}, err
				}
				if store != nil {
					if err := store.SetActiveLibraryWorkshopHook(ctx, project.path, project.projectID.String(), *ref.ID); err != nil {
						nextState.runtime.UnloadVM()
						return workshopHookStatusResponse{}, err
					}
				}
			}
		}
	} else {
		// Ephemeral inline attach does not leave stale auto-reattach markers.
		if err := repo.SetActiveWorkshopHookSnippet(ctx, nil); err != nil {
			nextState.runtime.UnloadVM()
			return workshopHookStatusResponse{}, err
		}
		if localStore != nil {
			if store, err := localStore.getIfExists(ctx); err == nil && store != nil {
				_ = store.ClearActiveLibraryWorkshopHook(ctx, project.path, project.projectID.String())
			}
		}
	}

	// Tear down previous active hook and close its session cleanly.
	if project.workshopHook != nil {
		lifecycle.proxy.SetWorkshopHookRuntime(nil)
		project.workshopHook.closeForProjectTeardown(ctx, repo)
	}

	if err := repo.InsertWorkshopHookSession(ctx, nextState.session, domain.MaxWorkshopHookSessions); err != nil {
		nextState.runtime.UnloadVM()
		return workshopHookStatusResponse{}, err
	}
	nextState.sessionPersisted = true

	project.workshopHook = nextState
	project.resources.WorkshopHook = nextState.runtime
	lifecycle.proxy.SetWorkshopHookRuntime(nextState.runtime)

	return nextState.statusSnapshot(), nil
}

func (lifecycle *ProjectLifecycle) detachWorkshopHook(ctx context.Context, localStore *localStoreHandle) (workshopHookStatusResponse, error) {
	project := lifecycle.openProject()
	if project == nil {
		return workshopHookStatusResponse{}, errNoOpenProject
	}
	project.workshopMu.Lock()
	defer project.workshopMu.Unlock()

	return lifecycle.detachWorkshopHookLocked(ctx, project, localStore)
}

func (lifecycle *ProjectLifecycle) detachWorkshopHookLocked(ctx context.Context, project *openProject, localStore *localStoreHandle) (workshopHookStatusResponse, error) {
	repo := project.resources.Repository
	if err := repo.SetActiveWorkshopHookSnippet(ctx, nil); err != nil {
		return workshopHookStatusResponse{}, err
	}
	if localStore != nil {
		if store, err := localStore.getIfExists(ctx); err == nil && store != nil {
			if err := store.ClearActiveLibraryWorkshopHook(ctx, project.path, project.projectID.String()); err != nil {
				return workshopHookStatusResponse{}, err
			}
		} else if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
			return workshopHookStatusResponse{}, err
		}
	}

	lifecycle.proxy.SetWorkshopHookRuntime(nil)
	project.resources.WorkshopHook = nil

	closedSession, err := project.workshopHook.detachAndCloseSession(ctx, repo)
	if err != nil {
		return workshopHookStatusResponse{}, err
	}

	project.workshopHook = newDetachedWorkshopHookState()
	return workshopHookStatusResponse{
		Status:  domain.WorkshopHookStatusDetached,
		Session: closedSession,
	}, nil
}

// detachWorkshopHookIfSnippet detaches the open project's Bench hook if it
// currently references (scope, snippetID), returning the detached status and true.
func (lifecycle *ProjectLifecycle) detachWorkshopHookIfSnippet(ctx context.Context, scope domain.WorkshopScope, snippetID uuid.UUID) (workshopHookStatusResponse, bool) {
	project := lifecycle.openProject()
	if project == nil {
		return workshopHookStatusResponse{}, false
	}
	project.workshopMu.Lock()
	defer project.workshopMu.Unlock()

	if project.workshopHook == nil {
		return workshopHookStatusResponse{}, false
	}
	snap := project.workshopHook.statusSnapshot()
	if snap.Status == domain.WorkshopHookStatusDetached || snap.Scope != scope || snap.SnippetID == nil || *snap.SnippetID != snippetID {
		return workshopHookStatusResponse{}, false
	}
	status, err := lifecycle.detachWorkshopHookLocked(ctx, project, lifecycle.localStore)
	if err != nil {
		return workshopHookStatusResponse{}, false
	}
	return status, true
}
