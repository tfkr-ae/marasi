package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	defaultWorkshopExtensionID = uuid.MustParse("01937d13-9632-7f84-add5-14ec2c2c7f43")

	errExtensionNotFound    = errors.New("extension not found")
	errExtensionRemoved     = errors.New("extension is removed")
	errExtensionUntrusted   = errors.New("extension is untrusted")
	errExtensionNotPackaged = errors.New("extension is not a package")
	errExtensionPackaged    = errors.New("extension is a package")
	errExtensionBuiltIn     = errors.New("extension is built-in")
)

const defaultWorkshopLua = `--[[
Welcome to the Marasi Workshop

Marasi calls the functions you define here for each request and response in
scope. To try it, copy this example below the comment:

function processRequest(request)
	request:headers():set("X-Workshop", "hello")
	print(request:method(), request:path())
end

function processResponse(response)
	response:headers():set("X-Workshop", "hello")
	print(response:status_code(), response:content_type())
end

Everything you can call: run marasi extension api, or read
https://marasi.app/docs/
]]--
`

// isImplicitlyTrustedBuiltIn reports whether ext is the untouched shipped
// default Workshop comment, which does not require a trust prompt on project
// open. Any modification breaks the exemption.
func isImplicitlyTrustedBuiltIn(ext *domain.Extension) bool {
	if ext == nil || ext.IsPackage() || ext.SourceURL != builtInExtensionSource {
		return false
	}
	return ext.ID == defaultWorkshopExtensionID && ext.Name == "workshop" && ext.LuaContent == defaultWorkshopLua
}

// extensionEvalState holds the service's evaluated trust, validation, digest,
// and token state for one extension row in the open project.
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
	ExtensionToken     string
	ErrorCode          string
	ErrorMessage       string
	ValidationErr      error
	HasHooksLua        bool
	HasRoutesLua       bool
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
	return out
}

type preparedProjectMeta struct {
	projectID uuid.UUID
	extStates map[uuid.UUID]*extensionEvalState
}

