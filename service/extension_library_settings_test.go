package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

func getLibrarySettings(t *testing.T, server *Server, packageID string) (localstore.LibrarySettings, string) {
	t.Helper()
	resp := requestControlAPI(server, http.MethodGet, "/rigs/library/"+packageID+"/settings", "")
	requireStatus(t, resp, http.StatusOK)
	var got localstore.LibrarySettings
	decodeResponse(t, resp, &got)
	return got, resp.Header().Get("ETag")
}

func setLibrarySettings(server *Server, packageID, settingsJSON, ifMatch string) *httptest.ResponseRecorder {
	headers := map[string]string{}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	return requestControlAPIWithHeaders(server, http.MethodPut, "/rigs/library/"+packageID+"/settings", `{"settings":`+settingsJSON+`}`, headers)
}

func assertNoLibraryEvent(t *testing.T, sub *eventSubscriber) {
	t.Helper()
	select {
	case ev := <-sub.events:
		t.Fatalf("\nwanted:\nno SSE event\ngot:\n%s %s", ev.name, ev.bytes(nil))
	default:
	}
}

func TestExtensionLibrarySettingsAPIAndEvents(t *testing.T) {
	t.Parallel()

	t.Run("should read, update with If-Match, reset single key and all, prune on update, delete on remove, and publish metadata-only events", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, current := newProjectOpenServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		// Absent library package -> 404.
		requireStatus(t, requestControlAPI(server, http.MethodGet, "/rigs/library/tfkr/tuned/settings", ""), http.StatusNotFound)
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X"}`, ""), http.StatusNotFound)
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings", ""), http.StatusNotFound)
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings/header", ""), http.StatusNotFound)

		// Add library package.
		installTestLibraryPackage(t, server, tunedPackage("1.0.0", tunedSettings))
		if ev := nextDocumentEvent(t, sub); ev.name != eventRigLibraryAdded {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", eventRigLibraryAdded, ev.name)
		}

		// GET returns defaults, empty overrides, token "none", ETag "none".
		initial, etag := getLibrarySettings(t, server, "tfkr/tuned")
		wantDefaults := map[string]any{"header": "Authorization", "highlight": 3.0, "enabled": true, "mode": "fast"}
		if initial.PackageID != "tfkr/tuned" || !maps.Equal(initial.Settings, wantDefaults) || len(initial.Overrides) != 0 || initial.SettingsToken != "none" || etag != `"none"` || initial.UpdatedAt != nil {
			t.Fatalf("\nwanted:\ndefaults with none token and ETag \"none\"\ngot:\n%+v ETag=%q", initial, etag)
		}

		// Invalid body / malformed If-Match / invalid values refuse without emitting events.
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/tuned/settings", `{}`), http.StatusBadRequest)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/tuned/settings", `{"settings":null}`), http.StatusBadRequest)
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X"}`, `"bad-token"`), http.StatusBadRequest)
		assertExtensionRefusal(t, setLibrarySettings(server, "tfkr/tuned", `{"highlight":99}`, `"none"`), http.StatusBadRequest, "invalid_rig_settings", "highlight")
		assertNoLibraryEvent(t, sub)

		// PUT with If-Match: "none" saves overrides and emits metadata-only rig.library.settings.updated.
		const sentinelValue = "X-Secret-Global-Sentinel-Value"
		putResp := setLibrarySettings(server, "tfkr/tuned", fmt.Sprintf(`{"header":%q,"highlight":7,"mode":"slow"}`, sentinelValue), `"none"`)
		requireStatus(t, putResp, http.StatusOK)
		var saved localstore.LibrarySettings
		decodeResponse(t, putResp, &saved)
		if saved.SettingsToken == "none" || putResp.Header().Get("ETag") != `"`+saved.SettingsToken+`"` || saved.UpdatedAt == nil {
			t.Fatalf("\nwanted:\nsaved token and matching ETag\ngot:\n%+v ETag=%q", saved, putResp.Header().Get("ETag"))
		}
		if !maps.Equal(saved.Overrides, map[string]any{"header": sentinelValue, "highlight": 7.0, "mode": "slow"}) || saved.Settings["enabled"] != true {
			t.Fatalf("\nwanted:\n3 overrides + enabled default\ngot:\n%+v", saved)
		}
		ev := nextDocumentEvent(t, sub)
		if ev.name != eventRigLibrarySettingsUpdated {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s %s", eventRigLibrarySettingsUpdated, ev.name, ev.data)
		}
		if strings.Contains(string(ev.data), sentinelValue) || strings.Contains(string(ev.data), `"slow"`) {
			t.Fatalf("\nwanted:\nmetadata-only event without setting values\ngot:\n%s", ev.data)
		}
		var evPayload rigLibrarySettingsUpdatedEvent
		if err := json.Unmarshal(ev.data, &evPayload); err != nil {
			t.Fatalf("decoding event payload: %v", err)
		}
		if evPayload.PackageID != "tfkr/tuned" || evPayload.SettingsToken != saved.SettingsToken || evPayload.OverrideCount != 3 || evPayload.UpdatedAt.IsZero() {
			t.Fatalf("\nwanted:\nmetadata for tfkr/tuned token %q count 3\ngot:\n%+v", saved.SettingsToken, evPayload)
		}

		// Stale If-Match on PUT, DELETE key, DELETE all -> 409 rig_settings_changed, no event.
		assertExtensionRefusal(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-Other"}`, `"none"`), http.StatusConflict, "rig_settings_changed", "")
		assertExtensionRefusal(t, requestControlAPIWithHeaders(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings/header", "", map[string]string{"If-Match": `"none"`}), http.StatusConflict, "rig_settings_changed", "")
		assertExtensionRefusal(t, requestControlAPIWithHeaders(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings", "", map[string]string{"If-Match": `"none"`}), http.StatusConflict, "rig_settings_changed", "")
		assertNoLibraryEvent(t, sub)

		// Reset one key with matching bare If-Match.
		delKey := requestControlAPIWithHeaders(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings/mode", "", map[string]string{"If-Match": saved.SettingsToken})
		requireStatus(t, delKey, http.StatusOK)
		var afterKey localstore.LibrarySettings
		decodeResponse(t, delKey, &afterKey)
		if !maps.Equal(afterKey.Overrides, map[string]any{"header": sentinelValue, "highlight": 7.0}) || afterKey.Settings["mode"] != "fast" {
			t.Fatalf("\nwanted:\nmode reset to default fast\ngot:\n%+v", afterKey)
		}
		if ev := nextDocumentEvent(t, sub); ev.name != eventRigLibrarySettingsUpdated || !strings.Contains(string(ev.data), `"override_count":2`) {
			t.Fatalf("\nwanted:\nsettings updated event with override_count 2\ngot:\n%s %s", ev.name, ev.data)
		}

		// Repeating reset for already-default key -> 200 OK, no event.
		repeatKey := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings/mode", "")
		requireStatus(t, repeatKey, http.StatusOK)
		assertNoLibraryEvent(t, sub)

		// Reset undeclared key -> 400 invalid_rig_settings, no event.
		assertExtensionRefusal(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings/nope", ""), http.StatusBadRequest, "invalid_rig_settings", `"nope"`)
		assertNoLibraryEvent(t, sub)

		// Updating library package to v2 prunes invalid/removed overrides and publishes both events.
		installTestLibraryPackage(t, server, tunedPackage("2.0.0", `[
			{"key":"header","label":"Header","type":"text","default":"Cookie"},
			{"key":"highlight","label":"Colour","type":"number","default":1,"min":1,"max":4},
			{"key":"added","label":"Added","type":"text","default":"new"}
		]`))
		if ev := nextDocumentEvent(t, sub); ev.name != eventRigLibraryUpdated {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", eventRigLibraryUpdated, ev.name)
		}
		if ev := nextDocumentEvent(t, sub); ev.name != eventRigLibrarySettingsUpdated || !strings.Contains(string(ev.data), `"override_count":1`) {
			t.Fatalf("\nwanted:\n%s with override_count 1 after pruning\ngot:\n%s %s", eventRigLibrarySettingsUpdated, ev.name, ev.data)
		}
		pruned, _ := getLibrarySettings(t, server, "tfkr/tuned")
		if !maps.Equal(pruned.Overrides, map[string]any{"header": sentinelValue}) || pruned.Settings["highlight"] != 1.0 || pruned.Settings["added"] != "new" {
			t.Fatalf("\nwanted:\nonly header kept, highlight/added defaulted\ngot:\n%+v", pruned)
		}

		// Reset all overrides emits rig.library.settings.updated with override_count 0; repeating emits nothing.
		delAll := requestControlAPIWithHeaders(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings", "", map[string]string{"If-Match": pruned.SettingsToken})
		requireStatus(t, delAll, http.StatusOK)
		if delAll.Header().Get("ETag") != `"none"` {
			t.Fatalf("\nwanted:\nETag \"none\"\ngot:\n%q", delAll.Header().Get("ETag"))
		}
		if ev := nextDocumentEvent(t, sub); ev.name != eventRigLibrarySettingsUpdated || !strings.Contains(string(ev.data), `"override_count":0`) {
			t.Fatalf("\nwanted:\n%s with override_count 0\ngot:\n%s %s", eventRigLibrarySettingsUpdated, ev.name, ev.data)
		}
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/tuned/settings", ""), http.StatusOK)
		assertNoLibraryEvent(t, sub)

		// Event is unadmitted (machine-scoped): arrives after switching to a different project.
		secondProject := filepath.Join(filepath.Dir(current), "second.marasi")
		if err := lifecycle.Open(context.Background(), secondProject); err != nil {
			t.Fatalf("opening second project: %v", err)
		}
		// Drain project switch events.
		drainEvents := func() {
			for {
				select {
				case <-sub.events:
				default:
					return
				}
			}
		}
		drainEvents()
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-After-Switch"}`, ""), http.StatusOK)
		if ev := nextDocumentEvent(t, sub); ev.name != eventRigLibrarySettingsUpdated {
			t.Fatalf("\nwanted:\n%s after project switch\ngot:\n%s", eventRigLibrarySettingsUpdated, ev.name)
		}

		// Removing package from library deletes its saved global settings too.
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/tuned", ""), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodGet, "/rigs/library/tfkr/tuned/settings", ""), http.StatusNotFound)
		installTestLibraryPackage(t, server, tunedPackage("1.0.0", tunedSettings))
		readded, _ := getLibrarySettings(t, server, "tfkr/tuned")
		if len(readded.Overrides) != 0 || readded.SettingsToken != "none" || readded.Settings["header"] != "Authorization" {
			t.Fatalf("\nwanted:\nclean defaults after library delete and re-add\ngot:\n%+v", readded)
		}
	})

	t.Run("should serialize concurrent If-Match updates so only one wins", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		installTestLibraryPackage(t, server, tunedPackage("1.0.0", tunedSettings))

		const workers = 8
		codes := make([]int, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				resp := setLibrarySettings(server, "tfkr/tuned", fmt.Sprintf(`{"highlight":%d}`, (i%8)+1), `"none"`)
				codes[i] = resp.Code
			})
		}
		wg.Wait()
		okCount, conflictCount := 0, 0
		for _, code := range codes {
			switch code {
			case http.StatusOK:
				okCount++
			case http.StatusConflict:
				conflictCount++
			default:
				t.Errorf("unexpected status code %d", code)
			}
		}
		if okCount != 1 || conflictCount != workers-1 {
			t.Fatalf("\nwanted:\n1 OK and %d Conflict\ngot:\n%d OK and %d Conflict (%v)", workers-1, okCount, conflictCount, codes)
		}
	})
}

func TestExtensionLibrarySettingsSeeding(t *testing.T) {
	t.Parallel()

	t.Run("should seed auto_include packages on new project without extra approval when trusted, and isolate from later global edits", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, current := newProjectOpenServer(t)

		// Add to library, approve its digest via a throwaway install, enable auto_include, and save global settings.
		pkgFiles := tunedPackage("1.0.0", tunedSettings)
		installTestLibraryPackage(t, server, pkgFiles)
		installed := installAndApproveTestPackage(t, server, pkgFiles)
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/"+installed.ID.String()+"?delete_data=true", ""), http.StatusOK)

		requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs/library/tfkr/tuned/auto-include", `{"auto_include":true}`), http.StatusOK)
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-Global-Auto","highlight":6}`, ""), http.StatusOK)

		// Open a brand-new project -> auto_include installs, seeds global settings, and auto-activates with zero extra prompt!
		newProj := filepath.Join(filepath.Dir(current), "seeded-auto.marasi")
		if err := lifecycle.Open(context.Background(), newProj); err != nil {
			t.Fatalf("opening new project: %v", err)
		}
		listResp := requestControlAPI(server, http.MethodGet, "/rigs", "")
		requireStatus(t, listResp, http.StatusOK)
		var list extensionInstallationList
		decodeResponse(t, listResp, &list)
		if len(list.Items) != 1 {
			t.Fatalf("\nwanted:\n1 auto-included rig\ngot:\n%+v", list.Items)
		}
		autoID := list.Items[0].ID.String()
		if list.Items[0].Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled immediately with no extra approval prompt\ngot:\n%+v", list.Items[0])
		}
		want := map[string]any{"header": "X-Global-Auto", "highlight": 6.0, "enabled": true, "mode": "fast"}
		if got := currentSettings(t, server, autoID); !maps.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if got := readSetting(t, server, autoID, "header"); got != "X-Global-Auto" {
			t.Fatalf("\nwanted:\nLua route reads X-Global-Auto\ngot:\n%v", got)
		}
		runTestRequestHook(t, lifecycle, autoID)
		if saw := callExtensionFn(t, server, autoID, "hook_saw", `{}`); !strings.Contains(saw.Body.String(), `"X-Global-Auto"`) {
			t.Fatalf("\nwanted:\nLua hook reads X-Global-Auto\ngot:\n%s", saw.Body.String())
		}

		// Copy-on-seed: changing global settings later does NOT alter this existing project.
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-Changed-Later"}`, ""), http.StatusOK)
		if got := readSetting(t, server, autoID, "header"); got != "X-Global-Auto" {
			t.Fatalf("\nwanted:\nexisting project unchanged (X-Global-Auto)\ngot:\n%v", got)
		}

		// A third brand-new project gets the updated global value.
		thirdProj := filepath.Join(filepath.Dir(current), "seeded-auto-2.marasi")
		if err := lifecycle.Open(context.Background(), thirdProj); err != nil {
			t.Fatalf("opening third project: %v", err)
		}
		listResp2 := requestControlAPI(server, http.MethodGet, "/rigs", "")
		var list2 extensionInstallationList
		decodeResponse(t, listResp2, &list2)
		if len(list2.Items) != 1 || list2.Items[0].Status != domain.ExtensionStatusEnabled || readSetting(t, server, list2.Items[0].ID.String(), "header") != "X-Changed-Later" {
			t.Fatalf("\nwanted:\nthird project enabled with X-Changed-Later\ngot:\n%+v", list2.Items)
		}

		// Untrusted auto_include package still waits for approval, with seeded settings already visible for review.
		untrustedFiles := tunedPackage("1.0.0", tunedSettings)
		untrustedFiles["manifest.json"] = strings.ReplaceAll(untrustedFiles["manifest.json"], "tfkr/tuned", "tfkr/untrusted-auto")
		installTestLibraryPackage(t, server, untrustedFiles)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs/library/tfkr/untrusted-auto/auto-include", `{"auto_include":true}`), http.StatusOK)
		requireStatus(t, setLibrarySettings(server, "tfkr/untrusted-auto", `{"header":"X-Review-Me"}`, ""), http.StatusOK)

		fourthProj := filepath.Join(filepath.Dir(current), "seeded-untrusted.marasi")
		if err := lifecycle.Open(context.Background(), fourthProj); err != nil {
			t.Fatalf("opening fourth project: %v", err)
		}
		listResp4 := requestControlAPI(server, http.MethodGet, "/rigs", "")
		var list4 extensionInstallationList
		decodeResponse(t, listResp4, &list4)
		var untrustedID string
		for _, item := range list4.Items {
			if item.PackageID == "tfkr/untrusted-auto" {
				if item.Status != domain.ExtensionStatusUntrusted || item.TrustReason != domain.TrustReasonUntrustedDigest {
					t.Fatalf("\nwanted:\nuntrusted_digest for unapproved auto_include\ngot:\n%+v", item)
				}
				untrustedID = item.ID.String()
			}
		}
		if untrustedID == "" {
			t.Fatalf("untrusted auto_include rig not found in %+v", list4.Items)
		}
		settings, token := currentSettingsState(t, server, untrustedID)
		if settings["header"] != "X-Review-Me" || token == "none" {
			t.Fatalf("\nwanted:\nseeded X-Review-Me with saved settings_token\ngot:\n%v token=%q", settings, token)
		}
	})

	t.Run("should seed library install into existing project without extra prompt when trusted, and respect await_approval", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, current := newProjectOpenServer(t)

		pkgFiles := tunedPackage("1.0.0", tunedSettings)
		installTestLibraryPackage(t, server, pkgFiles)
		// Trust digest via initial install, then delete it from this project.
		first := installAndApproveTestPackage(t, server, pkgFiles)
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/"+first.ID.String()+"?delete_data=true", ""), http.StatusOK)

		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-Lib-Seed","enabled":false}`, ""), http.StatusOK)

		// Install from library -> starts enabled immediately with seeded global values!
		resp := requestControlAPI(server, http.MethodPost, "/rigs", `{"package_id":"tfkr/tuned"}`)
		requireStatus(t, resp, http.StatusOK)
		var installed extensionInstallationDetail
		decodeResponse(t, resp, &installed)
		if installed.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled immediately on trusted library install\ngot:\n%+v", installed)
		}
		if installed.Settings["header"] != "X-Lib-Seed" || installed.Settings["enabled"] != false || installed.SettingsToken == "none" {
			t.Fatalf("\nwanted:\nseeded header/enabled and non-none token\ngot:\n%+v", installed)
		}
		if got := readSetting(t, server, installed.ID.String(), "header"); got != "X-Lib-Seed" {
			t.Fatalf("\nwanted:\nLua reads X-Lib-Seed\ngot:\n%v", got)
		}

		// await_approval=true still waits for approval even when trusted, showing seeded settings.
		secondProj := filepath.Join(filepath.Dir(current), "await-approval.marasi")
		if err := lifecycle.Open(context.Background(), secondProj); err != nil {
			t.Fatalf("opening second project: %v", err)
		}
		awaitResp := requestControlAPI(server, http.MethodPost, "/rigs", `{"package_id":"tfkr/tuned","await_approval":true}`)
		requireStatus(t, awaitResp, http.StatusOK)
		var awaiting extensionInstallationDetail
		decodeResponse(t, awaitResp, &awaiting)
		if awaiting.Status != domain.ExtensionStatusUntrusted || awaiting.Settings["header"] != "X-Lib-Seed" {
			t.Fatalf("\nwanted:\nuntrusted with seeded X-Lib-Seed when await_approval=true\ngot:\n%+v", awaiting)
		}
	})

	t.Run("should seed archive upload and dev install matching library package_id, filtering against target manifest", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, current := newProjectOpenServer(t)

		// Put v1 in library with global overrides for header, highlight=7, enabled=false, mode="slow".
		installTestLibraryPackage(t, server, tunedPackage("1.0.0", tunedSettings))
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-Archive-Seed","highlight":7,"enabled":false,"mode":"slow"}`, ""), http.StatusOK)

		// Upload a v2 archive directly whose schema narrows highlight max to 4, removes enabled, changes mode to boolean, adds "added".
		v2Files := tunedPackage("2.0.0", `[
			{"key":"header","label":"Header","type":"text","default":"Cookie"},
			{"key":"highlight","label":"Colour","type":"number","default":1,"min":1,"max":4},
			{"key":"mode","label":"Mode","type":"boolean","default":true},
			{"key":"added","label":"Added","type":"text","default":"new"}
		]`)
		uploaded := installTestArchive(t, server, v2Files)
		want := map[string]any{"header": "X-Archive-Seed", "highlight": 1.0, "mode": true, "added": "new"}
		if got := currentSettings(t, server, uploaded.ID.String()); !maps.Equal(got, want) {
			t.Fatalf("\nwanted:\nonly target-valid global key header copied (%v)\ngot:\n%v", want, got)
		}
		// Verify only "header" was persisted in the project's marasi.settings Document.
		docsResp := requestControlAPI(server, http.MethodGet, "/documents/rig/"+uploaded.ID.String()+"?kind=marasi.settings&include_body=true", "")
		requireStatus(t, docsResp, http.StatusOK)
		var page domain.DocumentListPage
		decodeResponse(t, docsResp, &page)
		if len(page.Items) != 1 || string(page.Items[0].Body) != `{"header":"X-Archive-Seed"}` {
			t.Fatalf("\nwanted:\nsingle settings doc with only header\ngot:\n%+v", page.Items)
		}

		// Dev install (POST /rigs?approve=true) in a fresh project seeds global settings and live VM reads them immediately.
		devProj := filepath.Join(filepath.Dir(current), "dev-install.marasi")
		if err := lifecycle.Open(context.Background(), devProj); err != nil {
			t.Fatalf("opening dev project: %v", err)
		}
		devZip := buildExtensionZip(t, tunedPackage("1.0.0", tunedSettings))
		devResp := requestControlAPIWithHeaders(server, http.MethodPost, "/rigs?replace=true&approve=true", string(devZip), map[string]string{"Content-Type": "application/zip"})
		requireStatus(t, devResp, http.StatusOK)
		var devDetail extensionInstallationDetail
		decodeResponse(t, devResp, &devDetail)
		if devDetail.Status != domain.ExtensionStatusEnabled || !devDetail.Development || devDetail.Settings["header"] != "X-Archive-Seed" {
			t.Fatalf("\nwanted:\nenabled dev install seeded with X-Archive-Seed\ngot:\n%+v", devDetail)
		}
		if got := readSetting(t, server, devDetail.ID.String(), "header"); got != "X-Archive-Seed" {
			t.Fatalf("\nwanted:\nlive dev VM reads X-Archive-Seed\ngot:\n%v", got)
		}

		// Change per-project setting and library global setting, then dev push again -> per-project setting MUST stay!
		docsDev := requestControlAPI(server, http.MethodGet, "/documents/rig/"+devDetail.ID.String()+"?kind=marasi.settings", "")
		var devPage domain.DocumentListPage
		decodeResponse(t, docsDev, &devPage)
		requireStatus(t, requestControlAPI(server, http.MethodPut, "/documents/rig/"+devDetail.ID.String()+"/"+devPage.Items[0].ID.String(), `{"body":{"header":"X-Project-Local"}}`), http.StatusOK)
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-New-Global"}`, ""), http.StatusOK)

		devV2Zip := buildExtensionZip(t, tunedPackage("1.0.1", tunedSettings))
		devReload := requestControlAPIWithHeaders(server, http.MethodPost, "/rigs?replace=true&approve=true", string(devV2Zip), map[string]string{"Content-Type": "application/zip"})
		requireStatus(t, devReload, http.StatusOK)
		if got := readSetting(t, server, devDetail.ID.String(), "header"); got != "X-Project-Local" {
			t.Fatalf("\nwanted:\ndev reload keeps X-Project-Local\ngot:\n%v", got)
		}
	})

	t.Run("should never overwrite existing project settings on replace or reattach, and adding to library never copies project settings up", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)

		// Install rig in project and set project-specific settings.
		id := installAndApproveTestPackage(t, server, tunedPackage("1.0.0", tunedSettings)).ID.String()
		saveSettings(t, server, id, `{"header":"X-Project-Only","highlight":2}`)

		// Adding installed rig to library MUST NOT copy its project settings up to the library.
		requireStatus(t, requestControlAPIWithHeaders(server, http.MethodPost, "/rigs/library", fmt.Sprintf(`{"installation_id":%q}`, id), map[string]string{"Content-Type": "application/json"}), http.StatusOK)
		libSettings, _ := getLibrarySettings(t, server, "tfkr/tuned")
		if len(libSettings.Overrides) != 0 || libSettings.SettingsToken != "none" || libSettings.Settings["header"] != "Authorization" {
			t.Fatalf("\nwanted:\nno project settings copied up to library\ngot:\n%+v", libSettings)
		}

		// Set different global settings on library and update library to v2, then replace installed rig -> project keeps X-Project-Only!
		installTestLibraryPackage(t, server, tunedPackage("2.0.0", tunedSettings))
		requireStatus(t, setLibrarySettings(server, "tfkr/tuned", `{"header":"X-Global-Override","highlight":8}`, ""), http.StatusOK)

		requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs?replace=true", `{"package_id":"tfkr/tuned"}`), http.StatusOK)
		gotAfterReplace := currentSettings(t, server, id)
		if gotAfterReplace["header"] != "X-Project-Only" || gotAfterReplace["highlight"] != 2.0 {
			t.Fatalf("\nwanted:\nreplace keeps project settings (X-Project-Only, 2)\ngot:\n%v", gotAfterReplace)
		}

		// Uninstall keeping data, then reattach -> project keeps X-Project-Only!
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/"+id, ""), http.StatusOK)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs", fmt.Sprintf(`{"package_id":"tfkr/tuned","reattach_from":%q}`, id)), http.StatusOK)
		gotAfterReattach := currentSettings(t, server, id)
		if gotAfterReattach["header"] != "X-Project-Only" || gotAfterReattach["highlight"] != 2.0 {
			t.Fatalf("\nwanted:\nreattach keeps project settings (X-Project-Only, 2)\ngot:\n%v", gotAfterReattach)
		}
	})
}

