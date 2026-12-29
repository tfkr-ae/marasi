package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtensionInstallSlowBody(t *testing.T) {
	t.Parallel()

	t.Run("should not hold up a project switch while a client uploads a rig archive", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)

		statusResp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		requireStatus(t, statusResp, http.StatusOK)
		var status struct {
			ProjectToken string `json:"project_token"`
		}
		decodeResponse(t, statusResp, &status)

		archive := buildExtensionZip(t, reviewedPackage("tfkr/slow-upload", "1.0.0"))
		split := len(archive) / 2

		body, send := io.Pipe()
		response := httptest.NewRecorder()
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			req := httptest.NewRequest(http.MethodPost, "/rigs", body)
			req.Header.Set("Content-Type", "application/zip")
			req.Header.Set(projectTokenHeader, status.ProjectToken)
			server.ServeHTTP(response, req)
		}()

		// The write returns once the handler begins reading the request body.
		if _, err := send.Write(archive[:split]); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		openErr := lifecycle.Open(ctx, canonicalProjectPath(t, filepath.Join(dir, "other.marasi")))

		if _, err := send.Write(archive[split:]); err != nil {
			t.Fatal(err)
		}
		if err := send.Close(); err != nil {
			t.Fatal(err)
		}
		<-answered

		if openErr != nil {
			t.Fatalf("\nwanted:\nthe other project open without waiting for the stalled upload\ngot:\n%v", openErr)
		}
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"project_changed"`) {
			t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", response.Code, response.Body.String())
		}

		listResp := requestControlAPI(server, http.MethodGet, "/rigs", "")
		requireStatus(t, listResp, http.StatusOK)
		var list struct {
			Items []extensionInstallationSummary `json:"items"`
		}
		decodeResponse(t, listResp, &list)
		if len(list.Items) != 0 {
			t.Fatalf("\nwanted:\nno rig installed in the new project\ngot:\n%+v", list.Items)
		}
	})

	t.Run("should not hold up a project switch while a client uploads rig files as JSON", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)

		statusResp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		requireStatus(t, statusResp, http.StatusOK)
		var status struct {
			ProjectToken string `json:"project_token"`
		}
		decodeResponse(t, statusResp, &status)

		payload, err := json.Marshal(map[string]any{
			"files": map[string]string{
				"manifest.json": `{"id":"tfkr/slow-json","name":"Slow JSON","version":"1.0.0"}`,
				"routes.lua":    `return { ping = { readonly = true, handler = function() return "ok" end } }`,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		split := len(payload) / 2

		body, send := io.Pipe()
		response := httptest.NewRecorder()
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			req := httptest.NewRequest(http.MethodPost, "/rigs", body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(projectTokenHeader, status.ProjectToken)
			server.ServeHTTP(response, req)
		}()

		if _, err := send.Write(payload[:split]); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		openErr := lifecycle.Open(ctx, canonicalProjectPath(t, filepath.Join(dir, "other-json.marasi")))

		if _, err := send.Write(payload[split:]); err != nil {
			t.Fatal(err)
		}
		if err := send.Close(); err != nil {
			t.Fatal(err)
		}
		<-answered

		if openErr != nil {
			t.Fatalf("\nwanted:\nthe other project open without waiting for the stalled JSON upload\ngot:\n%v", openErr)
		}
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"project_changed"`) {
			t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", response.Code, response.Body.String())
		}

		listResp := requestControlAPI(server, http.MethodGet, "/rigs", "")
		requireStatus(t, listResp, http.StatusOK)
		var list struct {
			Items []extensionInstallationSummary `json:"items"`
		}
		decodeResponse(t, listResp, &list)
		if len(list.Items) != 0 {
			t.Fatalf("\nwanted:\nno rig installed in the new project\ngot:\n%+v", list.Items)
		}
	})

	t.Run("should refuse a stale project token before judging a bad body or options", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)

		statusResp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		requireStatus(t, statusResp, http.StatusOK)
		var status struct {
			ProjectToken string `json:"project_token"`
		}
		decodeResponse(t, statusResp, &status)

		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other-stale.marasi"))); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name        string
			path        string
			contentType string
			body        string
		}{
			{
				name:        "corrupt zip archive",
				path:        "/rigs",
				contentType: "application/zip",
				body:        "not-a-zip",
			},
			{
				name:        "malformed JSON body",
				path:        "/rigs",
				contentType: "application/json",
				body:        "{bad json",
			},
			{
				name:        "invalid query parameter",
				path:        "/rigs?replace=maybe",
				contentType: "application/json",
				body:        `{"package_id":"tfkr/missing"}`,
			},
			{
				name:        "missing library package",
				path:        "/rigs",
				contentType: "application/json",
				body:        `{"package_id":"tfkr/missing"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := requestControlAPIBytes(server, http.MethodPost, tc.path, []byte(tc.body), map[string]string{
					"Content-Type":     tc.contentType,
					projectTokenHeader: status.ProjectToken,
				})
				if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), `"project_changed"`) {
					t.Fatalf("\nwanted:\n409 project_changed\ngot:\n%d %s", resp.Code, resp.Body.String())
				}
			})
		}
	})
}
