package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testDocumentID      = "01938032-1b17-7243-b035-e6a9f4645904"
	testDocumentID2     = "01938032-1b17-7243-b035-e6a9f4645905"
	testExtensionID     = "0193802f-f0e7-73d9-a764-06d21e367809"
	testAttachmentID    = "01938032-1b17-7243-b035-e6a9f4645999"
	testDocumentJSON    = `{"id":"` + testDocumentID + `","owner_type":"client","owner_id":"marasi-app","kind":"drawing","name":"Auth Flow","revision":1,"data_version":1,"body_size":15,"attachment_count":0,"created_at":"2026-12-27T10:00:00Z","updated_at":"2026-12-27T10:00:00Z","body":{"elements":[]}}`
	testDocumentMeta    = `{"id":"` + testDocumentID + `","owner_type":"client","owner_id":"marasi-app","kind":"drawing","name":"Auth Flow","revision":1,"data_version":1,"body_size":15,"attachment_count":0,"created_at":"2026-12-27T10:00:00Z","updated_at":"2026-12-27T10:00:00Z"}`
	testDocumentJSONRev = `{"id":"` + testDocumentID + `","owner_type":"client","owner_id":"marasi-app","kind":"drawing","name":"Auth Flow v2","revision":2,"data_version":3,"body_size":17,"attachment_count":1,"created_at":"2026-12-27T10:00:00Z","updated_at":"2026-12-27T10:05:00Z","body":{"elements":[1]}}`
)

func TestDocumentCreateGetDeleteCommands(t *testing.T) {
	t.Parallel()

	bodyFile := filepath.Join(t.TempDir(), "body.json")
	if err := os.WriteFile(bodyFile, []byte("{\"elements\": []}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCannedCommandCases(t, buildMarasi(t), []cannedCommandCase{
		{
			name:     "create inline body",
			args:     []string{"document", "create", "client", "marasi-app", "--kind", "drawing", "--name", "Auth Flow", `{"elements": []}`},
			status:   http.StatusOK,
			response: testDocumentJSON,
			method:   http.MethodPost,
			path:     "/documents/client/marasi-app",
			body:     `{"kind":"drawing","name":"Auth Flow","body":{"elements":[]}}`,
			stderr:   "document " + testDocumentID + " created (revision 1)\n",
		},
		{
			name:     "create from file with data-version",
			args:     []string{"document", "create", "extension", testExtensionID, "--kind", "recipe", "--name", "Decode", "--data-version", "2", "--file", bodyFile},
			status:   http.StatusOK,
			response: testDocumentJSON,
			method:   http.MethodPost,
			path:     "/documents/extension/" + testExtensionID,
			body:     `{"kind":"recipe","name":"Decode","body":{"elements":[]},"data_version":2}`,
			stderr:   "document " + testDocumentID + " created (revision 1)\n",
		},
		{
			name:     "create from stdin",
			args:     []string{"document", "create", "client", "marasi-app", "--kind", "drawing", "--name", "Auth Flow"},
			stdin:    "{\"elements\": []}\n",
			status:   http.StatusOK,
			response: testDocumentJSON,
			method:   http.MethodPost,
			path:     "/documents/client/marasi-app",
			body:     `{"kind":"drawing","name":"Auth Flow","body":{"elements":[]}}`,
			stderr:   "document " + testDocumentID + " created (revision 1)\n",
		},
		{
			name:     "get document",
			args:     []string{"document", "get", "client", "marasi-app", testDocumentID},
			status:   http.StatusOK,
			response: testDocumentJSON,
			method:   http.MethodGet,
			path:     "/documents/client/marasi-app/" + testDocumentID,
			stdout: "id: " + testDocumentID + "\n" +
				"owner: client/marasi-app\n" +
				"kind: drawing\n" +
				"name: Auth Flow\n" +
				"revision: 1\n" +
				"data_version: 1\n" +
				"body_size: 15\n" +
				"attachments: 0\n" +
				"created_at: 2026-12-27T10:00:00Z\n" +
				"updated_at: 2026-12-27T10:00:00Z\n" +
				"body: {\"elements\":[]}\n",
		},
		{
			name:     "delete document",
			args:     []string{"document", "delete", "client", "marasi-app", testDocumentID},
			status:   http.StatusOK,
			response: `{"id":"` + testDocumentID + `"}`,
			method:   http.MethodDelete,
			path:     "/documents/client/marasi-app/" + testDocumentID,
			stderr:   "document " + testDocumentID + " deleted\n",
		},
	})
}

