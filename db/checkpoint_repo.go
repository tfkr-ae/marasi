package db

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.CheckpointRepository = (*Repository)(nil)

type dbCheckpointConfig struct {
	Enabled    bool      `db:"enabled"`
	LuaContent string    `db:"lua_content"`
	UpdatedAt  time.Time `db:"updated_at"`
}

func (row *dbCheckpointConfig) toDomain() *domain.CheckpointConfig {
	return &domain.CheckpointConfig{
		Enabled:    row.Enabled,
		LuaContent: row.LuaContent,
		UpdatedAt:  row.UpdatedAt.UTC(),
	}
}

// GetCheckpointConfig implements domain.CheckpointRepository.
func (repo *Repository) GetCheckpointConfig() (*domain.CheckpointConfig, error) {
	var row dbCheckpointConfig
	if err := repo.reader.Get(&row, `SELECT enabled, lua_content, updated_at FROM checkpoint_config WHERE id = 1`); err != nil {
		return nil, fmt.Errorf("fetching checkpoint config: %w", err)
	}
	return row.toDomain(), nil
}

// UpdateCheckpointLuaContent implements domain.CheckpointRepository.
func (repo *Repository) UpdateCheckpointLuaContent(luaContent string) (*domain.CheckpointConfig, error) {
	now := time.Now().UTC()
	res, err := repo.writer.Exec(`UPDATE checkpoint_config SET lua_content = ?, updated_at = ? WHERE id = 1`, luaContent, now)
	if err == nil {
		err = changedRow(res, sql.ErrNoRows)
	}
	if err != nil {
		return nil, fmt.Errorf("updating checkpoint lua content: %w", err)
	}
	return repo.getCheckpointConfigFromWriter()
}

// SetCheckpointEnabled implements domain.CheckpointRepository.
func (repo *Repository) SetCheckpointEnabled(enabled bool) (*domain.CheckpointConfig, error) {
	now := time.Now().UTC()
	res, err := repo.writer.Exec(`UPDATE checkpoint_config SET enabled = ?, updated_at = ? WHERE id = 1`, enabled, now)
	if err == nil {
		err = changedRow(res, sql.ErrNoRows)
	}
	if err != nil {
		return nil, fmt.Errorf("updating checkpoint enabled state: %w", err)
	}
	return repo.getCheckpointConfigFromWriter()
}

func (repo *Repository) getCheckpointConfigFromWriter() (*domain.CheckpointConfig, error) {
	var row dbCheckpointConfig
	if err := repo.writer.Get(&row, `SELECT enabled, lua_content, updated_at FROM checkpoint_config WHERE id = 1`); err != nil {
		return nil, fmt.Errorf("fetching updated checkpoint config: %w", err)
	}
	return row.toDomain(), nil
}
