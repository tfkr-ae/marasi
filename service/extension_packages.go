package service

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/localstore"
)

var errInvalidExtensionRequest = errors.New("invalid extension request")

type extensionEnableRequest struct {
	Enabled *bool `json:"enabled"`
}

func findExtensionRuntime(proxy *marasi.Proxy, id uuid.UUID) *extensions.Runtime {
	for _, runtime := range proxy.LoadedExtensions() {
		if runtime.Data.ID == id {
			return runtime
		}
	}
	return nil
}

func decodeExtensionEnable(r *http.Request) (bool, error) {
	var request extensionEnableRequest
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Enabled == nil {
		return false, errInvalidExtensionRequest
	}
	return *request.Enabled, nil
}

// writeLuaRefusal refuses a failed Lua run with the message Lua raised.
func writeLuaRefusal(w http.ResponseWriter, r *http.Request, err error) {
	message := err.Error()
	if luaErr, ok := errors.AsType[*extensions.LuaError](err); ok {
		message = luaErr.Message
	}
	writeRefusal(w, r, http.StatusBadRequest, "lua_error", message)
}

type extensionInstallationSummary struct {
	ID                     uuid.UUID                    `json:"id"`
	Name                   string                       `json:"name"`
	PackageID              string                       `json:"package_id,omitempty"`
	Version                string                       `json:"version,omitempty"`
	Author                 string                       `json:"author"`
	Description            string                       `json:"description"`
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
	Manifest     *domain.ExtensionManifest            `json:"manifest,omitempty"`
	Index        *domain.ExtensionIndex               `json:"index,omitempty"`
	ImportedData *domain.ExtensionImportedDataSummary `json:"imported_data,omitempty"`
}

type extensionTrustListResponse struct {
	Packages          []localstore.TrustedPackage          `json:"packages"`
	CheckpointScripts []localstore.TrustedCheckpointScript `json:"checkpoint_scripts"`
}

type extensionTrustRevokedResponse struct {
	Digest string `json:"digest"`
}

type extensionInstallJSONRequest struct {
	PackageID    string `json:"package_id"`
	ReattachFrom string `json:"reattach_from"`
}

type extensionActivateRequest struct {
	ClearData bool `json:"clear_data"`
}

