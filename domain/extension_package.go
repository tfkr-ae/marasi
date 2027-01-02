package domain

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"mime"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// ExtensionPackageDigestDomain prefixes the canonical SHA-256 package digest
	// (docs/adr/2026-12-27-extension-trust-binds-digest-project-and-data-fingerprint.md).
	ExtensionPackageDigestDomain = "marasi-rig-v1\n"
	// ExtensionDataFingerprintDomain prefixes the legacy v1 canonical SHA-256
	// fingerprint over a rig installation's owned documents and attachments, and
	// the empty-rig fingerprint when a rig owns no documents.
	ExtensionDataFingerprintDomain = "marasi-rig-data-v1\n"
	// ExtensionDataFingerprintV2Domain prefixes the v2 canonical SHA-256
	// fingerprint over a rig installation's owned documents and attachments,
	// hashing each document's body SHA-256 digest and each attachment's data
	// SHA-256 digest so local writes avoid re-reading untouched bodies and BLOBs.
	ExtensionDataFingerprintV2Domain = "marasi-rig-data-v2\n"
	// ExtensionTokenDomain prefixes the opaque rig precondition token hash.
	ExtensionTokenDomain = "marasi-rig-token-v1\n"

	// MaxExtensionArchiveFiles is the maximum number of regular files allowed
	// in one .marasi-ext archive.
	MaxExtensionArchiveFiles = 256
	// maxExtensionArchiveEntries bounds total zip central-directory entries
	// (files plus explicit directory entries) to prevent directory-only bombs.
	maxExtensionArchiveEntries = MaxExtensionArchiveFiles * 2
	// MaxExtensionArchiveFileBytes is the maximum uncompressed size of one
	// file in a .marasi-ext archive (10 MiB).
	MaxExtensionArchiveFileBytes = 10 << 20
	// MaxExtensionArchiveTotalBytes is the maximum total uncompressed bytes
	// across all files in a .marasi-ext archive (25 MiB).
	MaxExtensionArchiveTotalBytes = 25 << 20
	// MaxExtensionArchiveUploadBytes bounds the HTTP upload body for a
	// .marasi-ext archive, leaving 1 MiB of slack for uncompressed zip framing.
	MaxExtensionArchiveUploadBytes = MaxExtensionArchiveTotalBytes + (1 << 20)

	// MaxExtensionNameRunes is the maximum rune length of a manifest name.
	MaxExtensionNameRunes = 64
	// MaxExtensionVersionRunes is the maximum rune length of a manifest version.
	MaxExtensionVersionRunes = 32
	// MaxExtensionSecretValueBytes bounds the byte length of one local
	// extension secret value (64 KiB).
	MaxExtensionSecretValueBytes = 64 << 10
)

// ExtensionPermission names one capability an extension package may request.
type ExtensionPermission string

// Known extension permission taxonomy values (symmetric 14-permission model).
const (
	PermissionHooksRead      ExtensionPermission = "hooks:read"
	PermissionHooksWrite     ExtensionPermission = "hooks:write"
	PermissionTrafficRead    ExtensionPermission = "traffic:read"
	PermissionTrafficWrite   ExtensionPermission = "traffic:write"
	PermissionLogbookRead    ExtensionPermission = "logbook:read"
	PermissionLogbookWrite   ExtensionPermission = "logbook:write"
	PermissionLaunchpadRead  ExtensionPermission = "launchpad:read"
	PermissionLaunchpadWrite ExtensionPermission = "launchpad:write"
	PermissionScopeRead      ExtensionPermission = "scope:read"
	PermissionScopeWrite     ExtensionPermission = "scope:write"
	PermissionWaypointsRead  ExtensionPermission = "waypoints:read"
	PermissionWaypointsWrite ExtensionPermission = "waypoints:write"
	PermissionNetwork        ExtensionPermission = "network"
	PermissionUINavigate     ExtensionPermission = "ui:navigate"
)

// ExtensionPermissionInfo describes one capability in the extension permission
// taxonomy, including its category, human-readable description, and whether
// granting it warrants an exfiltration warning.
type ExtensionPermissionInfo struct {
	Key                 ExtensionPermission `json:"key"`
	Category            string              `json:"category"`
	Description         string              `json:"description"`
	ExfiltrationWarning bool                `json:"exfiltration_warning"`
}

var extensionPermissionCatalog = []ExtensionPermissionInfo{
	{
		Key:                 PermissionHooksRead,
		Category:            "hooks",
		Description:         "Observe in-scope traffic in hooks and attach rig-scoped metadata and highlights.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionHooksWrite,
		Category:            "hooks",
		Description:         "Modify, drop, or skip in-scope requests, responses, WebSocket messages, and stream messages in hooks.",
		ExfiltrationWarning: true,
	},
	{
		Key:                 PermissionTrafficRead,
		Category:            "traffic",
		Description:         "Read stored request/response pairs, metadata, notes, WebSocket connections/messages, and stream messages in the open project.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionTrafficWrite,
		Category:            "traffic",
		Description:         "Update metadata, notes, and highlights on stored request/response pairs in the open project.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionLogbookRead,
		Category:            "logbook",
		Description:         "Read test cases and findings in the open project.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionLogbookWrite,
		Category:            "logbook",
		Description:         "Create, update, delete, and link test cases and findings in the open project.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionLaunchpadRead,
		Category:            "launchpad",
		Description:         "Read launchpads and launchpad entries in the open project.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionLaunchpadWrite,
		Category:            "launchpad",
		Description:         "Create, organize, and manage launchpads and launchpad entries in the open project.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionScopeRead,
		Category:            "scope",
		Description:         "Inspect scope rules, default policy, and check whether URLs are in scope.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionScopeWrite,
		Category:            "scope",
		Description:         "Add, update, and remove scope rules owned by this rig.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionWaypointsRead,
		Category:            "waypoints",
		Description:         "Inspect project waypoints, read the hosts text, and resolve waypoint destinations.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionWaypointsWrite,
		Category:            "waypoints",
		Description:         "Add, update, remove, and replace project waypoints.",
		ExfiltrationWarning: false,
	},
	{
		Key:                 PermissionNetwork,
		Category:            "network",
		Description:         "Send outbound network requests and trigger live launches (excluding the control listener).",
		ExfiltrationWarning: true,
	},
	{
		Key:                 PermissionUINavigate,
		Category:            "ui",
		Description:         "Ask clients to navigate to views or items in the interface.",
		ExfiltrationWarning: false,
	},
}

