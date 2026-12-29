package service

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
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
	ID                  uuid.UUID                    `json:"id"`
	Name                string                       `json:"name"`
	PackageID           string                       `json:"package_id,omitempty"`
	Version             string                       `json:"version,omitempty"`
	Author              string                       `json:"author"`
	Description         string                       `json:"description"`
	State               domain.ExtensionState        `json:"state"`
	Status              domain.ExtensionStatus       `json:"status"`
	TrustReason         domain.ExtensionTrustReason  `json:"trust_reason,omitempty"`
	Enabled             bool                         `json:"enabled"`
	Digest              string                       `json:"digest,omitempty"`
	ExtensionToken      string                       `json:"rig_token,omitempty"`
	Permissions         []domain.ExtensionPermission `json:"permissions,omitempty"`
	GrantedPermissions  []domain.ExtensionPermission `json:"granted_permissions,omitempty"`
	ReplacedPermissions []domain.ExtensionPermission `json:"replaced_permissions,omitzero"`
	Development         bool                         `json:"development,omitempty"`
	ErrorCode           string                       `json:"error_code,omitempty"`
	ErrorMessage        string                       `json:"error_message,omitempty"`
	DiffersFromLibrary  bool                         `json:"differs_from_library"`
	LibraryVersion      string                       `json:"library_version,omitempty"`
	LibraryDigest       string                       `json:"library_digest,omitempty"`
	InstalledAt         time.Time                    `json:"installed_at"`
	UpdatedAt           time.Time                    `json:"updated_at"`
}

type extensionInstallationList struct {
	Items []extensionInstallationSummary `json:"items"`
}

type extensionInstallationDetail struct {
	extensionInstallationSummary
	Manifest     *domain.ExtensionManifest            `json:"manifest,omitempty"`
	Index        *domain.ExtensionIndex               `json:"index,omitempty"`
	ImportedData *domain.ExtensionImportedDataSummary `json:"imported_data,omitempty"`
	// Settings is the current value of every declared Rig setting.
	Settings map[string]any `json:"settings,omitempty"`
	// SettingsToken is the opaque precondition token for the current saved
	// settings document ("none" when nothing is saved), present when the rig
	// declares settings.
	SettingsToken string `json:"settings_token,omitempty"`
}

type extensionTrustListResponse struct {
	Packages          []localstore.TrustedPackage          `json:"packages"`
	CheckpointScripts []localstore.TrustedCheckpointScript `json:"checkpoint_scripts"`
}

type extensionTrustRevokedResponse struct {
	Digest string `json:"digest"`
}

type extensionInstallJSONRequest struct {
	PackageID     string                     `json:"package_id"`
	Files         map[string]json.RawMessage `json:"files"`
	ReattachFrom  string                     `json:"reattach_from"`
	Replace       bool                       `json:"replace"`
	Approve       bool                       `json:"approve"`
	AwaitApproval bool                       `json:"await_approval"`
}

var _ = typeSchema[domain.ExtensionStatus](enumSchema(
	domain.ExtensionStatusUntrusted, domain.ExtensionStatusDisabled, domain.ExtensionStatusEnabled,
	domain.ExtensionStatusError, domain.ExtensionStatusRemoved,
))

// optionalRigToken is embedded in the input of a tool about one installed rig.
type optionalRigToken struct {
	RigToken string `json:"rig_token,omitempty" jsonschema:"rig_token from rig_get, which only an enabled rig has; fails with rig_changed if the rig has changed since"`
}

// rigInput is the path of a route about one installed rig.
type rigInput struct {
	ID uuid.UUID `json:"id" jsonschema:"installation id of the rig, from rig_list; not its package ID"`
	optionalRigToken
}

// rigReadInput is the input of a tool that reads one installed rig.
type rigReadInput struct {
	rigInput
	optionalProjectToken
}

type rigListInput struct{ optionalProjectToken }

var _ = declareTool(routeTool[rigListInput, extensionInstallationList](toolSpec{
	name:   "rig_list",
	route:  "GET /rigs",
	effect: toolReads,
	description: `List the rigs (extensions, plugins) installed in the open project, with their installation id, package ID, status and permissions. ` +
		`It includes rigs that wait for approval (untrusted), failed to load (error) or were removed but kept their documents (removed). For packages kept on the machine use rig_library_list.`,
}))

