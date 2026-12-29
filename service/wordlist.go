package service

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/wordlist"
)

type wordlistSummary struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type wordlistList struct {
	Items []wordlistSummary `json:"items"`
}

type wordlistPreview struct {
	Name  string   `json:"name"`
	Items []string `json:"items"`
}

var _ = declareTool(routeTool[noInput, wordlistList](toolSpec{
	name:   "wordlist_list",
	route:  "GET /wordlist",
	effect: toolReads,
	description: `List the wordlists Armory runs take payloads from, with each one's size in bytes. ` +
		`Wordlists belong to the instance machine, not to the project, and a run refers to them by these names.`,
}))

var _ = declareTool(pathOrContentTool[wordlistList](toolSpec{
	name:           "wordlist_add",
	route:          "POST /wordlist",
	effect:         toolDestroys, // path takes the file away from where it was
	noProjectToken: "changes only the machine's wordlists",
	description: `Add a wordlist of payloads for Armory runs, one payload per line, and return every wordlist. ` +
		`Pass either path or name and content. path moves the file: it is gone from where it was, so copy it first if the original must stay, and the wordlist takes its file name. ` +
		`An existing wordlist is never replaced; remove it first with wordlist_remove.`,
}))

// wordlistRemoveInput is the path of DELETE /wordlist/{name}.
type wordlistRemoveInput struct {
	Name string `json:"name" jsonschema:"name of the wordlist, from wordlist_list"`
}

var _ = declareTool(routeTool[wordlistRemoveInput, wordlistList](toolSpec{
	name:           "wordlist_remove",
	route:          "DELETE /wordlist/{name}",
	effect:         toolDestroys,
	noProjectToken: "changes only the machine's wordlists",
	description: `Delete a wordlist file from the instance machine for good, and return the wordlists that are left. ` +
		`Every project on the machine shares it, and an Armory run that names it fails when started.`,
}))

// wordlistPreviewInput is the path and query of GET /wordlist/{name}.
type wordlistPreviewInput struct {
	Name  string `json:"name" jsonschema:"name of the wordlist, from wordlist_list"`
	Limit int    `json:"limit,omitempty" jsonschema:"entries to return, 1 to 100; default 20"`
}

var _ = declareTool(routeTool[wordlistPreviewInput, wordlistPreview](toolSpec{
	name:   "wordlist_preview",
	route:  "GET /wordlist/{name}",
	effect: toolReads,
	description: `Read the first entries of a wordlist, to check that it holds the payloads you expect before an Armory run uses it. ` +
		`It cannot read past the first 100.`,
}))

func addWordlistRoutes(mux *http.ServeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /wordlist", func(w http.ResponseWriter, r *http.Request) {
		query, ok := parseWordlistQuery(r)
		if !ok || len(query) != 0 {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
			return
		}
		provider, ok := wordlistProvider(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		response, err := listWordlists(provider)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /wordlist", func(w http.ResponseWriter, r *http.Request) {
		path, name, ok := parseAddRequest(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
			return
		}
		provider, ok := wordlistProvider(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		var err error
		if name != "" {
			err = provider.Upload(name, r.Body)
		} else {
			err = provider.Add(path)
		}
		if err != nil {
			switch {
			case errors.Is(err, wordlist.ErrAlreadyExists):
				writeErrorCode(w, r, http.StatusConflict, "wordlist_already_exists")
			case errors.Is(err, wordlist.ErrInvalidSource):
				writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
			case errors.Is(err, os.ErrNotExist):
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
			default:
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			}
			return
		}
		response, err := listWordlists(provider)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("wordlist.added", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /wordlist/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		query, ok := parseWordlistQuery(r)
		if !ok || len(query) != 0 || !wordlist.ValidName(name) {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
			return
		}
		if !emptyRequestBody(r) {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
			return
		}
		provider, ok := wordlistProvider(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := provider.Remove(name); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
			} else {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			}
			return
		}
		response, err := listWordlists(provider)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		events.publish("wordlist.removed", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("GET /wordlist/", func(w http.ResponseWriter, r *http.Request) {
		writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
	})

	mux.HandleFunc("GET /wordlist/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		limit, ok := parseWordlistPreviewRequest(r, name)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_wordlist_request")
			return
		}
		provider, ok := wordlistProvider(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		iterator, err := provider.Open(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
				return
			}
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		items := make([]string, 0, limit)
		for len(items) < limit && iterator.Scan() {
			items = append(items, iterator.Text())
		}
		scanErr := iterator.Err()
		closeErr := iterator.Close()
		if scanErr != nil || closeErr != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, wordlistPreview{Name: name, Items: items})
	})
}

