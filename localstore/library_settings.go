package localstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// NoLibrarySettingsToken is the precondition token for a library package that
// currently has no saved global setting overrides.
const NoLibrarySettingsToken = "none"

// ErrLibrarySettingsConflict means a conditional write supplied an If-Match
// token that no longer matches the library package's saved global settings.
var ErrLibrarySettingsConflict = errors.New("the rig library settings changed after they were read")

// LibrarySettings describes a library package's global settings state:
// effective values for every declared setting, only the explicitly saved
// global overrides, the opaque precondition token, and the last update time.
type LibrarySettings struct {
	PackageID     string         `json:"package_id"`
	Settings      map[string]any `json:"settings"`
	Overrides     map[string]any `json:"overrides"`
	SettingsToken string         `json:"settings_token"`
	UpdatedAt     *time.Time     `json:"updated_at,omitempty"`
}

// LibraryPackageUpsert reports the result of upserting a rig package into the
// machine-local library, including whether existing global settings were pruned
// to fit the updated manifest.
type LibraryPackageUpsert struct {
	Package        LibraryPackage
	Replaced       bool
	SettingsPruned bool
	Settings       LibrarySettings
}

type librarySettingsRow struct {
	PackageID  string `db:"package_id"`
	SettingsID string `db:"settings_id"`
	ValuesJSON string `db:"values_json"`
	Revision   int64  `db:"revision"`
	UpdatedAt  string `db:"updated_at"`
}

func formatLibrarySettingsToken(settingsID string, revision int64) string {
	if settingsID == "" || revision < 1 {
		return NoLibrarySettingsToken
	}
	return fmt.Sprintf("%s.%d", settingsID, revision)
}

// ParseLibrarySettingsIfMatch parses an If-Match header value for library
// global settings, accepting bare or double-quoted "none" or "<uuid>.<rev>".
func ParseLibrarySettingsIfMatch(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	if trimmed == NoLibrarySettingsToken {
		return NoLibrarySettingsToken, nil
	}
	idPart, revPart, ok := strings.Cut(trimmed, ".")
	if !ok || idPart == "" || revPart == "" {
		return "", fmt.Errorf("invalid if-match token %q", raw)
	}
	parsedID, err := uuid.Parse(idPart)
	if err != nil || parsedID.String() != idPart {
		return "", fmt.Errorf("invalid if-match token %q", raw)
	}
	for i := range len(revPart) {
		if revPart[i] < '0' || revPart[i] > '9' {
			return "", fmt.Errorf("invalid if-match token %q", raw)
		}
	}
	rev, err := strconv.ParseInt(revPart, 10, 64)
	if err != nil || rev < 1 {
		return "", fmt.Errorf("invalid if-match token %q", raw)
	}
	return trimmed, nil
}

func buildLibrarySettingsState(pkg LibraryPackage, row *librarySettingsRow) (LibrarySettings, error) {
	var saved map[string]any
	var updatedAt *time.Time
	token := NoLibrarySettingsToken
	if row != nil {
		var err error
		saved, err = domain.ParseExtensionSettingValues([]byte(row.ValuesJSON))
		if err != nil {
			saved = nil
		}
		parsedTime, err := parseTimestamp(row.UpdatedAt)
		if err != nil {
			return LibrarySettings{}, err
		}
		updatedAt = &parsedTime
		token = formatLibrarySettingsToken(row.SettingsID, row.Revision)
	}
	overrides := pkg.Manifest.Settings.Usable(saved)
	effective := pkg.Manifest.Settings.Current(overrides)
	return LibrarySettings{
		PackageID:     pkg.PackageID,
		Settings:      effective,
		Overrides:     overrides,
		SettingsToken: token,
		UpdatedAt:     updatedAt,
	}, nil
}

func queryLibrarySettingsRow(ctx context.Context, q sqlx.QueryerContext, packageID string) (*librarySettingsRow, error) {
	var row librarySettingsRow
	err := sqlx.GetContext(ctx, q, &row, `
		SELECT package_id, settings_id, values_json, revision, updated_at
		FROM rig_library_settings
		WHERE package_id = ?
	`, packageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading library settings for %s: %w", packageID, err)
	}
	return &row, nil
}

