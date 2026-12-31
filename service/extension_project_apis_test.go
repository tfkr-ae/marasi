package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func callExtensionFn(t *testing.T, server *Server, extID, route, body string) *httptest.ResponseRecorder {
	t.Helper()
	return requestControlAPI(server, http.MethodPost, "/rigs/"+extID+"/fn/"+route, body)
}

func TestExtensionProjectAPI_SecretsLiveAndScoped(t *testing.T) {
	t.Parallel()

	t.Run("should read declared secrets live from localstore in both Hooks and Routes VMs without reload and reject undeclared keys", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/secret-reader",
				"name": "Secret Reader",
				"version": "1.0.0",
				"permissions": ["hooks:read"],
				"secrets": [
					{"key": "API_KEY", "label": "API Key", "required": true}
				]
			}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"get_secret": {"readonly": true},
					"get_undeclared": {"readonly": true},
					"hook_seen": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local val = marasi:secrets():get("API_KEY")
		local ok, err = pcall(function() return marasi:secrets():get("OTHER_SECRET") end)
		marasi:state():set("hook_secret", val or marasi.null)
		marasi:state():set("hook_undeclared_ok", ok)
		marasi:state():set("hook_undeclared_err", ok and "" or tostring(err))
	end,
}
`,
			"routes.lua": `
return {
	get_secret = {
		readonly = true,
		handler = function()
			local v = marasi:secrets():get("API_KEY")
			return { value = (v == nil) and marasi.null or v }
		end,
	},
	get_undeclared = {
		readonly = true,
		handler = function()
			return { value = marasi:secrets():get("UNDECLARED_KEY") }
		end,
	},
	hook_seen = {
		readonly = true,
		handler = function()
			return {
				value = marasi:state():get("hook_secret"),
				undeclared_ok = marasi:state():get("hook_undeclared_ok"),
				undeclared_err = marasi:state():get("hook_undeclared_err"),
			}
		end,
	},
}
`,
		})
		if ext.Status != domain.ExtensionStatusEnabled {
			t.Fatalf("\nwanted:\nenabled\ngot:\n%+v", ext)
		}

		// 1. Declared key unset -> returns nil (serialized as null).
		resp := callExtensionFn(t, server, ext.ID.String(), "get_secret", `{}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("get_secret unset: %d %s", resp.Code, resp.Body.String())
		}
		var body map[string]any
		decodeResponse(t, resp, &body)
		if body["value"] != nil {
			t.Fatalf("\nwanted:\nnil when declared secret is unset\ngot:\n%#v", body)
		}

		// 2. Undeclared key -> permission error!
		undec := callExtensionFn(t, server, ext.ID.String(), "get_undeclared", `{}`)
		if undec.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 lua_error for undeclared secret\ngot:\n%d %s", undec.Code, undec.Body.String())
		}
		var errBody map[string]string
		decodeResponse(t, undec, &errBody)
		if errBody["error"] != "lua_error" || !strings.Contains(errBody["message"], "permission") {
			t.Fatalf("\nwanted:\npermission error for undeclared secret\ngot:\n%#v", errBody)
		}

		// 3. Set secret via Control API -> immediately reflected without reloading!
		setResp := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/secret-reader/secrets/API_KEY", `{"value":"token-v1"}`)
		if setResp.Code != http.StatusOK {
			t.Fatalf("put secret v1: %d %s", setResp.Code, setResp.Body.String())
		}

		resp = callExtensionFn(t, server, ext.ID.String(), "get_secret", `{}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("get_secret v1: %d %s", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &body)
		if body["value"] != "token-v1" {
			t.Fatalf("\nwanted:\ntoken-v1\ngot:\n%#v", body)
		}

		// 4. Rotate secret -> immediately reflected in both Hooks VM and Routes VM without reload!
		setResp2 := requestControlAPI(server, http.MethodPut, "/rigs/library/tfkr/secret-reader/secrets/API_KEY", `{"value":"token-v2"}`)
		if setResp2.Code != http.StatusOK {
			t.Fatalf("put secret v2: %d %s", setResp2.Code, setResp2.Body.String())
		}

		rt := findExtensionRuntime(lifecycle.proxy, ext.ID)
		if err := rt.CallRequestHandler(&extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://example.com/", nil),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}

		hookResp := callExtensionFn(t, server, ext.ID.String(), "hook_seen", `{}`)
		if hookResp.Code != http.StatusOK {
			t.Fatalf("hook_seen: %d %s", hookResp.Code, hookResp.Body.String())
		}
		var hookBody map[string]any
		decodeResponse(t, hookResp, &hookBody)
		if hookBody["value"] != "token-v2" || hookBody["undeclared_ok"] != false || !strings.Contains(hookBody["undeclared_err"].(string), "permission") {
			t.Fatalf("\nwanted:\nvalue=token-v2 undeclared_ok=false permission error\ngot:\n%#v", hookBody)
		}

		// 5. Delete secret -> immediately returns nil again!
		delResp := requestControlAPI(server, http.MethodDelete, "/rigs/library/tfkr/secret-reader/secrets/API_KEY", "")
		if delResp.Code != http.StatusOK {
			t.Fatalf("delete secret: %d %s", delResp.Code, delResp.Body.String())
		}
		resp = callExtensionFn(t, server, ext.ID.String(), "get_secret", `{}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("get_secret after delete: %d %s", resp.Code, resp.Body.String())
		}
		decodeResponse(t, resp, &body)
		if body["value"] != nil {
			t.Fatalf("\nwanted:\nnil after secret deletion\ngot:\n%#v", body)
		}
	})
}

