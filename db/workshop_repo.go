package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.WorkshopRepository = (*Repository)(nil)

type dbWorkshopSnippet struct {
	ID         uuid.UUID `db:"id"`
	Name       string    `db:"name"`
	Kind       string    `db:"kind"`
	Code       string    `db:"code"`
	ActiveHook bool      `db:"active_hook"`
	CreatedAt  time.Time `db:"created_at"`
	UpdatedAt  time.Time `db:"updated_at"`
}

func (r dbWorkshopSnippet) toDomain() domain.WorkshopSnippet {
	return domain.WorkshopSnippet{
		ID:         r.ID,
		Name:       r.Name,
		Kind:       domain.WorkshopSnippetKind(r.Kind),
		Code:       r.Code,
		ActiveHook: r.ActiveHook,
		CreatedAt:  r.CreatedAt.UTC(),
		UpdatedAt:  r.UpdatedAt.UTC(),
	}
}

type dbWorkshopRun struct {
	ID           uuid.UUID      `db:"id"`
	SnippetID    sql.NullString `db:"snippet_id"`
	SnippetName  string         `db:"snippet_name"`
	Scope        string         `db:"scope"`
	CodeSnapshot string         `db:"code_snapshot"`
	Status       string         `db:"status"`
	DurationMS   int64          `db:"duration_ms"`
	ResultJSON   string         `db:"result_json"`
	Error        string         `db:"error"`
	LogsJSON     string         `db:"logs_json"`
	StartedAt    time.Time      `db:"started_at"`
}

func (r dbWorkshopRun) toDomain() (domain.WorkshopRun, error) {
	var snippetID *uuid.UUID
	if r.SnippetID.Valid && r.SnippetID.String != "" {
		parsed, err := uuid.Parse(r.SnippetID.String)
		if err != nil {
			return domain.WorkshopRun{}, fmt.Errorf("parsing workshop run snippet id: %w", err)
		}
		snippetID = &parsed
	}
	var result any
	if r.ResultJSON != "" {
		if err := json.Unmarshal([]byte(r.ResultJSON), &result); err != nil {
			return domain.WorkshopRun{}, fmt.Errorf("decoding workshop run result: %w", err)
		}
	}
	logs := []domain.WorkshopLogEntry{}
	if r.LogsJSON != "" {
		if err := json.Unmarshal([]byte(r.LogsJSON), &logs); err != nil {
			return domain.WorkshopRun{}, fmt.Errorf("decoding workshop run logs: %w", err)
		}
		if logs == nil {
			logs = []domain.WorkshopLogEntry{}
		}
	}
	return domain.WorkshopRun{
		ID:           r.ID,
		SnippetID:    snippetID,
		SnippetName:  r.SnippetName,
		Scope:        domain.WorkshopScope(r.Scope),
		CodeSnapshot: r.CodeSnapshot,
		Status:       domain.WorkshopRunStatus(r.Status),
		DurationMS:   r.DurationMS,
		Result:       result,
		Error:        r.Error,
		Logs:         logs,
		StartedAt:    r.StartedAt.UTC(),
	}, nil
}

type dbWorkshopHookSession struct {
	ID          uuid.UUID      `db:"id"`
	SnippetID   sql.NullString `db:"snippet_id"`
	SnippetName string         `db:"snippet_name"`
	Scope       string         `db:"scope"`
	AttachedAt  time.Time      `db:"attached_at"`
	DetachedAt  sql.NullTime   `db:"detached_at"`
	Hits        int64          `db:"hits"`
	Errors      int64          `db:"errors"`
	LogsJSON    string         `db:"logs_json"`
}

func (r dbWorkshopHookSession) toDomain() (domain.WorkshopHookSession, error) {
	var snippetID *uuid.UUID
	if r.SnippetID.Valid && r.SnippetID.String != "" {
		parsed, err := uuid.Parse(r.SnippetID.String)
		if err != nil {
			return domain.WorkshopHookSession{}, fmt.Errorf("parsing workshop hook session snippet id: %w", err)
		}
		snippetID = &parsed
	}
	var detachedAt *time.Time
	if r.DetachedAt.Valid {
		t := r.DetachedAt.Time.UTC()
		detachedAt = &t
	}
	logs := []domain.WorkshopLogEntry{}
	if r.LogsJSON != "" {
		if err := json.Unmarshal([]byte(r.LogsJSON), &logs); err != nil {
			return domain.WorkshopHookSession{}, fmt.Errorf("decoding workshop hook session logs: %w", err)
		}
		if logs == nil {
			logs = []domain.WorkshopLogEntry{}
		}
	}
	return domain.WorkshopHookSession{
		ID:          r.ID,
		SnippetID:   snippetID,
		SnippetName: r.SnippetName,
		Scope:       domain.WorkshopScope(r.Scope),
		AttachedAt:  r.AttachedAt.UTC(),
		DetachedAt:  detachedAt,
		Hits:        r.Hits,
		Errors:      r.Errors,
		Logs:        logs,
	}, nil
}

