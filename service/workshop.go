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
	Name string                     `json:"name"`
	Kind domain.WorkshopSnippetKind `json:"kind"`
	Code string                     `json:"code"`
}

type workshopSnippetUpdateRequest struct {
	Name *string                     `json:"name"`
	Kind *domain.WorkshopSnippetKind `json:"kind"`
	Code *string                     `json:"code"`
}

type workshopSnippetEvent struct {
	Scope   domain.WorkshopScope   `json:"scope"`
	Snippet domain.WorkshopSnippet `json:"snippet"`
}

type workshopSnippetDeletedEvent struct {
	Scope domain.WorkshopScope `json:"scope"`
	ID    uuid.UUID            `json:"id"`
}

type workshopRunRequest struct {
	ID          string               `json:"id"`
	Code        *string              `json:"code"`
	SnippetID   string               `json:"snippet_id"`
	Scope       domain.WorkshopScope `json:"scope"`
	SnippetName string               `json:"snippet_name"`
	TimeoutMS   int                  `json:"timeout_ms"`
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
		writeJSON(w, r, http.StatusOK, struct {
			ID uuid.UUID `json:"id"`
		}{ID: id})
	})

	// Library snippets (unadmitted, marasi.db).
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
		writeJSON(w, r, http.StatusOK, struct {
			ID uuid.UUID `json:"id"`
		}{ID: id})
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