func extensionValidationErrorCode(err error) string {
	switch {
	case errors.Is(err, domain.ErrIncompatibleAPILevel):
		return "incompatible_api_level"
	case errors.Is(err, domain.ErrInvalidExtensionManifest):
		return "invalid_extension_manifest"
	case errors.Is(err, domain.ErrInvalidExtensionIndex):
		return "invalid_extension_index"
	case errors.Is(err, domain.ErrExtensionArchiveTooLarge):
		return "archive_too_large"
	case errors.Is(err, domain.ErrInvalidExtensionArchive):
		return "invalid_extension_archive"
	default:
		return "extension_error"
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
	rawState, ok := project.extStates[installationID]
	var st extensionEvalState
	if ok && rawState != nil {
		st = rawState.clone()
	}
	project.extensionsMu.Unlock()
	if !ok || rawState == nil || st.State != domain.ExtensionStateInstalled || st.Digest == "" {
		return nil
	}
	if st.Status != domain.ExtensionStatusEnabled && st.Status != domain.ExtensionStatusDisabled {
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
	err = store.UpdateProjectActivationFingerprint(ctx, project.path, project.projectID.String(), installationID.String(), st.Digest, fp)
	if errors.Is(err, localstore.ErrNotFound) {
		return nil
	}
	return err
}

func (lifecycle *ProjectLifecycle) onLuaExtensionSettingsUpdatedForRepo(expectedRepo marasi.RepositoryProvider, id uuid.UUID) {
	if lifecycle == nil || expectedRepo == nil {
		return
	}
	// Only refresh once the owning project is live so a newly opening project's
	// startup() never refreshes the outgoing project's activation fingerprint.
	project := lifecycle.openProject()
	if project == nil || project.resources.Repository != expectedRepo {
		return
	}
	if err := lifecycle.refreshProjectExtensionDataFingerprint(lifecycle.executionContext, project, id); err != nil && lifecycle.logger != nil {
		lifecycle.logger.Error("Refreshing extension data fingerprint after Lua settings write", "extension_id", id.String(), "error", err)
	}
}

func (lifecycle *ProjectLifecycle) extensionState(id uuid.UUID) (extensionEvalState, bool) {
	project := lifecycle.openProject()
	if project == nil {
		return extensionEvalState{}, false
	}
	project.extensionsMu.Lock()
	defer project.extensionsMu.Unlock()
	st, ok := project.extStates[id]
	if !ok || st == nil {
		return extensionEvalState{}, false
	}
	return st.clone(), true
}

func (lifecycle *ProjectLifecycle) setExtensionState(project *openProject, st *extensionEvalState) {
	if project == nil || st == nil {
		return
	}
	project.extensionsMu.Lock()
	if project.extStates == nil {
		project.extStates = make(map[uuid.UUID]*extensionEvalState)
	}
	copied := st.clone()
	project.extStates[st.ID] = &copied
	project.extensionsMu.Unlock()
}

// extensionExecutableCode returns the Lua source to load into the runtime VM
// for ext, any secondary routes.lua to syntax-check alongside hooks.lua, and
// whether ext requires a Lua VM at all (UI-only packages need zero VMs).
func extensionExecutableCode(ext *domain.Extension, hasHooks, hasRoutes bool) (primary string, secondaryRoutes string, executable bool) {
	if !ext.IsPackage() {
		return ext.LuaContent, "", true
	}
	if hasHooks && ext.HooksLua != nil {
		if hasRoutes && ext.RoutesLua != nil {
			return *ext.HooksLua, *ext.RoutesLua, true
		}
		return *ext.HooksLua, "", true
	}
	if hasRoutes && ext.RoutesLua != nil {
		return *ext.RoutesLua, "", true
	}
	return "", "", false
}

// logExtensionQuarantine records an ERROR proxy log and structured logger entry
// when an extension is quarantined into error status.
func (lifecycle *ProjectLifecycle) logExtensionQuarantine(repo marasi.RepositoryProvider, projectPath string, ext *domain.Extension, reason string) {
	if repo != nil {
		if logID, err := uuid.NewV7(); err == nil {
			entry := &domain.Log{
				ID:        logID,
				Level:     "ERROR",
				Message:   fmt.Sprintf("Extension %s quarantined: %s", ext.Name, reason),
				Timestamp: time.Now().UTC(),
			}
			_ = core.LogWithExtensionID(ext.ID)(entry)
			_ = repo.InsertLog(entry)
		}
	}
	if lifecycle.logger != nil {
		lifecycle.logger.Error("Extension quarantined", "path", projectPath, "extension", ext.Name, "id", ext.ID.String(), "error", reason)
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
	if stored.IsPackage() {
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

	hasFiles, err := repo.HasExtensionFiles(stored.ID)
	if err != nil {
		return evaluatedExtensionIdentity{}, fmt.Errorf("checking extension files for %s: %w", stored.ID, err)
	}
	if hasFiles {
		return evaluatedExtensionIdentity{}, fmt.Errorf("%w: legacy extension %s has unexpected extension_files", domain.ErrInvalidExtensionArchive, stored.ID)
	}
	return evaluatedExtensionIdentity{
		digest:      domain.ComputeLegacyExtensionDigest(stored.LuaContent),
		permissions: []domain.ExtensionPermission{},
	}, nil
}

// evaluateAndLoadExtension runs the full Phase 2 validation, trust, activation,
// data-fingerprint, and zero-VM load state machine for ext. Validation or Lua
// load errors quarantine ext into status = "error" with zero VM and return nil
// unless ctx was cancelled or a backing store I/O error occurred.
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

	// Step 1: Recompute canonical digest and validate package manifest/index/min_api_level.
	isPkg := ext.IsPackage()
	ident, err := evaluateStoredExtensionIdentity(ctx, repo, ext)
	st.Digest = ident.digest
	st.Manifest = ident.manifest
	st.Index = ident.index
	st.Permissions = ident.permissions
	st.HasHooksLua = ident.hasHooksLua
	st.HasRoutesLua = ident.hasRoutesLua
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
	implicit := !isPkg && isImplicitlyTrustedBuiltIn(ext)
	var liveFingerprint string
	if !implicit {
		var (
			trusted localstore.TrustedPackage
			err     error
		)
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

		liveFingerprint, err = lifecycle.computeExtensionDataFingerprint(ctx, repo, ext.ID)
		if err != nil {
			return nil, fmt.Errorf("computing data fingerprint for %s: %w", ext.ID, err)
		}
		if act.DataFingerprint != liveFingerprint {
			st.Status = domain.ExtensionStatusUntrusted
			st.TrustReason = domain.TrustReasonImportedDataChanged
			if runtime != nil {
				runtime.UnloadVM()
			}
			return st, nil
		}
	} else {
		st.GrantedPermissions = []domain.ExtensionPermission{}
	}

	// Step 5: Desired enabled check.
	if !ext.Enabled {
		st.Status = domain.ExtensionStatusDisabled
		if runtime != nil {
			runtime.UnloadVM()
		}
		return st, nil
	}

	// Step 6: Load VM(s) for enabled extensions.
	if isPkg {
		if runtime != nil && !runtime.HasPackageGeneration() {
			var libFiles map[string][]byte
			if st.HasHooksLua || st.HasRoutesLua {
				storedFiles, fileErr := repo.GetExtensionFiles(ext.ID)
				if fileErr != nil {
					return nil, fmt.Errorf("loading lib files for extension %s: %w", ext.ID, fileErr)
				}
				libFiles = make(map[string][]byte)
				for _, f := range storedFiles {
					if f.Kind == domain.ExtensionFileKindLib {
						libFiles[f.Path] = f.Content
					}
				}
			}
			pkgID := ident.packageID
			if pkgID == "" && ext.PackageID != nil {
				pkgID = *ext.PackageID
			}
			var declaredSecrets []string
			if st.Manifest != nil && len(st.Manifest.Secrets) > 0 {
				declaredSecrets = make([]string, len(st.Manifest.Secrets))
				for i, s := range st.Manifest.Secrets {
					declaredSecrets[i] = s.Key
				}
			}
			spec := extensions.PackageSpec{
				PackageID:          pkgID,
				HooksLua:           ext.HooksLua,
				RoutesLua:          ext.RoutesLua,
				LibFiles:           libFiles,
				Index:              st.Index,
				Permissions:        st.Permissions,
				GrantedPermissions: st.GrantedPermissions,
				DeclaredSecrets:    declaredSecrets,
			}
			runtime.SetParentExecutionContext(lifecycle.executionContext)
			stop := context.AfterFunc(ctx, runtime.Cancel)
			err := runtime.PreparePackage(ctx, extService, lifecycle.extensionOptions, spec)
			stop()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				st.Status = domain.ExtensionStatusError
				switch {
				case errors.Is(err, extensions.ErrIndexMismatch):
					st.ErrorCode = "index_mismatch"
				case errors.Is(err, extensions.ErrMissingHookPermission):
					st.ErrorCode = "missing_hook_permission"
				default:
					st.ErrorCode = "lua_error"
				}
				st.ErrorMessage = err.Error()
				runtime.UnloadVM()
				lifecycle.logExtensionQuarantine(repo, projectPath, ext, err.Error())
				return st, nil
			}
		}
	} else {
		primaryCode, secondaryRoutes, executable := extensionExecutableCode(ext, st.HasHooksLua, st.HasRoutesLua)
		if executable && runtime != nil {
			if secondaryRoutes != "" {
				if err := extensions.CheckLuaSyntax("routes.lua", secondaryRoutes); err != nil {
					st.Status = domain.ExtensionStatusError
					st.ErrorCode = "lua_error"
					st.ErrorMessage = err.Error()
					runtime.UnloadVM()
					lifecycle.logExtensionQuarantine(repo, projectPath, ext, err.Error())
					return st, nil
				}
			}
			if !runtime.HasVM() {
				runtime.SetParentExecutionContext(lifecycle.executionContext)
				stop := context.AfterFunc(ctx, runtime.Cancel)
				err := runtime.PrepareStateWithCode(ctx, extService, lifecycle.extensionOptions, primaryCode)
				stop()
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					st.Status = domain.ExtensionStatusError
					st.ErrorCode = "lua_error"
					st.ErrorMessage = err.Error()
					lifecycle.logExtensionQuarantine(repo, projectPath, ext, err.Error())
					return st, nil
				}
				// If startup() legitimately wrote legacy settings while loading an
				// already-activated extension, refresh its stored data_fingerprint.
				if !implicit && store != nil {
					afterFP, fpErr := lifecycle.computeExtensionDataFingerprint(ctx, repo, ext.ID)
					if fpErr != nil {
						return nil, fmt.Errorf("recomputing data fingerprint after startup for %s: %w", ext.ID, fpErr)
					}
					if afterFP != liveFingerprint {
						if updErr := store.UpdateProjectActivationFingerprint(ctx, projectPath, projectID.String(), ext.ID.String(), st.Digest, afterFP); updErr != nil && !errors.Is(updErr, localstore.ErrNotFound) {
							return nil, fmt.Errorf("refreshing data fingerprint after startup for %s: %w", ext.ID, updErr)
						}
					}
				}
			}
		}
	}

	st.Status = domain.ExtensionStatusEnabled
	st.ExtensionToken = domain.ComputeExtensionToken(st.Digest, st.GrantedPermissions)
	return st, nil
}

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

		// Auto-activate only when this digest is already locally trusted.
		if _, err := store.GetTrustedPackage(ctx, pkg.Digest); err == nil {
			if _, err := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
				CanonicalPath:    projectPath,
				ProjectID:        projectID.String(),
				InstallationUUID: installID.String(),
				Digest:           pkg.Digest,
				DataFingerprint:  domain.EmptyExtensionDataFingerprint(),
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

// installPackageIntoProject embeds pkg into the open project, evaluates it
// against the local trust registry, and attaches its runtime to the proxy.
// For fresh installs (reattachFrom == uuid.Nil), an already-trusted digest is
// activated immediately with the empty data fingerprint. When reattachFrom is
// set, the dormant installation UUID and its preserved Documents are reused and
// never auto-activated so the caller explicitly reviews and activates them.
// The caller holds project work admission.
func (lifecycle *ProjectLifecycle) installPackageIntoProject(ctx context.Context, pkg *domain.ExtensionPackage, reattachFrom uuid.UUID) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
	if !pkg.Manifest.CompatibleWithAPILevel(APILevel) {
		return nil, extensionEvalState{}, fmt.Errorf("%w: package %s requires API level %d (instance API level %d)",
			domain.ErrIncompatibleAPILevel, pkg.Manifest.ID, *pkg.Manifest.MinAPILevel, APILevel)
	}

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

	store, err := lifecycle.localStore.getIfExists(ctx)
	if err != nil && !errors.Is(err, errLocalStoreUnavailable) {
		return nil, extensionEvalState{}, err
	}
	if store != nil {
		if reattachFrom != uuid.Nil {
			// Ensure reattached installations always start unactivated for explicit
			// imported-data review even if the package digest is already trusted.
			if err := store.DeleteProjectActivation(ctx, project.path, project.projectID.String(), stored.ID.String()); err != nil {
				return nil, extensionEvalState{}, err
			}
		} else if _, trustErr := store.GetTrustedPackage(ctx, pkg.Digest); trustErr == nil {
			// If the package digest is already locally trusted, activate this fresh
			// installation (with empty data fingerprint) immediately.
			if _, actErr := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
				CanonicalPath:    project.path,
				ProjectID:        project.projectID.String(),
				InstallationUUID: stored.ID.String(),
				Digest:           pkg.Digest,
				DataFingerprint:  domain.EmptyExtensionDataFingerprint(),
			}); actErr != nil {
				return nil, extensionEvalState{}, actErr
			}
		} else if !errors.Is(trustErr, localstore.ErrNotFound) {
			return nil, extensionEvalState{}, trustErr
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

	project.extensionsMu.Lock()
	project.resources.Extensions = append(slices.Clip(project.resources.Extensions), runtime)
	if project.extStates == nil {
		project.extStates = make(map[uuid.UUID]*extensionEvalState)
	}
	copied := st.clone()
	project.extStates[stored.ID] = &copied
	project.extensionsMu.Unlock()
	lifecycle.proxy.AddExtension(runtime)
	return stored, copied, nil
}

// approveExtension approves id's canonical digest and declared permissions in
// marasi.db, activates id for the open project with its current data
// fingerprint, and loads its VM when enabled. The caller holds project admission.
func (lifecycle *ProjectLifecycle) approveExtension(ctx context.Context, id uuid.UUID) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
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

	store, err := lifecycle.localStore.get(ctx)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if _, err := store.ApprovePackageDigest(ctx, ident.digest, ident.packageID, ident.permissions); err != nil {
		return nil, extensionEvalState{}, err
	}
	project.fingerprintMu.Lock()
	fingerprint, err := lifecycle.computeExtensionDataFingerprint(ctx, project.resources.Repository, id)
	if err != nil {
		project.fingerprintMu.Unlock()
		return nil, extensionEvalState{}, err
	}
	if _, err := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
		CanonicalPath:    project.path,
		ProjectID:        project.projectID.String(),
		InstallationUUID: id.String(),
		Digest:           ident.digest,
		DataFingerprint:  fingerprint,
	}); err != nil {
		project.fingerprintMu.Unlock()
		return nil, extensionEvalState{}, err
	}
	project.fingerprintMu.Unlock()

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
	lifecycle.setExtensionState(project, st)
	return stored, st.clone(), nil
}

