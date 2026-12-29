package service

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// extensionBinaryFile represents a non-UTF-8 or binary asset returned by
// GET /rigs/{id}/files. SizeBytes is always serialized (including 0).
type extensionBinaryFile struct {
	Encoding  string `json:"encoding"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	Content   string `json:"content"`
}

// extensionBinaryFileInput decodes a base64 binary entry in JSON {"files": {...}}
// payloads where mime_type and size_bytes are optional.
type extensionBinaryFileInput struct {
	Encoding  string `json:"encoding"`
	MimeType  string `json:"mime_type,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Content   string `json:"content"`
}

// extensionFilesResponse is the response of GET /rigs/{id}/files.
type extensionFilesResponse struct {
	ID             uuid.UUID              `json:"id"`
	PackageID      string                 `json:"package_id,omitempty"`
	Status         domain.ExtensionStatus `json:"status"`
	Digest         string                 `json:"digest,omitempty"`
	ExtensionToken string                 `json:"rig_token,omitempty"`
	Files          map[string]packageFile `json:"files"`
	ReadOnlyFiles  []string               `json:"readonly_files"`
}

var _ = declareTool(routeTool[rigReadInput, extensionFilesResponse](toolSpec{
	name:   "rig_files",
	route:  "GET /rigs/{id}/files",
	effect: toolReads,
	description: `Read the source code of an installed rig: every file of its package by path, such as manifest.json, hooks.lua and routes.lua. It works before approval, so use it to review a rig before rig_approve. ` +
		`Text files are strings, and binaries are objects with base64 content. To change a rig, edit these files and pass all of them to rig_install as files with replace; index.json is generated again.`,
}))

type rigArchiveDownloadInput struct {
	rigReadInput
	saveToInput
}

var _ = declareTool(downloadTool[rigArchiveDownloadInput](toolSpec{
	name:  "rig_archive_download",
	route: "GET /rigs/{id}/archive",
	description: `Export an installed rig as a .marasi-rig package archive, to share it or install it elsewhere. It holds the rig's code and assets, never its documents, settings or secrets. ` +
		`Returns the archive in base64, or with save_to writes it to a path on the instance machine.`,
}, "rig.marasi-rig"))

func addExtensionSourceAndArchiveRoutes(mux routeMux, projects *ProjectLifecycle, proxy *marasi.Proxy) {
	mux.HandleFunc("GET /rigs/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		ext, storedFiles, ok := readInstalledRigSnapshot(w, r, projects, proxy)
		if !ok {
			return
		}

		files := make(map[string]packageFile, len(storedFiles)+4)
		if ext.ManifestJSON != nil {
			files["manifest.json"] = *ext.ManifestJSON
		}
		if ext.IndexJSON != nil {
			files["index.json"] = *ext.IndexJSON
		}
		if ext.HooksLua != nil {
			files["hooks.lua"] = *ext.HooksLua
		}
		if ext.RoutesLua != nil {
			files["routes.lua"] = *ext.RoutesLua
		}
		for _, file := range storedFiles {
			if shouldReturnPackageFileAsText(file) {
				files[file.Path] = string(file.Content)
				continue
			}
			files[file.Path] = extensionBinaryFile{
				Encoding:  "base64",
				MimeType:  resolvedAssetMimeType(file),
				SizeBytes: int64(len(file.Content)),
				Content:   base64.StdEncoding.EncodeToString(file.Content),
			}
		}

		st := resolveExtensionState(projects, proxy, ext)
		var packageID string
		if st.Manifest != nil {
			packageID = st.Manifest.ID
		} else if ext.PackageID != nil {
			packageID = *ext.PackageID
		}
		var token string
		if st.Status == domain.ExtensionStatusEnabled {
			token = st.ExtensionToken
		}
		writeJSON(w, r, http.StatusOK, extensionFilesResponse{
			ID:             ext.ID,
			PackageID:      packageID,
			Status:         st.Status,
			Digest:         st.Digest,
			ExtensionToken: token,
			Files:          files,
			ReadOnlyFiles:  []string{"index.json"},
		})
	})

	mux.HandleFunc("GET /rigs/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		ext, storedFiles, ok := readInstalledRigSnapshot(w, r, projects, proxy)
		if !ok {
			return
		}
		packageFiles, err := domain.StoredExtensionPackageFiles(ext, storedFiles)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		archive, err := domain.BuildExtensionArchive(packageFiles)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}

		filename := rigArchiveFilename(ext)
		disposition := mime.FormatMediaType("attachment", map[string]string{
			"filename": filename,
		})
		if disposition == "" {
			disposition = `attachment; filename="rig.marasi-rig"`
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archive)
	})
}

