package service

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

func buildExtensionZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, name := range keys {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("creating zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatalf("writing zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip: %v", err)
	}
	return buf.Bytes()
}

func TestExtensionLibraryRoutes(t *testing.T) {
	t.Parallel()

	server, _, configDir, _ := newProjectOpenServer(t)

	t.Run("should keep APILevel unchanged at 1", func(t *testing.T) {
		resp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		if resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		var status struct {
			API int `json:"api"`
		}
		decodeResponse(t, resp, &status)
		if status.API != 1 {
			t.Fatalf("\nwanted:\napi=1\ngot:\n%d", status.API)
		}
	})

	t.Run("should list install replace auto-include and delete library packages with archive GC", func(t *testing.T) {
		listResp := requestControlAPI(server, http.MethodGet, "/rigs/library", "")
		if listResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", listResp.Code, listResp.Body.String())
		}
		var initial struct {
			Items []localstore.LibraryPackage `json:"items"`
		}
		decodeResponse(t, listResp, &initial)
		if initial.Items == nil || len(initial.Items) != 0 {
			t.Fatalf("\nwanted:\nempty non-nil items\ngot:\n%#v", initial.Items)
		}

		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/archive","name":"Archive","version":"1.0.0","permissions":["traffic:read"],"actions":[{"id":"export","label":"Export","on":"pair","route":"export"}]}`,
			"routes.lua":    `function export() return {} end`,
			"index.json":    `{"hooks":[],"routes":{"export":{"readonly":true}}}`,
		})

		installResp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", zipV1, map[string]string{
			"Content-Type": "application/zip",
		})
		if installResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", installResp.Code, installResp.Body.String())
		}
		var pkgV1 localstore.LibraryPackage
		decodeResponse(t, installResp, &pkgV1)
		if pkgV1.PackageID != "tfkr/archive" || pkgV1.Version != "1.0.0" || pkgV1.AutoInclude {
			t.Fatalf("\nwanted:\ntfkr/archive 1.0.0 auto_include=false\ngot:\n%+v", pkgV1)
		}
		if pkgV1.Index == nil || len(pkgV1.Index.Routes) != 1 {
			t.Fatalf("\nwanted:\nindex with export route\ngot:\n%+v", pkgV1.Index)
		}

		archiveV1 := filepath.Join(configDir, "rigs", pkgV1.Digest+".marasi-rig")
		if info, err := os.Stat(archiveV1); err != nil {
			t.Fatalf("\nwanted:\narchive file at %s\ngot:\n%v", archiveV1, err)
		} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatalf("\nwanted:\n0600 permissions\ngot:\n%04o", info.Mode().Perm())
		}

		// GET single package
		getResp := requestControlAPI(server, http.MethodGet, "/rigs/library/tfkr/archive", "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", getResp.Code, getResp.Body.String())
		}
		var gotV1 localstore.LibraryPackage
		decodeResponse(t, getResp, &gotV1)
		if gotV1.Digest != pkgV1.Digest {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", pkgV1.Digest, gotV1.Digest)
		}

		// Toggle auto_include on
		autoResp := requestControlAPI(server, http.MethodPost, "/rigs/library/tfkr/archive/auto-include", `{"auto_include":true}`)
		if autoResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", autoResp.Code, autoResp.Body.String())
		}
		var autoUpdated localstore.LibraryPackage
		decodeResponse(t, autoResp, &autoUpdated)
		if !autoUpdated.AutoInclude {
			t.Fatalf("\nwanted:\nauto_include=true\ngot:\nfalse")
		}

		// Replace with v2: single active version, auto_include preserved, v1 archive GC'd.
		zipV2 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/archive","name":"Archive","version":"2.0.0","permissions":["traffic:read"]}`,
			"assets/ui.txt": `v2`,
		})
		replaceResp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", zipV2, nil)
		if replaceResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", replaceResp.Code, replaceResp.Body.String())
		}
		var pkgV2 localstore.LibraryPackage
		decodeResponse(t, replaceResp, &pkgV2)
		if pkgV2.Version != "2.0.0" || !pkgV2.AutoInclude || pkgV2.Digest == pkgV1.Digest {
			t.Fatalf("\nwanted:\n2.0.0 auto_include=true new digest\ngot:\n%+v", pkgV2)
		}
		if _, err := os.Stat(archiveV1); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nv1 archive garbage-collected\ngot:\nerr=%v", err)
		}
		archiveV2 := filepath.Join(configDir, "rigs", pkgV2.Digest+".marasi-rig")
		if _, err := os.Stat(archiveV2); err != nil {
			t.Fatalf("\nwanted:\nv2 archive on disk\ngot:\n%v", err)
		}

		// List confirms only one active entry for tfkr/archive.
		listResp = requestControlAPI(server, http.MethodGet, "/rigs/library", "")
		var listed struct {
			Items []localstore.LibraryPackage `json:"items"`
		}
		decodeResponse(t, listResp, &listed)
		if len(listed.Items) != 1 || listed.Items[0].Version != "2.0.0" {
			t.Fatalf("\nwanted:\n1 item version 2.0.0\ngot:\n%+v", listed.Items)
		}

		// Delete package removes entry and archive.
		delResp := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/archive", "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", delResp.Code, delResp.Body.String())
		}
		if _, err := os.Stat(archiveV2); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nv2 archive garbage-collected on delete\ngot:\nerr=%v", err)
		}
		missingResp := requestControlAPI(server, http.MethodGet, "/rigs/library/tfkr/archive", "")
		if missingResp.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404\ngot:\n%d (%s)", missingResp.Code, missingResp.Body.String())
		}
	})

	t.Run("should reject invalid archives manifests indexes and incompatible min_api_level", func(t *testing.T) {
		badPermZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0","permissions":["root:all"]}`,
		})
		resp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", badPermZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		var errBody struct {
			Error string `json:"error"`
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "invalid_rig_manifest" {
			t.Fatalf("\nwanted:\ninvalid_extension_manifest\ngot:\n%s", errBody.Error)
		}

		missingHookPermZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0"}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
		})
		resp = requestControlAPIBytes(server, http.MethodPost, "/rigs/library", missingHookPermZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "invalid_rig_manifest" {
			t.Fatalf("\nwanted:\ninvalid_extension_manifest\ngot:\n%s", errBody.Error)
		}

		missingIndexZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0","permissions":["hooks:read"]}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		resp = requestControlAPIBytes(server, http.MethodPost, "/rigs/library", missingIndexZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "invalid_rig_index" {
			t.Fatalf("\nwanted:\ninvalid_extension_index\ngot:\n%s", errBody.Error)
		}

		futureAPIZip := buildExtensionZip(t, map[string]string{
			"manifest.json": fmt.Sprintf(`{"id":"tfkr/future","name":"Future","version":"1.0.0","min_api_level":%d}`, APILevel+1),
		})
		resp = requestControlAPIBytes(server, http.MethodPost, "/rigs/library", futureAPIZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "incompatible_api_level" {
			t.Fatalf("\nwanted:\nincompatible_api_level\ngot:\n%s", errBody.Error)
		}

		badAutoResp := requestControlAPI(server, http.MethodPost, "/rigs/library/tfkr/missing/auto-include", `{}`)
		if badAutoResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for missing auto_include field\ngot:\n%d (%s)", badAutoResp.Code, badAutoResp.Body.String())
		}

		invalidIDResp := requestControlAPI(server, http.MethodGet, "/rigs/library/BadAuthor/slug", "")
		if invalidIDResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for invalid package id\ngot:\n%d (%s)", invalidIDResp.Code, invalidIDResp.Body.String())
		}

		oversizedZip := buildExtensionZip(t, map[string]string{
			"manifest.json":  `{"id":"tfkr/big","name":"Big","version":"1.0.0"}`,
			"assets/big.bin": strings.Repeat("A", domain.MaxExtensionArchiveFileBytes+1),
		})
		bigResp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", oversizedZip, nil)
		if bigResp.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("\nwanted:\n413 for oversized archive\ngot:\n%d (%s)", bigResp.Code, bigResp.Body.String())
		}
	})

	t.Run("should accept multipart upload and remain unadmitted while project gate is paused", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		// Pause project admission to verify library and secrets routes are unadmitted.
		unblock, err := lifecycle.gate.block(context.Background(), nil)
		if err != nil {
			t.Fatalf("blocking project gate: %v", err)
		}
		defer unblock()

		zipBytes := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/multipart","name":"Multipart","version":"1.0.0"}`,
		})
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "multipart.marasi-rig")
		if err != nil {
			t.Fatalf("creating multipart file: %v", err)
		}
		if _, err := part.Write(zipBytes); err != nil {
			t.Fatalf("writing multipart file: %v", err)
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("closing multipart writer: %v", err)
		}

		installResp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", body.Bytes(), map[string]string{
			"Content-Type": mw.FormDataContentType(),
		})
		if installResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 for unadmitted multipart install while gate paused\ngot:\n%d (%s)", installResp.Code, installResp.Body.String())
		}

		secretResp := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/multipart/secrets/key", `{"value":"v1"}`)
		if secretResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 for unadmitted secret PUT while gate paused\ngot:\n%d (%s)", secretResp.Code, secretResp.Body.String())
		}
	})
}