func TestExtensionProjectAPI_DocumentsAndAttachments(t *testing.T) {
	t.Parallel()

	t.Run("should support full JSON document CRUD, binary attachments, SQL owner isolation, limits, SSE events, Hooks VM refusal, readonly enforcement, and data_fingerprint survival across reopen", func(t *testing.T) {
		server, lifecycle, configDir, current := newProjectOpenServer(t)

		// Configure a tight max_body_bytes limit to prove configured limits are honored.
		lifecycle.proxy.Config.Documents.MaxBodyBytes = 256
		lifecycle.proxy.Config.Documents.MaxAttachmentBytes = 128

		extA := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/docs-a","name":"Docs A","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"crud": {"readonly": false},
					"read_all": {"readonly": true},
					"ro_create": {"readonly": true},
					"conflict_update": {"readonly": false},
					"oversize_doc": {"readonly": false},
					"oversize_att": {"readonly": false},
					"hook_denied": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local ok, err = pcall(function() return marasi:documents() end)
		marasi:state():set("hook_docs_ok", ok)
		marasi:state():set("hook_docs_err", ok and "" or tostring(err))
	end,
}
`,
			"routes.lua": `
return {
	crud = function()
		local docs = marasi:documents()
		local d1 = docs:create("notes", { name = "First", body = { msg = "hello", n = 1 }, data_version = 1 })
		local d2 = docs:create("notes", { name = "Second", body = { msg = "world" } })
		local fetched = docs:get(d1.id)
		local batch = docs:batch_get({ d1.id, d2.id })
		local listed = docs:list("notes", { limit = 1, include_body = true })
		local page2 = docs:list("notes", { limit = 1, cursor = listed.next_cursor, include_body = false })
		local updated = docs:update(d1.id, { name = "First v2", body = { msg = "updated" }, if_match = d1.revision })
		local renamed = docs:rename(d1.id, "First Final", { if_match = updated.revision })

		local raw_bin = "\0\1\2\255PNG"
		local att = docs:create_attachment(d1.id, { filename = "shot.bin", mime_type = "application/octet-stream", data = raw_bin })
		local atts = docs:list_attachments(d1.id)
		local got_att = docs:get_attachment(d1.id, att.id)
		docs:delete_attachment(d1.id, att.id)
		local atts_after = docs:list_attachments(d1.id)

		-- Keep d1 with a second attachment for reopen fingerprint check; delete d2.
		local att_keep = docs:create_attachment(d1.id, { filename = "keep.bin", data = "KEEP\0BYTES" })
		docs:delete(d2.id)

		return {
			d1 = d1,
			d2_id = d2.id,
			fetched = fetched,
			batch_count = #batch,
			page1_count = #listed.items,
			page1_has_body = (listed.items[1].body ~= nil),
			page2_count = #page2.items,
			page2_has_body = (page2.items[1].body ~= nil),
			updated_rev = updated.revision,
			renamed_name = renamed.name,
			renamed_rev = renamed.revision,
			att_count_before = #atts,
			att_count_after = #atts_after,
			att_data_b64 = marasi.bytes(got_att.data),
			att_size = got_att.size,
			att_keep_id = att_keep.id,
		}
	end,
	read_all = {
		readonly = true,
		handler = function()
			return marasi:documents():list()
		end,
	},
	ro_create = {
		readonly = true,
		handler = function()
			return marasi:documents():create("notes", { name = "Nope", body = { a = 1 } })
		end,
	},
	conflict_update = function(input)
		return marasi:documents():update(input.id, { body = { x = 1 }, if_match = 999 })
	end,
	oversize_doc = function()
		return marasi:documents():create("notes", { name = "Big", body = { big = marasi.strings["repeat"](marasi.strings, "a", 300) } })
	end,
	oversize_att = function(input)
		return marasi:documents():create_attachment(input.id, { filename = "big.bin", data = marasi.strings["repeat"](marasi.strings, "b", 200) })
	end,
	hook_denied = {
		readonly = true,
		handler = function()
			return { ok = marasi:state():get("hook_docs_ok"), err = marasi:state():get("hook_docs_err") }
		end,
	},
}
`,
		})

		extB := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/docs-b","name":"Docs B","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"probe_other":{"readonly":true},"list_own":{"readonly":true}}}`,
			"routes.lua": `
return {
	probe_other = {
		readonly = true,
		handler = function(input)
			return marasi:documents():get(input.id)
		end,
	},
	list_own = {
		readonly = true,
		handler = function()
			return marasi:documents():list()
		end,
	},
}
`,
		})

		// Subscribe to SSE events to verify metadata-only document.* and document.attachment.* events.
		reader := connectServiceEvents(t, server)

		// 1. Run full CRUD + attachment lifecycle in extA.
		crudResp := callExtensionFn(t, server, extA.ID.String(), "crud", `{}`)
		if crudResp.Code != http.StatusOK {
			t.Fatalf("crud: %d %s", crudResp.Code, crudResp.Body.String())
		}
		var crud map[string]any
		decodeResponse(t, crudResp, &crud)
		d1 := crud["d1"].(map[string]any)
		d1ID := d1["id"].(string)

		if crud["batch_count"] != float64(2) ||
			crud["page1_count"] != float64(1) || crud["page1_has_body"] != true ||
			crud["page2_count"] != float64(1) || crud["page2_has_body"] != false ||
			crud["updated_rev"] != float64(2) ||
			crud["renamed_name"] != "First Final" || crud["renamed_rev"] != float64(3) ||
			crud["att_count_before"] != float64(1) || crud["att_count_after"] != float64(0) ||
			crud["att_size"] != float64(7) {
			t.Fatalf("\nunanted crud results:\n%#v", crud)
		}
		decodedBin, err := base64.StdEncoding.DecodeString(crud["att_data_b64"].(string))
		if err != nil || string(decodedBin) != "\x00\x01\x02\xffPNG" {
			t.Fatalf("\nwanted:\nbinary-safe attachment bytes\ngot:\n%x err=%v", decodedBin, err)
		}

		// Verify SSE metadata-only events were published (created x2, updated x2, att.created, att.deleted, att.created, deleted).
		wantEvents := []string{
			"document.created",
			"document.created",
			"document.updated",
			"document.updated",
			"document.attachment.created",
			"document.attachment.deleted",
			"document.attachment.created",
			"document.deleted",
		}
		for _, wantEv := range wantEvents {
			ev := nextHTTPServiceEvent(t, reader)
			if ev.name != wantEv {
				t.Fatalf("\nwanted event %q, got %q (%s)", wantEv, ev.name, string(ev.data))
			}
			var payload map[string]any
			if err := json.Unmarshal(ev.data, &payload); err != nil {
				t.Fatalf("unmarshal event %s: %v", ev.name, err)
			}
			if _, hasBody := payload["body"]; hasBody {
				t.Fatalf("event %s leaked document body: %s", ev.name, string(ev.data))
			}
			if _, hasData := payload["data"]; hasData {
				t.Fatalf("event %s leaked attachment data: %s", ev.name, string(ev.data))
			}
		}

		// 2. SQL owner isolation: extB cannot read extA's document and sees 0 documents in list().
		probeResp := callExtensionFn(t, server, extB.ID.String(), "probe_other", `{"id":"`+d1ID+`"}`)
		if probeResp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 lua_error (not found) when extB probes extA's document\ngot:\n%d %s", probeResp.Code, probeResp.Body.String())
		}
		listBResp := callExtensionFn(t, server, extB.ID.String(), "list_own", `{}`)
		if listBResp.Code != http.StatusOK {
			t.Fatalf("extB list_own: %d %s", listBResp.Code, listBResp.Body.String())
		}
		var listB map[string]any
		decodeResponse(t, listBResp, &listB)
		if items, ok := listB["items"].([]any); !ok || len(items) != 0 {
			t.Fatalf("\nwanted:\n0 items for extB\ngot:\n%#v", listB)
		}

		// 3. Revision conflict, size limits, readonly enforcement, and Hooks VM refusal.
		if resp := callExtensionFn(t, server, extA.ID.String(), "conflict_update", `{"id":"`+d1ID+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "revision conflict") {
			t.Fatalf("\nwanted:\nrevision conflict error\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, extA.ID.String(), "oversize_doc", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "exceeds maximum size") {
			t.Fatalf("\nwanted:\ndocument size limit error\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, extA.ID.String(), "oversize_att", `{"id":"`+d1ID+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "exceeds maximum size") {
			t.Fatalf("\nwanted:\nattachment size limit error\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, extA.ID.String(), "ro_create", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "readonly") {
			t.Fatalf("\nwanted:\nreadonly error on documents:create\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, extA.ID.String(), "read_all", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("readonly read_all: %d %s", resp.Code, resp.Body.String())
		}

		rtA := findExtensionRuntime(lifecycle.proxy, extA.ID)
		if err := rtA.CallRequestHandler(&extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://example.com/", nil),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("hook request: %v", err)
		}
		hookDenied := callExtensionFn(t, server, extA.ID.String(), "hook_denied", `{}`)
		if hookDenied.Code != http.StatusOK {
			t.Fatalf("hook_denied: %d %s", hookDenied.Code, hookDenied.Body.String())
		}
		var hd map[string]any
		decodeResponse(t, hookDenied, &hd)
		if hd["ok"] != false || !strings.Contains(hd["err"].(string), "Routes VM") {
			t.Fatalf("\nwanted:\nRoutes VM refusal in Hooks VM\ngot:\n%#v", hd)
		}

		// 4. Data fingerprint survival across reopen (without re-approving!).
		other := canonicalProjectPath(t, filepath.Join(configDir, "other-docs.marasi"))
		if err := lifecycle.Open(context.Background(), other); err != nil {
			t.Fatalf("switch to other: %v", err)
		}
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("reopen current: %v", err)
		}

		// After reopen, extA MUST still be enabled (NOT imported_data_changed) and able to read its document!
		afterReopen := callExtensionFn(t, server, extA.ID.String(), "read_all", `{}`)
		if afterReopen.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK after reopen (data_fingerprint refreshed automatically)\ngot:\n%d %s", afterReopen.Code, afterReopen.Body.String())
		}
		var listAfter map[string]any
		decodeResponse(t, afterReopen, &listAfter)
		if items, ok := listAfter["items"].([]any); !ok || len(items) != 1 {
			t.Fatalf("\nwanted:\n1 surviving document after reopen\ngot:\n%#v", listAfter)
		}
	})
}

func seedTrafficPair(t *testing.T, lifecycle *ProjectLifecycle, method, host, path string, statusCode int) uuid.UUID {
	t.Helper()
	repo, err := lifecycle.proxy.GetTrafficRepo()
	if err != nil {
		t.Fatalf("GetTrafficRepo: %v", err)
	}
	id := uuid.Must(uuid.NewV7())
	now := time.Now().UTC()
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID:          id,
		Scheme:      "https",
		Method:      method,
		Host:        host,
		Path:        path,
		Raw:         domain.RawField(method + " " + path + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n"),
		Metadata:    map[string]any{"seeded": true},
		RequestedAt: now,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID:          id,
		Status:      http.StatusText(statusCode),
		StatusCode:  statusCode,
		ContentType: "application/json",
		Length:      "2",
		Raw:         domain.RawField("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{}"),
		Metadata:    map[string]any{"seeded": true},
		RespondedAt: now.Add(5 * time.Millisecond),
	}); err != nil {
		t.Fatalf("InsertResponse: %v", err)
	}
	return id
}

func TestExtensionProjectAPI_Traffic(t *testing.T) {
	t.Parallel()

	t.Run("should enforce traffic:read vs traffic:write, Routes VM only, readonly, AIP-160 query/cursor, and highlight bounds", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		id1 := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users", 200)
		id2 := seedTrafficPair(t, lifecycle, "POST", "api.example.com", "/v1/orders", 201)
		id3 := seedTrafficPair(t, lifecycle, "GET", "other.example.com", "/health", 200)

		// Reader-only extension: traffic:read + hooks:read.
		readerExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/traffic-reader","name":"Traffic Reader","version":"1.0.0","permissions":["hooks:read","traffic:read"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"read_all": {"readonly": true},
					"try_write": {"readonly": false},
					"hook_denied": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local ok, err = pcall(function() return marasi:traffic() end)
		marasi:state():set("hook_traffic_ok", ok)
		marasi:state():set("hook_traffic_err", ok and "" or tostring(err))
	end,
}
`,
			"routes.lua": `
return {
	read_all = {
		readonly = true,
		handler = function(input)
			local tr = marasi:traffic()
			local p1 = tr:list({ query = 'host = "api.example.com"', limit = 1 })
			local p2 = tr:list({ query = 'host = "api.example.com"', limit = 1, cursor = p1.next_cursor, as_of = p1.as_of })
			local cnt = tr:count({ query = 'host = "api.example.com"' })
			local detail = tr:get(input.id)
			local meta = tr:get_metadata(input.id)
			local note = tr:get_note(input.id)
			return {
				p1_count = #p1.items,
				p2_count = #p2.items,
				p1_id = p1.items[1].id,
				p2_id = p2.items[1].id,
				count = cnt.count,
				detail_method = detail.request.method,
				detail_status = detail.response.status_code,
				meta_seeded = meta.seeded,
				note = (note == nil) and marasi.null or note,
			}
		end,
	},
	try_write = function(input)
		marasi:traffic():set_note(input.id, "nope")
	end,
	hook_denied = {
		readonly = true,
		handler = function()
			return { ok = marasi:state():get("hook_traffic_ok"), err = marasi:state():get("hook_traffic_err") }
		end,
	},
}
`,
		})

		// Writer-only extension: traffic:write ONLY (cannot read!).
		writerExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/traffic-writer","name":"Traffic Writer","version":"1.0.0","permissions":["traffic:write"]}`,
			"index.json": `{
				"hooks": [],
				"routes": {
					"annotate": {"readonly": false},
					"clear_hl": {"readonly": false},
					"bad_hl": {"readonly": false},
					"try_read": {"readonly": true},
					"ro_write": {"readonly": true}
				}
			}`,
			"routes.lua": `
return {
	annotate = function(input)
		local tr = marasi:traffic()
		tr:set_metadata(input.id, { tagged = "yes", score = 7 })
		tr:set_note(input.id, "interesting pair")
		tr:set_highlight(input.id, 4)
		return { ok = true }
	end,
	clear_hl = function(input)
		marasi:traffic():set_highlight(input.id, nil)
		marasi:traffic():set_note(input.id, nil)
		return { ok = true }
	end,
	bad_hl = function(input)
		marasi:traffic():set_highlight(input.id, input.val)
	end,
	try_read = {
		readonly = true,
		handler = function(input) return marasi:traffic():get(input.id) end,
	},
	ro_write = {
		readonly = true,
		handler = function(input) marasi:traffic():set_highlight(input.id, 2) end,
	},
}
`,
		})

		// 1. Reader can list with AIP-160 query & cursor, count, get, get_metadata, get_note.
		rResp := callExtensionFn(t, server, readerExt.ID.String(), "read_all", `{"id":"`+id1.String()+`"}`)
		if rResp.Code != http.StatusOK {
			t.Fatalf("read_all: %d %s", rResp.Code, rResp.Body.String())
		}
		var rBody map[string]any
		decodeResponse(t, rResp, &rBody)
		if rBody["p1_count"] != float64(1) || rBody["p2_count"] != float64(1) ||
			rBody["p1_id"] == rBody["p2_id"] ||
			rBody["count"] != float64(2) ||
			rBody["detail_method"] != "GET" || rBody["detail_status"] != float64(200) ||
			rBody["meta_seeded"] != true || rBody["note"] != nil {
			t.Fatalf("\nunwanted read_all result:\n%#v", rBody)
		}
		_ = id2
		_ = id3

		// Reader cannot write without traffic:write.
		if resp := callExtensionFn(t, server, readerExt.ID.String(), "try_write", `{"id":"`+id1.String()+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied on traffic:set_note\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// Hooks VM cannot call marasi:traffic().
		rtReader := findExtensionRuntime(lifecycle.proxy, readerExt.ID)
		if err := rtReader.CallRequestHandler(&extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://example.com/", nil),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("hook request: %v", err)
		}
		hResp := callExtensionFn(t, server, readerExt.ID.String(), "hook_denied", `{}`)
		var hd map[string]any
		decodeResponse(t, hResp, &hd)
		if hd["ok"] != false || !strings.Contains(hd["err"].(string), "Routes VM") {
			t.Fatalf("\nwanted:\nRoutes VM refusal in Hooks VM\ngot:\n%#v", hd)
		}

		// 2. Writer-only cannot read (independent permissions) and cannot write in readonly route.
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "try_read", `{"id":"`+id1.String()+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied on traffic:get without traffic:read\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "ro_write", `{"id":"`+id1.String()+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "readonly") {
			t.Fatalf("\nwanted:\nreadonly error on traffic:set_highlight\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// Invalid highlight bounds rejected (0, 9, 1.5).
		for _, badVal := range []string{`0`, `9`, `1.5`, `"red"`} {
			if resp := callExtensionFn(t, server, writerExt.ID.String(), "bad_hl", `{"id":"`+id1.String()+`","val":`+badVal+`}`); resp.Code != http.StatusBadRequest {
				t.Fatalf("bad_hl(%s): wanted 400 lua_error, got %d %s", badVal, resp.Code, resp.Body.String())
			}
		}

		// Annotate metadata, note, and highlight=4, then verify via HTTP GET /traffic/{id}.
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "annotate", `{"id":"`+id1.String()+`"}`); resp.Code != http.StatusOK {
			t.Fatalf("annotate: %d %s", resp.Code, resp.Body.String())
		}
		getResp := requestControlAPI(server, http.MethodGet, "/traffic/"+id1.String(), "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("GET /traffic/{id}: %d %s", getResp.Code, getResp.Body.String())
		}
		var detail map[string]any
		decodeResponse(t, getResp, &detail)
		meta := detail["metadata"].(map[string]any)
		if detail["note"] != "interesting pair" || detail["highlight"] != float64(4) || meta["tagged"] != "yes" || meta["score"] != float64(7) {
			t.Fatalf("\nwanted:\nupdated metadata, note, and highlight=4\ngot:\n%#v", detail)
		}

		// Clear highlight and note with nil, then verify via HTTP GET /traffic/{id}.
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "clear_hl", `{"id":"`+id1.String()+`"}`); resp.Code != http.StatusOK {
			t.Fatalf("clear_hl: %d %s", resp.Code, resp.Body.String())
		}
		getResp2 := requestControlAPI(server, http.MethodGet, "/traffic/"+id1.String(), "")
		decodeResponse(t, getResp2, &detail)
		if detail["highlight"] != nil || detail["note"] != "" {
			t.Fatalf("\nwanted:\ncleared highlight=nil and note=''\ngot:\n%#v", detail)
		}
	})
}