var _ = declareTool(routeTool[rigReadInput, extensionInstallationDetail](toolSpec{
	name:   "rig_get",
	route:  "GET /rigs/{id}",
	effect: toolReads,
	description: `Read one installed rig: status, permissions, manifest with its actions and declared settings, exported hooks and routes, the current value of each setting, and rig_token. ` +
		`Read it before rig_approve, which needs its digest and settings_token: permissions says what the rig can do, and imported_data what the project already holds for it. ` +
		`error_code and error_message say why a rig did not load. To run an action from manifest.actions, pass its route and the rig_token to rig_call. ` +
		`differs_from_library says whether the rig library holds other bytes for the package.`,
}))

type rigApproveInput struct {
	rigInput
	Digest        string         `json:"digest" jsonschema:"digest of the version you reviewed, from rig_get; fails with rig_changed if another version is installed by now"`
	SettingsToken string         `json:"settings_token,omitempty" jsonschema:"settings_token from the rig_get you reviewed; fails with rig_settings_changed if the saved settings changed since. A rig that declares no settings has none"`
	Settings      map[string]any `json:"settings,omitempty" jsonschema:"setting values to save before the rig starts, by key; the others keep their values"`
	requiredProjectToken
}

var _ = declareTool(routeTool[rigApproveInput, extensionInstallationDetail](toolSpec{
	name:   "rig_approve",
	route:  "POST /rigs/{id}/approve",
	effect: toolDestroys, // settings overwrite the saved ones
	description: `Approve an installed rig and start it. This grants every permission in its manifest at once, trusts this exact package on the whole machine, and accepts the documents and settings the project already holds for it. ` +
		`Show the user the permissions and settings from rig_get and leave the decision to them, unless you wrote the rig or were told to approve it. ` +
		`Pass the settings_token you reviewed, so that settings changed since then are not approved unseen. A rig that is disabled is approved but not started. A setting value that does not fit is refused, and then nothing is approved.`,
}))

type rigChangeInput struct {
	rigInput
	requiredProjectToken
}

var _ = declareTool(customTool(toolSpec{
	name:        "rig_enable",
	route:       "POST /rigs/{id}/enable",
	effect:      toolChanges,
	description: `Enable an installed rig that was disabled, so its hooks and routes run again. It does not approve: an untrusted rig still waits for rig_approve.`,
}, rigEnableTool(true)))

var _ = declareTool(customTool(toolSpec{
	name:   "rig_disable",
	route:  "POST /rigs/{id}/enable",
	effect: toolDestroys, // it ends the rig's Lua VMs and their state
	description: `Disable an installed rig: its Lua stops at once, and what it held in memory is lost. Its documents, settings, scope rules and approval stay. ` +
		`Start it again with rig_enable.`,
}, rigEnableTool(false)))

// rigEnableTool sets whether a rig is enabled.
func rigEnableTool(enabled bool) customToolFunc[rigChangeInput, extensionInstallationDetail] {
	return func(ctx context.Context, call *toolCall, _ rigChangeInput) (extensionInstallationDetail, error) {
		return sendToolBody[extensionInstallationDetail](ctx, call, extensionEnableRequest{Enabled: &enabled})
	}
}

type rigRemoveInput struct {
	rigInput
	DeleteData bool `json:"delete_data,omitempty" jsonschema:"also delete the rig's documents, settings and attachments for good"`
	requiredProjectToken
}

var _ = declareTool(routeTool[rigRemoveInput, extensionInstallationSummary](toolSpec{
	name:   "rig_remove",
	route:  "DELETE /rigs/{id}",
	effect: toolDestroys,
	description: `Remove (uninstall) a rig from the open project: its Lua stops, and the scope rules it owns are deleted. ` +
		`Its documents and settings stay under a removed record, which rig_install can take over with reattach_from, unless delete_data is true. The rig library, the approval and secrets are not touched.`,
}))

var _ = declareTool(routeTool[noInput, extensionTrustListResponse](toolSpec{
	name:   "rig_trust_list",
	route:  "GET /rigs/trust",
	effect: toolReads,
	description: `List the approvals on the instance machine: the digest of every approved rig package version with its permissions, and of every approved Checkpoint script. ` +
		`They apply to all projects opened on the machine. A package has one entry for each approved version.`,
}))