// ExtensionPermissionCatalog returns a fresh copy of the canonical 14-key
// extension permission catalog with metadata for each permission.
func ExtensionPermissionCatalog() []ExtensionPermissionInfo {
	return slices.Clone(extensionPermissionCatalog)
}

// LookupExtensionPermission returns the catalog metadata for p, if p belongs
// to the known permission taxonomy.
func LookupExtensionPermission(p ExtensionPermission) (ExtensionPermissionInfo, bool) {
	for _, info := range extensionPermissionCatalog {
		if info.Key == p {
			return info, true
		}
	}
	return ExtensionPermissionInfo{}, false
}

// ValidExtensionPermission reports whether p belongs to the known permission taxonomy.
func ValidExtensionPermission(p ExtensionPermission) bool {
	_, ok := LookupExtensionPermission(p)
	return ok
}

// ExtensionActionTarget names the entity a manifest action operates on.
type ExtensionActionTarget string

// Allowed action target values in manifest.json.
const (
	ExtensionActionOnPair     ExtensionActionTarget = "pair"
	ExtensionActionOnFinding  ExtensionActionTarget = "finding"
	ExtensionActionOnTestCase ExtensionActionTarget = "test_case"
	ExtensionActionOnProject  ExtensionActionTarget = "project"
)

// ExtensionActionTargets returns a fresh copy of the canonical action targets.
func ExtensionActionTargets() []ExtensionActionTarget {
	return []ExtensionActionTarget{
		ExtensionActionOnPair,
		ExtensionActionOnFinding,
		ExtensionActionOnTestCase,
		ExtensionActionOnProject,
	}
}

// ValidExtensionActionTarget reports whether target is an allowed action target.
func ValidExtensionActionTarget(target ExtensionActionTarget) bool {
	switch target {
	case ExtensionActionOnPair,
		ExtensionActionOnFinding,
		ExtensionActionOnTestCase,
		ExtensionActionOnProject:
		return true
	default:
		return false
	}
}

// ExtensionHook names one canonical proxy hook exported by hooks.lua.
type ExtensionHook string

// Canonical hook names exported by an extension package's hooks.lua module.
const (
	ExtensionHookRequest       ExtensionHook = "request"
	ExtensionHookResponse      ExtensionHook = "response"
	ExtensionHookWSMessage     ExtensionHook = "ws_message"
	ExtensionHookStreamMessage ExtensionHook = "stream_message"
)

// ExtensionLifecycleOnLoad is the reserved startup lifecycle hook key exported
// by an extension package's routes.lua module. It is not externally callable
// via rig_call / POST /rigs/{id}/fn/{name}.
const ExtensionLifecycleOnLoad = "on_load"

// CanonicalExtensionHooks returns a fresh copy of the canonical hook names
// supported in extension packages.
func CanonicalExtensionHooks() []ExtensionHook {
	return []ExtensionHook{
		ExtensionHookRequest,
		ExtensionHookResponse,
		ExtensionHookWSMessage,
		ExtensionHookStreamMessage,
	}
}

// ValidExtensionHook reports whether name is one of the canonical extension hook names.
func ValidExtensionHook(name ExtensionHook) bool {
	switch name {
	case ExtensionHookRequest,
		ExtensionHookResponse,
		ExtensionHookWSMessage,
		ExtensionHookStreamMessage:
		return true
	default:
		return false
	}
}

// ExtensionPackageFileKind classifies a package file stored outside top-level
// metadata columns.
type ExtensionPackageFileKind string

// Kinds of package files stored in extension_files.
const (
	ExtensionFileKindLib   ExtensionPackageFileKind = "lib"
	ExtensionFileKindAsset ExtensionPackageFileKind = "asset"
)

// Sentinel errors returned when validating extension packages, archives, IDs,
// digests, and secret keys.
var (
	// ErrInvalidPackageID means a package ID does not match the author/slug grammar.
	ErrInvalidPackageID = errors.New("invalid package id")
	// ErrInvalidPackageDigest means a digest is not a 64-character lowercase hex SHA-256.
	ErrInvalidPackageDigest = errors.New("invalid package digest")
	// ErrInvalidSecretKey means a secret key violates the key grammar.
	ErrInvalidSecretKey = errors.New("invalid secret key")
	// ErrInvalidRouteName means a rig route name violates the route name grammar.
	ErrInvalidRouteName = errors.New("invalid rig route name")
	// ErrInvalidExtensionArchive means a .marasi-rig archive is malformed or violates safety rules.
	ErrInvalidExtensionArchive = errors.New("invalid rig archive")
	// ErrExtensionArchiveTooLarge means an archive or one of its files exceeds size limits.
	ErrExtensionArchiveTooLarge = errors.New("rig archive exceeds size limit")
	// ErrInvalidExtensionManifest means manifest.json is missing, malformed, or fails validation.
	ErrInvalidExtensionManifest = errors.New("invalid rig manifest")
	// ErrInvalidExtensionIndex means index.json is missing when required, malformed, or inconsistent with manifest actions.
	ErrInvalidExtensionIndex = errors.New("invalid rig index")
	// ErrIncompatibleAPILevel means a package's min_api_level exceeds the running control API level.
	ErrIncompatibleAPILevel = errors.New("rig requires a newer API level")
)

var (
	packageIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}/[a-z0-9][a-z0-9._-]{0,63}$`)
	// manifestKeyPattern is for the secret and setting keys a manifest declares.
	manifestKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	routeNamePattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	digestPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidatePackageID validates an author-qualified extension package ID.
func ValidatePackageID(id string) error {
	if !packageIDPattern.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidPackageID, id)
	}
	return nil
}

// ParsePackageID splits and validates an author-qualified extension package ID.
func ParsePackageID(id string) (author, slug string, err error) {
	if err := ValidatePackageID(id); err != nil {
		return "", "", err
	}
	author, slug, _ = strings.Cut(id, "/")
	return author, slug, nil
}

// FormatPackageID joins author and slug and validates the resulting package ID.
func FormatPackageID(author, slug string) (string, error) {
	if strings.ContainsRune(author, '/') || strings.ContainsRune(slug, '/') {
		return "", fmt.Errorf("%w: %q/%q", ErrInvalidPackageID, author, slug)
	}
	id := author + "/" + slug
	if err := ValidatePackageID(id); err != nil {
		return "", err
	}
	return id, nil
}

// ValidatePackageDigest validates a lowercase 64-character hex SHA-256 digest.
func ValidatePackageDigest(digest string) error {
	if !digestPattern.MatchString(digest) {
		return fmt.Errorf("%w: %q", ErrInvalidPackageDigest, digest)
	}
	return nil
}

// ValidateSecretKey validates an extension secret key name.
func ValidateSecretKey(key string) error {
	if !manifestKeyPattern.MatchString(key) {
		return fmt.Errorf("%w: %q", ErrInvalidSecretKey, key)
	}
	return nil
}

// ValidateExtensionRouteName validates an extension route name against
// ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$.
func ValidateExtensionRouteName(name string) error {
	if !routeNamePattern.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidRouteName, name)
	}
	return nil
}

// ExtensionValidationDiagnostic describes one structured error or warning
// emitted when validating an extension package.
type ExtensionValidationDiagnostic struct {
	File    string `json:"file"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ExtensionValidationResult is the structured outcome of dry-run validating
