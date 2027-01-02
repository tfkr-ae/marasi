package marasi_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/scope"
)

func TestRequestBuilder_StoredPairIDAndRigSourceExclusion(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var originHeaders []http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		originHeaders = append(originHeaders, r.Header.Clone())
		mu.Unlock()
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/gzip":
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = io.WriteString(gz, "decoded-through-proxy")
			_ = gz.Close()
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(buf.Bytes())
		default:
			w.Header().Set("X-Origin", "yes")
			_, _ = w.Write([]byte("path=" + r.URL.Path))
		}
	}))
	defer origin.Close()

	configDir := t.TempDir()
	conn, err := db.New(filepath.Join(configDir, "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	repo := db.NewProxyRepo(conn)
	defer repo.Close()

	scopeStore := scope.NewMemory()
	proxy, err := marasi.New(
		marasi.WithConfigDir(configDir),
		marasi.WithBasePipeline(),
		marasi.WithDefaultModifierPipeline(),
	)
	if err != nil {
		t.Fatalf("marasi.New: %v", err)
	}
	proxy.SetProjectResources(marasi.ProjectResources{
		Repository: repo,
		Scope:      scopeStore,
	})

	listener, err := proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		t.Fatalf("GetListener: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- proxy.Serve(listener)
	}()
	defer func() {
		_ = proxy.Close()
		<-serveDone
	}()

	// Install a packaged rig with hooks:read + network + traffic:read (NO hooks:write).
	extID := uuid.Must(uuid.NewV7())
	pkgID := "tfkr/replay-proof"
	routesLua := `
return {
	send_sync = function(input)
		local b = marasi:request_builder()
			:set_method("GET")
			:set_url(input.url)
		if input.follow then
			b:set_follow_redirects(true)
		end
		local res, err = b:send()
		assert(err == nil, tostring(err))
		local pair_id = res:id()
		local req_id = res:request():id()
		local leaked_res = res:headers():get("x-marasi-pair-id") or res:headers():get("x-marasi-pair-token")
		local leaked_req = res:request():headers():get("x-marasi-pair-token")
		local stored_path = nil
		if pair_id ~= nil then
			local row = marasi:traffic():get(pair_id)
			stored_path = row.request.path
		end
		return {
			id = pair_id,
			req_id = req_id,
			status = res:status_code(),
			body = res:body(),
			leaked_res = leaked_res,
			leaked_req = leaked_req,
			stored_path = stored_path,
		}
	end,
	send_async = function(input)
		marasi:request_builder()
			:set_method("GET")
			:set_url(input.url)
			:send_async(function(res, err)
				assert(err == nil, tostring(err))
				local pair_id = res:id()
				marasi:state():set("async_id", pair_id)
				marasi:state():set("async_leaked", res:headers():get("x-marasi-pair-id") or res:headers():get("x-marasi-pair-token") or "")
				if pair_id ~= nil then
					local row = marasi:traffic():get(pair_id)
					marasi:state():set("async_stored_path", row.request.path)
				end
			end)
		return { queued = true }
	end,
	counts = function()
		return {
			all = marasi:traffic():count().count,
			no_rig = marasi:traffic():count({ exclude_source = { "rig" } }).count,
			list_no_rig = #marasi:traffic():list({ exclude_source = { "rig" } }).items,
			async_id = marasi:state():get("async_id"),
			async_leaked = marasi:state():get("async_leaked"),
			async_stored_path = marasi:state():get("async_stored_path"),
		}
	end,
}
`
	rt := &extensions.Runtime{
		Data: &domain.Extension{
			ID:        extID,
			Name:      "ReplayProof",
			PackageID: &pkgID,
			Enabled:   true,
			State:     domain.ExtensionStateInstalled,
		},
	}
	rt.SetParentExecutionContext(context.Background())
	if err := rt.PreparePackage(context.Background(), proxy, nil, extensions.PackageSpec{
		PackageID: pkgID,
		RoutesLua: &routesLua,
		Index: &domain.ExtensionIndex{
			Hooks: []domain.ExtensionHook{},
			Routes: map[string]domain.ExtensionIndexRoute{
				"send_sync":  {},
				"send_async": {},
				"counts":     {},
			},
		},
		Permissions:        []domain.ExtensionPermission{domain.PermissionNetwork, domain.PermissionTrafficRead},
		GrantedPermissions: []domain.ExtensionPermission{domain.PermissionNetwork, domain.PermissionTrafficRead},
	}); err != nil {
		t.Fatalf("PreparePackage: %v", err)
	}
	proxy.AddExtension(rt)

	// 1. Send one ordinary captured request through the proxy from an external client
	//    (also attempting to spoof x-marasi-pair-token).
	proxyURL, _ := url.Parse("http://" + proxy.Addr + ":" + proxy.Port)
	extClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	extReq, err := http.NewRequest(http.MethodGet, origin.URL+"/ordinary", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	extReq.Header.Set("x-marasi-pair-token", "spoofed-token")
	extResp, err := extClient.Do(extReq)
	if err != nil {
		t.Fatalf("external client Do: %v", err)
	}
	_, _ = io.ReadAll(extResp.Body)
	extResp.Body.Close()
	if extResp.Header.Get("x-marasi-pair-id") != "" || extResp.Header.Get("x-marasi-pair-token") != "" {
		t.Fatalf("external client saw leaked internal response header: %v", extResp.Header)
	}

	// 2. Sync send() to /sync-ok: res:id() returns exact stored UUID, immediately readable in SQLite, no header leaks.
	got, err := rt.CallRoute(context.Background(), "send_sync", map[string]any{"url": origin.URL + "/sync-ok"})
	if err != nil {
		t.Fatalf("send_sync: %v", err)
	}
	syncRes := got.(map[string]any)
	syncIDStr, _ := syncRes["id"].(string)
	syncID, err := uuid.Parse(syncIDStr)
	if err != nil || syncID == uuid.Nil {
		t.Fatalf("\nwanted:\nvalid stored pair UUID from send()\ngot:\n%#v", syncRes)
	}
	if syncRes["req_id"] != syncIDStr || syncRes["stored_path"] != "/sync-ok" {
		t.Fatalf("\nwanted:\nreq_id=%s stored_path=/sync-ok\ngot:\n%#v", syncIDStr, syncRes)
	}
	if syncRes["leaked_res"] != nil || syncRes["leaked_req"] != nil {
		t.Fatalf("leaked internal correlation header in Lua: %#v", syncRes)
	}

	// Verify stored raw request and response in SQLite have no internal correlation headers.
	storedRow, err := repo.GetRequestResponseRow(syncID)
	if err != nil {
		t.Fatalf("GetRequestResponseRow(%s): %v", syncID, err)
	}
	if strings.Contains(strings.ToLower(string(storedRow.Request.Raw)), "x-marasi-pair") ||
		strings.Contains(strings.ToLower(string(storedRow.Response.Raw)), "x-marasi-pair") {
		t.Fatalf("internal correlation header leaked into SQLite:\nreq=%s\nres=%s", storedRow.Request.Raw, storedRow.Response.Raw)
	}

	// 3. Sync send() to /gzip: returns decoded body and stored pair UUID.
	got, err = rt.CallRoute(context.Background(), "send_sync", map[string]any{"url": origin.URL + "/gzip"})
	if err != nil {
		t.Fatalf("send_sync gzip: %v", err)
	}
	gzipRes := got.(map[string]any)
	if gzipRes["body"] != "decoded-through-proxy" || gzipRes["stored_path"] != "/gzip" {
		t.Fatalf("\nwanted:\ndecoded-through-proxy at /gzip\ngot:\n%#v", gzipRes)
	}

	// 4. Sync send() with set_follow_redirects(true) returns final /final hop's stored pair UUID.
	got, err = rt.CallRoute(context.Background(), "send_sync", map[string]any{"url": origin.URL + "/redirect", "follow": true})
	if err != nil {
		t.Fatalf("send_sync redirect: %v", err)
	}
	redirRes := got.(map[string]any)
	if redirRes["status"] != float64(http.StatusOK) || redirRes["stored_path"] != "/final" {
		t.Fatalf("\nwanted:\n200 stored_path=/final\ngot:\n%#v", redirRes)
	}

	// 5. Async send_async() returns exact stored pair UUID.
	if _, err := rt.CallRoute(context.Background(), "send_async", map[string]any{"url": origin.URL + "/async-ok"}); err != nil {
		t.Fatalf("send_async: %v", err)
	}
	rt.WaitExecution()
	// Access stored state via Lua route or check directly via DB + counts.
	asyncPage, err := repo.ListTraffic(domain.TrafficQuery{Text: `path = "/async-ok"`, Limit: 10})
	if err != nil || len(asyncPage.Items) != 1 {
		t.Fatalf("\nwanted:\n1 stored pair for /async-ok\ngot:\n%v, %v", asyncPage.Items, err)
	}

	// 6. Verify exclude_source = ["rig"] hides all rig-sent pairs across SQLite and Lua while keeping them stored.
	// Stored pairs so far: 1 ordinary + 5 rig (/sync-ok, /gzip, /redirect, /final, /async-ok) = 6 total.
	countsGot, err := rt.CallRoute(context.Background(), "counts", nil)
	if err != nil {
		t.Fatalf("counts: %v", err)
	}
	counts := countsGot.(map[string]any)
	if counts["all"] != float64(6) || counts["no_rig"] != float64(1) || counts["list_no_rig"] != float64(1) {
		t.Fatalf("\nwanted:\nall=6 no_rig=1 list_no_rig=1\ngot:\n%#v", counts)
	}
	if counts["async_id"] != asyncPage.Items[0].ID.String() || counts["async_stored_path"] != "/async-ok" || counts["async_leaked"] != "" {
		t.Fatalf("\nwanted:\nasync_id=%s async_stored_path=/async-ok async_leaked=\"\"\ngot:\n%#v", asyncPage.Items[0].ID, counts)
	}
	// Rig pair is still stored in SQLite even when excluded from views.
	if _, err := repo.GetRequestResponseRow(asyncPage.Items[0].ID); err != nil {
		t.Fatalf("rig pair must remain stored in SQLite: %v", err)
	}

	// 7. Out-of-scope RequestBuilder request is not stored and res:id() returns nil.
	if err := scopeStore.SetDefault(domain.ScopeOut); err != nil {
		t.Fatalf("SetDefault(out): %v", err)
	}
	got, err = rt.CallRoute(context.Background(), "send_sync", map[string]any{"url": origin.URL + "/out-of-scope"})
	if err != nil {
		t.Fatalf("send_sync out-of-scope: %v", err)
	}
	oosRes := got.(map[string]any)
	if oosRes["id"] != nil || oosRes["req_id"] != nil {
		t.Fatalf("\nwanted:\nnil id for out-of-scope RequestBuilder response\ngot:\n%#v", oosRes)
	}

	// 8. Verify origin NEVER saw x-marasi-pair-token, x-marasi-pair-id, x-extension-id, or x-marasi-metadata.
	mu.Lock()
	defer mu.Unlock()
	for i, hdr := range originHeaders {
		for _, forbidden := range []string{"X-Marasi-Pair-Token", "X-Marasi-Pair-Id", "X-Extension-Id", "X-Marasi-Metadata", "X-Marasi-Extension-Chain"} {
			if val := hdr.Get(forbidden); val != "" {
				b, _ := json.Marshal(hdr)
				t.Errorf("origin request #%d leaked %s=%q (all headers: %s)", i, forbidden, val, b)
			}
		}
	}
}
