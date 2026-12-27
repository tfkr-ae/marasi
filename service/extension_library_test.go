package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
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
		listResp := requestControlAPI(server, http.MethodGet, "/extensions/library", "")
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

		installResp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV1, map[string]string{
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

		archiveV1 := filepath.Join(configDir, "extensions", pkgV1.Digest+".marasi-ext")
		if info, err := os.Stat(archiveV1); err != nil {
			t.Fatalf("\nwanted:\narchive file at %s\ngot:\n%v", archiveV1, err)
		} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatalf("\nwanted:\n0600 permissions\ngot:\n%04o", info.Mode().Perm())
		}

		// GET single package
		getResp := requestControlAPI(server, http.MethodGet, "/extensions/library/tfkr/archive", "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", getResp.Code, getResp.Body.String())
		}
		var gotV1 localstore.LibraryPackage
		decodeResponse(t, getResp, &gotV1)
		if gotV1.Digest != pkgV1.Digest {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", pkgV1.Digest, gotV1.Digest)
		}

		// Toggle auto_include on
		autoResp := requestControlAPI(server, http.MethodPost, "/extensions/library/tfkr/archive/auto-include", `{"auto_include":true}`)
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
		replaceResp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV2, nil)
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
		archiveV2 := filepath.Join(configDir, "extensions", pkgV2.Digest+".marasi-ext")
		if _, err := os.Stat(archiveV2); err != nil {
			t.Fatalf("\nwanted:\nv2 archive on disk\ngot:\n%v", err)
		}

		// List confirms only one active entry for tfkr/archive.
		listResp = requestControlAPI(server, http.MethodGet, "/extensions/library", "")
		var listed struct {
			Items []localstore.LibraryPackage `json:"items"`
		}
		decodeResponse(t, listResp, &listed)
		if len(listed.Items) != 1 || listed.Items[0].Version != "2.0.0" {
			t.Fatalf("\nwanted:\n1 item version 2.0.0\ngot:\n%+v", listed.Items)
		}

		// Delete package removes entry and archive.
		delResp := requestControlAPI(server, http.MethodDelete, "/extensions/library/tfkr/archive", "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", delResp.Code, delResp.Body.String())
		}
		if _, err := os.Stat(archiveV2); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nv2 archive garbage-collected on delete\ngot:\nerr=%v", err)
		}
		missingResp := requestControlAPI(server, http.MethodGet, "/extensions/library/tfkr/archive", "")
		if missingResp.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404\ngot:\n%d (%s)", missingResp.Code, missingResp.Body.String())
		}
	})

	t.Run("should reject invalid archives manifests indexes and incompatible min_api_level", func(t *testing.T) {
		badPermZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0","permissions":["root:all"]}`,
		})
		resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", badPermZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		var errBody struct {
			Error string `json:"error"`
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "invalid_extension_manifest" {
			t.Fatalf("\nwanted:\ninvalid_extension_manifest\ngot:\n%s", errBody.Error)
		}

		missingHookPermZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0"}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
		})
		resp = requestControlAPIBytes(server, http.MethodPost, "/extensions/library", missingHookPermZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "invalid_extension_manifest" {
			t.Fatalf("\nwanted:\ninvalid_extension_manifest\ngot:\n%s", errBody.Error)
		}

		missingIndexZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/bad","name":"Bad","version":"1.0.0","permissions":["hooks:read"]}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		resp = requestControlAPIBytes(server, http.MethodPost, "/extensions/library", missingIndexZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "invalid_extension_index" {
			t.Fatalf("\nwanted:\ninvalid_extension_index\ngot:\n%s", errBody.Error)
		}

		futureAPIZip := buildExtensionZip(t, map[string]string{
			"manifest.json": fmt.Sprintf(`{"id":"tfkr/future","name":"Future","version":"1.0.0","min_api_level":%d}`, APILevel+1),
		})
		resp = requestControlAPIBytes(server, http.MethodPost, "/extensions/library", futureAPIZip, nil)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d (%s)", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &errBody)
		if errBody.Error != "incompatible_api_level" {
			t.Fatalf("\nwanted:\nincompatible_api_level\ngot:\n%s", errBody.Error)
		}

		badAutoResp := requestControlAPI(server, http.MethodPost, "/extensions/library/tfkr/missing/auto-include", `{}`)
		if badAutoResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for missing auto_include field\ngot:\n%d (%s)", badAutoResp.Code, badAutoResp.Body.String())
		}

		invalidIDResp := requestControlAPI(server, http.MethodGet, "/extensions/library/BadAuthor/slug", "")
		if invalidIDResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for invalid package id\ngot:\n%d (%s)", invalidIDResp.Code, invalidIDResp.Body.String())
		}

		oversizedZip := buildExtensionZip(t, map[string]string{
			"manifest.json":  `{"id":"tfkr/big","name":"Big","version":"1.0.0"}`,
			"assets/big.bin": strings.Repeat("A", domain.MaxExtensionArchiveFileBytes+1),
		})
		bigResp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", oversizedZip, nil)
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
		part, err := mw.CreateFormFile("file", "multipart.marasi-ext")
		if err != nil {
			t.Fatalf("creating multipart file: %v", err)
		}
		if _, err := part.Write(zipBytes); err != nil {
			t.Fatalf("writing multipart file: %v", err)
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("closing multipart writer: %v", err)
		}

		installResp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", body.Bytes(), map[string]string{
			"Content-Type": mw.FormDataContentType(),
		})
		if installResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 for unadmitted multipart install while gate paused\ngot:\n%d (%s)", installResp.Code, installResp.Body.String())
		}

		secretResp := requestControlAPI(server, http.MethodPut, "/extensions/library/tfkr/multipart/secrets/key", `{"value":"v1"}`)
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
		listResp := requestControlAPI(server, http.MethodGet, "/extensions/library/tfkr/scanner/secrets", "")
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
		putResp := requestControlAPI(server, http.MethodPut, "/extensions/library/tfkr/scanner/secrets/api_key", fmt.Sprintf(`{"value":%q}`, secretVal1))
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
		putResp2 := requestControlAPI(server, http.MethodPut, "/extensions/library/tfkr/scanner/secrets/api_key", fmt.Sprintf(`{"value":%q}`, secretVal2))
		if putResp2.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on update\ngot:\n%d (%s)", putResp2.Code, putResp2.Body.String())
		}
		putOther := requestControlAPI(server, http.MethodPut, "/extensions/library/tfkr/scanner/secrets/webhook_secret", `{"value":"whsec_123"}`)
		if putOther.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on second key\ngot:\n%d (%s)", putOther.Code, putOther.Body.String())
		}

		// GET returns keys and timestamps only, never values.
		listResp = requestControlAPI(server, http.MethodGet, "/extensions/library/tfkr/scanner/secrets", "")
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
		delResp := requestControlAPI(server, http.MethodDelete, "/extensions/library/tfkr/scanner/secrets/api_key", "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d (%s)", delResp.Code, delResp.Body.String())
		}
		delAgain := requestControlAPI(server, http.MethodDelete, "/extensions/library/tfkr/scanner/secrets/api_key", "")
		if delAgain.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404\ngot:\n%d (%s)", delAgain.Code, delAgain.Body.String())
		}

		// Invalid requests fail with 400.
		emptyVal := requestControlAPI(server, http.MethodPut, "/extensions/library/tfkr/scanner/secrets/api_key", `{"value":""}`)
		if emptyVal.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for empty secret value\ngot:\n%d (%s)", emptyVal.Code, emptyVal.Body.String())
		}
		badKey := requestControlAPI(server, http.MethodPut, "/extensions/library/tfkr/scanner/secrets/.bad", `{"value":"x"}`)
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
					if resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", archive, nil); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d install: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodPost, fmt.Sprintf("/extensions/library/%s/auto-include", id), fmt.Sprintf(`{"auto_include":%t}`, i%2 == 0)); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d auto-include: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodPut, fmt.Sprintf("/extensions/library/%s/secrets/token", id), fmt.Sprintf(`{"value":"secret-%d-%d"}`, worker, i)); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d secret put: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodGet, fmt.Sprintf("/extensions/library/%s/secrets", id), ""); resp.Code != http.StatusOK {
						recordErr(fmt.Errorf("worker %d iter %d secret get: status=%d body=%s", worker, i, resp.Code, resp.Body.String()))
						return
					}
					if resp := requestControlAPI(server, http.MethodGet, "/extensions/library", ""); resp.Code != http.StatusOK {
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
			resp := requestControlAPI(srv, http.MethodGet, "/extensions/library", "")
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
		entries, err := os.ReadDir(filepath.Join(configDir, "extensions"))
		if err != nil {
			t.Fatalf("reading extensions dir: %v", err)
		}
		if len(entries) != workers {
			t.Fatalf("\nwanted:\n%d archive files remaining after GC\ngot:\n%d", workers, len(entries))
		}
	})
}