func TestDocumentListAndBatchGetCommands(t *testing.T) {
	t.Parallel()

	headerMeta := "ID                                    KIND     NAME       REV  VER  BODY SIZE  ATTACHMENTS  UPDATED AT\n"
	rowMeta := testDocumentID + "  drawing  Auth Flow  1    1    15         0            2026-12-27T10:00:00Z\n"
	headerBody := "ID                                    KIND     NAME       REV  VER  BODY SIZE  ATTACHMENTS  UPDATED AT            BODY\n"
	rowBody := testDocumentID + "  drawing  Auth Flow  1    1    15         0            2026-12-27T10:00:00Z  {\"elements\":[]}\n"

	runCannedCommandCases(t, buildMarasi(t), []cannedCommandCase{
		{
			name:     "list metadata with filters and cursor",
			args:     []string{"document", "list", "client", "marasi-app", "--kind", "drawing", "--limit", "10", "--cursor", "opaque_tok"},
			status:   http.StatusOK,
			response: `{"items":[` + testDocumentMeta + `],"next_cursor":"next_tok"}`,
			method:   http.MethodGet,
			path:     "/documents/client/marasi-app",
			query:    "cursor=opaque_tok&kind=drawing&limit=10",
			stdout:   headerMeta + rowMeta + headerMeta,
			stderr:   "next_cursor=next_tok\n",
		},
		{
			name:     "list include-body",
			args:     []string{"document", "list", "client", "marasi-app", "--include-body", "--limit", "5"},
			status:   http.StatusOK,
			response: `{"items":[` + testDocumentJSON + `],"next_cursor":null}`,
			method:   http.MethodGet,
			path:     "/documents/client/marasi-app",
			query:    "include_body=true&limit=5",
			stdout:   headerBody + rowBody + headerBody,
		},
		{
			name:     "list empty prints nothing",
			args:     []string{"document", "list", "client", "marasi-app"},
			status:   http.StatusOK,
			response: `{"items":[],"next_cursor":null}`,
			method:   http.MethodGet,
			path:     "/documents/client/marasi-app",
		},
		{
			name:     "batch-get documents",
			args:     []string{"document", "batch-get", "client", "marasi-app", testDocumentID, testDocumentID2},
			status:   http.StatusOK,
			response: `{"items":[` + testDocumentJSON + `]}`,
			method:   http.MethodPost,
			path:     "/documents/client/marasi-app/batch-get",
			body:     `{"ids":["` + testDocumentID + `","` + testDocumentID2 + `"]}`,
			stdout:   headerBody + rowBody + headerBody,
		},
	})
}

func TestDocumentUpdateAndRenameCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	bodyFile := filepath.Join(t.TempDir(), "update.json")
	if err := os.WriteFile(bodyFile, []byte("{\"elements\": [1]}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCannedCommandCases(t, binary, []cannedCommandCase{
		{
			name:     "update body only preserves name and data_version",
			args:     []string{"document", "update", "client", "marasi-app", testDocumentID, `{"elements": [1]}`},
			status:   http.StatusOK,
			response: testDocumentJSONRev,
			method:   http.MethodPut,
			path:     "/documents/client/marasi-app/" + testDocumentID,
			body:     `{"body":{"elements":[1]}}`,
			stderr:   "document " + testDocumentID + " updated (revision 2)\n",
		},
		{
			name:     "update from file with name and data-version",
			args:     []string{"document", "update", "client", "marasi-app", testDocumentID, "--name", "Auth Flow v2", "--data-version", "3", "--file", bodyFile},
			status:   http.StatusOK,
			response: testDocumentJSONRev,
			method:   http.MethodPut,
			path:     "/documents/client/marasi-app/" + testDocumentID,
			body:     `{"name":"Auth Flow v2","body":{"elements":[1]},"data_version":3}`,
			stderr:   "document " + testDocumentID + " updated (revision 2)\n",
		},
		{
			name:     "update from stdin",
			args:     []string{"document", "update", "client", "marasi-app", testDocumentID},
			stdin:    "{\"elements\": [1]}\n",
			status:   http.StatusOK,
			response: testDocumentJSONRev,
			method:   http.MethodPut,
			path:     "/documents/client/marasi-app/" + testDocumentID,
			body:     `{"body":{"elements":[1]}}`,
			stderr:   "document " + testDocumentID + " updated (revision 2)\n",
		},
		{
			name:     "rename without if-match",
			args:     []string{"document", "rename", "client", "marasi-app", testDocumentID, "--name", "Auth Flow v2"},
			status:   http.StatusOK,
			response: `{"id":"` + testDocumentID + `","owner_type":"client","owner_id":"marasi-app","kind":"drawing","name":"Auth Flow v2","revision":2,"data_version":1,"body_size":15,"attachment_count":0,"created_at":"2026-12-27T10:00:00Z","updated_at":"2026-12-27T10:05:00Z"}`,
			method:   http.MethodPost,
			path:     "/documents/client/marasi-app/" + testDocumentID + "/rename",
			body:     `{"name":"Auth Flow v2"}`,
			stderr:   "document " + testDocumentID + " renamed (revision 2)\n",
		},
	})

	t.Run("should send If-Match header on update and surface 412 revision_conflict", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, testDocumentJSONRev)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"document", "update", "client", "marasi-app", testDocumentID, "--if-match", "1", `{"elements":[1]}`)
		if err != nil {
			t.Fatal(err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPut || got.Path != "/documents/client/marasi-app/"+testDocumentID || got.Header.Get("If-Match") != `"1"` {
			t.Fatalf("\nwanted:\nPUT /documents/client/marasi-app/%s If-Match=\"1\"\ngot:\n%s %s If-Match=%q", testDocumentID, got.Method, got.Path, got.Header.Get("If-Match"))
		}
		if stdout != "" || stderr != "document "+testDocumentID+" updated (revision 2)\n" {
			t.Fatalf("\nwanted:\nstdout=\"\" stderr=%q\ngot:\nstdout=%q stderr=%q", "document "+testDocumentID+" updated (revision 2)\n", stdout, stderr)
		}

		configDir = serviceConfigDir(t)
		conflictBody := `{"error":"revision_conflict","message":"document revision conflict: current revision is 2","revision":2}`
		sent = startCannedControlAPI(t, configDir, "conflict", http.StatusPreconditionFailed, conflictBody)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "conflict",
			"document", "update", "client", "marasi-app", testDocumentID, "--if-match", `"1"`, `{"elements":[1]}`)
		if err == nil || stdout != "" || !strings.Contains(stderr, "revision_conflict") || !strings.Contains(stderr, "current revision is 2") {
			t.Fatalf("\nwanted:\nerror with revision_conflict and current revision is 2\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
		if got := sent.snapshot(); got.Header.Get("If-Match") != `"1"` {
			t.Fatalf("\nwanted:\nIf-Match=\"1\"\ngot:\n%q", got.Header.Get("If-Match"))
		}
	})

	t.Run("should send If-Match header on rename", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, testDocumentMeta)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"document", "rename", "client", "marasi-app", testDocumentID, "--name", "Renamed", "--if-match", "2")
		if err != nil {
			t.Fatal(err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPost || got.Path != "/documents/client/marasi-app/"+testDocumentID+"/rename" || got.Header.Get("If-Match") != `"2"` || got.Body != `{"name":"Renamed"}` {
			t.Fatalf("\nwanted:\nPOST /documents/client/marasi-app/%s/rename If-Match=\"2\" body=%q\ngot:\n%s %s If-Match=%q body=%q", testDocumentID, `{"name":"Renamed"}`, got.Method, got.Path, got.Header.Get("If-Match"), got.Body)
		}
		if stderr != "document "+testDocumentID+" renamed (revision 1)\n" {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", "document "+testDocumentID+" renamed (revision 1)\n", stderr)
		}
	})
}

