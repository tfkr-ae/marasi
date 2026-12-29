package localstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// TrustedPackage records an approved canonical package digest and its
// granted permissions in the machine-local Trust registry.
type TrustedPackage struct {
	Digest             string                       `json:"digest"`
	PackageID          string                       `json:"package_id"`
	GrantedPermissions []domain.ExtensionPermission `json:"granted_permissions"`
	ApprovedAt         time.Time                    `json:"approved_at"`
}

type trustedPackageRow struct {
	Digest             string `db:"digest"`
	PackageID          string `db:"package_id"`
	GrantedPermissions string `db:"granted_permissions"`
	ApprovedAt         string `db:"approved_at"`
}

func (r trustedPackageRow) toTrustedPackage() (TrustedPackage, error) {
	var perms []domain.ExtensionPermission
	if err := json.Unmarshal([]byte(r.GrantedPermissions), &perms); err != nil {
		return TrustedPackage{}, fmt.Errorf("decoding granted permissions for %s: %w", r.Digest, err)
	}
	if perms == nil {
		perms = []domain.ExtensionPermission{}
	}
	approvedAt, err := parseTimestamp(r.ApprovedAt)
	if err != nil {
		return TrustedPackage{}, err
	}
	return TrustedPackage{
		Digest:             r.Digest,
		PackageID:          r.PackageID,
		GrantedPermissions: perms,
		ApprovedAt:         approvedAt,
	}, nil
}

// ListTrustedPackages returns all locally approved package digests ordered
// deterministically by approval timestamp and digest.
func (s *Store) ListTrustedPackages(ctx context.Context) ([]TrustedPackage, error) {
	var rows []trustedPackageRow
	if err := s.reader.SelectContext(ctx, &rows, `
		SELECT digest, package_id, granted_permissions, approved_at
		FROM trusted_packages
		ORDER BY approved_at ASC, digest ASC
	`); err != nil {
		return nil, fmt.Errorf("listing trusted packages: %w", err)
	}
	items := make([]TrustedPackage, 0, len(rows))
	for _, row := range rows {
		pkg, err := row.toTrustedPackage()
		if err != nil {
			return nil, err
		}
		items = append(items, pkg)
	}
	return items, nil
}

// GetTrustedPackage returns the trust record for digest, or ErrNotFound.
func (s *Store) GetTrustedPackage(ctx context.Context, digest string) (TrustedPackage, error) {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return TrustedPackage{}, err
	}
	var row trustedPackageRow
	err := s.reader.GetContext(ctx, &row, `
		SELECT digest, package_id, granted_permissions, approved_at
		FROM trusted_packages
		WHERE digest = ?
	`, digest)
	if errors.Is(err, sql.ErrNoRows) {
		return TrustedPackage{}, ErrNotFound
	}
	if err != nil {
		return TrustedPackage{}, fmt.Errorf("reading trusted package %s: %w", digest, err)
	}
	return row.toTrustedPackage()
}

// ApprovePackageDigest records digest as trusted with the given sorted,
// deduplicated permission grant. packageID may be empty for legacy single-file
// extensions.
func (s *Store) ApprovePackageDigest(ctx context.Context, digest, packageID string, permissions []domain.ExtensionPermission) (TrustedPackage, error) {
	var trusted TrustedPackage
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var err error
		trusted, err = approvePackageDigestTx(ctx, tx, digest, packageID, permissions)
		return err
	})
	if err != nil {
		return TrustedPackage{}, err
	}
	return trusted, nil
}

