package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/localstore"
	"github.com/tfkr-ae/marasi/scope"
)

var (
	errExtensionNotFound  = errors.New("rig not found")
	errExtensionRemoved   = errors.New("rig is removed")
	errExtensionUntrusted = errors.New("rig is untrusted")
	// errExtensionPackageChanged means an approval named a package digest that
	// is not the installed one.
	errExtensionPackageChanged = errors.New("the installed package is not the one that was reviewed")
	// errExtensionSettingsChanged means an approval named a saved settings state
	// that no longer matches the rig's current saved settings.
	errExtensionSettingsChanged = errors.New("the rig settings changed after they were reviewed")
)

// extensionEvalState holds the service's evaluated trust, validation, digest,
// and token state for one extension row in the open project.
//
// Published snapshots stored in openProject.extStates are immutable: once
// stored, neither the struct nor its referenced Manifest, Index, or permission
// slices are mutated in place. Updates publish a replacement snapshot under
// project.extensionsMu, so readers can inspect scalar fields or copy the struct
// value without deep-cloning Manifest or Index.
type extensionEvalState struct {
	ID                 uuid.UUID
	State              domain.ExtensionState
	Status             domain.ExtensionStatus
	TrustReason        domain.ExtensionTrustReason
	Digest             string
	Manifest           *domain.ExtensionManifest
	Index              *domain.ExtensionIndex
	Permissions        []domain.ExtensionPermission
	GrantedPermissions []domain.ExtensionPermission
	// ReplacedPermissions are the permissions of the last approved version that
	// was replaced here. Nil means none was, and empty that it had none.
	ReplacedPermissions []domain.ExtensionPermission
	// Development means a development push put the current version here.
	Development    bool
	ExtensionToken string
	ErrorCode      string
	ErrorMessage   string
	ValidationErr  error
	HasHooksLua    bool
	HasRoutesLua   bool
}

func (s *extensionEvalState) clone() extensionEvalState {
	if s == nil {
		return extensionEvalState{}
	}
	out := *s
	if s.Manifest != nil {
		m := *s.Manifest
		m.Permissions = slices.Clone(s.Manifest.Permissions)
		m.Actions = slices.Clone(s.Manifest.Actions)
		m.Secrets = slices.Clone(s.Manifest.Secrets)
		m.Settings = slices.Clone(s.Manifest.Settings)
		m.Clients = slices.Clone(s.Manifest.Clients)
		out.Manifest = &m
	}
	if s.Index != nil {
		idx := *s.Index
		idx.Hooks = slices.Clone(s.Index.Hooks)
		if s.Index.Routes != nil {
			idx.Routes = make(map[string]domain.ExtensionIndexRoute, len(s.Index.Routes))
			for k, v := range s.Index.Routes {
				idx.Routes[k] = v
			}
		}
		out.Index = &idx
	}
	out.Permissions = slices.Clone(s.Permissions)
	out.GrantedPermissions = slices.Clone(s.GrantedPermissions)
	out.ReplacedPermissions = slices.Clone(s.ReplacedPermissions)
	return out
}

type preparedProjectMeta struct {
	projectID    uuid.UUID
	extStates    map[uuid.UUID]*extensionEvalState
	workshopHook *workshopHookState
}

func extensionValidationErrorCode(err error) string {
	switch {
	case errors.Is(err, domain.ErrIncompatibleAPILevel):
		return "incompatible_api_level"
	case errors.Is(err, domain.ErrInvalidExtensionManifest):
		return "invalid_rig_manifest"
	case errors.Is(err, domain.ErrInvalidExtensionIndex):
		return "invalid_rig_index"
	case errors.Is(err, domain.ErrExtensionArchiveTooLarge):
		return "archive_too_large"
	case errors.Is(err, domain.ErrInvalidExtensionArchive):
		return "invalid_rig_archive"
	default:
		return "rig_error"
	}
}

// computeExtensionDataFingerprint returns the canonical SHA-256 data
// fingerprint over installationID's project documents (including attachment
// metadata and content hashes) and any non-empty legacy settings.
func (lifecycle *ProjectLifecycle) computeExtensionDataFingerprint(ctx context.Context, repo marasi.RepositoryProvider, installationID uuid.UUID) (string, error) {
	if repo == nil {
		return domain.EmptyExtensionDataFingerprint(), nil
	}
	return repo.ComputeExtensionDataFingerprint(ctx, installationID)
}

// refreshExtensionDataFingerprint recomputes installationID's data_fingerprint
// and updates marasi.db ONLY when installationID is already activated with a
// matching fingerprint in the open project (status enabled or disabled). It
// never activates or seals untrusted, unactivated, or imported_data_changed
// installations.
func (lifecycle *ProjectLifecycle) refreshExtensionDataFingerprint(ctx context.Context, installationID uuid.UUID) error {
	if lifecycle == nil {
		return nil
	}
	return lifecycle.refreshProjectExtensionDataFingerprint(ctx, lifecycle.openProject(), installationID)
}

func (lifecycle *ProjectLifecycle) refreshProjectExtensionDataFingerprint(ctx context.Context, project *openProject, installationID uuid.UUID) error {
	if lifecycle == nil || project == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	project.fingerprintMu.Lock()
	defer project.fingerprintMu.Unlock()

	project.extensionsMu.Lock()
	rawState := project.extStates[installationID]
	var (
		state  domain.ExtensionState
		status domain.ExtensionStatus
		digest string
	)
	if rawState != nil {
		state = rawState.State
		status = rawState.Status
		digest = rawState.Digest
	}
	project.extensionsMu.Unlock()
	if rawState == nil || state != domain.ExtensionStateInstalled || digest == "" {
		return nil
	}
	if status != domain.ExtensionStatusEnabled && status != domain.ExtensionStatusDisabled {
		return nil
	}

	store, err := lifecycle.localStore.getIfExists(ctx)
	if errors.Is(err, errLocalStoreUnavailable) || (err == nil && store == nil) {
		return nil
	}
	if err != nil {
		return err
	}

	fp, err := lifecycle.computeExtensionDataFingerprint(ctx, project.resources.Repository, installationID)
	if err != nil {
		return err
	}
	err = store.UpdateProjectActivationFingerprint(ctx, project.path, project.projectID.String(), installationID.String(), digest, fp)
	if errors.Is(err, localstore.ErrNotFound) {
		return nil
	}
	return err
}

// extensionStatus returns installation id's evaluated status in the open
// project without copying Manifest or Index metadata.
func (lifecycle *ProjectLifecycle) extensionStatus(id uuid.UUID) (domain.ExtensionStatus, bool) {
	if lifecycle == nil {
		return "", false
	}
	project := lifecycle.openProject()
	if project == nil {
		return "", false
	}
	project.extensionsMu.Lock()
	st := project.extStates[id]
	if st == nil {
		project.extensionsMu.Unlock()
		return "", false
	}
	status := st.Status
	project.extensionsMu.Unlock()
	return status, true
}

// extensionState returns an immutable snapshot of installation id's evaluated
// state in the open project. Callers must not mutate the returned Manifest,
// Index, or permission slices.
func (lifecycle *ProjectLifecycle) extensionState(id uuid.UUID) (extensionEvalState, bool) {
	if lifecycle == nil {
		return extensionEvalState{}, false
	}
	project := lifecycle.openProject()
	if project == nil {
		return extensionEvalState{}, false
	}
	project.extensionsMu.Lock()
	st := project.extStates[id]
	if st == nil {
		project.extensionsMu.Unlock()
		return extensionEvalState{}, false
	}
	out := *st
	project.extensionsMu.Unlock()
	return out, true
}

// setExtensionState publishes an isolated immutable snapshot of st into
// project.extStates and returns that snapshot.
func (lifecycle *ProjectLifecycle) setExtensionState(project *openProject, st *extensionEvalState) extensionEvalState {
	if project == nil || st == nil {
		return extensionEvalState{}
	}
	copied := st.clone()
	project.extensionsMu.Lock()
	if project.extStates == nil {
		project.extStates = make(map[uuid.UUID]*extensionEvalState)
	}
	project.extStates[st.ID] = &copied
	project.extensionsMu.Unlock()
	return copied
}