func queryLibraryPackageTx(ctx context.Context, tx *sqlx.Tx, packageID string) (LibraryPackage, error) {
	var row libraryRow
	err := tx.GetContext(ctx, &row, `
		SELECT package_id, version, digest, manifest_json, index_json, auto_include, installed_at, updated_at
		FROM rig_library
		WHERE package_id = ?
	`, packageID)
	if errors.Is(err, sql.ErrNoRows) {
		return LibraryPackage{}, ErrNotFound
	}
	if err != nil {
		return LibraryPackage{}, fmt.Errorf("reading library package %s: %w", packageID, err)
	}
	return row.toLibraryPackage()
}

// GetLibrarySettings returns the effective settings, explicit global overrides,
// and precondition token for packageID in the rig library, or ErrNotFound if
// packageID is not in the library.
func (s *Store) GetLibrarySettings(ctx context.Context, packageID string) (LibrarySettings, error) {
	pkg, err := s.GetLibraryPackage(ctx, packageID)
	if err != nil {
		return LibrarySettings{}, err
	}
	row, err := queryLibrarySettingsRow(ctx, s.reader, packageID)
	if err != nil {
		return LibrarySettings{}, err
	}
	return buildLibrarySettingsState(pkg, row)
}

// GetLibrarySettingOverrides returns the raw saved global setting overrides for
// packageID, or nil when none are stored. Callers must filter the returned map
// against the target package's manifest using Manifest.Settings.Usable.
func (s *Store) GetLibrarySettingOverrides(ctx context.Context, packageID string) (map[string]any, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return nil, err
	}
	row, err := queryLibrarySettingsRow(ctx, s.reader, packageID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	values, err := domain.ParseExtensionSettingValues([]byte(row.ValuesJSON))
	if err != nil {
		return nil, nil
	}
	return values, nil
}