func approvePackageDigestTx(ctx context.Context, tx *sqlx.Tx, digest, packageID string, permissions []domain.ExtensionPermission) (TrustedPackage, error) {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return TrustedPackage{}, err
	}
	if packageID != "" {
		if err := domain.ValidatePackageID(packageID); err != nil {
			return TrustedPackage{}, err
		}
	}
	normalized := normalizePermissions(permissions)
	for _, perm := range normalized {
		if !domain.ValidExtensionPermission(perm) {
			return TrustedPackage{}, fmt.Errorf("%w: unknown permission %q", domain.ErrInvalidExtensionManifest, perm)
		}
	}
	permsJSON, err := json.Marshal(normalized)
	if err != nil {
		return TrustedPackage{}, fmt.Errorf("encoding granted permissions: %w", err)
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO trusted_packages (digest, package_id, granted_permissions, approved_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(digest) DO UPDATE SET
			package_id = excluded.package_id,
			granted_permissions = excluded.granted_permissions,
			approved_at = excluded.approved_at
	`, digest, packageID, string(permsJSON), formatTimestamp(now)); err != nil {
		return TrustedPackage{}, fmt.Errorf("approving package digest %s: %w", digest, err)
	}
	return TrustedPackage{
		Digest:             digest,
		PackageID:          packageID,
		GrantedPermissions: normalized,
		ApprovedAt:         now,
	}, nil
}

// RevokePackageDigest removes digest from trusted_packages, returning
// ErrNotFound when it was not present.
func (s *Store) RevokePackageDigest(ctx context.Context, digest string) error {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return err
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM trusted_packages WHERE digest = ?`, digest)
		if err != nil {
			return fmt.Errorf("revoking package digest %s: %w", digest, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading revoked package digest row count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func normalizePermissions(permissions []domain.ExtensionPermission) []domain.ExtensionPermission {
	if len(permissions) == 0 {
		return []domain.ExtensionPermission{}
	}
	out := slices.Clone(permissions)
	slices.Sort(out)
	return slices.Compact(out)
}

// ProjectActivation binds one extension installation inside one project file
// (canonical_path + project_id) to an approved package digest and its
// service-local data_fingerprint.
type ProjectActivation struct {
	CanonicalPath    string    `json:"canonical_path"`
	ProjectID        string    `json:"project_id"`
	InstallationUUID string    `json:"installation_uuid"`
	Digest           string    `json:"digest"`
	DataFingerprint  string    `json:"data_fingerprint"`
	ActivatedAt      time.Time `json:"activated_at"`
}

type projectActivationRow struct {
	CanonicalPath    string `db:"canonical_path"`
	ProjectID        string `db:"project_id"`
	InstallationUUID string `db:"installation_uuid"`
	Digest           string `db:"digest"`
	DataFingerprint  string `db:"data_fingerprint"`
	ActivatedAt      string `db:"activated_at"`
}

func (r projectActivationRow) toProjectActivation() (ProjectActivation, error) {
	activatedAt, err := parseTimestamp(r.ActivatedAt)
	if err != nil {
		return ProjectActivation{}, err
	}
	return ProjectActivation{
		CanonicalPath:    r.CanonicalPath,
		ProjectID:        r.ProjectID,
		InstallationUUID: r.InstallationUUID,
		Digest:           r.Digest,
		DataFingerprint:  r.DataFingerprint,
		ActivatedAt:      activatedAt,
	}, nil
}

// GetProjectActivation returns the activation for (canonicalPath, projectID, installationUUID),
// or ErrNotFound.
func (s *Store) GetProjectActivation(ctx context.Context, canonicalPath, projectID, installationUUID string) (ProjectActivation, error) {
	var row projectActivationRow
	err := s.reader.GetContext(ctx, &row, `
		SELECT canonical_path, project_id, installation_uuid, digest, data_fingerprint, activated_at
		FROM project_activations
		WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ?
	`, canonicalPath, projectID, installationUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectActivation{}, ErrNotFound
	}
	if err != nil {
		return ProjectActivation{}, fmt.Errorf("reading project activation: %w", err)
	}
	return row.toProjectActivation()
}

// ListProjectActivations returns all activations recorded for (canonicalPath, projectID)
// ordered by installation_uuid.
func (s *Store) ListProjectActivations(ctx context.Context, canonicalPath, projectID string) ([]ProjectActivation, error) {
	var rows []projectActivationRow
	if err := s.reader.SelectContext(ctx, &rows, `
		SELECT canonical_path, project_id, installation_uuid, digest, data_fingerprint, activated_at
		FROM project_activations
		WHERE canonical_path = ? AND project_id = ?
		ORDER BY installation_uuid ASC
	`, canonicalPath, projectID); err != nil {
		return nil, fmt.Errorf("listing project activations: %w", err)
	}
	items := make([]ProjectActivation, 0, len(rows))
	for _, row := range rows {
		act, err := row.toProjectActivation()
		if err != nil {
			return nil, err
		}
		items = append(items, act)
	}
	return items, nil
}

// UpsertProjectActivation stores or updates a per-project extension activation.
func (s *Store) UpsertProjectActivation(ctx context.Context, activation ProjectActivation) (ProjectActivation, error) {
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var err error
		activation, err = upsertProjectActivationTx(ctx, tx, activation)
		return err
	})
	if err != nil {
		return ProjectActivation{}, err
	}
	return activation, nil
}

func upsertProjectActivationTx(ctx context.Context, tx *sqlx.Tx, activation ProjectActivation) (ProjectActivation, error) {
	if strings.TrimSpace(activation.CanonicalPath) == "" ||
		strings.TrimSpace(activation.ProjectID) == "" ||
		strings.TrimSpace(activation.InstallationUUID) == "" {
		return ProjectActivation{}, errors.New("upserting project activation: canonical_path, project_id, and installation_uuid are required")
	}
	if err := domain.ValidatePackageDigest(activation.Digest); err != nil {
		return ProjectActivation{}, err
	}
	if err := domain.ValidatePackageDigest(activation.DataFingerprint); err != nil {
		return ProjectActivation{}, fmt.Errorf("validating data fingerprint: %w", err)
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO project_activations (
			canonical_path, project_id, installation_uuid, digest, data_fingerprint, activated_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(canonical_path, project_id, installation_uuid) DO UPDATE SET
			digest = excluded.digest,
			data_fingerprint = excluded.data_fingerprint,
			activated_at = excluded.activated_at
	`, activation.CanonicalPath, activation.ProjectID, activation.InstallationUUID, activation.Digest, activation.DataFingerprint, formatTimestamp(now)); err != nil {
		return ProjectActivation{}, fmt.Errorf("upserting project activation: %w", err)
	}
	activation.ActivatedAt = now
	return activation, nil
}

// UpdateProjectActivationFingerprint refreshes data_fingerprint for an active
// installation whose digest matches, returning ErrNotFound if no matching row exists.
func (s *Store) UpdateProjectActivationFingerprint(ctx context.Context, canonicalPath, projectID, installationUUID, digest, dataFingerprint string) error {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return err
	}
	if err := domain.ValidatePackageDigest(dataFingerprint); err != nil {
		return fmt.Errorf("validating data fingerprint: %w", err)
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE project_activations
			SET data_fingerprint = ?
			WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ? AND digest = ?
		`, dataFingerprint, canonicalPath, projectID, installationUUID, digest)
		if err != nil {
			return fmt.Errorf("updating project activation fingerprint: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading updated activation fingerprint count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// DeleteProjectActivation removes everything kept for one installation: its
// activation, the permissions of the version it replaced and its development
// mark. Removing an already-absent activation succeeds without error.
func (s *Store) DeleteProjectActivation(ctx context.Context, canonicalPath, projectID, installationUUID string) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM project_activations
			WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ?
		`, canonicalPath, projectID, installationUUID); err != nil {
			return fmt.Errorf("deleting project activation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM replaced_rig_permissions
			WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ?
		`, canonicalPath, projectID, installationUUID); err != nil {
			return fmt.Errorf("deleting replaced extension permissions: %w", err)
		}
		return setDevelopmentDigestTx(ctx, tx, canonicalPath, projectID, installationUUID, "")
	})
}

// PackageChange is what one install, replacement or approval changes for one
// installation. Zero fields change nothing.
type PackageChange struct {
	CanonicalPath    string
	ProjectID        string
	InstallationUUID string
	// Replaced removes the activation and the development mark of the version
	// that was replaced.
	Replaced bool
	// ReplacedPermissions are what was approved for the replaced version. Nil
	// means it was never approved, and keeps those of the last approved one.
	ReplacedPermissions []domain.ExtensionPermission
	// Digest is the package digest to activate with DataFingerprint.
	Digest          string
	DataFingerprint string
	// Development marks Digest as installed by a development push.
	Development bool
	// Approval also trusts Digest on this instance machine.
	Approval *PackageApproval
}

// PackageApproval is what is trusted along with a package digest.
type PackageApproval struct {
	PackageID   string
	Permissions []domain.ExtensionPermission
}

// ApplyPackageChange stores change in one transaction, so a failure leaves the
// activation, the replaced permissions, the development mark and the trust as
// they were.
func (s *Store) ApplyPackageChange(ctx context.Context, change PackageChange) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if change.Replaced {
			if err := replaceProjectActivationTx(ctx, tx, change); err != nil {
				return err
			}
		}
		if change.Digest == "" {
			return nil
		}
		if _, err := upsertProjectActivationTx(ctx, tx, ProjectActivation{
			CanonicalPath:    change.CanonicalPath,
			ProjectID:        change.ProjectID,
			InstallationUUID: change.InstallationUUID,
			Digest:           change.Digest,
			DataFingerprint:  change.DataFingerprint,
		}); err != nil {
			return err
		}
		if change.Development {
			if err := setDevelopmentDigestTx(ctx, tx, change.CanonicalPath, change.ProjectID, change.InstallationUUID, change.Digest); err != nil {
				return err
			}
		}
		if change.Approval == nil {
			return nil
		}
		_, err := approvePackageDigestTx(ctx, tx, change.Digest, change.Approval.PackageID, change.Approval.Permissions)
		return err
	})
}

