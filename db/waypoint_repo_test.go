package db

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestWaypointRepo_GetWaypoints(t *testing.T) {
	t.Parallel()
	t.Run("should return an empty waypoint slice and empty text if there are none configured", func(t *testing.T) {
		repo := setupTestDB(t)

		waypoints, err := repo.GetWaypoints()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(waypoints) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(waypoints))
		}
		text, err := repo.GetWaypointText()
		if err != nil || text != "" {
			t.Fatalf("\nwanted:\nempty text, nil error\ngot:\n%q, %v", text, err)
		}
	})

	t.Run("should return all the waypoints that are configured", func(t *testing.T) {
		repo := setupTestDB(t)

		want := []*domain.Waypoint{
			{Hostname: "api.marasi.app:80", Override: "127.0.0.1:9000"},
			{Hostname: "marasi.app:443", Override: "127.0.0.1:8080"},
		}

		for index := len(want) - 1; index >= 0; index-- {
			waypoint := want[index]
			err := repo.CreateWaypoint(waypoint.Hostname, waypoint.Override)
			if err != nil {
				t.Fatalf("creating waypoints : %v", err)
			}
		}

		got, err := repo.GetWaypoints()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})
}

func TestWaypointRepo_SetWaypointText(t *testing.T) {
	t.Parallel()

	t.Run("should normalize CRLF and preserve comments, blank lines, casing, and groupings", func(t *testing.T) {
		repo := setupTestDB(t)
		raw := "# Staging cluster\r\n10.0.0.5 App.Internal api.internal # shared box\r\n\r\n# 10.0.0.9 disabled.internal\r\n::1 ipv6.internal\r\n"
		want := "# Staging cluster\n10.0.0.5 App.Internal api.internal # shared box\n\n# 10.0.0.9 disabled.internal\n::1 ipv6.internal\n"

		changed, err := repo.SetWaypointText(raw)
		if err != nil || !changed {
			t.Fatalf("\nwanted:\nchanged=true, nil error\ngot:\nchanged=%v, err=%v", changed, err)
		}
		got, err := repo.GetWaypointText()
		if err != nil || got != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q (err=%v)", want, got, err)
		}
		// Saving identical text reports unchanged.
		changed, err = repo.SetWaypointText(want)
		if err != nil || changed {
			t.Fatalf("\nwanted:\nchanged=false, nil error\ngot:\nchanged=%v, err=%v", changed, err)
		}
	})

	t.Run("should reject invalid hosts text and leave stored text unchanged", func(t *testing.T) {
		repo := setupTestDB(t)
		if _, err := repo.SetWaypointText("10.0.0.5 app.internal\n"); err != nil {
			t.Fatalf("seeding waypoints: %v", err)
		}

		changed, err := repo.SetWaypointText("10.0.0.5 app.internal\n10.0.0.6 APP.INTERNAL\n")
		var validationErr *domain.WaypointValidationError
		if !errors.As(err, &validationErr) || changed {
			t.Fatalf("\nwanted:\nWaypointValidationError and changed=false\ngot:\nchanged=%v, err=%v", changed, err)
		}
		got, err := repo.GetWaypointText()
		if err != nil || got != "10.0.0.5 app.internal\n" {
			t.Fatalf("\nwanted:\noriginal stored text\ngot:\n%q (err=%v)", got, err)
		}
	})
}

