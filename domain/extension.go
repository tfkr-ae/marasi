package domain

import (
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

	// GetExtensionFiles returns all lib/asset files for extensionID ordered by path.
	GetExtensionFiles(extensionID uuid.UUID) ([]ExtensionFile, error)

	// HasExtensionFiles reports whether extensionID has any rows in extension_files.
	HasExtensionFiles(extensionID uuid.UUID) (bool, error)

	// EvaluateStoredPackage validates a stored packaged extension row and streams
	// its extension_files to recompute its canonical package digest without
	// retaining asset blobs in memory.
	EvaluateStoredPackage(extension *Extension) (*EvaluatedExtensionPackage, error)

	// DeleteExtensionByUUID removes the extension of id and its logs. It
	// fails with sql.ErrNoRows when there is none.
	DeleteExtensionByUUID(id uuid.UUID) error
}

// ErrExtensionNameTaken means another active legacy extension in the project has the name.
var ErrExtensionNameTaken = errors.New("extension name taken")

// ErrExtensionPackageInstalled means another active installation in the project already has the package_id.
var ErrExtensionPackageInstalled = errors.New("extension package already installed")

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