// ListWorkshopSnippets returns all project Bench snippets ordered newest-updated first.
func (repo *Repository) ListWorkshopSnippets(ctx context.Context) ([]domain.WorkshopSnippet, error) {
	var rows []dbWorkshopSnippet
	if err := repo.reader.SelectContext(ctx, &rows, `
		SELECT id, name, kind, code, active_hook, created_at, updated_at
		FROM workshop_snippets
		ORDER BY updated_at DESC, id DESC
	`); err != nil {
		return nil, fmt.Errorf("listing workshop snippets: %w", err)
	}
	items := make([]domain.WorkshopSnippet, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.toDomain())
	}
	return items, nil
}

// GetWorkshopSnippet returns one project Bench snippet by ID, or domain.ErrWorkshopSnippetNotFound.
func (repo *Repository) GetWorkshopSnippet(ctx context.Context, id uuid.UUID) (*domain.WorkshopSnippet, error) {
	var row dbWorkshopSnippet
	err := repo.reader.GetContext(ctx, &row, `
		SELECT id, name, kind, code, active_hook, created_at, updated_at
		FROM workshop_snippets
		WHERE id = ?
	`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrWorkshopSnippetNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading workshop snippet %s: %w", id, err)
	}
	item := row.toDomain()
	return &item, nil
}

// CreateWorkshopSnippet inserts a new project Bench snippet.
func (repo *Repository) CreateWorkshopSnippet(ctx context.Context, snippet *domain.WorkshopSnippet) error {
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workshop_snippets (id, name, kind, code, active_hook, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, snippet.ID, snippet.Name, string(snippet.Kind), snippet.Code, snippet.ActiveHook, snippet.CreatedAt.UTC(), snippet.UpdatedAt.UTC()); err != nil {
			return fmt.Errorf("creating workshop snippet: %w", err)
		}
		return nil
	})
}

