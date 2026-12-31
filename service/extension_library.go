package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

const (
	extensionLibraryJSONMaxBytes    = 64 << 10
	extensionMultipartEnvelopeSlack = 64 << 10
	extensionSecretEnvelopeSlack    = 64 << 10
)

type extensionLibraryListResponse struct {
	Items []localstore.LibraryPackage `json:"items"`
}

type extensionLibraryDeletedResponse struct {
	PackageID string `json:"package_id"`
}

type extensionLibraryAddInstalledRequest struct {
	InstallationUUID string `json:"installation_id"`
}

type extensionAutoIncludeRequest struct {
	AutoInclude *bool `json:"auto_include"`
}

type extensionSecretListResponse struct {
	Items []localstore.ExtensionSecretMetadata `json:"items"`
}

type extensionSecretSetRequest struct {
	Value *string `json:"value"`
}

type extensionSecretDeletedResponse struct {
	PackageID string `json:"package_id"`
	Key       string `json:"key"`
}

type rigLibraryChangedEvent struct {
	PackageID   string    `json:"package_id"`
	Version     string    `json:"version"`
	Digest      string    `json:"digest"`
	AutoInclude bool      `json:"auto_include"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type rigSecretUpdatedEvent struct {
	PackageID string    `json:"package_id"`
	Key       string    `json:"key"`
	UpdatedAt time.Time `json:"updated_at"`
}

func rigLibraryChangedEventFromPackage(pkg localstore.LibraryPackage) rigLibraryChangedEvent {
	return rigLibraryChangedEvent{
		PackageID:   pkg.PackageID,
		Version:     pkg.Version,
		Digest:      pkg.Digest,
		AutoInclude: pkg.AutoInclude,
		UpdatedAt:   pkg.UpdatedAt,
	}
}

// rigPackageInput is the path of a route about one package ID.
type rigPackageInput struct {
	Author string `json:"author" jsonschema:"the part of the package ID before the slash: tfkr in tfkr/archive"`
	Slug   string `json:"slug" jsonschema:"the part of the package ID after the slash: archive in tfkr/archive"`
}

const machineLibraryOnly = "changes only the machine's rig library"

var _ = declareTool(routeTool[noInput, extensionLibraryListResponse](toolSpec{
	name:   "rig_library_list",
	route:  "GET /rigs/library",
	effect: toolReads,
	description: `List the rig library: the rig packages kept on the instance machine for all its projects, and whether each is added to new projects. ` +
		`Install one into the open project with rig_install and its package_id. For the rigs in the open project use rig_list.`,
}))

type rigLibraryAddInput struct {
	Archive        base64Content `json:"archive,omitempty" in:"tool" jsonschema:"a .marasi-rig package archive in base64"`
	InstallationID *uuid.UUID    `json:"installation_id,omitempty" jsonschema:"installation id of a rig in the open project to copy, from rig_list"`
	RigToken       string        `json:"rig_token,omitempty" jsonschema:"with installation_id: rig_token from rig_get; fails with rig_changed if the rig has changed since"`
	ProjectToken   string        `json:"project_token,omitempty" jsonschema:"with installation_id: project_token from service_status; fails with project_changed if another project is open"`
}

var _ = declareTool(customTool(toolSpec{
	name:           "rig_library_add",
	route:          "POST /rigs/library",
	effect:         toolDestroys, // it replaces the version that was there
	noProjectToken: machineLibraryOnly,
	description: `Add a package to the rig library on the instance machine, from an archive or from a rig installed in the open project. Pass either archive or installation_id. ` +
		`Only the package is copied, never the rig's documents, settings or secrets. The library holds one version of each package, so this replaces the one there, even a higher one, keeping still-valid global settings and dropping removed or invalid ones. ` +
		`It installs nothing, and projects that use the package keep their copy.`,
}, func(ctx context.Context, call *toolCall, input rigLibraryAddInput) (localstore.LibraryPackage, error) {
	if (input.Archive == nil) == (input.InstallationID == nil) {
		return localstore.LibraryPackage{}, refuseTool("invalid_arguments", "pass either archive or installation_id")
	}
	request, err := call.request()
	if err != nil {
		return localstore.LibraryPackage{}, err
	}
	if input.Archive != nil {
		request.body = input.Archive
		request.header.Set("Content-Type", "application/zip")
	}
	return sendToolRequest[localstore.LibraryPackage](ctx, call, request)
}))

var _ = declareTool(routeTool[rigPackageInput, localstore.LibraryPackage](toolSpec{
	name:        "rig_library_get",
	route:       "GET /rigs/library/{author}/{slug}",
	effect:      toolReads,
	description: `Read one package in the rig library: its version, digest, manifest with permissions and settings, exported hooks and routes, and whether new projects get it.`,
}))