type rigTrustRevokeInput struct {
	Digest string `json:"digest" jsonschema:"digest of the approved package version or Checkpoint script, from rig_trust_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[rigTrustRevokeInput, extensionTrustRevokedResponse](toolSpec{
	name:   "rig_trust_revoke",
	route:  "DELETE /rigs/trust/{digest}",
	effect: toolDestroys,
	description: `Revoke the approval of one rig package version or Checkpoint script on the instance machine. ` +
		`A rig in the open project that runs this version stops at once and waits for rig_approve; its saved data stays. Other approved versions of the package stay approved.`,
}))

// addExtensionPackageRoutes registers the project-scoped plural /extensions/*
// routes (admitted, enforcing X-Marasi-Project-Token).
func addExtensionPackageRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /rigs", func(w http.ResponseWriter, r *http.Request) {
		items, err := listExtensionInstallations(r.Context(), projects, proxy)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionInstallationList{Items: items})
	})

	mux.HandleFunc("GET /rigs/{id}", func(w http.ResponseWriter, r *http.Request) {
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

	// Installing, replacing, approving, and enabling can start or stop Lua VMs
	// (which may send through the proxy), so they take explicit project
	// admission on raw like POST /extension.
	raw.HandleFunc("POST /rigs", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		// Read and parse the upload before admission, so a slow client cannot
		// hold up a project switch. A stale token is still refused before a bad
		// body or options.
		install, parseErr := parseExtensionInstall(w, r, projects)
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		if parseErr != nil {
			writeExtensionError(w, r, parseErr)
			return
		}
		stored, state, event, err := projects.installExtension(r.Context(), install)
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
		if event != "" {
			events.publish(event, detail.extensionInstallationSummary)
		}
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("POST /rigs/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		if projects == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		// Read the body before admission, so a slow client cannot hold up a
		// project switch. A stale token is still refused before a bad body.
		approval, approvalErr := decodeExtensionApproval(w, r, documentRequestMaxBytes(proxy.DocumentLimits().MaxBodyBytes))
		release, admitted := admitProjectWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if approvalErr != nil {
			writeExtensionError(w, r, approvalErr)
			return
		}
		stored, state, err := projects.approveExtension(r.Context(), id, approval)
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
		events.publish(eventExtensionUpdated, detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("POST /rigs/{id}/enable", func(w http.ResponseWriter, r *http.Request) {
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
		events.publish(eventExtensionEnabled, detail.extensionInstallationSummary)
		writeJSON(w, r, http.StatusOK, detail)
	})

	raw.HandleFunc("DELETE /rigs/{id}", func(w http.ResponseWriter, r *http.Request) {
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
		deleteData, err := parseBoolQuery(r, "delete_data")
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
		events.publish(eventExtensionRemoved, summary)
		writeJSON(w, r, http.StatusOK, summary)
	})

	addExtensionLogRoutes(mux, projects, proxy)
	addExtensionAssetRoutes(mux, projects, proxy)
	addExtensionSourceAndArchiveRoutes(mux, projects, proxy)
	addExtensionFnRoutes(raw, projects, runID, proxy)
}

// parseBoolQuery reads the query parameter name, which is false when absent.
func parseBoolQuery(r *http.Request, name string) (bool, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false, errInvalidExtensionRequest
	}
	raw, ok := values[name]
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

// addExtensionTrustRoutes registers the machine-local Trust registry routes
// (/rigs/trust and /rigs/trust/{digest}), unadmitted except for a tool's
// revocation (admitToolWork).
func addExtensionTrustRoutes(mux *http.ServeMux, storeHandle *localStoreHandle, projects *ProjectLifecycle, runID func() string, events *eventBroadcaster) {
	mux.HandleFunc("GET /rigs/trust", func(w http.ResponseWriter, r *http.Request) {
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

	mux.HandleFunc("DELETE /rigs/trust/{digest}", func(w http.ResponseWriter, r *http.Request) {
		release, admitted := admitToolWork(projects, runID, w, r)
		if !admitted {
			return
		}
		defer release()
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
		matches, pkgErr := projects.revokePackageTrust(r.Context(), store, digest)
		if pkgErr != nil && !errors.Is(pkgErr, localstore.ErrNotFound) {
			writeExtensionError(w, r, pkgErr)
			return
		}
		cpSnap, cpRevoked, cpErr := projects.revokeCheckpointTrust(r.Context(), store, digest)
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
				libMap := readLibraryPackageMap(r.Context(), projects)
				for _, m := range matches {
					data := m.data
					summary := buildExtensionInstallationSummary(&data, m.state, libMap)
					events.publish(eventExtensionUpdated, summary)
				}
			}
			if cpErr == nil && cpRevoked {
				events.publish("checkpoint.script.updated", checkpointScriptFromSnapshot(cpSnap))
			}
		}
		writeJSON(w, r, http.StatusOK, extensionTrustRevokedResponse{Digest: digest})
	})
}

// parseExtensionInstall reads POST /extensions: a package archive with its
// options in the query, or JSON naming a library package with its options in
// either place.
func parseExtensionInstall(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle) (extensionInstall, error) {
	if r.Body == nil {
		return extensionInstall{}, errInvalidExtensionLibraryRequest
	}
	var install extensionInstall
	var err error
	if install.reattachFrom, err = parseReattachFromQuery(r); err != nil {
		return extensionInstall{}, err
	}
	if install.replace, err = parseBoolQuery(r, "replace"); err != nil {
		return extensionInstall{}, err
	}
	if install.approve, err = parseBoolQuery(r, "approve"); err != nil {
		return extensionInstall{}, err
	}
	if install.awaitApproval, err = parseBoolQuery(r, "await_approval"); err != nil {
		return extensionInstall{}, err
	}
	if values := r.Header.Values(extensionTokenHeader); len(values) > 0 {
		install.hasRigToken = true
		if len(values) == 1 {
			install.rigToken = strings.TrimSpace(values[0])
		}
	}
	if err := readInstallPackage(w, r, projects, &install); err != nil {
		return extensionInstall{}, err
	}
	if install.approve && install.awaitApproval {
		return extensionInstall{}, errInvalidExtensionRequest
	}
	// Saved data that is brought back always waits for a review
	// (docs/adr/2026-12-28-development-pushes-skip-approval.md).
	if install.approve && install.reattachFrom != uuid.Nil {
		return extensionInstall{}, errInvalidExtensionRequest
	}
	// Replacing keeps the installed copy's data, so there is nothing to reattach.
	if install.replace && install.reattachFrom != uuid.Nil {
		return extensionInstall{}, errInvalidExtensionRequest
	}
	return install, nil
}

// readInstallPackage reads the package of install from the body of r, with any
// options a JSON body adds.
func readInstallPackage(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, install *extensionInstall) error {
	mediaType := ""
	if ct := r.Header.Get("Content-Type"); ct != "" {
		parsed, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return errInvalidExtensionLibraryRequest
		}
		mediaType = parsed
	}
	if mediaType == "application/json" {
		return readJSONInstallPackage(w, r, projects, install)
	}
	var archive []byte
	var err error
	if mediaType == "" {
		archive, err = readBoundedArchiveReader(r.Body, maxPackageFilesJSONBytes)
		if err != nil {
			return err
		}
		if trimmed := bytes.TrimSpace(archive); len(trimmed) > 0 && trimmed[0] == '{' {
			r.Body = io.NopCloser(bytes.NewReader(archive))
			return readJSONInstallPackage(w, r, projects, install)
		}
		if int64(len(archive)) > domain.MaxExtensionArchiveUploadBytes {
			return fmt.Errorf("%w: archive upload exceeds %d bytes", domain.ErrExtensionArchiveTooLarge, domain.MaxExtensionArchiveUploadBytes)
		}
	} else if archive, err = readExtensionArchiveUpload(w, r); err != nil {
		return err
	}
	install.pkg, err = domain.ParseExtensionArchive(archive)
	return err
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

func readJSONInstallPackage(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, install *extensionInstall) error {
	var req extensionInstallJSONRequest
	if err := decodeStrictBoundedJSON(w, r, maxPackageFilesJSONBytes, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return fmt.Errorf("%w: JSON package upload exceeds maximum size", domain.ErrExtensionArchiveTooLarge)
		}
		return errInvalidExtensionLibraryRequest
	}
	install.replace = install.replace || req.Replace
	install.approve = install.approve || req.Approve
	install.awaitApproval = install.awaitApproval || req.AwaitApproval
	if req.ReattachFrom != "" {
		parsed, err := uuid.Parse(req.ReattachFrom)
		if err != nil {
			return errInvalidExtensionRequest
		}
		if install.reattachFrom != uuid.Nil && install.reattachFrom != parsed {
			return errInvalidExtensionRequest
		}
		install.reattachFrom = parsed
	}
	hasPackageID := req.PackageID != ""
	hasFiles := req.Files != nil
	if hasPackageID == hasFiles {
		return errInvalidExtensionLibraryRequest
	}
	if hasFiles {
		files, err := decodePackageFilesMap(req.Files)
		if err != nil {
			return fmt.Errorf("%w: %v", errInvalidExtensionRequest, err)
		}
		packed, err := extensions.PackFiles(r.Context(), files, APILevel)
		if err != nil {
			return err
		}
		install.pkg = packed.Package
		return nil
	}
	// Only an uploaded package can carry its own approval
	// (docs/adr/2026-12-28-development-pushes-skip-approval.md).
	if install.approve {
		return errInvalidExtensionRequest
	}
	if err := domain.ValidatePackageID(req.PackageID); err != nil {
		return err
	}
	store, err := projects.localStore.getIfExists(r.Context())
	if err != nil {
		return err
	}
	if store == nil {
		return localstore.ErrNotFound
	}
	raw, _, err := store.ReadLibraryArchive(r.Context(), req.PackageID)
	if err != nil {
		return err
	}
	pkg, err := domain.ParseExtensionArchive(raw)
	if err != nil {
		return err
	}
	if pkg.Manifest.ID != req.PackageID {
		return fmt.Errorf("%w: the library archive of %q holds package %q", domain.ErrInvalidExtensionManifest, req.PackageID, pkg.Manifest.ID)
	}
	install.pkg = pkg
	return nil
}

// decodeExtensionApproval reads an approval of at most maxBytes, which has to
// leave room for text settings.
func decodeExtensionApproval(w http.ResponseWriter, r *http.Request, maxBytes int64) (extensionApproval, error) {
	var approval extensionApproval
	if err := decodeStrictBoundedJSON(w, r, maxBytes, &approval); err != nil {
		return extensionApproval{}, errInvalidExtensionRequest
	}
	if err := domain.ValidatePackageDigest(approval.Digest); err != nil {
		return extensionApproval{}, err
	}
	if approval.SettingsToken != nil && strings.TrimSpace(*approval.SettingsToken) == "" {
		return extensionApproval{}, errInvalidExtensionRequest
	}
	return approval, nil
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
	if detail.Manifest != nil && len(detail.Manifest.Settings) > 0 && proxy != nil {
		var saved map[string]any
		if repo, err := proxy.GetDocumentRepo(); err == nil {
			var doc *domain.DocumentMetadata
			if doc, saved, err = readExtensionSettings(ctx, repo, ext.ID); err != nil {
				return extensionInstallationDetail{}, err
			}
			detail.SettingsToken = formatExtensionSettingsToken(doc)
		}
		detail.Settings = detail.Manifest.Settings.Current(saved)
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
		ID:                  ext.ID,
		Name:                name,
		PackageID:           packageID,
		Version:             version,
		Author:              author,
		Description:         description,
		State:               state,
		Status:              st.Status,
		TrustReason:         st.TrustReason,
		Enabled:             ext.Enabled,
		Digest:              st.Digest,
		ExtensionToken:      extensionToken,
		Permissions:         st.Permissions,
		GrantedPermissions:  st.GrantedPermissions,
		ReplacedPermissions: st.ReplacedPermissions,
		Development:         st.Development,
		ErrorCode:           st.ErrorCode,
		ErrorMessage:        st.ErrorMessage,
		InstalledAt:         ext.InstalledAt,
		UpdatedAt:           ext.UpdatedAt,
	}
	if packageID != "" && state == domain.ExtensionStateInstalled && libMap != nil {
		if libPkg, ok := libMap[packageID]; ok {
			summary.LibraryVersion = libPkg.Version
			summary.LibraryDigest = libPkg.Digest
			summary.DiffersFromLibrary = libPkg.Digest != st.Digest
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
