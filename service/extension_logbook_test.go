package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func TestExtensionLogbook_RetestsAndArtifacts(t *testing.T) {
	t.Parallel()

	t.Run("should expose retest and artifact methods in contract with permissions and effects", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		resp := requestControlAPI(server, http.MethodGet, "/rigs/contract", "")
		if resp.Code != http.StatusOK {
			t.Fatalf("GET /rigs/contract: %d %s", resp.Code, resp.Body.String())
		}
		var contract struct {
			LuaAPI extensions.APIReference `json:"lua_api"`
		}
		decodeResponse(t, resp, &contract)

		var logbookType *extensions.Type
		for i := range contract.LuaAPI.Types {
			if contract.LuaAPI.Types[i].Name == "logbook" {
				logbookType = &contract.LuaAPI.Types[i]
				break
			}
		}
		if logbookType == nil {
			t.Fatal("\nwanted:\nlogbook type in contract\ngot:\nnone")
		}
		byName := map[string]extensions.Entry{}
		for _, m := range logbookType.Methods {
			byName[m.Name] = m
		}

		wantMethods := map[string]struct {
			perm   domain.ExtensionPermission
			effect extensions.Effect
		}{
			"list_finding_retests":      {domain.PermissionLogbookRead, extensions.EffectRead},
			"get_finding_retest":        {domain.PermissionLogbookRead, extensions.EffectRead},
			"create_finding_retest":     {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"update_finding_retest":     {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"delete_finding_retest":     {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"link_finding_retest":       {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"unlink_finding_retest":     {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"get_artifact":              {domain.PermissionLogbookRead, extensions.EffectRead},
			"create_finding_artifact":   {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"create_test_case_artifact": {domain.PermissionLogbookWrite, extensions.EffectWrite},
			"delete_artifact":           {domain.PermissionLogbookWrite, extensions.EffectWrite},
		}
		for name, want := range wantMethods {
			entry, ok := byName[name]
			if !ok {
				t.Errorf("\nwanted:\nlogbook.%s in contract\ngot:\nmissing", name)
				continue
			}
			if entry.Permission != want.perm || entry.Effect != want.effect || entry.VM != extensions.VMRoutes {
				t.Errorf("logbook.%s\nwanted:\nperm=%s effect=%s vm=routes\ngot:\nperm=%s effect=%s vm=%s",
					name, want.perm, want.effect, entry.Permission, entry.Effect, entry.VM)
			}
		}
	})

	t.Run("should round-trip binary artifacts, manage retests, enforce size limit, and publish live SSE events", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		pairID := seedTrafficPair(t, lifecycle, "GET", "api.example.test", "/retest-lua", 403)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/logbook-full",
				"name": "Logbook Full",
				"version": "1.0.0",
				"permissions": ["logbook:read", "logbook:write", "traffic:read"]
			}`,
			"index.json": `{
				"routes": {
					"exercise": {"readonly": false},
					"read_artifact": {"readonly": true},
					"readonly_create_artifact": {"readonly": true},
					"readonly_delete_artifact": {"readonly": true},
					"readonly_create_retest": {"readonly": true},
					"oversized_artifact": {"readonly": false}
				}
			}`,
			"routes.lua": `
return {
	exercise = {
		readonly = false,
		handler = function(input)
			local lb = marasi:logbook()
			local tc = lb:create_test_case({ title = "Auth TC" })
			local f = lb:create_finding({ title = "Bypass", severity = "High", test_case_id = tc.id })

			-- Binary artifact with NUL and high bytes on finding and test case.
			local raw = marasi.encoding.base64:decode(input.b64)
			local fa = lb:create_finding_artifact(f.id, { filename = "shot.bin", mime_type = "application/octet-stream", data = raw })
			local tca = lb:create_test_case_artifact(tc.id, { filename = "notes.txt", data = "hello tc" })
			local fetched = lb:get_artifact(fa.id)
			local fetched_b64 = marasi.encoding.base64:encode(fetched.data)

			-- Retest CRUD + link/unlink.
			local r1 = lb:create_finding_retest(f.id, {
				status = "partial",
				note = "First retest",
				tested_at = "2026-12-01T10:00:00Z",
				requests = { input.pair_id },
			})
			local r2 = lb:create_finding_retest(f.id, {
				status = "fixed",
				note = "Second retest",
				tested_at = "2026-12-02T10:00:00Z",
			})
			lb:link_finding_retest(f.id, r2.id, input.pair_id)
			local r2_got = lb:get_finding_retest(f.id, r2.id)
			local r1_upd = lb:update_finding_retest(f.id, r1.id, { status = "vulnerable", note = "Still broken" })
			local listed = lb:list_finding_retests(f.id)
			local f_got = lb:get_finding(f.id)
			lb:unlink_finding_retest(f.id, r2.id, input.pair_id)
			lb:delete_finding_retest(f.id, r1.id)
			lb:delete_artifact(tca.id)

			return {
				finding_id = f.id,
				artifact_id = fa.id,
				tc_artifact_id = tca.id,
				artifact_finding_id = fetched.finding_id,
				artifact_size = fetched.size,
				fetched_b64 = fetched_b64,
				retest_count = #listed,
				finding_retest_count = #f_got.retests,
				r1_status = r1_upd.status,
				r2_items = #r2_got.items,
			}
		end,
	},
	read_artifact = {
		readonly = true,
		handler = function(input)
			local a = marasi:logbook():get_artifact(input.id)
			return { filename = a.filename, b64 = marasi.encoding.base64:encode(a.data) }
		end,
	},
	readonly_create_artifact = {
		readonly = true,
		handler = function(input)
			return marasi:logbook():create_finding_artifact(input.finding_id, { filename = "x.txt", data = "nope" })
		end,
	},
	readonly_delete_artifact = {
		readonly = true,
		handler = function(input)
			marasi:logbook():delete_artifact(input.id)
			return {}
		end,
	},
	readonly_create_retest = {
		readonly = true,
		handler = function(input)
			return marasi:logbook():create_finding_retest(input.finding_id, { status = "Fixed" })
		end,
	},
	oversized_artifact = {
		readonly = false,
		handler = function(input)
			local chunk = "A"
			for _ = 1, 20 do
				chunk = chunk .. chunk
			end
			local parts = {}
			for i = 1, 21 do
				parts[i] = chunk
			end
			local big = table.concat(parts)
			return marasi:logbook():create_finding_artifact(input.finding_id, { filename = "big.bin", data = big })
		end,
	},
}
`,
		})

		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		binaryPayload := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff, 0x00, 0x42}
		b64 := base64.StdEncoding.EncodeToString(binaryPayload)

		resp := callExtensionFn(t, server, ext.ID.String(), "exercise", fmt.Sprintf(`{"b64":%q,"pair_id":%q}`, b64, pairID))
		if resp.Code != http.StatusOK {
			t.Fatalf("exercise: %d %s", resp.Code, resp.Body.String())
		}
		var out struct {
			FindingID          string `json:"finding_id"`
			ArtifactID         string `json:"artifact_id"`
			TCArtifactID       string `json:"tc_artifact_id"`
			ArtifactFindingID  string `json:"artifact_finding_id"`
			ArtifactSize       int    `json:"artifact_size"`
			FetchedB64         string `json:"fetched_b64"`
			RetestCount        int    `json:"retest_count"`
			FindingRetestCount int    `json:"finding_retest_count"`
			R1Status           string `json:"r1_status"`
			R2Items            int    `json:"r2_items"`
		}
		decodeResponse(t, resp, &out)
		gotBytes, err := base64.StdEncoding.DecodeString(out.FetchedB64)
		if err != nil || !bytes.Equal(gotBytes, binaryPayload) {
			t.Fatalf("\nwanted:\nbinary round-trip %x\ngot:\n%x (err=%v)", binaryPayload, gotBytes, err)
		}
		if out.ArtifactFindingID != out.FindingID || out.ArtifactSize != len(binaryPayload) {
			t.Fatalf("\nwanted:\nartifact metadata matching finding %s and size %d\ngot:\n%+v", out.FindingID, len(binaryPayload), out)
		}
		if out.RetestCount != 2 || out.FindingRetestCount != 2 || out.R1Status != "Vulnerable" || out.R2Items != 1 {
			t.Fatalf("\nwanted:\n2 retests, R1 Vulnerable, R2 1 item\ngot:\n%+v", out)
		}

		// Verify live SSE events were published for both artifacts and retests.
		seenEvents := map[string]int{}
		deadline := time.After(500 * time.Millisecond)
		for {
			select {
			case ev := <-sub.events:
				seenEvents[ev.name]++
			case <-deadline:
				goto checkedEvents
			}
		}
	checkedEvents:
		for _, want := range []string{
			"artifact.created",
			"artifact.deleted",
			"finding.retest.created",
			"finding.retest.updated",
			"finding.retest.deleted",
			"finding.retest.linked",
			"finding.retest.unlinked",
		} {
			if seenEvents[want] == 0 {
				t.Errorf("\nwanted:\nSSE event %q published from Lua\ngot:\n%v", want, seenEvents)
			}
		}

		// Readonly route can read artifact, but cannot create/delete artifact or create retest.
		readResp := callExtensionFn(t, server, ext.ID.String(), "read_artifact", fmt.Sprintf(`{"id":%q}`, out.ArtifactID))
		if readResp.Code != http.StatusOK {
			t.Fatalf("read_artifact in readonly route: %d %s", readResp.Code, readResp.Body.String())
		}
		for _, route := range []string{"readonly_create_artifact", "readonly_delete_artifact", "readonly_create_retest"} {
			r := callExtensionFn(t, server, ext.ID.String(), route, fmt.Sprintf(`{"finding_id":%q,"id":%q}`, out.FindingID, out.ArtifactID))
			if r.Code != http.StatusBadRequest {
				t.Fatalf("%s\nwanted:\n400 refused in readonly route\ngot:\n%d %s", route, r.Code, r.Body.String())
			}
		}

		// Size limit (>20 MiB) is refused.
		bigResp := callExtensionFn(t, server, ext.ID.String(), "oversized_artifact", fmt.Sprintf(`{"finding_id":%q}`, out.FindingID))
		if bigResp.Code != http.StatusBadRequest || !strings.Contains(bigResp.Body.String(), "maximum size") {
			t.Fatalf("\nwanted:\n400 size limit refusal\ngot:\n%d %s", bigResp.Code, bigResp.Body.String())
		}
	})

	t.Run("should refuse artifact and retest methods when logbook permissions are missing", func(t *testing.T) {
		server, _, _, _ := newProjectOpenServer(t)
		findingID := createLogbookRecord(t, server, "finding", `{"title":"Perm check","severity":"Low"}`)

		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/no-logbook-perms",
				"name": "No Logbook Perms",
				"version": "1.0.0",
				"permissions": ["logbook:read"]
			}`,
			"index.json": `{
				"routes": {
					"try_create_artifact": {"readonly": false},
					"try_create_retest": {"readonly": false},
					"list_retests": {"readonly": true}
				}
			}`,
			"routes.lua": `
return {
	try_create_artifact = {
		readonly = false,
		handler = function(input)
			return marasi:logbook():create_finding_artifact(input.finding_id, { filename = "a.txt", data = "x" })
		end,
	},
	try_create_retest = {
		readonly = false,
		handler = function(input)
			return marasi:logbook():create_finding_retest(input.finding_id, { status = "Fixed" })
		end,
	},
	list_retests = {
		readonly = true,
		handler = function(input)
			return marasi:logbook():list_finding_retests(input.finding_id)
		end,
	},
}
`,
		})

		okResp := callExtensionFn(t, server, ext.ID.String(), "list_retests", fmt.Sprintf(`{"finding_id":%q}`, findingID))
		if okResp.Code != http.StatusOK {
			t.Fatalf("list_retests with logbook:read: %d %s", okResp.Code, okResp.Body.String())
		}
		for _, route := range []string{"try_create_artifact", "try_create_retest"} {
			r := callExtensionFn(t, server, ext.ID.String(), route, fmt.Sprintf(`{"finding_id":%q}`, findingID))
			if r.Code != http.StatusBadRequest {
				t.Fatalf("%s\nwanted:\n400 permission refusal\ngot:\n%d %s", route, r.Code, r.Body.String())
			}
			var errBody map[string]string
			decodeResponse(t, r, &errBody)
			if !strings.Contains(errBody["message"], "logbook:write") {
				t.Fatalf("%s\nwanted:\npermission error mentioning logbook:write\ngot:\n%#v", route, errBody)
			}
		}
		_ = json.Unmarshal
	})
}