func TestExtensionSecretRoutes(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)

	t.Run("should store update list metadata only and delete extension secrets without leaking values", func(t *testing.T) {
		secretVal1 := "sk-live-secret-token-value-1"
		secretVal2 := "sk-live-secret-token-value-2"

		// Initially empty.
		listResp := requestControlAPI(server, http.MethodGet, "/rigs/library/tfkr/scanner/secrets", "")
		if listResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", listResp.Code, listResp.Body.String())
		}
		var initial struct {
			Items []localstore.ExtensionSecretMetadata `json:"items"`
		}
		decodeResponse(t, listResp, &initial)
		if initial.Items == nil || len(initial.Items) != 0 {
			t.Fatalf("\nwanted:\nempty non-nil items\ngot:\n%#v", initial.Items)
		}

		// PUT sets secret and never echoes raw value.
		putResp := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/scanner/secrets/api_key", fmt.Sprintf(`{"value":%q}`, secretVal1))
		if putResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", putResp.Code, putResp.Body.String())
		}
		if strings.Contains(putResp.Body.String(), secretVal1) {
			t.Fatalf("\nwanted:\nwrite-only PUT response without secret value\ngot:\n%s", putResp.Body.String())
		}
		var meta1 localstore.ExtensionSecretMetadata
		decodeResponse(t, putResp, &meta1)
		if meta1.Key != "api_key" || meta1.UpdatedAt.IsZero() {
			t.Fatalf("\nwanted:\nkey=api_key with updated_at\ngot:\n%+v", meta1)
		}

		// PUT second key and update first key.
		putResp2 := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/scanner/secrets/api_key", fmt.Sprintf(`{"value":%q}`, secretVal2))
		if putResp2.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on update\ngot:\n%d (%s)", putResp2.Code, putResp2.Body.String())
		}
		putOther := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/scanner/secrets/webhook_secret", `{"value":"whsec_123"}`)
		if putOther.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on second key\ngot:\n%d (%s)", putOther.Code, putOther.Body.String())
		}

		// GET returns keys and timestamps only, never values.
		listResp = requestControlAPI(server, http.MethodGet, "/rigs/library/tfkr/scanner/secrets", "")
		if listResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", listResp.Code, listResp.Body.String())
		}
		rawList := listResp.Body.String()
		for _, leaked := range []string{secretVal1, secretVal2, "whsec_123"} {
			if strings.Contains(rawList, leaked) {
				t.Fatalf("\nwanted:\nGET secrets response without raw values\ngot:\n%s", rawList)
			}
		}
		var rawItems struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(rawList), &rawItems); err != nil {
			t.Fatalf("decoding raw list: %v", err)
		}
		if len(rawItems.Items) != 2 {
			t.Fatalf("\nwanted:\n2 secret items\ngot:\n%d", len(rawItems.Items))
		}
		for _, item := range rawItems.Items {
			if _, hasValue := item["value"]; hasValue {
				t.Fatalf("\nwanted:\nno value key in secret metadata\ngot:\n%v", item)
			}
			if _, hasKey := item["key"]; !hasKey {
				t.Fatalf("\nwanted:\nkey field in secret metadata\ngot:\n%v", item)
			}
			if _, hasUpdated := item["updated_at"]; !hasUpdated {
				t.Fatalf("\nwanted:\nupdated_at field in secret metadata\ngot:\n%v", item)
			}
		}

		// DELETE removes secret; deleting again returns 404.
		delResp := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/scanner/secrets/api_key", "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", delResp.Code, delResp.Body.String())
		}
		delAgain := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/scanner/secrets/api_key", "")
		if delAgain.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404\ngot:\n%d (%s)", delAgain.Code, delAgain.Body.String())
		}

		// Invalid requests fail with 400.
		emptyVal := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/scanner/secrets/api_key", `{"value":""}`)
		if emptyVal.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for empty secret value\ngot:\n%d (%s)", emptyVal.Code, emptyVal.Body.String())
		}
		badKey := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/scanner/secrets/.bad", `{"value":"x"}`)
		if badKey.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for invalid secret key\ngot:\n%d (%s)", badKey.Code, badKey.Body.String())
		}
	})
}

