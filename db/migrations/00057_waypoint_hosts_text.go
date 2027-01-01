package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// upWaypointHostsText replaces the legacy normalized waypoint table with a
// singleton waypoint_hosts table holding the project's /etc/hosts-style text
// verbatim (docs/adr/2027-01-01-waypoints-are-hosts-text-and-only-override-dial-destination.md).
// Existing rows are rendered into sorted "<override> <hostname>" lines.
func upWaypointHostsText(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS waypoint_hosts (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			text TEXT NOT NULL DEFAULT ''
		)
	`); err != nil {
		return fmt.Errorf("creating waypoint_hosts table: %w", err)
	}

	var hasLegacy int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'waypoint'`).Scan(&hasLegacy); err != nil {
		return fmt.Errorf("checking legacy waypoint table: %w", err)
	}

	var lines []string
	if hasLegacy > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT hostname, override FROM waypoint ORDER BY LOWER(hostname), hostname`)
		if err != nil {
			return fmt.Errorf("reading legacy waypoints: %w", err)
		}
		type legacyRow struct {
			hostname string
			override string
		}
		var legacy []legacyRow
		for rows.Next() {
			var r legacyRow
			if err := rows.Scan(&r.hostname, &r.override); err != nil {
				rows.Close()
				return fmt.Errorf("scanning legacy waypoint: %w", err)
			}
			legacy = append(legacy, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterating legacy waypoints: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("closing legacy waypoint rows: %w", err)
		}

		// Render each row as "<override> <hostname>". If a legacy row cannot
		// compile alongside earlier rows (for example, a case-insensitive
		// duplicate or self-loop created under the old schema), keep it as a
		// commented line so project upgrade never fails or drops user data.
		for _, r := range legacy {
			hostname := strings.TrimSpace(r.hostname)
			override := strings.TrimSpace(r.override)
			if hostname == "" && override == "" {
				continue
			}
			candidateLine := override + " " + hostname
			candidateText := strings.Join(append(append([]string(nil), lines...), candidateLine), "\n")
			if _, err := domain.CompileWaypoints(candidateText); err != nil {
				lines = append(lines, "# migrated invalid: "+candidateLine)
				continue
			}
			lines = append(lines, candidateLine)
		}
	}

	text := strings.Join(lines, "\n")
	if _, err := tx.ExecContext(ctx, `INSERT INTO waypoint_hosts (id, text) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET text = excluded.text`, text); err != nil {
		return fmt.Errorf("seeding waypoint_hosts row: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS waypoint`); err != nil {
		return fmt.Errorf("dropping legacy waypoint table: %w", err)
	}
	return nil
}
