package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

// packageFile is a file of a rig package in a response: text, or an
// extensionBinaryFile.
type packageFile any

// packageFileInput is a file of a rig package in a request: text, or an
// extensionBinaryFileInput. decodePackageFilesMap reads it.
type packageFileInput any

var (
	_ = typeSchema[packageFile](packageFileSchema("encoding", "mime_type", "size_bytes", "content"))
	_ = typeSchema[packageFileInput](packageFileSchema("encoding", "content"))
)

// packageFileSchema returns the schema of a package file whose binary form
// always has the required fields.
func packageFileSchema(required ...string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Description: "the file's text, or an object with its bytes in base64",
		AnyOf: []*jsonschema.Schema{
			{Type: "string"},
			{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"encoding":   {Type: "string", Enum: []any{"base64"}},
					"mime_type":  {Type: "string"},
					"size_bytes": {Type: "integer"},
					"content":    {Type: "string", ContentEncoding: "base64"},
				},
				Required: required,
			},
		},
	}
}

// rigSourceInput is embedded in the input of a tool that takes a rig package.
type rigSourceInput struct {
	Dir     string                      `json:"dir,omitempty" in:"tool" jsonschema:"absolute path of a rig folder on the instance machine, which is packed without changing it; use files when you are on another machine"`
	Files   map[string]packageFileInput `json:"files,omitempty" in:"tool" jsonschema:"every file of the package by its path, such as manifest.json, hooks.lua, routes.lua, lib/util.lua and assets/index.html: its text, or {encoding: base64, content} for a binary"`
	Archive base64Content               `json:"archive,omitempty" in:"tool" jsonschema:"a .marasi-rig package archive in base64"`
}

// sources counts the packages i holds.
func (i rigSourceInput) sources() int {
	count := 0
	for _, given := range []bool{i.Dir != "", i.Files != nil, i.Archive != nil} {
		if given {
			count++
		}
	}
	return count
}

// packDir packs the rig folder dir as "marasi rig push" does. A folder that is
// not a valid package comes back as an *extensions.PackError, and one that
// cannot be read as a refusal.
func packDir(ctx context.Context, dir string) (*extensions.PackedExtension, error) {
	if !filepath.IsAbs(dir) {
		return nil, refuseTool("invalid_arguments", fmt.Sprintf("dir must be an absolute path on the instance machine, not %q", dir))
	}
	packed, err := extensions.PackFolder(ctx, dir, APILevel)
	if _, unreadable := errors.AsType[*fs.PathError](err); unreadable {
		return nil, refuseTool("invalid_arguments", "dir cannot be read on the instance machine: "+err.Error())
	}
	return packed, err
}

// refuseExtension returns the refusal the rig routes answer err with.
func (c *toolCall) refuseExtension(err error) error {
	if refusal, ok := errors.AsType[*toolRefusal](err); ok {
		return refusal
	}
	response := &controlResponse{header: http.Header{}}
	writeExtensionError(response, c.exchange.request, err)
	return response.refusal()
}

// rigInstallInput is what POST /rigs takes, in place of its two body formats.
type rigInstallInput struct {
	rigSourceInput
	PackageID     string     `json:"package_id,omitempty" jsonschema:"install this package from the rig library, such as tfkr/archive; see rig_library_list"`
	Replace       bool       `json:"replace,omitempty" in:"query" jsonschema:"replace the installed copy with the same package ID, keeping its installation id, documents and enabled state; without a copy, it installs"`
	Approve       bool       `json:"approve,omitempty" in:"query" jsonschema:"approve the package with every permission it declares and start it at once, marked as development; not with package_id, reattach_from or await_approval"`
	AwaitApproval bool       `json:"await_approval,omitempty" in:"query" jsonschema:"wait for rig_approve even when this exact package is already approved on the machine"`
	ReattachFrom  *uuid.UUID `json:"reattach_from,omitempty" in:"query" jsonschema:"installation id of a removed copy whose documents and settings to take over; not with replace or approve"`
	RigToken      string     `json:"rig_token,omitempty" jsonschema:"rig_token of the installed copy from rig_get; fails with rig_changed if it changed since, or is not enabled"`
	requiredProjectToken
}