var _ = declareTool(routeTool[rigPackageInput, extensionLibraryDeletedResponse](toolSpec{
	name:           "rig_library_remove",
	route:          "DELETE /rigs/library/{author}/{slug}",
	effect:         toolDestroys,
	noProjectToken: machineLibraryOnly,
	description: `Remove a package from the rig library on the instance machine, along with any saved global settings for it. New projects no longer get it, and projects that use it keep their own copy. ` +
		`To uninstall a rig from the open project use rig_remove.`,
}))

type rigLibraryAutoIncludeInput struct {
	rigPackageInput
	AutoInclude bool `json:"auto_include" jsonschema:"true installs the package in every new project; false stops that"`
}

var _ = declareTool(routeTool[rigLibraryAutoIncludeInput, localstore.LibraryPackage](toolSpec{
	name:           "rig_library_auto_include",
	route:          "POST /rigs/library/{author}/{slug}/auto-include",
	effect:         toolChanges,
	noProjectToken: machineLibraryOnly,
	description: `Set whether every new project starts with a rig library package installed. Existing projects do not change. ` +
		`In a new project it runs at once when this version is already approved on the machine, and otherwise waits for rig_approve.`,
}))

var _ = declareTool(routeTool[rigPackageInput, extensionSecretListResponse](toolSpec{
	name:   "rig_secret_list",
	route:  "GET /rigs/library/{author}/{slug}/secrets",
	effect: toolReads,
	description: `List the keys of a rig's stored secrets, such as API keys, and when each was set. Values are never returned. ` +
		`The keys a rig expects are in manifest.secrets of rig_get.`,
}))

type rigSecretInput struct {
	rigPackageInput
	Key string `json:"key" jsonschema:"key of the secret, such as API_KEY"`
}

type rigSecretSetInput struct {
	rigSecretInput
	Value string `json:"value" jsonschema:"the secret, 1 byte to 64 KiB; it cannot be read back"`
}

const machineSecretsOnly = "changes only the machine's rig secrets"

var _ = declareTool(routeTool[rigSecretSetInput, localstore.ExtensionSecretMetadata](toolSpec{
	name:           "rig_secret_set",
	route:          "PUT /rigs/library/{author}/{slug}/secrets/{key}",
	effect:         toolDestroys, // it replaces the value that was there
	noProjectToken: machineSecretsOnly,
	description: `Set or replace a rig's secret, such as an API key. It is stored on the instance machine under the package ID, so every project there that uses the rig shares it, and never in a project file. ` +
		`The value passes through this conversation: for one you were not given, let the user run marasi rig secret set, which prompts for it. The package ID is not checked against the installed rigs or the library, so a misspelt one is stored where no rig reads it.`,
}))

var _ = declareTool(routeTool[rigSecretInput, extensionSecretDeletedResponse](toolSpec{
	name:           "rig_secret_remove",
	route:          "DELETE /rigs/library/{author}/{slug}/secrets/{key}",
	effect:         toolDestroys,
	noProjectToken: machineSecretsOnly,
	description:    `Delete a rig's secret from the instance machine, for every project that uses the rig. It works even after the rig is uninstalled.`,
}))

var errInvalidExtensionLibraryRequest = errors.New("invalid extension library request")