// logExtensionQuarantine records an ERROR proxy log and structured logger entry
// when an extension is quarantined into error status.
func (lifecycle *ProjectLifecycle) logExtensionQuarantine(repo marasi.RepositoryProvider, projectPath string, ext *domain.Extension, reason string) {
	if repo != nil {
		if logID, err := uuid.NewV7(); err == nil {
			entry := &domain.Log{
				ID:        logID,
				Level:     "ERROR",
				Message:   fmt.Sprintf("Rig %s quarantined: %s", ext.Name, reason),
				Timestamp: time.Now().UTC(),
			}
			_ = core.LogWithExtensionID(ext.ID)(entry)
			_ = repo.InsertLog(entry)
		}
	}
	if lifecycle.logger != nil {
		lifecycle.logger.Error("Rig quarantined", "path", projectPath, "rig", ext.Name, "id", ext.ID.String(), "error", reason)
	}
}

type evaluatedExtensionIdentity struct {
	digest       string
	packageID    string
	manifest     *domain.ExtensionManifest
	index        *domain.ExtensionIndex
	permissions  []domain.ExtensionPermission
	hasHooksLua  bool
	hasRoutesLua bool
}

func isExtensionValidationError(err error) bool {
	return errors.Is(err, domain.ErrIncompatibleAPILevel) ||
		errors.Is(err, domain.ErrInvalidExtensionManifest) ||
		errors.Is(err, domain.ErrInvalidExtensionIndex) ||
		errors.Is(err, domain.ErrExtensionArchiveTooLarge) ||
		errors.Is(err, domain.ErrInvalidExtensionArchive)
}

// evaluateStoredExtensionIdentity recomputes stored's canonical digest and
// validates package structure and min_api_level compatibility against APILevel.
// When compatibility fails, the returned identity still carries the verified
// digest, manifest, index, and permissions alongside ErrIncompatibleAPILevel.
func evaluateStoredExtensionIdentity(ctx context.Context, repo marasi.RepositoryProvider, stored *domain.Extension) (evaluatedExtensionIdentity, error) {
	eval, err := repo.EvaluateStoredPackage(ctx, stored)
	if err != nil {
		return evaluatedExtensionIdentity{}, err
	}
	manifestCopy := eval.Manifest
	ident := evaluatedExtensionIdentity{
		digest:       eval.Digest,
		packageID:    eval.Manifest.ID,
		manifest:     &manifestCopy,
		index:        eval.Index,
		permissions:  eval.Manifest.SortedPermissions(),
		hasHooksLua:  eval.HasHooksLua,
		hasRoutesLua: eval.HasRoutesLua,
	}
	if !eval.Manifest.CompatibleWithAPILevel(APILevel) {
		return ident, fmt.Errorf("%w: package %s requires API level %d (instance API level %d)",
			domain.ErrIncompatibleAPILevel, eval.Manifest.ID, *eval.Manifest.MinAPILevel, APILevel)
	}
	return ident, nil
}

// evaluateAndLoadExtension runs the full package validation, trust, activation,
// data-fingerprint, and lazy Dual-VM load state machine for ext. Validation or
// Lua load errors quarantine ext into status = "error" with zero VM and return
// nil unless ctx was cancelled or a backing store I/O error occurred.
func (lifecycle *ProjectLifecycle) evaluateAndLoadExtension(
	ctx context.Context,
	projectPath string,
	projectID uuid.UUID,
	repo marasi.RepositoryProvider,
	extService stagedExtensionService,
	store *localstore.Store,
	ext *domain.Extension,
	runtime *extensions.Runtime,
) (*extensionEvalState, error) {
	if ext.State == domain.ExtensionStateRemoved {
		return &extensionEvalState{
			ID:     ext.ID,
			State:  domain.ExtensionStateRemoved,
			Status: domain.ExtensionStatusRemoved,
		}, nil
	}

	st := &extensionEvalState{
		ID:    ext.ID,
		State: domain.ExtensionStateInstalled,
	}

	if store != nil {
		replaced, err := store.GetReplacedPermissions(ctx, projectPath, projectID.String(), ext.ID.String())
		if err != nil && !errors.Is(err, localstore.ErrNotFound) {
			return nil, fmt.Errorf("reading replaced permissions for %s: %w", ext.ID, err)
		}
		st.ReplacedPermissions = replaced
	}

	// Step 1: Recompute canonical digest and validate package manifest/index/min_api_level.
	ident, err := evaluateStoredExtensionIdentity(ctx, repo, ext)
	st.Digest = ident.digest
	st.Manifest = ident.manifest
	st.Index = ident.index
	st.Permissions = ident.permissions
	st.HasHooksLua = ident.hasHooksLua
	st.HasRoutesLua = ident.hasRoutesLua
	if store != nil && st.Digest != "" {
		development, err := store.IsDevelopmentDigest(ctx, projectPath, projectID.String(), ext.ID.String(), st.Digest)
		if err != nil {
			return nil, fmt.Errorf("extension %s: %w", ext.ID, err)
		}
		st.Development = development
	}
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !isExtensionValidationError(err) {
			return nil, err
		}
		st.Status = domain.ExtensionStatusError
		st.ErrorCode = extensionValidationErrorCode(err)
		st.ErrorMessage = err.Error()
		st.ValidationErr = err
		if runtime != nil {
			runtime.UnloadVM()
		}
		lifecycle.logExtensionQuarantine(repo, projectPath, ext, err.Error())
		return st, nil
	}

	// Step 2-4: Trust registry, project activation, and data fingerprint check.
	var trusted localstore.TrustedPackage
	if store == nil {
		err = localstore.ErrNotFound
	} else {
		trusted, err = store.GetTrustedPackage(ctx, st.Digest)
	}
	if errors.Is(err, localstore.ErrNotFound) {
		st.Status = domain.ExtensionStatusUntrusted
		st.TrustReason = domain.TrustReasonUntrustedDigest
		if runtime != nil {
			runtime.UnloadVM()
		}
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checking trust registry for %s: %w", ext.ID, err)
	}
	st.GrantedPermissions = slices.Clone(trusted.GrantedPermissions)

	act, err := store.GetProjectActivation(ctx, projectPath, projectID.String(), ext.ID.String())
	if errors.Is(err, localstore.ErrNotFound) || (err == nil && act.Digest != st.Digest) {
		st.Status = domain.ExtensionStatusUntrusted
		st.TrustReason = domain.TrustReasonUnactivatedProject
		if runtime != nil {
			runtime.UnloadVM()
		}
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checking project activation for %s: %w", ext.ID, err)
	}

	liveFingerprint, legacyV1Fingerprint, hashesStale, err := lifecycle.verifyExtensionDataFingerprint(ctx, repo, ext.ID)
	if err != nil {
		return nil, fmt.Errorf("computing data fingerprint for %s: %w", ext.ID, err)
	}
	switch act.DataFingerprint {
	case liveFingerprint:
		// Matches current v2 fingerprint.
	case legacyV1Fingerprint:
		// Pre-upgrade v1 trust record matches the verified bytes: upgrade
		// marasi.db to v2 so future local writes use the indexed fast path.
		if liveFingerprint != legacyV1Fingerprint {
			if err := store.UpdateProjectActivationFingerprint(ctx, projectPath, projectID.String(), ext.ID.String(), st.Digest, liveFingerprint); err != nil && !errors.Is(err, localstore.ErrNotFound) {
				return nil, fmt.Errorf("upgrading data fingerprint for %s: %w", ext.ID, err)
			}
		}
	default:
		st.Status = domain.ExtensionStatusUntrusted
		st.TrustReason = domain.TrustReasonImportedDataChanged
		if runtime != nil {
			runtime.UnloadVM()
		}
		return st, nil
	}
	if hashesStale {
		if _, err := lifecycle.syncExtensionDataFingerprint(ctx, repo, ext.ID); err != nil {
			return nil, fmt.Errorf("syncing cached data hashes for %s: %w", ext.ID, err)
		}
	}

	// Step 5: Desired enabled check.
	if !ext.Enabled {
		st.Status = domain.ExtensionStatusDisabled
		if runtime != nil {
			runtime.UnloadVM()
		}
		return st, nil
	}

	if runtime != nil && st.Manifest != nil && len(st.Manifest.Settings) > 0 {
		_, saved, err := readExtensionSettings(ctx, repo, ext.ID)
		if err != nil {
			return nil, err
		}
		runtime.SetSavedSettings(saved)
	}

	// Step 6: Load Dual-VM(s) for enabled packaged extensions.
	if runtime != nil && !runtime.HasPackageGeneration() {
		var libFiles map[string][]byte
		if st.HasHooksLua || st.HasRoutesLua {
			storedFiles, fileErr := repo.GetExtensionFiles(ext.ID)
			if fileErr != nil {
				return nil, fmt.Errorf("loading lib files for extension %s: %w", ext.ID, fileErr)
			}
			libFiles = libModules(storedFiles)
		}
		spec := newPackageSpec(st, ext, libFiles)
		runtime.SetParentExecutionContext(lifecycle.executionContext)
		stop := context.AfterFunc(ctx, runtime.Cancel)
		err := runtime.PreparePackage(ctx, extService, lifecycle.extensionOptions, spec)
		stop()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			st.Status = domain.ExtensionStatusError
			st.ErrorCode = extensionLoadErrorCode(err)
			st.ErrorMessage = err.Error()
			runtime.UnloadVM()
			lifecycle.logExtensionQuarantine(repo, projectPath, ext, err.Error())
			return st, nil
		}
		// If routes.lua's on_load lifecycle hook created or updated project
		// documents during startup/approval, keep the sealed data_fingerprint
		// in marasi.db synchronized so the next project reopen does not mark
		// the rig imported_data_changed.
		if store != nil {
			afterFP, fpErr := lifecycle.computeExtensionDataFingerprint(ctx, repo, ext.ID)
			if fpErr != nil {
				return nil, fmt.Errorf("recomputing data fingerprint after on_load for %s: %w", ext.ID, fpErr)
			}
			if afterFP != liveFingerprint {
				if err := store.UpdateProjectActivationFingerprint(ctx, projectPath, projectID.String(), ext.ID.String(), st.Digest, afterFP); err != nil && !errors.Is(err, localstore.ErrNotFound) {
					return nil, fmt.Errorf("updating data fingerprint after on_load for %s: %w", ext.ID, err)
				}
			}
		}
	}

	st.Status = domain.ExtensionStatusEnabled
	st.ExtensionToken = domain.ComputeExtensionToken(st.Digest, st.GrantedPermissions)
	return st, nil
}

