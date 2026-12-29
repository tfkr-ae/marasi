package service

import (
	"testing"

	"github.com/google/uuid"
)

func TestMCPTrafficBulkTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/first", 200)
	second := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/second", 500)
	later := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/later", 500)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	ids := map[string]any{"ids": []uuid.UUID{first, second}}
	change := func(t *testing.T, name string, want int, arguments map[string]any) {
		t.Helper()
		arguments["project_token"] = token
		if got := mcpCall[bulkResult](t, client, name, arguments); got.Count != want {
			t.Fatalf("%s %v\nwanted:\n%d pairs changed\ngot:\n%d", name, arguments, want, got.Count)
		}
	}
	matching := func(t *testing.T, query string, want int) {
		t.Helper()
		if got := mcpCall[trafficCount](t, client, "traffic_count", map[string]any{"q": query}); got.Count != want {
			t.Fatalf("%s\nwanted:\n%d pairs\ngot:\n%d", query, want, got.Count)
		}
	}

	t.Run("should highlight the pairs a query matches up to as_of, and clear with null", func(t *testing.T) {
		byQuery := map[string]any{"query": "status_code >= 500", "as_of": second, "exclusion": []string{"image/*"}}
		change(t, "traffic_bulk_highlight", 1, map[string]any{"selection": byQuery, "highlight": 3})
		pair := mcpCall[trafficDetail](t, client, "traffic_get", map[string]any{"id": second, "raw": false})
		if pair.Highlight == nil || *pair.Highlight != 3 {
			t.Fatalf("\nwanted:\nhighlight 3\ngot:\n%v", pair.Highlight)
		}
		change(t, "traffic_bulk_highlight", 1, map[string]any{"selection": ids, "highlight": nil})
	})

	t.Run("should set one metadata key to any JSON value, null included, and clear it", func(t *testing.T) {
		change(t, "traffic_bulk_metadata", 2, map[string]any{"selection": ids, "key": "triage.state", "value": "seen"})
		change(t, "traffic_bulk_metadata", 2, map[string]any{"selection": ids, "key": "triage.owner", "value": nil})
		got := client.call(t, "traffic_metadata_get", map[string]any{"id": first})
		if want := `{"seeded":true,"triage":{"state":"seen","owner":null}}`; !sameJSON(t, got, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
		change(t, "traffic_bulk_metadata", 2, map[string]any{"selection": ids, "key": "triage", "clear": true})
		got = client.call(t, "traffic_metadata_get", map[string]any{"id": first})
		if want := `{"seeded":true}`; !sameJSON(t, got, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should append to notes and clear them", func(t *testing.T) {
		change(t, "traffic_bulk_note", 2, map[string]any{"selection": ids, "append": "one"})
		change(t, "traffic_bulk_note", 2, map[string]any{"selection": ids, "append": "two"})
		if got := mcpCall[noteBody](t, client, "notes_get", map[string]any{"id": first}); got.Note != "one\n\ntwo" {
			t.Fatalf("\nwanted:\nboth texts, a blank line apart\ngot:\n%q", got.Note)
		}
		change(t, "traffic_bulk_note", 2, map[string]any{"selection": ids, "clear": true})
	})

	t.Run("should link pairs to one target and unlink them", func(t *testing.T) {
		launchpad, err := lifecycle.proxy.LaunchpadRepo.CreateLaunchpad("Login", "")
		if err != nil {
			t.Fatal(err)
		}
		change(t, "traffic_bulk_link", 2, map[string]any{"selection": ids, "launchpad_id": launchpad})
		change(t, "traffic_bulk_link", 0, map[string]any{"selection": ids, "launchpad_id": launchpad})
		matching(t, `launchpad = "`+launchpad.String()+`"`, 2)
		change(t, "traffic_bulk_unlink", 2, map[string]any{"selection": ids, "launchpad_id": launchpad})
		matching(t, "launchpad:*", 0)
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		for _, test := range []struct {
			name, code string
			arguments  map[string]any
		}{
			{"traffic_bulk_highlight", "invalid_bulk_request", map[string]any{"selection": ids, "highlight": 9}},
			{"traffic_bulk_highlight", "invalid_arguments", map[string]any{"selection": ids}},
			{"traffic_bulk_metadata", "invalid_bulk_request", map[string]any{"selection": ids, "key": "a", "value": 1, "clear": true}},
			{"traffic_bulk_metadata", "invalid_metadata_key", map[string]any{"selection": ids, "key": "has_note", "value": 1}},
			{"traffic_bulk_note", "invalid_bulk_request", map[string]any{"selection": ids, "append": ""}},
			{"traffic_bulk_link", "invalid_bulk_request", map[string]any{"selection": ids}},
			{"traffic_bulk_link", "not_found", map[string]any{"selection": ids, "finding_id": uuid.New()}},
			{"traffic_bulk_unlink", "not_found", map[string]any{"selection": ids, "test_case_id": uuid.New()}},
			{"traffic_bulk_delete", "invalid_selection", map[string]any{"selection": map[string]any{"ids": []string{}}}},
			{"traffic_bulk_delete", "invalid_selection", map[string]any{"selection": map[string]any{"query": ""}}},
			{"traffic_bulk_delete", "invalid_query", map[string]any{"selection": map[string]any{"query": "host =", "as_of": later}}},
		} {
			test.arguments["project_token"] = token
			client.refuse(t, test.name, test.arguments, test.code)
		}
	})

	t.Run("should refuse a missing or stale project token", func(t *testing.T) {
		for name, arguments := range map[string]map[string]any{
			"traffic_bulk_highlight": {"highlight": 1},
			"traffic_bulk_metadata":  {"key": "a", "value": 1},
			"traffic_bulk_note":      {"append": "x"},
			"traffic_bulk_link":      {"launchpad_id": uuid.New()},
			"traffic_bulk_unlink":    {"launchpad_id": uuid.New()},
			"traffic_bulk_delete":    {},
		} {
			arguments["selection"] = ids
			client.refuse(t, name, arguments, "invalid_arguments")
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		}
		matching(t, "", 3)
	})

	t.Run("should delete the selected pairs", func(t *testing.T) {
		change(t, "traffic_bulk_delete", 2, map[string]any{"selection": map[string]any{"query": "", "as_of": second}})
		client.refuse(t, "traffic_get", map[string]any{"id": first}, "not_found")
		matching(t, "", 1)
	})
}
