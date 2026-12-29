package localstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

type workshopLibrarySnippetRow struct {
	ID        string `db:"id"`
	Name      string `db:"name"`
	Kind      string `db:"kind"`
	Code      string `db:"code"`
	CreatedAt string `db:"created_at"`
	UpdatedAt string `db:"updated_at"`
}

func (r workshopLibrarySnippetRow) toDomain() (domain.WorkshopSnippet, error) {
	id, err := uuid.Parse(r.ID)
	if err != nil {
		return domain.WorkshopSnippet{}, fmt.Errorf("parsing library snippet id %q: %w", r.ID, err)
	}
	createdAt, err := parseTimestamp(r.CreatedAt)
	if err != nil {
		return domain.WorkshopSnippet{}, err
	}
	updatedAt, err := parseTimestamp(r.UpdatedAt)
	if err != nil {
		return domain.WorkshopSnippet{}, err
	}
	return domain.WorkshopSnippet{
		ID:        id,
		Name:      r.Name,
		Kind:      domain.WorkshopSnippetKind(r.Kind),
		Code:      r.Code,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}, nil
}

// ListWorkshopLibrarySnippets returns all machine-local Bench library snippets
// ordered newest-updated first.
func (s *Store) ListWorkshopLibrarySnippets(ctx context.Context) ([]domain.WorkshopSnippet, error) {
	var rows []workshopLibrarySnippetRow
	if err := s.reader.SelectContext(ctx, &rows, `
		SELECT id, name, kind, code, created_at, updated_at
		FROM workshop_library_snippets
		ORDER BY updated_at DESC, id DESC
	`); err != nil {
		return nil, fmt.Errorf("listing workshop library snippets: %w", err)
	}
	items := make([]domain.WorkshopSnippet, 0, len(rows))
	for _, row := range rows {
		item, err := row.toDomain()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// GetWorkshopLibrarySnippet returns one library snippet by ID, or ErrNotFound.
func (s *Store) GetWorkshopLibrarySnippet(ctx context.Context, id uuid.UUID) (*domain.WorkshopSnippet, error) {
	var row workshopLibrarySnippetRow
	err := s.reader.GetContext(ctx, &row, `
		SELECT id, name, kind, code, created_at, updated_at
		FROM workshop_library_snippets
		WHERE id = ?
	`, id.String())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading workshop library snippet %s: %w", id, err)
	}
	item, err := row.toDomain()
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// CreateWorkshopLibrarySnippet inserts a new snippet into workshop_library_snippets.
func (s *Store) CreateWorkshopLibrarySnippet(ctx context.Context, snippet *domain.WorkshopSnippet) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workshop_library_snippets (id, name, kind, code, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, snippet.ID.String(), snippet.Name, string(snippet.Kind), snippet.Code,
			formatTimestamp(snippet.CreatedAt), formatTimestamp(snippet.UpdatedAt)); err != nil {
			return fmt.Errorf("creating workshop library snippet: %w", err)
		}
		return nil
	})
}

// UpdateWorkshopLibrarySnippet updates an existing library snippet, returning ErrNotFound if absent.
func (s *Store) UpdateWorkshopLibrarySnippet(ctx context.Context, snippet *domain.WorkshopSnippet) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE workshop_library_snippets
			SET name = ?, kind = ?, code = ?, updated_at = ?
			WHERE id = ?
		`, snippet.Name, string(snippet.Kind), snippet.Code, formatTimestamp(snippet.UpdatedAt), snippet.ID.String())
		if err != nil {
			return fmt.Errorf("updating workshop library snippet %s: %w", snippet.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking updated workshop library snippet %s: %w", snippet.ID, err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// DeleteWorkshopLibrarySnippet deletes a library snippet and any active local
// library-hook links pointing to it, returning ErrNotFound when absent.
func (s *Store) DeleteWorkshopLibrarySnippet(ctx context.Context, id uuid.UUID) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM workshop_library_snippets WHERE id = ?`, id.String())
		if err != nil {
			return fmt.Errorf("deleting workshop library snippet %s: %w", id, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking deleted workshop library snippet %s: %w", id, err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workshop_hook_trust WHERE library_snippet_id = ?`, id.String()); err != nil {
			return fmt.Errorf("clearing library hook links for %s: %w", id, err)
		}
		return nil
	})
}