// an extension package.
type ExtensionValidationResult struct {
	Valid  bool            `json:"valid"`
	Digest string          `json:"digest,omitempty"`
	Index  *ExtensionIndex `json:"index,omitempty"`
	// Manifest is the parsed manifest.json, or nil when it is not valid. It
	// tells a client which package an upload is before installing it.
	Manifest *ExtensionManifest              `json:"manifest,omitempty"`
	Errors   []ExtensionValidationDiagnostic `json:"errors"`
	Warnings []ExtensionValidationDiagnostic `json:"warnings"`
}

// ExtensionAction declares one user-invocable action in manifest.json.
type ExtensionAction struct {
	ID      string                `json:"id"`
	Label   string                `json:"label"`
	On      ExtensionActionTarget `json:"on"`
	Route   string                `json:"route"`
	Confirm bool                  `json:"confirm,omitempty"`
}

// ExtensionSecretSpec declares one local secret an extension package expects.
type ExtensionSecretSpec struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// ExtensionManifest is the validated content of manifest.json in an extension package.
type ExtensionManifest struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Version     string                `json:"version"`
	Description string                `json:"description,omitempty"`
	Author      string                `json:"author,omitempty"`
	Permissions []ExtensionPermission `json:"permissions,omitempty"`
	Actions     []ExtensionAction     `json:"actions,omitempty"`
	Secrets     []ExtensionSecretSpec `json:"secrets,omitempty"`
	Settings    ExtensionSettings     `json:"settings,omitempty"`
	Clients     json.RawMessage       `json:"clients,omitempty"`
	MinAPILevel *int                  `json:"min_api_level,omitempty"`
}

// CompatibleWithAPILevel reports whether m can run on an instance serving apiLevel.
func (m ExtensionManifest) CompatibleWithAPILevel(apiLevel int) bool {
	return m.MinAPILevel == nil || *m.MinAPILevel <= apiLevel
}

// SortedPermissions returns a deterministically sorted copy of m.Permissions.
func (m ExtensionManifest) SortedPermissions() []ExtensionPermission {
	if len(m.Permissions) == 0 {
		return []ExtensionPermission{}
	}
	out := slices.Clone(m.Permissions)
	slices.Sort(out)
	return out
}

// HasHookPermission reports whether m declares hooks:read or hooks:write.
func (m ExtensionManifest) HasHookPermission() bool {
	for _, perm := range m.Permissions {
		if perm == PermissionHooksRead || perm == PermissionHooksWrite {
			return true
		}
	}
	return false
}

// ExtensionIndexRoute describes one exported extension route in index.json.
type ExtensionIndexRoute struct {
	ReadOnly    bool   `json:"readonly"`
	Description string `json:"description,omitempty"`
}

// ExtensionIndex is the validated content of index.json in an extension package.
type ExtensionIndex struct {
	Hooks  []ExtensionHook                `json:"hooks"`
	Routes map[string]ExtensionIndexRoute `json:"routes"`
	OnLoad bool                           `json:"on_load,omitempty"`
}

// ExtensionManifestSchema returns a valid JSON Schema (draft 2020-12) describing
// an extension package's manifest.json.
func ExtensionManifestSchema() map[string]any {
	catalog := ExtensionPermissionCatalog()
	permEnum := make([]string, len(catalog))
	for i, info := range catalog {
		permEnum[i] = string(info.Key)
	}
	targets := ExtensionActionTargets()
	targetEnum := make([]string, len(targets))
	for i, t := range targets {
		targetEnum[i] = string(t)
	}
	return map[string]any{
		"$schema":              jsonSchemaDraft,
		"$id":                  "https://marasi.app/schemas/rig-manifest.schema.json",
		"title":                "Marasi Rig Manifest",
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"id", "name", "version"},
		"properties": map[string]any{
			"id": map[string]any{
				"type":        "string",
				"pattern":     packageIDPattern.String(),
				"description": "Author-qualified package ID in author/slug form.",
			},
			"name": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   MaxExtensionNameRunes,
				"pattern":     `.*\S.*`,
				"description": "Human-readable rig name.",
			},
			"version": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   MaxExtensionVersionRunes,
				"pattern":     `^\S(?:.*\S)?$`,
				"description": "Trimmed rig version string.",
			},
			"description": map[string]any{
				"type":        "string",
				"description": "Short summary of what the rig does.",
			},
			"author": map[string]any{
				"type":        "string",
				"description": "Author display name.",
			},
			"permissions": map[string]any{
				"type":        "array",
				"uniqueItems": true,
				"items": map[string]any{
					"type": "string",
					"enum": permEnum,
				},
			},
			"actions": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"id", "label", "on", "route"},
					"properties": map[string]any{
						"id": map[string]any{
							"type":      "string",
							"minLength": 1,
							"pattern":   `^\S(?:.*\S)?$`,
						},
						"label": map[string]any{
							"type":      "string",
							"minLength": 1,
							"pattern":   `.*\S.*`,
						},
						"on": map[string]any{
							"type": "string",
							"enum": targetEnum,
						},
						"route": map[string]any{
							"type":    "string",
							"pattern": routeNamePattern.String(),
						},
						"confirm": map[string]any{
							"type": "boolean",
						},
					},
				},
			},
			"secrets": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"key", "label"},
					"properties": map[string]any{
						"key": map[string]any{
							"type":    "string",
							"pattern": manifestKeyPattern.String(),
						},
						"label": map[string]any{
							"type":      "string",
							"minLength": 1,
							"pattern":   `.*\S.*`,
						},
						"description": map[string]any{
							"type": "string",
						},
						"required": map[string]any{
							"type": "boolean",
						},
					},
				},
			},
			"settings": extensionSettingsSchema(),
			"clients": map[string]any{
				"type":                 "object",
				"additionalProperties": true,
				"description":          "Optional client-specific UI metadata.",
			},
			"min_api_level": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"description": "Minimum Marasi control API level required by the rig.",
			},
		},
	}
}