// addExtensionPackageRoutes registers the project-scoped plural /extensions/*
// routes (admitted, enforcing X-Marasi-Project-Token).
func addExtensionPackageRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /extensions", func(w http.ResponseWriter, r *http.Request) {
		items, err := listExtensionInstallations(r.Context(), projects, proxy)
		if err != nil {
			writeExtensionError(w, r, err)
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
			writeExtensionError(w, r, err)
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

		pkg, reattachFrom, err := parseProjectInstallPackage(w, r, projects)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		stored, state, err := projects.installPackageIntoProject(r.Context(), pkg, reattachFrom)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail, err := buildExtensionInstallationDetailWithData(r.Context(), proxy, stored, state, libMap)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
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
		if err := decodeOptionalEmptyJSONObject(r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.approveExtension(r.Context(), id)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail, err := buildExtensionInstallationDetailWithData(r.Context(), proxy, stored, state, libMap)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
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
		clearData, err := decodeExtensionActivateRequest(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.activateExtension(r.Context(), id, clearData)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail, err := buildExtensionInstallationDetailWithData(r.Context(), proxy, stored, state, libMap)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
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
			writeExtensionError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail, err := buildExtensionInstallationDetailWithData(r.Context(), proxy, stored, state, libMap)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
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
		if err := decodeOptionalEmptyJSONObject(r); err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.updateExtensionFromLibrary(r.Context(), id)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		detail, err := buildExtensionInstallationDetailWithData(r.Context(), proxy, stored, state, libMap)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		events.publish("extension.updated", detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("DELETE /extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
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
		if !emptyRequestBody(r) {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		deleteData, err := parseDeleteDataQuery(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		stored, state, err := projects.uninstallExtension(r.Context(), id, deleteData)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		libMap := readLibraryPackageMap(r.Context(), projects)
		summary := buildExtensionInstallationSummary(stored, state, libMap)
		events.publish("extension.removed", summary)
		writeJSON(w, r, http.StatusOK, summary)
	})

	addExtensionLogRoutes(mux, projects, proxy)
	addExtensionAssetRoutes(mux, projects, proxy)
	addExtensionFnRoutes(raw, projects, runID, proxy)
}

func parseDeleteDataQuery(r *http.Request) (bool, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false, errInvalidExtensionRequest
	}
	raw, ok := values["delete_data"]
	if !ok {
		return false, nil
	}
	if len(raw) != 1 {
		return false, errInvalidExtensionRequest
	}
	switch raw[0] {
	case "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, errInvalidExtensionRequest
	}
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
			writeExtensionError(w, r, err)
			return
		}
		if packages == nil {
			packages = []localstore.TrustedPackage{}
		}
		scripts, err := store.ListTrustedCheckpointScripts(r.Context())
		if err != nil {
			writeExtensionError(w, r, err)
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
			writeExtensionError(w, r, err)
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
		pkgErr := store.RevokePackageDigest(r.Context(), digest)
		if pkgErr != nil && !errors.Is(pkgErr, localstore.ErrNotFound) {
			writeExtensionError(w, r, pkgErr)
			return
		}
		cpErr := store.RevokeCheckpointScript(r.Context(), digest)
		if cpErr != nil && !errors.Is(cpErr, localstore.ErrNotFound) {
			writeExtensionError(w, r, cpErr)
			return
		}
		if errors.Is(pkgErr, localstore.ErrNotFound) && errors.Is(cpErr, localstore.ErrNotFound) {
			writeExtensionError(w, r, localstore.ErrNotFound)
			return
		}
		if projects != nil {
			if pkgErr == nil {
				matches := projects.handleTrustRevoked(digest)
				libMap := readLibraryPackageMap(r.Context(), projects)
				for _, m := range matches {
					data := m.data
					summary := buildExtensionInstallationSummary(&data, m.state, libMap)
					events.publish("extension.updated", summary)
				}
			}
			if cpErr == nil {
				projects.handleCheckpointTrustRevoked(digest)
			}
		}
		writeJSON(w, r, http.StatusOK, extensionTrustRevokedResponse{Digest: digest})
	})
}

func parseProjectInstallPackage(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle) (*domain.ExtensionPackage, uuid.UUID, error) {
	if r.Body == nil {
		return nil, uuid.Nil, errInvalidExtensionLibraryRequest
	}
	queryReattach, err := parseReattachFromQuery(r)
	if err != nil {
		return nil, uuid.Nil, err
	}
	mediaType := ""
	if ct := r.Header.Get("Content-Type"); ct != "" {
		parsed, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return nil, uuid.Nil, errInvalidExtensionLibraryRequest
		}
		mediaType = parsed
	}
	if mediaType == "application/json" {
		return parseProjectInstallJSON(w, r, projects, queryReattach)
	}
	if mediaType == "" {
		raw, err := readBoundedArchiveReader(r.Body, domain.MaxExtensionArchiveUploadBytes)
		if err != nil {
			return nil, uuid.Nil, err
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
			r.Body = io.NopCloser(bytes.NewReader(raw))
			return parseProjectInstallJSON(w, r, projects, queryReattach)
		}
		pkg, err := domain.ParseExtensionArchive(raw)
		return pkg, queryReattach, err
	}
	archiveBytes, err := readExtensionArchiveUpload(w, r)
	if err != nil {
		return nil, uuid.Nil, err
	}
	pkg, err := domain.ParseExtensionArchive(archiveBytes)
	return pkg, queryReattach, err
}

