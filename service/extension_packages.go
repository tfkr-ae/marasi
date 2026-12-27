package service

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

type extensionInstallationSummary struct {
	ID                     uuid.UUID                    `json:"id"`
	Name                   string                       `json:"name"`
	PackageID              string                       `json:"package_id,omitempty"`
	Version                string                       `json:"version,omitempty"`
	Author                 string                       `json:"author"`
	Description            string                       `json:"description"`
	SourceURL              string                       `json:"source_url,omitempty"`
	State                  domain.ExtensionState        `json:"state"`
	Status                 domain.ExtensionStatus       `json:"status"`
	TrustReason            domain.ExtensionTrustReason  `json:"trust_reason,omitempty"`
	Enabled                bool                         `json:"enabled"`
	Digest                 string                       `json:"digest,omitempty"`
	ExtensionToken         string                       `json:"extension_token,omitempty"`
	Permissions            []domain.ExtensionPermission `json:"permissions,omitempty"`
	GrantedPermissions     []domain.ExtensionPermission `json:"granted_permissions,omitempty"`
	ErrorCode              string                       `json:"error_code,omitempty"`
	ErrorMessage           string                       `json:"error_message,omitempty"`
	LibraryUpdateAvailable bool                         `json:"library_update_available"`
	LibraryVersion         string                       `json:"library_version,omitempty"`
	LibraryDigest          string                       `json:"library_digest,omitempty"`
	InstalledAt            time.Time                    `json:"installed_at"`
	UpdatedAt              time.Time                    `json:"updated_at"`
}

type extensionInstallationList struct {
	Items []extensionInstallationSummary `json:"items"`
}

type extensionInstallationDetail struct {
	extensionInstallationSummary
	Manifest   *domain.ExtensionManifest `json:"manifest,omitempty"`
	Index      *domain.ExtensionIndex    `json:"index,omitempty"`
	LuaContent string                    `json:"lua_content,omitempty"`
}

type extensionTrustListResponse struct {
	Packages          []localstore.TrustedPackage          `json:"packages"`
	CheckpointScripts []localstore.TrustedCheckpointScript `json:"checkpoint_scripts"`
}

type extensionTrustRevokedResponse struct {
	Digest string `json:"digest"`
}

type extensionInstallJSONRequest struct {
	PackageID string `json:"package_id"`
	Path      string `json:"path"`
}