func replaceProjectActivationTx(ctx context.Context, tx *sqlx.Tx, change PackageChange) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM project_activations
		WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ?
	`, change.CanonicalPath, change.ProjectID, change.InstallationUUID); err != nil {
		return fmt.Errorf("deleting project activation: %w", err)
	}
	if err := setDevelopmentDigestTx(ctx, tx, change.CanonicalPath, change.ProjectID, change.InstallationUUID, ""); err != nil {
		return err
	}
	if change.ReplacedPermissions == nil {
		return nil
	}
	encoded, err := json.Marshal(normalizePermissions(change.ReplacedPermissions))
	if err != nil {
		return fmt.Errorf("encoding replaced extension permissions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO replaced_rig_permissions (canonical_path, project_id, installation_uuid, permissions)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(canonical_path, project_id, installation_uuid) DO UPDATE SET permissions = excluded.permissions
	`, change.CanonicalPath, change.ProjectID, change.InstallationUUID, string(encoded)); err != nil {
		return fmt.Errorf("saving replaced extension permissions: %w", err)
	}
	return nil
}

// GetReplacedPermissions returns the permissions of the last approved version
// that was replaced in an installation, or ErrNotFound when there is none. An
// approved version without permissions gives an empty, non-nil slice.
func (s *Store) GetReplacedPermissions(ctx context.Context, canonicalPath, projectID, installationUUID string) ([]domain.ExtensionPermission, error) {
	var encoded string
	err := s.reader.GetContext(ctx, &encoded, `
		SELECT permissions
		FROM replaced_rig_permissions
		WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ?
	`, canonicalPath, projectID, installationUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading replaced extension permissions: %w", err)
	}
	permissions := []domain.ExtensionPermission{}
	if err := json.Unmarshal([]byte(encoded), &permissions); err != nil {
		return nil, fmt.Errorf("decoding replaced extension permissions: %w", err)
	}
	return permissions, nil
}

