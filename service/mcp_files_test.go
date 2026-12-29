package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type probeDownloadInput struct {
	ID string `json:"id" jsonschema:"probe id"`
	saveToInput
}

func probeDownload() *mcpTool {
	return downloadTool[probeDownloadInput](toolSpec{name: "probe_download", route: "GET /probe/{id}", description: "Download."}, "probe.bin")
}

// checkFolder checks that dir holds only the files want names.
func checkFolder(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("\nwanted:\n%q in the folder\ngot:\n%q", want, got)
	}
}

func TestMCPDownloads(t *testing.T) {
	t.Parallel()

	client := connectMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("id") {
		case "named":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Disposition", `attachment; filename*=utf-8''sh%C3%B6t.png`)
			_, _ = io.WriteString(w, "PNG\x00\xff")
		case "empty":
			w.WriteHeader(http.StatusOK)
		case "short":
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "half")
		case "panic":
			_, _ = io.WriteString(w, "half")
			panic("probe")
		default:
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
		}
	}, probeDownload())

	t.Run("should return the content with the route's filename and type", func(t *testing.T) {
		got := client.call(t, "probe_download", map[string]any{"id": "named"})
		if want := `{"filename":"shöt.png","encoding":"base64","mime_type":"image/png","size_bytes":5,"content":"UE5HAP8="}`; !sameJSON(t, got, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should return empty content, and default the filename and type", func(t *testing.T) {
		got := client.call(t, "probe_download", map[string]any{"id": "empty"})
		if want := `{"filename":"probe.bin","encoding":"base64","mime_type":"application/octet-stream","size_bytes":0,"content":""}`; !sameJSON(t, got, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should save to a path instead", func(t *testing.T) {
		dir := t.TempDir()
		for id, contents := range map[string]string{"named": "PNG\x00\xff", "empty": ""} {
			path := filepath.Join(dir, id)
			got := mcpCall[fileContent](t, client, "probe_download", map[string]any{"id": id, "save_to": path})
			if got.Path != path || got.SizeBytes != int64(len(contents)) || got.Content != nil || got.Encoding != "" {
				t.Fatalf("\nwanted:\n%s and %d bytes, with no content\ngot:\n%+v", path, len(contents), got)
			}
			if saved, err := os.ReadFile(path); err != nil || string(saved) != contents {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q %v", contents, saved, err)
			}
		}
		checkFolder(t, dir, "empty", "named")
	})

	t.Run("should refuse a path it cannot use", func(t *testing.T) {
		dir := t.TempDir()
		taken := filepath.Join(dir, "taken")
		if err := os.WriteFile(taken, []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		client.refuse(t, "probe_download", map[string]any{"id": "named", "save_to": taken}, "path_already_exists")
		client.refuse(t, "probe_download", map[string]any{"id": "named", "save_to": dir}, "path_already_exists")
		for _, path := range []string{"shot.png", "~/shot.png", filepath.Join(dir, "missing", "shot.png"), filepath.Join(taken, "shot.png")} {
			client.refuse(t, "probe_download", map[string]any{"id": "named", "save_to": path}, "invalid_arguments")
		}
		if kept, err := os.ReadFile(taken); err != nil || string(kept) != "mine" {
			t.Fatalf("\nwanted:\nthe existing file kept\ngot:\n%q %v", kept, err)
		}
		checkFolder(t, dir, "taken")
	})

	t.Run("should leave no file when the route refuses, stops early or panics", func(t *testing.T) {
		dir := t.TempDir()
		for id, code := range map[string]string{"missing": "not_found", "short": "internal_server_error", "panic": "internal_server_error"} {
			client.refuse(t, "probe_download", map[string]any{"id": id, "save_to": filepath.Join(dir, id)}, code)
			checkFolder(t, dir)
		}
		client.refuse(t, "probe_download", map[string]any{"id": "short"}, "internal_server_error")
	})
}

func TestMCPSaveStreams(t *testing.T) {
	t.Parallel()

	// The handler writes a first part, and more once its client leaves.
	started, ended := make(chan struct{}, 1), make(chan error, 1)
	server, _ := newMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first ")
		started <- struct{}{}
		<-r.Context().Done()
		_, err := io.WriteString(w, "second")
		ended <- err
	}, probeDownload())
	service := httptest.NewServer(server)
	t.Cleanup(service.Close)

	for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
		dir := t.TempDir()
		path := filepath.Join(dir, "saved")
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		request := rawMCPCall(t, ctx, service.URL+mcpProbePath, version, "probe_download", `{"id":"1","save_to":"`+filepath.ToSlash(path)+`"}`)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if response, err := service.Client().Do(request); err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				response.Body.Close()
			}
		}()
		<-started

		t.Run("should write to disk while the route is still answering "+version, func(t *testing.T) {
			waitForFolder(t, dir, func(entries []os.DirEntry) bool {
				if len(entries) != 1 || entries[0].Name() == "saved" {
					return false
				}
				info, err := entries[0].Info()
				return err == nil && info.Size() == int64(len("first "))
			})
		})

		t.Run("should leave no file when a client of "+version+" leaves", func(t *testing.T) {
			leave()
			<-done
			if err := <-ended; err == nil {
				t.Fatal("\nwanted:\nthe route's write to fail\ngot:\nno error")
			}
			waitForFolder(t, dir, func(entries []os.DirEntry) bool { return len(entries) == 0 })
		})
	}
}

// waitForFolder waits until dir's entries satisfy ready.
func waitForFolder(t *testing.T, dir string, ready func([]os.DirEntry) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if ready(entries) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("\nwanted:\nthe folder to reach the expected state\ngot:\n%v", entries)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMCPUploads(t *testing.T) {
	t.Parallel()

	type input struct {
		uploadInput
		requiredProjectToken
	}
	client := connectMCPProbe(t, "POST /probe", echoRequest, routeTool[input, echoedRequest](toolSpec{
		name: "probe_upload", route: "POST /probe", effect: toolChanges, description: "Upload.",
	}))

	t.Run("should send the decoded content with its filename and type", func(t *testing.T) {
		got := mcpCall[echoedRequest](t, client, "probe_upload", map[string]any{
			"content": "cmF3IDxieXRlcz4=", "filename": "a b.txt", "mime_type": "text/plain", "project_token": "t",
		})
		if got.Body != "raw <bytes>" || got.Query != "filename=a+b.txt" || got.ContentType != "text/plain" {
			t.Fatalf("\nwanted:\nraw <bytes>, a b.txt, text/plain\ngot:\n%+v", got)
		}
	})

	t.Run("should send empty content, and leave an unknown type to the route", func(t *testing.T) {
		got := mcpCall[echoedRequest](t, client, "probe_upload", map[string]any{"content": "", "filename": "a", "project_token": "t"})
		if got.Body != "" || got.ContentType != "" {
			t.Fatalf("\nwanted:\nno body and no type\ngot:\n%+v", got)
		}
	})

	t.Run("should refuse content that is not base64 and a type no header can hold", func(t *testing.T) {
		for _, change := range []map[string]any{{"content": "not base64!"}, {"content": nil}, {"mime_type": "text/plain\r\nX: 1"}} {
			arguments := map[string]any{"content": "", "filename": "a", "project_token": "t"}
			for name, value := range change {
				arguments[name] = value
			}
			client.refuse(t, "probe_upload", arguments, "invalid_arguments")
		}
	})
}
