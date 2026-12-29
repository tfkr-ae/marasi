package service

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// createdID creates a record through the control API and returns its id.
func createdID(t *testing.T, server *Server, path, body string) uuid.UUID {
	t.Helper()
	response := requestControlAPI(server, http.MethodPost, path, body)
	if response.Code != http.StatusOK {
		t.Fatalf("creating %s: %d %s", path, response.Code, response.Body)
	}
	var record struct {
		ID uuid.UUID `json:"id"`
	}
	decodeResponse(t, response, &record)
	return record.ID
}

// changed returns arguments with one field set, or removed when value is nil.
func changed(arguments map[string]any, name string, value any) map[string]any {
	copied := map[string]any{}
	for key, argument := range arguments {
		copied[key] = argument
	}
	copied[name] = value
	if value == nil {
		delete(copied, name)
	}
	return copied
}

func TestMCPArtifactTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	testCase := createdID(t, server, "/test-case", `{"title":"Evidence"}`)
	finding := createdID(t, server, "/finding", `{"title":"Evidence"}`)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	const png = "\x89PNG\r\n\x1a\n\x00<raw>"
	upload := map[string]any{
		"id": testCase, "filename": "shot 1.png", "mime_type": "image/png", "content": []byte(png), "project_token": token,
	}

	artifact := mcpCall[artifactResponse](t, client, "artifact_upload_to_test_case", upload)
	proof := mcpCall[artifactResponse](t, client, "artifact_upload_to_finding", map[string]any{
		"id": finding, "filename": "proof.bin", "content": "", "project_token": token,
	})

	t.Run("should upload to a test case or a finding", func(t *testing.T) {
		if artifact.TestCaseID == nil || *artifact.TestCaseID != testCase || artifact.FindingID != nil ||
			artifact.Filename != "shot 1.png" || artifact.MimeType != "image/png" || artifact.Size != int64(len(png)) {
			t.Fatalf("\nwanted:\nshot 1.png on test case %s\ngot:\n%+v", testCase, artifact)
		}
		if proof.FindingID == nil || *proof.FindingID != finding || proof.MimeType != "application/octet-stream" || proof.Size != 0 {
			t.Fatalf("\nwanted:\nan empty proof.bin on finding %s\ngot:\n%+v", finding, proof)
		}
	})

	t.Run("should list and get metadata", func(t *testing.T) {
		list := mcpCall[artifactListResponse](t, client, "artifact_list", map[string]any{"project_token": token})
		if len(list.Items) != 2 || list.Items[0].ID != proof.ID || list.Items[1].ID != artifact.ID {
			t.Fatalf("\nwanted:\n%s, then %s\ngot:\n%+v", proof.ID, artifact.ID, list.Items)
		}
		if got := mcpCall[artifactResponse](t, client, "artifact_get", map[string]any{"id": artifact.ID}); got.ID != artifact.ID || got.Size != artifact.Size {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", artifact, got)
		}
	})

	t.Run("should download the content, or save it", func(t *testing.T) {
		got := client.call(t, "artifact_download", map[string]any{"id": artifact.ID, "project_token": token})
		if want := `{"filename":"shot 1.png","encoding":"base64","mime_type":"image/png","size_bytes":14,"content":"` +
			base64.StdEncoding.EncodeToString([]byte(png)) + `"}`; !sameJSON(t, got, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
		path := filepath.Join(t.TempDir(), "saved.png")
		saved := mcpCall[fileContent](t, client, "artifact_download", map[string]any{"id": artifact.ID, "save_to": path})
		if data, err := os.ReadFile(path); err != nil || string(data) != png || saved.Path != path || saved.SizeBytes != int64(len(png)) {
			t.Fatalf("\nwanted:\n%q at %s\ngot:\n%q %v %+v", png, path, data, err, saved)
		}
	})

	t.Run("should pass on refusals", func(t *testing.T) {
		for _, tool := range []string{"artifact_get", "artifact_download"} {
			client.refuse(t, tool, map[string]any{"id": uuid.New()}, "not_found")
			client.refuse(t, tool, map[string]any{"id": artifact.ID, "project_token": "stale.0"}, "project_changed")
		}
		client.refuse(t, "artifact_list", map[string]any{"project_token": "stale.0"}, "project_changed")
		for _, tool := range []string{"artifact_upload_to_test_case", "artifact_upload_to_finding"} {
			client.refuse(t, tool, changed(upload, "id", uuid.New()), "not_found")
			client.refuse(t, tool, changed(upload, "filename", ""), "bad_request")
			client.refuse(t, tool, changed(upload, "project_token", "stale.0"), "project_changed")
			client.refuse(t, tool, changed(upload, "project_token", nil), "invalid_arguments")
		}
		client.refuse(t, "artifact_upload_to_test_case", changed(upload, "content", make([]byte, maxArtifactSize+1)), "too_large")
	})

	t.Run("should delete an artifact with the project's token", func(t *testing.T) {
		client.refuse(t, "artifact_delete", map[string]any{"id": artifact.ID}, "invalid_arguments")
		client.refuse(t, "artifact_delete", map[string]any{"id": artifact.ID, "project_token": "stale.0"}, "project_changed")
		target := map[string]any{"id": artifact.ID, "project_token": token}
		if got := mcpCall[artifactDeletedResponse](t, client, "artifact_delete", target); got.ID != artifact.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", artifact.ID, got.ID)
		}
		client.refuse(t, "artifact_delete", target, "not_found")
	})
}

func TestMCPDocumentAttachmentTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	document := createdID(t, server, "/documents/client/agent", `{"kind":"drawing","name":"Canvas","body":{}}`)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	parent := map[string]any{"owner_type": "client", "owner_id": "agent", "id": document, "project_token": token}

	if list := client.call(t, "document_attachment_list", parent); string(list) != `{"items":[]}` {
		t.Fatalf("\nwanted:\nno attachments\ngot:\n%s", list)
	}
	add := changed(changed(changed(parent, "content", []byte("a,b\n")), "filename", "data.csv"), "mime_type", "text/csv")
	attachment := mcpCall[domain.DocumentAttachmentMetadata](t, client, "document_attachment_add", add)
	target := changed(parent, "attachment_id", attachment.ID)

	t.Run("should add, list and get metadata", func(t *testing.T) {
		if attachment.DocumentID != document || attachment.Filename != "data.csv" || attachment.MimeType != "text/csv" || attachment.Size != 4 {
			t.Fatalf("\nwanted:\ndata.csv on document %s\ngot:\n%+v", document, attachment)
		}
		list := mcpCall[documentAttachmentListResponse](t, client, "document_attachment_list", parent)
		if len(list.Items) != 1 || list.Items[0].ID != attachment.ID {
			t.Fatalf("\nwanted:\nonly %s\ngot:\n%+v", attachment.ID, list.Items)
		}
		if got := mcpCall[domain.DocumentAttachmentMetadata](t, client, "document_attachment_get", target); got != attachment {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", attachment, got)
		}
	})

	t.Run("should download the content, or save it", func(t *testing.T) {
		got := client.call(t, "document_attachment_download", target)
		if want := `{"filename":"data.csv","encoding":"base64","mime_type":"text/csv","size_bytes":4,"content":"YSxiCg=="}`; !sameJSON(t, got, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
		path := filepath.Join(t.TempDir(), "data.csv")
		client.call(t, "document_attachment_download", changed(target, "save_to", path))
		if data, err := os.ReadFile(path); err != nil || string(data) != "a,b\n" {
			t.Fatalf("\nwanted:\nthe attachment at %s\ngot:\n%q %v", path, data, err)
		}
	})

	t.Run("should pass on refusals", func(t *testing.T) {
		for tool, arguments := range map[string]map[string]any{
			"document_attachment_list": parent, "document_attachment_add": add, "document_attachment_get": target,
			"document_attachment_download": target, "document_attachment_delete": target,
		} {
			client.refuse(t, tool, changed(arguments, "id", uuid.New()), "not_found")
			client.refuse(t, tool, changed(arguments, "project_token", "stale.0"), "project_changed")
			client.refuse(t, tool, changed(arguments, "owner_type", "extension"), "invalid_arguments")
		}
		for tool, arguments := range map[string]map[string]any{"document_attachment_add": add, "document_attachment_delete": target} {
			client.refuse(t, tool, changed(arguments, "project_token", nil), "invalid_arguments")
		}
		tooLarge := changed(add, "content", make([]byte, domain.DefaultDocumentMaxAttachmentBytes+1))
		client.refuse(t, "document_attachment_add", tooLarge, "attachment_too_large")
	})

	t.Run("should delete an attachment", func(t *testing.T) {
		got := mcpCall[documentAttachmentDeletedResponse](t, client, "document_attachment_delete", target)
		if got.ID != attachment.ID || got.DocumentID != document {
			t.Fatalf("\nwanted:\n%s of %s\ngot:\n%+v", attachment.ID, document, got)
		}
		client.refuse(t, "document_attachment_get", target, "not_found")
	})
}