// addExtensionLibraryRoutes registers the machine-local Extension library and
// write-only Extension secrets routes on the unadmitted mux. Only copying an
// installation's package into the library reads the open project, so only that
// request takes project admission.
func addExtensionLibraryRoutes(mux *http.ServeMux, storeHandle *localStoreHandle, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /rigs/library", func(w http.ResponseWriter, r *http.Request) {
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeJSON(w, r, http.StatusOK, extensionLibraryListResponse{Items: []localstore.LibraryPackage{}})
			return
		}
		items, err := store.ListLibraryPackages(r.Context())
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if items == nil {
			items = []localstore.LibraryPackage{}
		}
		writeJSON(w, r, http.StatusOK, extensionLibraryListResponse{Items: items})
	})

	mux.HandleFunc("POST /rigs/library", func(w http.ResponseWriter, r *http.Request) {
		store, ok := resolveLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		var archiveBytes []byte
		if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mediaType == "application/json" {
			if archiveBytes, ok = readInstalledExtensionArchive(w, r, projects, runID, proxy); !ok {
				return
			}
		} else if archiveBytes, err = readExtensionArchiveUpload(w, r); err != nil {
			writeExtensionError(w, r, err)
			return
		}
		outcome, err := store.UpsertLibraryPackageWithOutcome(r.Context(), archiveBytes, APILevel)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if events != nil {
			name := eventRigLibraryAdded
			if outcome.Replaced {
				name = eventRigLibraryUpdated
			}
			events.publish(name, rigLibraryChangedEventFromPackage(outcome.Package))
			if outcome.SettingsPruned {
				publishLibrarySettingsUpdated(events, outcome.Settings)
			}
		}
		writeJSON(w, r, http.StatusOK, outcome.Package)
	})

	mux.HandleFunc("GET /rigs/library/{author}/{slug}", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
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
		pkg, err := store.GetLibraryPackage(r.Context(), packageID)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, pkg)
	})

	mux.HandleFunc("DELETE /rigs/library/{author}/{slug}", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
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
		if err := store.DeleteLibraryPackage(r.Context(), packageID); err != nil {
			writeExtensionError(w, r, err)
			return
		}
		removed := extensionLibraryDeletedResponse{PackageID: packageID}
		if events != nil {
			events.publish(eventRigLibraryRemoved, removed)
		}
		writeJSON(w, r, http.StatusOK, removed)
	})

	mux.HandleFunc("POST /rigs/library/{author}/{slug}/auto-include", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		var req extensionAutoIncludeRequest
		if err := decodeStrictBoundedJSON(w, r, extensionLibraryJSONMaxBytes, &req); err != nil || req.AutoInclude == nil {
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
		pkg, err := store.SetLibraryPackageAutoInclude(r.Context(), packageID, *req.AutoInclude)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if events != nil {
			events.publish(eventRigLibraryUpdated, rigLibraryChangedEventFromPackage(pkg))
		}
		writeJSON(w, r, http.StatusOK, pkg)
	})

	mux.HandleFunc("GET /rigs/library/{author}/{slug}/secrets", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		store, ok := resolveExistingLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		if store == nil {
			writeJSON(w, r, http.StatusOK, extensionSecretListResponse{Items: []localstore.ExtensionSecretMetadata{}})
			return
		}
		items, err := store.ListExtensionSecrets(r.Context(), packageID)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if items == nil {
			items = []localstore.ExtensionSecretMetadata{}
		}
		writeJSON(w, r, http.StatusOK, extensionSecretListResponse{Items: items})
	})

	mux.HandleFunc("PUT /rigs/library/{author}/{slug}/secrets/{key}", func(w http.ResponseWriter, r *http.Request) {
		store, ok := resolveLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		key := r.PathValue("key")
		if err := domain.ValidateSecretKey(key); err != nil {
			writeExtensionError(w, r, err)
			return
		}
		var req extensionSecretSetRequest
		if err := decodeStrictBoundedJSON(w, r, domain.MaxExtensionSecretValueBytes+extensionSecretEnvelopeSlack, &req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeRefusal(w, r, http.StatusRequestEntityTooLarge, "secret_too_large", "secret request exceeds maximum size")
				return
			}
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		if req.Value == nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		meta, err := store.SetExtensionSecret(r.Context(), packageID, key, *req.Value)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if events != nil {
			events.publish(eventRigSecretUpdated, rigSecretUpdatedEvent{
				PackageID: packageID,
				Key:       meta.Key,
				UpdatedAt: meta.UpdatedAt,
			})
		}
		writeJSON(w, r, http.StatusOK, meta)
	})

	mux.HandleFunc("DELETE /rigs/library/{author}/{slug}/secrets/{key}", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		key := r.PathValue("key")
		if err := domain.ValidateSecretKey(key); err != nil {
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
		if err := store.DeleteExtensionSecret(r.Context(), packageID, key); err != nil {
			writeExtensionError(w, r, err)
			return
		}
		removed := extensionSecretDeletedResponse{
			PackageID: packageID,
			Key:       key,
		}
		if events != nil {
			events.publish(eventRigSecretRemoved, removed)
		}
		writeJSON(w, r, http.StatusOK, removed)
	})

	addExtensionLibrarySettingsRoutes(mux, storeHandle, proxy, events)
}

// readInstalledExtensionArchive answers a JSON add request with an archive of
// the named installation's package: its code and assets, never its Documents,
// settings or secrets. It writes the refusal and reports false when it cannot.
func readInstalledExtensionArchive(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) ([]byte, bool) {
	var req extensionLibraryAddInstalledRequest
	if err := decodeStrictBoundedJSON(w, r, extensionLibraryJSONMaxBytes, &req); err != nil {
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
		return nil, false
	}
	id, err := uuid.Parse(req.InstallationUUID)
	if err != nil {
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
		return nil, false
	}
	if projects == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, false
	}
	release, admitted := admitProjectWork(projects, runID, w, r)
	if !admitted {
		return nil, false
	}
	defer release()
	if !checkRequestExtensionToken(projects, proxy, id, w, r) {
		return nil, false
	}
	archive, err := projects.archiveInstalledExtension(r.Context(), id)
	if err != nil {
		writeExtensionError(w, r, err)
		return nil, false
	}
	return archive, true
}