func TestDocumentUsageErrors(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	tooManyIDs := []string{"document", "batch-get", "client", "marasi-app"}
	for range 51 {
		tooManyIDs = append(tooManyIDs, testDocumentID)
	}

	assertUsageErrorsBeforeRequest(t, binary, []usageCase{
		{args: []string{"document", "list", "bogus", "marasi-app"}, want: "invalid owner type"},
		{args: []string{"document", "list", "client", "marasi-app", "--limit", "501"}, want: "invalid limit"},
		{args: []string{"document", "list", "client", "marasi-app", "--include-body", "--limit", "101"}, want: "invalid limit"},
		{args: []string{"document", "get", "client", "marasi-app", "not-a-uuid"}, want: "invalid uuid"},
		{args: []string{"document", "create", "client", "marasi-app", "--kind", "drawing", "--name", "Auth", "not json"}, want: "not valid JSON"},
		{args: []string{"document", "create", "client", "marasi-app", "--kind", "drawing", "--name", "Auth", "--data-version", "0", `{}`}, want: "data-version must be at least 1"},
		{args: []string{"document", "create", "client", "marasi-app", "--kind", "drawing", "--name", "Auth"}, want: "document create requires exactly one of text, --file, or piped stdin"},
		{args: []string{"document", "create", "client", "marasi-app", "--kind", "drawing", "--name", "Auth", `{}`}, stdin: `{}`, want: "document create requires exactly one of text, --file, or piped stdin"},
		{args: []string{"document", "update", "client", "marasi-app", testDocumentID, "--if-match", "", `{}`}, want: "invalid --if-match"},
		{args: []string{"document", "update", "client", "marasi-app", testDocumentID, "--if-match", "   ", `{}`}, want: "invalid --if-match"},
		{args: []string{"document", "update", "client", "marasi-app", testDocumentID, "--if-match", "abc", `{}`}, want: "invalid --if-match"},
		{args: []string{"document", "update", "client", "marasi-app", testDocumentID, "--if-match", "0", `{}`}, want: "invalid --if-match"},
		{args: []string{"document", "update", "client", "marasi-app", testDocumentID, "--data-version", "0", `{}`}, want: "data-version must be at least 1"},
		{args: []string{"document", "update", "client", "marasi-app", testDocumentID}, want: "document update requires exactly one of text, --file, or piped stdin"},
		{args: []string{"document", "rename", "client", "marasi-app", testDocumentID, "--name", "New", "--if-match", ""}, want: "invalid --if-match"},
		{args: []string{"document", "rename", "client", "marasi-app", testDocumentID, "--name", "New", "--if-match", "   "}, want: "invalid --if-match"},
		{args: []string{"document", "rename", "client", "marasi-app", testDocumentID, "--name", "New", "--if-match", "bad"}, want: "invalid --if-match"},
		{args: []string{"document", "batch-get", "client", "marasi-app", "not-a-uuid"}, want: "invalid uuid"},
		{args: tooManyIDs, want: "at most 50 UUIDs"},
	})
}

func TestDocumentAttachmentCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	attMeta := `{"id":"` + testAttachmentID + `","document_id":"` + testDocumentID + `","filename":"shot 1.png","mime_type":"image/png","size":9,"created_at":"2026-12-27T10:10:00Z"}` + "\n"
	attHeader := "ID                                    FILENAME    MIME TYPE  SIZE  CREATED AT\n"
	attRow := testAttachmentID + "  shot 1.png  image/png  9     2026-12-27T10:10:00Z\n"

	runCannedCommandCases(t, binary, []cannedCommandCase{
		{
			name:     "attachment list",
			args:     []string{"document", "attachment", "list", "client", "marasi-app", testDocumentID},
			status:   http.StatusOK,
			response: `{"items":[` + strings.TrimSpace(attMeta) + `]}`,
			method:   http.MethodGet,
			path:     "/documents/client/marasi-app/" + testDocumentID + "/attachments",
			stdout:   attHeader + attRow + attHeader,
		},
		{
			name:     "attachment get",
			args:     []string{"document", "attachment", "get", "client", "marasi-app", testDocumentID, testAttachmentID},
			status:   http.StatusOK,
			response: attMeta,
			method:   http.MethodGet,
			path:     "/documents/client/marasi-app/" + testDocumentID + "/attachments/" + testAttachmentID,
			stdout: "id: " + testAttachmentID + "\n" +
				"document_id: " + testDocumentID + "\n" +
				"filename: shot 1.png\n" +
				"mime_type: image/png\n" +
				"size: 9\n" +
				"created_at: 2026-12-27T10:10:00Z\n",
		},
		{
			name:     "attachment delete",
			args:     []string{"document", "attachment", "delete", "client", "marasi-app", testDocumentID, testAttachmentID},
			status:   http.StatusOK,
			response: `{"id":"` + testAttachmentID + `","document_id":"` + testDocumentID + `"}`,
			method:   http.MethodDelete,
			path:     "/documents/client/marasi-app/" + testDocumentID + "/attachments/" + testAttachmentID,
			stderr:   "document attachment " + testAttachmentID + " deleted\n",
		},
	})

	t.Run("should stream raw bytes on attachment add with defaults and overrides", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		filePath := filepath.Join(t.TempDir(), "shot 1.png")
		if err := os.WriteFile(filePath, []byte("PNG bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, attMeta)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"document", "attachment", "add", "client", "marasi-app", testDocumentID, "--file", filePath)
		if err != nil {
			t.Fatal(err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPost ||
			got.Path != "/documents/client/marasi-app/"+testDocumentID+"/attachments" ||
			got.RawQuery != "filename=shot+1.png" ||
			got.ContentType != "image/png" ||
			got.Body != "PNG bytes" {
			t.Fatalf("\nwanted:\nPOST /documents/client/marasi-app/%s/attachments?filename=shot+1.png Content-Type=image/png body=%q\ngot:\n%s %s?%s Content-Type=%q body=%q", testDocumentID, "PNG bytes", got.Method, got.Path, got.RawQuery, got.ContentType, got.Body)
		}
		if stdout != "" || stderr != "document attachment "+testAttachmentID+" added\n" {
			t.Fatalf("\nwanted:\nstdout=\"\" stderr=%q\ngot:\nstdout=%q stderr=%q", "document attachment "+testAttachmentID+" added\n", stdout, stderr)
		}

		// With extensionless --file and --filename screenshot.png, infer MIME type from --filename first
		configDir = serviceConfigDir(t)
		blobPath := filepath.Join(t.TempDir(), "blob")
		if err := os.WriteFile(blobPath, []byte("PNG blob"), 0o600); err != nil {
			t.Fatal(err)
		}
		sent = startCannedControlAPI(t, configDir, "infer", http.StatusOK, attMeta)
		_, _, err = runMarasi(binary, "--config-dir", configDir, "--instance", "infer",
			"document", "attachment", "add", "client", "marasi-app", testDocumentID,
			"--file", blobPath, "--filename", "screenshot.png")
		if err != nil {
			t.Fatal(err)
		}
		got = sent.snapshot()
		if got.RawQuery != "filename=screenshot.png" || got.ContentType != "image/png" {
			t.Fatalf("\nwanted:\nfilename=screenshot.png Content-Type=image/png\ngot:\n%s Content-Type=%q", got.RawQuery, got.ContentType)
		}

		// With --filename lacking an extension, fall back to --file extension
		configDir = serviceConfigDir(t)
		sent = startCannedControlAPI(t, configDir, "fallback-file", http.StatusOK, attMeta)
		_, _, err = runMarasi(binary, "--config-dir", configDir, "--instance", "fallback-file",
			"document", "attachment", "add", "client", "marasi-app", testDocumentID,
			"--file", filePath, "--filename", "renamed")
		if err != nil {
			t.Fatal(err)
		}
		got = sent.snapshot()
		if got.RawQuery != "filename=renamed" || got.ContentType != "image/png" {
			t.Fatalf("\nwanted:\nfilename=renamed Content-Type=image/png\ngot:\n%s Content-Type=%q", got.RawQuery, got.ContentType)
		}

		// With neither --filename nor --file having a known extension, fall back to application/octet-stream
		configDir = serviceConfigDir(t)
		sent = startCannedControlAPI(t, configDir, "fallback-octet", http.StatusOK, attMeta)
		_, _, err = runMarasi(binary, "--config-dir", configDir, "--instance", "fallback-octet",
			"document", "attachment", "add", "client", "marasi-app", testDocumentID,
			"--file", blobPath)
		if err != nil {
			t.Fatal(err)
		}
		got = sent.snapshot()
		if got.ContentType != "application/octet-stream" {
			t.Fatalf("\nwanted:\napplication/octet-stream\ngot:\n%q", got.ContentType)
		}

		// With explicit --filename, --content-type, and --json
		configDir = serviceConfigDir(t)
		unknownPath := filepath.Join(t.TempDir(), "blob.unknownext")
		if err := os.WriteFile(unknownPath, []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
			t.Fatal(err)
		}
		sent = startCannedControlAPI(t, configDir, "json", http.StatusOK, attMeta)
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "json",
			"document", "attachment", "add", "extension", testExtensionID, testDocumentID,
			"--file", unknownPath, "--filename", "custom.bin", "--content-type", "application/x-custom", "--json")
		if err != nil {
			t.Fatal(err)
		}
		got = sent.snapshot()
		if got.Path != "/documents/extension/"+testExtensionID+"/"+testDocumentID+"/attachments" ||
			got.RawQuery != "filename=custom.bin" ||
			got.ContentType != "application/x-custom" ||
			got.Body != string([]byte{0x00, 0x01, 0x02}) {
			t.Fatalf("\nwanted:\n/documents/extension/%s/%s/attachments?filename=custom.bin Content-Type=application/x-custom body=%x\ngot:\n%s?%s Content-Type=%q body=%x", testExtensionID, testDocumentID, []byte{0x00, 0x01, 0x02}, got.Path, got.RawQuery, got.ContentType, []byte(got.Body))
		}
		if stdout != attMeta || stderr != "" {
			t.Fatalf("\nwanted:\nstdout=%q stderr=\"\"\ngot:\nstdout=%q stderr=%q", attMeta, stdout, stderr)
		}
	})

	t.Run("should refuse --json on attachment download before dialing", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "missing",
			"document", "attachment", "download", "client", "marasi-app", testDocumentID, testAttachmentID, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "does not support --json")
	})

	t.Run("should write attachment download directly to --output", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		requests := startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "raw binary")
		})
		outFile := filepath.Join(t.TempDir(), "saved.png")
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"document", "attachment", "download", "client", "marasi-app", testDocumentID, testAttachmentID, "--output", outFile)
		if err != nil {
			t.Fatal(err)
		}
		contents, err := os.ReadFile(outFile)
		if err != nil || string(contents) != "raw binary" {
			t.Fatalf("\nwanted:\nraw binary\ngot:\n%q (err=%v)", contents, err)
		}
		if stdout != outFile+"\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout=%q stderr=\"\"\ngot:\nstdout=%q stderr=%q", outFile+"\n", stdout, stderr)
		}
		wantPath := "/documents/client/marasi-app/" + testDocumentID + "/attachments/" + testAttachmentID + "/content"
		if got := requests.requests(); len(got) != 1 || got[0].Path != wantPath {
			t.Fatalf("\nwanted:\n1 request to %s\ngot:\n%+v", wantPath, got)
		}
	})

	t.Run("should default attachment download filename to metadata basename", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		requests := startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/content") {
				w.Header().Set("Content-Type", "image/png")
				io.WriteString(w, "downloaded bytes")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, attMeta)
		})
		dir := t.TempDir()
		stdout, stderr, err := runMarasiInDir(binary, dir, "--config-dir", configDir, "--instance", "work",
			"document", "attachment", "download", "client", "marasi-app", testDocumentID, testAttachmentID)
		if err != nil {
			t.Fatal(err)
		}
		contents, err := os.ReadFile(filepath.Join(dir, "shot 1.png"))
		if err != nil || string(contents) != "downloaded bytes" {
			t.Fatalf("\nwanted:\ndownloaded bytes\ngot:\n%q (err=%v)", contents, err)
		}
		if stdout != "shot 1.png\n" || stderr != "" {
			t.Fatalf("\nwanted:\nstdout=%q stderr=\"\"\ngot:\nstdout=%q stderr=%q", "shot 1.png\n", stdout, stderr)
		}
		base := "/documents/client/marasi-app/" + testDocumentID + "/attachments/" + testAttachmentID
		if got := requests.requests(); len(got) != 2 || got[0].Path != base || got[1].Path != base+"/content" {
			t.Fatalf("\nwanted:\n2 requests [%s, %s/content]\ngot:\n%+v", base, base, got)
		}
	})

	t.Run("should reject invalid attachment usage before dialing", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"document", "attachment", "list", "bogus", "marasi-app", testDocumentID}, want: "invalid owner type"},
			{args: []string{"document", "attachment", "list", "client", "marasi-app", "bad-uuid"}, want: "invalid uuid"},
			{args: []string{"document", "attachment", "add", "client", "marasi-app", testDocumentID}, want: `required flag(s) "file" not set`},
			{args: []string{"document", "attachment", "get", "client", "marasi-app", testDocumentID, "bad-uuid"}, want: "invalid uuid"},
			{args: []string{"document", "attachment", "delete", "client", "marasi-app", testDocumentID, "bad-uuid"}, want: "invalid uuid"},
		})
	})
}
