package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

var _ domain.ArmoryRepository = (*Repository)(nil)

// dbArmoryTemplate represents an Armory template stored in SQLite.
type dbArmoryTemplate struct {
	// ID is the template primary key.
	ID uuid.UUID `db:"id"`
	// Name is the template display name.
	Name string `db:"name"`
	// Description explains the purpose of the template.
	Description string `db:"description"`
	// RawTemplate contains the raw HTTP Go template.
	RawTemplate string `db:"raw_template"`
	// RequestFraming is the template's request message framing, NULL for none.
	RequestFraming sql.NullString `db:"request_framing"`
}

// dbArmoryRun represents an Armory run stored in SQLite.
type dbArmoryRun struct {
	// ID is the run primary key.
	ID uuid.UUID `db:"id"`
	// TemplateID references the source Armory template.
	TemplateID uuid.UUID `db:"template_id"`
	// TemplateSnapshot preserves the raw template used for the run.
	TemplateSnapshot string `db:"template_snapshot"`
	// TemplateFraming preserves the template's request framing, NULL for none.
	TemplateFraming sql.NullString `db:"template_framing"`
	// UseHTTPS records whether generated requests use HTTPS.
	UseHTTPS bool `db:"use_https"`
	// Wordlists contains the ordered wordlist names as JSON.
	Wordlists StringArray `db:"wordlists"`
	// Status is the persisted run lifecycle state.
	Status string `db:"status"`
	// AttackType identifies the payload application strategy.
	AttackType string `db:"attack_type"`
	// MaxConcurrent limits requests executing at once.
	MaxConcurrent int `db:"max_concurrent"`
	// CreatedAt is when the run was created.
	CreatedAt time.Time `db:"created_at"`
	// StartedAt is the nullable execution start time.
	StartedAt sql.NullTime `db:"started_at"`
	// FinishedAt is the nullable execution finish time.
	FinishedAt sql.NullTime `db:"finished_at"`
	// EntryCount is the number of the run's entries, read with the run.
	EntryCount int `db:"entry_count"`
	// FailedAttemptCount is the number of the run's failed attempts, read
	// with the run.
	FailedAttemptCount int `db:"failed_attempt_count"`
}

// armoryRunColumns selects a run with its progress counts.
const armoryRunColumns = `armory_run.*,
	(SELECT COUNT(*) FROM armory_entry WHERE armory_entry.run_id = armory_run.id) AS entry_count,
	(SELECT COUNT(*) FROM armory_failed_attempt WHERE armory_failed_attempt.run_id = armory_run.id) AS failed_attempt_count`

// dbArmoryFailedAttempt represents a stored failed attempt.
type dbArmoryFailedAttempt struct {
	ID        uuid.UUID `db:"id"`
	RunID     uuid.UUID `db:"run_id"`
	Payloads  string    `db:"payloads"`
	Error     string    `db:"error"`
	CreatedAt time.Time `db:"created_at"`
}

// dbArmoryPayload is one element of a failed attempt's payloads column.
type dbArmoryPayload struct {
	Position int    `json:"position"`
	Value    string `json:"value"`
}

// dbArmoryEntry represents a stored association between a run and a request.
type dbArmoryEntry struct {
	// RunID references the Armory run.
	RunID uuid.UUID `db:"run_id"`
	// RequestID references the generated proxy request.
	RequestID uuid.UUID `db:"request_id"`
}

// toDomainArmoryTemplate converts a database template to its domain representation.
func toDomainArmoryTemplate(template *dbArmoryTemplate) *domain.ArmoryTemplate {
	return &domain.ArmoryTemplate{
		ID:          template.ID,
		Name:        template.Name,
		Description: template.Description,
		RawTemplate: template.RawTemplate,
		Framing:     stream.Framing(template.RequestFraming.String),
	}
}

// nullFraming stores an empty framing as NULL.
func nullFraming(framing stream.Framing) sql.NullString {
	return sql.NullString{String: string(framing), Valid: framing != stream.FramingNone}
}

