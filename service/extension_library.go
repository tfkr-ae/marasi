package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"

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

var errInvalidExtensionLibraryRequest = errors.New("invalid extension library request")

// addExtensionLibraryRoutes registers the machine-local Extension library and
// write-only Extension secrets routes on the unadmitted mux.
func addExtensionLibraryRoutes(mux *http.ServeMux, storeHandle *localStoreHandle) {
	mux.HandleFunc("GET /extensions/library", func(w http.ResponseWriter, r *http.Request) {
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		if items == nil {
			items = []localstore.LibraryPackage{}
		}
		writeJSON(w, r, http.StatusOK, extensionLibraryListResponse{Items: items})
	})

	mux.HandleFunc("POST /extensions/library", func(w http.ResponseWriter, r *http.Request) {
		store, ok := resolveLocalStore(w, r, storeHandle)
		if !ok {
			return
		}
		archiveBytes, err := readExtensionArchiveUpload(w, r)
		if err != nil {
			writeExtensionLibraryError(w, r, err)
			return
		}
		pkg, err := store.InstallLibraryPackageForAPILevel(r.Context(), archiveBytes, APILevel)
		if err != nil {
			writeExtensionLibraryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, pkg)
	})

	mux.HandleFunc("GET /extensions/library/{author}/{slug}", func(w http.ResponseWriter, r *http.Request) {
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, pkg)
	})

	mux.HandleFunc("DELETE /extensions/library/{author}/{slug}", func(w http.ResponseWriter, r *http.Request) {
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionLibraryDeletedResponse{PackageID: packageID})
	})

	mux.HandleFunc("POST /extensions/library/{author}/{slug}/auto-include", func(w http.ResponseWriter, r *http.Request) {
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, pkg)
	})

	mux.HandleFunc("GET /extensions/library/{author}/{slug}/secrets", func(w http.ResponseWriter, r *http.Request) {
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		if items == nil {
			items = []localstore.ExtensionSecretMetadata{}
		}
		writeJSON(w, r, http.StatusOK, extensionSecretListResponse{Items: items})
	})

	mux.HandleFunc("PUT /extensions/library/{author}/{slug}/secrets/{key}", func(w http.ResponseWriter, r *http.Request) {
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
			writeExtensionLibraryError(w, r, err)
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, meta)
	})

	mux.HandleFunc("DELETE /extensions/library/{author}/{slug}/secrets/{key}", func(w http.ResponseWriter, r *http.Request) {
		packageID, ok := parseLibraryPackageIDPath(w, r)
		if !ok {
			return
		}
		key := r.PathValue("key")
		if err := domain.ValidateSecretKey(key); err != nil {
			writeExtensionLibraryError(w, r, err)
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
			writeExtensionLibraryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, extensionSecretDeletedResponse{
			PackageID: packageID,
			Key:       key,
		})
	})
}

func resolveLocalStore(w http.ResponseWriter, r *http.Request, handle *localStoreHandle) (*localstore.Store, bool) {
	store, err := handle.get(r.Context())
	if err != nil {
		writeExtensionLibraryError(w, r, err)
		return nil, false
	}
	return store, true
}

func resolveExistingLocalStore(w http.ResponseWriter, r *http.Request, handle *localStoreHandle) (*localstore.Store, bool) {
	store, err := handle.getIfExists(r.Context())
	if err != nil {
		writeExtensionLibraryError(w, r, err)
		return nil, false
	}
	return store, true
}

func parseLibraryPackageIDPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	packageID, err := domain.FormatPackageID(r.PathValue("author"), r.PathValue("slug"))
	if err != nil {
		writeExtensionLibraryError(w, r, err)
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
		var req struct {
			Path string `json:"path"`
		}
		if err := decodeStrictBoundedJSON(w, r, extensionLibraryJSONMaxBytes, &req); err != nil || req.Path == "" || !filepath.IsAbs(req.Path) {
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
		return readBoundedArchiveReader(f, domain.MaxExtensionArchiveUploadBytes)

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

func writeExtensionLibraryError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errLocalStoreUnavailable):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, errInvalidExtensionLibraryRequest):
		writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
	case errors.Is(err, domain.ErrInvalidPackageID):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_package_id", err.Error())
	case errors.Is(err, domain.ErrInvalidSecretKey):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_secret_key", err.Error())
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
	case errors.Is(err, localstore.ErrInvalidSecretValue):
		writeRefusal(w, r, http.StatusBadRequest, "invalid_secret_value", err.Error())
	case errors.Is(err, localstore.ErrNotFound), errors.Is(err, os.ErrNotExist):
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	default:
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
	}
}