// readInstalledRigSnapshot atomically reads an installed rig row and all its
// rig_files in one repository snapshot transaction, refusing missing or removed rigs.
func readInstalledRigSnapshot(w http.ResponseWriter, r *http.Request, projects *ProjectLifecycle, proxy *marasi.Proxy) (*domain.Extension, []domain.ExtensionFile, bool) {
	id, ok := parsePathID(w, r, "id")
	if !ok {
		return nil, nil, false
	}
	if projects == nil && !checkRequestExtensionToken(nil, proxy, id, w, r) {
		return nil, nil, false
	}
	if proxy == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, nil, false
	}
	repo, err := proxy.GetExtensionRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return nil, nil, false
	}
	ext, storedFiles, err := repo.GetExtensionSnapshot(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, nil, false
	}
	if err != nil {
		writeExtensionError(w, r, err)
		return nil, nil, false
	}
	if ext.State == domain.ExtensionStateRemoved {
		writeExtensionError(w, r, errExtensionRemoved)
		return nil, nil, false
	}
	return ext, storedFiles, true
}

func shouldReturnPackageFileAsText(file domain.ExtensionFile) bool {
	if bytes.IndexByte(file.Content, 0) >= 0 || !utf8.Valid(file.Content) {
		return false
	}
	if file.Kind == domain.ExtensionFileKindLib {
		return true
	}
	return isTextAssetPathOrMime(file.Path, resolvedAssetMimeType(file))
}

func resolvedAssetMimeType(file domain.ExtensionFile) string {
	if file.MimeType != "" {
		return file.MimeType
	}
	if guessed := mime.TypeByExtension(path.Ext(file.Path)); guessed != "" {
		return guessed
	}
	if len(file.Content) > 0 {
		return http.DetectContentType(file.Content)
	}
	return "application/octet-stream"
}

func isTextAssetPathOrMime(filePath, mimeType string) bool {
	ext := strings.ToLower(path.Ext(filePath))
	switch ext {
	case ".html", ".htm", ".css", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx",
		".json", ".svg", ".xml", ".txt", ".md", ".lua", ".yaml", ".yml", ".toml", ".csv", ".map":
		return true
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".bmp", ".avif",
		".woff", ".woff2", ".ttf", ".otf", ".eot",
		".pdf", ".zip", ".gz", ".wasm", ".bin", ".mp3", ".mp4", ".wav", ".ogg", ".webm":
		return false
	}
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(mimeType))
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json", "application/javascript", "application/ecmascript",
		"application/x-javascript", "application/xml", "application/xhtml+xml",
		"image/svg+xml":
		return true
	default:
		return false
	}
}

func rigArchiveFilename(ext *domain.Extension) string {
	base := "rig"
	if ext != nil {
		if ext.PackageID != nil && *ext.PackageID != "" {
			base = strings.ReplaceAll(*ext.PackageID, "/", "-")
		} else if ext.Name != "" {
			base = ext.Name
		} else if ext.ID != uuid.Nil {
			base = ext.ID.String()
		}
	}
	clean := sanitizeAssetFilename(base)
	if clean == "" || clean == "asset" {
		clean = "rig"
	}
	return clean + ".marasi-rig"
}