// ExtensionIndexSchema returns a valid JSON Schema (draft 2020-12) describing
// an extension package's index.json.
func ExtensionIndexSchema() map[string]any {
	hooks := CanonicalExtensionHooks()
	hookEnum := make([]string, len(hooks))
	for i, h := range hooks {
		hookEnum[i] = string(h)
	}
	return map[string]any{
		"$schema":              jsonSchemaDraft,
		"$id":                  "https://marasi.app/schemas/rig-index.schema.json",
		"title":                "Marasi Rig Index",
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"hooks": map[string]any{
				"type":        "array",
				"uniqueItems": true,
				"items": map[string]any{
					"type": "string",
					"enum": hookEnum,
				},
			},
			"routes": map[string]any{
				"type": "object",
				"propertyNames": map[string]any{
					"pattern": routeNamePattern.String(),
				},
				"additionalProperties": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"readonly": map[string]any{
							"type": "boolean",
						},
						"description": map[string]any{
							"type": "string",
						},
					},
				},
			},
			"on_load": map[string]any{
				"type":        "boolean",
				"description": "Whether routes.lua exports an on_load startup lifecycle hook.",
			},
		},
	}
}

// ExtensionPackage is a validated extension package unpacked from a .marasi-ext
// archive or reconstructed from project storage.
type ExtensionPackage struct {
	Digest       string
	Manifest     ExtensionManifest
	ManifestJSON []byte
	Index        *ExtensionIndex
	IndexJSON    []byte
	HooksLua     []byte
	HasHooksLua  bool
	RoutesLua    []byte
	HasRoutesLua bool
	Files        map[string][]byte
}

// ValidateExtensionPackagePath checks that p is an allowed normalized POSIX
// relative file path inside an extension package.
func ValidateExtensionPackagePath(p string) error {
	if err := validateRelativePOSIXPath(p); err != nil {
		return err
	}
	switch p {
	case "manifest.json", "index.json", "hooks.lua", "routes.lua":
		return nil
	}
	top, rest, hasSlash := strings.Cut(p, "/")
	if !hasSlash || rest == "" {
		return fmt.Errorf("%w: disallowed package path %q", ErrInvalidExtensionArchive, p)
	}
	switch top {
	case "lib":
		base := p[strings.LastIndexByte(p, '/')+1:]
		if !strings.HasSuffix(base, ".lua") || len(base) <= len(".lua") {
			return fmt.Errorf("%w: lib entry must be a .lua file: %q", ErrInvalidExtensionArchive, p)
		}
		return nil
	case "assets":
		return nil
	default:
		return fmt.Errorf("%w: unknown top-level entry %q", ErrInvalidExtensionArchive, p)
	}
}

func validateArchiveDirPath(raw string) error {
	trimmed := strings.TrimSuffix(raw, "/")
	if err := validateRelativePOSIXPath(trimmed); err != nil {
		return err
	}
	top, _, _ := strings.Cut(trimmed, "/")
	if top != "lib" && top != "assets" {
		return fmt.Errorf("%w: unknown top-level directory %q", ErrInvalidExtensionArchive, raw)
	}
	return nil
}

func validateRelativePOSIXPath(p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidExtensionArchive)
	}
	if strings.ContainsRune(p, 0) {
		return fmt.Errorf("%w: path contains NUL byte", ErrInvalidExtensionArchive)
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%w: path contains backslash %q", ErrInvalidExtensionArchive, p)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("%w: non-relative or trailing slash path %q", ErrInvalidExtensionArchive, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid path segment in %q", ErrInvalidExtensionArchive, p)
		}
	}
	return nil
}

type packageDigestBuilder struct {
	h               hash.Hash
	lenBuf          [8]byte
	enforceLimits   bool
	fileCount       int
	totalBytes      int64
	prevPath        string
	seenLower       map[string]string
	seenPaths       []string
	parentDirsLower map[string]struct{}
}

func newPackageDigestBuilder(enforceLimits bool) *packageDigestBuilder {
	h := sha256.New()
	_, _ = h.Write([]byte(ExtensionPackageDigestDomain))
	return &packageDigestBuilder{
		h:               h,
		enforceLimits:   enforceLimits,
		seenLower:       make(map[string]string),
		parentDirsLower: make(map[string]struct{}),
	}
}

func (b *packageDigestBuilder) add(p string, content []byte) error {
	if err := ValidateExtensionPackagePath(p); err != nil {
		return err
	}
	if b.prevPath != "" && p <= b.prevPath {
		return fmt.Errorf("%w: package file paths out of order or duplicate (%q after %q)", ErrInvalidExtensionArchive, p, b.prevPath)
	}
	b.prevPath = p
	b.fileCount++
	if b.enforceLimits && b.fileCount > MaxExtensionArchiveFiles {
		return fmt.Errorf("%w: archive exceeds %d files", ErrInvalidExtensionArchive, MaxExtensionArchiveFiles)
	}
	lower := strings.ToLower(p)
	if prev, dup := b.seenLower[lower]; dup {
		return fmt.Errorf("%w: case-insensitive path collision between %q and %q", ErrInvalidExtensionArchive, prev, p)
	}
	b.seenLower[lower] = p
	b.seenPaths = append(b.seenPaths, lower)
	if b.enforceLimits {
		// Record every ancestor directory segment to detect file/dir collisions.
		parts := strings.Split(lower, "/")
		for i := 1; i < len(parts); i++ {
			b.parentDirsLower[strings.Join(parts[:i], "/")] = struct{}{}
		}
		if int64(len(content)) > MaxExtensionArchiveFileBytes {
			return fmt.Errorf("%w: file %q exceeds %d bytes", ErrExtensionArchiveTooLarge, p, MaxExtensionArchiveFileBytes)
		}
		b.totalBytes += int64(len(content))
		if b.totalBytes > MaxExtensionArchiveTotalBytes {
			return fmt.Errorf("%w: archive exceeds %d total bytes", ErrExtensionArchiveTooLarge, MaxExtensionArchiveTotalBytes)
		}
	}
	binary.BigEndian.PutUint64(b.lenBuf[:], uint64(len(p)))
	_, _ = b.h.Write(b.lenBuf[:])
	_, _ = b.h.Write([]byte(p))
	binary.BigEndian.PutUint64(b.lenBuf[:], uint64(len(content)))
	_, _ = b.h.Write(b.lenBuf[:])
	_, _ = b.h.Write(content)
	return nil
}