// activateExtension activates an already-trusted digest for the open project
// and seals its current data fingerprint (optionally clearing all owned
// Documents, attachments, and legacy settings first when clearData is true).
// Refuses with errExtensionUntrusted if the digest has not been approved in
// marasi.db. The caller holds project admission.
func (lifecycle *ProjectLifecycle) activateExtension(ctx context.Context, id uuid.UUID, clearData bool) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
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
	digest := ident.digest

	store, err := lifecycle.localStore.getIfExists(ctx)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if store == nil {
		return nil, extensionEvalState{}, errExtensionUntrusted
	}
	if _, err := store.GetTrustedPackage(ctx, digest); errors.Is(err, localstore.ErrNotFound) {
		return nil, extensionEvalState{}, errExtensionUntrusted
	} else if err != nil {
		return nil, extensionEvalState{}, err
	}

	project.fingerprintMu.Lock()
	if clearData {
		if err := project.resources.Repository.ClearExtensionData(id); err != nil {
			project.fingerprintMu.Unlock()
			return nil, extensionEvalState{}, err
		}
		stored.Settings = map[string]any{}
	}
	fingerprint, err := lifecycle.computeExtensionDataFingerprint(ctx, project.resources.Repository, id)
	if err != nil {
		project.fingerprintMu.Unlock()
		return nil, extensionEvalState{}, err
	}
	if _, err := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
		CanonicalPath:    project.path,
		ProjectID:        project.projectID.String(),
		InstallationUUID: id.String(),
		Digest:           digest,
		DataFingerprint:  fingerprint,
	}); err != nil {
		project.fingerprintMu.Unlock()
		return nil, extensionEvalState{}, err
	}
	project.fingerprintMu.Unlock()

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
	lifecycle.setExtensionState(project, st)
	return stored, st.clone(), nil
}