// UpdateWorkshopSnippet updates name, kind, code, and updated_at on an existing project Bench snippet.
func (repo *Repository) UpdateWorkshopSnippet(ctx context.Context, snippet *domain.WorkshopSnippet) error {
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE workshop_snippets
			SET name = ?, kind = ?, code = ?, updated_at = ?
			WHERE id = ?
		`, snippet.Name, string(snippet.Kind), snippet.Code, snippet.UpdatedAt.UTC(), snippet.ID)
		if err != nil {
			return fmt.Errorf("updating workshop snippet %s: %w", snippet.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking updated workshop snippet %s: %w", snippet.ID, err)
		}
		if affected == 0 {
			return domain.ErrWorkshopSnippetNotFound
		}
		return nil
	})
}

// DeleteWorkshopSnippet removes a project Bench snippet by ID.
func (repo *Repository) DeleteWorkshopSnippet(ctx context.Context, id uuid.UUID) error {
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM workshop_snippets WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("deleting workshop snippet %s: %w", id, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking deleted workshop snippet %s: %w", id, err)
		}
		if affected == 0 {
			return domain.ErrWorkshopSnippetNotFound
		}
		return nil
	})
}

// GetActiveWorkshopHookSnippet returns the project hook snippet marked active_hook = 1, or nil when none is marked.
func (repo *Repository) GetActiveWorkshopHookSnippet(ctx context.Context) (*domain.WorkshopSnippet, error) {
	var row dbWorkshopSnippet
	err := repo.reader.GetContext(ctx, &row, `
		SELECT id, name, kind, code, active_hook, created_at, updated_at
		FROM workshop_snippets
		WHERE active_hook = 1 AND kind = 'hook'
		LIMIT 1
	`)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading active workshop hook snippet: %w", err)
	}
	item := row.toDomain()
	return &item, nil
}

// SetActiveWorkshopHookSnippet clears active_hook on all project snippets and,
// when id is non-nil, marks that snippet active_hook = 1 in one transaction.
func (repo *Repository) SetActiveWorkshopHookSnippet(ctx context.Context, id *uuid.UUID) error {
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE workshop_snippets SET active_hook = 0 WHERE active_hook = 1`); err != nil {
			return fmt.Errorf("clearing active workshop hook marker: %w", err)
		}
		if id == nil {
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE workshop_snippets SET active_hook = 1 WHERE id = ?`, *id)
		if err != nil {
			return fmt.Errorf("setting active workshop hook marker %s: %w", *id, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking active workshop hook marker %s: %w", *id, err)
		}
		if affected == 0 {
			return domain.ErrWorkshopSnippetNotFound
		}
		return nil
	})
}

// InsertWorkshopRun persists run and prunes older rows past maxKeep newest rows in one transaction.
func (repo *Repository) InsertWorkshopRun(ctx context.Context, run *domain.WorkshopRun, maxKeep int) error {
	resultBytes, err := json.Marshal(run.Result)
	if err != nil {
		return fmt.Errorf("encoding workshop run result: %w", err)
	}
	logs := run.Logs
	if logs == nil {
		logs = []domain.WorkshopLogEntry{}
	}
	logsBytes, err := json.Marshal(logs)
	if err != nil {
		return fmt.Errorf("encoding workshop run logs: %w", err)
	}
	var snippetID sql.NullString
	if run.SnippetID != nil {
		snippetID = sql.NullString{String: run.SnippetID.String(), Valid: true}
	}
	scope := run.Scope
	if scope == "" {
		scope = domain.WorkshopScopeProject
	}
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workshop_runs (
				id, snippet_id, snippet_name, scope, code_snapshot,
				status, duration_ms, result_json, error, logs_json, started_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, run.ID, snippetID, run.SnippetName, string(scope), run.CodeSnapshot,
			string(run.Status), run.DurationMS, string(resultBytes), run.Error, string(logsBytes), run.StartedAt.UTC()); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: workshop_runs.id") {
				return domain.ErrWorkshopRunExists
			}
			return fmt.Errorf("inserting workshop run: %w", err)
		}
		if maxKeep > 0 {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM workshop_runs
				WHERE id NOT IN (
					SELECT id FROM workshop_runs
					ORDER BY started_at DESC, id DESC
					LIMIT ?
				)
			`, maxKeep); err != nil {
				return fmt.Errorf("pruning workshop runs: %w", err)
			}
		}
		return nil
	})
}

// ListWorkshopRuns returns up to limit persisted runs ordered newest first.
func (repo *Repository) ListWorkshopRuns(ctx context.Context, limit int) ([]domain.WorkshopRun, error) {
	if limit <= 0 || limit > domain.MaxWorkshopRunHistory {
		limit = domain.MaxWorkshopRunHistory
	}
	var rows []dbWorkshopRun
	if err := repo.reader.SelectContext(ctx, &rows, `
		SELECT id, snippet_id, snippet_name, scope, code_snapshot,
		       status, duration_ms, result_json, error, logs_json, started_at
		FROM workshop_runs
		ORDER BY started_at DESC, id DESC
		LIMIT ?
	`, limit); err != nil {
		return nil, fmt.Errorf("listing workshop runs: %w", err)
	}
	items := make([]domain.WorkshopRun, 0, len(rows))
	for _, row := range rows {
		item, err := row.toDomain()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// ClearWorkshopRuns deletes all persisted Bench script runs in the project.
func (repo *Repository) ClearWorkshopRuns(ctx context.Context) (int64, error) {
	var deleted int64
	err := repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM workshop_runs`)
		if err != nil {
			return fmt.Errorf("clearing workshop runs: %w", err)
		}
		deleted, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting cleared workshop runs: %w", err)
		}
		return nil
	})
	return deleted, err
}

// InsertWorkshopHookSession inserts session and prunes older rows past maxKeep newest rows in one transaction.
func (repo *Repository) InsertWorkshopHookSession(ctx context.Context, session *domain.WorkshopHookSession, maxKeep int) error {
	logs := session.Logs
	if logs == nil {
		logs = []domain.WorkshopLogEntry{}
	}
	logsBytes, err := json.Marshal(logs)
	if err != nil {
		return fmt.Errorf("encoding workshop hook session logs: %w", err)
	}
	var snippetID sql.NullString
	if session.SnippetID != nil {
		snippetID = sql.NullString{String: session.SnippetID.String(), Valid: true}
	}
	var detachedAt sql.NullTime
	if session.DetachedAt != nil {
		detachedAt = sql.NullTime{Time: session.DetachedAt.UTC(), Valid: true}
	}
	scope := session.Scope
	if scope == "" {
		scope = domain.WorkshopScopeProject
	}
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workshop_hook_sessions (
				id, snippet_id, snippet_name, scope, attached_at, detached_at, hits, errors, logs_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, session.ID, snippetID, session.SnippetName, string(scope),
			session.AttachedAt.UTC(), detachedAt, session.Hits, session.Errors, string(logsBytes)); err != nil {
			return fmt.Errorf("inserting workshop hook session: %w", err)
		}
		if maxKeep > 0 {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM workshop_hook_sessions
				WHERE id NOT IN (
					SELECT id FROM workshop_hook_sessions
					ORDER BY attached_at DESC, id DESC
					LIMIT ?
				)
			`, maxKeep); err != nil {
				return fmt.Errorf("pruning workshop hook sessions: %w", err)
			}
		}
		return nil
	})
}

