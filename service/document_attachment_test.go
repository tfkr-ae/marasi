package service

import (
	"bytes"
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

type documentAttachmentMetadataJSON struct {
	ID         uuid.UUID `json:"id"`
	DocumentID uuid.UUID `json:"document_id"`
	Filename   string    `json:"filename"`
	MimeType   string    `json:"mime_type"`
	Size       int64     `json:"size"`
	CreatedAt  time.Time `json:"created_at"`
}

func requestControlAPIBytes(server *Server, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	for k, v := range headers {
		request.Header.Set(k, v)
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func TestDocumentAttachmentControlAPI(t *testing.T) {
	t.Parallel()

	t.Run("should upload, list, and get attachment metadata without changing parent revision", func(t *testing.T) {
		server := newDocumentServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		createDocRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Canvas","body":{"shapes":[]}}`)
		if createDocRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 creating document\ngot:\n%d %s", createDocRes.Code, createDocRes.Body)
		}
		var doc domain.Document
		decodeResponse(t, createDocRes, &doc)
		_ = nextDocumentEvent(t, sub) // consume document.created

		basePath := "/documents/client/marasi-app/" + doc.ID.String()

		// Empty attachment list initially
		emptyListRes := requestControlAPI(server, http.MethodGet, basePath+"/attachments", "")
		assertControlAPIResponse(t, emptyListRes, http.StatusOK, "{\"items\":[]}\n")

		// Upload PNG attachment with explicit Content-Type
		pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01, 0x02}
		uploadRes := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=shot.png", pngBytes, map[string]string{
			"Content-Type": "image/png",
		})
		if uploadRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", uploadRes.Code, uploadRes.Body)
		}
		var att1 documentAttachmentMetadataJSON
		decodeResponse(t, uploadRes, &att1)
		if att1.ID.Version() != 7 || att1.DocumentID != doc.ID || att1.Filename != "shot.png" ||
			att1.MimeType != "image/png" || att1.Size != int64(len(pngBytes)) || att1.CreatedAt.IsZero() {
			t.Fatalf("\nwanted:\nuuidv7 doc=%s filename=shot.png mime=image/png size=%d\ngot:\n%+v", doc.ID, len(pngBytes), att1)
		}

		// Verify document.attachment.created SSE event is metadata-only and carries owner/kind
		createdEv := nextDocumentEvent(t, sub)
		if createdEv.name != "document.attachment.created" {
			t.Fatalf("\nwanted:\ndocument.attachment.created\ngot:\n%s", createdEv.name)
		}
		var createdEvMap map[string]any
		if err := json.Unmarshal(createdEv.data, &createdEvMap); err != nil {
			t.Fatalf("decoding created event: %v", err)
		}
		if _, hasData := createdEvMap["data"]; hasData {
			t.Fatalf("\nwanted:\nmetadata-only event without data\ngot:\n%s", createdEv.data)
		}
		if createdEvMap["id"] != att1.ID.String() ||
			createdEvMap["document_id"] != doc.ID.String() ||
			createdEvMap["owner_type"] != "client" ||
			createdEvMap["owner_id"] != "marasi-app" ||
			createdEvMap["kind"] != "drawing" ||
			createdEvMap["filename"] != "shot.png" ||
			createdEvMap["mime_type"] != "image/png" ||
			createdEvMap["size"] != float64(len(pngBytes)) ||
			createdEvMap["created_at"] == "" {
			t.Fatalf("\nwanted:\nmetadata for attachment %s on client/marasi-app drawing shot.png\ngot:\n%s", att1.ID, createdEv.data)
		}

		// Upload second attachment without Content-Type -> defaults to application/octet-stream
		rawBytes := []byte("hello raw")
		uploadRes2 := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=notes.bin", rawBytes, nil)
		if uploadRes2.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", uploadRes2.Code, uploadRes2.Body)
		}
		var att2 documentAttachmentMetadataJSON
		decodeResponse(t, uploadRes2, &att2)
		if att2.ID.Version() != 7 || att2.MimeType != "application/octet-stream" || att2.Size != int64(len(rawBytes)) {
			t.Fatalf("\nwanted:\nuuidv7 mime=application/octet-stream size=%d\ngot:\n%+v", len(rawBytes), att2)
		}
		_ = nextDocumentEvent(t, sub) // consume second document.attachment.created

		// List returns both attachments in created_at ASC, id ASC order
		listRes := requestControlAPI(server, http.MethodGet, basePath+"/attachments", "")
		if listRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", listRes.Code, listRes.Body)
		}
		var listed struct {
			Items []documentAttachmentMetadataJSON `json:"items"`
		}
		decodeResponse(t, listRes, &listed)
		if len(listed.Items) != 2 || listed.Items[0].ID != att1.ID || listed.Items[1].ID != att2.ID {
			t.Fatalf("\nwanted:\n[%s, %s]\ngot:\n%+v", att1.ID, att2.ID, listed.Items)
		}

		// Get single attachment metadata (no data field)
		getAttRes := requestControlAPI(server, http.MethodGet, basePath+"/attachments/"+att1.ID.String(), "")
		if getAttRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", getAttRes.Code, getAttRes.Body)
		}
		var getAttMap map[string]any
		decodeResponse(t, getAttRes, &getAttMap)
		if _, hasData := getAttMap["data"]; hasData {
			t.Fatalf("\nwanted:\nmetadata without data\ngot:\n%s", getAttRes.Body)
		}
		if getAttMap["id"] != att1.ID.String() || getAttMap["document_id"] != doc.ID.String() || getAttMap["filename"] != "shot.png" {
			t.Fatalf("\nwanted:\nid=%s document_id=%s filename=shot.png\ngot:\n%s", att1.ID, doc.ID, getAttRes.Body)
		}

		// Parent document revision and ETag are unchanged, while attachment_count is 2
		getDocRes := requestControlAPI(server, http.MethodGet, basePath, "")
		if getDocRes.Code != http.StatusOK || getDocRes.Header().Get("ETag") != `"1"` {
			t.Fatalf("wanted: 200 with ETag \"1\"\ngot: %d ETag=%q body=%s", getDocRes.Code, getDocRes.Header().Get("ETag"), getDocRes.Body)
		}
		var afterUpload domain.Document
		decodeResponse(t, getDocRes, &afterUpload)
		if afterUpload.Revision != 1 || !afterUpload.UpdatedAt.Equal(doc.UpdatedAt) || afterUpload.AttachmentCount != 2 {
			t.Fatalf("wanted: revision=1 updated_at=%s attachment_count=2\ngot: revision=%d updated_at=%s attachment_count=%d",
				doc.UpdatedAt, afterUpload.Revision, afterUpload.UpdatedAt, afterUpload.AttachmentCount)
		}
	})

	t.Run("should download raw attachment bytes with security headers and safe Content-Disposition", func(t *testing.T) {
		server := newDocumentServer(t)
		createDocRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Downloads","body":{}}`)
		var doc domain.Document
		decodeResponse(t, createDocRes, &doc)
		basePath := "/documents/client/marasi-app/" + doc.ID.String()

		// HTML payload with quotes/spaces in filename
		htmlPayload := []byte("<script>alert(1)</script>\x00\xff")
		uploadHTML := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=evil+%22page%22.html", htmlPayload, map[string]string{
			"Content-Type": "text/html; charset=utf-8",
		})
		if uploadHTML.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", uploadHTML.Code, uploadHTML.Body)
		}
		var htmlAtt documentAttachmentMetadataJSON
		decodeResponse(t, uploadHTML, &htmlAtt)

		contentRes := requestControlAPI(server, http.MethodGet, basePath+"/attachments/"+htmlAtt.ID.String()+"/content", "")
		if contentRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", contentRes.Code, contentRes.Body)
		}
		if !bytes.Equal(contentRes.Body.Bytes(), htmlPayload) {
			t.Fatalf("wanted exact raw bytes %x\ngot: %x", htmlPayload, contentRes.Body.Bytes())
		}
		if got := contentRes.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Fatalf("wanted: Content-Type text/html; charset=utf-8\ngot: %q", got)
		}
		if got := contentRes.Header().Get("Content-Disposition"); got != `attachment; filename="evil \"page\".html"` {
			t.Fatalf("wanted: attachment Content-Disposition\ngot: %q", got)
		}
		if got := contentRes.Header().Get("Content-Security-Policy"); got != "sandbox" {
			t.Fatalf("wanted: Content-Security-Policy sandbox\ngot: %q", got)
		}
		if got := contentRes.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("wanted: X-Content-Type-Options nosniff\ngot: %q", got)
		}

		// 0-byte attachment with default Content-Type
		uploadEmpty := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=empty.dat", nil, nil)
		if uploadEmpty.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for 0-byte upload\ngot: %d %s", uploadEmpty.Code, uploadEmpty.Body)
		}
		var emptyAtt documentAttachmentMetadataJSON
		decodeResponse(t, uploadEmpty, &emptyAtt)
		if emptyAtt.Size != 0 || emptyAtt.MimeType != "application/octet-stream" {
			t.Fatalf("\nwanted:\nsize=0 mime_type=application/octet-stream\ngot:\n%+v", emptyAtt)
		}

		emptyContentRes := requestControlAPI(server, http.MethodGet, basePath+"/attachments/"+emptyAtt.ID.String()+"/content", "")
		if emptyContentRes.Code != http.StatusOK || emptyContentRes.Body.Len() != 0 {
			t.Fatalf("\nwanted:\n200 with 0 bytes\ngot:\n%d len=%d", emptyContentRes.Code, emptyContentRes.Body.Len())
		}
		if got := emptyContentRes.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("\nwanted:\napplication/octet-stream\ngot:\n%q", got)
		}
		if got := emptyContentRes.Header().Get("Content-Disposition"); got != "attachment; filename=empty.dat" {
			t.Fatalf("\nwanted:\nattachment; filename=empty.dat\ngot:\n%q", got)
		}
		if got := emptyContentRes.Header().Get("Content-Security-Policy"); got != "sandbox" || emptyContentRes.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("\nwanted:\nContent-Security-Policy=sandbox X-Content-Type-Options=nosniff\ngot:\n%v", emptyContentRes.Header())
		}
	})

	t.Run("should delete individual attachment without bumping revision and cascade on parent delete with document.deleted only", func(t *testing.T) {
		server := newDocumentServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		createDocRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Cascade","body":{"v":1}}`)
		var doc domain.Document
		decodeResponse(t, createDocRes, &doc)
		_ = nextDocumentEvent(t, sub)

		basePath := "/documents/client/marasi-app/" + doc.ID.String()

		upload1 := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=one.png", []byte("one"), map[string]string{"Content-Type": "image/png"})
		var att1 documentAttachmentMetadataJSON
		decodeResponse(t, upload1, &att1)
		_ = nextDocumentEvent(t, sub)

		upload2 := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=two.png", []byte("two"), map[string]string{"Content-Type": "image/png"})
		var att2 documentAttachmentMetadataJSON
		decodeResponse(t, upload2, &att2)
		_ = nextDocumentEvent(t, sub)

		// Delete first attachment
		delAttRes := requestControlAPI(server, http.MethodDelete, basePath+"/attachments/"+att1.ID.String(), "")
		wantDelBody := `{"id":"` + att1.ID.String() + `","document_id":"` + doc.ID.String() + `"}` + "\n"
		assertControlAPIResponse(t, delAttRes, http.StatusOK, wantDelBody)

		// Verify document.attachment.deleted SSE event
		delAttEv := nextDocumentEvent(t, sub)
		if delAttEv.name != "document.attachment.deleted" {
			t.Fatalf("wanted: document.attachment.deleted\ngot: %s", delAttEv.name)
		}
		wantDelEv := `{"id":"` + att1.ID.String() + `","document_id":"` + doc.ID.String() + `","owner_type":"client","owner_id":"marasi-app","kind":"drawing"}`
		if string(delAttEv.data) != wantDelEv {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantDelEv, string(delAttEv.data))
		}
		assertNoPendingEvent(t, sub)

		// Parent document revision and ETag are unchanged, attachment_count is now 1
		getDocRes := requestControlAPI(server, http.MethodGet, basePath, "")
		if getDocRes.Code != http.StatusOK || getDocRes.Header().Get("ETag") != `"1"` {
			t.Fatalf("wanted: 200 with ETag \"1\"\ngot: %d ETag=%q", getDocRes.Code, getDocRes.Header().Get("ETag"))
		}
		var afterDel domain.Document
		decodeResponse(t, getDocRes, &afterDel)
		if afterDel.Revision != 1 || !afterDel.UpdatedAt.Equal(doc.UpdatedAt) || afterDel.AttachmentCount != 1 {
			t.Fatalf("wanted: revision=1 updated_at=%s attachment_count=1\ngot: revision=%d updated_at=%s attachment_count=%d",
				doc.UpdatedAt, afterDel.Revision, afterDel.UpdatedAt, afterDel.AttachmentCount)
		}

		// Deleted attachment is gone on metadata, content, and repeated delete
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, basePath + "/attachments/" + att1.ID.String()},
			{http.MethodGet, basePath + "/attachments/" + att1.ID.String() + "/content"},
			{http.MethodDelete, basePath + "/attachments/" + att1.ID.String()},
		} {
			res := requestControlAPI(server, tc.method, tc.path, "")
			assertControlAPIError(t, res, http.StatusNotFound, "not_found")
		}

		// Delete parent document: cascades att2 and emits ONLY document.deleted
		delDocRes := requestControlAPI(server, http.MethodDelete, basePath, "")
		assertControlAPIResponse(t, delDocRes, http.StatusOK, `{"id":"`+doc.ID.String()+`"}`+"\n")

		delDocEv := nextDocumentEvent(t, sub)
		if delDocEv.name != "document.deleted" {
			t.Fatalf("wanted: document.deleted\ngot: %s", delDocEv.name)
		}
		assertNoPendingEvent(t, sub)

		// All attachment routes on the deleted parent return 404 not_found
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, basePath + "/attachments"},
			{http.MethodGet, basePath + "/attachments/" + att2.ID.String()},
			{http.MethodGet, basePath + "/attachments/" + att2.ID.String() + "/content"},
			{http.MethodDelete, basePath + "/attachments/" + att2.ID.String()},
		} {
			res := requestControlAPI(server, tc.method, tc.path, "")
			assertControlAPIError(t, res, http.StatusNotFound, "not_found")
		}
	})

	t.Run("should enforce SQL owner isolation, document/attachment pairing, and extension UUID normalization", func(t *testing.T) {
		server := newDocumentServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		extID := uuid.New()
		upperExtID := strings.ToUpper(extID.String())

		// Create two documents under the same extension owner
		createDocA := requestControlAPI(server, http.MethodPost, "/documents/extension/"+upperExtID, `{"kind":"diagram","name":"Doc A","body":{}}`)
		var docA domain.Document
		decodeResponse(t, createDocA, &docA)
		_ = nextDocumentEvent(t, sub)

		createDocB := requestControlAPI(server, http.MethodPost, "/documents/extension/"+extID.String(), `{"kind":"diagram","name":"Doc B","body":{}}`)
		var docB domain.Document
		decodeResponse(t, createDocB, &docB)
		_ = nextDocumentEvent(t, sub)

		// Upload attachment to Doc A via uppercase extension UUID; SSE event must normalize owner_id
		uploadRes := requestControlAPIBytes(server, http.MethodPost, "/documents/extension/"+upperExtID+"/"+docA.ID.String()+"/attachments?filename=a.png", []byte("A-bytes"), map[string]string{"Content-Type": "image/png"})
		if uploadRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", uploadRes.Code, uploadRes.Body)
		}
		var attA documentAttachmentMetadataJSON
		decodeResponse(t, uploadRes, &attA)

		createdEv := nextDocumentEvent(t, sub)
		var evMap map[string]any
		if err := json.Unmarshal(createdEv.data, &evMap); err != nil {
			t.Fatalf("decoding event: %v", err)
		}
		if evMap["owner_type"] != "extension" || evMap["owner_id"] != extID.String() {
			t.Fatalf("wanted canonical extension owner_id %s\ngot: %s", extID.String(), createdEv.data)
		}

		// Cross-owner attempts on all 5 routes return 404 not_found
		otherExt := uuid.New().String()
		missingDoc := uuid.New().String()
		missingAtt := uuid.New().String()
		for _, tc := range []struct {
			name   string
			method string
			path   string
		}{
			{"other ext list", http.MethodGet, "/documents/extension/" + otherExt + "/" + docA.ID.String() + "/attachments"},
			{"other ext upload", http.MethodPost, "/documents/extension/" + otherExt + "/" + docA.ID.String() + "/attachments?filename=x.bin"},
			{"other ext get meta", http.MethodGet, "/documents/extension/" + otherExt + "/" + docA.ID.String() + "/attachments/" + attA.ID.String()},
			{"other ext get content", http.MethodGet, "/documents/extension/" + otherExt + "/" + docA.ID.String() + "/attachments/" + attA.ID.String() + "/content"},
			{"other ext delete", http.MethodDelete, "/documents/extension/" + otherExt + "/" + docA.ID.String() + "/attachments/" + attA.ID.String()},

			{"client owner list", http.MethodGet, "/documents/client/marasi-app/" + docA.ID.String() + "/attachments"},
			{"client owner upload", http.MethodPost, "/documents/client/marasi-app/" + docA.ID.String() + "/attachments?filename=x.bin"},
			{"client owner get meta", http.MethodGet, "/documents/client/marasi-app/" + docA.ID.String() + "/attachments/" + attA.ID.String()},
			{"client owner get content", http.MethodGet, "/documents/client/marasi-app/" + docA.ID.String() + "/attachments/" + attA.ID.String() + "/content"},
			{"client owner delete", http.MethodDelete, "/documents/client/marasi-app/" + docA.ID.String() + "/attachments/" + attA.ID.String()},

			// Mismatched (document_id, attachment_id) pair under SAME owner
			{"mismatched doc get meta", http.MethodGet, "/documents/extension/" + extID.String() + "/" + docB.ID.String() + "/attachments/" + attA.ID.String()},
			{"mismatched doc get content", http.MethodGet, "/documents/extension/" + extID.String() + "/" + docB.ID.String() + "/attachments/" + attA.ID.String() + "/content"},
			{"mismatched doc delete", http.MethodDelete, "/documents/extension/" + extID.String() + "/" + docB.ID.String() + "/attachments/" + attA.ID.String()},

			// Missing document and missing attachment
			{"missing doc list", http.MethodGet, "/documents/extension/" + extID.String() + "/" + missingDoc + "/attachments"},
			{"missing doc upload", http.MethodPost, "/documents/extension/" + extID.String() + "/" + missingDoc + "/attachments?filename=x.bin"},
			{"missing doc get meta", http.MethodGet, "/documents/extension/" + extID.String() + "/" + missingDoc + "/attachments/" + attA.ID.String()},
			{"missing doc get content", http.MethodGet, "/documents/extension/" + extID.String() + "/" + missingDoc + "/attachments/" + attA.ID.String() + "/content"},
			{"missing doc delete", http.MethodDelete, "/documents/extension/" + extID.String() + "/" + missingDoc + "/attachments/" + attA.ID.String()},
			{"missing att get meta", http.MethodGet, "/documents/extension/" + extID.String() + "/" + docA.ID.String() + "/attachments/" + missingAtt},
			{"missing att get content", http.MethodGet, "/documents/extension/" + extID.String() + "/" + docA.ID.String() + "/attachments/" + missingAtt + "/content"},
			{"missing att delete", http.MethodDelete, "/documents/extension/" + extID.String() + "/" + docA.ID.String() + "/attachments/" + missingAtt},
		} {
			res := requestControlAPIBytes(server, tc.method, tc.path, []byte("x"), nil)
			if res.Code != http.StatusNotFound || res.Body.String() != "{\"error\":\"not_found\"}\n" {
				t.Errorf("%s: wanted 404 not_found, got %d %s", tc.name, res.Code, res.Body)
			}
		}

		// Confirm attA is still intact on Doc A
		stillThere := requestControlAPI(server, http.MethodGet, "/documents/extension/"+extID.String()+"/"+docA.ID.String()+"/attachments/"+attA.ID.String()+"/content", "")
		if stillThere.Code != http.StatusOK || stillThere.Body.String() != "A-bytes" {
			t.Fatalf("wanted: attachment intact\ngot: %d %q", stillThere.Code, stillThere.Body.String())
		}
		assertNoPendingEvent(t, sub)
	})

	t.Run("should enforce reserved client, validation rules, and 20 MiB attachment cap", func(t *testing.T) {
		server := newDocumentServer(t)
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		createDocRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", `{"kind":"drawing","name":"Limits","body":{}}`)
		var doc domain.Document
		decodeResponse(t, createDocRes, &doc)
		_ = nextDocumentEvent(t, sub)

		basePath := "/documents/client/marasi-app/" + doc.ID.String()
		fakeAtt := uuid.New().String()

		// Reserved client/marasi rejected on writes with 400 reserved_client, allowed on reads (404 not_found)
		for _, tc := range []struct{ name, method, path string }{
			{"upload", http.MethodPost, "/documents/client/marasi/" + doc.ID.String() + "/attachments?filename=a.bin"},
			{"delete", http.MethodDelete, "/documents/client/marasi/" + doc.ID.String() + "/attachments/" + fakeAtt},
		} {
			res := requestControlAPIBytes(server, tc.method, tc.path, []byte("x"), nil)
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"reserved_client\"}\n" {
				t.Errorf("reserved client %s: wanted 400 reserved_client, got %d %s", tc.name, res.Code, res.Body)
			}
		}
		for _, tc := range []struct{ name, path string }{
			{"list", "/documents/client/marasi/" + doc.ID.String() + "/attachments"},
			{"get meta", "/documents/client/marasi/" + doc.ID.String() + "/attachments/" + fakeAtt},
			{"get content", "/documents/client/marasi/" + doc.ID.String() + "/attachments/" + fakeAtt + "/content"},
		} {
			res := requestControlAPI(server, http.MethodGet, tc.path, "")
			if res.Code != http.StatusNotFound || res.Body.String() != "{\"error\":\"not_found\"}\n" {
				t.Errorf("reserved client %s: wanted 404 not_found, got %d %s", tc.name, res.Code, res.Body)
			}
		}

		// Invalid owners, UUIDs, and filenames -> 400 bad_request
		for _, tc := range []struct{ name, method, path string }{
			{"unknown owner_type list", http.MethodGet, "/documents/user/alice/" + doc.ID.String() + "/attachments"},
			{"invalid client upload", http.MethodPost, "/documents/client/BadClient/" + doc.ID.String() + "/attachments?filename=a.bin"},
			{"non-uuid ext get", http.MethodGet, "/documents/extension/nope/" + doc.ID.String() + "/attachments/" + fakeAtt},
			{"non-uuid doc id list", http.MethodGet, "/documents/client/marasi-app/not-a-uuid/attachments"},
			{"non-uuid doc id upload", http.MethodPost, "/documents/client/marasi-app/not-a-uuid/attachments?filename=a.bin"},
			{"non-uuid att id get", http.MethodGet, basePath + "/attachments/not-a-uuid"},
			{"non-uuid att id content", http.MethodGet, basePath + "/attachments/not-a-uuid/content"},
			{"non-uuid att id delete", http.MethodDelete, basePath + "/attachments/not-a-uuid"},
			{"missing filename", http.MethodPost, basePath + "/attachments"},
			{"empty filename", http.MethodPost, basePath + "/attachments?filename="},
			{"whitespace filename", http.MethodPost, basePath + "/attachments?filename=+++"},
			{"control char filename", http.MethodPost, basePath + "/attachments?filename=bad%0aname.png"},
		} {
			res := requestControlAPIBytes(server, tc.method, tc.path, []byte("x"), nil)
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"bad_request\"}\n" {
				t.Errorf("%s: wanted 400 bad_request, got %d %s", tc.name, res.Code, res.Body)
			}
		}

		// Exact 20 MiB upload succeeds
		maxPayload := bytes.Repeat([]byte{'a'}, domain.DefaultDocumentMaxAttachmentBytes)
		exactRes := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=max.bin", maxPayload, map[string]string{"Content-Type": "application/octet-stream"})
		if exactRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for exact 20 MiB attachment\ngot: %d %s", exactRes.Code, exactRes.Body)
		}
		var maxAtt documentAttachmentMetadataJSON
		decodeResponse(t, exactRes, &maxAtt)
		if maxAtt.Size != domain.DefaultDocumentMaxAttachmentBytes {
			t.Fatalf("wanted: size %d\ngot: %d", domain.DefaultDocumentMaxAttachmentBytes, maxAtt.Size)
		}
		_ = nextDocumentEvent(t, sub)

		// 20 MiB + 1 byte fails with 413 attachment_too_large and emits no event
		overPayload := make([]byte, domain.DefaultDocumentMaxAttachmentBytes+1)
		overRes := requestControlAPIBytes(server, http.MethodPost, basePath+"/attachments?filename=too-big.bin", overPayload, nil)
		if overRes.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("wanted: 413\ngot: %d %s", overRes.Code, overRes.Body)
		}
		var refusal controlRefusalBody
		decodeResponse(t, overRes, &refusal)
		if refusal.Error != "attachment_too_large" || refusal.Message == "" {
			t.Fatalf("wanted: attachment_too_large with message\ngot: %+v", refusal)
		}
		assertNoPendingEvent(t, sub)

		// Confirm attachment_count remained 1
		getDocRes := requestControlAPI(server, http.MethodGet, basePath, "")
		var docAfter domain.Document
		decodeResponse(t, getDocRes, &docAfter)
		if docAfter.AttachmentCount != 1 {
			t.Fatalf("wanted: attachment_count 1\ngot: %d", docAfter.AttachmentCount)
		}
	})
}