// setExtensionEnabled enables or disables an installation. Enabling refuses
// untrusted or validation-failed extensions; disabling tears down the Lua VM
// immediately. The caller holds project admission.
func (lifecycle *ProjectLifecycle) setExtensionEnabled(ctx context.Context, id uuid.UUID, enabled bool) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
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
	lifecycle.setExtensionState(project, st)
	return stored, st.clone(), nil
}

// updateExtensionFromLibrary replaces installation id's embedded package
// snapshot with the current version in the Extension library, preserving id,
// settings, logs, and owned documents. Any digest change tears down the VM,
// drops local project activation, and resets status to untrusted.
// The caller holds project admission.
func (lifecycle *ProjectLifecycle) updateExtensionFromLibrary(ctx context.Context, id uuid.UUID) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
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
	if !stored.IsPackage() || stored.PackageID == nil || *stored.PackageID == "" {
		return nil, extensionEvalState{}, errExtensionNotPackaged
	}
	packageID := *stored.PackageID

	store, err := lifecycle.localStore.getIfExists(ctx)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if store == nil {
		return nil, extensionEvalState{}, localstore.ErrNotFound
	}
	raw, _, err := store.ReadLibraryArchive(ctx, packageID)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	pkg, err := domain.ParseExtensionArchive(raw)
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if pkg.Manifest.ID != packageID {
		return nil, extensionEvalState{}, fmt.Errorf("%w: library archive id %q does not match installation package_id %q", domain.ErrInvalidExtensionManifest, pkg.Manifest.ID, packageID)
	}
	if !pkg.Manifest.CompatibleWithAPILevel(APILevel) {
		return nil, extensionEvalState{}, fmt.Errorf("%w: package %s requires API level %d (instance API level %d)",
			domain.ErrIncompatibleAPILevel, pkg.Manifest.ID, *pkg.Manifest.MinAPILevel, APILevel)
	}

	var oldDigest string
	if prevState, ok := lifecycle.extensionState(id); ok {
		oldDigest = prevState.Digest
	}
	runtime := findExtensionRuntime(lifecycle.proxy, id)

	if oldDigest != "" && oldDigest == pkg.Digest {
		// Same canonical digest — no change required; return current evaluated state.
		st, ok := lifecycle.extensionState(id)
		if ok {
			return stored, st, nil
		}
	}

	// Tear down any running VM before swapping the stored snapshot.
	if runtime != nil {
		runtime.UnloadVM()
	}

	now := time.Now().UTC().Truncate(time.Second)
	replacement, files := domain.NewStoredPackageExtension(id, pkg, stored.Enabled, now)
	replacement.InstalledAt = stored.InstalledAt
	if err := project.resources.Repository.ReplacePackageExtension(replacement, files); err != nil {
		return nil, extensionEvalState{}, err
	}
	if runtime != nil {
		runtime.UpdatePackageMetadata(replacement)
	}

	// Reset local activation so ANY digest change returns the installation to untrusted.
	if err := store.DeleteProjectActivation(ctx, project.path, project.projectID.String(), id.String()); err != nil {
		return nil, extensionEvalState{}, err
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
	lifecycle.setExtensionState(project, st)
	return replacement, st.clone(), nil
}