// newPackageState returns the state of installation id holding pkg, without a
// status.
func newPackageState(id uuid.UUID, pkg *domain.ExtensionPackage) *extensionEvalState {
	manifest := pkg.Manifest
	return &extensionEvalState{
		ID:           id,
		State:        domain.ExtensionStateInstalled,
		Digest:       pkg.Digest,
		Manifest:     &manifest,
		Index:        pkg.Index,
		Permissions:  manifest.SortedPermissions(),
		HasHooksLua:  pkg.HasHooksLua,
		HasRoutesLua: pkg.HasRoutesLua,
	}
}

// libModules returns the lib modules among files by path.
func libModules(files []domain.ExtensionFile) map[string][]byte {
	modules := make(map[string][]byte)
	for _, file := range files {
		if file.Kind == domain.ExtensionFileKindLib {
			modules[file.Path] = file.Content
		}
	}
	return modules
}

// newPackageSpec is what a runtime loads ext from. st describes ext's package,
// and libFiles are its lib modules by path.
func newPackageSpec(st *extensionEvalState, ext *domain.Extension, libFiles map[string][]byte) extensions.PackageSpec {
	spec := extensions.PackageSpec{
		HooksLua:           ext.HooksLua,
		RoutesLua:          ext.RoutesLua,
		LibFiles:           libFiles,
		Index:              st.Index,
		Permissions:        st.Permissions,
		GrantedPermissions: st.GrantedPermissions,
	}
	if st.Manifest != nil {
		spec.PackageID = st.Manifest.ID
		spec.Settings = st.Manifest.Settings
		for _, secret := range st.Manifest.Secrets {
			spec.DeclaredSecrets = append(spec.DeclaredSecrets, secret.Key)
		}
	}
	if spec.PackageID == "" && ext.PackageID != nil {
		spec.PackageID = *ext.PackageID
	}
	return spec
}

// extensionLoadErrorCode names why a package's Lua did not load.
func extensionLoadErrorCode(err error) string {
	switch {
	case errors.Is(err, extensions.ErrIndexMismatch):
		return "index_mismatch"
	case errors.Is(err, extensions.ErrMissingHookPermission):
		return "missing_hook_permission"
	default:
		return "lua_error"
	}
}

// extensionLoadError means a package installed with its approval did not load,
// so nothing was changed.
type extensionLoadError struct{ err error }

func (e *extensionLoadError) Error() string { return e.err.Error() }

func (e *extensionLoadError) Unwrap() error { return e.err }

// snapshotAutoIncludePackages copies every Extension library package marked
// auto_include = true into a brand-new project. Packages whose digest is
// already locally trusted are activated immediately (with the empty data
// fingerprint) so the open evaluation loop enables them; untrusted packages are
// inserted without activation so they open in untrusted_digest state with zero VM.
func (lifecycle *ProjectLifecycle) snapshotAutoIncludePackages(
	ctx context.Context,
	projectPath string,
	projectID uuid.UUID,
	repo marasi.RepositoryProvider,
	store *localstore.Store,
) error {
	if store == nil {
		return nil
	}
	autoPkgs, err := store.ListAutoIncludePackages(ctx)
	if err != nil {
		return fmt.Errorf("listing auto_include packages: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, libPkg := range autoPkgs {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := store.ReadArchiveByDigest(ctx, libPkg.Digest)
		if err != nil {
			if lifecycle.logger != nil {
				lifecycle.logger.Error("Skipping auto_include package with missing archive", "package_id", libPkg.PackageID, "digest", libPkg.Digest, "error", err)
			}
			continue
		}
		pkg, err := domain.ParseExtensionArchive(raw)
		if err != nil {
			if lifecycle.logger != nil {
				lifecycle.logger.Error("Skipping invalid auto_include package", "package_id", libPkg.PackageID, "error", err)
			}
			continue
		}
		if !pkg.Manifest.CompatibleWithAPILevel(APILevel) {
			if lifecycle.logger != nil {
				lifecycle.logger.Error("Skipping incompatible auto_include package", "package_id", libPkg.PackageID, "min_api_level", *pkg.Manifest.MinAPILevel)
			}
			continue
		}
		installID, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("generating installation uuid for %s: %w", pkg.Manifest.ID, err)
		}
		stored, files := domain.NewStoredPackageExtension(installID, pkg, true, now)
		if err := repo.InsertPackageExtension(stored, files); err != nil {
			if errors.Is(err, domain.ErrExtensionPackageInstalled) {
				continue
			}
			return fmt.Errorf("snapshotting auto_include package %s: %w", pkg.Manifest.ID, err)
		}
		if _, _, err := lifecycle.seedExtensionSettingsFromLibrary(ctx, repo, store, installID, pkg); err != nil {
			return fmt.Errorf("seeding auto_include settings for %s: %w", pkg.Manifest.ID, err)
		}

		// Auto-activate only when this digest is already locally trusted.
		// Global settings are chosen by the researcher on this instance
		// machine, so sealing the seeded settings fingerprint requires no
		// extra approval prompt.
		if _, err := store.GetTrustedPackage(ctx, pkg.Digest); err == nil {
			fp, err := lifecycle.computeExtensionDataFingerprint(ctx, repo, installID)
			if err != nil {
				return fmt.Errorf("computing data fingerprint for auto_include package %s: %w", pkg.Manifest.ID, err)
			}
			if _, err := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
				CanonicalPath:    projectPath,
				ProjectID:        projectID.String(),
				InstallationUUID: installID.String(),
				Digest:           pkg.Digest,
				DataFingerprint:  fp,
			}); err != nil {
				return fmt.Errorf("activating auto_include package %s: %w", pkg.Manifest.ID, err)
			}
		} else if !errors.Is(err, localstore.ErrNotFound) {
			return fmt.Errorf("checking trust for auto_include package %s: %w", pkg.Manifest.ID, err)
		}
	}
	return nil
}