func TestExtensionProjectAPI_Logbook(t *testing.T) {
	t.Parallel()

	t.Run("should enforce logbook:read vs logbook:write, Routes VM only, readonly, and full test case + finding CRUD and traffic linking", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		pairID := seedTrafficPair(t, lifecycle, "POST", "app.example.com", "/login", 200)

		// Writer-only extension (logbook:write, NO logbook:read) + reader-only extension (logbook:read + hooks:read).
		writerExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/logbook-writer","name":"Logbook Writer","version":"1.0.0","permissions":["logbook:write"]}`,
			"index.json": `{
				"hooks": [],
				"routes": {
					"crud": {"readonly": false},
					"cleanup": {"readonly": false},
					"try_read": {"readonly": true},
					"ro_write": {"readonly": true}
				}
			}`,
			"routes.lua": `
return {
	crud = function(input)
		local lb = marasi:logbook()
		local tc = lb:create_test_case({
			title = "Auth Bypass Check",
			description = "Verify auth controls",
			category = "Auth",
			tags = { "auth", "p1" },
			note = "initial",
			requests = { input.pair_id },
		})
		local tc2 = lb:update_test_case(tc.id, { note = "updated note", tags = { "auth", "verified" } })
		lb:unlink_test_case(tc.id, input.pair_id)
		lb:link_test_case(tc.id, input.pair_id)

		local f = lb:create_finding({
			title = "SQL Injection",
			severity = "high",
			cvss_vector = "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
			writeup = "Injectable parameter",
			treatment_plan = "Use parameterized queries",
			test_case_id = tc.id,
			requests = { input.pair_id },
		})
		local f2 = lb:update_finding(f.id, { severity = "Critical", writeup = "Confirmed RCE" })
		lb:unlink_finding(f.id, input.pair_id)
		lb:link_finding(f.id, input.pair_id)

		return { tc = tc2, finding = f2 }
	end,
	cleanup = function(input)
		local lb = marasi:logbook()
		lb:update_finding(input.finding_id, { test_case_id = marasi.null })
		lb:delete_finding(input.finding_id)
		lb:delete_test_case(input.tc_id)
		return { ok = true }
	end,
	try_read = {
		readonly = true,
		handler = function() return marasi:logbook():list_findings() end,
	},
	ro_write = {
		readonly = true,
		handler = function() return marasi:logbook():create_test_case({ title = "Blocked" }) end,
	},
}
`,
		})

		readerExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/logbook-reader","name":"Logbook Reader","version":"1.0.0","permissions":["hooks:read","logbook:read"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"read_all": {"readonly": true},
					"try_write": {"readonly": false},
					"hook_denied": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local ok, err = pcall(function() return marasi:logbook() end)
		marasi:state():set("hook_lb_ok", ok)
		marasi:state():set("hook_lb_err", ok and "" or tostring(err))
	end,
}
`,
			"routes.lua": `