// uninstallExtension uninstalls id from the open project.
// When deleteData is false (default), it tears down any VM, removes
// extension-owned scope rules, revokes local activation, strips extension_files
// and package/legacy code, and marks the row dormant (state = 'removed') while
// preserving owned Documents.
// The caller holds project work admission.
func (lifecycle *ProjectLifecycle) uninstallExtension(ctx context.Context, id uuid.UUID, deleteData bool) (*domain.Extension, extensionEvalState, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, extensionEvalState{}, errNoOpenProject
	}
	stored, err := project.resources.Repository.GetExtensionByUUID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, extensionEvalState{}, errExtensionNotFound
	}
	if err != nil {
		return nil, extensionEvalState{}, err
	}
	if stored.SourceURL == builtInExtensionSource {
		return nil, extensionEvalState{}, errExtensionBuiltIn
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
	lifecycle.setExtensionState(project, dormantState)
	return updated, dormantState.clone(), nil
}

// trustAndActivateLocalLegacyExtension records trust and local project
// activation for a legacy single-file extension added or edited through the
// local control API.
func (lifecycle *ProjectLifecycle) trustAndActivateLocalLegacyExtension(ctx context.Context, project *openProject, ext *domain.Extension) (extensionEvalState, error) {
	digest := domain.ComputeLegacyExtensionDigest(ext.LuaContent)
	if store, err := lifecycle.localStore.get(ctx); err == nil {
		if _, err := store.ApprovePackageDigest(ctx, digest, "", nil); err != nil {
			return extensionEvalState{}, err
		}
		fp, err := lifecycle.computeExtensionDataFingerprint(ctx, project.resources.Repository, ext.ID)
		if err != nil {
			return extensionEvalState{}, err
		}
		if _, err := store.UpsertProjectActivation(ctx, localstore.ProjectActivation{
			CanonicalPath:    project.path,
			ProjectID:        project.projectID.String(),
			InstallationUUID: ext.ID.String(),
			Digest:           digest,
			DataFingerprint:  fp,
		}); err != nil {
			return extensionEvalState{}, err
		}
	} else if !errors.Is(err, errLocalStoreUnavailable) {
		return extensionEvalState{}, err
	}

	st := &extensionEvalState{
		ID:                 ext.ID,
		State:              domain.ExtensionStateInstalled,
		Digest:             digest,
		Permissions:        []domain.ExtensionPermission{},
		GrantedPermissions: []domain.ExtensionPermission{},
	}
	if ext.Enabled {
		st.Status = domain.ExtensionStatusEnabled
		st.ExtensionToken = domain.ComputeExtensionToken(digest, nil)
	} else {
		st.Status = domain.ExtensionStatusDisabled
	}
	lifecycle.setExtensionState(project, st)
	return st.clone(), nil
}