// UpdateWorkshopHookSession updates detached_at, hits, errors, and logs_json for an existing session.
func (repo *Repository) UpdateWorkshopHookSession(ctx context.Context, session *domain.WorkshopHookSession) error {
	logs := session.Logs
	if logs == nil {
		logs = []domain.WorkshopLogEntry{}
	}
	logsBytes, err := json.Marshal(logs)
	if err != nil {
		return fmt.Errorf("encoding workshop hook session logs: %w", err)
	}
	var detachedAt sql.NullTime
	if session.DetachedAt != nil {
		detachedAt = sql.NullTime{Time: session.DetachedAt.UTC(), Valid: true}
	}
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE workshop_hook_sessions
			SET detached_at = ?, hits = ?, errors = ?, logs_json = ?
			WHERE id = ?
		`, detachedAt, session.Hits, session.Errors, string(logsBytes), session.ID); err != nil {
			return fmt.Errorf("updating workshop hook session %s: %w", session.ID, err)
		}
		return nil
	})
}

// CloseOpenWorkshopHookSessions sets detached_at on any unclosed sessions left behind by a prior shutdown/crash.
func (repo *Repository) CloseOpenWorkshopHookSessions(ctx context.Context, detachedAt time.Time) error {
	return repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE workshop_hook_sessions
			SET detached_at = ?
			WHERE detached_at IS NULL
		`, detachedAt.UTC()); err != nil {
			return fmt.Errorf("closing open workshop hook sessions: %w", err)
		}
		return nil
	})
}

// ListWorkshopHookSessions returns up to limit persisted hook sessions ordered newest first.
func (repo *Repository) ListWorkshopHookSessions(ctx context.Context, limit int) ([]domain.WorkshopHookSession, error) {
	if limit <= 0 || limit > domain.MaxWorkshopHookSessions {
		limit = domain.MaxWorkshopHookSessions
	}
	var rows []dbWorkshopHookSession
	if err := repo.reader.SelectContext(ctx, &rows, `
		SELECT id, snippet_id, snippet_name, scope, attached_at, detached_at, hits, errors, logs_json
		FROM workshop_hook_sessions
		ORDER BY attached_at DESC, id DESC
		LIMIT ?
	`, limit); err != nil {
		return nil, fmt.Errorf("listing workshop hook sessions: %w", err)
	}
	items := make([]domain.WorkshopHookSession, 0, len(rows))
	for _, row := range rows {
		item, err := row.toDomain()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// ClearWorkshopHookSessions deletes all persisted hook session rows in the project.
func (repo *Repository) ClearWorkshopHookSessions(ctx context.Context) (int64, error) {
	var deleted int64
	err := repo.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM workshop_hook_sessions`)
		if err != nil {
			return fmt.Errorf("clearing workshop hook sessions: %w", err)
		}
		deleted, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting cleared workshop hook sessions: %w", err)
		}
		return nil
	})
	return deleted, err
}
