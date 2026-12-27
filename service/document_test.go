package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

func newDocumentServer(t *testing.T) *Server {
	t.Helper()
	repo := newTestRepository(t)
	return newTestServer(&marasi.Proxy{DocumentRepo: repo}, func() {})
}

func requestControlAPIWithHeaders(server *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		request.Header.Set(k, v)
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func nextDocumentEvent(t *testing.T, subscriber *eventSubscriber) serviceEvent {
	t.Helper()
	select {
	case ev, ok := <-subscriber.events:
		if !ok {
			t.Fatal("wanted: event\ngot: closed subscriber channel")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("wanted: event\ngot: timed out waiting for event")
		return serviceEvent{}
	}
}

func assertNoPendingEvent(t *testing.T, subscriber *eventSubscriber) {
	t.Helper()
	select {
	case ev := <-subscriber.events:
		t.Fatalf("wanted: no event\ngot: %s %s", ev.name, string(ev.data))
	default:
	}
}

func TestDocumentControlAPI(t *testing.T) {
	t.Parallel()

	t.Run("should keep APILevel at 1", func(t *testing.T) {
		if APILevel != 1 {
			t.Fatalf("wanted: APILevel 1\ngot: %d", APILevel)
		}
	})

	t.Run("should create, get, update, rename, and delete a document with ETag and metadata-only SSE events", func(t *testing.T) {
		server := newDocumentServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		// Create
		createRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"  Architecture  ","body":{"shapes":["box"]}}`)
		if createRes.Code != http.StatusOK || createRes.Header().Get("ETag") != `"1"` {
			t.Fatalf("wanted: 200 with ETag \"1\"\ngot: %d ETag=%q body=%s", createRes.Code, createRes.Header().Get("ETag"), createRes.Body)
		}
		var created domain.Document
		decodeResponse(t, createRes, &created)
		if created.OwnerType != domain.DocumentOwnerClient || created.OwnerID != "marasi-app" || created.Kind != "drawing" ||
			created.Name != "Architecture" || created.Revision != 1 || created.DataVersion != 1 ||
			created.BodySize != int64(len(`{"shapes":["box"]}`)) || created.AttachmentCount != 0 ||
			string(created.Body) != `{"shapes":["box"]}` {
			t.Fatalf("\nwanted:\nclient/marasi-app drawing Architecture rev=1 ver=1 body={\"shapes\":[\"box\"]}\ngot:\n%+v", created)
		}

		// Verify document.created SSE event has metadata only (no body key)
		createdEv := nextDocumentEvent(t, sub)
		if createdEv.name != "document.created" {
			t.Fatalf("\nwanted:\ndocument.created\ngot:\n%s", createdEv.name)
		}
		var createdEvMap map[string]any
		if err := json.Unmarshal(createdEv.data, &createdEvMap); err != nil {
			t.Fatalf("decoding created event: %v", err)
		}
		if _, hasBody := createdEvMap["body"]; hasBody {
			t.Fatalf("\nwanted:\nmetadata-only document.created event without body\ngot:\n%s", createdEv.data)
		}
		if createdEvMap["id"] != created.ID.String() || createdEvMap["name"] != "Architecture" || createdEvMap["revision"] != float64(1) {
			t.Fatalf("\nwanted:\nid=%s name=Architecture revision=1\ngot:\n%s", created.ID, createdEv.data)
		}

		// Duplicate name is allowed under same owner and kind
		dupRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Architecture","body":null,"data_version":2}`)
		if dupRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 for duplicate name\ngot:\n%d %s", dupRes.Code, dupRes.Body)
		}
		var dup domain.Document
		decodeResponse(t, dupRes, &dup)
		if dup.ID == created.ID || dup.DataVersion != 2 || string(dup.Body) != "null" {
			t.Fatalf("\nwanted:\ndistinct id, data_version=2, body=null\ngot:\n%+v", dup)
		}
		_ = nextDocumentEvent(t, sub) // consume duplicate document.created

		// Get
		getRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app/"+created.ID.String(), "")
		if getRes.Code != http.StatusOK || getRes.Header().Get("ETag") != `"1"` {
			t.Fatalf("\nwanted:\n200 with ETag \"1\"\ngot:\n%d ETag=%q body=%s", getRes.Code, getRes.Header().Get("ETag"), getRes.Body)
		}
		var fetched domain.Document
		decodeResponse(t, getRes, &fetched)
		if fetched.ID != created.ID || string(fetched.Body) != `{"shapes":["box"]}` {
			t.Fatalf("\nwanted:\nid=%s body={\"shapes\":[\"box\"]}\ngot:\n%+v", created.ID, fetched)
		}

		// PUT preserving omitted name and data_version
		putRes := requestControlAPI(server, http.MethodPut, "/documents/client/marasi-app/"+created.ID.String(), `{"body":{"shapes":["box","arrow"]}}`)
		if putRes.Code != http.StatusOK || putRes.Header().Get("ETag") != `"2"` {
			t.Fatalf("\nwanted:\n200 with ETag \"2\"\ngot:\n%d ETag=%q body=%s", putRes.Code, putRes.Header().Get("ETag"), putRes.Body)
		}
		var updated domain.Document
		decodeResponse(t, putRes, &updated)
		if updated.Name != "Architecture" || updated.DataVersion != 1 || updated.Revision != 2 ||
			string(updated.Body) != `{"shapes":["box","arrow"]}` || updated.UpdatedAt.Before(created.UpdatedAt) {
			t.Fatalf("\nwanted:\nname=Architecture ver=1 rev=2 body={\"shapes\":[\"box\",\"arrow\"]}\ngot:\n%+v", updated)
		}
		updatedEv := nextDocumentEvent(t, sub)
		if updatedEv.name != "document.updated" {
			t.Fatalf("\nwanted:\ndocument.updated\ngot:\n%s", updatedEv.name)
		}
		var updatedEvMap map[string]any
		if err := json.Unmarshal(updatedEv.data, &updatedEvMap); err != nil {
			t.Fatalf("decoding updated event: %v", err)
		}
		if _, hasBody := updatedEvMap["body"]; hasBody {
			t.Fatalf("\nwanted:\nmetadata-only document.updated event without body\ngot:\n%s", updatedEv.data)
		}
		if updatedEvMap["revision"] != float64(2) {
			t.Fatalf("\nwanted:\nrevision 2 in document.updated\ngot:\n%s", updatedEv.data)
		}

		// PUT updating body, name, and data_version atomically with quoted If-Match
		putAllRes := requestControlAPIWithHeaders(server, http.MethodPut, "/documents/client/marasi-app/"+created.ID.String(),
			`{"body":{"v":3},"name":"Updated Arch","data_version":3}`,
			map[string]string{"If-Match": `"2"`},
		)
		if putAllRes.Code != http.StatusOK || putAllRes.Header().Get("ETag") != `"3"` {
			t.Fatalf("\nwanted:\n200 with ETag \"3\"\ngot:\n%d ETag=%q body=%s", putAllRes.Code, putAllRes.Header().Get("ETag"), putAllRes.Body)
		}
		var updatedAll domain.Document
		decodeResponse(t, putAllRes, &updatedAll)
		if updatedAll.Name != "Updated Arch" || updatedAll.DataVersion != 3 || updatedAll.Revision != 3 || string(updatedAll.Body) != `{"v":3}` {
			t.Fatalf("\nwanted:\nname=\"Updated Arch\" ver=3 rev=3 body={\"v\":3}\ngot:\n%+v", updatedAll)
		}
		_ = nextDocumentEvent(t, sub)

		// Rename with bare If-Match returns metadata only (no body) and bumps revision
		renameRes := requestControlAPIWithHeaders(server, http.MethodPost, "/documents/client/marasi-app/"+created.ID.String()+"/rename",
			`{"name":"Final Arch"}`,
			map[string]string{"If-Match": "3"},
		)
		if renameRes.Code != http.StatusOK || renameRes.Header().Get("ETag") != `"4"` {
			t.Fatalf("\nwanted:\n200 with ETag \"4\"\ngot:\n%d ETag=%q body=%s", renameRes.Code, renameRes.Header().Get("ETag"), renameRes.Body)
		}
		var renameMap map[string]any
		decodeResponse(t, renameRes, &renameMap)
		if _, hasBody := renameMap["body"]; hasBody {
			t.Fatalf("\nwanted:\nrename response without body\ngot:\n%s", renameRes.Body)
		}
		if renameMap["name"] != "Final Arch" || renameMap["revision"] != float64(4) {
			t.Fatalf("\nwanted:\nname=\"Final Arch\" revision=4\ngot:\n%s", renameRes.Body)
		}
		renameEv := nextDocumentEvent(t, sub)
		if renameEv.name != "document.updated" {
			t.Fatalf("\nwanted:\ndocument.updated after rename\ngot:\n%s", renameEv.name)
		}
		var renameEvMap map[string]any
		if err := json.Unmarshal(renameEv.data, &renameEvMap); err != nil {
			t.Fatalf("decoding rename event: %v", err)
		}
		if _, hasBody := renameEvMap["body"]; hasBody || renameEvMap["name"] != "Final Arch" || renameEvMap["revision"] != float64(4) {
			t.Fatalf("\nwanted:\nmetadata-only event with name=\"Final Arch\" revision=4\ngot:\n%s", renameEv.data)
		}

		// Verify body was preserved by rename
		afterRename := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app/"+created.ID.String(), "")
		var afterRenameDoc domain.Document
		decodeResponse(t, afterRename, &afterRenameDoc)
		if string(afterRenameDoc.Body) != `{"v":3}` || afterRenameDoc.Name != "Final Arch" || afterRenameDoc.Revision != 4 {
			t.Fatalf("\nwanted:\nname=\"Final Arch\" rev=4 body={\"v\":3}\ngot:\n%+v", afterRenameDoc)
		}

		// Delete
		delRes := requestControlAPI(server, http.MethodDelete, "/documents/client/marasi-app/"+created.ID.String(), "")
		assertControlAPIResponse(t, delRes, http.StatusOK, `{"id":"`+created.ID.String()+`"}`+"\n")

		delEv := nextDocumentEvent(t, sub)
		if delEv.name != "document.deleted" {
			t.Fatalf("wanted: document.deleted\ngot: %s", delEv.name)
		}
		wantDelEv := `{"id":"` + created.ID.String() + `","owner_type":"client","owner_id":"marasi-app","kind":"drawing"}`
		if string(delEv.data) != wantDelEv {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantDelEv, string(delEv.data))
		}

		// Gone after delete
		missing := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app/"+created.ID.String(), "")
		assertControlAPIError(t, missing, http.StatusNotFound, "not_found")
		delAgain := requestControlAPI(server, http.MethodDelete, "/documents/client/marasi-app/"+created.ID.String(), "")
		assertControlAPIError(t, delAgain, http.StatusNotFound, "not_found")
	})

	t.Run("should isolate documents across owners and normalize extension owner UUIDs", func(t *testing.T) {
		server := newDocumentServer(t)
		extID := uuid.New()
		upperExtID := strings.ToUpper(extID.String())

		createRes := requestControlAPI(server, http.MethodPost, "/documents/extension/"+upperExtID, `{"kind":"notes","name":"Ext Note","body":{"ok":true}}`)
		if createRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", createRes.Code, createRes.Body)
		}
		var doc domain.Document
		decodeResponse(t, createRes, &doc)
		if doc.OwnerType != domain.DocumentOwnerExtension || doc.OwnerID != extID.String() {
			t.Fatalf("\nwanted:\nnormalized lowercase extension UUID %s\ngot:\n%s/%s", extID.String(), doc.OwnerType, doc.OwnerID)
		}

		// Same owner via lowercase UUID succeeds
		getSame := requestControlAPI(server, http.MethodGet, "/documents/extension/"+extID.String()+"/"+doc.ID.String(), "")
		if getSame.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for canonical extension owner\ngot: %d %s", getSame.Code, getSame.Body)
		}

		// Different extension UUID or client owner gets 404 on every item operation (even with stale If-Match)
		otherExt := uuid.New().String()
		for _, tc := range []struct {
			name    string
			method  string
			path    string
			body    string
			headers map[string]string
		}{
			{"other extension GET", http.MethodGet, "/documents/extension/" + otherExt + "/" + doc.ID.String(), "", nil},
			{"other extension PUT", http.MethodPut, "/documents/extension/" + otherExt + "/" + doc.ID.String(), `{"body":{}}`, map[string]string{"If-Match": `"99"`}},
			{"other extension rename", http.MethodPost, "/documents/extension/" + otherExt + "/" + doc.ID.String() + "/rename", `{"name":"Hijack"}`, map[string]string{"If-Match": `"99"`}},
			{"other extension DELETE", http.MethodDelete, "/documents/extension/" + otherExt + "/" + doc.ID.String(), "", nil},
			{"client owner GET", http.MethodGet, "/documents/client/marasi-app/" + doc.ID.String(), "", nil},
			{"client owner PUT", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"body":{}}`, nil},
			{"client owner rename", http.MethodPost, "/documents/client/marasi-app/" + doc.ID.String() + "/rename", `{"name":"Hijack"}`, nil},
			{"client owner DELETE", http.MethodDelete, "/documents/client/marasi-app/" + doc.ID.String(), "", nil},
		} {
			res := requestControlAPIWithHeaders(server, tc.method, tc.path, tc.body, tc.headers)
			if res.Code != http.StatusNotFound || res.Body.String() != "{\"error\":\"not_found\"}\n" {
				t.Errorf("%s: wanted 404 not_found, got %d %s", tc.name, res.Code, res.Body)
			}
		}
	})

	t.Run("should enforce If-Match preconditions and reject malformed headers", func(t *testing.T) {
		server := newDocumentServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		createRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"recipe","name":"Base64","body":{"ops":[]}}`)
		var doc domain.Document
		decodeResponse(t, createRes, &doc)
		_ = nextDocumentEvent(t, sub)

		// Bump to revision 2
		bumpRes := requestControlAPI(server, http.MethodPut, "/documents/client/marasi-app/"+doc.ID.String(), `{"body":{"ops":["from_base64"]}}`)
		if bumpRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", bumpRes.Code, bumpRes.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// Stale If-Match on PUT -> 412 revision_conflict with revision: 2 and no SSE event
		stalePut := requestControlAPIWithHeaders(server, http.MethodPut, "/documents/client/marasi-app/"+doc.ID.String(), `{"body":{"ops":["stale"]}}`, map[string]string{"If-Match": `"1"`})
		if stalePut.Code != http.StatusPreconditionFailed {
			t.Fatalf("wanted: 412\ngot: %d %s", stalePut.Code, stalePut.Body)
		}
		var conflict documentRevisionConflictResponse
		decodeResponse(t, stalePut, &conflict)
		if conflict.Error != "revision_conflict" || conflict.Message == "" || conflict.Revision != 2 {
			t.Fatalf("\nwanted:\nrevision_conflict with message and revision=2\ngot:\n%+v", conflict)
		}
		assertNoPendingEvent(t, sub)

		// Stale If-Match on rename -> 412 revision_conflict with revision: 2 and no SSE event
		staleRename := requestControlAPIWithHeaders(server, http.MethodPost, "/documents/client/marasi-app/"+doc.ID.String()+"/rename", `{"name":"Stale"}`, map[string]string{"If-Match": "1"})
		if staleRename.Code != http.StatusPreconditionFailed {
			t.Fatalf("\nwanted:\n412\ngot:\n%d %s", staleRename.Code, staleRename.Body)
		}
		var renameConflict documentRevisionConflictResponse
		decodeResponse(t, staleRename, &renameConflict)
		if renameConflict.Error != "revision_conflict" || renameConflict.Message == "" || renameConflict.Revision != 2 {
			t.Fatalf("\nwanted:\nrevision_conflict with message and revision=2\ngot:\n%+v", renameConflict)
		}
		assertNoPendingEvent(t, sub)

		// Malformed If-Match headers -> 400 bad_request
		for _, header := range []string{"", "   ", "0", `"0"`, "-1", "+1", "abc", `"abc"`, "*", `W/"2"`, `"2`, `1, 2`} {
			putBad := requestControlAPIWithHeaders(server, http.MethodPut, "/documents/client/marasi-app/"+doc.ID.String(), `{"body":{}}`, map[string]string{"If-Match": header})
			if putBad.Code != http.StatusBadRequest || putBad.Body.String() != "{\"error\":\"bad_request\"}\n" {
				t.Errorf("PUT If-Match=%q: wanted 400 bad_request, got %d %s", header, putBad.Code, putBad.Body)
			}
			renameBad := requestControlAPIWithHeaders(server, http.MethodPost, "/documents/client/marasi-app/"+doc.ID.String()+"/rename", `{"name":"X"}`, map[string]string{"If-Match": header})
			if renameBad.Code != http.StatusBadRequest || renameBad.Body.String() != "{\"error\":\"bad_request\"}\n" {
				t.Errorf("rename If-Match=%q: wanted 400 bad_request, got %d %s", header, renameBad.Code, renameBad.Body)
			}
		}

		// Multiple If-Match headers -> 400 bad_request
		req := httptest.NewRequest(http.MethodPut, "/documents/client/marasi-app/"+doc.ID.String(), strings.NewReader(`{"body":{}}`))
		req.Header.Add("If-Match", `"2"`)
		req.Header.Add("If-Match", `"2"`)
		multiRes := httptest.NewRecorder()
		server.ServeHTTP(multiRes, req)
		assertControlAPIError(t, multiRes, http.StatusBadRequest, "bad_request")
	})

	t.Run("should enforce owner reservation, field validation, immutable kind, and 5 MiB body cap", func(t *testing.T) {
		server := newDocumentServer(t)
		createRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Valid","body":{}}`)
		var doc domain.Document
		decodeResponse(t, createRes, &doc)

		// Reserved client/marasi rejected on writes with 400 reserved_client, allowed on GET (404 not_found)
		for _, tc := range []struct {
			name, method, path, body string
		}{
			{"create", http.MethodPost, "/documents/client/marasi", `{"kind":"k","name":"n","body":{}}`},
			{"update", http.MethodPut, "/documents/client/marasi/" + doc.ID.String(), `{"body":{}}`},
			{"rename", http.MethodPost, "/documents/client/marasi/" + doc.ID.String() + "/rename", `{"name":"n"}`},
			{"delete", http.MethodDelete, "/documents/client/marasi/" + doc.ID.String(), ""},
		} {
			res := requestControlAPI(server, tc.method, tc.path, tc.body)
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"reserved_client\"}\n" {
				t.Errorf("reserved client %s: wanted 400 reserved_client, got %d %s", tc.name, res.Code, res.Body)
			}
		}
		getReserved := requestControlAPI(server, http.MethodGet, "/documents/client/marasi/"+doc.ID.String(), "")
		assertControlAPIError(t, getReserved, http.StatusNotFound, "not_found")

		// Invalid owners, IDs, fields, and immutable kind -> 400 bad_request
		for _, tc := range []struct {
			name, method, path, body string
		}{
			{"unknown owner_type", http.MethodPost, "/documents/user/alice", `{"kind":"k","name":"n","body":{}}`},
			{"uppercase client", http.MethodPost, "/documents/client/Marasi-App", `{"kind":"k","name":"n","body":{}}`},
			{"dash-prefixed client", http.MethodPost, "/documents/client/-app", `{"kind":"k","name":"n","body":{}}`},
			{"65-char client", http.MethodPost, "/documents/client/a" + strings.Repeat("b", 64), `{"kind":"k","name":"n","body":{}}`},
			{"non-uuid extension", http.MethodPost, "/documents/extension/not-a-uuid", `{"kind":"k","name":"n","body":{}}`},
			{"non-uuid doc id on GET", http.MethodGet, "/documents/client/marasi-app/not-a-uuid", ""},
			{"non-uuid doc id on PUT", http.MethodPut, "/documents/client/marasi-app/not-a-uuid", `{"body":{}}`},
			{"non-uuid doc id on rename", http.MethodPost, "/documents/client/marasi-app/not-a-uuid/rename", `{"name":"x"}`},
			{"non-uuid doc id on DELETE", http.MethodDelete, "/documents/client/marasi-app/not-a-uuid", ""},
			{"empty kind", http.MethodPost, "/documents/client/marasi-app", `{"kind":"","name":"n","body":{}}`},
			{"leading space kind", http.MethodPost, "/documents/client/marasi-app", `{"kind":" drawing","name":"n","body":{}}`},
			{"trailing space kind", http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing ","name":"n","body":{}}`},
			{"control char kind", http.MethodPost, "/documents/client/marasi-app", `{"kind":"draw\ning","name":"n","body":{}}`},
			{"257-byte kind", http.MethodPost, "/documents/client/marasi-app", `{"kind":"` + strings.Repeat("k", 257) + `","name":"n","body":{}}`},
			{"empty name", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"","body":{}}`},
			{"whitespace name", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"   ","body":{}}`},
			{"control char name", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"bad\tname","body":{}}`},
			{"257-byte name", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"` + strings.Repeat("n", 257) + `","body":{}}`},
			{"missing body on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n"}`},
			{"invalid json on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":`},
			{"unknown field on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":{},"extra":1}`},
			{"trailing json on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":{}}{}`},
			{"zero data_version on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":{},"data_version":0}`},
			{"negative data_version on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":{},"data_version":-2}`},
			{"null data_version on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":{},"data_version":null}`},
			{"string data_version on create", http.MethodPost, "/documents/client/marasi-app", `{"kind":"k","name":"n","body":{},"data_version":"1"}`},
			{"missing body on PUT", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"name":"Renamed"}`},
			{"kind field on PUT (immutable)", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"kind":"recipe","body":{}}`},
			{"null name on PUT", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"name":null,"body":{}}`},
			{"empty name on PUT", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"name":"  ","body":{}}`},
			{"zero data_version on PUT", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"data_version":0,"body":{}}`},
			{"null data_version on PUT", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"data_version":null,"body":{}}`},
			{"empty name on rename", http.MethodPost, "/documents/client/marasi-app/" + doc.ID.String() + "/rename", `{"name":"   "}`},
			{"unknown field on rename", http.MethodPost, "/documents/client/marasi-app/" + doc.ID.String() + "/rename", `{"name":"ok","body":{}}`},
			{"oversized body on rename", http.MethodPost, "/documents/client/marasi-app/" + doc.ID.String() + "/rename", `{"name":"` + strings.Repeat("n", documentRenameMaxBodyBytes+1) + `"}`},
		} {
			res := requestControlAPI(server, tc.method, tc.path, tc.body)
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"bad_request\"}\n" {
				t.Errorf("%s:\nwanted:\n400 {\"error\":\"bad_request\"}\ngot:\n%d %s", tc.name, res.Code, res.Body)
			}
		}

		// Exact 5 MiB body succeeds
		exactBody := `"` + strings.Repeat("a", domain.DefaultDocumentMaxBodyBytes-2) + `"`
		exactRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Max Size","body":`+exactBody+`}`)
		if exactRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for exact 5 MiB body\ngot: %d %s", exactRes.Code, exactRes.Body)
		}
		var maxDoc domain.Document
		decodeResponse(t, exactRes, &maxDoc)
		if maxDoc.BodySize != domain.DefaultDocumentMaxBodyBytes {
			t.Fatalf("wanted: body_size %d\ngot: %d", domain.DefaultDocumentMaxBodyBytes, maxDoc.BodySize)
		}

		// 5 MiB + 1 byte fails with 413 document_too_large on create and update
		overOneByte := `"` + strings.Repeat("a", domain.DefaultDocumentMaxBodyBytes-1) + `"`
		for _, tc := range []struct {
			name, method, path, payload string
		}{
			{"create 5MiB+1", http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Too Big","body":` + overOneByte + `}`},
			{"update 5MiB+1", http.MethodPut, "/documents/client/marasi-app/" + doc.ID.String(), `{"body":` + overOneByte + `}`},
			{"create 6MiB", http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Way Too Big","body":"` + strings.Repeat("b", 6<<20) + `"}`},
		} {
			res := requestControlAPI(server, tc.method, tc.path, tc.payload)
			if res.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("%s: wanted 413, got %d %s", tc.name, res.Code, res.Body)
			}
			var refusal controlRefusalBody
			decodeResponse(t, res, &refusal)
			if refusal.Error != "document_too_large" || refusal.Message == "" {
				t.Fatalf("%s: wanted document_too_large with message, got %+v", tc.name, refusal)
			}
		}
	})
}

