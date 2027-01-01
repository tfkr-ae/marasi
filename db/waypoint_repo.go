package db

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.WaypointRepository = (*Repository)(nil)

var (
	// ErrNoWaypointForHostname is returned when a waypoint is not found for a given hostname.
	ErrNoWaypointForHostname = domain.ErrNoWaypointForHostname
)

// GetWaypointText retrieves the open project's stored hosts-style waypoints text.
func (repo *Repository) GetWaypointText() (string, error) {
	return readWaypointText(repo.reader)
}

// GetWaypoints retrieves all active configured waypoints parsed from the stored hosts text.
func (repo *Repository) GetWaypoints() ([]*domain.Waypoint, error) {
	text, err := repo.GetWaypointText()
	if err != nil {
		return nil, err
	}
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		return nil, fmt.Errorf("compiling waypoints: %w", err)
	}
	return snap.Items(), nil
}

// SetWaypointText validates and replaces the stored hosts-style waypoints text,
// reporting whether the normalized text changed.
func (repo *Repository) SetWaypointText(text string) (bool, error) {
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		return false, err
	}
	normalized := snap.Text()
	var changed bool
	err = repo.inTx(func(tx *sqlx.Tx) error {
		current, readErr := readWaypointTextTx(tx)
		if readErr != nil {
			return readErr
		}
		if current == normalized {
			return nil
		}
		if writeErr := writeWaypointTextTx(tx, normalized); writeErr != nil {
			return writeErr
		}
		changed = true
		return nil
	})
	return changed, err
}

// CreateWaypoint appends a waypoint without replacing an existing match key.
func (repo *Repository) CreateWaypoint(hostname string, override string) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		current, readErr := readWaypointTextTx(tx)
		if readErr != nil {
			return readErr
		}
		updated, editErr := domain.AddWaypointToText(current, hostname, override)
		if editErr != nil {
			return editErr
		}
		return writeWaypointTextTx(tx, updated)
	})
}

// UpdateWaypoint changes an existing waypoint and reports whether the override changed.
func (repo *Repository) UpdateWaypoint(hostname string, override string) (bool, error) {
	var changed bool
	err := repo.inTx(func(tx *sqlx.Tx) error {
		current, readErr := readWaypointTextTx(tx)
		if readErr != nil {
			return readErr
		}
		updated, didChange, editErr := domain.UpdateWaypointInText(current, hostname, override)
		if editErr != nil {
			return editErr
		}
		if !didChange {
			return nil
		}
		if writeErr := writeWaypointTextTx(tx, updated); writeErr != nil {
			return writeErr
		}
		changed = true
		return nil
	})
	return changed, err
}

// DeleteWaypoint removes the waypoint associated with the specified hostname.
func (repo *Repository) DeleteWaypoint(hostname string) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		current, readErr := readWaypointTextTx(tx)
		if readErr != nil {
			return readErr
		}
		updated, editErr := domain.RemoveWaypointFromText(current, hostname)
		if editErr != nil {
			return editErr
		}
		return writeWaypointTextTx(tx, updated)
	})
}

func readWaypointText(q interface {
	Get(dest any, query string, args ...any) error
}) (string, error) {
	var text string
	err := q.Get(&text, `SELECT text FROM waypoint_hosts WHERE id = 1`)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("retrieving waypoint hosts text: %w", err)
	}
	return text, nil
}

func readWaypointTextTx(tx *sqlx.Tx) (string, error) {
	return readWaypointText(tx)
}

func writeWaypointTextTx(tx *sqlx.Tx, text string) error {
	if _, err := tx.Exec(`INSERT INTO waypoint_hosts (id, text) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET text = excluded.text`, text); err != nil {
		return fmt.Errorf("saving waypoint hosts text: %w", err)
	}
	return nil
}