func TestExtensionLibraryAndSecretsMultiInstanceConcurrency(t *testing.T) {
	t.Parallel()

	configDir := t.TempDir()
	lifecycleA, _, _ := newTestProjectLifecycleIn(t, configDir)
	lifecycleB, _, _ := newTestProjectLifecycleIn(t, configDir)

	projectA := canonicalProjectPath(t, filepath.Join(configDir, "a.marasi"))
	projectB := canonicalProjectPath(t, filepath.Join(configDir, "b.marasi"))
	if err := lifecycleA.Open(context.Background(), projectA); err != nil {
		t.Fatalf("opening project A: %v", err)
	}
	if err := lifecycleB.Open(context.Background(), projectB); err != nil {
		t.Fatalf("opening project B: %v", err)
	}

	serverA := NewServer(lifecycleA.proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycleA, func() {}, "dev", "inst-a", projectA)
	serverB := NewServer(lifecycleB.proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycleB, func() {}, "dev", "inst-b", projectB)

	t.Run("should safely read and write library packages and secrets concurrently across two instances sharing one config dir", func(t *testing.T) {
		const workers = 4
		const iterations = 10

		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			errs []error
		)
		recordErr := func(err error) {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		}

		for w := 0; w < workers; w++ {
			srv := serverA
			if w%2 == 1 {
				srv = serverB
			}
			pkgID := fmt.Sprintf("tfkr/worker-%d", w)
			wg.Add(1)
			go func(worker int, server *Server, id string) {
				defer wg.Done()
				for i := 0; i < iterations; i++ {
					archive := buildExtensionZip(t, map[string]string{
						"manifest.json": fmt.Sprintf(`{"id":%q,"name":"Worker %d","version":"1.0.%d"}`, id, worker, i),
						"assets/v.txt":  fmt.Sprintf("iter-%d", i),
					})
					if resp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", archive, nil); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d install: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodPost, fmt.Sprintf("/rigs/library/%s/auto-include", id), fmt.Sprintf(`{"auto_include":%t}`, i%2 == 0)); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d auto-include: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodPut, fmt.Sprintf("/rigs/library/%s/secrets/token", id), fmt.Sprintf(`{"value":"secret-%d-%d"}`, worker, i)); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d secret put: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodGet, fmt.Sprintf("/rigs/library/%s/secrets", id), ""); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d secret get: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodGet, "/rigs/library", ""); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d library list: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
				}
			}(w, srv, pkgID)
		}
		wg.Wait()

		if len(errs) > 0 {
			t.Fatalf("\nwanted:\nzero concurrent errors\ngot:\n%v", errs[0])
		}

		// Both instances must observe all 4 final library entries with their last version.
		for name, srv := range map[string]*Server{"A": serverA, "B": serverB} {
			resp := requestControlAPI(srv, http.MethodGet, "/rigs/library", "")
			if resp.Code != http.StatusOK {
				t.Fatalf("\nwanted:\n200 from instance %s\ngot:\n%d", name, resp.Code)
			}
			var listed struct {
				Items []localstore.LibraryPackage `json:"items"`
			}
			decodeResponse(t, resp, &listed)
			if len(listed.Items) != workers {
				t.Fatalf("\nwanted:\n%d items from instance %s\ngot:\n%d", workers, name, len(listed.Items))
			}
			for _, item := range listed.Items {
				if item.Version != fmt.Sprintf("1.0.%d", iterations-1) {
					t.Fatalf("\nwanted:\nfinal version 1.0.%d for %s\ngot:\n%s", iterations-1, item.PackageID, item.Version)
				}
				if err := domain.ValidatePackageDigest(item.Digest); err != nil {
					t.Fatalf("\nwanted:\nvalid digest for %s\ngot:\n%v", item.PackageID, err)
				}
			}
		}

		// Only the 4 live archive files should remain on disk (all superseded archives GC'd).
		entries, err := os.ReadDir(filepath.Join(configDir, "rigs"))
		if err != nil {
			t.Fatalf("reading extensions dir: %v", err)
		}
		if len(entries) != workers {
			t.Fatalf("\nwanted:\n%d archive files remaining after GC\ngot:\n%d", workers, len(entries))
		}
	})
}