func TestMCPRigLibrarySettings(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)

	client.call(t, "rig_library_add", map[string]any{"archive": buildExtensionZip(t, tunedPackage("1.0.0", tunedSettings))})

	initial := mcpCall[localstore.LibrarySettings](t, client, "rig_library_settings_get", map[string]any{"author": "tfkr", "slug": "tuned"})
	if initial.SettingsToken != "none" || len(initial.Overrides) != 0 || initial.Settings["header"] != "Authorization" {
		t.Fatalf("\nwanted:\ndefaults with token none\ngot:\n%+v", initial)
	}

	cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil).After

	updated := mcpCall[localstore.LibrarySettings](t, client, "rig_library_settings_set", map[string]any{
		"author":   "tfkr",
		"slug":     "tuned",
		"if_match": initial.SettingsToken,
		"settings": map[string]any{"header": "X-MCP-Global", "highlight": 5},
	})
	if updated.SettingsToken == "none" || updated.Overrides["header"] != "X-MCP-Global" || updated.Settings["highlight"] != 5.0 {
		t.Fatalf("\nwanted:\nsaved overrides via MCP\ngot:\n%+v", updated)
	}

	// Verify events_wait receives the metadata-only rig.library.settings.updated event without values.
	waited := mcpCall[eventsWaitResult](t, client, "events_wait", map[string]any{
		"after":      cursor,
		"types":      []string{eventRigLibrarySettingsUpdated},
		"timeout_ms": int64(2 * time.Second / time.Millisecond),
	})
	if len(waited.Events) != 1 || waited.Events[0].Event != eventRigLibrarySettingsUpdated || strings.Contains(string(waited.Events[0].Data), "X-MCP-Global") {
		t.Fatalf("\nwanted:\n1 metadata-only rig.library.settings.updated event\ngot:\n%+v", waited)
	}

	// Stale if_match refused with rig_settings_changed.
	client.refuse(t, "rig_library_settings_set", map[string]any{
		"author":   "tfkr",
		"slug":     "tuned",
		"if_match": "none",
		"settings": map[string]any{"header": "X-Stale"},
	}, "rig_settings_changed")

	// Reset single key via MCP.
	afterKey := mcpCall[localstore.LibrarySettings](t, client, "rig_library_settings_reset_key", map[string]any{
		"author":   "tfkr",
		"slug":     "tuned",
		"key":      "highlight",
		"if_match": updated.SettingsToken,
	})
	if _, hasHighlight := afterKey.Overrides["highlight"]; hasHighlight || afterKey.Settings["highlight"] != 3.0 || afterKey.Overrides["header"] != "X-MCP-Global" {
		t.Fatalf("\nwanted:\nhighlight reset and header kept\ngot:\n%+v", afterKey)
	}

	// Reset all via MCP.
	afterAll := mcpCall[localstore.LibrarySettings](t, client, "rig_library_settings_reset", map[string]any{
		"author":   "tfkr",
		"slug":     "tuned",
		"if_match": afterKey.SettingsToken,
	})
	if afterAll.SettingsToken != "none" || len(afterAll.Overrides) != 0 || afterAll.Settings["header"] != "Authorization" {
		t.Fatalf("\nwanted:\nall reset to defaults\ngot:\n%+v", afterAll)
	}
}
