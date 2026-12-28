package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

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
	Files map[string]string `json:"files"`
}

// addExtensionAuthoringRoutes registers the unadmitted authoring and discovery
// routes GET /extensions/contract and POST /extensions/validate.
func addExtensionAuthoringRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /extensions/contract", func(w http.ResponseWriter, r *http.Request) {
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
			},
			LuaAPI: extensions.Reference(),
		})
	})

	mux.HandleFunc("POST /extensions/validate", func(w http.ResponseWriter, r *http.Request) {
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
			code := "invalid_extension_archive"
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
		raw, err := readBoundedArchiveReader(r.Body, domain.MaxExtensionArchiveUploadBytes)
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
	limited := http.MaxBytesReader(w, io.NopCloser(body), domain.MaxExtensionArchiveUploadBytes)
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
	files := make(map[string][]byte, len(req.Files))
	for path, content := range req.Files {
		files[path] = []byte(content)
	}
	return files, nil
}
