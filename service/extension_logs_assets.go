package service

import (
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

type extensionPackageLogItem struct {
	Time   time.Time                     `json:"time"`
	Level  extensions.ExtensionLogLevel  `json:"level"`
	Source extensions.ExtensionLogSource `json:"source"`
	Text   string                        `json:"text"`
}

type extensionPackageLogs struct {
	Items []extensionPackageLogItem `json:"items"`
}

var _ = declareTool(routeTool[rigReadInput, extensionPackageLogs](toolSpec{
	name:   "rig_logs",
	route:  "GET /rigs/{id}/logs",
	effect: toolReads,
	description: `Read a rig's log, oldest first: what its Lua printed, and the errors its hooks and routes raised. Read it after rig_call or proxied traffic, because a Lua error in a hook appears only here while the traffic goes on. ` +
		`Only the last 500 entries are kept, in memory.`,
}))

type rigAssetDownloadInput struct {
	rigReadInput
	Path string `json:"path" jsonschema:"path of the asset below assets/, such as index.html or img/logo.png"`
	saveToInput
}

var _ = declareTool(downloadTool[rigAssetDownloadInput](toolSpec{
	name:  "rig_asset_download",
	route: "GET /rigs/{id}/assets/{path...}",
	description: `Download one asset of an enabled rig, such as a page or image of its interface. ` +
		`Returns the file in base64, or with save_to writes it to a path on the instance machine. For all files at once, or for a rig that is not enabled, use rig_files.`,
}, "asset"))

func addExtensionLogRoutes(mux routeMux, projects *ProjectLifecycle, proxy *marasi.Proxy) {
	mux.HandleFunc("GET /rigs/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if projects == nil && !checkRequestExtensionToken(nil, proxy, id, w, r) {
			return
		}
		if proxy == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if rt := findExtensionRuntime(proxy, id); rt != nil {
			writeJSON(w, r, http.StatusOK, extensionPackageLogsFromRuntime(rt))
			return
		}
		// If the runtime is absent (for example a dormant removed installation),
		// check the repository so nonexistent UUIDs still return 404.
		if repo, err := proxy.GetExtensionRepo(); err == nil {
			_, err := repo.GetExtensionByUUID(id)
			if errors.Is(err, sql.ErrNoRows) {
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
				return
			}
			if err != nil {
				writeExtensionError(w, r, err)
				return
			}
			writeJSON(w, r, http.StatusOK, extensionPackageLogs{Items: []extensionPackageLogItem{}})
			return
		}
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
	})
}

func addExtensionAssetRoutes(mux routeMux, projects *ProjectLifecycle, proxy *marasi.Proxy) {
	mux.HandleFunc("GET /rigs/{id}/assets/{path...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if projects == nil && !checkRequestExtensionToken(nil, proxy, id, w, r) {
			return
		}
		assetPath := r.PathValue("path")
		if !validAssetSubpath(assetPath) {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}

		status, exists, err := resolveExtensionStatusForFn(projects, proxy, id)
		if err != nil {
			writeExtensionError(w, r, err)
			return
		}
		if !exists {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if status != domain.ExtensionStatusEnabled {
			writeNonEnabledExtensionStatus(w, r, status)
			return
		}
		if proxy == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		repo, err := proxy.GetExtensionRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		file, err := repo.GetExtensionFile(id, "assets/"+assetPath)
		if errors.Is(err, sql.ErrNoRows) {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if file.Kind != domain.ExtensionFileKindAsset {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}

		contentType := file.MimeType
		if contentType == "" {
			contentType = mime.TypeByExtension(path.Ext(file.Path))
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		disposition := mime.FormatMediaType("attachment", map[string]string{
			"filename": sanitizeAssetFilename(path.Base(file.Path)),
		})
		if disposition == "" {
			disposition = "attachment"
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(file.Content)
	})
}

func extensionPackageLogsFromRuntime(runtime *extensions.Runtime) extensionPackageLogs {
	logs := runtime.LogSnapshot()
	items := make([]extensionPackageLogItem, 0, len(logs))
	for _, entry := range logs {
		items = append(items, extensionPackageLogItem{
			Time:   entry.Time,
			Level:  entry.Level,
			Source: entry.Source,
			Text:   entry.Text,
		})
	}
	return extensionPackageLogs{Items: items}
}

func validAssetSubpath(subpath string) bool {
	if subpath == "" {
		return false
	}
	return domain.ValidateExtensionPackagePath("assets/"+subpath) == nil
}

// invalidExtensionAssetPath reports whether a GET request targets
// /rigs/{id}/assets/... with an unclean or encoded traversal path that
// http.ServeMux would otherwise redirect (301) or normalize before reaching
// the admitted asset handler.
func invalidExtensionAssetPath(r *http.Request) bool {
	const prefix = "/rigs/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return false
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	idSeg, afterID, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || idSeg == "library" || idSeg == "trust" || idSeg == "contract" || idSeg == "validate" || !strings.HasPrefix(afterID, "assets/") {
		return false
	}
	subpath := strings.TrimPrefix(afterID, "assets/")
	if !validAssetSubpath(subpath) {
		return true
	}
	if raw := r.URL.RawPath; raw != "" {
		if strings.HasPrefix(raw, prefix) {
			rawRest := strings.TrimPrefix(raw, prefix)
			if _, rawAfterID, ok := strings.Cut(rawRest, "/"); ok && strings.HasPrefix(rawAfterID, "assets/") {
				rawSub := strings.TrimPrefix(rawAfterID, "assets/")
				lower := strings.ToLower(rawSub)
				if strings.Contains(rawSub, "//") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
					return true
				}
			}
		}
	}
	return false
}

func sanitizeAssetFilename(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := range len(name) {
		c := name[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' {
			continue
		}
		b.WriteByte(c)
	}
	if b.Len() == 0 {
		return "asset"
	}
	return b.String()
}
