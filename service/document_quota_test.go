package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

func newDocumentServerWithYAML(t *testing.T, yaml string) *Server {
	t.Helper()
	configDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(configDir, "marasi_config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("writing marasi_config.yaml: %v", err)
	}
	repo := newTestRepository(t)
	proxy, err := marasi.New(
		marasi.WithConfigDir(configDir),
		marasi.WithDocumentRepository(repo),
	)
	if err != nil {
		t.Fatalf("creating proxy from config: %v", err)
	}
	return newTestServer(proxy, func() {})
}

func assertDocumentRefusal(t *testing.T, res *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if res.Code != wantStatus {
		t.Fatalf("wanted: status %d (%s)\ngot: %d body=%s", wantStatus, wantCode, res.Code, res.Body.String())
	}
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	decodeResponse(t, res, &payload)
	if payload.Error != wantCode {
		t.Fatalf("wanted: error code %q\ngot: %q (message=%q)", wantCode, payload.Error, payload.Message)
	}
	if strings.TrimSpace(payload.Message) == "" {
		t.Fatalf("wanted: non-empty human-readable message for %q\ngot: empty", wantCode)
	}
}

func jsonStringOfBytes(n int) string {
	return `"` + strings.Repeat("a", n-2) + `"`
}

func TestDocumentQuotaControlAPI(t *testing.T) {
	t.Parallel()

	t.Run("should enforce smaller configured max_body_bytes and max_attachment_bytes", func(t *testing.T) {
		server := newDocumentServerWithYAML(t, strings.Join([]string{
			"documents:",
			"  max_body_bytes: 32",
			"  max_attachment_bytes: 16",
			"",
		}, "\n"))
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		// Body of exact 32 bytes succeeds even though the outer JSON request exceeds 32 bytes
		createOK := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app",
			fmt.Sprintf(`{"kind":"drawing","name":"A fairly long name that pushes envelope past 32 bytes","body":%s,"data_version":1}`, jsonStringOfBytes(32)))
		if createOK.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for exact max_body_bytes\ngot: %d %s", createOK.Code, createOK.Body)
		}
		var doc domain.Document
		decodeResponse(t, createOK, &doc)
		if doc.BodySize != 32 {
			t.Fatalf("wanted: body_size 32\ngot: %d", doc.BodySize)
		}
		_ = nextDocumentEvent(t, sub)

		// Body of 33 bytes -> 413 document_too_large with human-readable message and no SSE event
		createTooBig := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app",
			fmt.Sprintf(`{"kind":"drawing","name":"Too Big","body":%s}`, jsonStringOfBytes(33)))
		assertDocumentRefusal(t, createTooBig, http.StatusRequestEntityTooLarge, "document_too_large")
		assertNoPendingEvent(t, sub)

		// Update with body of 33 bytes -> 413 document_too_large
		docPath := "/documents/client/marasi-app/" + doc.ID.String()
		updateTooBig := requestControlAPI(server, http.MethodPut, docPath,
			fmt.Sprintf(`{"body":%s}`, jsonStringOfBytes(33)))
		assertDocumentRefusal(t, updateTooBig, http.StatusRequestEntityTooLarge, "document_too_large")
		assertNoPendingEvent(t, sub)

		// Attachment of exact 16 bytes -> 200 OK
		attOK := requestControlAPIBytes(server, http.MethodPost, docPath+"/attachments?filename=ok.bin", bytes.Repeat([]byte("x"), 16), nil)
		if attOK.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for exact max_attachment_bytes\ngot: %d %s", attOK.Code, attOK.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// Attachment of 17 bytes -> 413 attachment_too_large with human-readable message and no SSE event
		attTooBig := requestControlAPIBytes(server, http.MethodPost, docPath+"/attachments?filename=big.bin", bytes.Repeat([]byte("x"), 17), nil)
		assertDocumentRefusal(t, attTooBig, http.StatusRequestEntityTooLarge, "attachment_too_large")
		assertNoPendingEvent(t, sub)
	})

	t.Run("should allow payloads above default limits when machine config raises max_body_bytes and max_attachment_bytes", func(t *testing.T) {
		const (
			raisedBodyLimit       = 6 << 20  // > 5 MiB default
			raisedAttachmentLimit = 21 << 20 // > 20 MiB default
		)
		server := newDocumentServerWithYAML(t, fmt.Sprintf(
			"documents:\n  max_body_bytes: %d\n  max_attachment_bytes: %d\n",
			raisedBodyLimit, raisedAttachmentLimit,
		))

		// Create with a 5 MiB + 1024 byte body (exceeds 5 MiB default, within 6 MiB config)
		largeBodySize := (5 << 20) + 1024
		createRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app",
			fmt.Sprintf(`{"kind":"drawing","name":"Large Canvas","body":%s}`, jsonStringOfBytes(largeBodySize)))
		if createRes.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for body above default but within raised limit\ngot: %d %s", createRes.Code, createRes.Body)
		}
		var doc domain.Document
		decodeResponse(t, createRes, &doc)
		if doc.BodySize != int64(largeBodySize) {
			t.Fatalf("wanted: body_size %d\ngot: %d", largeBodySize, doc.BodySize)
		}

		// Update with exact 6 MiB body (envelope exceeds 6 MiB, body is exactly 6 MiB)
		docPath := "/documents/client/marasi-app/" + doc.ID.String()
		updateExact := requestControlAPI(server, http.MethodPut, docPath,
			fmt.Sprintf(`{"name":"Exact Max","body":%s,"data_version":2}`, jsonStringOfBytes(raisedBodyLimit)))
		if updateExact.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for exact raised max_body_bytes\ngot: %d %s", updateExact.Code, updateExact.Body)
		}

		// Update with 6 MiB + 1 byte -> 413 document_too_large
		updateOver := requestControlAPI(server, http.MethodPut, docPath,
			fmt.Sprintf(`{"body":%s}`, jsonStringOfBytes(raisedBodyLimit+1)))
		assertDocumentRefusal(t, updateOver, http.StatusRequestEntityTooLarge, "document_too_large")

		// Upload attachment of 20 MiB + 1024 bytes (exceeds 20 MiB default, within 21 MiB config)
		largeAttSize := (20 << 20) + 1024
		attOK := requestControlAPIBytes(server, http.MethodPost, docPath+"/attachments?filename=big.png", make([]byte, largeAttSize), map[string]string{
			"Content-Type": "image/png",
		})
		if attOK.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for attachment above default but within raised limit\ngot: %d %s", attOK.Code, attOK.Body)
		}

		// Upload attachment of 21 MiB + 1 byte -> 413 attachment_too_large
		attOver := requestControlAPIBytes(server, http.MethodPost, docPath+"/attachments?filename=too-big.png", make([]byte, raisedAttachmentLimit+1), nil)
		assertDocumentRefusal(t, attOver, http.StatusRequestEntityTooLarge, "attachment_too_large")
	})

	t.Run("should enforce extension_quota_bytes across bodies and attachments with update-delta and delete reclamation", func(t *testing.T) {
		server := newDocumentServerWithYAML(t, strings.Join([]string{
			"documents:",
			"  max_body_bytes: 100",
			"  max_attachment_bytes: 100",
			"  extension_quota_bytes: 100",
			"  extension_max_count: 10",
			"",
		}, "\n"))
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		extA := "/documents/extension/" + uuid.Must(uuid.NewV7()).String()
		extB := "/documents/extension/" + uuid.Must(uuid.NewV7()).String()

		// Create 60-byte doc (60/100)
		res1 := requestControlAPI(server, http.MethodPost, extA, fmt.Sprintf(`{"kind":"note","name":"Doc 1","body":%s}`, jsonStringOfBytes(60)))
		if res1.Code != http.StatusOK {
			t.Fatalf("creating doc1: %d %s", res1.Code, res1.Body)
		}
		var doc1 domain.Document
		decodeResponse(t, res1, &doc1)
		_ = nextDocumentEvent(t, sub)

		// 41-byte attachment exceeds remaining 40 bytes -> 413 quota_exceeded, no event
		attOver := requestControlAPIBytes(server, http.MethodPost, extA+"/"+doc1.ID.String()+"/attachments?filename=over.bin", bytes.Repeat([]byte("a"), 41), nil)
		assertDocumentRefusal(t, attOver, http.StatusRequestEntityTooLarge, "quota_exceeded")
		assertNoPendingEvent(t, sub)

		// 40-byte attachment fits exactly (100/100)
		attFit := requestControlAPIBytes(server, http.MethodPost, extA+"/"+doc1.ID.String()+"/attachments?filename=fit.bin", bytes.Repeat([]byte("a"), 40), nil)
		if attFit.Code != http.StatusOK {
			t.Fatalf("creating exact-quota attachment: %d %s", attFit.Code, attFit.Body)
		}
		var att domain.DocumentAttachmentMetadata
		decodeResponse(t, attFit, &att)
		_ = nextDocumentEvent(t, sub)

		// Update doc1 body 60 -> 60 bytes at exact quota succeeds via delta (100 - 60 + 60 = 100)
		updSame := requestControlAPI(server, http.MethodPut, extA+"/"+doc1.ID.String(), fmt.Sprintf(`{"body":%s}`, jsonStringOfBytes(60)))
		if updSame.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for same-size update at quota\ngot: %d %s", updSame.Code, updSame.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// Update doc1 body 60 -> 61 bytes exceeds quota (100 - 60 + 61 = 101) -> 413 quota_exceeded
		updOver := requestControlAPI(server, http.MethodPut, extA+"/"+doc1.ID.String(), fmt.Sprintf(`{"body":%s}`, jsonStringOfBytes(61)))
		assertDocumentRefusal(t, updOver, http.StatusRequestEntityTooLarge, "quota_exceeded")
		assertNoPendingEvent(t, sub)

		// Other extension owner has its own independent 100-byte quota
		resB := requestControlAPI(server, http.MethodPost, extB, fmt.Sprintf(`{"kind":"note","name":"Ext B","body":%s}`, jsonStringOfBytes(100)))
		if resB.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for independent extension owner\ngot: %d %s", resB.Code, resB.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// Delete attachment -> immediately frees 40 bytes (60/100)
		delAtt := requestControlAPI(server, http.MethodDelete, extA+"/"+doc1.ID.String()+"/attachments/"+att.ID.String(), "")
		if delAtt.Code != http.StatusOK {
			t.Fatalf("deleting attachment: %d %s", delAtt.Code, delAtt.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// Create 40-byte doc in freed space -> 200 OK (100/100)
		res2 := requestControlAPI(server, http.MethodPost, extA, fmt.Sprintf(`{"kind":"note","name":"Doc 2","body":%s}`, jsonStringOfBytes(40)))
		if res2.Code != http.StatusOK {
			t.Fatalf("wanted: 200 after attachment delete freed quota\ngot: %d %s", res2.Code, res2.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// Delete doc1 -> frees 60 bytes -> create 60-byte doc succeeds
		delDoc := requestControlAPI(server, http.MethodDelete, extA+"/"+doc1.ID.String(), "")
		if delDoc.Code != http.StatusOK {
			t.Fatalf("deleting doc1: %d %s", delDoc.Code, delDoc.Body)
		}
		_ = nextDocumentEvent(t, sub)

		res3 := requestControlAPI(server, http.MethodPost, extA, fmt.Sprintf(`{"kind":"note","name":"Doc 3","body":%s}`, jsonStringOfBytes(60)))
		if res3.Code != http.StatusOK {
			t.Fatalf("wanted: 200 after document delete freed quota\ngot: %d %s", res3.Code, res3.Body)
		}
	})

	t.Run("should enforce extension_max_count and reclaim count on delete without capping clients", func(t *testing.T) {
		server := newDocumentServerWithYAML(t, strings.Join([]string{
			"documents:",
			"  extension_quota_bytes: 1048576",
			"  extension_max_count: 2",
			"",
		}, "\n"))
		sub := server.events.subscribe()
		defer server.events.unsubscribe(sub)

		extPath := "/documents/extension/" + uuid.Must(uuid.NewV7()).String()

		r1 := requestControlAPI(server, http.MethodPost, extPath, `{"kind":"note","name":"1","body":{}}`)
		if r1.Code != http.StatusOK {
			t.Fatalf("creating doc1: %d %s", r1.Code, r1.Body)
		}
		var doc1 domain.Document
		decodeResponse(t, r1, &doc1)
		_ = nextDocumentEvent(t, sub)

		r2 := requestControlAPI(server, http.MethodPost, extPath, `{"kind":"note","name":"2","body":{}}`)
		if r2.Code != http.StatusOK {
			t.Fatalf("creating doc2: %d %s", r2.Code, r2.Body)
		}
		_ = nextDocumentEvent(t, sub)

		// 3rd doc rejected with 413 quota_exceeded
		r3 := requestControlAPI(server, http.MethodPost, extPath, `{"kind":"note","name":"3","body":{}}`)
		assertDocumentRefusal(t, r3, http.StatusRequestEntityTooLarge, "quota_exceeded")
		assertNoPendingEvent(t, sub)

		// Client owner is not bounded by extension_max_count
		for i := range 3 {
			rc := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app", fmt.Sprintf(`{"kind":"note","name":"C%d","body":{}}`, i))
			if rc.Code != http.StatusOK {
				t.Fatalf("creating client doc %d: %d %s", i, rc.Code, rc.Body)
			}
			_ = nextDocumentEvent(t, sub)
		}

		// Delete doc1 -> 3rd extension doc now succeeds
		del := requestControlAPI(server, http.MethodDelete, extPath+"/"+doc1.ID.String(), "")
		if del.Code != http.StatusOK {
			t.Fatalf("deleting doc1: %d %s", del.Code, del.Body)
		}
		_ = nextDocumentEvent(t, sub)

		r3After := requestControlAPI(server, http.MethodPost, extPath, `{"kind":"note","name":"3-ok","body":{}}`)
		if r3After.Code != http.StatusOK {
			t.Fatalf("wanted: 200 after deleting doc freed count\ngot: %d %s", r3After.Code, r3After.Body)
		}
	})

	t.Run("should leave client owners uncapped by default and enforce client_quota_bytes when configured", func(t *testing.T) {
		// Uncapped by default even when extension_quota_bytes is tiny
		uncappedServer := newDocumentServerWithYAML(t, "documents:\n  extension_quota_bytes: 10\n")
		for i := range 3 {
			res := requestControlAPI(uncappedServer, http.MethodPost, "/documents/client/marasi-app",
				fmt.Sprintf(`{"kind":"drawing","name":"D%d","body":%s}`, i, jsonStringOfBytes(50)))
			if res.Code != http.StatusOK {
				t.Fatalf("wanted: 200 for uncapped client doc %d\ngot: %d %s", i, res.Code, res.Body)
			}
		}

		// Enforced when client_quota_bytes > 0
		cappedServer := newDocumentServerWithYAML(t, strings.Join([]string{
			"documents:",
			"  max_body_bytes: 100",
			"  max_attachment_bytes: 100",
			"  client_quota_bytes: 80",
			"",
		}, "\n"))

		r1 := requestControlAPI(cappedServer, http.MethodPost, "/documents/client/app-a",
			fmt.Sprintf(`{"kind":"drawing","name":"A1","body":%s}`, jsonStringOfBytes(50)))
		if r1.Code != http.StatusOK {
			t.Fatalf("creating app-a doc: %d %s", r1.Code, r1.Body)
		}
		var docA domain.Document
		decodeResponse(t, r1, &docA)

		// 31-byte attachment exceeds remaining 30 bytes -> 413 quota_exceeded
		attOver := requestControlAPIBytes(cappedServer, http.MethodPost, "/documents/client/app-a/"+docA.ID.String()+"/attachments?filename=over.bin", bytes.Repeat([]byte("a"), 31), nil)
		assertDocumentRefusal(t, attOver, http.StatusRequestEntityTooLarge, "quota_exceeded")

		// 30-byte attachment fits (80/80)
		attFit := requestControlAPIBytes(cappedServer, http.MethodPost, "/documents/client/app-a/"+docA.ID.String()+"/attachments?filename=fit.bin", bytes.Repeat([]byte("a"), 30), nil)
		if attFit.Code != http.StatusOK {
			t.Fatalf("creating app-a exact-quota attachment: %d %s", attFit.Code, attFit.Body)
		}

		// Different client owner has its own independent 80-byte quota
		rB := requestControlAPI(cappedServer, http.MethodPost, "/documents/client/app-b",
			fmt.Sprintf(`{"kind":"drawing","name":"B1","body":%s}`, jsonStringOfBytes(80)))
		if rB.Code != http.StatusOK {
			t.Fatalf("wanted: 200 for independent client owner app-b\ngot: %d %s", rB.Code, rB.Body)
		}
	})

	t.Run("should surface 413 document_too_large, attachment_too_large, and quota_exceeded through service.Client", func(t *testing.T) {
		server := newDocumentServerWithYAML(t, strings.Join([]string{
			"documents:",
			"  max_body_bytes: 32",
			"  max_attachment_bytes: 16",
			"  extension_quota_bytes: 32",
			"  extension_max_count: 5",
			"",
		}, "\n"))
		socketPath := startUnixControlServer(t, server)
		client := NewClient(socketPath)
		defer client.Close()

		ctx := context.Background()
		extOwner := domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: uuid.Must(uuid.NewV7()).String()}

		// document_too_large
		_, err := client.CreateDocument(ctx, extOwner, domain.DocumentCreate{
			Kind: "note",
			Name: "Too Big",
			Body: json.RawMessage(jsonStringOfBytes(33)),
		})
		var apiErr *DocumentAPIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge || apiErr.Code != "document_too_large" || apiErr.Message == "" {
			t.Fatalf("wanted: 413 document_too_large\ngot: %v", err)
		}

		// Create 20-byte doc -> OK
		doc, err := client.CreateDocument(ctx, extOwner, domain.DocumentCreate{
			Kind: "note",
			Name: "Fits",
			Body: json.RawMessage(jsonStringOfBytes(20)),
		})
		if err != nil {
			t.Fatalf("creating doc: %v", err)
		}

		// attachment_too_large (17 > 16)
		_, err = client.UploadDocumentAttachment(ctx, extOwner, doc.ID, domain.DocumentAttachmentCreate{
			Filename: "big.bin",
			Data:     bytes.Repeat([]byte("z"), 17),
		})
		apiErr = nil
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge || apiErr.Code != "attachment_too_large" || apiErr.Message == "" {
			t.Fatalf("wanted: 413 attachment_too_large\ngot: %v", err)
		}

		// quota_exceeded (20 + 13 = 33 > 32, while 13 <= 16)
		_, err = client.UploadDocumentAttachment(ctx, extOwner, doc.ID, domain.DocumentAttachmentCreate{
			Filename: "over-quota.bin",
			Data:     bytes.Repeat([]byte("z"), 13),
		})
		apiErr = nil
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge || apiErr.Code != "quota_exceeded" || apiErr.Message == "" {
			t.Fatalf("wanted: 413 quota_exceeded\ngot: %v", err)
		}
	})
}
