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
	ExtensionPackageDigestDomain = "marasi-ext-v1\n"
	// LegacyExtensionDigestDomain prefixes the canonical SHA-256 digest of a
	// legacy single-file extension's Lua source.
	LegacyExtensionDigestDomain = "marasi-legacy-ext-v1\n"
	// ExtensionDataFingerprintDomain prefixes the canonical SHA-256 fingerprint
	// over an extension installation's owned documents and legacy settings.
	ExtensionDataFingerprintDomain = "marasi-ext-data-v1\n"
	// ExtensionTokenDomain prefixes the opaque extension precondition token hash.
	ExtensionTokenDomain = "marasi-ext-token-v1\n"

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

// Known extension permission taxonomy values.
const (
	PermissionHooksObserve   ExtensionPermission = "hooks:observe"
	PermissionHooksModify    ExtensionPermission = "hooks:modify"
	PermissionHooksDrop      ExtensionPermission = "hooks:drop"
	PermissionHooksSkip      ExtensionPermission = "hooks:skip"
	PermissionTrafficRead    ExtensionPermission = "traffic:read"
	PermissionTrafficWrite   ExtensionPermission = "traffic:write"
	PermissionLogbookRead    ExtensionPermission = "logbook:read"
	PermissionLogbookWrite   ExtensionPermission = "logbook:write"
	PermissionLaunchpadWrite ExtensionPermission = "launchpad:write"
	PermissionScopeRead      ExtensionPermission = "scope:read"
	PermissionScopeWrite     ExtensionPermission = "scope:write"
	PermissionNetwork        ExtensionPermission = "network"
	PermissionUINavigate     ExtensionPermission = "ui:navigate"
)

// ValidExtensionPermission reports whether p belongs to the known permission taxonomy.
func ValidExtensionPermission(p ExtensionPermission) bool {
	switch p {
	case PermissionHooksObserve,
		PermissionHooksModify,
		PermissionHooksDrop,
		PermissionHooksSkip,
		PermissionTrafficRead,
		PermissionTrafficWrite,
		PermissionLogbookRead,
		PermissionLogbookWrite,
		PermissionLaunchpadWrite,
		PermissionScopeRead,
		PermissionScopeWrite,
		PermissionNetwork,
		PermissionUINavigate:
		return true
	default:
		return false
	}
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
	// ErrInvalidExtensionArchive means a .marasi-ext archive is malformed or violates safety rules.
	ErrInvalidExtensionArchive = errors.New("invalid extension archive")
	// ErrExtensionArchiveTooLarge means an archive or one of its files exceeds size limits.
	ErrExtensionArchiveTooLarge = errors.New("extension archive exceeds size limit")
	// ErrInvalidExtensionManifest means manifest.json is missing, malformed, or fails validation.
	ErrInvalidExtensionManifest = errors.New("invalid extension manifest")
	// ErrInvalidExtensionIndex means index.json is missing when required, malformed, or inconsistent with manifest actions.
	ErrInvalidExtensionIndex = errors.New("invalid extension index")
	// ErrIncompatibleAPILevel means a package's min_api_level exceeds the running control API level.
	ErrIncompatibleAPILevel = errors.New("extension requires a newer API level")
)