// SetLibrarySettings replaces the saved global setting overrides for packageID
// with values after validating every key and value against the library
// package's manifest. When expectedToken is non-nil and does not match the
// current settings token, ErrLibrarySettingsConflict is returned without
// writing. Passing an empty map clears all saved overrides. It reports whether
// persisted state changed.
func (s *Store) SetLibrarySettings(ctx context.Context, packageID string, values map[string]any, expectedToken *string, maxBodyBytes int64) (LibrarySettings, bool, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return LibrarySettings{}, false, err
	}
	if values == nil {
		return LibrarySettings{}, false, fmt.Errorf("%w: expected a JSON object of setting keys and values", domain.ErrInvalidExtensionSettings)
	}

	now := time.Now().UTC()
	nowStr := formatTimestamp(now)
	var (
		result  LibrarySettings
		changed bool
	)
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		pkg, err := queryLibraryPackageTx(ctx, tx, packageID)
		if err != nil {
			return err
		}
		existing, err := queryLibrarySettingsRow(ctx, tx, packageID)
		if err != nil {
			return err
		}
		currentToken := NoLibrarySettingsToken
		if existing != nil {
			currentToken = formatLibrarySettingsToken(existing.SettingsID, existing.Revision)
		}
		if expectedToken != nil && *expectedToken != currentToken {
			return ErrLibrarySettingsConflict
		}
		if err := pkg.Manifest.Settings.Check(values); err != nil {
			return err
		}

		if len(values) == 0 {
			if existing != nil {
				if _, err := tx.ExecContext(ctx, `DELETE FROM rig_library_settings WHERE package_id = ?`, packageID); err != nil {
					return fmt.Errorf("clearing library settings for %s: %w", packageID, err)
				}
				changed = true
			}
			result, err = buildLibrarySettingsState(pkg, nil)
			return err
		}

		encoded, err := json.Marshal(values)
		if err != nil {
			return fmt.Errorf("encoding library settings for %s: %w", packageID, err)
		}
		if maxBodyBytes > 0 && int64(len(encoded)) > maxBodyBytes {
			return fmt.Errorf("%w: library settings exceed %d bytes", domain.ErrDocumentTooLarge, maxBodyBytes)
		}

		var nextRow librarySettingsRow
		if existing == nil {
			settingsID, err := uuid.NewV7()
			if err != nil {
				return fmt.Errorf("generating library settings id: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO rig_library_settings (package_id, settings_id, values_json, revision, updated_at)
				VALUES (?, ?, ?, 1, ?)
			`, packageID, settingsID.String(), string(encoded), nowStr); err != nil {
				return fmt.Errorf("inserting library settings for %s: %w", packageID, err)
			}
			nextRow = librarySettingsRow{
				PackageID:  packageID,
				SettingsID: settingsID.String(),
				ValuesJSON: string(encoded),
				Revision:   1,
				UpdatedAt:  nowStr,
			}
		} else {
			nextRev := existing.Revision + 1
			if _, err := tx.ExecContext(ctx, `
				UPDATE rig_library_settings
				SET values_json = ?, revision = ?, updated_at = ?
				WHERE package_id = ?
			`, string(encoded), nextRev, nowStr, packageID); err != nil {
				return fmt.Errorf("updating library settings for %s: %w", packageID, err)
			}
			nextRow = librarySettingsRow{
				PackageID:  packageID,
				SettingsID: existing.SettingsID,
				ValuesJSON: string(encoded),
				Revision:   nextRev,
				UpdatedAt:  nowStr,
			}
		}
		changed = true
		result, err = buildLibrarySettingsState(pkg, &nextRow)
		return err
	})
	if err != nil {
		return LibrarySettings{}, false, err
	}
	return result, changed, nil
}

// ResetLibrarySettings clears all saved global setting overrides for packageID
// so every setting falls back to its package default. It reports whether any
// saved overrides were actually removed.
func (s *Store) ResetLibrarySettings(ctx context.Context, packageID string, expectedToken *string) (LibrarySettings, bool, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return LibrarySettings{}, false, err
	}
	var (
		result  LibrarySettings
		changed bool
	)
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		pkg, err := queryLibraryPackageTx(ctx, tx, packageID)
		if err != nil {
			return err
		}
		existing, err := queryLibrarySettingsRow(ctx, tx, packageID)
		if err != nil {
			return err
		}
		currentToken := NoLibrarySettingsToken
		if existing != nil {
			currentToken = formatLibrarySettingsToken(existing.SettingsID, existing.Revision)
		}
		if expectedToken != nil && *expectedToken != currentToken {
			return ErrLibrarySettingsConflict
		}
		if existing != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM rig_library_settings WHERE package_id = ?`, packageID); err != nil {
				return fmt.Errorf("resetting library settings for %s: %w", packageID, err)
			}
			changed = true
		}
		result, err = buildLibrarySettingsState(pkg, nil)
		return err
	})
	if err != nil {
		return LibrarySettings{}, false, err
	}
	return result, changed, nil
}