func (lifecycle *ProjectLifecycle) openExtensionService(project *openProject) stagedExtensionService {
	return lifecycle.newStagedExtensionService(project.resources.Repository, project.resources.Scope)
}

// extensionInstall is what a client asked to put into the open project with
// POST /extensions.
type extensionInstall struct {
	pkg *domain.ExtensionPackage
	// reattachFrom names the removed installation whose UUID and Documents to
	// reuse, or is uuid.Nil. It is never set together with replace.
	reattachFrom uuid.UUID
	// replace puts pkg over the installed copy with the same package ID.
	replace bool
	// approve approves pkg and starts it, once it is known to load, and marks it
	// as a development version. It is never set for a library package or
	// together with reattachFrom.
	approve bool
	// awaitApproval keeps pkg waiting for approval even when its digest is
	// already approved and there is no saved data. It is never set together
	// with approve.
	awaitApproval bool
	// hasRigToken and rigToken carry the optional X-Marasi-Rig-Token header so
	// POST /rigs can reject stale concurrent edits with 409 rig_changed.
	hasRigToken bool
	rigToken    string
}

// installExtension puts install.pkg into the open project and returns the
// installation with the name of the event to publish, which is empty when
// nothing changed. A package starts at once only when its digest is already
// approved on this instance machine, there is no saved data to review and
// install.awaitApproval is not set, or when install.approve is set. The caller holds project work admission.
func (lifecycle *ProjectLifecycle) installExtension(ctx context.Context, install extensionInstall) (*domain.Extension, extensionEvalState, string, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, "", errNoOpenProject
	}
	project.packageMu.Lock()
	defer project.packageMu.Unlock()

	manifest := install.pkg.Manifest
	if !manifest.CompatibleWithAPILevel(APILevel) {
		return nil, extensionEvalState{}, "", fmt.Errorf("%w: package %s requires API level %d (instance API level %d)",
			domain.ErrIncompatibleAPILevel, manifest.ID, *manifest.MinAPILevel, APILevel)
	}
	if install.hasRigToken {
		installed, err := findInstalledPackage(project.resources.Repository, manifest.ID)
		if err != nil {
			return nil, extensionEvalState{}, "", err
		}
		var currentToken string
		if installed != nil {
			currentToken = lifecycle.extensionToken(installed.ID)
		}
		if install.rigToken == "" || currentToken == "" || install.rigToken != currentToken {
			return nil, extensionEvalState{}, "", errExtensionTokenChanged
		}
	}
	store, err := lifecycle.localStore.getIfExists(ctx)
	if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
		return nil, extensionEvalState{}, "", err
	}

	if install.approve {
		return lifecycle.installApprovedExtension(ctx, project, install)
	}
	if install.replace {
		installed, err := findInstalledPackage(project.resources.Repository, manifest.ID)
		if err != nil {
			return nil, extensionEvalState{}, "", err
		}
		if installed != nil {
			if st, ok := lifecycle.extensionState(installed.ID); ok && st.Digest == install.pkg.Digest {
				return lifecycle.markInstalledVersion(ctx, project, store, installed, st, false)
			}
			stored, st, err := lifecycle.replaceExtensionPackage(ctx, project, store, installed, install)
			return stored, st, eventExtensionUpdated, err
		}
	}
	stored, st, err := lifecycle.addExtensionPackage(ctx, project, store, install)
	return stored, st, eventExtensionAdded, err
}

// markInstalledVersion records whether the version that is already installed
// was now put there by a development push, and changes nothing else. st is the
// state of installed. The event to publish is empty when the mark was already
// right. The caller holds project.packageMu.
func (lifecycle *ProjectLifecycle) markInstalledVersion(ctx context.Context, project *openProject, store *localstore.Store, installed *domain.Extension, st extensionEvalState, development bool) (*domain.Extension, extensionEvalState, string, error) {
	if store == nil || st.Development == development {
		return installed, st, "", nil
	}
	digest := ""
	if development {
		digest = st.Digest
	}
	if err := store.SetDevelopmentDigest(ctx, project.path, project.projectID.String(), installed.ID.String(), digest); err != nil {
		return nil, extensionEvalState{}, "", err
	}
	marked := st
	marked.Development = development
	published := lifecycle.setExtensionState(project, &marked)
	return installed, published, eventExtensionUpdated, nil
}

// findInstalledPackage returns the installed copy of packageID, or nil when
// there is none. A project file from elsewhere can hold two, so it refuses
// instead of guessing.
func findInstalledPackage(repo marasi.RepositoryProvider, packageID string) (*domain.Extension, error) {
	all, err := repo.GetExtensions()
	if err != nil {
		return nil, err
	}
	var found *domain.Extension
	for _, ext := range all {
		if ext.State == domain.ExtensionStateRemoved || ext.PackageID == nil || *ext.PackageID != packageID {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one copy of %s: %w", packageID, domain.ErrExtensionPackageInstalled)
		}
		found = ext
	}
	return found, nil
}

// addExtensionPackage adds install.pkg to project as a new installation, or onto
// the removed installation install.reattachFrom, whose saved data then always waits for
// approval. The caller holds project.packageMu.
func (lifecycle *ProjectLifecycle) addExtensionPackage(ctx context.Context, project *openProject, store *localstore.Store, install extensionInstall) (*domain.Extension, extensionEvalState, error) {
	pkg, reattachFrom := install.pkg, install.reattachFrom
	now := time.Now().UTC().Truncate(time.Second)
	var stored *domain.Extension
	if reattachFrom != uuid.Nil {
		candidate, files := domain.NewStoredPackageExtension(reattachFrom, pkg, true, now)
		reattached, err := project.resources.Repository.ReattachPackageExtension(candidate, files)
		if err != nil {
			return nil, extensionEvalState{}, err
		}
		stored = reattached
	} else {
		installID, err := uuid.NewV7()
		if err != nil {
			return nil, extensionEvalState{}, fmt.Errorf("generating installation uuid: %w", err)
		}
		candidate, files := domain.NewStoredPackageExtension(installID, pkg, true, now)
		if err := project.resources.Repository.InsertPackageExtension(candidate, files); err != nil {
			return nil, extensionEvalState{}, err
		}
		stored = candidate
	}

	if store != nil {
		if reattachFrom != uuid.Nil {
			// Ensure reattached installations always start unactivated for explicit
			// imported-data review even if the package digest is already trusted.
			if err := store.DeleteProjectActivation(ctx, project.path, project.projectID.String(), stored.ID.String()); err != nil {
				return nil, extensionEvalState{}, err
			}
		} else {
			seededMeta, _, err := lifecycle.seedExtensionSettingsFromLibrary(ctx, project.resources.Repository, store, stored.ID, pkg)
			if err != nil {
				return nil, extensionEvalState{}, err
			}
			if seededMeta != nil && lifecycle.publishEvent != nil {
				lifecycle.publishEvent("document.created", *seededMeta)
			}
			if err := lifecycle.activateApprovedPackage(ctx, project, store, stored.ID, newPackageChange(project, stored.ID), install, false); err != nil {
				return nil, extensionEvalState{}, err
			}
		}
	}

	runtime := lifecycle.newExtensionRuntime(stored)
	st, err := lifecycle.evaluateAndLoadExtension(
		ctx,
		project.path,
		project.projectID,
		project.resources.Repository,
		lifecycle.openExtensionService(project),
		store,
		stored,
		runtime,
	)
	if err != nil {
		return nil, extensionEvalState{}, err
	}

	published := lifecycle.publishExtensionRuntime(project, runtime, st)
	return stored, published, nil
}

