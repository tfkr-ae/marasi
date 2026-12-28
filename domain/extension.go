package domain

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ExtensionRepository defines the interface for managing packaged extensions.
type ExtensionRepository interface {
	// GetExtensions retrieves all extensions available in the project.
	// It returns a slice of Extension pointers.
	GetExtensions() ([]*Extension, error)

	// GetExtensionByUUID retrieves a single extension by its UUID.
	// It returns an error if no extension with the specified UUID is found.
	GetExtensionByUUID(id uuid.UUID) (*Extension, error)

	// SetExtensionEnabledByUUID sets the enabled flag for a specific extension using its UUID.
	// It returns an error if the extension is not found.
	SetExtensionEnabledByUUID(id uuid.UUID, enabled bool) error

	// InsertPackageExtension stores a packaged extension row and its lib/asset
	// extension_files atomically. It fails with ErrExtensionPackageInstalled when
	// another active installed extension already holds the same package_id.
	InsertPackageExtension(extension *Extension, files []ExtensionFile) error

	// ReplacePackageExtension atomically replaces a packaged extension's snapshot
	// metadata, package columns, and extension_files while preserving its id,
	// logs, and owned documents.
	ReplacePackageExtension(extension *Extension, files []ExtensionFile) error

	// ReattachPackageExtension atomically reactivates a dormant (state = 'removed')
	// installation row with a package snapshot and its extension_files while
	// preserving id, installed_at, logs, and owned Documents.
	ReattachPackageExtension(extension *Extension, files []ExtensionFile) (*Extension, error)

	// GetExtensionFiles returns all lib/asset files for extensionID ordered by path.
	GetExtensionFiles(extensionID uuid.UUID) ([]ExtensionFile, error)

	// GetExtensionSnapshot returns the extension row of id and all its lib/asset
	// files as they stood at one moment, so a concurrent replacement cannot mix
	// two versions. It fails with sql.ErrNoRows when there is none.
	GetExtensionSnapshot(ctx context.Context, id uuid.UUID) (*Extension, []ExtensionFile, error)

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
	// owned by installation id.
	ComputeExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error)

	// GetExtensionImportedDataSummary returns the metadata-only summary of
	// project documents, attachment bytes, and distinct kinds owned by
	// installation id.
	GetExtensionImportedDataSummary(ctx context.Context, id uuid.UUID) (ExtensionImportedDataSummary, error)

	// ClearExtensionData atomically deletes all Documents (cascading
	// attachments) owned by ('extension', id) for installation id.
	ClearExtensionData(id uuid.UUID) error

	// MarkExtensionRemoved atomically removes all extension_files, clears
	// package code/manifest/index, disables the row, and marks state = 'removed'
	// while preserving id, package_id, name, and owned Documents.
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
// installation's stored project documents returned on GET /extensions/{id}
// when the installation is unactivated or has modified imported data.
type ExtensionImportedDataSummary struct {
	DocumentCount int64    `json:"document_count"`
	TotalBytes    int64    `json:"total_bytes"`
	Kinds         []string `json:"kinds"`
}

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

// Extension represents the domain model for a packaged extension installation in Marasi.
type Extension struct {
	ID           uuid.UUID      // Unique installation identifier for the extension.
	PackageID    *string        // Author-qualified package ID.
	Name         string         // Display name of the extension.
	Version      string         // Package version from manifest.json.
	Author       string         // Author name.
	Description  string         // Brief description of the extension's functionality.
	ManifestJSON *string        // Raw manifest.json content, nil when dormant (removed).
	IndexJSON    *string        // Raw index.json content, nil when absent or dormant.
	HooksLua     *string        // Raw hooks.lua content, nil when absent or dormant.
	RoutesLua    *string        // Raw routes.lua content, nil when absent or dormant.
	Enabled      bool           // Project desired enabled flag.
	State        ExtensionState // "installed" or "removed".
	InstalledAt  time.Time      // Timestamp of initial installation.
	UpdatedAt    time.Time      // Timestamp of the last update.
}