func TestDocumentAttachmentsWithoutProject(t *testing.T) {
	t.Parallel()

	server := newTestServer(&marasi.Proxy{}, func() {})
	docID := uuid.New().String()
	attID := uuid.New().String()
	basePath := "/documents/client/marasi-app/" + docID
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, basePath + "/attachments"},
		{http.MethodPost, basePath + "/attachments?filename=a.bin"},
		{http.MethodGet, basePath + "/attachments/" + attID},
		{http.MethodGet, basePath + "/attachments/" + attID + "/content"},
		{http.MethodDelete, basePath + "/attachments/" + attID},
	} {
		t.Run("should return 404 not_found for "+tc.method+" "+tc.path+" when no project is open", func(t *testing.T) {
			res := requestControlAPIBytes(server, tc.method, tc.path, []byte("x"), nil)
			assertControlAPIError(t, res, http.StatusNotFound, "not_found")
		})
	}
}

func TestDocumentAttachmentClient(t *testing.T) {
	t.Parallel()

	server := newDocumentServer(t)
	socketPath := startUnixControlServer(t, server)
	client := NewClient(socketPath)
	defer client.Close()

	ctx := context.Background()
	owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
	otherOwner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "other-app"}

	doc, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Client Attachments",
		Body: json.RawMessage(`{"elements":[]}`),
	})
	if err != nil {
		t.Fatalf("CreateDocument: %v", err)
	}

	// Empty list initially
	items, err := client.ListDocumentAttachments(ctx, owner, doc.ID)
	if err != nil {
		t.Fatalf("ListDocumentAttachments: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("wanted: empty list\ngot: %+v", items)
	}

	// Upload with explicit MIME type and Unicode filename
	rawPNG := []byte{0x89, 'P', 'N', 'G', 0x00, 0xfe, 0xff}
	att1, err := client.UploadDocumentAttachment(ctx, owner, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "café shot.png",
		MimeType: "image/png",
		Data:     rawPNG,
	})
	if err != nil {
		t.Fatalf("UploadDocumentAttachment 1: %v", err)
	}
	if att1.ID.Version() != 7 || att1.DocumentID != doc.ID || att1.Filename != "café shot.png" ||
		att1.MimeType != "image/png" || att1.Size != int64(len(rawPNG)) {
		t.Fatalf("\nwanted:\nuuidv7 doc=%s filename=\"café shot.png\" mime=image/png size=%d\ngot:\n%+v", doc.ID, len(rawPNG), att1)
	}

	// Upload with empty MIME type -> defaults to application/octet-stream
	att2, err := client.UploadDocumentAttachment(ctx, owner, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "blob.bin",
		Data:     []byte("binary"),
	})
	if err != nil {
		t.Fatalf("UploadDocumentAttachment 2: %v", err)
	}
	if att2.MimeType != "application/octet-stream" || att2.Size != 6 {
		t.Fatalf("\nwanted:\nmime=application/octet-stream size=6\ngot:\n%+v", att2)
	}

	// List returns both in creation order
	items, err = client.ListDocumentAttachments(ctx, owner, doc.ID)
	if err != nil {
		t.Fatalf("ListDocumentAttachments: %v", err)
	}
	if len(items) != 2 || items[0].ID != att1.ID || items[1].ID != att2.ID {
		t.Fatalf("\nwanted:\n[%s, %s]\ngot:\n%+v", att1.ID, att2.ID, items)
	}

	// Get metadata
	meta, err := client.GetDocumentAttachment(ctx, owner, doc.ID, att1.ID)
	if err != nil {
		t.Fatalf("GetDocumentAttachment: %v", err)
	}
	if meta.ID != att1.ID || meta.Filename != "café shot.png" || meta.Size != int64(len(rawPNG)) {
		t.Fatalf("\nwanted:\nid=%s filename=\"café shot.png\" size=%d\ngot:\n%+v", att1.ID, len(rawPNG), meta)
	}

	// Download content
	downloaded, err := client.DownloadDocumentAttachment(ctx, owner, doc.ID, att1.ID)
	if err != nil {
		t.Fatalf("DownloadDocumentAttachment: %v", err)
	}
	if !bytes.Equal(downloaded.Data, rawPNG) || downloaded.MimeType != "image/png" || downloaded.Filename != "café shot.png" {
		t.Fatalf("\nwanted:\nfilename=\"café shot.png\" mime=image/png data=%x\ngot:\nfilename=%q mime=%q data=%x", rawPNG, downloaded.Filename, downloaded.MimeType, downloaded.Data)
	}

	// Parent document revision stays 1 while AttachmentCount is 2
	afterUpload, err := client.GetDocument(ctx, owner, doc.ID)
	if err != nil {
		t.Fatalf("GetDocument: %v", err)
	}
	if afterUpload.Revision != 1 || afterUpload.AttachmentCount != 2 {
		t.Fatalf("wanted: revision=1 attachment_count=2\ngot: revision=%d attachment_count=%d", afterUpload.Revision, afterUpload.AttachmentCount)
	}

	// Cross-owner errors return 404 DocumentAPIError not_found
	_, err = client.ListDocumentAttachments(ctx, otherOwner, doc.ID)
	var apiErr *DocumentAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" {
		t.Fatalf("wanted: 404 not_found on cross-owner list\ngot: %v", err)
	}
	_, err = client.DownloadDocumentAttachment(ctx, otherOwner, doc.ID, att1.ID)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" {
		t.Fatalf("wanted: 404 not_found on cross-owner download\ngot: %v", err)
	}

	// Reserved client upload returns 400 reserved_client
	_, err = client.UploadDocumentAttachment(ctx, domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: domain.ReservedClient}, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "nope.bin",
		Data:     []byte("x"),
	})
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "reserved_client" {
		t.Fatalf("wanted: 400 reserved_client\ngot: %v", err)
	}

	// Oversized upload returns 413 attachment_too_large
	_, err = client.UploadDocumentAttachment(ctx, owner, doc.ID, domain.DocumentAttachmentCreate{
		Filename: "huge.bin",
		Data:     make([]byte, domain.DefaultDocumentMaxAttachmentBytes+1),
	})
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge || apiErr.Code != "attachment_too_large" || apiErr.Message == "" {
		t.Fatalf("wanted: 413 attachment_too_large with message\ngot: %v", err)
	}

	// Delete attachment
	if err := client.DeleteDocumentAttachment(ctx, owner, doc.ID, att1.ID); err != nil {
		t.Fatalf("DeleteDocumentAttachment: %v", err)
	}
	_, err = client.GetDocumentAttachment(ctx, owner, doc.ID, att1.ID)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" {
		t.Fatalf("wanted: 404 not_found after delete\ngot: %v", err)
	}
}
