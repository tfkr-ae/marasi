package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

func int64Ptr(v int64) *int64 { return &v }

func newMachineSettingsTestServer(t *testing.T) (*Server, *marasi.Proxy, string) {
	t.Helper()
	configDir := t.TempDir()
	proxy, err := marasi.New(marasi.WithConfigDir(configDir))
	if err != nil {
		t.Fatalf("\nwanted:\nproxy initialized\ngot:\n%v", err)
	}
	server := newTestServer(proxy, func() {})
	return server, proxy, configDir
}

func doMachineSettingsRequest(t *testing.T, server *Server, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "/service/settings", reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

func TestMachineSettingsRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should return configured overrides, effective values, and defaults on GET without emitting events", func(t *testing.T) {
		server, _, _ := newMachineSettingsTestServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		rec := doMachineSettingsRequest(t, server, http.MethodGet, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", rec.Code, rec.Body.String())
		}

		var got MachineSettingsSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v", err)
		}
		want := MachineSettingsSnapshot{
			Configured: marasi.MachineSettings{},
			Effective:  marasi.DefaultMachineSettings(),
			Defaults:   marasi.DefaultMachineSettings(),
		}
		if got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		select {
		case ev := <-sub.events:
			t.Fatalf("\nwanted:\nno event on GET\ngot:\n%s", ev.name)
		default:
		}
	})

	t.Run("should update settings partially, persist to YAML, reset with 0, and publish service.settings.updated", func(t *testing.T) {
		server, proxy, configDir := newMachineSettingsTestServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		rec := doMachineSettingsRequest(t, server, http.MethodPut, `{
			"body_threshold": 1048576,
			"websocket_max_message_size": 2097152,
			"stream_max_message_size": 3145728,
			"documents": {
				"max_body_bytes": 4096,
				"max_attachment_bytes": 8192,
				"rig_quota_bytes": 16384,
				"rig_max_count": 50,
				"client_quota_bytes": 32768
			}
		}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", rec.Code, rec.Body.String())
		}

		var updated MachineSettingsSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
			t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v", err)
		}
		wantConfigured := marasi.MachineSettings{
			BodyThreshold:           1048576,
			WebSocketMaxMessageSize: 2097152,
			StreamMaxMessageSize:    3145728,
			Documents: marasi.DocumentsConfig{
				MaxBodyBytes:        4096,
				MaxAttachmentBytes:  8192,
				ExtensionQuotaBytes: 16384,
				ExtensionMaxCount:   50,
				ClientQuotaBytes:    32768,
			},
		}
		if updated.Configured != wantConfigured || updated.Effective != wantConfigured {
			t.Fatalf("\nwanted:\nconfigured and effective %+v\ngot:\n%+v", wantConfigured, updated)
		}
		if gotLimits := proxy.DocumentLimits(); gotLimits != wantConfigured.Documents.Effective() {
			t.Fatalf("\nwanted:\nlive proxy document limits %+v\ngot:\n%+v", wantConfigured.Documents.Effective(), gotLimits)
		}

		select {
		case ev := <-sub.events:
			if ev.name != machineSettingsUpdatedEvent {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", machineSettingsUpdatedEvent, ev.name)
			}
			var evSnapshot MachineSettingsSnapshot
			if err := json.Unmarshal(ev.data, &evSnapshot); err != nil || evSnapshot != updated {
				t.Fatalf("\nwanted:\nevent payload %+v\ngot:\n%+v (err %v)", updated, evSnapshot, err)
			}
		default:
			t.Fatalf("\nwanted:\n%s event\ngot:\nnone", machineSettingsUpdatedEvent)
		}

		// Reset body_threshold and documents.client_quota_bytes to 0 without touching the rest.
		rec = doMachineSettingsRequest(t, server, http.MethodPut, `{"body_threshold":0,"documents":{"client_quota_bytes":0}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", rec.Code, rec.Body.String())
		}
		var afterReset MachineSettingsSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &afterReset); err != nil {
			t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v", err)
		}
		if afterReset.Configured.BodyThreshold != 0 || afterReset.Effective.BodyThreshold != marasi.DefaultBodyThreshold {
			t.Fatalf("\nwanted:\nbody_threshold reset to default\ngot:\n%+v", afterReset)
		}
		if afterReset.Configured.WebSocketMaxMessageSize != 2097152 || afterReset.Configured.Documents.MaxBodyBytes != 4096 {
			t.Fatalf("\nwanted:\nuntouched fields preserved\ngot:\n%+v", afterReset.Configured)
		}
		if afterReset.Configured.Documents.ClientQuotaBytes != 0 || afterReset.Effective.Documents.ClientQuotaBytes != 0 {
			t.Fatalf("\nwanted:\nclient_quota_bytes reset to 0 (unlimited)\ngot:\n%+v", afterReset)
		}

		// Reload YAML from disk directly to prove persistence.
		diskCfg, err := marasi.ReadConfig(configDir)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig on disk readable\ngot:\n%v", err)
		}
		if diskCfg.MachineSettings() != afterReset.Configured {
			t.Fatalf("\nwanted:\ndisk settings %+v\ngot:\n%+v", afterReset.Configured, diskCfg.MachineSettings())
		}
	})

	t.Run("should apply updated document limits immediately to document writes", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)

		rec := doMachineSettingsRequest(t, server, http.MethodPut, `{"documents":{"max_body_bytes":24}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", rec.Code, rec.Body.String())
		}

		// A document body larger than 24 bytes must be refused immediately.
		createReq := httptest.NewRequest(http.MethodPost, "/documents/client/marasi-app", strings.NewReader(`{"kind":"note","name":"too-big","body":{"text":"this payload is over twenty four bytes"}}`))
		createReq.Header.Set("Content-Type", "application/json")
		createRec := httptest.NewRecorder()
		server.ServeHTTP(createRec, createReq)
		if createRec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(createRec.Body.String(), "document_too_large") {
			t.Fatalf("\nwanted:\n413 document_too_large\ngot:\n%d %s", createRec.Code, createRec.Body.String())
		}

		// Reset to default (0) and retry: must now succeed immediately.
		rec = doMachineSettingsRequest(t, server, http.MethodPut, `{"documents":{"max_body_bytes":0}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", rec.Code, rec.Body.String())
		}
		createReq2 := httptest.NewRequest(http.MethodPost, "/documents/client/marasi-app", strings.NewReader(`{"kind":"note","name":"now-fits","body":{"text":"this payload is over twenty four bytes"}}`))
		createReq2.Header.Set("Content-Type", "application/json")
		createRec2 := httptest.NewRecorder()
		server.ServeHTTP(createRec2, createReq2)
		if createRec2.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 after resetting limit\ngot:\n%d %s", createRec2.Code, createRec2.Body.String())
		}
	})

	t.Run("should refuse invalid payloads with invalid_settings without modifying YAML or emitting events", func(t *testing.T) {
		server, _, configDir := newMachineSettingsTestServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)
		configPath := filepath.Join(configDir, "marasi_config.yaml")
		before, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig file read\ngot:\n%v", err)
		}

		invalidBodies := []struct {
			name string
			body string
		}{
			{name: "empty body", body: ""},
			{name: "empty object", body: `{}`},
			{name: "empty documents object", body: `{"documents":{}}`},
			{name: "null documents", body: `{"documents":null}`},
			{name: "null field", body: `{"body_threshold":null}`},
			{name: "null nested field", body: `{"documents":{"max_body_bytes":null}}`},
			{name: "unknown top-level field", body: `{"unknown":1}`},
			{name: "unknown documents field", body: `{"documents":{"extension_quota_bytes":10}}`},
			{name: "negative body_threshold", body: `{"body_threshold":-1}`},
			{name: "negative websocket_max_message_size", body: `{"websocket_max_message_size":-10}`},
			{name: "negative stream_max_message_size", body: `{"stream_max_message_size":-10}`},
			{name: "negative documents.max_body_bytes", body: `{"documents":{"max_body_bytes":-1}}`},
			{name: "negative documents.max_attachment_bytes", body: `{"documents":{"max_attachment_bytes":-1}}`},
			{name: "negative documents.rig_quota_bytes", body: `{"documents":{"rig_quota_bytes":-1}}`},
			{name: "negative documents.rig_max_count", body: `{"documents":{"rig_max_count":-1}}`},
			{name: "negative documents.client_quota_bytes", body: `{"documents":{"client_quota_bytes":-1}}`},
			{name: "float value", body: `{"body_threshold":1.5}`},
			{name: "string value", body: `{"body_threshold":"1024"}`},
			{name: "trailing JSON", body: `{"body_threshold":1024}{}`},
			{name: "malformed JSON", body: `{not json`},
		}

		for _, tc := range invalidBodies {
			t.Run("should reject "+tc.name, func(t *testing.T) {
				rec := doMachineSettingsRequest(t, server, http.MethodPut, tc.body)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("\nwanted:\n400\ngot:\n%d %s", rec.Code, rec.Body.String())
				}
				var refusal controlRefusalBody
				if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil || refusal.Error != "invalid_settings" || refusal.Message == "" {
					t.Fatalf("\nwanted:\ninvalid_settings refusal with message\ngot:\n%s", rec.Body.String())
				}
			})
		}

		after, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig file read\ngot:\n%v", err)
		}
		if string(after) != string(before) {
			t.Fatalf("\nwanted:\nmarasi_config.yaml unchanged\ngot:\n%s", string(after))
		}
		select {
		case ev := <-sub.events:
			t.Fatalf("\nwanted:\nno event emitted on invalid requests\ngot:\n%s", ev.name)
		default:
		}
	})

	t.Run("should serialize concurrent updates to distinct fields without losing edits", func(t *testing.T) {
		server, _, _ := newMachineSettingsTestServer(t)

		updates := []string{
			`{"body_threshold":1111}`,
			`{"websocket_max_message_size":2222}`,
			`{"stream_max_message_size":3333}`,
			`{"documents":{"max_body_bytes":4444}}`,
			`{"documents":{"max_attachment_bytes":5555}}`,
			`{"documents":{"rig_quota_bytes":6666}}`,
			`{"documents":{"rig_max_count":77}}`,
			`{"documents":{"client_quota_bytes":8888}}`,
		}

		var wg sync.WaitGroup
		errs := make(chan string, len(updates))
		for _, payload := range updates {
			wg.Add(1)
			go func(body string) {
				defer wg.Done()
				rec := doMachineSettingsRequest(t, server, http.MethodPut, body)
				if rec.Code != http.StatusOK {
					errs <- rec.Body.String()
				}
			}(payload)
		}
		wg.Wait()
		close(errs)
		for errBody := range errs {
			t.Fatalf("\nwanted:\nall concurrent updates 200\ngot:\n%s", errBody)
		}

		rec := doMachineSettingsRequest(t, server, http.MethodGet, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", rec.Code, rec.Body.String())
		}
		var got MachineSettingsSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v", err)
		}
		want := marasi.MachineSettings{
			BodyThreshold:           1111,
			WebSocketMaxMessageSize: 2222,
			StreamMaxMessageSize:    3333,
			Documents: marasi.DocumentsConfig{
				MaxBodyBytes:        4444,
				MaxAttachmentBytes:  5555,
				ExtensionQuotaBytes: 6666,
				ExtensionMaxCount:   77,
				ClientQuotaBytes:    8888,
			},
		}
		if got.Configured != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got.Configured)
		}
	})

	t.Run("should return not_found when config directory is unset", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			body := ""
			if method == http.MethodPut {
				body = `{"body_threshold":1024}`
			}
			rec := doMachineSettingsRequest(t, server, method, body)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
				t.Fatalf("\nwanted:\n404 not_found for %s\ngot:\n%d %s", method, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestClient_MachineSettings(t *testing.T) {
	t.Parallel()

	t.Run("should read, update, and decode refusals through service.Client", func(t *testing.T) {
		server, _, _ := newMachineSettingsTestServer(t)
		httpServer := httptest.NewServer(server)
		t.Cleanup(httpServer.Close)

		endpoint, err := RemoteEndpoint(httpServer.URL, "")
		if err != nil {
			t.Fatalf("\nwanted:\nremote endpoint\ngot:\n%v", err)
		}
		client := NewEndpointClient(endpoint)
		t.Cleanup(client.Close)

		initial, err := client.GetMachineSettings(context.Background())
		if err != nil {
			t.Fatalf("\nwanted:\ninitial settings\ngot:\n%v", err)
		}
		if initial.Effective != marasi.DefaultMachineSettings() {
			t.Fatalf("\nwanted:\ndefaults\ngot:\n%+v", initial.Effective)
		}

		updated, err := client.UpdateMachineSettings(context.Background(), marasi.MachineSettingsUpdate{
			BodyThreshold: int64Ptr(8 << 20),
			Documents: &marasi.DocumentsConfigUpdate{
				MaxBodyBytes: int64Ptr(domain.DefaultDocumentMaxBodyBytes * 2),
			},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nupdated settings\ngot:\n%v", err)
		}
		if updated.Configured.BodyThreshold != 8<<20 || updated.Effective.Documents.MaxBodyBytes != domain.DefaultDocumentMaxBodyBytes*2 {
			t.Fatalf("\nwanted:\nupdated overrides\ngot:\n%+v", updated)
		}

		_, err = client.UpdateMachineSettings(context.Background(), marasi.MachineSettingsUpdate{
			BodyThreshold: int64Ptr(-1),
		})
		var apiErr *MachineSettingsAPIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_settings" {
			t.Fatalf("\nwanted:\n400 invalid_settings MachineSettingsAPIError\ngot:\n%v", err)
		}
	})
}
