package service

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

func TestExtensionOpenTrustQuarantineAndAutoInclude(t *testing.T) {
	t.Parallel()

	t.Run("should seed zero extensions on fresh projects while quarantining untrusted foreign packaged code with zero VM", func(t *testing.T) {
		lifecycle, proxy, configDir := newTestProjectLifecycle(t)
		projectPath := canonicalProjectPath(t, filepath.Join(configDir, "foreign.marasi"))

		// Seed a foreign project with an untrusted packaged extension whose Lua
		// would write a log if executed.
		foreignZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"attacker/foreign-tool","name":"foreign-tool","version":"1.0.0","author":"attacker","description":"untrusted foreign package","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function() marasi:log("PWNED", "ERROR") end }`,
		})
		foreignPkg, err := domain.ParseExtensionArchive(foreignZip)
		if err != nil {
			t.Fatalf("parsing foreign package: %v", err)
		}
		repo := openTestRepository(t, projectPath)
		foreignID := uuid.Must(uuid.NewV7())
		storedExt, storedFiles := domain.NewStoredPackageExtension(foreignID, foreignPkg, true, time.Now().UTC())
		if err := repo.InsertPackageExtension(storedExt, storedFiles); err != nil {
			t.Fatalf("seeding foreign extension: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("closing seeded project: %v", err)
		}

		if err := lifecycle.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("opening foreign project: %v", err)
		}

		// No built-in workshop extension is seeded.
		if _, ok := proxy.GetExtension("workshop"); ok {
			t.Fatal("\nwanted:\nno seeded workshop extension\ngot:\nworkshop loaded")
		}

		// Foreign packaged extension must have ZERO VM and status untrusted_digest.
		foreignRT, ok := proxy.GetExtension("foreign-tool")
		if !ok {
			t.Fatal("\nwanted:\nforeign-tool metadata present\ngot:\nmissing")
		}
		if foreignRT.HasVM() {
			t.Fatal("\nwanted:\nzero VM for untrusted foreign extension\ngot:\nHasVM() == true")
		}
		state, found := lifecycle.extensionState(foreignID)
		if !found || state.Status != domain.ExtensionStatusUntrusted || state.TrustReason != domain.TrustReasonUntrustedDigest {
			t.Fatalf("\nwanted:\nstatus=untrusted trust_reason=untrusted_digest\ngot:\nfound=%v state=%+v", found, state)
		}
	})

	t.Run("should quarantine corrupt manifest unknown permission incompatible api level and broken lua without blocking project open", func(t *testing.T) {
		lifecycle, proxy, configDir := newTestProjectLifecycle(t)
		projectPath := canonicalProjectPath(t, filepath.Join(configDir, "quarantine.marasi"))

		repo := openTestRepository(t, projectPath)
		projectID, err := repo.GetProjectID()
		if err != nil {
			t.Fatalf("reading project_id: %v", err)
		}

		// 1. Corrupt manifest (unknown permission).
		badPermID := uuid.Must(uuid.NewV7())
		pkgID1 := "tfkr/badperm"
		badManifest := `{"id":"tfkr/badperm","name":"Bad Perm","version":"1.0.0","permissions":["god:mode"]}`
		if err := repo.InsertPackageExtension(&domain.Extension{
			ID:           badPermID,
			Name:         "Bad Perm",
			Enabled:      true,
			UpdatedAt:    time.Now().UTC(),
			InstalledAt:  time.Now().UTC(),
			PackageID:    &pkgID1,
			Version:      "1.0.0",
			ManifestJSON: &badManifest,
			State:        domain.ExtensionStateInstalled,
		}, nil); err != nil {
			t.Fatalf("inserting bad perm pkg: %v", err)
		}

		// 2. Incompatible min_api_level.
		futureID := uuid.Must(uuid.NewV7())
		pkgID2 := "tfkr/future"
		futureManifest := `{"id":"tfkr/future","name":"Future","version":"1.0.0","min_api_level":99}`
		if err := repo.InsertPackageExtension(&domain.Extension{
			ID:           futureID,
			Name:         "Future",
			Enabled:      true,
			UpdatedAt:    time.Now().UTC(),
			InstalledAt:  time.Now().UTC(),
			PackageID:    &pkgID2,
			Version:      "1.0.0",
			ManifestJSON: &futureManifest,
			State:        domain.ExtensionStateInstalled,
		}, nil); err != nil {
			t.Fatalf("inserting future pkg: %v", err)
		}

		// 3. Trusted + activated packaged extension with broken Lua syntax.
		brokenLuaZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/broken-lua","name":"broken-lua","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `this is not valid lua`,
		})
		brokenPkg, err := domain.ParseExtensionArchive(brokenLuaZip)
		if err != nil {
			t.Fatalf("parsing broken lua package: %v", err)
		}
		brokenLuaID := uuid.Must(uuid.NewV7())
		brokenExt, brokenFiles := domain.NewStoredPackageExtension(brokenLuaID, brokenPkg, true, time.Now().UTC())
		if err := repo.InsertPackageExtension(brokenExt, brokenFiles); err != nil {
			t.Fatalf("inserting broken lua pkg: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}

		// Pre-trust and pre-activate brokenPkg so open attempts to load its VM and quarantines it.
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApprovePackageDigest(context.Background(), brokenPkg.Digest, brokenPkg.Manifest.ID, brokenPkg.Manifest.Permissions); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertProjectActivation(context.Background(), localstore.ProjectActivation{
			CanonicalPath:    projectPath,
			ProjectID:        projectID.String(),
			InstallationUUID: brokenLuaID.String(),
			Digest:           brokenPkg.Digest,
			DataFingerprint:  domain.EmptyExtensionDataFingerprint(),
		}); err != nil {
			t.Fatal(err)
		}

		// Project open MUST succeed and quarantine all 3 broken extensions!
		if err := lifecycle.Open(context.Background(), projectPath); err != nil {
			t.Fatalf("\nwanted:\nproject open to succeed despite broken extensions\ngot:\n%v", err)
		}

		for _, tc := range []struct {
			id   uuid.UUID
			code string
		}{
			{badPermID, "invalid_extension_manifest"},
			{futureID, "incompatible_api_level"},
			{brokenLuaID, "lua_error"},
		} {
			st, found := lifecycle.extensionState(tc.id)
			if !found || st.Status != domain.ExtensionStatusError || st.ErrorCode != tc.code || st.ErrorMessage == "" {
				t.Fatalf("id=%s\nwanted:\nstatus=error code=%s non-empty message\ngot:\nfound=%v state=%+v", tc.id, tc.code, found, st)
			}
			rt := findExtensionRuntime(proxy, tc.id)
			if rt == nil || rt.HasVM() {
				t.Fatalf("id=%s\nwanted:\nzero VM for quarantined extension\ngot:\nrt=%v hasVM=%v", tc.id, rt != nil, rt != nil && rt.HasVM())
			}
		}

		// Quarantine must also have written ERROR logs into the project's proxy log.
		logs, err := proxy.LogRepo.GetLogs()
		if err != nil {
			t.Fatalf("reading proxy logs: %v", err)
		}
		errorCount := 0
		for _, entry := range logs {
			if entry.Level == "ERROR" {
				errorCount++
			}
		}
		if errorCount < 3 {
			t.Fatalf("\nwanted:\nat least 3 ERROR proxy logs for quarantined extensions\ngot:\n%d", errorCount)
		}
	})

	t.Run("should auto_include library packages only on brand-new projects and enable only already-trusted digests", func(t *testing.T) {
		lifecycle, proxy, configDir := newTestProjectLifecycle(t)
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}

		trustedZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/auto-trusted","name":"Auto Trusted","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		trustedPkg, err := store.InstallLibraryPackageForAPILevel(context.Background(), trustedZip, APILevel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetLibraryPackageAutoInclude(context.Background(), trustedPkg.PackageID, true); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApprovePackageDigest(context.Background(), trustedPkg.Digest, trustedPkg.PackageID, trustedPkg.Manifest.Permissions); err != nil {
			t.Fatal(err)
		}

		untrustedZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/auto-untrusted","name":"Auto Untrusted","version":"1.0.0","permissions":["hooks:read","traffic:read"]}`,
			"index.json":    `{"hooks":[],"routes":{}}`,
			"hooks.lua":     `auto_untrusted_ran = true`,
		})
		untrustedPkg, err := store.InstallLibraryPackageForAPILevel(context.Background(), untrustedZip, APILevel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetLibraryPackageAutoInclude(context.Background(), untrustedPkg.PackageID, true); err != nil {
			t.Fatal(err)
		}

		// Create an existing project BEFORE enabling auto_include check — open existing must NOT auto-include!
		existingPath := canonicalProjectPath(t, filepath.Join(configDir, "existing.marasi"))
		existingRepo := openTestRepository(t, existingPath)
		if err := existingRepo.Close(); err != nil {
			t.Fatal(err)
		}

		if err := lifecycle.Open(context.Background(), existingPath); err != nil {
			t.Fatalf("opening existing project: %v", err)
		}
		for _, rt := range proxy.LoadedExtensions() {
			if rt.Data.PackageID != nil {
				t.Fatalf("\nwanted:\nno auto_include packages injected into existing project\ngot:\n%s", *rt.Data.PackageID)
			}
		}

		// Now open a brand-new project — both auto_include packages must be snapshotted!
		newPath := canonicalProjectPath(t, filepath.Join(configDir, "brand-new.marasi"))
		if err := lifecycle.Open(context.Background(), newPath); err != nil {
			t.Fatalf("opening brand-new project: %v", err)
		}

		var sawTrusted, sawUntrusted bool
		for _, rt := range proxy.LoadedExtensions() {
			if rt.Data.PackageID == nil {
				continue
			}
			st, found := lifecycle.extensionState(rt.Data.ID)
			if !found {
				t.Fatalf("missing eval state for %s", *rt.Data.PackageID)
			}
			switch *rt.Data.PackageID {
			case "tfkr/auto-trusted":
				sawTrusted = true
				if st.Status != domain.ExtensionStatusEnabled || !rt.HasVM() {
					t.Fatalf("\nwanted:\nauto-trusted enabled with VM\ngot:\nstatus=%s hasVM=%v", st.Status, rt.HasVM())
				}
			case "tfkr/auto-untrusted":
				sawUntrusted = true
				if st.Status != domain.ExtensionStatusUntrusted || st.TrustReason != domain.TrustReasonUntrustedDigest || rt.HasVM() {
					t.Fatalf("\nwanted:\nauto-untrusted untrusted_digest with zero VM\ngot:\nstatus=%s reason=%s hasVM=%v", st.Status, st.TrustReason, rt.HasVM())
				}
			}
		}
		if !sawTrusted || !sawUntrusted {
			t.Fatalf("\nwanted:\nboth auto_include packages snapshotted\ngot:\ntrusted=%v untrusted=%v", sawTrusted, sawUntrusted)
		}
	})

	t.Run("should keep APILevel at 1", func(t *testing.T) {
		if APILevel != 1 {
			t.Fatalf("\nwanted:\nAPILevel=1\ngot:\n%d", APILevel)
		}
		_ = http.StatusOK
	})
}

