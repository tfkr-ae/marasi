package domain

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ExtensionRepository defines the interface for managing Lua extensions.
// It provides methods for retrieving, updating, and managing extension source code and settings.
type ExtensionRepository interface {
	// GetExtensions retrieves all extensions available in the project.
	// It returns a slice of Extension pointers.
	GetExtensions() ([]*Extension, error)

	// GetExtensionByUUID retrieves a single extension by its UUID.
	// It returns an error if no extension with the specified UUID is found.
	GetExtensionByUUID(id uuid.UUID) (*Extension, error)

	// UpdateExtensionLuaCodeByUUID updates the Lua source code for a specific extension identified by its UUID.
	// It returns an error if the extension is not found.
	UpdateExtensionLuaCodeByUUID(id uuid.UUID, code string) error

	// GetExtensionSettingsByUUID retrieves the settings for a specific extension using its UUID.
	// Extension settings are returned as a map[string]any, allowing for flexible configuration.
	GetExtensionSettingsByUUID(id uuid.UUID) (map[string]any, error)

	// SetExtensionSettingsByUUID sets the settings for a specific extension using its UUID.
	// Extension settings are provided as a map[string]any.
	SetExtensionSettingsByUUID(id uuid.UUID, settings map[string]any) error

	// SetExtensionEnabledByUUID sets the enabled flag for a specific extension using its UUID.
	// It returns an error if the extension is not found.
	SetExtensionEnabledByUUID(id uuid.UUID, enabled bool) error

	// InsertExtension stores extension with no settings. It fails with
	// ErrExtensionNameTaken when another extension has its name.
	InsertExtension(extension *Extension) error

	// InsertPackageExtension stores a packaged extension row and its lib/asset
	// extension_files atomically. It fails with ErrExtensionPackageInstalled when
	// another active installed extension already holds the same package_id.
	InsertPackageExtension(extension *Extension, files []ExtensionFile) error

	// ReplacePackageExtension atomically replaces a packaged extension's snapshot
	// metadata, package columns, and extension_files while preserving its id,
	// settings, logs, and owned documents.
	ReplacePackageExtension(extension *Extension, files []ExtensionFile) error

	// ReattachPackageExtension atomically reactivates a dormant (state = 'removed')
	// installation row with a package snapshot and its extension_files while
	// preserving id, installed_at, settings, logs, and owned Documents.
	ReattachPackageExtension(extension *Extension, files []ExtensionFile) (*Extension, error)

	// GetExtensionFiles returns all lib/asset files for extensionID ordered by path.
	GetExtensionFiles(extensionID uuid.UUID) ([]ExtensionFile, error)

	// GetExtensionFile returns a single stored lib/asset file for extensionID by
	// normalized package path (e.g. "assets/index.html"), or sql.ErrNoRows if absent.
	GetExtensionFile(extensionID uuid.UUID, path string) (*ExtensionFile, error)

	// HasExtensionFiles reports whether extensionID has any rows in extension_files.
	HasExtensionFiles(extensionID uuid.UUID) (bool, error)

	// EvaluateStoredPackage validates a stored packaged extension row and streams
	// its extension_files to recompute its canonical package digest without
	// retaining asset blobs in memory. Cancelling ctx aborts streaming.
	EvaluateStoredPackage(ctx context.Context, extension *Extension) (*EvaluatedExtensionPackage, error)

	// ComputeExtensionDataFingerprint computes the canonical SHA-256 data
	// fingerprint over all Documents (including attachment hashes and metadata)
	// and any non-empty legacy settings owned by installation id.
	ComputeExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error)

	// GetExtensionImportedDataSummary returns the metadata-only summary of
	// project documents, attachment bytes, distinct kinds, and legacy settings
	// owned by installation id.
	GetExtensionImportedDataSummary(ctx context.Context, id uuid.UUID) (ExtensionImportedDataSummary, error)

	// ClearExtensionData atomically deletes all Documents (cascading
	// attachments) owned by ('extension', id) and clears legacy
	// extensions.settings to '{}' for installation id.
	ClearExtensionData(id uuid.UUID) error

	// MarkExtensionRemoved atomically removes all extension_files, clears
	// package code/manifest/index and legacy lua_content, disables the row,
	// and marks state = 'removed' while preserving id, package_id, settings,
	// and owned Documents.
	MarkExtensionRemoved(id uuid.UUID, removedAt time.Time) (*Extension, error)

	// PurgeExtensionByUUID atomically deletes all Documents (cascading
	// document_attachments) owned by ('extension', id) and deletes the
	// extension row itself (cascading extension_files and proxy logs). Works on
	// both active and dormant rows; fails with sql.ErrNoRows when absent.
	PurgeExtensionByUUID(id uuid.UUID) error

	// DeleteExtensionByUUID removes the extension of id and its logs. It
	// fails with sql.ErrNoRows when there is none.
	DeleteExtensionByUUID(id uuid.UUID) error
}