func (b *packageDigestBuilder) finalize() (string, error) {
	if b.fileCount == 0 {
		return "", fmt.Errorf("%w: package has no files", ErrInvalidExtensionArchive)
	}
	if b.enforceLimits {
		for _, lower := range b.seenPaths {
			if _, collides := b.parentDirsLower[lower]; collides {
				return "", fmt.Errorf("%w: path %q collides with a directory prefix", ErrInvalidExtensionArchive, b.seenLower[lower])
			}
		}
	}
	return hex.EncodeToString(b.h.Sum(nil)), nil
}

func validatePackageIndexAndActions(manifest ExtensionManifest, hasHooks, hasRoutes, hasIndex bool, indexRaw []byte) (*ExtensionIndex, error) {
	if hasHooks && !manifest.HasHookPermission() {
		return nil, fmt.Errorf("%w: packages shipping hooks.lua must declare hooks:read or hooks:write in manifest.json permissions", ErrInvalidExtensionManifest)
	}
	if (hasHooks || hasRoutes) && !hasIndex {
		return nil, fmt.Errorf("%w: index.json is required when hooks.lua or routes.lua is present", ErrInvalidExtensionIndex)
	}

	var parsedIndex *ExtensionIndex
	if hasIndex {
		idx, err := ParseExtensionIndex(indexRaw)
		if err != nil {
			return nil, err
		}
		parsedIndex = &idx
	}

	if len(manifest.Actions) > 0 {
		if parsedIndex == nil {
			return nil, fmt.Errorf("%w: index.json is required when manifest declares actions", ErrInvalidExtensionIndex)
		}
		for _, action := range manifest.Actions {
			if _, exists := parsedIndex.Routes[action.Route]; !exists {
				return nil, fmt.Errorf("%w: action %q references unknown route %q", ErrInvalidExtensionIndex, action.ID, action.Route)
			}
		}
	}
	return parsedIndex, nil
}

// ComputePackageDigest computes the canonical domain-separated SHA-256 package
// digest over normalized package paths and their contents.
func ComputePackageDigest(files map[string][]byte) (string, error) {
	if len(files) == 0 {
		return "", fmt.Errorf("%w: package has no files", ErrInvalidExtensionArchive)
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	builder := newPackageDigestBuilder(false)
	for _, p := range paths {
		if err := builder.add(p, files[p]); err != nil {
			return "", err
		}
	}
	return builder.finalize()
}

// ParseExtensionManifest parses and strictly validates manifest.json bytes.
func ParseExtensionManifest(raw []byte) (ExtensionManifest, error) {
	if err := ensureJSONObject(raw); err != nil {
		return ExtensionManifest{}, fmt.Errorf("%w: manifest must be a JSON object", ErrInvalidExtensionManifest)
	}
	var manifest ExtensionManifest
	if err := decodeStrictJSONBytes(raw, &manifest); err != nil {
		return ExtensionManifest{}, fmt.Errorf("%w: decoding manifest: %v", ErrInvalidExtensionManifest, err)
	}
	if err := ValidateExtensionManifest(manifest); err != nil {
		return ExtensionManifest{}, err
	}
	return manifest, nil
}

// ValidateExtensionManifest checks all structural and semantic constraints on manifest.
func ValidateExtensionManifest(manifest ExtensionManifest) error {
	if err := ValidatePackageID(manifest.ID); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidExtensionManifest, err)
	}
	if strings.TrimSpace(manifest.Name) == "" || utf8.RuneCountInString(manifest.Name) > MaxExtensionNameRunes {
		return fmt.Errorf("%w: name must be non-empty and at most %d characters", ErrInvalidExtensionManifest, MaxExtensionNameRunes)
	}
	trimmedVersion := strings.TrimSpace(manifest.Version)
	if trimmedVersion == "" || trimmedVersion != manifest.Version || utf8.RuneCountInString(manifest.Version) > MaxExtensionVersionRunes {
		return fmt.Errorf("%w: version must be non-empty, trimmed, and at most %d characters", ErrInvalidExtensionManifest, MaxExtensionVersionRunes)
	}

	seenPerms := make(map[ExtensionPermission]struct{}, len(manifest.Permissions))
	for _, perm := range manifest.Permissions {
		if !ValidExtensionPermission(perm) {
			return fmt.Errorf("%w: unknown permission %q", ErrInvalidExtensionManifest, perm)
		}
		if _, dup := seenPerms[perm]; dup {
			return fmt.Errorf("%w: duplicate permission %q", ErrInvalidExtensionManifest, perm)
		}
		seenPerms[perm] = struct{}{}
	}

	seenActions := make(map[string]struct{}, len(manifest.Actions))
	for _, action := range manifest.Actions {
		trimmedID := strings.TrimSpace(action.ID)
		if trimmedID == "" || trimmedID != action.ID {
			return fmt.Errorf("%w: action id must be non-empty and trimmed", ErrInvalidExtensionManifest)
		}
		if _, dup := seenActions[action.ID]; dup {
			return fmt.Errorf("%w: duplicate action id %q", ErrInvalidExtensionManifest, action.ID)
		}
		seenActions[action.ID] = struct{}{}
		if strings.TrimSpace(action.Label) == "" {
			return fmt.Errorf("%w: action %q label must be non-empty", ErrInvalidExtensionManifest, action.ID)
		}
		if !ValidExtensionActionTarget(action.On) {
			return fmt.Errorf("%w: action %q has invalid target %q", ErrInvalidExtensionManifest, action.ID, action.On)
		}
		if err := ValidateExtensionRouteName(action.Route); err != nil {
			return fmt.Errorf("%w: action %q has %v", ErrInvalidExtensionManifest, action.ID, err)
		}
	}

	seenSecrets := make(map[string]struct{}, len(manifest.Secrets))
	for _, sec := range manifest.Secrets {
		if err := ValidateSecretKey(sec.Key); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidExtensionManifest, err)
		}
		if _, dup := seenSecrets[sec.Key]; dup {
			return fmt.Errorf("%w: duplicate secret key %q", ErrInvalidExtensionManifest, sec.Key)
		}
		seenSecrets[sec.Key] = struct{}{}
		if strings.TrimSpace(sec.Label) == "" {
			return fmt.Errorf("%w: secret %q label must be non-empty", ErrInvalidExtensionManifest, sec.Key)
		}
	}

	if err := manifest.Settings.validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidExtensionManifest, err)
	}

	if len(manifest.Clients) > 0 {
		if err := ensureJSONObject(manifest.Clients); err != nil {
			return fmt.Errorf("%w: clients must be a JSON object", ErrInvalidExtensionManifest)
		}
	}

	if manifest.MinAPILevel != nil && *manifest.MinAPILevel < 1 {
		return fmt.Errorf("%w: min_api_level must be at least 1", ErrInvalidExtensionManifest)
	}

	return nil
}