// SetDevelopmentDigest marks digest as the version a development push put into
// an installation. An empty digest removes the mark.
func (s *Store) SetDevelopmentDigest(ctx context.Context, canonicalPath, projectID, installationUUID, digest string) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		return setDevelopmentDigestTx(ctx, tx, canonicalPath, projectID, installationUUID, digest)
	})
}

func setDevelopmentDigestTx(ctx context.Context, tx *sqlx.Tx, canonicalPath, projectID, installationUUID, digest string) error {
	if digest == "" {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM development_installations
			WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ?
		`, canonicalPath, projectID, installationUUID); err != nil {
			return fmt.Errorf("deleting development mark: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO development_installations (canonical_path, project_id, installation_uuid, digest)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(canonical_path, project_id, installation_uuid) DO UPDATE SET digest = excluded.digest
	`, canonicalPath, projectID, installationUUID, digest); err != nil {
		return fmt.Errorf("saving development mark: %w", err)
	}
	return nil
}

// IsDevelopmentDigest reports whether a development push put digest into an
// installation. It is false for any other digest, such as one that a project
// file changed outside Marasi holds.
func (s *Store) IsDevelopmentDigest(ctx context.Context, canonicalPath, projectID, installationUUID, digest string) (bool, error) {
	var found bool
	if err := s.reader.GetContext(ctx, &found, `
		SELECT EXISTS (
			SELECT 1 FROM development_installations
			WHERE canonical_path = ? AND project_id = ? AND installation_uuid = ? AND digest = ?
		)
	`, canonicalPath, projectID, installationUUID, digest); err != nil {
		return false, fmt.Errorf("reading development mark: %w", err)
	}
	return found, nil
}

