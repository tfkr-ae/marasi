package db

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.ScopeRepository = (*Repository)(nil)

type dbScopeRule struct {
	ID      int64              `db:"id"`
	Action  domain.ScopeAction `db:"action"`
	Scheme  string             `db:"scheme"`
	Host    string             `db:"host"`
	Port    string             `db:"port"`
	Path    string             `db:"path"`
	Enabled bool               `db:"enabled"`
	Note    string             `db:"note"`
	Owner   domain.ScopeOwner  `db:"owner"`
	OwnerID string             `db:"owner_id"`
}

type dbScopeSetting struct {
	Enabled bool               `db:"enabled"`
	Default domain.ScopePolicy `db:"default_policy"`
}

// GetScope is every scope rule, by id, and the scope settings.
func (repo *Repository) GetScope() ([]domain.ScopeRule, domain.ScopeSettings, error) {
	var rows []dbScopeRule
	if err := repo.reader.Select(&rows, `SELECT id, action, scheme, host, port, path, enabled, note, owner, owner_id FROM scope_rule ORDER BY id`); err != nil {
		return nil, domain.ScopeSettings{}, fmt.Errorf("listing scope rules: %w", err)
	}
	var setting dbScopeSetting
	err := repo.reader.Get(&setting, `SELECT enabled, default_policy FROM scope_setting WHERE id = 1`)
	if errors.Is(err, sql.ErrNoRows) {
		setting = dbScopeSetting{Enabled: true, Default: domain.ScopeIn}
	} else if err != nil {
		return nil, domain.ScopeSettings{}, fmt.Errorf("reading scope settings: %w", err)
	}
	rules := make([]domain.ScopeRule, len(rows))
	for i, row := range rows {
		rules[i] = domain.ScopeRule(row)
	}
	return rules, domain.ScopeSettings(setting), nil
}

// InsertScopeRule stores rule under a new id, which it returns.
func (repo *Repository) InsertScopeRule(rule domain.ScopeRule) (int64, error) {
	result, err := repo.writer.Exec(`INSERT INTO scope_rule (action, scheme, host, port, path, enabled, note, owner, owner_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rule.Action, rule.Scheme, rule.Host, rule.Port, rule.Path, rule.Enabled, rule.Note, rule.Owner, rule.OwnerID)
	if err != nil {
		return 0, fmt.Errorf("storing scope rule: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("reading the new scope rule's id: %w", err)
	}
	return id, nil
}

// UpdateScopeRule replaces the stored rule of rule.ID.
func (repo *Repository) UpdateScopeRule(rule domain.ScopeRule) error {
	result, err := repo.writer.Exec(`UPDATE scope_rule SET action = ?, scheme = ?, host = ?, port = ?, path = ?, enabled = ?, note = ?, owner = ?, owner_id = ? WHERE id = ?`,
		rule.Action, rule.Scheme, rule.Host, rule.Port, rule.Path, rule.Enabled, rule.Note, rule.Owner, rule.OwnerID, rule.ID)
	if err != nil {
		return fmt.Errorf("updating scope rule %d: %w", rule.ID, err)
	}
	return changedRow(result, domain.ErrScopeRuleNotFound)
}

// DeleteScopeRule removes the rule of id.
func (repo *Repository) DeleteScopeRule(id int64) error {
	result, err := repo.writer.Exec(`DELETE FROM scope_rule WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting scope rule %d: %w", id, err)
	}
	return changedRow(result, domain.ErrScopeRuleNotFound)
}

// changedRow returns missing when result changed no row.
func changedRow(result sql.Result, missing error) error {
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("counting changed rows: %w", err)
	}
	if rows == 0 {
		return missing
	}
	return nil
}

// SetScopeSettings stores the scope switch and default policy.
func (repo *Repository) SetScopeSettings(settings domain.ScopeSettings) error {
	_, err := repo.writer.Exec(`INSERT INTO scope_setting (id, enabled, default_policy) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, default_policy = excluded.default_policy`,
		settings.Enabled, settings.Default)
	if err != nil {
		return fmt.Errorf("storing scope settings: %w", err)
	}
	return nil
}
