package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

// maxPackageFilesJSONBytes bounds a JSON {"files": {...}} request body,
// allowing for 4/3 base64 expansion of binary assets plus JSON framing slack.
const maxPackageFilesJSONBytes = ((domain.MaxExtensionArchiveTotalBytes * 4) / 3) + (2 << 20)

type extensionContractResponse struct {
	APILevel       int                              `json:"api_level"`
	Permissions    []domain.ExtensionPermissionInfo `json:"permissions"`
	ActionTargets  []domain.ExtensionActionTarget   `json:"action_targets"`
	SettingTypes   []domain.ExtensionSettingType    `json:"setting_types"`
	Hooks          []domain.ExtensionHook           `json:"hooks"`
	ManifestSchema map[string]any                   `json:"manifest_schema"`
	IndexSchema    map[string]any                   `json:"index_schema"`
	// ActionInputSchema is what a client sends to an action's Extension route, and
	// ActionResultSchema the parts of its return value a client reads.
	ActionInputSchema  map[string]any           `json:"action_input_schema"`
	ActionResultSchema map[string]any           `json:"action_result_schema"`
	ReservedEvents     []reservedExtensionEvent `json:"reserved_events"`
	LuaAPI             extensions.APIReference  `json:"lua_api"`
}

// reservedExtensionEvent describes an Extension event name with a fixed payload.
type reservedExtensionEvent struct {
	Name          string         `json:"name"`
	PayloadSchema map[string]any `json:"payload_schema"`
}

type extensionValidateJSONRequest struct {
	Files map[string]json.RawMessage `json:"files"`
}

var _ = declareTool(routeTool[noInput, extensionContractResponse](toolSpec{
	name:   "rig_contract",
	route:  "GET /rigs/contract",
	effect: toolReads,
	description: `Read the whole contract for building rigs: the permissions, the JSON Schemas of manifest.json, index.json and of an action's input and result, the hooks, setting types and reserved events, and the full Lua API. ` +
		`It is very large, most of it lua_api. For Lua functions use rig_api, and take only the parts you need from this result.`,
}))

type rigAPIInput struct {
	Name string `json:"name,omitempty" in:"tool" jsonschema:"hooks, actions, events, or one hook, event, global, library, function, type or method, such as marasi.strings, marasi.strings:upper, req or traffic:set_metadata; leave out to list the names"`
}

// rigAPIResult holds Names when no name was asked for, and otherwise Entry.
type rigAPIResult struct {
	Names *rigAPINames        `json:"names,omitempty" jsonschema:"every name, when none was asked for"`
	Entry *extensions.APIItem `json:"entry,omitempty" jsonschema:"what was asked for"`
}

// rigAPINames holds the names in an extensions.APIReference.
type rigAPINames struct {
	Hooks     []string            `json:"hooks"`
	Actions   []string            `json:"actions" jsonschema:"shapes of an action's input and result; read them all with the name actions"`
	Events    []string            `json:"events"`
	Globals   []string            `json:"globals"`
	Libraries map[string][]string `json:"libraries" jsonschema:"functions by library; name one as library:function"`
	Types     map[string][]string `json:"types" jsonschema:"methods by type; name one as type:method"`
	Standard  map[string][]string `json:"standard" jsonschema:"what is left of the Lua standard library, which has no entries of its own; base holds the globals"`
}

var _ = declareTool(customTool(toolSpec{
	name:   "rig_api",
	route:  "GET /rigs/contract",
	effect: toolReads,
	description: `Look up the Lua API for rigs: a hook, library, function, type or method, with its signature, summary, the permission it needs and whether it works in hooks or routes. Without name, list all names. ` +
		`Call functions and methods with a colon, as in marasi.strings:upper(s) and request:method(). There is no string library: use marasi.strings and marasi.regex.`,
}, func(_ context.Context, _ *toolCall, input rigAPIInput) (rigAPIResult, error) {
	reference := extensions.Reference()
	if input.Name == "" {
		return rigAPIResult{Names: newRigAPINames(reference)}, nil
	}
	item, ok := reference.Find(input.Name)
	if !ok {
		return rigAPIResult{}, refuseTool("not_found", fmt.Sprintf("no Lua API entry named %q; call rig_api without name to list the names", input.Name))
	}
	return rigAPIResult{Entry: &item}, nil
}))