// handleTrustRevoked immediately tears down any running extension VM in the
// handling instance's open project whose canonical digest matches digest,
// transitions it to untrusted (untrusted_digest), and returns the affected
// installations so the caller can publish SSE events.
func (lifecycle *ProjectLifecycle) handleTrustRevoked(digest string) []revokedExtensionMatch {
	if lifecycle == nil {
		return nil
	}
	project := lifecycle.openProject()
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
		snap := rt.MetadataSnapshot()
		if isImplicitlyTrustedBuiltIn(&snap) {
			continue
		}
		matches = append(matches, candidate{runtime: rt, state: st})
	}
	project.extensionsMu.Unlock()

	results := make([]revokedExtensionMatch, 0, len(matches))
	for _, m := range matches {
		m.runtime.UnloadVM()
		project.extensionsMu.Lock()
		if cur, ok := project.extStates[m.runtime.Data.ID]; ok && cur.Digest == digest && cur.ValidationErr == nil {
			cur.Status = domain.ExtensionStatusUntrusted
			cur.TrustReason = domain.TrustReasonUntrustedDigest
			cur.GrantedPermissions = nil
			cur.ExtensionToken = ""
			cur.ErrorCode = ""
			cur.ErrorMessage = ""
			results = append(results, revokedExtensionMatch{
				data:  m.runtime.MetadataSnapshot(),
				state: cur.clone(),
			})
		}
		project.extensionsMu.Unlock()
	}
	return results
}