func parseReattachFromQuery(r *http.Request) (uuid.UUID, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return uuid.Nil, errInvalidExtensionRequest
	}
	raw, ok := values["reattach_from"]
	if !ok {
		return uuid.Nil, nil
	}
	if len(raw) != 1 || raw[0] == "" {
		return uuid.Nil, errInvalidExtensionRequest
	}
	parsed, err := uuid.Parse(raw[0])
	if err != nil {
		return uuid.Nil, errInvalidExtensionRequest
	}
	return parsed, nil
}

func parseProjectInstallJSON(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, queryReattach uuid.UUID) (*domain.ExtensionPackage, uuid.UUID, error) {
	var req extensionInstallJSONRequest
	if err := decodeStrictBoundedJSON(w, r, extensionLibraryJSONMaxBytes, &req); err != nil {
		return nil, uuid.Nil, errInvalidExtensionLibraryRequest
	}
	reattachFrom := queryReattach
	if req.ReattachFrom != "" {
		parsed, err := uuid.Parse(req.ReattachFrom)
		if err != nil {
			return nil, uuid.Nil, errInvalidExtensionRequest
		}
		if reattachFrom != uuid.Nil && reattachFrom != parsed {
			return nil, uuid.Nil, errInvalidExtensionRequest
		}
		reattachFrom = parsed
	}
	if req.PackageID == "" {
		return nil, uuid.Nil, errInvalidExtensionLibraryRequest
	}
	if err := domain.ValidatePackageID(req.PackageID); err != nil {
		return nil, uuid.Nil, err
	}
	store, err := projects.localStore.getIfExists(r.Context())
	if err != nil {
		return nil, uuid.Nil, err
	}
	if store == nil {
		return nil, uuid.Nil, localstore.ErrNotFound
	}
	raw, _, err := store.ReadLibraryArchive(r.Context(), req.PackageID)
	if err != nil {
		return nil, uuid.Nil, err
	}
	pkg, err := domain.ParseExtensionArchive(raw)
	return pkg, reattachFrom, err
}

func decodeExtensionActivateRequest(r *http.Request) (bool, error) {
	var req extensionActivateRequest
	if _, err := decodeOptionalStrictBoundedJSON(r, extensionLibraryJSONMaxBytes, &req); err != nil {
		return false, err
	}
	return req.ClearData, nil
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
	return buildExtensionInstallationDetailWithData(ctx, proxy, ext, st, libMap)
}

func buildExtensionInstallationDetailWithData(ctx context.Context, proxy *marasi.Proxy, ext *domain.Extension, st extensionEvalState, libMap map[string]localstore.LibraryPackage) (extensionInstallationDetail, error) {
	detail := buildExtensionInstallationDetail(ext, st, libMap)
	if detail.Status == domain.ExtensionStatusUntrusted && proxy != nil {
		if repo, err := proxy.GetExtensionRepo(); err == nil {
			summary, err := repo.GetExtensionImportedDataSummary(ctx, ext.ID)
			if err != nil {
				return extensionInstallationDetail{}, err
			}
			detail.ImportedData = &summary
		}
	}
	return detail, nil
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
	name := ext.Name
	version := ext.Version
	author := ext.Author
	description := ext.Description
	// Project package review metadata from the verified manifest.json covered
	// by the canonical digest so forged SQLite columns cannot spoof review UI.
	if st.Manifest != nil {
		packageID = st.Manifest.ID
		name = st.Manifest.Name
		version = st.Manifest.Version
		author = st.Manifest.Author
		description = st.Manifest.Description
	}
	var extensionToken string
	if st.Status == domain.ExtensionStatusEnabled {
		extensionToken = st.ExtensionToken
	}
	summary := extensionInstallationSummary{
		ID:                 ext.ID,
		Name:               name,
		PackageID:          packageID,
		Version:            version,
		Author:             author,
		Description:        description,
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
	return extensionInstallationDetail{
		extensionInstallationSummary: buildExtensionInstallationSummary(ext, st, libMap),
		Manifest:                     st.Manifest,
		Index:                        st.Index,
	}
}