func newRigAPINames(reference extensions.APIReference) *rigAPINames {
	names := func(entries []extensions.Entry) []string {
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name
		}
		return names
	}
	libraries := func(libraries []extensions.Library) map[string][]string {
		byName := make(map[string][]string, len(libraries))
		for _, library := range libraries {
			byName[library.Name] = names(library.Functions)
		}
		return byName
	}
	types := make(map[string][]string, len(reference.Types))
	for _, typ := range reference.Types {
		types[typ.Name] = names(typ.Methods)
	}
	return &rigAPINames{
		Hooks:     names(reference.Hooks),
		Actions:   names(reference.Actions),
		Events:    names(reference.Events),
		Globals:   names(reference.Globals),
		Libraries: libraries(reference.Libraries),
		Types:     types,
		Standard:  libraries(reference.Standard),
	}
}

// addExtensionAuthoringRoutes registers the unadmitted authoring and discovery
// routes GET /rigs/contract and POST /rigs/validate.
func addExtensionAuthoringRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /rigs/contract", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, r, http.StatusOK, extensionContractResponse{
			APILevel:           APILevel,
			Permissions:        domain.ExtensionPermissionCatalog(),
			ActionTargets:      domain.ExtensionActionTargets(),
			SettingTypes:       domain.ExtensionSettingTypes(),
			Hooks:              domain.CanonicalExtensionHooks(),
			ManifestSchema:     domain.ExtensionManifestSchema(),
			IndexSchema:        domain.ExtensionIndexSchema(),
			ActionInputSchema:  domain.ExtensionActionInputSchema(),
			ActionResultSchema: domain.ExtensionActionResultSchema(),
			ReservedEvents: []reservedExtensionEvent{
				{Name: domain.ExtensionEventNotify, PayloadSchema: domain.ExtensionNotifySchema()},
				{Name: domain.ExtensionEventBadge, PayloadSchema: domain.ExtensionBadgeSchema()},
			},
			LuaAPI: extensions.Reference(),
		})
	})

	mux.HandleFunc("POST /rigs/validate", func(w http.ResponseWriter, r *http.Request) {
		files, archiveErr, envelopeErr := parseValidatePackageInput(w, r)
		if envelopeErr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(envelopeErr, &maxErr) || errors.Is(envelopeErr, domain.ErrExtensionArchiveTooLarge) {
				writeRefusal(w, r, http.StatusRequestEntityTooLarge, "archive_too_large", envelopeErr.Error())
				return
			}
			writeRefusal(w, r, http.StatusBadRequest, "bad_request", envelopeErr.Error())
			return
		}
		if archiveErr != nil {
			code := "invalid_rig_archive"
			if errors.Is(archiveErr, domain.ErrExtensionArchiveTooLarge) {
				code = "archive_too_large"
			}
			writeJSON(w, r, http.StatusOK, domain.ExtensionValidationResult{
				Valid: false,
				Errors: []domain.ExtensionValidationDiagnostic{{
					File:    "",
					Code:    code,
					Message: archiveErr.Error(),
				}},
				Warnings: []domain.ExtensionValidationDiagnostic{},
			})
			return
		}

		result := extensions.ValidateExtensionPackage(r.Context(), files, APILevel)
		writeJSON(w, r, http.StatusOK, result)
	})
}