func listWordlists(provider wordlist.Provider) (wordlistList, error) {
	infos, err := provider.List()
	if err != nil {
		return wordlistList{}, err
	}
	items := make([]wordlistSummary, 0, len(infos))
	for _, info := range infos {
		items = append(items, wordlistSummary{Name: info.Name, Size: info.Size})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return wordlistList{Items: items}, nil
}

// parseAddRequest reads a wordlist or report template add: a JSON path on
// this machine to move, or a name in the query with the file's contents as
// the raw body. Exactly one of path and name is set when ok. The upload
// serves a client on another machine, whose paths mean nothing here
// (docs/adr/2026-10-24-the-control-listener-network-address-is-guarded-by-a-token-alone.md).
func parseAddRequest(r *http.Request) (path, name string, ok bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", "", false
	}
	if len(query) != 0 {
		values, ok := query["name"]
		if !ok || len(query) != 1 || len(values) != 1 || values[0] == "" {
			return "", "", false
		}
		return "", values[0], true
	}
	var request struct {
		Path string `json:"path"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &request) || request.Path == "" {
		return "", "", false
	}
	return request.Path, "", true
}

// pathOrContent is the input of a tool whose route reads its request with
// parseAddRequest.
type pathOrContent struct {
	Path    string `json:"path,omitempty" jsonschema:"absolute path of a file on the instance machine, which is moved, not copied; leave out name and content"`
	Name    string `json:"name,omitempty" in:"query" jsonschema:"file name to store content under, with no folder; needs content"`
	Content []byte `json:"content,omitempty" in:"tool" jsonschema:"the file's bytes in base64, never plain text; needs name"`
}

// pathOrContentTool returns a tool that adds a file through a route that
// reads its request with parseAddRequest: a path in a JSON body, or a name in
// the query with the contents as the raw body. Out is the type the route
// answers with.
func pathOrContentTool[Out any](spec toolSpec) *mcpTool {
	return customTool(spec, func(ctx context.Context, call *toolCall, in pathOrContent) (Out, error) {
		var output Out
		_, hasPath := call.arguments["path"]
		_, hasName := call.arguments["name"]
		hasContent := in.Content != nil // an empty file is content, null is not
		if hasPath == hasName || hasName != hasContent {
			return output, refuseTool("invalid_arguments", "pass either path, or both name and content")
		}
		request, err := call.request()
		if err != nil {
			return output, err
		}
		if hasContent {
			request.body = in.Content
			request.header.Set("Content-Type", "application/octet-stream")
		}
		response, err := call.send(ctx, request)
		if err != nil {
			return output, err
		}
		err = json.Unmarshal(response.body.Bytes(), &output)
		return output, err
	})
}

func wordlistProvider(proxy *marasi.Proxy) (wordlist.Provider, bool) {
	if proxy == nil {
		return nil, false
	}
	provider, err := proxy.GetWordlistManager()
	return provider, err == nil
}

func parseWordlistPreviewRequest(r *http.Request, name string) (int, bool) {
	if !wordlist.ValidName(name) {
		return 0, false
	}
	query, ok := parseWordlistQuery(r)
	if !ok {
		return 0, false
	}
	if len(query) == 0 {
		return 20, true
	}
	values, ok := query["limit"]
	if !ok || len(query) != 1 || len(values) != 1 || values[0] == "" {
		return 0, false
	}
	limit, err := strconv.Atoi(values[0])
	if err != nil || limit < 1 || limit > 100 {
		return 0, false
	}
	return limit, true
}

func parseWordlistQuery(r *http.Request) (url.Values, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	return query, err == nil
}

func invalidWordlistPath(path string) bool {
	if !strings.HasPrefix(path, "/wordlist/") {
		return false
	}
	return !wordlist.ValidName(strings.TrimPrefix(path, "/wordlist/"))
}