var (
	packageIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}/[a-z0-9][a-z0-9._-]{0,63}$`)
	secretKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	digestPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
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
	if !secretKeyPattern.MatchString(key) {
		return fmt.Errorf("%w: %q", ErrInvalidSecretKey, key)
	}
	return nil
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

// ExtensionIndex is the validated content of index.json in an extension package.
type ExtensionIndex struct {
	Hooks  []string                   `json:"hooks,omitempty"`
	Routes map[string]json.RawMessage `json:"routes,omitempty"`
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

	seenLower := make(map[string]string, len(paths))
	for _, p := range paths {
		if err := ValidateExtensionPackagePath(p); err != nil {
			return "", err
		}
		lower := strings.ToLower(p)
		if prev, exists := seenLower[lower]; exists {
			return "", fmt.Errorf("%w: case-insensitive path collision between %q and %q", ErrInvalidExtensionArchive, prev, p)
		}
		seenLower[lower] = p
	}

	h := sha256.New()
	_, _ = h.Write([]byte(ExtensionPackageDigestDomain))
	var lenBuf [8]byte
	for _, p := range paths {
		content := files[p]
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(p)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(p))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(content)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(content)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
		trimmedRoute := strings.TrimSpace(action.Route)
		if trimmedRoute == "" || trimmedRoute != action.Route {
			return fmt.Errorf("%w: action %q route must be non-empty and trimmed", ErrInvalidExtensionManifest, action.ID)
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
	var idx ExtensionIndex
	if err := decodeStrictJSONBytes(raw, &idx); err != nil {
		return ExtensionIndex{}, fmt.Errorf("%w: decoding index: %v", ErrInvalidExtensionIndex, err)
	}
	seenHooks := make(map[string]struct{}, len(idx.Hooks))
	for _, hook := range idx.Hooks {
		trimmed := strings.TrimSpace(hook)
		if trimmed == "" || trimmed != hook {
			return ExtensionIndex{}, fmt.Errorf("%w: hook name must be non-empty and trimmed", ErrInvalidExtensionIndex)
		}
		if _, dup := seenHooks[hook]; dup {
			return ExtensionIndex{}, fmt.Errorf("%w: duplicate hook %q", ErrInvalidExtensionIndex, hook)
		}
		seenHooks[hook] = struct{}{}
	}
	routeNames := make([]string, 0, len(idx.Routes))
	for name := range idx.Routes {
		routeNames = append(routeNames, name)
	}
	slices.Sort(routeNames)
	for _, name := range routeNames {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || trimmed != name {
			return ExtensionIndex{}, fmt.Errorf("%w: route name must be non-empty and trimmed", ErrInvalidExtensionIndex)
		}
		if err := ensureJSONObject(idx.Routes[name]); err != nil {
			return ExtensionIndex{}, fmt.Errorf("%w: route %q entry must be a JSON object", ErrInvalidExtensionIndex, name)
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

	var totalBytes int64
	seenLower := make(map[string]string, len(paths))
	parentDirsLower := make(map[string]struct{})
	for _, p := range paths {
		if err := ValidateExtensionPackagePath(p); err != nil {
			return nil, err
		}
		lower := strings.ToLower(p)
		if prev, dup := seenLower[lower]; dup {
			return nil, fmt.Errorf("%w: case-insensitive path collision between %q and %q", ErrInvalidExtensionArchive, prev, p)
		}
		seenLower[lower] = p

		// Record every ancestor directory segment to detect file/dir collisions.
		parts := strings.Split(lower, "/")
		for i := 1; i < len(parts); i++ {
			parentDirsLower[strings.Join(parts[:i], "/")] = struct{}{}
		}

		content := files[p]
		if int64(len(content)) > MaxExtensionArchiveFileBytes {
			return nil, fmt.Errorf("%w: file %q exceeds %d bytes", ErrExtensionArchiveTooLarge, p, MaxExtensionArchiveFileBytes)
		}
		totalBytes += int64(len(content))
		if totalBytes > MaxExtensionArchiveTotalBytes {
			return nil, fmt.Errorf("%w: archive exceeds %d total bytes", ErrExtensionArchiveTooLarge, MaxExtensionArchiveTotalBytes)
		}
	}
	for _, p := range paths {
		if _, collides := parentDirsLower[strings.ToLower(p)]; collides {
			return nil, fmt.Errorf("%w: path %q collides with a directory prefix", ErrInvalidExtensionArchive, p)
		}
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

	digest, err := ComputePackageDigest(files)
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

// ParseExtensionArchive extracts and validates a .marasi-ext zip archive using
// bounded readers and computes its canonical SHA-256 package digest.
func ParseExtensionArchive(archiveBytes []byte) (*ExtensionPackage, error) {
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

// ComputeLegacyExtensionDigest computes the canonical domain-separated SHA-256
// digest for a legacy single-file extension's Lua source.
func ComputeLegacyExtensionDigest(luaContent string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(LegacyExtensionDigestDomain))
	_, _ = h.Write([]byte(luaContent))
	return hex.EncodeToString(h.Sum(nil))
}

// EmptyExtensionDataFingerprint returns the canonical SHA-256 data fingerprint
// for an extension installation with no owned documents and no legacy settings.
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
		Settings:     map[string]any{},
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

	if (hasHooks || hasRoutes) && !hasIndex {
		return nil, fmt.Errorf("%w: index.json is required when hooks.lua or routes.lua is present", ErrInvalidExtensionIndex)
	}

	var parsedIndex *ExtensionIndex
	if hasIndex {
		idx, err := ParseExtensionIndex([]byte(*ext.IndexJSON))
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

	type topEntry struct {
		path    string
		content []byte
	}
	topFiles := make([]topEntry, 0, 4)
	if hasHooks {
		topFiles = append(topFiles, topEntry{path: "hooks.lua", content: []byte(*ext.HooksLua)})
	}
	if hasIndex {
		topFiles = append(topFiles, topEntry{path: "index.json", content: []byte(*ext.IndexJSON)})
	}
	topFiles = append(topFiles, topEntry{path: "manifest.json", content: manifestRaw})
	if hasRoutes {
		topFiles = append(topFiles, topEntry{path: "routes.lua", content: []byte(*ext.RoutesLua)})
	}
	slices.SortFunc(topFiles, func(a, b topEntry) int { return strings.Compare(a.path, b.path) })

	h := sha256.New()
	_, _ = h.Write([]byte(ExtensionPackageDigestDomain))
	var (
		lenBuf          [8]byte
		fileCount       int
		totalBytes      int64
		prevPath        string
		seenLower       = make(map[string]string)
		seenPaths       = make([]string, 0, 16)
		parentDirsLower = make(map[string]struct{})
		topIdx          = 0
	)

	feedEntry := func(p string, content []byte) error {
		if err := ValidateExtensionPackagePath(p); err != nil {
			return err
		}
		if prevPath != "" && p <= prevPath {
			return fmt.Errorf("%w: package file paths out of order or duplicate (%q after %q)", ErrInvalidExtensionArchive, p, prevPath)
		}
		prevPath = p
		fileCount++
		if fileCount > MaxExtensionArchiveFiles {
			return fmt.Errorf("%w: archive exceeds %d files", ErrInvalidExtensionArchive, MaxExtensionArchiveFiles)
		}
		lower := strings.ToLower(p)
		if prev, dup := seenLower[lower]; dup {
			return fmt.Errorf("%w: case-insensitive path collision between %q and %q", ErrInvalidExtensionArchive, prev, p)
		}
		seenLower[lower] = p
		seenPaths = append(seenPaths, lower)
		parts := strings.Split(lower, "/")
		for i := 1; i < len(parts); i++ {
			parentDirsLower[strings.Join(parts[:i], "/")] = struct{}{}
		}
		if int64(len(content)) > MaxExtensionArchiveFileBytes {
			return fmt.Errorf("%w: file %q exceeds %d bytes", ErrExtensionArchiveTooLarge, p, MaxExtensionArchiveFileBytes)
		}
		totalBytes += int64(len(content))
		if totalBytes > MaxExtensionArchiveTotalBytes {
			return fmt.Errorf("%w: archive exceeds %d total bytes", ErrExtensionArchiveTooLarge, MaxExtensionArchiveTotalBytes)
		}
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(p)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(p))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(content)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(content)
		return nil
	}

	if streamFiles != nil {
		err := streamFiles(func(f ExtensionFile) error {
			top, _, hasSlash := strings.Cut(f.Path, "/")
			if !hasSlash || (top != "lib" && top != "assets") {
				return fmt.Errorf("%w: invalid extension_files path %q", ErrInvalidExtensionArchive, f.Path)
			}
			wantKind := ExtensionFileKindAsset
			if top == "lib" {
				wantKind = ExtensionFileKindLib
			}
			if f.Kind != wantKind {
				return fmt.Errorf("%w: extension_files kind %q does not match path %q", ErrInvalidExtensionArchive, f.Kind, f.Path)
			}
			if f.SizeBytes != int64(len(f.Content)) {
				return fmt.Errorf("%w: extension_files size_bytes mismatch for %q", ErrInvalidExtensionArchive, f.Path)
			}
			for topIdx < len(topFiles) && topFiles[topIdx].path < f.Path {
				if err := feedEntry(topFiles[topIdx].path, topFiles[topIdx].content); err != nil {
					return err
				}
				topIdx++
			}
			return feedEntry(f.Path, f.Content)
		})
		if err != nil {
			return nil, err
		}
	}
	for topIdx < len(topFiles) {
		if err := feedEntry(topFiles[topIdx].path, topFiles[topIdx].content); err != nil {
			return nil, err
		}
		topIdx++
	}
	for _, lower := range seenPaths {
		if _, collides := parentDirsLower[lower]; collides {
			return nil, fmt.Errorf("%w: path %q collides with a directory prefix", ErrInvalidExtensionArchive, lower)
		}
	}

	return &EvaluatedExtensionPackage{
		Digest:       hex.EncodeToString(h.Sum(nil)),
		Manifest:     manifest,
		Index:        parsedIndex,
		HasHooksLua:  hasHooks,
		HasRoutesLua: hasRoutes,
	}, nil
}