// MigrateProjectActivationPath rekeys everything kept per installation for
// (oldCanonicalPath, projectID) to newCanonicalPath when a project file is
// renamed.
func (s *Store) MigrateProjectActivationPath(ctx context.Context, oldCanonicalPath, newCanonicalPath, projectID string) error {
	if oldCanonicalPath == newCanonicalPath {
		return nil
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE OR REPLACE project_activations
			SET canonical_path = ?
			WHERE canonical_path = ? AND project_id = ?
		`, newCanonicalPath, oldCanonicalPath, projectID); err != nil {
			return fmt.Errorf("migrating project activation path: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE OR REPLACE replaced_rig_permissions
			SET canonical_path = ?
			WHERE canonical_path = ? AND project_id = ?
		`, newCanonicalPath, oldCanonicalPath, projectID); err != nil {
			return fmt.Errorf("migrating replaced extension permissions path: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE OR REPLACE development_installations
			SET canonical_path = ?
			WHERE canonical_path = ? AND project_id = ?
		`, newCanonicalPath, oldCanonicalPath, projectID); err != nil {
			return fmt.Errorf("migrating development mark path: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE OR REPLACE workshop_hook_trust
			SET canonical_path = ?
			WHERE canonical_path = ? AND project_id = ?
		`, newCanonicalPath, oldCanonicalPath, projectID); err != nil {
			return fmt.Errorf("migrating workshop hook trust path: %w", err)
		}
		return nil
	})
}

// TrustedCheckpointScript records a locally approved Checkpoint script SHA-256 digest.
type TrustedCheckpointScript struct {
	Digest     string    `json:"digest"`
	ApprovedAt time.Time `json:"approved_at"`
}

type trustedCheckpointScriptRow struct {
	Digest     string `db:"digest"`
	ApprovedAt string `db:"approved_at"`
}

func (r trustedCheckpointScriptRow) toTrustedCheckpointScript() (TrustedCheckpointScript, error) {
	approvedAt, err := parseTimestamp(r.ApprovedAt)
	if err != nil {
		return TrustedCheckpointScript{}, err
	}
	return TrustedCheckpointScript{
		Digest:     r.Digest,
		ApprovedAt: approvedAt,
	}, nil
}

// ListTrustedCheckpointScripts returns all locally approved Checkpoint script
// digests ordered by approval timestamp and digest.
func (s *Store) ListTrustedCheckpointScripts(ctx context.Context) ([]TrustedCheckpointScript, error) {
	var rows []trustedCheckpointScriptRow
	if err := s.reader.SelectContext(ctx, &rows, `
		SELECT digest, approved_at
		FROM trusted_checkpoint_scripts
		ORDER BY approved_at ASC, digest ASC
	`); err != nil {
		return nil, fmt.Errorf("listing trusted checkpoint scripts: %w", err)
	}
	items := make([]TrustedCheckpointScript, 0, len(rows))
	for _, row := range rows {
		item, err := row.toTrustedCheckpointScript()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// IsCheckpointScriptTrusted reports whether digest is in trusted_checkpoint_scripts.
func (s *Store) IsCheckpointScriptTrusted(ctx context.Context, digest string) (bool, error) {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return false, err
	}
	var count int
	if err := s.reader.GetContext(ctx, &count, `
		SELECT COUNT(*) FROM trusted_checkpoint_scripts WHERE digest = ?
	`, digest); err != nil {
		return false, fmt.Errorf("checking trusted checkpoint script %s: %w", digest, err)
	}
	return count > 0, nil
}

// TrustCheckpointScript records a Checkpoint script SHA-256 digest as trusted.
func (s *Store) TrustCheckpointScript(ctx context.Context, digest string) (TrustedCheckpointScript, error) {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return TrustedCheckpointScript{}, err
	}
	now := time.Now().UTC()
	nowStr := formatTimestamp(now)
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO trusted_checkpoint_scripts (digest, approved_at)
			VALUES (?, ?)
			ON CONFLICT(digest) DO UPDATE SET approved_at = excluded.approved_at
		`, digest, nowStr); err != nil {
			return fmt.Errorf("trusting checkpoint script %s: %w", digest, err)
		}
		return nil
	})
	if err != nil {
		return TrustedCheckpointScript{}, err
	}
	return TrustedCheckpointScript{
		Digest:     digest,
		ApprovedAt: now,
	}, nil
}

// RevokeCheckpointScript removes digest from trusted_checkpoint_scripts,
// returning ErrNotFound when absent.
func (s *Store) RevokeCheckpointScript(ctx context.Context, digest string) error {
	if err := domain.ValidatePackageDigest(digest); err != nil {
		return err
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM trusted_checkpoint_scripts WHERE digest = ?`, digest)
		if err != nil {
			return fmt.Errorf("revoking checkpoint script %s: %w", digest, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading revoked checkpoint script count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}