// handleCheckpointTrustRevoked tears down the open project's Checkpoint VM and
// transitions script_status to untrusted_script when its non-default script
// digest matches digest.
func (lifecycle *ProjectLifecycle) handleCheckpointTrustRevoked(digest string) bool {
	if lifecycle == nil {
		return false
	}
	project := lifecycle.openProject()
	if project == nil || project.resources.Checkpoint == nil {
		return false
	}
	return project.resources.Checkpoint.RevokeIfDigest(digest)
}

type revokedExtensionMatch struct {
	data  domain.Extension
	state extensionEvalState
}

func writeExtensionError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNoOpenProject),
		errors.Is(err, errLocalStoreUnavailable),
		errors.Is(err, errExtensionNotFound),
		errors.Is(err, sql.ErrNoRows),
		errors.Is(err, localstore.ErrNotFound),
		errors.Is(err, os.ErrNotExist):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, errExtensionRemoved):
		writeErrorCode(w, r, http.StatusConflict, "extension_removed")
	case errors.Is(err, errExtensionUntrusted):
		writeErrorCode(w, r, http.StatusConflict, "extension_untrusted")
	case errors.Is(err, errExtensionNotPackaged):
		writeErrorCode(w, r, http.StatusConflict, "extension_not_packaged")
	case errors.Is(err, errExtensionPackaged):
		writeErrorCode(w, r, http.StatusConflict, "extension_packaged")
	case errors.Is(err, errExtensionBuiltIn):
		writeErrorCode(w, r, http.StatusConflict, "extension_built_in")
	case errors.Is(err, domain.ErrExtensionPackageInstalled):
		writeErrorCode(w, r, http.StatusConflict, "extension_already_installed")
	case errors.Is(err, domain.ErrExtensionNotRemoved):
		writeErrorCode(w, r, http.StatusConflict, "extension_not_removed")
	case errors.Is(err, domain.ErrExtensionPackageMismatch):
		writeErrorCode(w, r, http.StatusConflict, "package_id_mismatch")
	case errors.Is(err, domain.ErrExtensionNameTaken):
		writeErrorCode(w, r, http.StatusConflict, "extension_name_taken")
	case errors.Is(err, domain.ErrInvalidPackageDigest):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_package_digest", err.Error())
	case errors.Is(err, domain.ErrInvalidPackageID):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_package_id", err.Error())
	case errors.Is(err, domain.ErrInvalidSecretKey):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_secret_key", err.Error())
	case errors.Is(err, localstore.ErrInvalidSecretValue):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_secret_value", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionArchive):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_extension_archive", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionManifest):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_extension_manifest", err.Error())
	case errors.Is(err, domain.ErrInvalidExtensionIndex):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_extension_index", err.Error())
	case errors.Is(err, domain.ErrIncompatibleAPILevel):
		writeRefusal(w, r, http.StatusBadRequest, "incompatible_api_level", err.Error())
	case errors.Is(err, domain.ErrExtensionArchiveTooLarge):
		writeRefusal(w, r, http.StatusRequestEntityTooLarge, "archive_too_large", err.Error())
	case errors.Is(err, errInvalidExtensionLibraryRequest), errors.Is(err, errInvalidExtensionRequest):
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