// rigInstallResult is the installation, with what packing found.
type rigInstallResult struct {
	extensionInstallationDetail
	Warnings []domain.ExtensionValidationDiagnostic `json:"warnings,omitempty" jsonschema:"what packing dir or files warned about; missing when nothing"`
}

var _ = declareTool(customTool(toolSpec{
	name:   "rig_install",
	route:  "POST /rigs",
	effect: toolDestroys, // replace overwrites the installed version
	description: `Install, update or hot reload a rig (extension, plugin) in the open project. Pass one of dir, files, archive or package_id. ` +
		`While building a rig, install after each edit with replace and approve: the new version starts at once, and when it does not pack or load the call is refused with the errors, by file and line, and the previous version keeps running. Then try it with rig_call or proxied traffic, and read rig_logs. ` +
		`approve runs the code with every permission it declares, so use it only for code you wrote or have read. Without it, none of the rig's code runs until rig_approve, unless this exact package was already approved on the machine and has no saved data here; leave that approval to the user for a rig that is not yours. ` +
		`To update from the rig library, pass package_id and replace. Without replace, an installed package is refused with rig_already_installed. A replaced rig that was disabled stays disabled.`,
}, func(ctx context.Context, call *toolCall, input rigInstallInput) (rigInstallResult, error) {
	var none rigInstallResult
	if count := input.sources(); count+min(len(input.PackageID), 1) != 1 {
		return none, refuseTool("invalid_arguments", "pass exactly one of dir, files, archive and package_id")
	}
	request, err := call.request()
	if err != nil {
		return none, err
	}
	var packed *extensions.PackedExtension
	switch {
	case input.Dir != "":
		packed, err = packDir(ctx, input.Dir)
	case input.Files != nil:
		// The route packs files too, but does not return the warnings.
		packed, err = call.packFiles(ctx)
	}
	if err != nil {
		return none, call.refuseExtension(err)
	}
	if packed != nil {
		input.Archive = packed.Archive
	}
	if input.Archive != nil {
		request.body = input.Archive
		request.header.Set("Content-Type", "application/zip")
	}
	result, err := sendToolRequest[rigInstallResult](ctx, call, request)
	if err == nil && packed != nil && len(packed.Warnings) > 0 {
		result.Warnings = packed.Warnings
	}
	return result, err
}))

// packFiles packs the files input.
func (c *toolCall) packFiles(ctx context.Context) (*extensions.PackedExtension, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(c.arguments["files"], &raw); err != nil {
		return nil, err
	}
	files, err := decodePackageFilesMap(raw)
	if err != nil {
		return nil, refuseTool("bad_request", err.Error())
	}
	return extensions.PackFiles(ctx, files, APILevel)
}

var _ = declareTool(customTool(toolSpec{
	name:   "rig_validate",
	route:  "POST /rigs/validate",
	effect: toolReads,
	description: `Check a rig package without installing it: its manifest, that its Lua compiles, and which hooks and routes it exports. Pass one of dir, files or archive. ` +
		`A package with mistakes is a result with valid false and errors by file and line, not a refusal. ` +
		`Lua outside a function is evaluated without the marasi API, so calling marasi there is an error: call it inside hooks and handlers.`,
}, func(ctx context.Context, call *toolCall, input rigSourceInput) (domain.ExtensionValidationResult, error) {
	var none domain.ExtensionValidationResult
	if input.sources() != 1 {
		return none, refuseTool("invalid_arguments", "pass exactly one of dir, files and archive")
	}
	if input.Files != nil {
		return sendToolBody[domain.ExtensionValidationResult](ctx, call, map[string]json.RawMessage{"files": call.arguments["files"]})
	}
	archive := []byte(input.Archive)
	if input.Dir != "" {
		packed, err := packDir(ctx, input.Dir)
		if packErr, ok := errors.AsType[*extensions.PackError](err); ok {
			return domain.ExtensionValidationResult{Errors: packErr.Errors, Warnings: packErr.Warnings}, nil
		}
		if err != nil {
			return none, call.refuseExtension(err)
		}
		archive = packed.Archive
	}
	request, err := call.request()
	if err != nil {
		return none, err
	}
	request.body = archive
	request.header.Set("Content-Type", "application/zip")
	return sendToolRequest[domain.ExtensionValidationResult](ctx, call, request)
}))