// replaceExtensionPackage puts install.pkg, whose digest differs, over installed. It
// keeps the installation UUID, Documents, logs and enabled state, and stops the
// old version. The caller holds project.packageMu.
func (lifecycle *ProjectLifecycle) replaceExtensionPackage(ctx context.Context, project *openProject, store *localstore.Store, installed *domain.Extension, install extensionInstall) (*domain.Extension, extensionEvalState, error) {
	id, pkg := installed.ID, install.pkg
	old, _ := lifecycle.extensionState(id)
	approved, err := approvedPermissions(ctx, store, old.Digest)
	if err != nil {
		return nil, extensionEvalState{}, err
	}

	replacement, files := domain.NewStoredPackageExtension(id, pkg, installed.Enabled, time.Now().UTC().Truncate(time.Second))
	replacement.InstalledAt = installed.InstalledAt
	if err := project.resources.Repository.ReplacePackageExtension(replacement, files); err != nil {
		return nil, extensionEvalState{}, err
	}
	runtime := findExtensionRuntime(lifecycle.proxy, id)
	if runtime != nil {
		runtime.UnloadVM()
		runtime.UpdatePackageMetadata(replacement)
	}
	// The project now holds pkg, so its state must say so even if a step below
	// fails or the client leaves.
	waiting := newPackageState(id, pkg)
	waiting.Status = domain.ExtensionStatusUntrusted
	waiting.TrustReason = domain.TrustReasonUntrustedDigest
	lifecycle.setExtensionState(project, waiting)

	if store != nil {
		change := newPackageChange(project, id)
		change.Replaced, change.ReplacedPermissions = true, approved
		if err := lifecycle.activateApprovedPackage(ctx, project, store, id, change, install, true); err != nil {
			return nil, extensionEvalState{}, err
		}
	}
	st, err := lifecycle.evaluateAndLoadExtension(
		ctx,
		project.path,
		project.projectID,
		project.resources.Repository,
		lifecycle.openExtensionService(project),
		store,
		replacement,
		runtime,
	)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	published := lifecycle.setExtensionState(project, st)
	return replacement, published, nil
}