// toDomainArmoryRun converts a database run to its domain representation.
func toDomainArmoryRun(run *dbArmoryRun) *domain.ArmoryRun {
	domainRun := &domain.ArmoryRun{
		ID:               run.ID,
		TemplateID:       run.TemplateID,
		TemplateSnapshot: run.TemplateSnapshot,
		TemplateFraming:  stream.Framing(run.TemplateFraming.String),
		UseHTTPS:         run.UseHTTPS,
		Wordlists:        []string(run.Wordlists),
		Status:           domain.ArmoryRunStatus(run.Status),
		AttackType:       domain.ArmoryAttackType(run.AttackType),
		MaxConcurrent:    run.MaxConcurrent,
		CreatedAt:        run.CreatedAt,
		Progress: domain.ArmoryRunProgress{
			Entries:        run.EntryCount,
			FailedAttempts: run.FailedAttemptCount,
		},
	}
	if domainRun.Wordlists == nil {
		domainRun.Wordlists = make([]string, 0)
	}
	if run.StartedAt.Valid {
		domainRun.StartedAt = &run.StartedAt.Time
	}
	if run.FinishedAt.Valid {
		domainRun.FinishedAt = &run.FinishedAt.Time
	}
	return domainRun
}

// GetArmoryTemplates returns all Armory templates in creation order.
func (repo *Repository) GetArmoryTemplates() ([]*domain.ArmoryTemplate, error) {
	var templates []*dbArmoryTemplate
	query := `SELECT id, name, description, raw_template, request_framing FROM armory_template ORDER BY id ASC`
	if err := repo.reader.Select(&templates, query); err != nil {
		return nil, fmt.Errorf("getting armory templates: %w", err)
	}

	result := make([]*domain.ArmoryTemplate, len(templates))
	for i, template := range templates {
		result[i] = toDomainArmoryTemplate(template)
	}
	return result, nil
}

// GetArmoryTemplate returns an Armory template by ID.
func (repo *Repository) GetArmoryTemplate(id uuid.UUID) (*domain.ArmoryTemplate, error) {
	var template dbArmoryTemplate
	query := `SELECT id, name, description, raw_template, request_framing FROM armory_template WHERE id = ?`
	if err := repo.reader.Get(&template, query, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", domain.ErrArmoryTemplateNotFound, id)
		}
		return nil, fmt.Errorf("getting armory template %s: %w", id, err)
	}
	return toDomainArmoryTemplate(&template), nil
}

// CreateArmoryTemplate inserts an Armory template.
func (repo *Repository) CreateArmoryTemplate(template *domain.ArmoryTemplate) error {
	query := `INSERT INTO armory_template (id, name, description, raw_template, request_framing) VALUES (?, ?, ?, ?, ?)`
	_, err := repo.writer.Exec(query, template.ID, template.Name, template.Description, template.RawTemplate, nullFraming(template.Framing))
	if err != nil {
		return fmt.Errorf("creating armory template %s: %w", template.Name, err)
	}
	return nil
}