return {
	read_all = {
		readonly = true,
		handler = function(input)
			local lb = marasi:logbook()
			return {
				tcs = lb:list_test_cases(),
				tc = lb:get_test_case(input.tc_id),
				findings = lb:list_findings(),
				finding = lb:get_finding(input.finding_id),
			}
		end,
	},
	try_write = function()
		return marasi:logbook():create_finding({ title = "Denied" })
	end,
	hook_denied = {
		readonly = true,
		handler = function()
			return { ok = marasi:state():get("hook_lb_ok"), err = marasi:state():get("hook_lb_err") }
		end,
	},
}
`,
		})

		// 1. Writer creates, updates, links test case & finding.
		cResp := callExtensionFn(t, server, writerExt.ID.String(), "crud", `{"pair_id":"`+pairID.String()+`"}`)
		if cResp.Code != http.StatusOK {
			t.Fatalf("logbook crud: %d %s", cResp.Code, cResp.Body.String())
		}
		var created map[string]any
		decodeResponse(t, cResp, &created)
		tc := created["tc"].(map[string]any)
		f := created["finding"].(map[string]any)
		tcID := tc["id"].(string)
		fID := f["id"].(string)

		if tc["note"] != "updated note" || f["severity"] != "Critical" || f["cvss_score"] != float64(9.8) || f["test_case_id"] != tcID {
			t.Fatalf("\nunwanted created logbook records:\ntc=%#v\nfinding=%#v", tc, f)
		}

		// 2. Reader reads plain tables for both test cases and findings.
		rResp := callExtensionFn(t, server, readerExt.ID.String(), "read_all", `{"tc_id":"`+tcID+`","finding_id":"`+fID+`"}`)
		if rResp.Code != http.StatusOK {
			t.Fatalf("logbook read_all: %d %s", rResp.Code, rResp.Body.String())
		}
		var rBody map[string]any
		decodeResponse(t, rResp, &rBody)
		tcDetail := rBody["tc"].(map[string]any)
		fDetail := rBody["finding"].(map[string]any)
		if len(rBody["tcs"].([]any)) != 1 || len(rBody["findings"].([]any)) != 1 ||
			len(tcDetail["items"].([]any)) != 1 || len(fDetail["items"].([]any)) != 1 {
			t.Fatalf("\nwanted:\n1 test case and 1 finding each with 1 linked traffic item\ngot:\n%#v", rBody)
		}

		// 3. Permission & readonly & Hooks VM denials.
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "try_read", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied for writer calling list_findings\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "ro_write", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "readonly") {
			t.Fatalf("\nwanted:\nreadonly error on logbook:create_test_case\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, readerExt.ID.String(), "try_write", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied for reader calling create_finding\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		rtReader := findExtensionRuntime(lifecycle.proxy, readerExt.ID)
		if err := rtReader.CallRequestHandler(&extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://example.com/", nil),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("hook request: %v", err)
		}
		hResp := callExtensionFn(t, server, readerExt.ID.String(), "hook_denied", `{}`)
		var hd map[string]any
		decodeResponse(t, hResp, &hd)
		if hd["ok"] != false || !strings.Contains(hd["err"].(string), "Routes VM") {
			t.Fatalf("\nwanted:\nRoutes VM refusal in Hooks VM\ngot:\n%#v", hd)
		}

		// 4. Writer unlinks test_case_id via marasi.null and deletes both records.
		if resp := callExtensionFn(t, server, writerExt.ID.String(), "cleanup", `{"tc_id":"`+tcID+`","finding_id":"`+fID+`"}`); resp.Code != http.StatusOK {
			t.Fatalf("cleanup: %d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodGet, "/finding/"+fID, ""); resp.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 after delete_finding\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := requestControlAPI(server, http.MethodGet, "/test-case/"+tcID, ""); resp.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 after delete_test_case\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
	})
}

func TestExtensionProjectAPI_Launchpad(t *testing.T) {
	t.Parallel()

	t.Run("should enforce launchpad:read, launchpad:write, launchpad:write+network for launch, and tag launched requests with extension identity", func(t *testing.T) {
		svc := newUpstreamProxyService(t)
		server := svc.server
		lifecycle := svc.lifecycle

		pair1 := seedTrafficPair(t, lifecycle, "GET", "Target.Example:8443", "/one", 200)
		pair2 := seedTrafficPair(t, lifecycle, "GET", "other.example", "/two", 200)
		pair3 := seedTrafficPair(t, lifecycle, "GET", "target.example:8443", "/three", 200)

		originURL, err := url.Parse(svc.origin.URL)
		if err != nil {
			t.Fatalf("parse origin URL: %v", err)
		}

		// 1. Writer without network: can organize launchpads/entries, CANNOT launch!
		orgExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/lp-org","name":"LP Org","version":"1.0.0","permissions":["launchpad:write"]}`,
			"index.json": `{
				"hooks": [],
				"routes": {
					"organize": {"readonly": false},
					"try_launch": {"readonly": false},
					"try_read": {"readonly": true},
					"ro_create": {"readonly": true}
				}
			}`,
			"routes.lua": `
return {
	organize = function(input)
		local lp = marasi:launchpad()
		local a = lp:create("Alpha", "first group")
		local b = lp:create("Beta", "second group")
		local empty_lp = lp:create("Empty", "no entries")
		lp:update(a.id, { name = "Alpha Renamed", description = "updated desc" })
		lp:link(a.id, input.p1)
		lp:link(a.id, input.p2)
		lp:link(a.id, input.p3)
		lp:rename_entry(a.id, input.p1, "Entry One")
		-- Reorder p2 before p1 inside a
		local moved1 = lp:move_entries(a.id, { request_ids = { input.p2 }, before_request_id = input.p1 })
		-- Move p2 to b
		local moved2 = lp:move_entries(a.id, { request_ids = { input.p2 }, target_launchpad_id = b.id })
		lp:unlink(b.id, input.p2)
		lp:delete(b.id)
		-- Link p2 back to a so Alpha has 2x target.example:8443 and 1x other.example
		lp:link(a.id, input.p2)
		return {
			alpha_id = a.id,
			empty_id = empty_lp.id,
			create_has_hosts = a.hosts ~= nil,
			moved1 = moved1,
			moved2 = moved2,
		}
	end,
	try_launch = function(input)
		return marasi:launchpad():launch(input.lp_id, {
			raw = "GET /from-org HTTP/1.1\r\nHost: ` + originURL.Host + `\r\n\r\n",
			scheme = "http",
		})
	end,
	try_read = {
		readonly = true,
		handler = function() return marasi:launchpad():list() end,
	},
	ro_create = {
		readonly = true,
		handler = function() return marasi:launchpad():create("Blocked") end,
	},
}
`,
		})

		// 2. Network-only (NO launchpad:write): CANNOT launch!
		netOnlyExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/lp-net-only","name":"LP Net Only","version":"1.0.0","permissions":["network"]}`,
			"index.json":    `{"hooks":[],"routes":{"try_launch":{"readonly":false}}}`,
			"routes.lua": `
return {
	try_launch = function(input)
		return marasi:launchpad():launch(input.lp_id, {
			raw = "GET /from-net HTTP/1.1\r\nHost: ` + originURL.Host + `\r\n\r\n",
			scheme = "http",
		})
	end,
}
`,
		})

		// 3. Reader-only (launchpad:read + hooks:read): can read in Routes VM, denied in Hooks VM and denied writes.
		readerExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/lp-reader","name":"LP Reader","version":"1.0.0","permissions":["hooks:read","launchpad:read"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"read_all": {"readonly": true},
					"try_write": {"readonly": false},
					"hook_denied": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		local ok, err = pcall(function() return marasi:launchpad() end)
		marasi:state():set("hook_lp_ok", ok)
		marasi:state():set("hook_lp_err", ok and "" or tostring(err))
	end,
}
`,
			"routes.lua": `