// ResetLibrarySettingKey removes one saved global setting override for
// packageID so that key falls back to its package default while keeping all
// other overrides. It reports whether an override was removed.
func (s *Store) ResetLibrarySettingKey(ctx context.Context, packageID, key string, expectedToken *string) (LibrarySettings, bool, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return LibrarySettings{}, false, err
	}
	now := time.Now().UTC()
	nowStr := formatTimestamp(now)
	var (
		result  LibrarySettings
		changed bool
	)
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		pkg, err := queryLibraryPackageTx(ctx, tx, packageID)
		if err != nil {
			return err
		}
		existing, err := queryLibrarySettingsRow(ctx, tx, packageID)
		if err != nil {
			return err
		}
		currentToken := NoLibrarySettingsToken
		if existing != nil {
			currentToken = formatLibrarySettingsToken(existing.SettingsID, existing.Revision)
		}
		if expectedToken != nil && *expectedToken != currentToken {
			return ErrLibrarySettingsConflict
		}
		if _, ok := pkg.Manifest.Settings.Lookup(key); !ok {
			return fmt.Errorf("%w: %q is not declared by the rig", domain.ErrInvalidExtensionSettings, key)
		}
		if existing == nil {
			result, err = buildLibrarySettingsState(pkg, nil)
			return err
		}
		saved, err := domain.ParseExtensionSettingValues([]byte(existing.ValuesJSON))
		if err != nil {
			saved = nil
		}
		usable := pkg.Manifest.Settings.Usable(saved)
		if _, hasKey := usable[key]; !hasKey {
			result, err = buildLibrarySettingsState(pkg, existing)
			return err
		}
		delete(usable, key)
		changed = true
		if len(usable) == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM rig_library_settings WHERE package_id = ?`, packageID); err != nil {
				return fmt.Errorf("clearing library settings for %s: %w", packageID, err)
			}
			result, err = buildLibrarySettingsState(pkg, nil)
			return err
		}
		encoded, err := json.Marshal(usable)
		if err != nil {
			return fmt.Errorf("encoding library settings for %s: %w", packageID, err)
		}
		nextRev := existing.Revision + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE rig_library_settings
			SET values_json = ?, revision = ?, updated_at = ?
			WHERE package_id = ?
		`, string(encoded), nextRev, nowStr, packageID); err != nil {
			return fmt.Errorf("updating library settings for %s: %w", packageID, err)
		}
		nextRow := librarySettingsRow{
			PackageID:  packageID,
			SettingsID: existing.SettingsID,
			ValuesJSON: string(encoded),
			Revision:   nextRev,
			UpdatedAt:  nowStr,
		}
		result, err = buildLibrarySettingsState(pkg, &nextRow)
		return err
	})
	if err != nil {
		return LibrarySettings{}, false, err
	}
	return result, changed, nil
}

// pruneLibrarySettingsTx drops any saved global setting overrides for pkg that
// are no longer declared or no longer valid under pkg.Manifest.Settings. It
// reports whether the persisted row was modified or deleted and returns the
// resulting settings state.
func pruneLibrarySettingsTx(ctx context.Context, tx *sqlx.Tx, pkg LibraryPackage, nowStr string) (LibrarySettings, bool, error) {
	existing, err := queryLibrarySettingsRow(ctx, tx, pkg.PackageID)
	if err != nil {
		return LibrarySettings{}, false, err
	}
	if existing == nil {
		state, err := buildLibrarySettingsState(pkg, nil)
		return state, false, err
	}
	saved, parseErr := domain.ParseExtensionSettingValues([]byte(existing.ValuesJSON))
	pruned := pkg.Manifest.Settings.Usable(saved)
	if parseErr == nil && len(pruned) == len(saved) && len(pruned) > 0 {
		state, err := buildLibrarySettingsState(pkg, existing)
		return state, false, err
	}
	if len(pruned) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM rig_library_settings WHERE package_id = ?`, pkg.PackageID); err != nil {
			return LibrarySettings{}, false, fmt.Errorf("pruning library settings for %s: %w", pkg.PackageID, err)
		}
		state, err := buildLibrarySettingsState(pkg, nil)
		return state, true, err
	}
	encoded, err := json.Marshal(pruned)
	if err != nil {
		return LibrarySettings{}, false, fmt.Errorf("encoding pruned library settings for %s: %w", pkg.PackageID, err)
	}
	nextRev := existing.Revision + 1
	if _, err := tx.ExecContext(ctx, `
		UPDATE rig_library_settings
		SET values_json = ?, revision = ?, updated_at = ?
		WHERE package_id = ?
	`, string(encoded), nextRev, nowStr, pkg.PackageID); err != nil {
		return LibrarySettings{}, false, fmt.Errorf("updating pruned library settings for %s: %w", pkg.PackageID, err)
	}
	nextRow := librarySettingsRow{
		PackageID:  pkg.PackageID,
		SettingsID: existing.SettingsID,
		ValuesJSON: string(encoded),
		Revision:   nextRev,
		UpdatedAt:  nowStr,
	}
	state, err := buildLibrarySettingsState(pkg, &nextRow)
	return state, true, err
}
