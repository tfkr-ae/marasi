package service

import (
	"testing"

	"github.com/google/uuid"
)

func TestMCPTrafficTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=1&b=<2>", 200)
	second := seedTrafficPair(t, lifecycle, "POST", "api.example.com", "/v1/orders", 201)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should list pairs that match a query", func(t *testing.T) {
		page := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"q": `method = "POST"`, "project_token": token})
		if len(page.Items) != 1 || page.Items[0].ID != second {
			t.Fatalf("\nwanted:\nonly %s\ngot:\n%v", second, page.Items)
		}
	})

	t.Run("should send limit, cursor and every exclude to the route", func(t *testing.T) {
		page := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"limit": 1})
		if len(page.Items) != 1 || page.NextCursor == nil {
			t.Fatalf("\nwanted:\n1 pair and a next cursor\ngot:\n%v", page)
		}
		next := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"limit": 1, "cursor": *page.NextCursor, "as_of": page.AsOf})
		if len(next.Items) != 1 || next.Items[0].ID != first {
			t.Fatalf("\nwanted:\n%s\ngot:\n%v", first, next.Items)
		}
		excluded := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"exclude": []string{"image/*", "application/json"}})
		if len(excluded.Items) != 0 {
			t.Fatalf("\nwanted:\nno pairs\ngot:\n%v", excluded.Items)
		}
	})

	t.Run("should get a pair, and leave its raw messages out with raw false", func(t *testing.T) {
		pair := mcpCall[trafficDetail](t, client, "traffic_get", map[string]any{"id": first})
		if pair.ID != first || pair.Request.Path != "/v1/users?a=1&b=<2>" || len(pair.Request.Raw) == 0 {
			t.Fatalf("\nwanted:\n%s with its raw request\ngot:\n%v", first, pair)
		}
		bare := mcpCall[trafficDetail](t, client, "traffic_get", map[string]any{"id": first, "raw": false})
		if bare.Request.Raw != nil || bare.Response.Raw != nil {
			t.Fatalf("\nwanted:\nno raw messages\ngot:\n%v", bare)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "traffic_list", map[string]any{"q": "host ="}, "invalid_query")
		client.refuse(t, "traffic_list", map[string]any{"limit": 501}, "bad_request")
		client.refuse(t, "traffic_get", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "traffic_get", map[string]any{"id": first, "project_token": "stale.0"}, "project_changed")
	})
}
