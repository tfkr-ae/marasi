package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

func assertExtensionChanged(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusConflict {
		t.Fatalf("\nwanted:\n409 extension_changed\ngot:\n%d %s", response.Code, response.Body.String())
	}
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	decodeResponse(t, response, &payload)
	if payload.Error != "extension_changed" {
		t.Fatalf("\nwanted:\nerror extension_changed\ngot:\n%+v", payload)
	}
}

func expectedExtensionToken(digest string, sortedCSVPermissions string) string {
	h := sha256.New()
	h.Write([]byte("marasi-ext-token-v1\n"))
	h.Write([]byte(digest))
	h.Write([]byte("\n"))
	h.Write([]byte(sortedCSVPermissions))
	return hex.EncodeToString(h.Sum(nil))
}

func TestExtensionTokenExposure(t *testing.T) {
	t.Parallel()

	t.Run("should expose extension_token on reads and SSE events only when approved and enabled", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)

		// Subscribe to the real HTTP SSE /events stream to assert extension_token on wire events.
		reader := connectServiceEvents(t, server)

		drainEvent := func(wantName string) map[string]any {
			t.Helper()
			for {
				ev := nextHTTPServiceEvent(t, reader)
				if ev.name != wantName {
					continue
				}
				var payload map[string]any
				if err := json.Unmarshal([]byte(ev.data), &payload); err != nil {
					t.Fatalf("decoding %s event %q: %v", ev.name, ev.data, err)
				}
				return payload
			}
		}

		// Install a package with unsorted permissions in manifest.json.
		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/tokexp","name":"TokExp","version":"1.0.0","permissions":["traffic:read","hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		installResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", zipV1, map[string]string{"Content-Type": "application/zip"})
		if installResp.Code != http.StatusOK {
			t.Fatalf("install: %d %s", installResp.Code, installResp.Body.String())
		}
		var installed map[string]any
		decodeResponse(t, installResp, &installed)
		extID := installed["id"].(string)
		digest := installed["digest"].(string)
		if _, present := installed["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted when untrusted\ngot:\n%v", installed["extension_token"])
		}
		addedEv := drainEvent("extension.added")
		if _, present := addedEv["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted in extension.added when untrusted\ngot:\n%v", addedEv)
		}

		// Approve -> enabled: token must match exact formula in response, GET reads, and SSE event.
		wantToken := expectedExtensionToken(digest, "hooks:read,traffic:read")
		approveResp := requestControlAPI(server, http.MethodPost, "/extensions/"+extID+"/approve", `{}`)
		if approveResp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", approveResp.Code, approveResp.Body.String())
		}
		var approved map[string]any
		decodeResponse(t, approveResp, &approved)
		if approved["extension_token"] != wantToken {
			t.Fatalf("\nwanted:\nextension_token=%q on approve\ngot:\n%v", wantToken, approved["extension_token"])
		}
		approvedEv := drainEvent("extension.updated")
		if approvedEv["extension_token"] != wantToken {
			t.Fatalf("\nwanted:\nextension_token=%q on extension.updated after approve\ngot:\n%v", wantToken, approvedEv["extension_token"])
		}

		// GET /extensions/{id} and GET /extensions must both expose the exact token.
		getResp := requestControlAPI(server, http.MethodGet, "/extensions/"+extID, "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id}: %d %s", getResp.Code, getResp.Body.String())
		}
		var detail map[string]any
		decodeResponse(t, getResp, &detail)
		if detail["extension_token"] != wantToken {
			t.Fatalf("\nwanted:\nextension_token=%q on GET detail\ngot:\n%v", wantToken, detail["extension_token"])
		}

		listResp := requestControlAPI(server, http.MethodGet, "/extensions", "")
		if listResp.Code != http.StatusOK {
			t.Fatalf("GET /extensions: %d %s", listResp.Code, listResp.Body.String())
		}
		var list struct {
			Items []map[string]any `json:"items"`
		}
		decodeResponse(t, listResp, &list)
		foundInList := false
		for _, item := range list.Items {
			if item["id"] == extID {
				foundInList = true
				if item["extension_token"] != wantToken {
					t.Fatalf("\nwanted:\nextension_token=%q in GET /extensions list\ngot:\n%v", wantToken, item["extension_token"])
				}
			}
		}
		if !foundInList {
			t.Fatalf("extension %s not found in GET /extensions", extID)
		}

		// Disable -> extension_token must be omitted in response, GET read, and extension.enabled event.
		disResp := requestControlAPI(server, http.MethodPost, "/extensions/"+extID+"/enable", `{"enabled":false}`)
		if disResp.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", disResp.Code, disResp.Body.String())
		}
		var disabled map[string]any
		decodeResponse(t, disResp, &disabled)
		if _, present := disabled["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted when disabled\ngot:\n%v", disabled["extension_token"])
		}
		disEv := drainEvent("extension.enabled")
		if _, present := disEv["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted in extension.enabled when disabled\ngot:\n%v", disEv)
		}

		// Re-enable -> extension_token restored in response and extension.enabled event.
		enResp := requestControlAPI(server, http.MethodPost, "/extensions/"+extID+"/enable", `{"enabled":true}`)
		if enResp.Code != http.StatusOK {
			t.Fatalf("re-enable: %d %s", enResp.Code, enResp.Body.String())
		}
		var enabled map[string]any
		decodeResponse(t, enResp, &enabled)
		if enabled["extension_token"] != wantToken {
			t.Fatalf("\nwanted:\nextension_token=%q after re-enable\ngot:\n%v", wantToken, enabled["extension_token"])
		}
		enEv := drainEvent("extension.enabled")
		if enEv["extension_token"] != wantToken {
			t.Fatalf("\nwanted:\nextension_token=%q in extension.enabled after re-enable\ngot:\n%v", wantToken, enEv["extension_token"])
		}

		// Seed a second project containing:
		// 1) An already-trusted digest without local project activation (unactivated_project)
		// 2) An extension in error status (broken Lua on trusted+activated digest)
		// 3) A dormant removed installation (state = 'removed')
		secondPath := canonicalProjectPath(t, filepath.Join(dir, "states.marasi"))
		repo := openTestRepository(t, secondPath)
		projectID, err := repo.GetProjectID()
		if err != nil {
			t.Fatalf("reading project_id: %v", err)
		}

		pkgV1, err := domain.ParseExtensionArchive(zipV1)
		if err != nil {
			t.Fatalf("parsing zipV1: %v", err)
		}
		unactivatedID := uuid.Must(uuid.NewV7())
		unactExt, unactFiles := domain.NewStoredPackageExtension(unactivatedID, pkgV1, true, time.Now().UTC())
		if err := repo.InsertPackageExtension(unactExt, unactFiles); err != nil {
			t.Fatalf("inserting unactivated extension: %v", err)
		}

		brokenZip := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/broken","name":"Broken","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":[],"routes":{}}`,
			"hooks.lua":     `function ( broken lua`,
		})
		brokenPkg, err := domain.ParseExtensionArchive(brokenZip)
		if err != nil {
			t.Fatalf("parsing brokenZip: %v", err)
		}
		brokenID := uuid.Must(uuid.NewV7())
		brokenExt, brokenFiles := domain.NewStoredPackageExtension(brokenID, brokenPkg, true, time.Now().UTC())
		if err := repo.InsertPackageExtension(brokenExt, brokenFiles); err != nil {
			t.Fatalf("inserting broken extension: %v", err)
		}

		removedID := uuid.Must(uuid.NewV7())
		removedPkgID := "tfkr/dormant"
		if err := repo.InsertPackageExtension(&domain.Extension{
			ID:          removedID,
			Name:        "Dormant",
			Enabled:     false,
			UpdatedAt:   time.Now().UTC(),
			InstalledAt: time.Now().UTC(),
			PackageID:   &removedPkgID,
			Version:     "1.0.0",
			State:       domain.ExtensionStateRemoved,
		}, nil); err != nil {
			t.Fatalf("inserting dormant removed extension: %v", err)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("closing second project: %v", err)
		}

		// Trust and activate the broken package so it reaches Lua load error status on open.
		store, err := localstore.Open(context.Background(), dir)
		if err != nil {
			t.Fatalf("opening localstore: %v", err)
		}
		if _, err := store.ApprovePackageDigest(context.Background(), brokenPkg.Digest, brokenPkg.Manifest.ID, nil); err != nil {
			t.Fatalf("approving broken digest: %v", err)
		}
		if _, err := store.UpsertProjectActivation(context.Background(), localstore.ProjectActivation{
			CanonicalPath:    secondPath,
			ProjectID:        projectID.String(),
			InstallationUUID: brokenID.String(),
			Digest:           brokenPkg.Digest,
			DataFingerprint:  domain.EmptyExtensionDataFingerprint(),
		}); err != nil {
			t.Fatalf("activating broken package: %v", err)
		}
		_ = store.Close()

		if resp := requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(secondPath)); resp.Code != http.StatusOK {
			t.Fatalf("opening second project: %d %s", resp.Code, resp.Body.String())
		}

		for _, tc := range []struct {
			name       string
			id         uuid.UUID
			wantStatus string
		}{
			{"unactivated_project", unactivatedID, string(domain.ExtensionStatusUntrusted)},
			{"error", brokenID, string(domain.ExtensionStatusError)},
			{"dormant removed", removedID, string(domain.ExtensionStatusRemoved)},
		} {
			resp := requestControlAPI(server, http.MethodGet, "/extensions/"+tc.id.String(), "")
			if resp.Code != http.StatusOK {
				t.Fatalf("GET %s: %d %s", tc.name, resp.Code, resp.Body.String())
			}
			var got map[string]any
			decodeResponse(t, resp, &got)
			if got["status"] != tc.wantStatus {
				t.Fatalf("\nwanted:\nstatus=%s for %s\ngot:\n%v", tc.wantStatus, tc.name, got["status"])
			}
			if _, present := got["extension_token"]; present {
				t.Fatalf("\nwanted:\nextension_token omitted for %s (%s)\ngot:\n%v", tc.name, tc.wantStatus, got["extension_token"])
			}
		}
	})
}

func TestExtensionTokenOnExtensionRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should allow omitted or matching tokens and reject mismatched or malformed tokens on /extensions/{id}/* before executing work", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		projectToken := formatProjectToken(server.RunID(), 1)

		// Install v1 in library and project, then approve so it gets a live extension_token.
		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/tokroute","name":"TokRoute","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{"ping":{}}}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"routes.lua":    `return { ping = function() return { ok = true } end }`,
		})
		if resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV1, map[string]string{"Content-Type": "application/zip"}); resp.Code != http.StatusOK {
			t.Fatalf("library install v1: %d %s", resp.Code, resp.Body.String())
		}
		installResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/tokroute"}`)
		if installResp.Code != http.StatusOK {
			t.Fatalf("project install v1: %d %s", installResp.Code, installResp.Body.String())
		}
		var installed struct {
			ID     uuid.UUID `json:"id"`
			Digest string    `json:"digest"`
		}
		decodeResponse(t, installResp, &installed)

		// While untrusted (token is empty), any X-Marasi-Extension-Token must fail 409 extension_changed
		// on GET, approve, activate, enable, and update-from-library.
		for _, tc := range []struct {
			name   string
			method string
			path   string
			body   string
		}{
			{"GET untrusted", http.MethodGet, "/extensions/" + installed.ID.String(), ""},
			{"approve untrusted", http.MethodPost, "/extensions/" + installed.ID.String() + "/approve", `{}`},
			{"activate untrusted", http.MethodPost, "/extensions/" + installed.ID.String() + "/activate", `{}`},
			{"enable untrusted", http.MethodPost, "/extensions/" + installed.ID.String() + "/enable", `{"enabled":true}`},
			{"update-from-library untrusted", http.MethodPost, "/extensions/" + installed.ID.String() + "/update-from-library", `{}`},
		} {
			for _, hdr := range []string{"", "   ", "deadbeef"} {
				res := requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, map[string]string{
					"X-Marasi-Extension-Token": hdr,
				})
				assertExtensionChanged(t, res)
			}
		}

		// Approve without X-Marasi-Extension-Token succeeds unchanged.
		approveResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
		if approveResp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", approveResp.Code, approveResp.Body.String())
		}
		var approved struct {
			ExtensionToken string `json:"extension_token"`
		}
		decodeResponse(t, approveResp, &approved)
		if approved.ExtensionToken == "" {
			t.Fatal("\nwanted:\nnon-empty extension_token after approve\ngot:\nempty")
		}
		validHeaders := map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": approved.ExtensionToken,
		}

		// Matching token succeeds on /extensions/{id}/* and legacy /extension/{id}/call.
		if resp := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+installed.ID.String(), "", validHeaders); resp.Code != http.StatusOK {
			t.Fatalf("GET /extensions/{id} with matching token: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/update-from-library", `{}`, validHeaders); resp.Code != http.StatusOK {
			t.Fatalf("update-from-library (same digest) with matching token: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/fn/ping", `{}`, validHeaders); resp.Code != http.StatusOK {
			t.Fatalf("POST /extensions/{id}/fn/ping with matching token: %d %s", resp.Code, resp.Body.String())
		}

		// Mismatched / malformed / empty / duplicate tokens fail 409 extension_changed BEFORE executing work.
		for _, bad := range []string{"", "   ", "wrong-token", strings.Repeat("0", 64)} {
			res := requestControlAPIWithHeaders(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", `{"enabled":false}`, map[string]string{
				"X-Marasi-Project-Token":   projectToken,
				"X-Marasi-Extension-Token": bad,
			})
			assertExtensionChanged(t, res)
		}

		// Duplicate X-Marasi-Extension-Token headers must be rejected with 409 extension_changed.
		dupReq := httptest.NewRequest(http.MethodPost, "/extensions/"+installed.ID.String()+"/enable", strings.NewReader(`{"enabled":false}`))
		dupReq.Header.Add("X-Marasi-Extension-Token", approved.ExtensionToken)
		dupReq.Header.Add("X-Marasi-Extension-Token", approved.ExtensionToken)
		dupRec := httptest.NewRecorder()
		server.ServeHTTP(dupRec, dupReq)
		assertExtensionChanged(t, dupRec)

		// Verify the extension is STILL enabled with a live VM (none of the rejected calls disabled it).
		rt := findExtensionRuntime(lifecycle.proxy, installed.ID)
		if rt == nil || !rt.HasVM() {
			t.Fatal("\nwanted:\nextension still enabled with live VM after rejected disable requests")
		}

		// Unknown installation UUID with X-Marasi-Extension-Token fails 409 extension_changed.
		unknownID := uuid.Must(uuid.NewV7())
		unknownResp := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+unknownID.String(), "", map[string]string{
			"X-Marasi-Extension-Token": approved.ExtensionToken,
		})
		assertExtensionChanged(t, unknownResp)

		// Malformed UUID returns 400 bad_request.
		badIDResp := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/not-a-uuid", "", map[string]string{
			"X-Marasi-Extension-Token": approved.ExtensionToken,
		})
		if badIDResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 bad_request for invalid extension uuid\ngot:\n%d %s", badIDResp.Code, badIDResp.Body.String())
		}

		// Ordering: stale X-Marasi-Project-Token + stale X-Marasi-Extension-Token -> 409 project_changed FIRST.
		bothStale := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+installed.ID.String(), "", map[string]string{
			"X-Marasi-Project-Token":   "stale.99",
			"X-Marasi-Extension-Token": "stale-ext-token",
		})
		assertProjectChanged(t, bothStale)

		// Valid X-Marasi-Project-Token + stale X-Marasi-Extension-Token -> 409 extension_changed SECOND.
		extStaleOnly := requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+installed.ID.String(), "", map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": "stale-ext-token",
		})
		assertExtensionChanged(t, extStaleOnly)
	})
}

func TestExtensionTokenOnExtensionDocuments(t *testing.T) {
	t.Parallel()

	t.Run("should enforce optional X-Marasi-Extension-Token across all /documents/extension/{id}/* and attachment routes and preserve precedence", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		projectToken := formatProjectToken(server.RunID(), 1)

		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/docowner","name":"DocOwner","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":[],"routes":{}}`,
		})
		installResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", zipV1, map[string]string{"Content-Type": "application/zip"})
		if installResp.Code != http.StatusOK {
			t.Fatalf("install: %d %s", installResp.Code, installResp.Body.String())
		}
		var installed struct {
			ID uuid.UUID `json:"id"`
		}
		decodeResponse(t, installResp, &installed)

		approveResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
		if approveResp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", approveResp.Code, approveResp.Body.String())
		}
		var approved struct {
			ExtensionToken string `json:"extension_token"`
		}
		decodeResponse(t, approveResp, &approved)

		extBase := "/documents/extension/" + installed.ID.String()
		validHeaders := map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": approved.ExtensionToken,
		}
		staleExtHeaders := map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": "stale-token",
		}

		// Omitting X-Marasi-Extension-Token continues working unchanged.
		omittedCreate := requestControlAPI(server, http.MethodPost, extBase, `{"kind":"note","name":"Omitted","body":{"n":1}}`)
		if omittedCreate.Code != http.StatusOK {
			t.Fatalf("create without extension token: %d %s", omittedCreate.Code, omittedCreate.Body.String())
		}

		// Matching X-Marasi-Extension-Token works across document & attachment CRUD.
		createResp := requestControlAPIWithHeaders(server, http.MethodPost, extBase, `{"kind":"note","name":"WithToken","body":{"n":2}}`, validHeaders)
		if createResp.Code != http.StatusOK {
			t.Fatalf("create with matching token: %d %s", createResp.Code, createResp.Body.String())
		}
		var doc struct {
			ID       uuid.UUID `json:"id"`
			Revision int64     `json:"revision"`
		}
		decodeResponse(t, createResp, &doc)
		docPath := extBase + "/" + doc.ID.String()

		attCreateHeaders := map[string]string{
			"Content-Type":             "text/plain",
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": approved.ExtensionToken,
		}
		attResp := requestControlAPIBytes(server, http.MethodPost, docPath+"/attachments?filename=notes.txt", []byte("hello"), attCreateHeaders)
		if attResp.Code != http.StatusOK {
			t.Fatalf("create attachment with matching token: %d %s", attResp.Code, attResp.Body.String())
		}
		var att struct {
			ID uuid.UUID `json:"id"`
		}
		decodeResponse(t, attResp, &att)
		attPath := docPath + "/attachments/" + att.ID.String()

		// Every extension document and attachment endpoint rejects stale X-Marasi-Extension-Token with 409 extension_changed.
		for _, tc := range []struct {
			name    string
			method  string
			path    string
			body    string
			headers map[string]string
		}{
			{"list", http.MethodGet, extBase, "", staleExtHeaders},
			{"create", http.MethodPost, extBase, `{"kind":"note","name":"Blocked","body":{}}`, staleExtHeaders},
			{"batch-get", http.MethodPost, extBase + "/batch-get", `{"ids":["` + doc.ID.String() + `"]}`, staleExtHeaders},
			{"get", http.MethodGet, docPath, "", staleExtHeaders},
			{"update", http.MethodPut, docPath, `{"body":{"n":99}}`, staleExtHeaders},
			{"rename", http.MethodPost, docPath + "/rename", `{"name":"Renamed"}`, staleExtHeaders},
			{"delete", http.MethodDelete, docPath, "", staleExtHeaders},
			{"attachments list", http.MethodGet, docPath + "/attachments", "", staleExtHeaders},
			{"attachment create", http.MethodPost, docPath + "/attachments?filename=bad.txt", "blocked", map[string]string{
				"Content-Type":             "text/plain",
				"X-Marasi-Project-Token":   projectToken,
				"X-Marasi-Extension-Token": "stale-token",
			}},
			{"attachment meta", http.MethodGet, attPath, "", staleExtHeaders},
			{"attachment content", http.MethodGet, attPath + "/content", "", staleExtHeaders},
			{"attachment delete", http.MethodDelete, attPath, "", staleExtHeaders},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, tc.headers)
				assertExtensionChanged(t, res)
			})
		}

		// Precedence check on PUT with stale If-Match:
		// 1) Stale project_token + stale extension_token + stale If-Match -> 409 project_changed.
		p1 := requestControlAPIWithHeaders(server, http.MethodPut, docPath, `{"body":{"n":3}}`, map[string]string{
			"X-Marasi-Project-Token":   "stale.99",
			"X-Marasi-Extension-Token": "stale-token",
			"If-Match":                 `"999"`,
		})
		assertProjectChanged(t, p1)

		// 2) Valid project_token + stale extension_token + stale If-Match -> 409 extension_changed.
		p2 := requestControlAPIWithHeaders(server, http.MethodPut, docPath, `{"body":{"n":3}}`, map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": "stale-token",
			"If-Match":                 `"999"`,
		})
		assertExtensionChanged(t, p2)

		// 3) Valid project_token + valid extension_token + stale If-Match -> 412 revision_conflict.
		p3 := requestControlAPIWithHeaders(server, http.MethodPut, docPath, `{"body":{"n":3}}`, map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": approved.ExtensionToken,
			"If-Match":                 `"999"`,
		})
		if p3.Code != http.StatusPreconditionFailed {
			t.Fatalf("\nwanted:\n412 revision_conflict\ngot:\n%d %s", p3.Code, p3.Body.String())
		}
		var revConflict struct {
			Error string `json:"error"`
		}
		decodeResponse(t, p3, &revConflict)
		if revConflict.Error != "revision_conflict" {
			t.Fatalf("\nwanted:\nerror revision_conflict\ngot:\n%+v", revConflict)
		}

		// Valid tokens + matching If-Match updates cleanly, and matching tokens read/delete attachment and document.
		okUpdate := requestControlAPIWithHeaders(server, http.MethodPut, docPath, `{"body":{"n":3}}`, map[string]string{
			"X-Marasi-Project-Token":   projectToken,
			"X-Marasi-Extension-Token": approved.ExtensionToken,
			"If-Match":                 `"1"`,
		})
		if okUpdate.Code != http.StatusOK {
			t.Fatalf("valid update: %d %s", okUpdate.Code, okUpdate.Body.String())
		}
		if res := requestControlAPIWithHeaders(server, http.MethodGet, attPath+"/content", "", validHeaders); res.Code != http.StatusOK || res.Body.String() != "hello" {
			t.Fatalf("valid attachment content: %d %q", res.Code, res.Body.String())
		}
		if res := requestControlAPIWithHeaders(server, http.MethodDelete, attPath, "", validHeaders); res.Code != http.StatusOK {
			t.Fatalf("valid attachment delete: %d %s", res.Code, res.Body.String())
		}
		if res := requestControlAPIWithHeaders(server, http.MethodDelete, docPath, "", validHeaders); res.Code != http.StatusOK {
			t.Fatalf("valid document delete: %d %s", res.Code, res.Body.String())
		}

		// Client-owned documents are not extension-scoped and ignore X-Marasi-Extension-Token.
		clientResp := requestControlAPIWithHeaders(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"note","name":"ClientDoc","body":{}}`, staleExtHeaders)
		if clientResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 on client-owned document regardless of X-Marasi-Extension-Token\ngot:\n%d %s", clientResp.Code, clientResp.Body.String())
		}
	})
}

func TestExtensionTokenInvalidationAndPostAdmission(t *testing.T) {
	t.Parallel()

	t.Run("should immediately invalidate extension_token on disable update-from-library trust revocation permission change and uninstall", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)

		// Verify API level stays 1.
		statusResp := requestControlAPI(server, http.MethodGet, "/service/status", "")
		var status struct {
			API int `json:"api"`
		}
		decodeResponse(t, statusResp, &status)
		if status.API != 1 {
			t.Fatalf("\nwanted:\napi=1\ngot:\n%d", status.API)
		}

		// Install v1 into library and project, then approve.
		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/inv","name":"Inv","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) end }`,
		})
		if resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV1, map[string]string{"Content-Type": "application/zip"}); resp.Code != http.StatusOK {
			t.Fatalf("library install v1: %d %s", resp.Code, resp.Body.String())
		}
		installResp := requestControlAPI(server, http.MethodPost, "/extensions", `{"package_id":"tfkr/inv"}`)
		if installResp.Code != http.StatusOK {
			t.Fatalf("project install v1: %d %s", installResp.Code, installResp.Body.String())
		}
		var installed struct {
			ID     uuid.UUID `json:"id"`
			Digest string    `json:"digest"`
		}
		decodeResponse(t, installResp, &installed)
		extID := installed.ID.String()
		extPath := "/extensions/" + extID
		docPath := "/documents/extension/" + extID

		approveResp := requestControlAPI(server, http.MethodPost, extPath+"/approve", `{}`)
		if approveResp.Code != http.StatusOK {
			t.Fatalf("approve v1: %d %s", approveResp.Code, approveResp.Body.String())
		}
		var approvedV1 struct {
			ExtensionToken string `json:"extension_token"`
		}
		decodeResponse(t, approveResp, &approvedV1)
		tokV1 := approvedV1.ExtensionToken
		hdrV1 := map[string]string{"X-Marasi-Extension-Token": tokV1}

		// Sanity: tokV1 works on both /extensions/{id} and /documents/extension/{id}.
		if resp := requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", hdrV1); resp.Code != http.StatusOK {
			t.Fatalf("GET ext with tokV1: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV1); resp.Code != http.StatusOK {
			t.Fatalf("GET docs with tokV1: %d %s", resp.Code, resp.Body.String())
		}

		// 1) Disable immediately invalidates tokV1.
		if resp := requestControlAPIWithHeaders(server, http.MethodPost, extPath+"/enable", `{"enabled":false}`, hdrV1); resp.Code != http.StatusOK {
			t.Fatalf("disable with tokV1: %d %s", resp.Code, resp.Body.String())
		}
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", hdrV1))
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodPost, extPath+"/enable", `{"enabled":true}`, hdrV1))
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV1))

		// Re-enable (omitting token) restores tokV1.
		if resp := requestControlAPI(server, http.MethodPost, extPath+"/enable", `{"enabled":true}`); resp.Code != http.StatusOK {
			t.Fatalf("re-enable: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV1); resp.Code != http.StatusOK {
			t.Fatalf("GET docs with restored tokV1: %d %s", resp.Code, resp.Body.String())
		}

		// 2) Update from library to v2 immediately invalidates tokV1 (and approving v2 yields a distinct tokV2).
		zipV2 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/inv","name":"Inv","version":"2.0.0","permissions":["hooks:read","traffic:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua":     `return { request = function(req) req:headers():set("X-V", "2") end }`,
		})
		if resp := requestControlAPIBytes(server, http.MethodPost, "/extensions/library", zipV2, map[string]string{"Content-Type": "application/zip"}); resp.Code != http.StatusOK {
			t.Fatalf("library install v2: %d %s", resp.Code, resp.Body.String())
		}
		updResp := requestControlAPIWithHeaders(server, http.MethodPost, extPath+"/update-from-library", `{}`, hdrV1)
		if updResp.Code != http.StatusOK {
			t.Fatalf("update-from-library v2: %d %s", updResp.Code, updResp.Body.String())
		}
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", hdrV1))
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV1))

		// Approve v2 -> new token tokV2 works, old tokV1 still fails 409 extension_changed.
		approveV2Resp := requestControlAPI(server, http.MethodPost, extPath+"/approve", `{}`)
		if approveV2Resp.Code != http.StatusOK {
			t.Fatalf("approve v2: %d %s", approveV2Resp.Code, approveV2Resp.Body.String())
		}
		var approvedV2 struct {
			Digest         string `json:"digest"`
			ExtensionToken string `json:"extension_token"`
		}
		decodeResponse(t, approveV2Resp, &approvedV2)
		tokV2 := approvedV2.ExtensionToken
		if tokV2 == "" || tokV2 == tokV1 {
			t.Fatalf("\nwanted:\ndistinct non-empty tokV2\ngot:\ntokV1=%q tokV2=%q", tokV1, tokV2)
		}
		hdrV2 := map[string]string{"X-Marasi-Extension-Token": tokV2}
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", hdrV1))
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV1))
		if resp := requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV2); resp.Code != http.StatusOK {
			t.Fatalf("GET docs with tokV2: %d %s", resp.Code, resp.Body.String())
		}

		// 3) Trust revocation immediately invalidates tokV2 and emits extension.updated without extension_token.
		reader := connectServiceEvents(t, server)
		revokeResp := requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+approvedV2.Digest, "")
		if revokeResp.Code != http.StatusOK {
			t.Fatalf("revoke trust: %d %s", revokeResp.Code, revokeResp.Body.String())
		}
		revokedEv := nextHTTPServiceEvent(t, reader)
		if revokedEv.name != "extension.updated" {
			t.Fatalf("\nwanted:\nextension.updated on revoke\ngot:\n%s %s", revokedEv.name, revokedEv.data)
		}
		var revokedPayload map[string]any
		if err := json.Unmarshal([]byte(revokedEv.data), &revokedPayload); err != nil {
			t.Fatalf("decoding revoke event: %v", err)
		}
		if _, present := revokedPayload["extension_token"]; present {
			t.Fatalf("\nwanted:\nextension_token omitted in revoke SSE event\ngot:\n%v", revokedPayload)
		}
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", hdrV2))
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", hdrV2))

		// 4) Permission grant change for the same digest changes extension_token on reopen.
		store, err := localstore.Open(context.Background(), dir)
		if err != nil {
			t.Fatalf("opening localstore: %v", err)
		}
		if _, err := store.ApprovePackageDigest(context.Background(), approvedV2.Digest, "tfkr/inv", []domain.ExtensionPermission{domain.PermissionHooksRead}); err != nil {
			t.Fatalf("re-approving with subset permissions: %v", err)
		}
		_ = store.Close()

		// Activate after re-approving with different permissions.
		actResp := requestControlAPI(server, http.MethodPost, extPath+"/activate", `{}`)
		if actResp.Code != http.StatusOK {
			t.Fatalf("activate with changed permissions: %d %s", actResp.Code, actResp.Body.String())
		}
		var activated struct {
			ExtensionToken string `json:"extension_token"`
		}
		decodeResponse(t, actResp, &activated)
		tokV2Subset := activated.ExtensionToken
		wantSubset := expectedExtensionToken(approvedV2.Digest, "hooks:read")
		if tokV2Subset != wantSubset || tokV2Subset == tokV2 {
			t.Fatalf("\nwanted:\nchanged token %q for changed permissions\ngot:\n%q", wantSubset, tokV2Subset)
		}
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", hdrV2))
		if resp := requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", map[string]string{"X-Marasi-Extension-Token": tokV2Subset}); resp.Code != http.StatusOK {
			t.Fatalf("GET ext with new permission token: %d %s", resp.Code, resp.Body.String())
		}

		// 5) Removed legacy DELETE /extension/{id} returns 404,
		// while DELETE /extensions/{id} immediately invalidates the token.
		legacyDelResp := requestControlAPIWithHeaders(server, http.MethodDelete, "/extension/"+extID, "", map[string]string{"X-Marasi-Extension-Token": tokV2Subset})
		if legacyDelResp.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 on removed legacy DELETE /extension/{id}\ngot:\n%d %s", legacyDelResp.Code, legacyDelResp.Body.String())
		}

		delResp := requestControlAPIWithHeaders(server, http.MethodDelete, "/extensions/"+extID, "", map[string]string{"X-Marasi-Extension-Token": tokV2Subset})
		if delResp.Code != http.StatusOK {
			t.Fatalf("uninstall extension: %d %s", delResp.Code, delResp.Body.String())
		}
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, extPath, "", map[string]string{"X-Marasi-Extension-Token": tokV2Subset}))
		assertExtensionChanged(t, requestControlAPIWithHeaders(server, http.MethodGet, docPath, "", map[string]string{"X-Marasi-Extension-Token": tokV2Subset}))
	})

	t.Run("should validate X-Marasi-Extension-Token post-admission across a concurrent project switch", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		projectToken1 := formatProjectToken(server.RunID(), 1)

		zipV1 := buildExtensionZip(t, map[string]string{
			"manifest.json": `{"id":"tfkr/race","name":"Race","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{}}`,
		})
		installResp := requestControlAPIBytes(server, http.MethodPost, "/extensions", zipV1, map[string]string{"Content-Type": "application/zip"})
		if installResp.Code != http.StatusOK {
			t.Fatalf("install: %d %s", installResp.Code, installResp.Body.String())
		}
		var installed struct {
			ID uuid.UUID `json:"id"`
		}
		decodeResponse(t, installResp, &installed)
		approveResp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", `{}`)
		if approveResp.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", approveResp.Code, approveResp.Body.String())
		}
		var approved struct {
			ExtensionToken string `json:"extension_token"`
		}
		decodeResponse(t, approveResp, &approved)

		// Pause an in-flight switch to a second project.
		target := canonicalProjectPath(t, filepath.Join(dir, "race-target.marasi"))
		waitPrepared := awaitTargetPrepared(t, lifecycle)
		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("holding admission: %v", err)
		}
		openResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			openResult <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(target))
		}()
		waitPrepared()
		waitForProjectPause(t, lifecycle)

		// Request 1: carries old project token + old extension token -> must wait and fail 409 project_changed FIRST.
		resBoth := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			resBoth <- requestControlAPIWithHeaders(server, http.MethodPost, "/documents/extension/"+installed.ID.String(), `{"kind":"note","name":"R1","body":{}}`, map[string]string{
				"X-Marasi-Project-Token":   projectToken1,
				"X-Marasi-Extension-Token": approved.ExtensionToken,
			})
		}()
		// Request 2: carries only old extension token -> must wait and fail post-admission with 409 extension_changed.
		resExtOnly := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			resExtOnly <- requestControlAPIWithHeaders(server, http.MethodPost, "/documents/extension/"+installed.ID.String(), `{"kind":"note","name":"R2","body":{}}`, map[string]string{
				"X-Marasi-Extension-Token": approved.ExtensionToken,
			})
		}()
		// Request 3: extension route carrying only old extension token -> must wait and fail post-admission with 409 extension_changed.
		resExtRoute := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			resExtRoute <- requestControlAPIWithHeaders(server, http.MethodGet, "/extensions/"+installed.ID.String(), "", map[string]string{
				"X-Marasi-Extension-Token": approved.ExtensionToken,
			})
		}()

		select {
		case got := <-resBoth:
			release()
			t.Fatalf("\nwanted:\nresBoth waiting on admission\ngot:\n%d %s", got.Code, got.Body.String())
		case got := <-resExtOnly:
			release()
			t.Fatalf("\nwanted:\nresExtOnly waiting on admission\ngot:\n%d %s", got.Code, got.Body.String())
		case got := <-resExtRoute:
			release()
			t.Fatalf("\nwanted:\nresExtRoute waiting on admission\ngot:\n%d %s", got.Code, got.Body.String())
		case <-time.After(50 * time.Millisecond):
		}

		// Finish switch.
		release()
		if openResp := <-openResult; openResp.Code != http.StatusOK {
			t.Fatalf("opening target: %d %s", openResp.Code, openResp.Body.String())
		}

		assertProjectChanged(t, <-resBoth)
		assertExtensionChanged(t, <-resExtOnly)
		assertExtensionChanged(t, <-resExtRoute)
	})

	t.Run("should allow X-Marasi-Extension-Token in CORS preflight for extension and document routes", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		_, _, address := startTestControlAddress(t, server)

		for _, path := range []string{
			"/extensions/" + uuid.NewString(),
			"/documents/extension/" + uuid.NewString(),
		} {
			req, err := http.NewRequest(http.MethodOptions, "http://"+address+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Origin", "http://localhost:5173")
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			req.Header.Set("Access-Control-Request-Headers", "X-Marasi-Project-Token, X-Marasi-Extension-Token, If-Match")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusNoContent {
				t.Fatalf("\nwanted:\n204 on preflight %s\ngot:\n%d", path, res.StatusCode)
			}
			allowed := res.Header.Get("Access-Control-Allow-Headers")
			if !strings.Contains(allowed, "X-Marasi-Extension-Token") || !strings.Contains(allowed, "X-Marasi-Project-Token") {
				t.Fatalf("\nwanted:\nX-Marasi-Project-Token and X-Marasi-Extension-Token allowed\ngot:\n%q", allowed)
			}
		}
	})
}