// installApprovedExtension puts install.pkg into project and approves it in one
// step. The package is loaded first: when that fails, it returns an
// *extensionLoadError. Then, and when the approval cannot be stored, the
// installed copy keeps running unchanged. A
// disabled copy stays disabled. The caller holds project.packageMu.
// docs/adr/2026-12-28-development-pushes-skip-approval.md says who may ask for it.
func (lifecycle *ProjectLifecycle) installApprovedExtension(ctx context.Context, project *openProject, install extensionInstall) (*domain.Extension, extensionEvalState, string, error) {
	fail := func(err error) (*domain.Extension, extensionEvalState, string, error) {
		return nil, extensionEvalState{}, "", err
	}
	store, err := lifecycle.localStore.get(ctx)
	if err != nil {
		return fail(err)
	}
	pkg := install.pkg
	repo := project.resources.Repository
	var installed *domain.Extension
	if install.replace {
		if installed, err = findInstalledPackage(repo, pkg.Manifest.ID); err != nil {
			return fail(err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	var stored *domain.Extension
	var files []domain.ExtensionFile
	var runtime *extensions.Runtime
	var approved, replaced []domain.ExtensionPermission
	event := eventExtensionAdded
	if installed == nil {
		id, err := uuid.NewV7()
		if err != nil {
			return fail(fmt.Errorf("generating installation uuid: %w", err))
		}
		stored, files = domain.NewStoredPackageExtension(id, pkg, true, now)
		runtime = lifecycle.newExtensionRuntime(stored)
	} else {
		event = eventExtensionUpdated
		old, _ := lifecycle.extensionState(installed.ID)
		if old.Digest == pkg.Digest && (old.Status == domain.ExtensionStatusEnabled || old.Status == domain.ExtensionStatusDisabled) {
			return lifecycle.markInstalledVersion(ctx, project, store, installed, old, true)
		}
		replaced = old.ReplacedPermissions
		if old.Digest != pkg.Digest {
			if approved, err = approvedPermissions(ctx, store, old.Digest); err != nil {
				return fail(err)
			}
		}
		if approved != nil {
			replaced = approved
		}
		stored, files = domain.NewStoredPackageExtension(installed.ID, pkg, installed.Enabled, now)
		stored.InstalledAt = installed.InstalledAt
		if runtime = findExtensionRuntime(lifecycle.proxy, installed.ID); runtime == nil {
			return fail(errExtensionNotFound)
		}
	}

	st := newPackageState(stored.ID, pkg)
	st.Status = domain.ExtensionStatusDisabled
	st.GrantedPermissions = st.Permissions
	st.ReplacedPermissions = replaced

	// The runtime may not hold the saved settings yet: it reads them only for a
	// version that declares some.
	_, savedSettings, err := readExtensionSettings(ctx, repo, stored.ID)
	if err != nil {
		return fail(err)
	}

	var oldFiles []domain.ExtensionFile
	if installed != nil {
		if oldFiles, err = repo.GetExtensionFiles(installed.ID); err != nil {
			return fail(err)
		}
	}
	// undo takes pkg (and any seeded settings document) out of the project
	// again after an approval that failed.
	undo := func() error {
		if installed == nil {
			return repo.PurgeExtensionByUUID(stored.ID)
		}
		return repo.ReplacePackageExtension(installed, oldFiles)
	}
	approve := func(ctx context.Context) error {
		if err := lifecycle.keepCurrentSettings(ctx, project, stored.ID); err != nil {
			return err
		}
		change := newPackageChange(project, stored.ID)
		change.Replaced, change.ReplacedPermissions = installed != nil, approved
		change.Development = true
		return lifecycle.recordExtensionApproval(ctx, project, store, stored.ID, change, evaluatedExtensionIdentity{
			digest:      pkg.Digest,
			packageID:   pkg.Manifest.ID,
			permissions: st.Permissions,
		})
	}

	// loaded means pkg's Lua loaded, and swapped that the project holds pkg.
	loaded, swapped := false, false
	commit := func() error {
		loaded = true
		// A client that leaves now must not stop the swap halfway.
		ctx := context.WithoutCancel(ctx)
		var seededMeta *domain.DocumentMetadata
		if installed == nil {
			if err := repo.InsertPackageExtension(stored, files); err != nil {
				return err
			}
			swapped = true
			var seededValues map[string]any
			var err error
			seededMeta, seededValues, err = lifecycle.seedExtensionSettingsFromLibrary(ctx, repo, store, stored.ID, pkg)
			if err != nil {
				if undoErr := undo(); undoErr != nil {
					return errors.Join(err, fmt.Errorf("removing failed fresh install: %w", undoErr))
				}
				swapped = false
				return err
			}
			savedSettings = seededValues
		} else {
			if err := repo.ReplacePackageExtension(stored, files); err != nil {
				return err
			}
			swapped = true
		}
		if err := approve(ctx); err != nil {
			if undoErr := undo(); undoErr != nil {
				return errors.Join(err, fmt.Errorf("restoring the previous version: %w", undoErr))
			}
			swapped = false
			return err
		}
		if seededMeta != nil && lifecycle.publishEvent != nil {
			lifecycle.publishEvent("document.created", *seededMeta)
		}
		st.Development = true
		runtime.SetSavedSettings(savedSettings)
		return nil
	}

	spec := newPackageSpec(st, stored, libModules(files))
	service := lifecycle.openExtensionService(project)
	if stored.Enabled {
		if !runtime.HasPackageGeneration() {
			runtime.SetParentExecutionContext(lifecycle.executionContext)
		}
		err = runtime.SwapPackage(ctx, service, lifecycle.extensionOptions, spec, commit)
	} else {
		// Load it aside, only to know that it does; skip on_load for disabled rigs.
		probeSpec := spec
		probeSpec.SkipOnLoad = true
		probe := lifecycle.newExtensionRuntime(stored)
		err = probe.SwapPackage(ctx, service, nil, probeSpec, commit)
		probe.UnloadVM()
	}
	if !swapped && installed == nil {
		runtime.Cancel()
	}
	switch {
	case err == nil:
	case ctx.Err() != nil && !swapped:
		return fail(ctx.Err())
	case !loaded:
		return fail(&extensionLoadError{err})
	case !swapped:
		return fail(err)
	default:
		// The project holds pkg, but it could not be started or taken out
		// again. It waits for approval like any other package.
		runtime.UnloadVM()
		st.Status = domain.ExtensionStatusUntrusted
		st.TrustReason = domain.TrustReasonUnactivatedProject
		st.GrantedPermissions = nil
	}

	if err == nil && stored.Enabled {
		st.Status = domain.ExtensionStatusEnabled
		st.ExtensionToken = domain.ComputeExtensionToken(st.Digest, st.GrantedPermissions)
	}
	var published extensionEvalState
	if installed == nil {
		published = lifecycle.publishExtensionRuntime(project, runtime, st)
	} else {
		runtime.UpdatePackageMetadata(stored)
		published = lifecycle.setExtensionState(project, st)
	}
	if err != nil {
		return fail(err)
	}
	// The old version ran until the swap, so it can have saved data after the
	// approval was recorded.
	if err := lifecycle.refreshProjectExtensionDataFingerprint(context.WithoutCancel(ctx), project, stored.ID); err != nil {
		return fail(err)
	}
	return stored, published, event, nil
}

// approvedPermissions returns the permissions approved for digest on this
// instance machine, or nil when it is not approved.
func approvedPermissions(ctx context.Context, store *localstore.Store, digest string) ([]domain.ExtensionPermission, error) {
	if store == nil || digest == "" {
		return nil, nil
	}
	trusted, err := store.GetTrustedPackage(ctx, digest)
	if errors.Is(err, localstore.ErrNotFound) {
		return nil, nil
	}
	return trusted.GrantedPermissions, err
}

// publishExtensionRuntime makes a new installation's runtime and state part of
// project. The caller holds project.packageMu.
func (lifecycle *ProjectLifecycle) publishExtensionRuntime(project *openProject, runtime *extensions.Runtime, st *extensionEvalState) extensionEvalState {
	published := lifecycle.setExtensionState(project, st)
	project.extensionsMu.Lock()
	project.resources.Extensions = append(slices.Clip(project.resources.Extensions), runtime)
	project.extensionsMu.Unlock()
	lifecycle.proxy.AddExtension(runtime)
	return published
}

// newPackageChange returns an empty change to installation id of project.
func newPackageChange(project *openProject, id uuid.UUID) localstore.PackageChange {
	return localstore.PackageChange{
		CanonicalPath:    project.path,
		ProjectID:        project.projectID.String(),
		InstallationUUID: id.String(),
	}
}

// activateApprovedPackage stores change for installation id, and with it
// activates install.pkg when its digest is already approved on this instance
// machine, install.awaitApproval is not set, and either requireEmptyData is
// false (fresh install whose only data is global library settings seeded by
// this instance) or the installation has no saved data. Otherwise the
// installation waits for approval. The caller holds project.packageMu.
func (lifecycle *ProjectLifecycle) activateApprovedPackage(ctx context.Context, project *openProject, store *localstore.Store, id uuid.UUID, change localstore.PackageChange, install extensionInstall, requireEmptyData bool) error {
	if install.awaitApproval {
		return store.ApplyPackageChange(ctx, change)
	}
	digest := install.pkg.Digest
	project.fingerprintMu.Lock()
	defer project.fingerprintMu.Unlock()
	_, err := store.GetTrustedPackage(ctx, digest)
	if err != nil && !errors.Is(err, localstore.ErrNotFound) {
		return err
	}
	if err == nil {
		fingerprint, err := lifecycle.computeExtensionDataFingerprint(ctx, project.resources.Repository, id)
		if err != nil {
			return err
		}
		if !requireEmptyData || fingerprint == domain.EmptyExtensionDataFingerprint() {
			change.Digest, change.DataFingerprint = digest, fingerprint
		}
	}
	return store.ApplyPackageChange(ctx, change)
}

// extensionApproval is what a client reviewed and approves, and the body of
// POST /rigs/{id}/approve.
type extensionApproval struct {
	// Digest is the reviewed package digest.
	Digest string `json:"digest"`
	// SettingsToken is the optional precondition token from GET /rigs/{id}
	// naming the saved settings state that was reviewed ("none" when nothing
	// was saved). When set and no longer matching, approval is refused with
	// 409 rig_settings_changed.
	SettingsToken *string `json:"settings_token"`
	// Settings are Rig setting values to save over the ones already
	// saved. The rig reads them from its first run.
	Settings map[string]any `json:"settings"`
}

// approveExtension approves installation id for the open project and loads its
// VM when enabled. It covers a digest new to this instance machine, one trusted
// elsewhere but not activated here, and project data that changed outside
// Marasi. It refuses with errExtensionPackageChanged, approving nothing, when
// the installed package is not the reviewed one, with
// errExtensionSettingsChanged when the optional settings precondition no longer
// matches the saved settings document, and with
// domain.ErrInvalidExtensionSettings when a setting value is not valid. It
// changes no project data except the settings it is given.
// The caller holds project admission.
func (lifecycle *ProjectLifecycle) approveExtension(ctx context.Context, id uuid.UUID, approval extensionApproval) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
	project.packageMu.Lock()
	defer project.packageMu.Unlock()

	stored, err := project.resources.Repository.GetExtensionByUUID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, extensionEvalState{}, errExtensionNotFound
	}
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if stored.State == domain.ExtensionStateRemoved {
		return nil, extensionEvalState{}, errExtensionRemoved
	}

	ident, err := evaluateStoredExtensionIdentity(ctx, project.resources.Repository, stored)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if ident.digest != approval.Digest {
		return nil, extensionEvalState{}, errExtensionPackageChanged
	}
	if approval.SettingsToken != nil {
		existing, _, err := readExtensionSettings(ctx, project.resources.Repository, id)
		if err != nil {
			return nil, extensionEvalState{}, err
		}
		if *approval.SettingsToken != formatExtensionSettingsToken(existing) {
			return nil, extensionEvalState{}, errExtensionSettingsChanged
		}
	}

	store, err := lifecycle.localStore.get(ctx)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if err := lifecycle.saveApprovedSettings(ctx, project, id, ident.manifest.Settings, approval.Settings); err != nil {
		return nil, extensionEvalState{}, err
	}
	if err := lifecycle.recordExtensionApproval(ctx, project, store, id, newPackageChange(project, id), ident); err != nil {
		return nil, extensionEvalState{}, err
	}

	runtime := findExtensionRuntime(lifecycle.proxy, id)
	st, err := lifecycle.evaluateAndLoadExtension(
		ctx,
		project.path,
		project.projectID,
		project.resources.Repository,
		lifecycle.openExtensionService(project),
		store,
		stored,
		runtime,
	)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	published := lifecycle.setExtensionState(project, st)
	return stored, published, nil
}

// recordExtensionApproval stores change for installation id, and with it
// activates ident's digest with the current data fingerprint and trusts that
// digest and its declared permissions on this instance machine. The caller
// holds project.packageMu and has checked that ident is what was approved.
func (lifecycle *ProjectLifecycle) recordExtensionApproval(ctx context.Context, project *openProject, store *localstore.Store, id uuid.UUID, change localstore.PackageChange, ident evaluatedExtensionIdentity) error {
	project.fingerprintMu.Lock()
	defer project.fingerprintMu.Unlock()
	fingerprint, err := lifecycle.syncExtensionDataFingerprint(ctx, project.resources.Repository, id)
	if err != nil {
		return err
	}
	change.Digest, change.DataFingerprint = ident.digest, fingerprint
	change.Approval = &localstore.PackageApproval{PackageID: ident.packageID, Permissions: ident.permissions}
	return store.ApplyPackageChange(ctx, change)
}

// setExtensionEnabled enables or disables an installation. Enabling refuses
// untrusted or validation-failed extensions; disabling tears down the Lua VM
// immediately. The caller holds project admission.
func (lifecycle *ProjectLifecycle) setExtensionEnabled(ctx context.Context, id uuid.UUID, enabled bool) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
	project.packageMu.Lock()
	defer project.packageMu.Unlock()

	stored, err := project.resources.Repository.GetExtensionByUUID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, extensionEvalState{}, errExtensionNotFound
	}
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if stored.State == domain.ExtensionStateRemoved {
		return nil, extensionEvalState{}, errExtensionRemoved
	}
	runtime := findExtensionRuntime(lifecycle.proxy, id)
	if runtime == nil {
		return nil, extensionEvalState{}, errExtensionNotFound
	}

	store, err := lifecycle.localStore.getIfExists(ctx)
	if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
		return nil, extensionEvalState{}, err
	}

	if enabled {
		// Re-check trust and validation before flipping enabled=true.
		probe := *stored
		probe.Enabled = false
		checkState, err := lifecycle.evaluateAndLoadExtension(
			ctx,
			project.path,
			project.projectID,
			project.resources.Repository,
			lifecycle.openExtensionService(project),
			store,
			&probe,
			nil,
		)
		if err != nil {
			return nil, extensionEvalState{}, err
		}
		if checkState.ValidationErr != nil {
			return nil, extensionEvalState{}, checkState.ValidationErr
		}
		if checkState.Status == domain.ExtensionStatusUntrusted {
			return nil, extensionEvalState{}, errExtensionUntrusted
		}
	}

	if err := runtime.SetEnabled(project.resources.Repository, enabled); err != nil {
		return nil, extensionEvalState{}, err
	}
	stored.Enabled = enabled

	if !enabled {
		runtime.UnloadVM()
	}

	st, err := lifecycle.evaluateAndLoadExtension(
		ctx,
		project.path,
		project.projectID,
		project.resources.Repository,
		lifecycle.openExtensionService(project),
		store,
		stored,
		runtime,
	)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	published := lifecycle.setExtensionState(project, st)
	return stored, published, nil
}