// UpdateArmoryTemplate updates all editable fields of an Armory template.
func (repo *Repository) UpdateArmoryTemplate(template *domain.ArmoryTemplate) error {
	query := `UPDATE armory_template SET name = ?, description = ?, raw_template = ?, request_framing = ? WHERE id = ?`
	result, err := repo.writer.Exec(query, template.Name, template.Description, template.RawTemplate, nullFraming(template.Framing), template.ID)
	if err != nil {
		return fmt.Errorf("updating armory template %s: %w", template.ID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("getting updated armory template rows: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", domain.ErrArmoryTemplateNotFound, template.ID)
	}
	return nil
}

// DeleteArmoryTemplate deletes an Armory template by ID.
func (repo *Repository) DeleteArmoryTemplate(id uuid.UUID) error {
	result, err := repo.writer.Exec(`DELETE FROM armory_template WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting armory template %s: %w", id, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("getting deleted armory template rows: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", domain.ErrArmoryTemplateNotFound, id)
	}
	return nil
}

// GetArmoryRun returns an Armory run by ID.
func (repo *Repository) GetArmoryRun(id uuid.UUID) (*domain.ArmoryRun, error) {
	var run dbArmoryRun
	query := `SELECT ` + armoryRunColumns + ` FROM armory_run WHERE id = ?`
	if err := repo.reader.Get(&run, query, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", domain.ErrArmoryRunNotFound, id)
		}
		return nil, fmt.Errorf("getting armory run %s: %w", id, err)
	}
	return toDomainArmoryRun(&run), nil
}

// GetArmoryRuns returns all runs for a template in creation order.
func (repo *Repository) GetArmoryRuns(templateID uuid.UUID) ([]*domain.ArmoryRun, error) {
	var runs []*dbArmoryRun
	query := `SELECT ` + armoryRunColumns + ` FROM armory_run WHERE template_id = ? ORDER BY created_at ASC, id ASC`
	if err := repo.reader.Select(&runs, query, templateID); err != nil {
		return nil, fmt.Errorf("getting armory runs for template %s: %w", templateID, err)
	}

	result := make([]*domain.ArmoryRun, len(runs))
	for i, run := range runs {
		result[i] = toDomainArmoryRun(run)
	}
	return result, nil
}

// CreateArmoryRun inserts an Armory run and its immutable configuration.
func (repo *Repository) CreateArmoryRun(run *domain.ArmoryRun) error {
	query := `
		INSERT INTO armory_run (
			id, template_id, template_snapshot, template_framing, use_https, wordlists, status,
			attack_type, max_concurrent, created_at, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	createdAt := run.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	_, err := repo.writer.Exec(
		query,
		run.ID,
		run.TemplateID,
		run.TemplateSnapshot,
		nullFraming(run.TemplateFraming),
		run.UseHTTPS,
		StringArray(run.Wordlists),
		run.Status,
		run.AttackType,
		run.MaxConcurrent,
		createdAt,
		run.StartedAt,
		run.FinishedAt,
	)
	if err != nil {
		return fmt.Errorf("creating armory run %s: %w", run.ID, err)
	}
	return nil
}

// UpdateArmoryRun updates the lifecycle state and timestamps of an Armory run.
func (repo *Repository) UpdateArmoryRun(run *domain.ArmoryRun) error {
	query := `UPDATE armory_run SET status = ?, started_at = ?, finished_at = ? WHERE id = ?`
	result, err := repo.writer.Exec(query, run.Status, run.StartedAt, run.FinishedAt, run.ID)
	if err != nil {
		return fmt.Errorf("updating armory run %s: %w", run.ID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("getting updated armory run rows: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", domain.ErrArmoryRunNotFound, run.ID)
	}
	return nil
}

// DeleteArmoryRun deletes an Armory run by ID.
func (repo *Repository) DeleteArmoryRun(id uuid.UUID) error {
	result, err := repo.writer.Exec(`DELETE FROM armory_run WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting armory run %s: %w", id, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("getting deleted armory run rows: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", domain.ErrArmoryRunNotFound, id)
	}
	return nil
}

// CancelInterruptedArmoryRuns marks every in-progress or paused Armory run
// cancelled, finished now, in one statement. A run is in progress or paused
// on open only when the instance that ran it stopped mid-run, and neither
// start nor cancel accepts it.
func (repo *Repository) CancelInterruptedArmoryRuns() error {
	query, args, err := sqlx.In(`UPDATE armory_run SET status = ?, finished_at = ? WHERE status IN (?)`,
		domain.ArmoryRunCancelled, time.Now(), domain.ArmoryRunActiveStatuses)
	if err != nil {
		return fmt.Errorf("building the interrupted armory runs query: %w", err)
	}
	if _, err := repo.writer.Exec(query, args...); err != nil {
		return fmt.Errorf("cancelling interrupted armory runs: %w", err)
	}
	return nil
}

// GetArmoryEntries returns all request links for an Armory run.
func (repo *Repository) GetArmoryEntries(runID uuid.UUID) ([]*domain.ArmoryEntry, error) {
	entries := make([]dbArmoryEntry, 0)
	query := `SELECT run_id, request_id FROM armory_entry WHERE run_id = ? ORDER BY request_id ASC`
	if err := repo.reader.Select(&entries, query, runID); err != nil {
		return nil, fmt.Errorf("getting entries for armory run %s: %w", runID, err)
	}

	result := make([]*domain.ArmoryEntry, len(entries))
	for i, entry := range entries {
		result[i] = &domain.ArmoryEntry{RunID: entry.RunID, RequestID: entry.RequestID}
	}
	return result, nil
}

// ListArmoryRunTraffic returns an oldest-first page of traffic linked to a run,
// and whether every pair is in the traffic index.
func (repo *Repository) ListArmoryRunTraffic(runID uuid.UUID, cursor *uuid.UUID, limit int) ([]*domain.RequestResponseSummary, *uuid.UUID, bool, error) {
	query := `SELECT
		request.id, request.scheme, request.method, request.host, request.path, request.requested_at,
		request.status, request.status_code, request.content_type, request.length, request.responded_at,
		request.upstream_proxy_name, request.upstream_proxy_address,
			  request.client_protocol, request.origin_protocol,
		request.request_framing, request.response_framing, request.request_stream_ending, request.response_stream_ending, request.grpc_status,
		request.metadata,
		pair_highlight.highlight, pair_number.number, ` + indexCutColumns + `
		FROM armory_entry
		JOIN request ON request.id = armory_entry.request_id` + highlightJoin + numberJoin + indexCutJoin + `
		WHERE armory_entry.run_id = ?`
	args := []any{runID}
	if cursor != nil {
		query += ` AND request.id > ?`
		args = append(args, *cursor)
	}
	query += ` ORDER BY request.id ASC LIMIT ?`
	args = append(args, limit+1)

	rows := make([]*dbRequestResponseSummary, 0)
	var indexComplete bool
	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		var err error
		if indexComplete, err = repo.indexComplete(tx); err != nil {
			return err
		}
		return tx.Select(&rows, query, args...)
	})
	if err != nil {
		return nil, nil, false, fmt.Errorf("listing traffic for armory run %s: %w", runID, err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	items := make([]*domain.RequestResponseSummary, len(rows))
	for i, row := range rows {
		items[i] = toDomainRequestResponseSummary(row)
	}
	if !hasMore {
		return items, nil, indexComplete, nil
	}
	nextCursor := items[len(items)-1].ID
	return items, &nextCursor, indexComplete, nil
}

// CreateArmoryEntry links a generated proxy request to an Armory run.
func (repo *Repository) CreateArmoryEntry(entry *domain.ArmoryEntry) error {
	query := `INSERT INTO armory_entry (run_id, request_id) VALUES (?, ?)`
	_, err := repo.writer.Exec(query, entry.RunID, entry.RequestID)
	if err != nil {
		return fmt.Errorf("creating armory entry for run %s: %w", entry.RunID, err)
	}
	return nil
}

// CreateArmoryFailedAttempt records a request an Armory run did not send.
func (repo *Repository) CreateArmoryFailedAttempt(attempt *domain.ArmoryFailedAttempt) error {
	payloads := make([]dbArmoryPayload, len(attempt.Payloads))
	for i, payload := range attempt.Payloads {
		payloads[i] = dbArmoryPayload{Position: payload.Position, Value: payload.Value}
	}
	encoded, err := json.Marshal(payloads)
	if err != nil {
		return fmt.Errorf("encoding failed attempt payloads for armory run %s: %w", attempt.RunID, err)
	}
	query := `INSERT INTO armory_failed_attempt (id, run_id, payloads, error, created_at) VALUES (?, ?, ?, ?, ?)`
	if _, err := repo.writer.Exec(query, attempt.ID, attempt.RunID, string(encoded), attempt.Error, attempt.CreatedAt); err != nil {
		return fmt.Errorf("creating failed attempt for armory run %s: %w", attempt.RunID, err)
	}
	return nil
}

// GetArmoryFailedAttempts returns a run's failed attempts, oldest first.
func (repo *Repository) GetArmoryFailedAttempts(runID uuid.UUID) ([]*domain.ArmoryFailedAttempt, error) {
	rows := make([]dbArmoryFailedAttempt, 0)
	query := `SELECT id, run_id, payloads, error, created_at FROM armory_failed_attempt WHERE run_id = ? ORDER BY id ASC`
	if err := repo.reader.Select(&rows, query, runID); err != nil {
		return nil, fmt.Errorf("getting failed attempts for armory run %s: %w", runID, err)
	}
	result := make([]*domain.ArmoryFailedAttempt, len(rows))
	for i, row := range rows {
		var payloads []dbArmoryPayload
		if err := json.Unmarshal([]byte(row.Payloads), &payloads); err != nil {
			return nil, fmt.Errorf("decoding failed attempt %s payloads: %w", row.ID, err)
		}
		attempt := &domain.ArmoryFailedAttempt{
			ID:        row.ID,
			RunID:     row.RunID,
			Payloads:  make([]domain.ArmoryPayload, len(payloads)),
			Error:     row.Error,
			CreatedAt: row.CreatedAt,
		}
		for j, payload := range payloads {
			attempt.Payloads[j] = domain.ArmoryPayload{Position: payload.Position, Value: payload.Value}
		}
		result[i] = attempt
	}
	return result, nil
}