// ParseExtensionIndex parses and validates index.json bytes.
func ParseExtensionIndex(raw []byte) (ExtensionIndex, error) {
	if err := ensureJSONObject(raw); err != nil {
		return ExtensionIndex{}, fmt.Errorf("%w: index must be a JSON object", ErrInvalidExtensionIndex)
	}
	var rawIdx struct {
		Hooks  json.RawMessage `json:"hooks"`
		Routes json.RawMessage `json:"routes"`
		OnLoad json.RawMessage `json:"on_load"`
	}
	if err := decodeStrictJSONBytes(raw, &rawIdx); err != nil {
		return ExtensionIndex{}, fmt.Errorf("%w: decoding index: %v", ErrInvalidExtensionIndex, err)
	}
	idx := ExtensionIndex{
		Hooks:  []ExtensionHook{},
		Routes: map[string]ExtensionIndexRoute{},
	}
	if len(rawIdx.OnLoad) > 0 {
		var onLoad bool
		if err := decodeStrictJSONBytes(rawIdx.OnLoad, &onLoad); err != nil {
			return ExtensionIndex{}, fmt.Errorf("%w: on_load must be a boolean", ErrInvalidExtensionIndex)
		}
		idx.OnLoad = onLoad
	}
	if len(rawIdx.Hooks) > 0 {
		trimmed := bytes.TrimSpace(rawIdx.Hooks)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			return ExtensionIndex{}, fmt.Errorf("%w: hooks must be a JSON array", ErrInvalidExtensionIndex)
		}
		var rawHooks []string
		if err := decodeStrictJSONBytes(trimmed, &rawHooks); err != nil {
			return ExtensionIndex{}, fmt.Errorf("%w: decoding hooks: %v", ErrInvalidExtensionIndex, err)
		}
		seenHooks := make(map[ExtensionHook]struct{}, len(rawHooks))
		hooks := make([]ExtensionHook, 0, len(rawHooks))
		for _, rawHook := range rawHooks {
			trimmedHook := strings.TrimSpace(rawHook)
			if trimmedHook == "" || trimmedHook != rawHook {
				return ExtensionIndex{}, fmt.Errorf("%w: hook name must be non-empty and trimmed", ErrInvalidExtensionIndex)
			}
			hook := ExtensionHook(rawHook)
			if !ValidExtensionHook(hook) {
				return ExtensionIndex{}, fmt.Errorf("%w: unknown hook %q", ErrInvalidExtensionIndex, rawHook)
			}
			if _, dup := seenHooks[hook]; dup {
				return ExtensionIndex{}, fmt.Errorf("%w: duplicate hook %q", ErrInvalidExtensionIndex, rawHook)
			}
			seenHooks[hook] = struct{}{}
			hooks = append(hooks, hook)
		}
		idx.Hooks = hooks
	}
	if len(rawIdx.Routes) > 0 {
		if err := ensureJSONObject(rawIdx.Routes); err != nil {
			return ExtensionIndex{}, fmt.Errorf("%w: routes must be a JSON object", ErrInvalidExtensionIndex)
		}
		var rawRoutes map[string]json.RawMessage
		if err := decodeStrictJSONBytes(rawIdx.Routes, &rawRoutes); err != nil {
			return ExtensionIndex{}, fmt.Errorf("%w: decoding routes: %v", ErrInvalidExtensionIndex, err)
		}
		routeNames := make([]string, 0, len(rawRoutes))
		for name := range rawRoutes {
			routeNames = append(routeNames, name)
		}
		slices.Sort(routeNames)
		for _, name := range routeNames {
			if name == ExtensionLifecycleOnLoad {
				return ExtensionIndex{}, fmt.Errorf("%w: route %q is reserved for the startup lifecycle hook and cannot be declared in routes", ErrInvalidExtensionIndex, name)
			}
			if err := ValidateExtensionRouteName(name); err != nil {
				return ExtensionIndex{}, fmt.Errorf("%w: %v", ErrInvalidExtensionIndex, err)
			}
			if err := ensureJSONObject(rawRoutes[name]); err != nil {
				return ExtensionIndex{}, fmt.Errorf("%w: route %q entry must be a JSON object", ErrInvalidExtensionIndex, name)
			}
			var entry ExtensionIndexRoute
			if err := decodeStrictJSONBytes(rawRoutes[name], &entry); err != nil {
				return ExtensionIndex{}, fmt.Errorf("%w: route %q entry invalid: %v", ErrInvalidExtensionIndex, name, err)
			}
			idx.Routes[name] = entry
		}
	}
	return idx, nil
}