return {
	read_all = {
		readonly = true,
		handler = function(input)
			local lp = marasi:launchpad()
			local all = lp:list()
			local detail = lp:get(input.lp_id)
			local list_hosts_by_id = {}
			local empty_hosts_type = ""
			local empty_hosts_len = -1
			for i = 1, #all do
				local item = all[i]
				if item.id == input.empty_id then
					empty_hosts_type = type(item.hosts)
					empty_hosts_len = #item.hosts
				end
				list_hosts_by_id[item.id] = { count = #item.hosts, first = item.hosts[1], second = item.hosts[2] }
			end
			return {
				all = all,
				detail = detail,
				list_hosts_by_id = list_hosts_by_id,
				empty_hosts_type = empty_hosts_type,
				empty_hosts_len = empty_hosts_len,
				detail_hosts_len = #detail.hosts,
				detail_hosts_first = detail.hosts[1],
				detail_hosts_second = detail.hosts[2],
			}
		end,
	},
	try_write = function()
		return marasi:launchpad():create("Nope")
	end,
	hook_denied = {
		readonly = true,
		handler = function()
			return { ok = marasi:state():get("hook_lp_ok"), err = marasi:state():get("hook_lp_err") }
		end,
	},
}
`,
		})

		// 4. Launcher (launchpad:write + network + hooks:read): CAN launch, and launched pair is tagged with ext ID (and skips its own hook!).
		launcherExt := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/lp-launcher","name":"LP Launcher","version":"1.0.0","permissions":["hooks:read","launchpad:write","network"]}`,
			"index.json": `{
				"hooks": ["request"],
				"routes": {
					"do_launch": {"readonly": false},
					"ro_launch": {"readonly": true},
					"hook_hits": {"readonly": true}
				}
			}`,
			"hooks.lua": `
return {
	request = function(req)
		marasi:state():incr("own_hook_hits")
	end,
}
`,
			"routes.lua": `
return {
	do_launch = function(input)
		return marasi:launchpad():launch(input.lp_id, {
			raw = "GET /lua-launched HTTP/1.1\r\nHost: ` + originURL.Host + `\r\n\r\n",
			scheme = "http",
		})
	end,
	ro_launch = {
		readonly = true,
		handler = function(input)
			return marasi:launchpad():launch(input.lp_id, {
				raw = "GET /ro-blocked HTTP/1.1\r\nHost: ` + originURL.Host + `\r\n\r\n",
				scheme = "http",
			})
		end,
	},
	hook_hits = {
		readonly = true,
		handler = function()
			return { hits = marasi:state():get("own_hook_hits") or 0 }
		end,
	},
}
`,
		})

		// Run organization operations under launchpad:write.
		orgResp := callExtensionFn(t, server, orgExt.ID.String(), "organize", `{"p1":"`+pair1.String()+`","p2":"`+pair2.String()+`","p3":"`+pair3.String()+`"}`)
		if orgResp.Code != http.StatusOK {
			t.Fatalf("organize: %d %s", orgResp.Code, orgResp.Body.String())
		}
		var orgBody map[string]any
		decodeResponse(t, orgResp, &orgBody)
		alphaID := orgBody["alpha_id"].(string)
		emptyID := orgBody["empty_id"].(string)
		if orgBody["create_has_hosts"] != false {
			t.Fatalf("\nwanted:\ncreate() summary without hosts\ngot:\n%#v", orgBody)
		}

		// Reader verifies plain Lua tables for list() and get(id), including 1-indexed hosts.
		readResp := callExtensionFn(t, server, readerExt.ID.String(), "read_all", `{"lp_id":"`+alphaID+`","empty_id":"`+emptyID+`"}`)
		if readResp.Code != http.StatusOK {
			t.Fatalf("read_all: %d %s", readResp.Code, readResp.Body.String())
		}
		var readBody map[string]any
		decodeResponse(t, readResp, &readBody)
		detail := readBody["detail"].(map[string]any)
		items := detail["items"].([]any)
		if detail["name"] != "Alpha Renamed" || len(items) != 3 || items[0].(map[string]any)["name"] != "Entry One" {
			t.Fatalf("\nwanted:\nAlpha Renamed with 3 entries starting with Entry One\ngot:\n%#v", detail)
		}
		listHostsByID := readBody["list_hosts_by_id"].(map[string]any)
		alphaListHosts := listHostsByID[alphaID].(map[string]any)
		if alphaListHosts["count"] != float64(2) || alphaListHosts["first"] != "target.example:8443" || alphaListHosts["second"] != "other.example" {
			t.Fatalf("\nwanted:\nlist() hosts [target.example:8443, other.example]\ngot:\n%#v", alphaListHosts)
		}
		if readBody["empty_hosts_type"] != "table" || readBody["empty_hosts_len"] != float64(0) {
			t.Fatalf("\nwanted:\nempty launchpad hosts as empty Lua table\ngot:\n%#v", readBody)
		}
		if readBody["detail_hosts_len"] != float64(2) || readBody["detail_hosts_first"] != "target.example:8443" || readBody["detail_hosts_second"] != "other.example" {
			t.Fatalf("\nwanted:\nget() hosts [target.example:8443, other.example]\ngot:\n%#v", readBody)
		}

		// Permission, readonly, and Hooks VM checks.
		if resp := callExtensionFn(t, server, orgExt.ID.String(), "try_read", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied on launchpad:list without launchpad:read\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, orgExt.ID.String(), "ro_create", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "readonly") {
			t.Fatalf("\nwanted:\nreadonly refusal on launchpad:create\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, readerExt.ID.String(), "try_write", `{}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "permission denied") {
			t.Fatalf("\nwanted:\npermission denied on launchpad:create without launchpad:write\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// launch(...) denied when missing network OR missing launchpad:write OR readonly!
		if resp := callExtensionFn(t, server, orgExt.ID.String(), "try_launch", `{"lp_id":"`+alphaID+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "network") {
			t.Fatalf("\nwanted:\npermission denied mentioning network\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, netOnlyExt.ID.String(), "try_launch", `{"lp_id":"`+alphaID+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "launchpad:write") {
			t.Fatalf("\nwanted:\npermission denied mentioning launchpad:write\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if resp := callExtensionFn(t, server, launcherExt.ID.String(), "ro_launch", `{"lp_id":"`+alphaID+`"}`); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "readonly") {
			t.Fatalf("\nwanted:\nreadonly refusal on launchpad:launch\ngot:\n%d %s", resp.Code, resp.Body.String())
		}

		// Hooks VM refusal on marasi:launchpad().
		rtReader := findExtensionRuntime(lifecycle.proxy, readerExt.ID)
		if err := rtReader.CallRequestHandler(&extensions.Request{
			Request:  httptest.NewRequest(http.MethodGet, "https://example.com/", nil),
			Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("hook request: %v", err)
		}
		hResp := callExtensionFn(t, server, readerExt.ID.String(), "hook_denied", `{}`)
		var hd map[string]any
		decodeResponse(t, hResp, &hd)
		if hd["ok"] != false || !strings.Contains(hd["err"].(string), "Routes VM") {
			t.Fatalf("\nwanted:\nRoutes VM refusal in Hooks VM\ngot:\n%#v", hd)
		}

		// Launch with BOTH launchpad:write + network succeeds and tags pair with extension identity!
		launchResp := callExtensionFn(t, server, launcherExt.ID.String(), "do_launch", `{"lp_id":"`+alphaID+`"}`)
		if launchResp.Code != http.StatusOK {
			t.Fatalf("do_launch: %d %s", launchResp.Code, launchResp.Body.String())
		}
		var launched map[string]any
		decodeResponse(t, launchResp, &launched)
		launchID, err := uuid.Parse(launched["launch_id"].(string))
		if err != nil {
			t.Fatalf("parse launch_id: %v", err)
		}

		// Wait for launch to complete and be stored in DB.
		deadline := time.Now().Add(5 * time.Second)
		var finalLaunch domain.Launch
		for time.Now().Before(deadline) {
			l, err := svc.proxy.GetLaunch(launchID)
			if err == nil && l.Status != domain.LaunchPending {
				finalLaunch = l
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if finalLaunch.Status != domain.LaunchCompleted {
			t.Fatalf("\nwanted:\ncompleted launch\ngot:\n%+v", finalLaunch)
		}

		// Wait for DB write of the launched pair and verify marasi_extension_id metadata!
		var pairDetail map[string]any
		for time.Now().Before(deadline) {
			rec := requestControlAPI(server, http.MethodGet, "/traffic/"+launchID.String(), "")
			if rec.Code == http.StatusOK {
				decodeResponse(t, rec, &pairDetail)
				if respObj, ok := pairDetail["response"].(map[string]any); ok && respObj["status_code"] == float64(200) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		meta, _ := pairDetail["metadata"].(map[string]any)
		if meta["marasi_rig_id"] != launcherExt.ID.String() {
			t.Fatalf("\nwanted:\nmetadata.marasi_extension_id=%s\ngot:\n%#v", launcherExt.ID.String(), meta)
		}

		// Verify the launcher's own request hook did NOT fire on its own launched request!
		hitsResp := callExtensionFn(t, server, launcherExt.ID.String(), "hook_hits", `{}`)
		var hitsBody map[string]any
		decodeResponse(t, hitsResp, &hitsBody)
		if hitsBody["hits"] != float64(0) {
			t.Fatalf("\nwanted:\n0 own_hook_hits (sender tagged via x-extension-id)\ngot:\n%#v", hitsBody)
		}
	})
}

func TestExtensionProjectAPI_ScopeService(t *testing.T) {
	t.Parallel()

	t.Run("should enforce scope:read vs scope:write, own-rule isolation, and absence of set_default via control API", func(t *testing.T) {
		svc := newUpstreamProxyService(t)
		server := svc.server

		// Add a project-owned rule via control API.
		projRule := svc.addRule(t, ruleJSON(map[string]any{"action": "exclude", "host": `blocked\.example`}))

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/scope-e2e","name":"Scope E2E","version":"1.0.0","permissions":["scope:read","scope:write"]}`,
			"index.json": `{
				"hooks": [],
				"routes": {
					"crud": {"readonly": false},
					"has_set_default": {"readonly": true},
					"delete_proj": {"readonly": false}
				}
			}`,
			"routes.lua": `
return {
	crud = function()
		local sc = marasi:scope()
		local id = sc:add_rule({ action = "include", host = "ext-owned\\.example", note = "created" })
		sc:update_rule(id, { note = "updated" })
		local in_scope = sc:check("https://ext-owned.example/a")
		local rules = sc:rules()
		sc:remove_rule(id)
		return { id = id, in_scope = in_scope, count = #rules, default_policy = sc:default_policy(), enabled = sc:enabled() }
	end,
	has_set_default = {
		readonly = true,
		handler = function() return { exists = (marasi:scope().set_default ~= nil) } end,
	},
	delete_proj = function(input)
		marasi:scope():remove_rule(input.id)
	end,
}
`,
		})

		hasResp := callExtensionFn(t, server, ext.ID.String(), "has_set_default", `{}`)
		var hasBody map[string]any
		decodeResponse(t, hasResp, &hasBody)
		if hasBody["exists"] != false {
			t.Fatalf("\nwanted:\nset_default absent from Lua\ngot:\n%#v", hasBody)
		}

		crudResp := callExtensionFn(t, server, ext.ID.String(), "crud", `{}`)
		if crudResp.Code != http.StatusOK {
			t.Fatalf("scope crud: %d %s", crudResp.Code, crudResp.Body.String())
		}
		var crudBody map[string]any
		decodeResponse(t, crudResp, &crudBody)
		if crudBody["in_scope"] != true || crudBody["count"] != float64(2) || crudBody["default_policy"] != "in" || crudBody["enabled"] != true {
			t.Fatalf("\nunwanted scope crud result:\n%#v", crudBody)
		}

		// Refuses modifying/deleting project-owned rule.
		if resp := callExtensionFn(t, server, ext.ID.String(), "delete_proj", `{"id":`+jsonNumber(projRule.ID)+`}`); resp.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 lua_error deleting project-owned rule\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
	})
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