func TestExtensionLibraryAndSecretEvents(t *testing.T) {
	t.Parallel()

	server, lifecycle, configDir, _ := newProjectOpenServer(t)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	respA, readerA := connectEventStream(t, httpServer.URL)
	t.Cleanup(func() { _ = respA.Body.Close() })
	respB, readerB := connectEventStream(t, httpServer.URL)
	t.Cleanup(func() { _ = respB.Body.Close() })
	readers := []*bufio.Reader{readerA, readerB}

	sub := server.events.subscribe()
	t.Cleanup(func() { server.events.unsubscribe(sub) })

	readBoth := func(t *testing.T, wantName string) []serviceEvent {
		t.Helper()
		out := make([]serviceEvent, len(readers))
		for i, r := range readers {
			ev := nextHTTPServiceEvent(t, r)
			if ev.name != wantName {
				t.Fatalf("client %d wanted: %s\ngot: %s %s", i, wantName, ev.name, ev.data)
			}
			out[i] = ev
		}
		_ = nextDocumentEvent(t, sub)
		return out
	}

	assertLibraryEvent := func(t *testing.T, evs []serviceEvent, pkg localstore.LibraryPackage, forbidden string) {
		t.Helper()
		for i, ev := range evs {
			if forbidden != "" && strings.Contains(string(ev.data), forbidden) {
				t.Fatalf("client %d leaked archive content in event: %s", i, ev.data)
			}
			var fields map[string]any
			if err := json.Unmarshal(ev.data, &fields); err != nil {
				t.Fatalf("decoding event: %v", err)
			}
			for _, banned := range []string{"manifest", "index", "archive", "files", "value"} {
				if _, ok := fields[banned]; ok {
					t.Fatalf("client %d wanted: metadata-only event without %q\ngot: %s", i, banned, ev.data)
				}
			}
			if len(fields) != 5 ||
				fields["package_id"] != pkg.PackageID ||
				fields["version"] != pkg.Version ||
				fields["digest"] != pkg.Digest ||
				fields["auto_include"] != pkg.AutoInclude ||
				fields["updated_at"] == "" {
				t.Fatalf("client %d wanted: library metadata for %s %s auto_include=%v\ngot: %s",
					i, pkg.PackageID, pkg.Version, pkg.AutoInclude, ev.data)
			}
		}
	}

	// 1. Add new library package -> rig.library.added
	archiveSentinel := "archive-payload-sentinel-v1"
	zipV1 := buildExtensionZip(t, map[string]string{
		"manifest.json": `{"id":"tfkr/events-demo","name":"Events Demo","version":"1.0.0"}`,
		"assets/hi.txt": archiveSentinel,
	})
	addResp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", zipV1, map[string]string{"Content-Type": "application/zip"})
	requireStatus(t, addResp, http.StatusOK)
	var pkgV1 localstore.LibraryPackage
	decodeResponse(t, addResp, &pkgV1)
	assertLibraryEvent(t, readBoth(t, "rig.library.added"), pkgV1, archiveSentinel)

	// 2. Replace library package -> rig.library.updated
	archiveSentinel2 := "archive-payload-sentinel-v2"
	zipV2 := buildExtensionZip(t, map[string]string{
		"manifest.json": `{"id":"tfkr/events-demo","name":"Events Demo","version":"2.0.0"}`,
		"assets/hi.txt": archiveSentinel2,
	})
	replaceResp := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", zipV2, nil)
	requireStatus(t, replaceResp, http.StatusOK)
	var pkgV2 localstore.LibraryPackage
	decodeResponse(t, replaceResp, &pkgV2)
	assertLibraryEvent(t, readBoth(t, "rig.library.updated"), pkgV2, archiveSentinel2)

	// 3. Auto-include toggle -> rig.library.updated
	autoResp := requestControlAPI(server, http.MethodPost, "/rigs/library/tfkr/events-demo/auto-include", `{"auto_include":true}`)
	requireStatus(t, autoResp, http.StatusOK)
	var autoPkg localstore.LibraryPackage
	decodeResponse(t, autoResp, &autoPkg)
	assertLibraryEvent(t, readBoth(t, "rig.library.updated"), autoPkg, "")

	// 4. Secret set (create & update) -> rig.secret.updated without value
	secretVal := "sk-never-leak-secret-value"
	secretPut := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/events-demo/secrets/API_KEY", fmt.Sprintf(`{"value":%q}`, secretVal))
	requireStatus(t, secretPut, http.StatusOK)
	var secretMeta localstore.ExtensionSecretMetadata
	decodeResponse(t, secretPut, &secretMeta)
	for i, ev := range readBoth(t, "rig.secret.updated") {
		if strings.Contains(string(ev.data), secretVal) {
			t.Fatalf("client %d leaked secret value in event: %s", i, ev.data)
		}
		var fields map[string]any
		if err := json.Unmarshal(ev.data, &fields); err != nil {
			t.Fatalf("decoding secret event: %v", err)
		}
		if _, hasValue := fields["value"]; hasValue {
			t.Fatalf("client %d wanted: no value field\ngot: %s", i, ev.data)
		}
		if len(fields) != 3 || fields["package_id"] != "tfkr/events-demo" || fields["key"] != "API_KEY" || fields["updated_at"] == "" {
			t.Fatalf("client %d wanted: package_id=tfkr/events-demo key=API_KEY updated_at\ngot: %s", i, ev.data)
		}
	}

	// 5. Secret remove -> rig.secret.removed, and repeating returns 404 with no event
	secretDel := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/events-demo/secrets/API_KEY", "")
	requireStatus(t, secretDel, http.StatusOK)
	wantSecretDel := `{"package_id":"tfkr/events-demo","key":"API_KEY"}`
	for i, ev := range readBoth(t, "rig.secret.removed") {
		if string(ev.data) != wantSecretDel {
			t.Fatalf("client %d wanted: %s\ngot: %s", i, wantSecretDel, ev.data)
		}
	}
	assertControlAPIError(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/events-demo/secrets/API_KEY", ""), http.StatusNotFound, "not_found")
	assertNoPendingEvent(t, sub)

	// 6. Library remove -> rig.library.removed, and repeating returns 404 with no event
	libDel := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/events-demo", "")
	requireStatus(t, libDel, http.StatusOK)
	wantLibDel := `{"package_id":"tfkr/events-demo"}`
	for i, ev := range readBoth(t, "rig.library.removed") {
		if string(ev.data) != wantLibDel {
			t.Fatalf("client %d wanted: %s\ngot: %s", i, wantLibDel, ev.data)
		}
	}
	assertControlAPIError(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/events-demo", ""), http.StatusNotFound, "not_found")
	assertControlAPIError(t, requestControlAPI(server, http.MethodPost, "/rigs/library/tfkr/events-demo/auto-include", `{"auto_include":false}`), http.StatusNotFound, "not_found")
	assertNoPendingEvent(t, sub)

	// 7. Switch to a different project and confirm machine-local library and secret events still reach both clients.
	otherProject := canonicalProjectPath(t, filepath.Join(configDir, "other-project.marasi"))
	openResp := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(otherProject))
	requireStatus(t, openResp, http.StatusOK)
	// Drain project switch events until project.opened on both readers and sub.
	drainUntilOpened := func(t *testing.T, r *bufio.Reader) {
		t.Helper()
		for {
			ev := nextHTTPServiceEvent(t, r)
			if ev.name == "project.opened" {
				return
			}
		}
	}
	drainUntilOpened(t, readerA)
	drainUntilOpened(t, readerB)
	for nextDocumentEvent(t, sub).name != "project.opened" {
	}

	// Pause project admission too, proving library & secret events stay independent of the open project.
	unblock, err := lifecycle.gate.block(context.Background(), nil)
	if err != nil {
		t.Fatalf("blocking project gate: %v", err)
	}
	defer unblock()

	addResp2 := requestControlAPIBytes(server, http.MethodPost, "/rigs/library", zipV1, nil)
	requireStatus(t, addResp2, http.StatusOK)
	var pkgAfterSwitch localstore.LibraryPackage
	decodeResponse(t, addResp2, &pkgAfterSwitch)
	assertLibraryEvent(t, readBoth(t, "rig.library.added"), pkgAfterSwitch, archiveSentinel)

	secretPut2 := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/events-demo/secrets/TOKEN", `{"value":"top-secret-across-projects"}`)
	requireStatus(t, secretPut2, http.StatusOK)
	for i, ev := range readBoth(t, "rig.secret.updated") {
		if strings.Contains(string(ev.data), "top-secret-across-projects") {
			t.Fatalf("client %d leaked secret value across projects: %s", i, ev.data)
		}
		var fields map[string]any
		if err := json.Unmarshal(ev.data, &fields); err != nil {
			t.Fatalf("decoding secret event: %v", err)
		}
		if fields["package_id"] != "tfkr/events-demo" || fields["key"] != "TOKEN" {
			t.Fatalf("client %d wanted: tfkr/events-demo TOKEN\ngot: %s", i, ev.data)
		}
	}
}