// ValidateExtensionPackageFiles validates a normalized package file map,
// checks manifest.json and index.json consistency, and computes the canonical
// package digest.
func ValidateExtensionPackageFiles(files map[string][]byte) (*ExtensionPackage, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: package has no files", ErrInvalidExtensionArchive)
	}
	if len(files) > MaxExtensionArchiveFiles {
		return nil, fmt.Errorf("%w: archive contains more than %d files", ErrInvalidExtensionArchive, MaxExtensionArchiveFiles)
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	builder := newPackageDigestBuilder(true)
	for _, p := range paths {
		if err := builder.add(p, files[p]); err != nil {
			return nil, err
		}
	}
	digest, err := builder.finalize()
	if err != nil {
		return nil, err
	}

	manifestRaw, ok := files["manifest.json"]
	if !ok {
		return nil, fmt.Errorf("%w: missing manifest.json", ErrInvalidExtensionManifest)
	}
	manifest, err := ParseExtensionManifest(manifestRaw)
	if err != nil {
		return nil, err
	}

	hooksLua, hasHooks := files["hooks.lua"]
	routesLua, hasRoutes := files["routes.lua"]
	indexRaw, hasIndex := files["index.json"]

	parsedIndex, err := validatePackageIndexAndActions(manifest, hasHooks, hasRoutes, hasIndex, indexRaw)
	if err != nil {
		return nil, err
	}

	clonedFiles := make(map[string][]byte, len(files))
	for _, p := range paths {
		clonedFiles[p] = slices.Clone(files[p])
	}

	return &ExtensionPackage{
		Digest:       digest,
		Manifest:     manifest,
		ManifestJSON: slices.Clone(manifestRaw),
		Index:        parsedIndex,
		IndexJSON:    slices.Clone(indexRaw),
		HooksLua:     slices.Clone(hooksLua),
		HasHooksLua:  hasHooks,
		RoutesLua:    slices.Clone(routesLua),
		HasRoutesLua: hasRoutes,
		Files:        clonedFiles,
	}, nil
}

// ExtractExtensionArchiveFiles extracts regular files from a .marasi-ext zip
// archive using bounded readers, enforcing archive entry count, symlink/special
// file, path grammar, case-insensitive collision, and size limits without
// requiring manifest.json or index.json validation yet.
func ExtractExtensionArchiveFiles(archiveBytes []byte) (map[string][]byte, error) {
	if len(archiveBytes) == 0 {
		return nil, fmt.Errorf("%w: archive is empty", ErrInvalidExtensionArchive)
	}
	zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
	if err != nil {
		return nil, fmt.Errorf("%w: reading zip archive: %v", ErrInvalidExtensionArchive, err)
	}
	if len(zr.File) > maxExtensionArchiveEntries {
		return nil, fmt.Errorf("%w: archive contains too many entries", ErrInvalidExtensionArchive)
	}

	files := make(map[string][]byte, len(zr.File))
	seenLower := make(map[string]string, len(zr.File))
	var (
		fileCount  int
		totalBytes int64
	)

	for _, f := range zr.File {
		mode := f.Mode()
		if mode&(fs.ModeSymlink|fs.ModeDevice|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeCharDevice) != 0 {
			return nil, fmt.Errorf("%w: special file or symlink not allowed: %q", ErrInvalidExtensionArchive, f.Name)
		}
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			if err := validateArchiveDirPath(f.Name); err != nil {
				return nil, err
			}
			continue
		}

		if err := ValidateExtensionPackagePath(f.Name); err != nil {
			return nil, err
		}
		fileCount++
		if fileCount > MaxExtensionArchiveFiles {
			return nil, fmt.Errorf("%w: archive exceeds %d files", ErrInvalidExtensionArchive, MaxExtensionArchiveFiles)
		}
		if _, dup := files[f.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate path %q", ErrInvalidExtensionArchive, f.Name)
		}
		lower := strings.ToLower(f.Name)
		if prev, dup := seenLower[lower]; dup {
			return nil, fmt.Errorf("%w: case-insensitive path collision between %q and %q", ErrInvalidExtensionArchive, prev, f.Name)
		}
		seenLower[lower] = f.Name

		if f.UncompressedSize64 > uint64(MaxExtensionArchiveFileBytes) {
			return nil, fmt.Errorf("%w: file %q exceeds %d bytes", ErrExtensionArchiveTooLarge, f.Name, MaxExtensionArchiveFileBytes)
		}
		remaining := MaxExtensionArchiveTotalBytes - totalBytes
		readCap := min(int64(MaxExtensionArchiveFileBytes), remaining)

		content, err := readBoundedZipFile(f, readCap)
		if err != nil {
			return nil, err
		}
		if int64(len(content)) > MaxExtensionArchiveFileBytes {
			return nil, fmt.Errorf("%w: file %q exceeds %d bytes", ErrExtensionArchiveTooLarge, f.Name, MaxExtensionArchiveFileBytes)
		}
		totalBytes += int64(len(content))
		if totalBytes > MaxExtensionArchiveTotalBytes {
			return nil, fmt.Errorf("%w: archive exceeds %d total bytes", ErrExtensionArchiveTooLarge, MaxExtensionArchiveTotalBytes)
		}
		files[f.Name] = content
	}

	return files, nil
}

// ParseExtensionArchive extracts and validates a .marasi-ext zip archive using
// bounded readers and computes its canonical SHA-256 package digest.
func ParseExtensionArchive(archiveBytes []byte) (*ExtensionPackage, error) {
	files, err := ExtractExtensionArchiveFiles(archiveBytes)
	if err != nil {
		return nil, err
	}
	return ValidateExtensionPackageFiles(files)
}

func readBoundedZipFile(f *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: opening archive entry %q: %v", ErrInvalidExtensionArchive, f.Name, err)
	}
	defer rc.Close()

	content, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading archive entry %q: %v", ErrInvalidExtensionArchive, f.Name, err)
	}
	if int64(len(content)) > maxBytes {
		return nil, fmt.Errorf("%w: entry %q exceeds size limit", ErrExtensionArchiveTooLarge, f.Name)
	}
	return content, nil
}

func ensureJSONObject(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("expected JSON object")
	}
	var obj map[string]json.RawMessage
	if err := decodeStrictJSONBytes(trimmed, &obj); err != nil || obj == nil {
		return errors.New("expected JSON object")
	}
	return nil
}