// uninstallExtension uninstalls id from the open project.
// When deleteData is false (default), it tears down any VM, removes
// extension-owned scope rules, revokes local activation, strips extension_files
// and package code, and marks the row dormant (state = 'removed') while
// preserving owned Documents.
// The caller holds project work admission.
func (lifecycle *ProjectLifecycle) uninstallExtension(ctx context.Context, id uuid.UUID, deleteData bool) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
	project.packageMu.Lock()
	defer project.packageMu.Unlock()

	stored, err := project.resources.Repository.GetExtensionByUUID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, extensionEvalState{}, errExtensionNotFound
	}
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if !deleteData && stored.State == domain.ExtensionStateRemoved {
		return nil, extensionEvalState{}, errExtensionRemoved
	}

	if runtime := findExtensionRuntime(lifecycle.proxy, id); runtime != nil {
		lifecycle.proxy.RemoveExtension(runtime)
		runtime.UnloadVM()
		project.extensionsMu.Lock()
		project.resources.Extensions = slices.DeleteFunc(slices.Clone(project.resources.Extensions), func(loaded *extensions.Runtime) bool {
			return loaded == runtime
		})
		project.extensionsMu.Unlock()
	}

	if _, err := project.resources.Scope.DeleteOwnedRules(scope.ExtensionActor(id.String())); err != nil {
		return nil, extensionEvalState{}, fmt.Errorf("deleting the scope rules of extension %s: %w", id, err)
	}

	if store, err := lifecycle.localStore.getIfExists(ctx); err == nil && store != nil {
		if err := store.DeleteProjectActivation(ctx, project.path, project.projectID.String(), id.String()); err != nil {
			return nil, extensionEvalState{}, err
		}
	} else if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
		return nil, extensionEvalState{}, err
	}

	if deleteData {
		if err := project.resources.Repository.PurgeExtensionByUUID(id); err != nil {
			return nil, extensionEvalState{}, err
		}
		project.extensionsMu.Lock()
		delete(project.extStates, id)
		project.extensionsMu.Unlock()
		purged := *stored
		purged.State = domain.ExtensionStateRemoved
		purged.Enabled = false
		return &purged, extensionEvalState{
			ID:     id,
			State:  domain.ExtensionStateRemoved,
			Status: domain.ExtensionStatusRemoved,
		}, nil
	}

	now := time.Now().UTC().Truncate(time.Second)
	updated, err := project.resources.Repository.MarkExtensionRemoved(id, now)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	dormantState := &extensionEvalState{
		ID:     id,
		State:  domain.ExtensionStateRemoved,
		Status: domain.ExtensionStatusRemoved,
	}
	published := lifecycle.setExtensionState(project, dormantState)
	return updated, published, nil
}

// revokePackageTrust removes digest from store and stops the extensions of the
// open project that run it. It returns them, so the caller can publish events.
// It holds packageMu throughout, so an extension that is loading digest is
// stopped once it has loaded.
func (lifecycle *ProjectLifecycle) revokePackageTrust(ctx context.Context, store *localstore.Store, digest string) ([]revokedExtensionMatch, error) {
	if lifecycle == nil {
		return nil, store.RevokePackageDigest(ctx, digest)
	}
	project := lifecycle.openProject()
	if project != nil {
		project.packageMu.Lock()
		defer project.packageMu.Unlock()
	}
	if err := store.RevokePackageDigest(ctx, digest); err != nil {
		return nil, err
	}
	// Another project can have opened since, after stopUntrustedExtensions
	// still found digest approved.
	if current := lifecycle.openProject(); current != project && current != nil {
		current.packageMu.Lock()
		defer current.packageMu.Unlock()
		project = current
	}
	return stopRevokedExtensions(project, digest), nil
}

// stopUntrustedExtensions stops the extensions of project whose approval was
// revoked after they were loaded for opening it. Call it once project is the
// open one and before its work is admitted: a later revocation finds the
// project itself.
func (lifecycle *ProjectLifecycle) stopUntrustedExtensions(ctx context.Context, project *openProject) {
	project.packageMu.Lock()
	defer project.packageMu.Unlock()
	digests := make(map[string]bool)
	project.extensionsMu.Lock()
	for _, st := range project.extStates {
		if st.Status == domain.ExtensionStatusEnabled || st.Status == domain.ExtensionStatusDisabled {
			digests[st.Digest] = true
		}
	}
	project.extensionsMu.Unlock()
	if len(digests) == 0 {
		return
	}
	// The project is open now, so a caller that left must not skip the check.
	ctx = context.WithoutCancel(ctx)
	store, storeErr := lifecycle.localStore.getIfExists(ctx)
	for _, digest := range slices.Sorted(maps.Keys(digests)) {
		err := storeErr
		if err == nil && store != nil {
			if _, err = store.GetTrustedPackage(ctx, digest); err == nil {
				continue
			}
		}
		if err != nil && !errors.Is(err, localstore.ErrNotFound) {
			lifecycle.logError("Failed to check an extension's approval, so it was stopped", project.path, err)
		}
		stopRevokedExtensions(project, digest)
	}
}

