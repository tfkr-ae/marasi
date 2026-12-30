package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestFindingRetestControlAPIAndSSE(t *testing.T) {
	t.Parallel()

	t.Run("should handle CRUD, status normalization, atomic create requests, link/unlink, and SSE events", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)
		pair1 := seedTrafficPair(t, lifecycle, "GET", "api.example.test", "/retest-1", 200)
		pair2 := seedTrafficPair(t, lifecycle, "POST", "api.example.test", "/retest-2", 403)

		findingID := createLogbookRecord(t, server, "finding", `{"title":"Auth bypass","severity":"High"}`)

		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		drainEvent := func(wantName string) map[string]any {
			t.Helper()
			select {
			case ev := <-sub.events:
				if ev.name != wantName {
					t.Fatalf("\nwanted:\nevent %q\ngot:\n%q (%s)", wantName, ev.name, ev.data)
				}
				var payload map[string]any
				if err := json.Unmarshal(ev.data, &payload); err != nil {
					t.Fatalf("unmarshaling %s: %v", ev.name, err)
				}
				return payload
			case <-time.After(2 * time.Second):
				t.Fatalf("\nwanted:\nevent %q\ngot:\ntimeout", wantName)
				return nil
			}
		}

		// Invalid or empty status is refused with a coded validation error.
		for _, body := range []string{`{}`, `{"status":""}`, `{"status":"Unknown"}`, `{"status":null}`} {
			w := requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest", body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("body %s\nwanted:\n400\ngot:\n%d %s", body, w.Code, w.Body.String())
			}
			var errResp map[string]string
			decodeResponse(t, w, &errResp)
			if errResp["error"] != "invalid_retest_status" {
				t.Fatalf("body %s\nwanted:\ninvalid_retest_status\ngot:\n%#v", body, errResp)
			}
		}

		// Unknown request in create refuses the whole create without persisting a retest.
		w := requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest", fmt.Sprintf(`{"status":"partial","requests":[%q,%q]}`, pair1, uuid.New()))
		if w.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404 for unknown request on create\ngot:\n%d %s", w.Code, w.Body.String())
		}
		var emptyList findingRetestList
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/finding/"+findingID+"/retest", ""), &emptyList)
		if len(emptyList.Items) != 0 {
			t.Fatalf("\nwanted:\n0 retests after refused atomic create\ngot:\n%d", len(emptyList.Items))
		}

		// Create with lowercase status -> normalized to "Vulnerable", plus atomic request link.
		t1 := "2026-12-01T10:00:00Z"
		w = requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest", fmt.Sprintf(`{"status":"vulnerable","note":"Still exploitable","tested_at":%q,"requests":[%q]}`, t1, pair1))
		if w.Code != http.StatusOK {
			t.Fatalf("create retest: %d %s", w.Code, w.Body.String())
		}
		var created findingRetestResponse
		decodeResponse(t, w, &created)
		if created.Status != domain.RetestStatusVulnerable || created.Note != "Still exploitable" {
			t.Fatalf("\nwanted:\nVulnerable with note\ngot:\n%+v", created)
		}
		createdEv := drainEvent("finding.retest.created")
		if createdEv["id"] != created.ID.String() || createdEv["status"] != "Vulnerable" {
			t.Fatalf("\nwanted:\nfinding.retest.created event\ngot:\n%#v", createdEv)
		}
		linkedEv := drainEvent("finding.retest.linked")
		if linkedEv["retest_id"] != created.ID.String() || linkedEv["id"] != pair1.String() {
			t.Fatalf("\nwanted:\nfinding.retest.linked event for %s\ngot:\n%#v", pair1, linkedEv)
		}

		// Create second retest with default tested_at (after t1).
		w = requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest", `{"status":"FIXED","note":"Verified closed"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("create second retest: %d %s", w.Code, w.Body.String())
		}
		var created2 findingRetestResponse
		decodeResponse(t, w, &created2)
		if created2.Status != domain.RetestStatusFixed {
			t.Fatalf("\nwanted:\nFixed\ngot:\n%s", created2.Status)
		}
		drainEvent("finding.retest.created")

		// Link pair2 to second retest, reject duplicate, then unlink.
		w = requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest/"+created2.ID.String()+"/traffic", fmt.Sprintf(`{"id":%q}`, pair2))
		if w.Code != http.StatusOK {
			t.Fatalf("link pair2: %d %s", w.Code, w.Body.String())
		}
		drainEvent("finding.retest.linked")

		dup := requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest/"+created2.ID.String()+"/traffic", fmt.Sprintf(`{"id":%q}`, pair2))
		if dup.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 already_linked\ngot:\n%d %s", dup.Code, dup.Body.String())
		}

		// GET /finding/{id} includes both retests in chronological order with their items.
		var detail findingDetail
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/finding/"+findingID, ""), &detail)
		if len(detail.Retests) != 2 || detail.Retests[0].ID != created.ID || detail.Retests[1].ID != created2.ID {
			t.Fatalf("\nwanted:\n2 ordered retests on finding detail\ngot:\n%+v", detail.Retests)
		}
		if len(detail.Retests[0].Items) != 1 || detail.Retests[0].Items[0].ID != pair1 || len(detail.Retests[1].Items) != 1 || detail.Retests[1].Items[0].ID != pair2 {
			t.Fatalf("\nwanted:\nlinked items on each retest\ngot:\n%+v", detail.Retests)
		}

		// Partial update: status + note + tested_at.
		w = requestControlAPI(server, http.MethodPost, "/finding/"+findingID+"/retest/"+created.ID.String(), `{"status":"partial","note":"Mitigated partially"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("update retest: %d %s", w.Code, w.Body.String())
		}
		var updated findingRetestResponse
		decodeResponse(t, w, &updated)
		if updated.Status != domain.RetestStatusPartial || updated.Note != "Mitigated partially" {
			t.Fatalf("\nwanted:\nPartial with updated note\ngot:\n%+v", updated)
		}
		drainEvent("finding.retest.updated")

		// Unlink pair2.
		w = requestControlAPI(server, http.MethodDelete, "/finding/"+findingID+"/retest/"+created2.ID.String()+"/traffic/"+pair2.String(), "")
		if w.Code != http.StatusOK {
			t.Fatalf("unlink pair2: %d %s", w.Code, w.Body.String())
		}
		drainEvent("finding.retest.unlinked")

		// Delete first retest.
		w = requestControlAPI(server, http.MethodDelete, "/finding/"+findingID+"/retest/"+created.ID.String(), "")
		if w.Code != http.StatusOK {
			t.Fatalf("delete retest: %d %s", w.Code, w.Body.String())
		}
		deletedEv := drainEvent("finding.retest.deleted")
		if deletedEv["id"] != created.ID.String() || deletedEv["finding_id"] != findingID {
			t.Fatalf("\nwanted:\nfinding.retest.deleted with finding_id and id\ngot:\n%#v", deletedEv)
		}

		// GET deleted retest returns 404.
		gone := requestControlAPI(server, http.MethodGet, "/finding/"+findingID+"/retest/"+created.ID.String(), "")
		if gone.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n404\ngot:\n%d %s", gone.Code, gone.Body.String())
		}
	})
}

func TestMCPFindingRetestTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	pair := seedTrafficPair(t, lifecycle, "GET", "api.example.test", "/check", 403)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	finding := mcpCall[findingResponse](t, client, "finding_create", map[string]any{
		"title": "SQLi", "severity": "High", "project_token": token,
	})

	t.Run("should create, list, get, update, link, unlink, and delete a finding retest", func(t *testing.T) {
		created := mcpCall[findingRetestResponse](t, client, "finding_retest_create", map[string]any{
			"id": finding.ID, "status": "Partial", "note": "Needs extra check", "tested_at": "2026-12-15T08:00:00Z", "project_token": token,
		})
		if created.Status != domain.RetestStatusPartial || created.Note != "Needs extra check" {
			t.Fatalf("\nwanted:\nPartial retest\ngot:\n%+v", created)
		}

		link := map[string]any{"id": finding.ID, "retest_id": created.ID, "request_id": pair, "project_token": token}
		wantLink := findingRetestTrafficResponse{FindingID: finding.ID, RetestID: created.ID, ID: pair}
		if got := mcpCall[findingRetestTrafficResponse](t, client, "finding_retest_link", link); got != wantLink {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", wantLink, got)
		}

		got := mcpCall[findingRetestDetail](t, client, "finding_retest_get", map[string]any{"id": finding.ID, "retest_id": created.ID, "project_token": token})
		if len(got.Items) != 1 || got.Items[0].ID != pair {
			t.Fatalf("\nwanted:\n1 linked pair %s\ngot:\n%+v", pair, got)
		}

		listed := mcpCall[findingRetestList](t, client, "finding_retest_list", map[string]any{"id": finding.ID, "project_token": token})
		if len(listed.Items) != 1 || listed.Items[0].ID != created.ID {
			t.Fatalf("\nwanted:\n1 listed retest\ngot:\n%+v", listed)
		}

		fullFindings := mcpCall[findingListOutput](t, client, "finding_list", map[string]any{"full": true, "project_token": token})
		if len(fullFindings.Items) != 1 || len(fullFindings.Items[0].Retests) != 1 || fullFindings.Items[0].Retests[0].ID != created.ID {
			t.Fatalf("\nwanted:\nfinding_list full=true to include retest\ngot:\n%+v", fullFindings.Items)
		}

		updated := mcpCall[findingRetestResponse](t, client, "finding_retest_update", map[string]any{
			"id": finding.ID, "retest_id": created.ID, "status": "Fixed", "note": "Verified fixed", "project_token": token,
		})
		if updated.Status != domain.RetestStatusFixed || updated.Note != "Verified fixed" {
			t.Fatalf("\nwanted:\nFixed retest\ngot:\n%+v", updated)
		}

		if got := mcpCall[findingRetestTrafficResponse](t, client, "finding_retest_unlink", link); got != wantLink {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", wantLink, got)
		}

		deleted := mcpCall[findingRetestDeletedResponse](t, client, "finding_retest_delete", map[string]any{
			"id": finding.ID, "retest_id": created.ID, "project_token": token,
		})
		if deleted.ID != created.ID || deleted.FindingID != finding.ID {
			t.Fatalf("\nwanted:\ndeleted retest %s\ngot:\n%+v", created.ID, deleted)
		}
		client.refuse(t, "finding_retest_get", map[string]any{"id": finding.ID, "retest_id": created.ID}, "not_found")
		_ = strings.TrimSpace
	})
}

var _ = httptest.NewRecorder