// TrustProjectWorkshopHook records local trust for a project Bench hook snippet
// keyed by (canonicalPath, projectID, snippetID, codeDigest) and clears any
// active library-hook link for that project.
func (s *Store) TrustProjectWorkshopHook(ctx context.Context, canonicalPath, projectID, snippetID, codeDigest string) error {
	if strings.TrimSpace(canonicalPath) == "" || strings.TrimSpace(projectID) == "" || strings.TrimSpace(snippetID) == "" {
		return errors.New("trusting project workshop hook: canonical_path, project_id, and snippet_id are required")
	}
	if err := domain.ValidatePackageDigest(codeDigest); err != nil {
		return err
	}
	now := formatTimestamp(time.Now().UTC())
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM workshop_hook_trust
			WHERE canonical_path = ? AND project_id = ? AND library_snippet_id != ''
		`, canonicalPath, projectID); err != nil {
			return fmt.Errorf("clearing library workshop hook link: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workshop_hook_trust (
				canonical_path, project_id, snippet_id, code_digest, library_snippet_id, trusted_at
			) VALUES (?, ?, ?, ?, '', ?)
			ON CONFLICT(canonical_path, project_id, snippet_id, library_snippet_id) DO UPDATE SET
				code_digest = excluded.code_digest,
				trusted_at = excluded.trusted_at
		`, canonicalPath, projectID, snippetID, codeDigest, now); err != nil {
			return fmt.Errorf("recording project workshop hook trust: %w", err)
		}
		return nil
	})
}

// IsProjectWorkshopHookTrusted reports whether (canonicalPath, projectID, snippetID, codeDigest)
// is locally trusted on this machine.
func (s *Store) IsProjectWorkshopHookTrusted(ctx context.Context, canonicalPath, projectID, snippetID, codeDigest string) (bool, error) {
	if err := domain.ValidatePackageDigest(codeDigest); err != nil {
		return false, err
	}
	var trusted bool
	if err := s.reader.GetContext(ctx, &trusted, `
		SELECT EXISTS (
			SELECT 1 FROM workshop_hook_trust
			WHERE canonical_path = ? AND project_id = ? AND snippet_id = ? AND code_digest = ? AND library_snippet_id = ''
		)
	`, canonicalPath, projectID, snippetID, codeDigest); err != nil {
		return false, fmt.Errorf("checking project workshop hook trust: %w", err)
	}
	return trusted, nil
}

// SetActiveLibraryWorkshopHook records the machine-local active library Bench
// hook for (canonicalPath, projectID), never touching the .marasi project file.
func (s *Store) SetActiveLibraryWorkshopHook(ctx context.Context, canonicalPath, projectID string, librarySnippetID uuid.UUID) error {
	if strings.TrimSpace(canonicalPath) == "" || strings.TrimSpace(projectID) == "" || librarySnippetID == uuid.Nil {
		return errors.New("setting active library workshop hook: canonical_path, project_id, and library_snippet_id are required")
	}
	now := formatTimestamp(time.Now().UTC())
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM workshop_hook_trust
			WHERE canonical_path = ? AND project_id = ? AND library_snippet_id != ''
		`, canonicalPath, projectID); err != nil {
			return fmt.Errorf("clearing previous library workshop hook link: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workshop_hook_trust (
				canonical_path, project_id, snippet_id, code_digest, library_snippet_id, trusted_at
			) VALUES (?, ?, '', '', ?, ?)
		`, canonicalPath, projectID, librarySnippetID.String(), now); err != nil {
			return fmt.Errorf("saving active library workshop hook link: %w", err)
		}
		return nil
	})
}

// GetActiveLibraryWorkshopHook returns the machine-local active library hook
// snippet UUID for (canonicalPath, projectID), or (uuid.Nil, false, nil) when none is set.
func (s *Store) GetActiveLibraryWorkshopHook(ctx context.Context, canonicalPath, projectID string) (uuid.UUID, bool, error) {
	var raw string
	err := s.reader.GetContext(ctx, &raw, `
		SELECT library_snippet_id
		FROM workshop_hook_trust
		WHERE canonical_path = ? AND project_id = ? AND library_snippet_id != ''
		ORDER BY trusted_at DESC
		LIMIT 1
	`, canonicalPath, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("reading active library workshop hook link: %w", err)
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("parsing active library workshop hook id %q: %w", raw, err)
	}
	return id, true, nil
}

// ClearActiveLibraryWorkshopHook removes any machine-local active library hook
// link for (canonicalPath, projectID).
func (s *Store) ClearActiveLibraryWorkshopHook(ctx context.Context, canonicalPath, projectID string) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM workshop_hook_trust
			WHERE canonical_path = ? AND project_id = ? AND library_snippet_id != ''
		`, canonicalPath, projectID); err != nil {
			return fmt.Errorf("clearing active library workshop hook link: %w", err)
		}
		return nil
	})
}
