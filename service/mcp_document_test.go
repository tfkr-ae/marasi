package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestMCPDocumentTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	// owned returns fields with the owner every document here has.
	owned := func(fields map[string]any) map[string]any {
		fields["owner_type"], fields["owner_id"] = "client", "agent"
		return fields
	}
	create := func(t *testing.T, name string) domain.Document {
		t.Helper()
		return mcpCall[domain.Document](t, client, "document_create", owned(map[string]any{
			"kind": "recipe", "name": name, "body": map[string]any{"steps": []int{1}}, "project_token": token,
		}))
	}

	t.Run("should create, read, update, rename and delete a document", func(t *testing.T) {
		doc := create(t, "Decode JWT")
		if doc.Revision != 1 || doc.DataVersion != 1 || doc.Kind != "recipe" || doc.OwnerID != "agent" {
			t.Fatalf("\nwanted:\nrevision 1 of an agent recipe\ngot:\n%+v", doc)
		}
		updated := mcpCall[domain.Document](t, client, "document_update", owned(map[string]any{
			"id": doc.ID, "body": json.RawMessage(`[null]`), "data_version": 2, "if_match": doc.Revision, "project_token": token,
		}))
		if updated.Revision != 2 || updated.Name != "Decode JWT" || updated.DataVersion != 2 {
			t.Fatalf("\nwanted:\nrevision 2 with its name kept\ngot:\n%+v", updated)
		}
		renamed := mcpCall[domain.DocumentMetadata](t, client, "document_rename", owned(map[string]any{
			"id": doc.ID, "name": "Decode", "if_match": updated.Revision, "project_token": token,
		}))
		if renamed.Revision != 3 || renamed.Name != "Decode" {
			t.Fatalf("\nwanted:\nrevision 3 named Decode\ngot:\n%+v", renamed)
		}
		got := mcpCall[domain.Document](t, client, "document_get", owned(map[string]any{"id": doc.ID, "project_token": token}))
		if got.Revision != 3 || string(got.Body) != `[null]` {
			t.Fatalf("\nwanted:\nrevision 3 with body [null]\ngot:\n%+v", got)
		}
		deleted := mcpCall[documentDeletedResponse](t, client, "document_delete", owned(map[string]any{"id": doc.ID, "project_token": token}))
		if deleted.ID != doc.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", doc.ID, deleted.ID)
		}
		client.refuse(t, "document_get", owned(map[string]any{"id": doc.ID}), "not_found")
	})

	t.Run("should refuse an update or rename of a stale revision and name the current one", func(t *testing.T) {
		doc := create(t, "Contested")
		client.call(t, "document_update", owned(map[string]any{"id": doc.ID, "body": 1, "project_token": token}))
		stale := map[string]any{"id": doc.ID, "if_match": 1, "project_token": token}
		stale["body"] = 2
		if message := client.refuse(t, "document_update", owned(stale), "revision_conflict"); !strings.Contains(message, "current revision is 2") {
			t.Fatalf("\nwanted:\nthe current revision 2\ngot:\n%s", message)
		}
		delete(stale, "body")
		stale["name"] = "Lost"
		client.refuse(t, "document_rename", owned(stale), "revision_conflict")
	})

	t.Run("should list an owner's documents by kind and page, with bodies on request", func(t *testing.T) {
		for _, name := range []string{"one", "two"} {
			client.call(t, "document_create", map[string]any{"owner_type": "client", "owner_id": "lister", "kind": "drawing", "name": name, "body": name, "project_token": token})
		}
		client.call(t, "document_create", map[string]any{"owner_type": "client", "owner_id": "lister", "kind": "other", "name": "three", "body": 3, "project_token": token})
		query := map[string]any{"owner_type": "client", "owner_id": "lister", "kind": "drawing", "limit": 1}
		first := mcpCall[domain.DocumentListPage](t, client, "document_list", query)
		if len(first.Items) != 1 || first.Items[0].Name != "two" || first.Items[0].Body != nil || first.NextCursor == nil {
			t.Fatalf("\nwanted:\ntwo without a body, and a next cursor\ngot:\n%+v", first)
		}
		query["cursor"], query["include_body"] = *first.NextCursor, true
		last := mcpCall[domain.DocumentListPage](t, client, "document_list", query)
		if len(last.Items) != 1 || string(last.Items[0].Body) != `"one"` || last.NextCursor != nil {
			t.Fatalf("\nwanted:\none with its body, and no next cursor\ngot:\n%+v", last)
		}
	})

	t.Run("should read a batch in request order and leave out missing documents", func(t *testing.T) {
		first, second := create(t, "first"), create(t, "second")
		got := mcpCall[batchGetDocumentsResponse](t, client, "document_batch_get", owned(map[string]any{"ids": []uuid.UUID{second.ID, uuid.New(), first.ID}}))
		if len(got.Items) != 2 || got.Items[0].ID != second.ID || got.Items[1].ID != first.ID {
			t.Fatalf("\nwanted:\n%s then %s\ngot:\n%+v", second.ID, first.ID, got.Items)
		}
		if annotations := client.tools["document_batch_get"].published.Annotations; !annotations.ReadOnlyHint {
			t.Fatalf("\nwanted:\nread-only\ngot:\n%+v", annotations)
		}
	})

	t.Run("should check rig_token for a rig's documents", func(t *testing.T) {
		rig := map[string]any{"owner_type": "rig", "owner_id": uuid.New()}
		if page := mcpCall[domain.DocumentListPage](t, client, "document_list", rig); len(page.Items) != 0 {
			t.Fatalf("\nwanted:\nno documents\ngot:\n%+v", page.Items)
		}
		rig["rig_token"] = "stale"
		client.refuse(t, "document_list", rig, "rig_changed")
	})

	t.Run("should pass on refusals and require the open project's token to change a document", func(t *testing.T) {
		client.refuse(t, "document_create", map[string]any{"owner_type": "client", "owner_id": "marasi", "kind": "k", "name": "n", "body": 1, "project_token": token}, "reserved_client")
		client.refuse(t, "document_list", owned(map[string]any{"limit": 101, "include_body": true}), "bad_request")
		client.refuse(t, "document_list", owned(map[string]any{"project_token": "stale.0"}), "project_changed")
		id := create(t, "kept").ID
		for name, fields := range map[string]map[string]any{
			"document_create": {"kind": "k", "name": "n", "body": 1},
			"document_update": {"id": id, "body": 1},
			"document_rename": {"id": id, "name": "n"},
			"document_delete": {"id": id},
		} {
			client.refuse(t, name, owned(fields), "invalid_arguments")
			fields["project_token"] = "stale.0"
			client.refuse(t, name, fields, "project_changed")
		}
	})
}