// parseValidatePackageInput parses either a JSON {"files": {...}} map or a
// .marasi-ext zip upload (raw or multipart). Malformed HTTP/JSON upload
// envelopes are returned in envelopeErr (400); valid uploads whose zip contents
// fail archive extraction are returned in archiveErr (reported as 200 valid=false).
func parseValidatePackageInput(w http.ResponseWriter, r *http.Request) (files map[string][]byte, archiveErr error, envelopeErr error) {
	if r.Body == nil {
		return nil, nil, errors.New("empty request body")
	}

	mediaType := ""
	if ct := r.Header.Get("Content-Type"); ct != "" {
		parsed, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid Content-Type header: %v", err)
		}
		mediaType = parsed
	}

	switch mediaType {
	case "application/json":
		files, err := decodeValidateFilesJSON(w, r.Body)
		if err != nil {
			return nil, nil, err
		}
		return files, nil, nil

	case "multipart/form-data":
		r.Body = http.MaxBytesReader(w, r.Body, domain.MaxExtensionArchiveUploadBytes+extensionMultipartEnvelopeSlack)
		mr, err := r.MultipartReader()
		if err != nil {
			return nil, nil, fmt.Errorf("invalid multipart upload: %v", err)
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					return nil, nil, fmt.Errorf("%w: upload exceeds maximum size", domain.ErrExtensionArchiveTooLarge)
				}
				return nil, nil, fmt.Errorf("invalid multipart upload: %v", err)
			}
			name := part.FormName()
			if name != "file" && name != "package" && part.FileName() == "" {
				_ = part.Close()
				continue
			}
			raw, readErr := readBoundedArchiveReader(part, domain.MaxExtensionArchiveUploadBytes)
			_ = part.Close()
			if readErr != nil {
				return nil, nil, readErr
			}
			if len(raw) == 0 {
				return nil, nil, errors.New("empty package file in multipart upload")
			}
			extracted, err := domain.ExtractExtensionArchiveFiles(raw)
			if err != nil {
				return nil, err, nil
			}
			return extracted, nil, nil
		}
		return nil, nil, errors.New("multipart upload missing package file")

	case "":
		raw, err := readBoundedArchiveReader(r.Body, maxPackageFilesJSONBytes)
		if err != nil {
			return nil, nil, err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, nil, errors.New("empty request body")
		}
		if trimmed := bytes.TrimSpace(raw); trimmed[0] == '{' {
			files, err := decodeValidateFilesJSON(w, bytes.NewReader(raw))
			if err != nil {
				return nil, nil, err
			}
			return files, nil, nil
		}
		if int64(len(raw)) > domain.MaxExtensionArchiveUploadBytes {
			return nil, nil, fmt.Errorf("%w: archive upload exceeds %d bytes", domain.ErrExtensionArchiveTooLarge, domain.MaxExtensionArchiveUploadBytes)
		}
		extracted, err := domain.ExtractExtensionArchiveFiles(raw)
		if err != nil {
			return nil, err, nil
		}
		return extracted, nil, nil

	default:
		raw, err := readBoundedArchiveReader(r.Body, domain.MaxExtensionArchiveUploadBytes)
		if err != nil {
			return nil, nil, err
		}
		if len(raw) == 0 {
			return nil, nil, errors.New("empty request body")
		}
		extracted, err := domain.ExtractExtensionArchiveFiles(raw)
		if err != nil {
			return nil, err, nil
		}
		return extracted, nil, nil
	}
}

func decodeValidateFilesJSON(w http.ResponseWriter, body io.Reader) (map[string][]byte, error) {
	limited := http.MaxBytesReader(w, io.NopCloser(body), maxPackageFilesJSONBytes)
	var req extensionValidateJSONRequest
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("decoding JSON validation request: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON validation request")
	}
	if req.Files == nil {
		return nil, errors.New("missing \"files\" object in validation request")
	}
	return decodePackageFilesMap(req.Files)
}

// decodePackageFilesMap decodes a JSON {"files": {...}} map where each value is
// either a UTF-8 string or a base64 binary entry {encoding: "base64", content}.
func decodePackageFilesMap(raw map[string]json.RawMessage) (map[string][]byte, error) {
	files := make(map[string][]byte, len(raw))
	for _, filePath := range slices.Sorted(maps.Keys(raw)) {
		val := raw[filePath]
		trimmed := bytes.TrimSpace(val)
		if len(trimmed) == 0 {
			return nil, fmt.Errorf("empty value for file %q", filePath)
		}
		switch trimmed[0] {
		case '"':
			var text string
			if err := json.Unmarshal(trimmed, &text); err != nil {
				return nil, fmt.Errorf("decoding text file %q: %w", filePath, err)
			}
			files[filePath] = []byte(text)
		case '{':
			var bin extensionBinaryFileInput
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&bin); err != nil {
				return nil, fmt.Errorf("decoding binary file %q: %w", filePath, err)
			}
			if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("trailing data in binary file %q", filePath)
			}
			if bin.Encoding != "base64" {
				return nil, fmt.Errorf("unsupported encoding %q for file %q", bin.Encoding, filePath)
			}
			decoded, err := base64.StdEncoding.DecodeString(bin.Content)
			if err != nil {
				return nil, fmt.Errorf("decoding base64 content for file %q: %w", filePath, err)
			}
			files[filePath] = decoded
		default:
			return nil, fmt.Errorf("file %q must be a string or base64 object", filePath)
		}
	}
	return files, nil
}