// ExtensionImportedDataSummary is the metadata-only summary of an extension
// installation's stored project documents and legacy settings returned on
// GET /extensions/{id} when the installation is unactivated or has modified
// imported data.
type ExtensionImportedDataSummary struct {
	DocumentCount     int64    `json:"document_count"`
	TotalBytes        int64    `json:"total_bytes"`
	Kinds             []string `json:"kinds"`
	HasLegacySettings bool     `json:"has_legacy_settings"`
}

// ErrExtensionNameTaken means another active legacy extension in the project has the name.
var ErrExtensionNameTaken = errors.New("extension name taken")

// ErrExtensionPackageInstalled means another active installation in the project already has the package_id.
var ErrExtensionPackageInstalled = errors.New("extension package already installed")

// ErrExtensionNotRemoved means reattach_from targeted an installation that is not dormant (state = 'removed').
var ErrExtensionNotRemoved = errors.New("extension is not removed")

// ErrExtensionPackageMismatch means reattach_from targeted a dormant row from a different package_id.
var ErrExtensionPackageMismatch = errors.New("extension package id mismatch")

// ExtensionState is the persistence lifecycle state of an extension row in a project.
type ExtensionState string

const (
	// ExtensionStateInstalled is an active installation in the project.
	ExtensionStateInstalled ExtensionState = "installed"
	// ExtensionStateRemoved is a dormant installation retained after uninstalling with delete_data=false.
	ExtensionStateRemoved ExtensionState = "removed"
)

// ExtensionStatus is the effective runtime status of an extension installation.
type ExtensionStatus string

const (
	ExtensionStatusUntrusted ExtensionStatus = "untrusted"
	ExtensionStatusDisabled  ExtensionStatus = "disabled"
	ExtensionStatusEnabled   ExtensionStatus = "enabled"
	ExtensionStatusError     ExtensionStatus = "error"
	ExtensionStatusRemoved   ExtensionStatus = "removed"
)

// ExtensionTrustReason explains why an extension installation is in untrusted status.
type ExtensionTrustReason string

const (
	TrustReasonNone                ExtensionTrustReason = ""
	TrustReasonUntrustedDigest     ExtensionTrustReason = "untrusted_digest"
	TrustReasonUnactivatedProject  ExtensionTrustReason = "unactivated_project"
	TrustReasonImportedDataChanged ExtensionTrustReason = "imported_data_changed"
)

// ExtensionFile represents one lib or asset file stored in extension_files for
// an embedded extension package.
type ExtensionFile struct {
	ExtensionID uuid.UUID
	Path        string
	Kind        ExtensionPackageFileKind
	Content     []byte
	MimeType    string
	SizeBytes   int64
}

// Extension represents the domain model for an extension installation in Marasi.
// It supports both legacy single-file Lua extensions and Phase 2 embedded
// extension packages.
type Extension struct {
	ID          uuid.UUID      // Unique installation identifier for the extension.
	Name        string         // Display/legacy name of the extension.
	SourceURL   string         // Legacy source URL (e.g., "marasi-internal").
	Author      string         // Author name.
	LuaContent  string         // Legacy single-file Lua source code.
	Enabled     bool           // Project desired enabled flag.
	Description string         // Brief description of the extension's functionality.
	Settings    map[string]any // Legacy user-defined settings.
	UpdatedAt   time.Time      // Timestamp of the last update.

	// Embedded package fields (nil/empty for legacy single-file extensions).
	PackageID    *string        // Author-qualified package ID, nil for legacy rows.
	Version      string         // Package version from manifest.json.
	ManifestJSON *string        // Raw manifest.json content, nil for legacy rows.
	IndexJSON    *string        // Raw index.json content, nil when absent.
	HooksLua     *string        // Raw hooks.lua content, nil when absent.
	RoutesLua    *string        // Raw routes.lua content, nil when absent.
	State        ExtensionState // "installed" or "removed".
	InstalledAt  time.Time      // Timestamp of initial installation.
}

// IsPackage reports whether e carries embedded extension package columns rather
// than being a legacy single-file extension.
func (e *Extension) IsPackage() bool {
	if e == nil {
		return false
	}
	return e.PackageID != nil || e.ManifestJSON != nil || e.IndexJSON != nil || e.HooksLua != nil || e.RoutesLua != nil
}