// stopRevokedExtensions tears down the VMs of project's extensions whose
// package digest is digest, sets them to untrusted (untrusted_digest), and
// returns them. The caller holds project.packageMu.
func stopRevokedExtensions(project *openProject, digest string) []revokedExtensionMatch {
	if project == nil {
		return nil
	}

	type candidate struct {
		runtime *extensions.Runtime
		state   *extensionEvalState
	}
	var matches []candidate
	project.extensionsMu.Lock()
	for _, rt := range project.resources.Extensions {
		st := project.extStates[rt.Data.ID]
		if st == nil || st.Digest != digest || st.ValidationErr != nil {
			continue
		}
		matches = append(matches, candidate{runtime: rt, state: st})
	}
	project.extensionsMu.Unlock()

	results := make([]revokedExtensionMatch, 0, len(matches))
	for _, m := range matches {
		m.runtime.UnloadVM()
		project.extensionsMu.Lock()
		if cur := project.extStates[m.runtime.Data.ID]; cur != nil && cur.Digest == digest && cur.ValidationErr == nil {
			updated := *cur
			updated.Status = domain.ExtensionStatusUntrusted
			updated.TrustReason = domain.TrustReasonUntrustedDigest
			updated.GrantedPermissions = nil
			updated.ExtensionToken = ""
			updated.ErrorCode = ""
			updated.ErrorMessage = ""
			project.extStates[m.runtime.Data.ID] = &updated
			results = append(results, revokedExtensionMatch{
				data:  m.runtime.MetadataSnapshot(),
				state: updated,
			})
		}
		project.extensionsMu.Unlock()
	}
	return results
}

// revokeCheckpointTrust removes digest from store and stops the open project's
// Checkpoint script when it runs digest, returning the resulting snapshot when
// revoked. It holds packageMu throughout, so a project that just finished
// checking trust is still caught.
func (lifecycle *ProjectLifecycle) revokeCheckpointTrust(ctx context.Context, store *localstore.Store, digest string) (extensions.CheckpointSnapshot, bool, error) {
	if lifecycle == nil {
		return extensions.CheckpointSnapshot{}, false, store.RevokeCheckpointScript(ctx, digest)
	}
	project := lifecycle.openProject()
	if project != nil {
		project.packageMu.Lock()
		defer project.packageMu.Unlock()
	}
	if err := store.RevokeCheckpointScript(ctx, digest); err != nil {
		return extensions.CheckpointSnapshot{}, false, err
	}
	// Another project can have opened since, after stopUntrustedCheckpoint
	// still found digest trusted.
	if current := lifecycle.openProject(); current != project && current != nil {
		current.packageMu.Lock()
		defer current.packageMu.Unlock()
		project = current
	}
	if project != nil && project.resources.Checkpoint != nil {
		if project.resources.Checkpoint.RevokeIfDigest(digest) {
			return project.resources.Checkpoint.Snapshot(), true, nil
		}
	}
	return extensions.CheckpointSnapshot{}, false, nil
}

// stopUntrustedCheckpoint stops the Checkpoint script of project when its trust
// was revoked after prepareCheckpoint checked it, or when trust cannot be read.
// Call it once project is the open one and before its work is admitted: a later
// revocation finds the project itself.
func (lifecycle *ProjectLifecycle) stopUntrustedCheckpoint(ctx context.Context, project *openProject) {
	if lifecycle == nil || project == nil || project.resources.Checkpoint == nil {
		return
	}
	project.packageMu.Lock()
	defer project.packageMu.Unlock()

	cp := project.resources.Checkpoint
	snap := cp.Snapshot()
	if snap.IsDefault || snap.ScriptStatus == domain.CheckpointScriptStatusUntrusted {
		return
	}
	// The project is open now, so a caller that left must not skip the check.
	ctx = context.WithoutCancel(ctx)
	trusted, err := lifecycle.isCheckpointScriptTrusted(ctx, snap.Digest)
	if err == nil && trusted {
		return
	}
	if err != nil {
		lifecycle.logError("Failed to check the Checkpoint script's trust, so it was stopped", project.path, err)
	}
	cp.RevokeIfDigest(snap.Digest)
}

type revokedExtensionMatch struct {
	data  domain.Extension
	state extensionEvalState
}

func packErrorHTTPCode(err *extensions.PackError) (int, string) {
	if err == nil || len(err.Errors) == 0 {
		return http.StatusBadRequest, "invalid_rig_archive"
	}
	for _, diag := range err.Errors {
		switch diag.Code {
		case "archive_too_large", "file_too_large":
			return http.StatusRequestEntityTooLarge, "archive_too_large"
		}
	}
	for _, diag := range err.Errors {
		switch diag.Code {
		case "incompatible_api_level":
			return http.StatusBadRequest, "incompatible_api_level"
		case "invalid_rig_manifest", "missing_manifest":
			return http.StatusBadRequest, "invalid_rig_manifest"
		case "invalid_rig_index", "index_mismatch":
			return http.StatusBadRequest, "invalid_rig_index"
		case "missing_hook_permission":
			return http.StatusBadRequest, "missing_hook_permission"
		}
	}
	code := err.Errors[0].Code
	if code == "" {
		code = "invalid_rig_archive"
	}
	return http.StatusBadRequest, code
}

func writeExtensionError(w http.ResponseWriter, r *http.Request, err error) {
	if loadErr, ok := errors.AsType[*extensionLoadError](err); ok {
		writeRefusal(w, r, http.StatusBadRequest, extensionLoadErrorCode(loadErr), loadErr.Error())
		return
	}
	if packErr, ok := errors.AsType[*extensions.PackError](err); ok {
		status, code := packErrorHTTPCode(packErr)
		writeRefusal(w, r, status, code, packErr.Error())
		return
	}
	switch {
	case errors.Is(err, errNoOpenProject),
		errors.Is(err, errLocalStoreUnavailable),
		errors.Is(err, errExtensionNotFound),
		errors.Is(err, sql.ErrNoRows),
		errors.Is(err, localstore.ErrNotFound),
		errors.Is(err, os.ErrNotExist):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, errExtensionRemoved):
		writeErrorCode(w, r, http.StatusConflict, "rig_removed")
	case errors.Is(err, errExtensionPackageChanged), errors.Is(err, errExtensionTokenChanged):
		writeRefusal(w, r, http.StatusConflict, "rig_changed", err.Error())
	case errors.Is(err, errExtensionSettingsChanged), errors.Is(err, localstore.ErrLibrarySettingsConflict):
		writeRefusal(w, r, http.StatusConflict, "rig_settings_changed", err.Error())
	case errors.Is(err, errExtensionUntrusted):
		writeErrorCode(w, r, http.StatusConflict, "rig_untrusted")
	case errors.Is(err, domain.ErrExtensionPackageInstalled):
		writeErrorCode(w, r, http.StatusConflict, "rig_already_installed")
	case errors.Is(err, domain.ErrExtensionNotRemoved):
		writeErrorCode(w, r, http.StatusConflict, "rig_not_removed")
	case errors.Is(err, domain.ErrExtensionPackageMismatch):
		writeErrorCode(w, r, http.StatusConflict, "package_id_mismatch")
	case errors.Is(err, domain.ErrInvalidPackageDigest):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_package_digest", err.Error())
	case errors.Is(err, domain.ErrInvalidPackageID):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_package_id", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionSettings):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_rig_settings", err.Error())
	case errors.Is(err, domain.ErrDocumentTooLarge):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "document_too_large", err.Error())
	case errors.Is(err, domain.ErrInvalidSecretKey):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_secret_key", err.Error())
	case errors.Is(err, localstore.ErrInvalidSecretValue):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_secret_value", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionArchive):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_rig_archive", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionManifest):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_rig_manifest", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionIndex):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_rig_index", err.Error())
	case errors.Is(err, domain.ErrIncompatibleAPILevel):
		writeRefusal(w, r, http.StatusBadRequest, "incompatible_api_level", err.Error())
	case errors.Is(err, domain.ErrExtensionArchiveTooLarge):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "archive_too_large", err.Error())
	case errors.Is(err, errInvalidExtensionLibraryRequest), errors.Is(err, errInvalidExtensionRequest):
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
	case errors.Is(err, domain.ErrNewerMarasi):
		writeRefusal(w, r, http.StatusConflict, "newer_marasi_required", err.Error())
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