// archiveInstalledExtension packs the package of installation id in the open
// project as a .marasi-ext archive. The caller holds project admission.
func (lifecycle *ProjectLifecycle) archiveInstalledExtension(ctx context.Context, id uuid.UUID) ([]byte, error) {
	project := lifecycle.openProject()
	if project == nil {
		return nil, errNoOpenProject
	}
	stored, files, err := project.resources.Repository.GetExtensionSnapshot(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errExtensionNotFound
	}
	if err != nil {
		return nil, err
	}
	if stored.State == domain.ExtensionStateRemoved {
		return nil, errExtensionRemoved
	}
	packageFiles, err := domain.StoredExtensionPackageFiles(stored, files)
	if err != nil {
		return nil, err
	}
	return domain.BuildExtensionArchive(packageFiles)
}

func resolveLocalStore(w http.ResponseWriter, r *http.Request, handle *localStoreHandle) (*localstore.Store, bool) {
	store, err := handle.get(r.Context())
	if err != nil {
		writeExtensionError(w, r, err)
		return nil, false
	}
	return store, true
}

func resolveExistingLocalStore(w http.ResponseWriter, r *http.Request, handle *localStoreHandle) (*localstore.Store, bool) {
	store, err := handle.getIfExists(r.Context())
	if err != nil {
		writeExtensionError(w, r, err)
		return nil, false
	}
	return store, true
}

func parseLibraryPackageIDPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	packageID, err := domain.FormatPackageID(r.PathValue("author"), r.PathValue("slug"))
	if err != nil {
		writeExtensionError(w, r, err)
		return "", false
	}
	return packageID, true
}

func readExtensionArchiveUpload(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, fmt.Errorf("%w: empty request body", domain.ErrInvalidExtensionArchive)
	}
	mediaType := ""
	if ct := r.Header.Get("Content-Type"); ct != "" {
		parsed, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return nil, errInvalidExtensionLibraryRequest
		}
		mediaType = parsed
	}
	switch mediaType {
	case "multipart/form-data":
		r.Body = http.MaxBytesReader(w, r.Body, domain.MaxExtensionArchiveUploadBytes+extensionMultipartEnvelopeSlack)
		mr, err := r.MultipartReader()
		if err != nil {
			return nil, fmt.Errorf("%w: reading multipart upload: %v", domain.ErrInvalidExtensionArchive, err)
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					return nil, fmt.Errorf("%w: archive upload exceeds maximum size", domain.ErrExtensionArchiveTooLarge)
				}
				return nil, fmt.Errorf("%w: reading multipart part: %v", domain.ErrInvalidExtensionArchive, err)
			}
			name := part.FormName()
			if name != "file" && name != "package" && part.FileName() == "" {
				_ = part.Close()
				continue
			}
			data, readErr := readBoundedArchiveReader(part, domain.MaxExtensionArchiveUploadBytes)
			_ = part.Close()
			return data, readErr
		}
		return nil, fmt.Errorf("%w: multipart upload missing package file", domain.ErrInvalidExtensionArchive)

	case "application/json":
		return nil, errInvalidExtensionLibraryRequest

	default:
		return readBoundedArchiveReader(r.Body, domain.MaxExtensionArchiveUploadBytes)
	}
}

func readBoundedArchiveReader(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, fmt.Errorf("%w: archive upload exceeds maximum size", domain.ErrExtensionArchiveTooLarge)
		}
		return nil, fmt.Errorf("%w: reading archive upload: %v", domain.ErrInvalidExtensionArchive, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: archive upload exceeds %d bytes", domain.ErrExtensionArchiveTooLarge, maxBytes)
	}
	return data, nil
}

func decodeStrictBoundedJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return errInvalidExtensionLibraryRequest
	}
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errInvalidExtensionLibraryRequest
	}
	return nil
}

// decodeOptionalStrictBoundedJSON reads up to maxBytes from r.Body. An empty
// or whitespace-only body returns (false, nil); otherwise it strictly decodes
// a single JSON value into dst with unknown fields and trailing data rejected.
func decodeOptionalStrictBoundedJSON(r *http.Request, maxBytes int64, dst any) (bool, error) {
	if r.Body == nil {
		return false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return false, err
	}
	if int64(len(raw)) > maxBytes {
		return false, errInvalidExtensionRequest
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, nil
	}
	if !decodeStrictJSON(bytes.NewReader(trimmed), dst) {
		return false, errInvalidExtensionRequest
	}
	return true, nil
}

// decodeOptionalEmptyJSONObject accepts an empty request body or an empty JSON
// object ({}) and rejects null, non-objects, unknown fields, and trailing data.
func decodeOptionalEmptyJSONObject(r *http.Request) error {
	var fields map[string]json.RawMessage
	present, err := decodeOptionalStrictBoundedJSON(r, extensionLibraryJSONMaxBytes, &fields)
	if err != nil {
		return err
	}
	if present && (fields == nil || len(fields) != 0) {
		return errInvalidExtensionRequest
	}
	return nil
}