// addExtensionPackageRoutes registers the project-scoped plural /extensions/*
// routes (admitted, enforcing X-Marasi-Project-Token).
func addExtensionPackageRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /extensions", func(w http.ResponseWriter, r *http.Request) {
		items, err := listExtensionInstallations(r.Context(), projects, proxy)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionInstallationList{Items: items})
	})

	mux.HandleFunc("GET /extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if projects == nil && !checkRequestExtensionToken(nil, proxy, id, w, r) {
			return
		}
		detail, err := getExtensionInstallationDetail(r.Context(), projects, proxy, id)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, detail)
	})

	// Installing, approving, activating, enabling, and updating from library
	// can start or stop Lua VMs (which may send through the proxy), so they
	// take explicit project admission on raw like POST /extension.
	raw.HandleFunc("POST /extensions", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()

		pkg, err := parseProjectInstallPackage(w, r, projects)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		stored, state, err := projects.installPackageIntoProject(r.Context(), pkg)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail := buildExtensionInstallationDetail(stored, state, libMap)
		events.publish("extension.added", detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("POST /extensions/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if err := decodeOptionalEmptyJSONObject(w, r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.approveExtension(r.Context(), id)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail := buildExtensionInstallationDetail(stored, state, libMap)
		events.publish("extension.updated", detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("POST /extensions/{id}/activate", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if err := decodeOptionalEmptyJSONObject(w, r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.activateExtension(r.Context(), id)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail := buildExtensionInstallationDetail(stored, state, libMap)
		events.publish("extension.updated", detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("POST /extensions/{id}/enable", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		enabled, err := decodeExtensionEnable(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.setExtensionEnabled(r.Context(), id, enabled)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail := buildExtensionInstallationDetail(stored, state, libMap)
		events.publish("extension.enabled", detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("POST /extensions/{id}/update-from-library", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if err := decodeOptionalEmptyJSONObject(w, r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.updateExtensionFromLibrary(r.Context(), id)
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail := buildExtensionInstallationDetail(stored, state, libMap)
		events.publish("extension.updated", detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})
}

// addExtensionTrustRoutes registers the unadmitted machine-local Trust registry
// routes (/extensions/trust and /extensions/trust/{digest}).
func addExtensionTrustRoutes(mux *http.ServeMux, storeHandle *localStoreHandle, projects *ProjectLifecycle, events *eventBroadcaster) {
	mux.HandleFunc("GET /extensions/trust", func(w http.ResponseWriter, r *http.Request) {
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeJSON(w, r, http.StatusOK, extensionTrustListResponse{
				Packages:          []localstore.TrustedPackage{},
				CheckpointScripts: []localstore.TrustedCheckpointScript{},
			})
			return
		}
		packages, err := store.ListTrustedPackages(r.Context())
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		if packages == nil {
			packages = []localstore.TrustedPackage{}
		}
		scripts, err := store.ListTrustedCheckpointScripts(r.Context())
		if err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		if scripts == nil {
			scripts = []localstore.TrustedCheckpointScript{}
		}
		writeJSON(w, r, http.StatusOK, extensionTrustListResponse{
			Packages:          packages,
			CheckpointScripts: scripts,
		})
	})

	mux.HandleFunc("DELETE /extensions/trust/{digest}", func(w http.ResponseWriter, r *http.Request) {
		digest := r.PathValue("digest")
		if err := domain.ValidatePackageDigest(digest); err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		if !emptyRequestBody(r) {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := store.RevokePackageDigest(r.Context(), digest); err != nil {
			writeExtensionPackageError(w, r, err)
			return
		}
		if projects != nil {
			matches := projects.handleTrustRevoked(digest)
			libMap := readLibraryPackageMap(r.Context(), projects)
			for _, m := range matches {
				data := m.data
				summary := buildExtensionInstallationSummary(&data, m.state, libMap)
				events.publish("extension.updated", summary)
			}
		}
		writeJSON(w, r, http.StatusOK, extensionTrustRevokedResponse{Digest: digest})
	})
}

func parseProjectInstallPackage(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle) (*domain.ExtensionPackage, error) {
	if r.Body == nil {
		return nil, errInvalidExtensionLibraryRequest
	}
	mediaType := ""
	if ct := r.Header.Get("Content-Type"); ct != "" {
		parsed, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return nil, errInvalidExtensionLibraryRequest
		}
		mediaType = parsed
	}
	if mediaType == "application/json" {
		return parseProjectInstallJSON(w, r, projects)
	}
	if mediaType == "" {
		raw, err := readBoundedArchiveReader(r.Body, domain.MaxExtensionArchiveUploadBytes)
		if err != nil {
			return nil, err
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
			r.Body = io.NopCloser(bytes.NewReader(raw))
			return parseProjectInstallJSON(w, r, projects)
		}
		return domain.ParseExtensionArchive(raw)
	}
	archiveBytes, err := readExtensionArchiveUpload(w, r)
	if err != nil {
		return nil, err
	}
	return domain.ParseExtensionArchive(archiveBytes)
}

func parseProjectInstallJSON(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle) (*domain.ExtensionPackage, error) {
	var req extensionInstallJSONRequest
	if err := decodeStrictBoundedJSON(w, r, extensionLibraryJSONMaxBytes, &req); err != nil {
		return nil, errInvalidExtensionLibraryRequest
	}
	hasPkg := req.PackageID != ""
	hasPath := req.Path != ""
	if hasPkg == hasPath {
		return nil, errInvalidExtensionLibraryRequest
	}
	if hasPkg {
		if err := domain.ValidatePackageID(req.PackageID); err != nil {
			return nil, err
		}
		store, err := projects.localStore.getIfExists(r.Context())
		if err != nil {
			return nil, err
		}
		if store == nil {
			return nil, localstore.ErrNotFound
		}
		raw, _, err := store.ReadLibraryArchive(r.Context(), req.PackageID)
		if err != nil {
			return nil, err
		}
		return domain.ParseExtensionArchive(raw)
	}
	if !filepath.IsAbs(req.Path) {
		return nil, errInvalidExtensionLibraryRequest
	}
	f, err := os.Open(req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errInvalidExtensionLibraryRequest
	}
	raw, err := readBoundedArchiveReader(f, domain.MaxExtensionArchiveUploadBytes)
	if err != nil {
		return nil, err
	}
	return domain.ParseExtensionArchive(raw)
}

func decodeOptionalEmptyJSONObject(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, extensionLibraryJSONMaxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > extensionLibraryJSONMaxBytes {
		return errInvalidExtensionRequest
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var obj struct{}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return errInvalidExtensionRequest
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errInvalidExtensionRequest
	}
	return nil
}

func listExtensionInstallations(ctx context.Context, projects *ProjectLifecycle, proxy *marasi.Proxy) ([]extensionInstallationSummary, error) {
	if proxy == nil {
		return []extensionInstallationSummary{}, nil
	}
	repo, err := proxy.GetExtensionRepo()
	if err != nil {
		// Lightweight unit test servers without an ExtensionRepo return loaded runtimes.
		items := make([]extensionInstallationSummary, 0, len(proxy.LoadedExtensions()))
		for _, rt := range proxy.LoadedExtensions() {
			data := rt.MetadataSnapshot()
			st := fallbackExtensionState(&data, rt.HasVM())
			items = append(items, buildExtensionInstallationSummary(&data, st, nil))
		}
		slices.SortFunc(items, func(a, b extensionInstallationSummary) int {
			return cmp.Compare(a.ID.String(), b.ID.String())
		})
		return items, nil
	}
	stored, err := repo.GetExtensions()
	if err != nil {
		return nil, err
	}
	libMap := readLibraryPackageMap(ctx, projects)
	items := make([]extensionInstallationSummary, 0, len(stored))
	for _, ext := range stored {
		st := resolveExtensionState(projects, proxy, ext)
		items = append(items, buildExtensionInstallationSummary(ext, st, libMap))
	}
	slices.SortFunc(items, func(a, b extensionInstallationSummary) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})
	return items, nil
}

func getExtensionInstallationDetail(ctx context.Context, projects *ProjectLifecycle, proxy *marasi.Proxy, id uuid.UUID) (extensionInstallationDetail, error) {
	if proxy == nil {
		return extensionInstallationDetail{}, errExtensionNotFound
	}
	repo, err := proxy.GetExtensionRepo()
	if err != nil {
		rt := findExtensionRuntime(proxy, id)
		if rt == nil {
			return extensionInstallationDetail{}, errExtensionNotFound
		}
		data := rt.MetadataSnapshot()
		return buildExtensionInstallationDetail(&data, fallbackExtensionState(&data, rt.HasVM()), nil), nil
	}
	ext, err := repo.GetExtensionByUUID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return extensionInstallationDetail{}, errExtensionNotFound
	}
	if err != nil {
		return extensionInstallationDetail{}, err
	}
	libMap := readLibraryPackageMap(ctx, projects)
	st := resolveExtensionState(projects, proxy, ext)
	return buildExtensionInstallationDetail(ext, st, libMap), nil
}

func resolveExtensionState(projects *ProjectLifecycle, proxy *marasi.Proxy, ext *domain.Extension) extensionEvalState {
	if projects != nil {
		if st, ok := projects.extensionState(ext.ID); ok {
			return st
		}
	}
	rt := findExtensionRuntime(proxy, ext.ID)
	return fallbackExtensionState(ext, rt != nil && rt.HasVM())
}

func fallbackExtensionState(ext *domain.Extension, hasVM bool) extensionEvalState {
	st := extensionEvalState{
		ID:    ext.ID,
		State: ext.State,
	}
	if st.State == "" {
		st.State = domain.ExtensionStateInstalled
	}
	if st.State == domain.ExtensionStateRemoved {
		st.Status = domain.ExtensionStatusRemoved
		return st
	}
	if !ext.IsPackage() {
		st.Digest = domain.ComputeLegacyExtensionDigest(ext.LuaContent)
	}
	if ext.Enabled && hasVM {
		st.Status = domain.ExtensionStatusEnabled
		st.ExtensionToken = domain.ComputeExtensionToken(st.Digest, nil)
	} else {
		st.Status = domain.ExtensionStatusDisabled
	}
	return st
}

func readLibraryPackageMap(ctx context.Context, projects *ProjectLifecycle) map[string]localstore.LibraryPackage {
	if projects == nil {
		return nil
	}
	store, err := projects.localStore.getIfExists(ctx)
	if err != nil || store == nil {
		return nil
	}
	pkgs, err := store.ListLibraryPackages(ctx)
	if err != nil || len(pkgs) == 0 {
		return nil
	}
	out := make(map[string]localstore.LibraryPackage, len(pkgs))
	for _, pkg := range pkgs {
		out[pkg.PackageID] = pkg
	}
	return out
}

func buildExtensionInstallationSummary(ext *domain.Extension, st extensionEvalState, libMap map[string]localstore.LibraryPackage) extensionInstallationSummary {
	state := ext.State
	if state == "" {
		state = domain.ExtensionStateInstalled
	}
	var packageID string
	if ext.PackageID != nil {
		packageID = *ext.PackageID
	}
	var extensionToken string
	if st.Status == domain.ExtensionStatusEnabled {
		extensionToken = st.ExtensionToken
	}
	summary := extensionInstallationSummary{
		ID:                 ext.ID,
		Name:               ext.Name,
		PackageID:          packageID,
		Version:            ext.Version,
		Author:             ext.Author,
		Description:        ext.Description,
		SourceURL:          ext.SourceURL,
		State:              state,
		Status:             st.Status,
		TrustReason:        st.TrustReason,
		Enabled:            ext.Enabled,
		Digest:             st.Digest,
		ExtensionToken:     extensionToken,
		Permissions:        st.Permissions,
		GrantedPermissions: st.GrantedPermissions,
		ErrorCode:          st.ErrorCode,
		ErrorMessage:       st.ErrorMessage,
		InstalledAt:        ext.InstalledAt,
		UpdatedAt:          ext.UpdatedAt,
	}
	if packageID != "" && state == domain.ExtensionStateInstalled && libMap != nil {
		if libPkg, ok := libMap[packageID]; ok {
			summary.LibraryVersion = libPkg.Version
			summary.LibraryDigest = libPkg.Digest
			summary.LibraryUpdateAvailable = libPkg.Digest != st.Digest
		}
	}
	return summary
}

func buildExtensionInstallationDetail(ext *domain.Extension, st extensionEvalState, libMap map[string]localstore.LibraryPackage) extensionInstallationDetail {
	detail := extensionInstallationDetail{
		extensionInstallationSummary: buildExtensionInstallationSummary(ext, st, libMap),
		Manifest:                     st.Manifest,
		Index:                        st.Index,
	}
	if !ext.IsPackage() {
		detail.LuaContent = ext.LuaContent
	}
	return detail
}