func TestDocumentsWithoutProject(t *testing.T) {
	t.Parallel()

	server := newTestServer(&marasi.Proxy{}, func() {})
	id := uuid.New().String()
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"A","body":{}}`},
		{http.MethodGet, "/documents/client/marasi-app/" + id, ""},
		{http.MethodPut, "/documents/client/marasi-app/" + id, `{"body":{}}`},
		{http.MethodPost, "/documents/client/marasi-app/" + id + "/rename", `{"name":"B"}`},
		{http.MethodDelete, "/documents/client/marasi-app/" + id, ""},
	} {
		t.Run("should return 404 not_found for "+tc.method+" "+tc.path+" when no project is open", func(t *testing.T) {
			res := requestControlAPI(server, tc.method, tc.path, tc.body)
			assertControlAPIError(t, res, http.StatusNotFound, "not_found")
		})
	}
}

func TestDocumentCORSPreconditions(t *testing.T) {
	t.Parallel()

	server := newDocumentServer(t)
	_, token, address := startTestControlAddress(t, server)
	baseURL := "http://" + address
	const origin = "http://localhost:5173"

	// Preflight must allow If-Match
	preflightReq, err := http.NewRequest(http.MethodOptions, baseURL+"/documents/client/marasi-app", nil)
	if err != nil {
		t.Fatal(err)
	}
	preflightReq.Header.Set("Origin", origin)
	preflightReq.Header.Set("Access-Control-Request-Method", http.MethodPut)
	preflightReq.Header.Set("Access-Control-Request-Headers", "authorization, content-type, if-match")
	preflightRes, err := http.DefaultClient.Do(preflightReq)
	if err != nil {
		t.Fatal(err)
	}
	preflightRes.Body.Close()
	if preflightRes.StatusCode != http.StatusNoContent {
		t.Fatalf("wanted: 204 preflight\ngot: %d", preflightRes.StatusCode)
	}
	if got := preflightRes.Header.Get("Access-Control-Allow-Headers"); got != "Authorization, Content-Type, If-Match, X-Marasi-Project-Token, X-Marasi-Extension-Token" {
		t.Fatalf("wanted: Access-Control-Allow-Headers: Authorization, Content-Type, If-Match, X-Marasi-Project-Token, X-Marasi-Extension-Token\ngot: %q", got)
	}

	// Actual cross-origin create must expose ETag
	createReq, err := http.NewRequest(http.MethodPost, baseURL+"/documents/client/marasi-app", strings.NewReader(`{"kind":"drawing","name":"CORS Doc","body":{"a":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	createReq.Header.Set("Authorization", "Bearer "+token)
	createReq.Header.Set("Origin", origin)
	createReq.Header.Set("Content-Type", "application/json")
	createRes, err := http.DefaultClient.Do(createReq)
	if err != nil {
		t.Fatal(err)
	}
	defer createRes.Body.Close()
	if createRes.StatusCode != http.StatusOK {
		t.Fatalf("wanted: 200\ngot: %d", createRes.StatusCode)
	}
	if got := createRes.Header.Get("Access-Control-Expose-Headers"); got != "ETag" {
		t.Fatalf("wanted: Access-Control-Expose-Headers: ETag\ngot: %q", got)
	}
	if got := createRes.Header.Get("ETag"); got != `"1"` {
		t.Fatalf("wanted: ETag \"1\"\ngot: %q", got)
	}
}

func TestDocumentClient(t *testing.T) {
	t.Parallel()

	server := newDocumentServer(t)
	socketPath := startUnixControlServer(t, server)
	client := NewClient(socketPath)
	defer client.Close()

	ctx := context.Background()
	owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}

	// Create
	v2 := int64(2)
	created, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind:        "drawing",
		Name:        "Client Doc",
		Body:        json.RawMessage(`{"nodes":[1]}`),
		DataVersion: &v2,
	})
	if err != nil {
		t.Fatalf("CreateDocument: %v", err)
	}
	if created.Revision != 1 || created.DataVersion != 2 || created.Name != "Client Doc" || string(created.Body) != `{"nodes":[1]}` {
		t.Fatalf("\nwanted:\nrev=1 ver=2 name=\"Client Doc\" body={\"nodes\":[1]}\ngot:\n%+v", created)
	}

	// Create with nil Body fails with 400 bad_request instead of serializing JSON null
	_, err = client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Missing Body",
		Body: nil,
	})
	var apiErr *DocumentAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "bad_request" {
		t.Fatalf("\nwanted:\n400 DocumentAPIError bad_request\ngot:\n%v", err)
	}

	// Create with explicit json.RawMessage("null") succeeds
	nullDoc, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Explicit Null",
		Body: json.RawMessage("null"),
	})
	if err != nil {
		t.Fatalf("CreateDocument with null body: %v", err)
	}
	if string(nullDoc.Body) != "null" {
		t.Fatalf("\nwanted:\nnull\ngot:\n%s", string(nullDoc.Body))
	}

	// Get
	fetched, err := client.GetDocument(ctx, owner, created.ID)
	if err != nil {
		t.Fatalf("GetDocument: %v", err)
	}
	if fetched.ID != created.ID || string(fetched.Body) != `{"nodes":[1]}` {
		t.Fatalf("\nwanted:\nid=%s body={\"nodes\":[1]}\ngot:\n%+v", created.ID, fetched)
	}

	// Update with nil Body fails with 400 bad_request and leaves stored body unchanged
	_, err = client.UpdateDocument(ctx, owner, created.ID, domain.DocumentUpdate{
		Body: nil,
	})
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "bad_request" {
		t.Fatalf("\nwanted:\n400 DocumentAPIError bad_request\ngot:\n%v", err)
	}
	unchanged, err := client.GetDocument(ctx, owner, created.ID)
	if err != nil {
		t.Fatalf("GetDocument after nil update: %v", err)
	}
	if unchanged.Revision != 1 || string(unchanged.Body) != `{"nodes":[1]}` {
		t.Fatalf("\nwanted:\nrev=1 body={\"nodes\":[1]}\ngot:\nrev=%d body=%s", unchanged.Revision, unchanged.Body)
	}

	// Update preserving Name and DataVersion with matching If-Match
	rev1 := int64(1)
	updated, err := client.UpdateDocument(ctx, owner, created.ID, domain.DocumentUpdate{
		Body:             json.RawMessage(`{"nodes":[1,2]}`),
		ExpectedRevision: &rev1,
	})
	if err != nil {
		t.Fatalf("UpdateDocument: %v", err)
	}
	if updated.Revision != 2 || updated.Name != "Client Doc" || updated.DataVersion != 2 || string(updated.Body) != `{"nodes":[1,2]}` {
		t.Fatalf("\nwanted:\nrev=2 name=\"Client Doc\" ver=2 body={\"nodes\":[1,2]}\ngot:\n%+v", updated)
	}

	// Update with explicit json.RawMessage("null") succeeds
	updatedNull, err := client.UpdateDocument(ctx, owner, nullDoc.ID, domain.DocumentUpdate{
		Body: json.RawMessage("null"),
	})
	if err != nil {
		t.Fatalf("UpdateDocument with null body: %v", err)
	}
	if updatedNull.Revision != 2 || string(updatedNull.Body) != "null" {
		t.Fatalf("\nwanted:\nrev=2 body=null\ngot:\nrev=%d body=%s", updatedNull.Revision, updatedNull.Body)
	}

	// Stale Update returns *DocumentAPIError with 412 revision_conflict and Revision == 2
	_, err = client.UpdateDocument(ctx, owner, created.ID, domain.DocumentUpdate{
		Body:             json.RawMessage(`{"nodes":[]}`),
		ExpectedRevision: &rev1,
	})
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusPreconditionFailed || apiErr.Code != "revision_conflict" || apiErr.Revision != 2 {
		t.Fatalf("\nwanted:\n412 DocumentAPIError revision_conflict rev=2\ngot:\n%v", err)
	}

	// Rename with matching If-Match
	rev2 := int64(2)
	renamed, err := client.RenameDocument(ctx, owner, created.ID, domain.DocumentRename{
		Name:             "Renamed Client Doc",
		ExpectedRevision: &rev2,
	})
	if err != nil {
		t.Fatalf("RenameDocument: %v", err)
	}
	if renamed.Revision != 3 || renamed.Name != "Renamed Client Doc" {
		t.Fatalf("\nwanted:\nrev=3 name=\"Renamed Client Doc\"\ngot:\n%+v", renamed)
	}

	// Stale Rename returns 412 revision_conflict with Revision == 3
	_, err = client.RenameDocument(ctx, owner, created.ID, domain.DocumentRename{
		Name:             "Stale Rename",
		ExpectedRevision: &rev2,
	})
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusPreconditionFailed || apiErr.Code != "revision_conflict" || apiErr.Revision != 3 {
		t.Fatalf("wanted: 412 DocumentAPIError revision_conflict rev=3\ngot: %v", err)
	}

	// Delete
	if err := client.DeleteDocument(ctx, owner, created.ID); err != nil {
		t.Fatalf("DeleteDocument: %v", err)
	}

	// Get after Delete returns 404 not_found
	_, err = client.GetDocument(ctx, owner, created.ID)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" {
		t.Fatalf("wanted: 404 DocumentAPIError not_found\ngot: %v", err)
	}

	// Reserved client write returns 400 reserved_client
	_, err = client.CreateDocument(ctx, domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: domain.ReservedClient}, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Nope",
		Body: json.RawMessage(`{}`),
	})
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "reserved_client" {
		t.Fatalf("wanted: 400 DocumentAPIError reserved_client\ngot: %v", err)
	}
}
