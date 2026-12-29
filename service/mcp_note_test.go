package service

import (
	"testing"

	"github.com/google/uuid"
)

func TestMCPNoteTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/first", 200)
	second := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/second", 200)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should set, read, replace, list and clear a note", func(t *testing.T) {
		client.call(t, "notes_set", map[string]any{"id": first, "note": "old", "project_token": token})
		want := noteBody{ID: first, Note: "IDOR <here> & \"there\"\nsecond line"}
		if got := mcpCall[noteBody](t, client, "notes_set", map[string]any{"id": first, "note": want.Note, "project_token": token}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		if got := mcpCall[noteBody](t, client, "notes_get", map[string]any{"id": first}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		client.call(t, "notes_set", map[string]any{"id": second, "note": "newer", "project_token": token})
		page := mcpCall[noteList](t, client, "notes_list", map[string]any{"limit": 1})
		if len(page.Items) != 1 || page.Items[0].ID != second || page.Items[0].Note != "newer" || page.NextCursor == nil {
			t.Fatalf("\nwanted:\nthe newest pair, and a next cursor\ngot:\n%+v", page)
		}
		page = mcpCall[noteList](t, client, "notes_list", map[string]any{"cursor": page.NextCursor})
		if len(page.Items) != 1 || page.Items[0].ID != first || page.NextCursor != nil {
			t.Fatalf("\nwanted:\nthe older pair, and no next cursor\ngot:\n%+v", page)
		}
		if got := mcpCall[noteCleared](t, client, "notes_clear", map[string]any{"id": first, "project_token": token}); got.ID != first {
			t.Fatalf("\nwanted:\n%s\ngot:\n%+v", first, got)
		}
		client.refuse(t, "notes_get", map[string]any{"id": first}, "not_found")
		client.refuse(t, "notes_clear", map[string]any{"id": first, "project_token": token}, "not_found")
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "notes_list", map[string]any{"limit": 501}, "bad_request")
		client.refuse(t, "notes_set", map[string]any{"id": first, "note": "", "project_token": token}, "invalid_note_request")
		client.refuse(t, "notes_set", map[string]any{"id": uuid.New(), "note": "x", "project_token": token}, "not_found")
	})

	t.Run("should refuse a stale project token, and a change without one", func(t *testing.T) {
		for name, arguments := range map[string]map[string]any{
			"notes_list": {}, "notes_get": {"id": second}, "notes_set": {"id": second, "note": "x"}, "notes_clear": {"id": second},
		} {
			if name == "notes_set" || name == "notes_clear" {
				client.refuse(t, name, arguments, "invalid_arguments")
			}
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		}
		if got := mcpCall[noteBody](t, client, "notes_get", map[string]any{"id": second}); got.Note != "newer" {
			t.Fatalf("\nwanted:\nthe note kept\ngot:\n%+v", got)
		}
	})
}