func decodeStrictJSONBytes(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

// EmptyExtensionDataFingerprint returns the canonical SHA-256 data fingerprint
// for an extension installation with no owned documents.
func EmptyExtensionDataFingerprint() string {
	h := sha256.New()
	_, _ = h.Write([]byte(ExtensionDataFingerprintDomain))
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeExtensionToken computes the opaque precondition token for an approved
// and enabled extension installation from its canonical digest and granted
// permissions.
func ComputeExtensionToken(digest string, grantedPermissions []ExtensionPermission) string {
	sorted := slices.Clone(grantedPermissions)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	h := sha256.New()
	_, _ = h.Write([]byte(ExtensionTokenDomain))
	_, _ = h.Write([]byte(digest))
	_, _ = h.Write([]byte("\n"))
	for i, perm := range sorted {
		if i > 0 {
			_, _ = h.Write([]byte(","))
		}
		_, _ = h.Write([]byte(perm))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NewStoredPackageExtension converts a validated ExtensionPackage into the
// project database Extension metadata row and separate lib/asset ExtensionFile
// rows for installation under id.
func NewStoredPackageExtension(id uuid.UUID, pkg *ExtensionPackage, enabled bool, now time.Time) (*Extension, []ExtensionFile) {
	ts := now.UTC()
	packageID := pkg.Manifest.ID
	manifestStr := string(pkg.ManifestJSON)

	ext := &Extension{
		ID:           id,
		Name:         pkg.Manifest.Name,
		Author:       pkg.Manifest.Author,
		Description:  pkg.Manifest.Description,
		Enabled:      enabled,
		UpdatedAt:    ts,
		PackageID:    &packageID,
		Version:      pkg.Manifest.Version,
		ManifestJSON: &manifestStr,
		State:        ExtensionStateInstalled,
		InstalledAt:  ts,
	}
	if _, hasIndex := pkg.Files["index.json"]; hasIndex {
		indexStr := string(pkg.IndexJSON)
		ext.IndexJSON = &indexStr
	}
	if pkg.HasHooksLua {
		hooksStr := string(pkg.HooksLua)
		ext.HooksLua = &hooksStr
	}
	if pkg.HasRoutesLua {
		routesStr := string(pkg.RoutesLua)
		ext.RoutesLua = &routesStr
	}

	paths := make([]string, 0, len(pkg.Files))
	for p := range pkg.Files {
		top, _, hasSlash := strings.Cut(p, "/")
		if hasSlash && (top == "lib" || top == "assets") {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)

	files := make([]ExtensionFile, 0, len(paths))
	for _, p := range paths {
		top, _, _ := strings.Cut(p, "/")
		kind := ExtensionFileKindAsset
		mimeType := mime.TypeByExtension(path.Ext(p))
		if top == "lib" {
			kind = ExtensionFileKindLib
			mimeType = "text/x-lua"
		}
		content := slices.Clone(pkg.Files[p])
		files = append(files, ExtensionFile{
			ExtensionID: id,
			Path:        p,
			Kind:        kind,
			Content:     content,
			MimeType:    mimeType,
			SizeBytes:   int64(len(content)),
		})
	}
	return ext, files
}

// EvaluatedExtensionPackage is the validated metadata and recomputed canonical
// SHA-256 digest of an embedded package stored in a project database.
type EvaluatedExtensionPackage struct {
	Digest       string
	Manifest     ExtensionManifest
	Index        *ExtensionIndex
	HasHooksLua  bool
	HasRoutesLua bool
}

// EvaluateStoredExtensionPackage validates ext's package metadata and streams
// its lib/asset extension_files (ordered lexicographically by path) to recompute
// the canonical package digest without retaining asset blobs in memory.
func EvaluateStoredExtensionPackage(ext *Extension, streamFiles func(yield func(ExtensionFile) error) error) (*EvaluatedExtensionPackage, error) {
	if ext == nil || ext.ManifestJSON == nil {
		return nil, fmt.Errorf("%w: missing manifest.json", ErrInvalidExtensionManifest)
	}
	manifestRaw := []byte(*ext.ManifestJSON)
	manifest, err := ParseExtensionManifest(manifestRaw)
	if err != nil {
		return nil, err
	}
	if ext.PackageID == nil || *ext.PackageID != manifest.ID {
		return nil, fmt.Errorf("%w: package_id column does not match manifest.id", ErrInvalidExtensionManifest)
	}

	hasHooks := ext.HooksLua != nil
	hasRoutes := ext.RoutesLua != nil
	hasIndex := ext.IndexJSON != nil

	var indexRaw []byte
	if hasIndex {
		indexRaw = []byte(*ext.IndexJSON)
	}
	parsedIndex, err := validatePackageIndexAndActions(manifest, hasHooks, hasRoutes, hasIndex, indexRaw)
	if err != nil {
		return nil, err
	}

	type topEntry struct {
		path    string
		content []byte
	}
	topFiles := make([]topEntry, 0, 4)
	if hasHooks {
		topFiles = append(topFiles, topEntry{path: "hooks.lua", content: []byte(*ext.HooksLua)})
	}
	if hasIndex {
		topFiles = append(topFiles, topEntry{path: "index.json", content: indexRaw})
	}
	topFiles = append(topFiles, topEntry{path: "manifest.json", content: manifestRaw})
	if hasRoutes {
		topFiles = append(topFiles, topEntry{path: "routes.lua", content: []byte(*ext.RoutesLua)})
	}
	slices.SortFunc(topFiles, func(a, b topEntry) int { return strings.Compare(a.path, b.path) })

	builder := newPackageDigestBuilder(true)
	topIdx := 0

	if streamFiles != nil {
		err := streamFiles(func(f ExtensionFile) error {
			top, _, hasSlash := strings.Cut(f.Path, "/")
			if !hasSlash || (top != "lib" && top != "assets") {
				return fmt.Errorf("%w: invalid rig_files path %q", ErrInvalidExtensionArchive, f.Path)
			}
			wantKind := ExtensionFileKindAsset
			if top == "lib" {
				wantKind = ExtensionFileKindLib
			}
			if f.Kind != wantKind {
				return fmt.Errorf("%w: rig_files kind %q does not match path %q", ErrInvalidExtensionArchive, f.Kind, f.Path)
			}
			if f.SizeBytes != int64(len(f.Content)) {
				return fmt.Errorf("%w: rig_files size_bytes mismatch for %q", ErrInvalidExtensionArchive, f.Path)
			}
			for topIdx < len(topFiles) && topFiles[topIdx].path < f.Path {
				if err := builder.add(topFiles[topIdx].path, topFiles[topIdx].content); err != nil {
					return err
				}
				topIdx++
			}
			return builder.add(f.Path, f.Content)
		})
		if err != nil {
			return nil, err
		}
	}
	for topIdx < len(topFiles) {
		if err := builder.add(topFiles[topIdx].path, topFiles[topIdx].content); err != nil {
			return nil, err
		}
		topIdx++
	}
	digest, err := builder.finalize()
	if err != nil {
		return nil, err
	}

	return &EvaluatedExtensionPackage{
		Digest:       digest,
		Manifest:     manifest,
		Index:        parsedIndex,
		HasHooksLua:  hasHooks,
		HasRoutesLua: hasRoutes,
	}, nil
}