func TestWaypointRepo_CreateUpdateDeleteSurgical(t *testing.T) {
	t.Parallel()

	t.Run("should reject case-insensitive duplicate on CreateWaypoint", func(t *testing.T) {
		repo := setupTestDB(t)
		if err := repo.CreateWaypoint("App.Internal", "10.0.0.5"); err != nil {
			t.Fatalf("creating waypoint: %v", err)
		}
		err := repo.CreateWaypoint("app.internal", "10.0.0.6")
		if !errors.Is(err, domain.ErrWaypointAlreadyExists) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrWaypointAlreadyExists, err)
		}
	})

	t.Run("should surgically update and remove while preserving comments and sibling hosts", func(t *testing.T) {
		repo := setupTestDB(t)
		initial := "# lab\n10.0.0.5 app.internal api.internal # shared\n10.0.0.8 admin.internal # solo\n"
		if _, err := repo.SetWaypointText(initial); err != nil {
			t.Fatalf("setting text: %v", err)
		}

		// Update solo line preserves inline comment.
		changed, err := repo.UpdateWaypoint("ADMIN.INTERNAL", "10.0.0.9")
		if err != nil || !changed {
			t.Fatalf("\nwanted:\nchanged=true\ngot:\nchanged=%v, err=%v", changed, err)
		}
		// Unchanged update reports changed=false.
		changed, err = repo.UpdateWaypoint("admin.internal", "10.0.0.9")
		if err != nil || changed {
			t.Fatalf("\nwanted:\nchanged=false\ngot:\nchanged=%v, err=%v", changed, err)
		}
		// Update one host on a multi-host line splits it onto the next line.
		changed, err = repo.UpdateWaypoint("app.internal", "127.0.0.1:8443")
		if err != nil || !changed {
			t.Fatalf("\nwanted:\nchanged=true\ngot:\nchanged=%v, err=%v", changed, err)
		}
		wantAfterUpdate := "# lab\n10.0.0.5 api.internal # shared\n127.0.0.1:8443 app.internal\n10.0.0.9 admin.internal # solo\n"
		got, err := repo.GetWaypointText()
		if err != nil || got != wantAfterUpdate {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q (err=%v)", wantAfterUpdate, got, err)
		}

		// Remove one host from a solo line deletes only that line.
		if err := repo.DeleteWaypoint("app.internal"); err != nil {
			t.Fatalf("deleting waypoint: %v", err)
		}
		wantAfterDelete := "# lab\n10.0.0.5 api.internal # shared\n10.0.0.9 admin.internal # solo\n"
		got, err = repo.GetWaypointText()
		if err != nil || got != wantAfterDelete {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q (err=%v)", wantAfterDelete, got, err)
		}
	})

	t.Run("should return ErrNoWaypointForHostname when updating or deleting missing host", func(t *testing.T) {
		repo := setupTestDB(t)
		if changed, err := repo.UpdateWaypoint("missing.example", "10.0.0.1"); !errors.Is(err, domain.ErrNoWaypointForHostname) || changed {
			t.Fatalf("\nwanted:\n%v and unchanged\ngot:\n%v and changed=%v", domain.ErrNoWaypointForHostname, err, changed)
		}
		if err := repo.DeleteWaypoint("missing.example"); !errors.Is(err, domain.ErrNoWaypointForHostname) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrNoWaypointForHostname, err)
		}
	})
}

func TestWaypointMigrationFromLegacyTable(t *testing.T) {
	t.Parallel()

	t.Run("should migrate legacy waypoint rows into sorted hosts text and drop legacy table", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "legacy-waypoints.marasi")
		raw := openProjectAtVersion(t, path, 56)

		for _, row := range [][2]string{
			{"z.example:443", "127.0.0.1:9443"},
			{"a.example:80", "127.0.0.1:8080"},
			{"ipv6.example:443", "[::1]:8443"},
		} {
			if _, err := raw.Exec(`INSERT INTO waypoint (hostname, override) VALUES (?, ?)`, row[0], row[1]); err != nil {
				raw.Close()
				t.Fatalf("inserting legacy waypoint %v: %v", row, err)
			}
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing v56 db: %v", err)
		}

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("upgrading v56 db: %v", err)
		}
		defer conn.Close()
		assertHealthyUpgradedDB(t, conn, dir)

		// Legacy table must be dropped.
		var legacyCount int
		if err := conn.Reader().Get(&legacyCount, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'waypoint'`); err != nil || legacyCount != 0 {
			t.Fatalf("\nwanted:\nlegacy waypoint table dropped\ngot:\ncount=%d err=%v", legacyCount, err)
		}

		repo := NewProxyRepo(conn)
		defer repo.Close()

		text, err := repo.GetWaypointText()
		if err != nil {
			t.Fatalf("GetWaypointText: %v", err)
		}
		wantText := strings.Join([]string{
			"127.0.0.1:8080 a.example:80",
			"[::1]:8443 ipv6.example:443",
			"127.0.0.1:9443 z.example:443",
		}, "\n")
		if text != wantText {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", wantText, text)
		}

		items, err := repo.GetWaypoints()
		if err != nil || len(items) != 3 {
			t.Fatalf("\nwanted:\n3 migrated waypoints\ngot:\n%v (err=%v)", items, err)
		}
	})
}