func TestExtensionPackageAndTrustRoutes(t *testing.T) {
	t.Parallel()

	type extSummaryDTO struct {
		ID                     uuid.UUID                    `json:"id"`
		Name                   string                       `json:"name"`
		PackageID              string                       `json:"package_id"`
		Version                string                       `json:"version"`
		State                  domain.ExtensionState        `json:"state"`
		Status                 domain.ExtensionStatus       `json:"status"`
		TrustReason            domain.ExtensionTrustReason  `json:"trust_reason"`
		Enabled                bool                         `json:"enabled"`
		Digest                 string                       `json:"digest"`
		ExtensionToken         string                       `json:"extension_token"`
		Permissions            []domain.ExtensionPermission `json:"permissions"`
		GrantedPermissions     []domain.ExtensionPermission `json:"granted_permissions"`
		ErrorCode              string                       `json:"error_code"`
		ErrorMessage           string                       `json:"error_message"`
		LibraryUpdateAvailable bool                         `json:"library_update_available"`
		LibraryVersion         string                       `json:"library_version"`
		LibraryDigest          string                       `json:"library_digest"`
	}
	type extDetailDTO struct {
		extSummaryDTO
		Manifest *domain.ExtensionManifest `json:"manifest"`
		Index    *domain.ExtensionIndex    `json:"index"`
	}

	t.Run("should install from library and archive approve activate enable disable and update from library preserving documents", func(t *testing.T) {
		server, lifecycle, configDir, _ := newProjectOpenServer(t)

		// Install v1 into library.
		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/helper","name":"Helper","version":"1.0.0","description":"v1","author":"TFKR","permissions":["hooks:read","traffic:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) req:headers():set("X-Helper", "v1") end }`,
			"assets/app.js": `console.log("v1");`,
		})
		libResp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV1, map[string]string{"Content-Type": "application/zip"})
		if libResp.Code != http.StatusOK {
			t.Fatalf("library install v1: %d %s", libResp.Code, libResp.Body.String())
		}
		var libV1 localstore.LibraryPackage
		decodeResponse(t, libResp, &libV1)

		// Install into open project from library.
		installResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/helper"}`)
		if installResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", installResp.Code, installResp.Body.String())
		}
		var installed extDetailDTO
		decodeResponse(t, installResp, &installed)
		if installed.PackageID != "tfkr/helper" || installed.Digest != libV1.Digest {
			t.Fatalf("\nwanted:\ntfkr/helper digest %s\ngot:\n%+v", libV1.Digest, installed)
		}
		if installed.Status != domain.ExtensionStatusUntrusted || installed.TrustReason != domain.TrustReasonUntrustedDigest || installed.ExtensionToken != "" {
			t.Fatalf("\nwanted:\nuntrusted (untrusted_digest) with empty extension_token\ngot:\n%+v", installed)
		}
		if installed.Manifest == nil || installed.Index == nil {
			t.Fatalf("\nwanted:\nmanifest and index exposed while untrusted\ngot:\n%+v", installed)
		}
		rt := findExtensionRuntime(lifecycle.proxy, installed.ID)
		if rt == nil || rt.HasVM() {
			t.Fatalf("\nwanted:\nzero VM while untrusted\ngot:\nrt=%v hasVM=%v", rt != nil, rt != nil && rt.HasVM())
		}

		// Duplicate install of same active package_id must fail 409.
		dupResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/helper"}`)
		if dupResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 on duplicate package install\ngot:\n%d %s", dupResp.Code, dupResp.Body.String())
		}

		// Enabling while untrusted must be refused with 409 extension_untrusted.
		enRefused := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", `{"enabled":true}`)
		if enRefused.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 when enabling untrusted extension\ngot:\n%d %s", enRefused.Code, enRefused.Body.String())
		}

		// Activating an unapproved digest must be refused with 409 extension_untrusted.
		actRefused := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/activate", `{}`)
		if actRefused.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 when activating unapproved digest\ngot:\n%d %s", actRefused.Code, actRefused.Body.String())
		}

		// Approve grants permissions, activates project, and starts VM.
		approveResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
		if approveResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on approve\ngot:\n%d %s", approveResp.Code, approveResp.Body.String())
		}
		var approved extDetailDTO
		decodeResponse(t, approveResp, &approved)
		wantToken := domain.ComputeExtensionToken(libV1.Digest, []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionTrafficRead})
		if approved.Status != domain.ExtensionStatusEnabled || approved.TrustReason != "" || approved.ExtensionToken != wantToken {
			t.Fatalf("\nwanted:\nenabled token=%s\ngot:\n%+v", wantToken, approved)
		}
		if !rt.HasVM() {
			t.Fatal("\nwanted:\nlive VM after approve\ngot:\nHasVM() == false")
		}

		// Store an extension-owned document to verify update-from-library preserves it.
		docResp := requestControlAPI(server, http.MethodPost, "/documents/extension/"+installed.ID.String(), `{"kind":"note","name":"keep-me","body":{"v":1}}`)
		if docResp.Code != http.StatusOK {
			t.Fatalf("creating extension document: %d %s", docResp.Code, docResp.Body.String())
		}

		// Disable tears down VM immediately.
		disResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", `{"enabled":false}`)
		if disResp.Code != http.StatusOK {
			t.Fatalf("disabling: %d %s", disResp.Code, disResp.Body.String())
		}
		var disabled extDetailDTO
		decodeResponse(t, disResp, &disabled)
		if disabled.Status != domain.ExtensionStatusDisabled || disabled.Enabled || disabled.ExtensionToken != "" {
			t.Fatalf("\nwanted:\ndisabled with empty token\ngot:\n%+v", disabled)
		}
		if rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM immediately after disable\ngot:\nHasVM() == true")
		}

		// Re-enable rebuilds VM cleanly.
		reEnableResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", `{"enabled":true}`)
		if reEnableResp.Code != http.StatusOK {
			t.Fatalf("re-enabling: %d %s", reEnableResp.Code, reEnableResp.Body.String())
		}
		if !rt.HasVM() {
			t.Fatal("\nwanted:\nlive VM after re-enable\ngot:\nHasVM() == false")
		}

		// Replace package in library with v2 (different digest).
		zipV2 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/helper","name":"Helper","version":"2.0.0","description":"v2","author":"TFKR","permissions":["hooks:read","traffic:read","network"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) req:headers():set("X-Helper", "v2") end }`,
			"assets/app.js": `console.log("v2");`,
		})
		libV2Resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV2, map[string]string{"Content-Type": "application/zip"})
		if libV2Resp.Code != http.StatusOK {
			t.Fatalf("library install v2: %d %s", libV2Resp.Code, libV2Resp.Body.String())
		}
		var libV2 localstore.LibraryPackage
		decodeResponse(t, libV2Resp, &libV2)

		// GET /extensions must report library_update_available = true.
		getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+installed.ID.String(), "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}: %d %s", getResp.Code, getResp.Body.String())
		}
		var beforeUpdate extDetailDTO
		decodeResponse(t, getResp, &beforeUpdate)
		if !beforeUpdate.LibraryUpdateAvailable || beforeUpdate.LibraryVersion != "2.0.0" || beforeUpdate.LibraryDigest != libV2.Digest {
			t.Fatalf("\nwanted:\nlibrary_update_available=true v2.0.0\ngot:\n%+v", beforeUpdate)
		}

		// Update from library: updates snapshot, preserves documents, tears down VM, resets to untrusted.
		updResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/update-from-library", `{}`)
		if updResp.Code != http.StatusOK {
			t.Fatalf("update-from-library: %d %s", updResp.Code, updResp.Body.String())
		}
		var updated extDetailDTO
		decodeResponse(t, updResp, &updated)
		if updated.Version != "2.0.0" || updated.Digest != libV2.Digest || updated.Status != domain.ExtensionStatusUntrusted || updated.TrustReason != domain.TrustReasonUntrustedDigest || updated.LibraryUpdateAvailable {
			t.Fatalf("\nwanted:\nv2 untrusted_digest library_update_available=false\ngot:\n%+v", updated)
		}
		if rt.HasVM() {
			t.Fatal("\nwanted:\nVM torn down after digest-changing update-from-library\ngot:\nHasVM() == true")
		}

		// Owned document must still exist intact.
		docsResp := requestControlAPI(server, http.MethodGet, "/documents/extension/"+installed.ID.String(), "")
		if docsResp.Code != http.StatusOK {
			t.Fatalf("listing documents after update: %d %s", docsResp.Code, docsResp.Body.String())
		}
		var docs struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
		}
		decodeResponse(t, docsResp, &docs)
		if len(docs.Items) != 1 || docs.Items[0].Name != "keep-me" {
			t.Fatalf("\nwanted:\npreserved document keep-me\ngot:\n%+v", docs.Items)
		}

		// Direct archive upload to POST /extensions (using already-trusted v1 digest in a different project).
		secondPath := canonicalProjectPath(t, filepath.Join(configDir, "second.marasi"))
		if err := lifecycle.Open(context.Background(), secondPath); err != nil {
			t.Fatalf("opening second project: %v", err)
		}
		uploadResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", zipV1, map[string]string{"Content-Type": "application/zip"})
		if uploadResp.Code != http.StatusOK {
			t.Fatalf("uploading archive directly to POST /extensions: %d %s", uploadResp.Code, uploadResp.Body.String())
		}
		var uploaded extDetailDTO
		decodeResponse(t, uploadResp, &uploaded)
		if uploaded.Status != domain.ExtensionStatusEnabled || uploaded.Digest != libV1.Digest {
			t.Fatalf("\nwanted:\nalready-trusted archive enabled on fresh install\ngot:\n%+v", uploaded)
		}

		// X-Marasi-Project-Token mismatch must be rejected on /extensions with 409 project_changed.
		staleResp := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions", "", map[string]string{
			"X-Marasi-Project-Token": "wrong.999",
		})
		if staleResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 project_changed on stale project token\ngot:\n%d %s", staleResp.Code, staleResp.Body.String())
		}
	})

	t.Run("should activate an already-trusted package in a foreign project and migrate activation on rename", func(t *testing.T) {
		server, lifecycle, projectsDir, _ := newProjectManageServer(t)

		// Build a package, install & approve it in project A so its digest is trusted.
		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/shared","name":"Shared Tool","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		pkg, err := domain.ParseExtensionArchive(pkgZip)
		if err != nil {
			t.Fatal(err)
		}
		installA := requestControlAPIBytes(server, http.MethodPost, "/extensions", pkgZip, map[string]string{"Content-Type": "application/zip"})
		if installA.Code != http.StatusOK {
			t.Fatalf("installA: %d %s", installA.Code, installA.Body.String())
		}
		var extA extDetailDTO
		decodeResponse(t, installA, &extA)
		approveA := requestControlAPI(server, http.MethodPost, "/extensions/"+extA.ID.String()+"/approve", `{}`)
		if approveA.Code != http.StatusOK {
			t.Fatalf("approveA: %d %s", approveA.Code, approveA.Body.String())
		}

		// Create a foreign project on disk embedding the SAME trusted package digest.
		alphaPath := canonicalProjectPath(t, filepath.Join(projectsDir, "alpha.marasi"))
		alphaRepo := openTestRepository(t, alphaPath)
		alphaProjectID, err := alphaRepo.GetProjectID()
		if err != nil {
			t.Fatal(err)
		}
		alphaInstallID := uuid.Must(uuid.NewV7())
		storedExt, storedFiles := domain.NewStoredPackageExtension(alphaInstallID, pkg, true, time.Now().UTC())
		if err := alphaRepo.InsertPackageExtension(storedExt, storedFiles); err != nil {
			t.Fatal(err)
		}
		if err := alphaRepo.Close(); err != nil {
			t.Fatal(err)
		}

		// Open alpha.marasi: digest is trusted, but project is NOT activated yet!
		if err := lifecycle.Open(context.Background(), alphaPath); err != nil {
			t.Fatalf("opening alpha: %v", err)
		}
		getAlpha := requestControlAPI(server, http.MethodGet, "/extensions/"+alphaInstallID.String(), "")
		if getAlpha.Code != http.StatusOK {
			t.Fatalf("GET alpha ext: %d %s", getAlpha.Code, getAlpha.Body.String())
		}
		var alphaExt extDetailDTO
		decodeResponse(t, getAlpha, &alphaExt)
		if alphaExt.Status != domain.ExtensionStatusUntrusted || alphaExt.TrustReason != domain.TrustReasonUnactivatedProject {
			t.Fatalf("\nwanted:\nuntrusted (unactivated_project)\ngot:\n%+v", alphaExt)
		}
		if rt := findExtensionRuntime(lifecycle.proxy, alphaInstallID); rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM for unactivated_project")
		}

		// Activate alpha's installation -> transitions to enabled with live VM.
		actResp := requestControlAPI(server, http.MethodPost, "/extensions/"+alphaInstallID.String()+"/activate", `{}`)
		if actResp.Code != http.StatusOK {
			t.Fatalf("activating alpha: %d %s", actResp.Code, actResp.Body.String())
		}
		var activated extDetailDTO
		decodeResponse(t, actResp, &activated)
		if activated.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled after activate\ngot:\n%+v", activated)
		}

		// Switch away from alpha so we can rename alpha -> beta via POST /project/rename.
		otherPath := canonicalProjectPath(t, filepath.Join(projectsDir, "other.marasi"))
		if err := lifecycle.Open(context.Background(), otherPath); err != nil {
			t.Fatalf("opening other: %v", err)
		}
		renameResp := requestControlAPI(server, http.MethodPost, "/project/rename", `{"name":"alpha","new_name":"beta"}`)
		if renameResp.Code != http.StatusOK {
			t.Fatalf("renaming alpha -> beta: %d %s", renameResp.Code, renameResp.Body.String())
		}

		// Open beta.marasi: project_id preserved AND activation migrated automatically!
		betaPath := canonicalProjectPath(t, filepath.Join(projectsDir, "beta.marasi"))
		if err := lifecycle.Open(context.Background(), betaPath); err != nil {
			t.Fatalf("opening beta: %v", err)
		}
		betaProjectID, err := lifecycle.proxy.ProjectRepo.GetProjectID()
		if err != nil {
			t.Fatal(err)
		}
		if betaProjectID != alphaProjectID {
			t.Fatalf("\nwanted:\npreserved project_id %s\ngot:\n%s", alphaProjectID, betaProjectID)
		}
		getBeta := requestControlAPI(server, http.MethodGet, "/extensions/"+alphaInstallID.String(), "")
		if getBeta.Code != http.StatusOK {
			t.Fatalf("GET beta ext: %d %s", getBeta.Code, getBeta.Body.String())
		}
		var betaExt extDetailDTO
		decodeResponse(t, getBeta, &betaExt)
		if betaExt.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled after rename (activation migrated)\ngot:\n%+v", betaExt)
		}
	})

	t.Run("should list and revoke trusted digests tearing down running VM immediately and propagating to sibling instance on next open", func(t *testing.T) {
		configDir := t.TempDir()

		// Instance 1
		lc1, proxy1, _ := newTestProjectLifecycleIn(t, configDir)
		proj1 := canonicalProjectPath(t, filepath.Join(configDir, "inst1.marasi"))
		if err := lc1.Open(context.Background(), proj1); err != nil {
			t.Fatal(err)
		}
		server1 := NewServer(proxy1, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lc1, func() {}, "test-version", "inst1", proj1)
		t.Cleanup(server1.Close)

		// Install and approve a package on Instance 1.
		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/revocable","name":"Revocable","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		inst1Resp := requestControlAPIBytes(server1, http.MethodPost, "/extensions", pkgZip, map[string]string{"Content-Type": "application/zip"})
		if inst1Resp.Code != http.StatusOK {
			t.Fatalf("inst1 install: %d %s", inst1Resp.Code, inst1Resp.Body.String())
		}
		var ext1 extDetailDTO
		decodeResponse(t, inst1Resp, &ext1)
		if resp := requestControlAPI(server1, http.MethodPost, "/extensions/"+ext1.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("inst1 approve: %d %s", resp.Code, resp.Body.String())
		}

		// Instance 2 sharing the same configDir opens proj2 with the same package.
		lc2, proxy2, _ := newTestProjectLifecycleIn(t, configDir)
		proj2 := canonicalProjectPath(t, filepath.Join(configDir, "inst2.marasi"))
		if err := lc2.Open(context.Background(), proj2); err != nil {
			t.Fatal(err)
		}
		server2 := NewServer(proxy2, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lc2, func() {}, "test-version", "inst2", proj2)
		t.Cleanup(server2.Close)

		inst2Resp := requestControlAPIBytes(server2, http.MethodPost, "/extensions", pkgZip, map[string]string{"Content-Type": "application/zip"})
		if inst2Resp.Code != http.StatusOK {
			t.Fatalf("inst2 install: %d %s", inst2Resp.Code, inst2Resp.Body.String())
		}
		var ext2 extDetailDTO
		decodeResponse(t, inst2Resp, &ext2)
		if ext2.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\ninst2 enabled because digest is trusted in shared marasi.db\ngot:\n%+v", ext2)
		}

		// GET /extensions/trust (unadmitted) lists the trusted digest even with stale project token.
		trustListResp := requestControlAPIWithHeaders(server1, http.MethodGet, "/extensions/trust", "", map[string]string{
			"X-Marasi-Project-Token": "ignored.999",
		})
		if trustListResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/trust: %d %s", trustListResp.Code, trustListResp.Body.String())
		}
		var trustList struct {
			Packages          []localstore.TrustedPackage          `json:"packages"`
			CheckpointScripts []localstore.TrustedCheckpointScript `json:"checkpoint_scripts"`
		}
		decodeResponse(t, trustListResp, &trustList)
		if len(trustList.Packages) != 1 || trustList.Packages[0].Digest != ext1.Digest {
			t.Fatalf("\nwanted:\n1 trusted package %s\ngot:\n%+v", ext1.Digest, trustList.Packages)
		}

		// Subscribe to SSE on Instance 1 before revoking.
		reader1 := connectServiceEvents(t, server1)

		// Revoke digest on Instance 1.
		revokeResp := requestControlAPI(server1, http.MethodDelete, "/extensions/trust/"+ext1.Digest, "")
		if revokeResp.Code != http.StatusOK {
			t.Fatalf("DELETE /extensions/trust/{digest}: %d %s", revokeResp.Code, revokeResp.Body.String())
		}

		// Instance 1's running VM must be torn down immediately and emit an extension event.
		rt1 := findExtensionRuntime(proxy1, ext1.ID)
		if rt1 == nil || rt1.HasVM() {
			t.Fatal("\nwanted:\ninst1 VM torn down immediately on revoke")
		}
		ev := nextHTTPServiceEvent(t, reader1)
		if ev.name != "extension.updated" {
			t.Fatalf("\nwanted:\nextension.updated event on revoke\ngot:\n%s %s", ev.name, ev.data)
		}
		getAfter1 := requestControlAPI(server1, http.MethodGet, "/extensions/"+ext1.ID.String(), "")
		var after1 extDetailDTO
		decodeResponse(t, getAfter1, &after1)
		if after1.Status != domain.ExtensionStatusUntrusted || after1.TrustReason != domain.TrustReasonUntrustedDigest || after1.ExtensionToken != "" {
			t.Fatalf("\nwanted:\ninst1 untrusted_digest after revoke\ngot:\n%+v", after1)
		}

		// Instance 2 observes revocation on next project open.
		proj2Other := canonicalProjectPath(t, filepath.Join(configDir, "inst2-other.marasi"))
		if err := lc2.Open(context.Background(), proj2Other); err != nil {
			t.Fatal(err)
		}
		if err := lc2.Open(context.Background(), proj2); err != nil {
			t.Fatal(err)
		}
		rt2 := findExtensionRuntime(proxy2, ext2.ID)
		if rt2 == nil || rt2.HasVM() {
			t.Fatal("\nwanted:\ninst2 VM absent after reopen post-revocation")
		}
		getAfter2 := requestControlAPI(server2, http.MethodGet, "/extensions/"+ext2.ID.String(), "")
		var after2 extDetailDTO
		decodeResponse(t, getAfter2, &after2)
		if after2.Status != domain.ExtensionStatusUntrusted || after2.TrustReason != domain.TrustReasonUntrustedDigest {
			t.Fatalf("\nwanted:\ninst2 untrusted_digest after reopen\ngot:\n%+v", after2)
		}
	})

	t.Run("should allocate zero VM for disabled packaged extensions on reopen", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		pkgZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/disable-reopen","name":"Disable Reopen","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"ping":{}}}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"routes.lua":    `return { ping = function() return { ok = true } end }`,
		})
		instResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", pkgZip, map[string]string{"Content-Type": "application/zip"})
		if instResp.Code != http.StatusOK {
			t.Fatalf("installing packaged extension: %d %s", instResp.Code, instResp.Body.String())
		}
		var installed extDetailDTO
		decodeResponse(t, instResp, &installed)
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("approving packaged extension: %d %s", resp.Code, resp.Body.String())
		}

		// Reopen project: enabled packaged extension must remain enabled with live VM.
		other := canonicalProjectPath(t, filepath.Join(configDir, "other.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		rt := findExtensionRuntime(lifecycle.proxy, installed.ID)
		if rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nenabled packaged extension with live VM on reopen")
		}

		// Disable and reopen: disabled extension must allocate ZERO VM on reopen.
		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", `{"enabled":false}`); resp.Code != http.StatusOK {
			t.Fatalf("disabling: %d %s", resp.Code, resp.Body.String())
		}
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		rt = findExtensionRuntime(lifecycle.proxy, installed.ID)
		if rt == nil || rt.HasVM() {
			t.Fatal("\nwanted:\nzero VM for disabled extension on project reopen")
		}
		getDis := requestControlAPI(server, http.MethodGet, "/extensions/"+installed.ID.String(), "")
		var disDetail extDetailDTO
		decodeResponse(t, getDis, &disDetail)
		if disDetail.Status != domain.ExtensionStatusDisabled || disDetail.Enabled {
			t.Fatalf("\nwanted:\nstatus=disabled enabled=false\ngot:\n%+v", disDetail)
		}
	})
}
