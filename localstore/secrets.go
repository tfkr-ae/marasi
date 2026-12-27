package localstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// ExtensionSecretMetadata describes a configured local extension secret without
// exposing its raw value.
type ExtensionSecretMetadata struct {
	Key       string    `json:"key"`
	UpdatedAt time.Time `json:"updated_at"`
}

type secretMetadataRow struct {
	Key       string `db:"secret_key"`
	UpdatedAt string `db:"updated_at"`
}

// ListExtensionSecrets returns the configured secret keys and update timestamps
// for packageID ordered by key. Secret values are never selected or returned.
func (s *Store) ListExtensionSecrets(ctx context.Context, packageID string) ([]ExtensionSecretMetadata, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return nil, err
	}
	var rows []secretMetadataRow
	if err := s.reader.SelectContext(ctx, &rows, `
		SELECT secret_key, updated_at
		FROM extension_secrets
		WHERE package_id = ?
		ORDER BY secret_key ASC
	`, packageID); err != nil {
		return nil, fmt.Errorf("listing extension secrets for %s: %w", packageID, err)
	}
	items := make([]ExtensionSecretMetadata, 0, len(rows))
	for _, row := range rows {
		updatedAt, err := parseTimestamp(row.UpdatedAt)
		if err != nil {
			return nil, err
		}
		items = append(items, ExtensionSecretMetadata{
			Key:       row.Key,
			UpdatedAt: updatedAt,
		})
	}
	return items, nil
}

// SetExtensionSecret stores or updates a non-portable local secret for
// (packageID, key) and returns its metadata without the secret value.
func (s *Store) SetExtensionSecret(ctx context.Context, packageID, key, value string) (ExtensionSecretMetadata, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return ExtensionSecretMetadata{}, err
	}
	if err := domain.ValidateSecretKey(key); err != nil {
		return ExtensionSecretMetadata{}, err
	}
	if len(value) == 0 || len(value) > domain.MaxExtensionSecretValueBytes {
		return ExtensionSecretMetadata{}, fmt.Errorf("%w: secret value must be between 1 and %d bytes", ErrInvalidSecretValue, domain.MaxExtensionSecretValueBytes)
	}

	now := time.Now().UTC()
	nowStr := formatTimestamp(now)
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extension_secrets (package_id, secret_key, secret_value, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(package_id, secret_key) DO UPDATE SET
				secret_value = excluded.secret_value,
				updated_at = excluded.updated_at
		`, packageID, key, value, nowStr); err != nil {
			return fmt.Errorf("storing extension secret %s/%s: %w", packageID, key, err)
		}
		return nil
	})
	if err != nil {
		return ExtensionSecretMetadata{}, err
	}
	return ExtensionSecretMetadata{
		Key:       key,
		UpdatedAt: now,
	}, nil
}

// DeleteExtensionSecret deletes the local secret for (packageID, key),
// returning ErrNotFound when no matching secret exists.
func (s *Store) DeleteExtensionSecret(ctx context.Context, packageID, key string) error {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return err
	}
	if err := domain.ValidateSecretKey(key); err != nil {
		return err
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			DELETE FROM extension_secrets
			WHERE package_id = ? AND secret_key = ?
		`, packageID, key)
		if err != nil {
			return fmt.Errorf("deleting extension secret %s/%s: %w", packageID, key, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading deleted extension secret count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// GetExtensionSecretValue returns the raw local secret value for runtime
// execution. Control API GET handlers must never expose this value.
func (s *Store) GetExtensionSecretValue(ctx context.Context, packageID, key string) (string, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return "", err
	}
	if err := domain.ValidateSecretKey(key); err != nil {
		return "", err
	}
	var value string
	err := s.reader.GetContext(ctx, &value, `
		SELECT secret_value
		FROM extension_secrets
		WHERE package_id = ? AND secret_key = ?
	`, packageID, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("reading extension secret %s/%s: %w", packageID, key, err)
	}
	return value, nil
}
