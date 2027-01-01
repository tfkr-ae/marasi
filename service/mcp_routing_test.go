package service

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/internal/upstreamtest"
)

func TestMCPUpstreamTools(t *testing.T) {
	t.Parallel()

	service := newUpstreamProxyService(t)
	client := newMCPTestClient(t, service.server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	fake := upstreamtest.NewHTTP(t)

	t.Run("should add, check, select, update and remove an upstream proxy", func(t *testing.T) {
		added := mcpCall[upstreamProxyList](t, client, "upstream_add", map[string]any{"name": "corp", "url": fake.URL("http", "alice", "s3cret"), "ca": testUpstreamProxyCAPEM(t)})
		if len(added.Items) != 1 || !added.Items[0].HasCredentials || !added.Items[0].HasCA {
			t.Fatalf("\nwanted:\ncorp with credentials and a CA\ngot:\n%+v", added)
		}
		check := mcpCall[UpstreamProxyCheck](t, client, "upstream_check", map[string]any{"name": "corp", "target": service.origin.URL})
		if check.Outcome != marasi.UpstreamProxyCheckOK || strings.Contains(check.Message, "s3cret") {
			t.Fatalf("\nwanted:\nok without credentials\ngot:\n%+v", check)
		}
		selected := mcpCall[UpstreamProxySelection](t, client, "upstream_use", map[string]any{"name": "corp", "project_token": token})
		if selected != (UpstreamProxySelection{Selected: "corp", Configured: true}) {
			t.Fatalf("\nwanted:\ncorp selected\ngot:\n%+v", selected)
		}
		updated := mcpCall[upstreamProxyList](t, client, "upstream_update", map[string]any{"name": "corp", "ca": nil})
		if updated.Items[0].HasCA || !updated.Items[0].HasCredentials {
			t.Fatalf("\nwanted:\nonly the CA gone\ngot:\n%+v", updated)
		}
		mcpCall[upstreamProxyList](t, client, "upstream_remove", map[string]any{"name": "corp"})
		listed := mcpCall[upstreamProxyListing](t, client, "upstream_list", nil)
		if len(listed.Items) != 0 || listed.Selected != "corp" || listed.Configured {
			t.Fatalf("\nwanted:\nan empty list with corp still selected and not configured\ngot:\n%+v", listed)
		}
		cleared := mcpCall[UpstreamProxySelection](t, client, "upstream_use", map[string]any{"name": "", "project_token": token})
		if cleared != (UpstreamProxySelection{Configured: true}) {
			t.Fatalf("\nwanted:\nno selection\ngot:\n%+v", cleared)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "upstream_add", map[string]any{"name": "bad", "url": "ftp://proxy.test:21"}, "invalid_upstream_proxy")
		client.refuse(t, "upstream_update", map[string]any{"name": "gone", "url": "http://proxy.test:8080"}, "not_found")
		client.refuse(t, "upstream_check", map[string]any{"name": "gone", "target": "https://a.test"}, "not_found")
		client.refuse(t, "upstream_use", map[string]any{"name": "gone", "project_token": token}, "not_found")
	})
}

func TestMCPWaypointTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}
	wantList := func(t *testing.T, got waypointList, override string) {
		t.Helper()
		want := waypointSummary{Hostname: "api.test:443", Override: override}
		if len(got.Items) != 1 || got.Items[0] != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got.Items)
		}
	}

	t.Run("should add, update, list, set text, and remove waypoints with optional ports", func(t *testing.T) {
		wantList(t, mcpCall[waypointList](t, client, "waypoint_add", with(map[string]any{"hostname": "api.test:443", "override": "127.0.0.1:8443"})), "127.0.0.1:8443")
		client.refuse(t, "waypoint_add", with(map[string]any{"hostname": "API.TEST:443", "override": "127.0.0.1:1"}), "waypoint_already_exists")
		wantList(t, mcpCall[waypointList](t, client, "waypoint_update", with(map[string]any{"hostname": "api.test:443", "override": "127.0.0.1:9443"})), "127.0.0.1:9443")
		listed := mcpCall[waypointList](t, client, "waypoint_list", with(map[string]any{}))
		wantList(t, listed, "127.0.0.1:9443")
		if listed.Text != "127.0.0.1:9443 api.test:443" {
			t.Fatalf("\nwanted text:\n127.0.0.1:9443 api.test:443\ngot:\n%q", listed.Text)
		}

		// Host-only add and whole-text replacement preserving comments.
		set := mcpCall[waypointList](t, client, "waypoint_set_text", with(map[string]any{"text": "# lab\n10.0.0.5 app.internal api.internal\n"}))
		if len(set.Items) != 2 || set.Text != "# lab\n10.0.0.5 app.internal api.internal\n" {
			t.Fatalf("\nwanted 2 items and preserved comment text\ngot:\n%+v", set)
		}
		afterRemove := mcpCall[waypointList](t, client, "waypoint_remove", with(map[string]any{"hostname": "app.internal"}))
		if len(afterRemove.Items) != 1 || afterRemove.Text != "# lab\n10.0.0.5 api.internal\n" {
			t.Fatalf("\nwanted surgical removal preserving comment and sibling\ngot:\n%+v", afterRemove)
		}
	})

	t.Run("should pass on the control API's refusals including line-numbered text errors", func(t *testing.T) {
		client.refuse(t, "waypoint_add", with(map[string]any{"hostname": "https://api.test", "override": "127.0.0.1:1"}), "invalid_waypoint_request")
		client.refuse(t, "waypoint_remove", with(map[string]any{"hostname": "missing.test:443"}), "not_found")
		refusal := client.refuse(t, "waypoint_set_text", with(map[string]any{"text": "10.0.0.5 a.test\n10.0.0.6 A.TEST\n"}), "invalid_waypoint_request")
		if !strings.Contains(refusal, "line 2") || !strings.Contains(refusal, "line 1") {
			t.Fatalf("\nwanted line-numbered duplicate refusal\ngot:\n%s", refusal)
		}
	})
}

// TestMCPRoutingProjectToken checks every routing tool that changes the open
// project.
func TestMCPRoutingProjectToken(t *testing.T) {
	t.Parallel()

	server, lifecycle, dir, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	stale := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	if err := lifecycle.Open(t.Context(), canonicalProjectPath(t, filepath.Join(dir, "next.marasi"))); err != nil {
		t.Fatalf("opening the next project: %v", err)
	}
	for name, arguments := range map[string]map[string]any{
		"waypoint_add":      {"hostname": "a.test:1", "override": "b.test:1"},
		"waypoint_update":   {"hostname": "a.test:1", "override": "b.test:1"},
		"waypoint_remove":   {"hostname": "a.test:1"},
		"waypoint_set_text": {"text": "10.0.0.5 a.test"},
		"upstream_use":      {"name": ""},
	} {
		t.Run("should refuse "+name+" with a missing or stale token", func(t *testing.T) {
			client.refuse(t, name, arguments, "invalid_arguments")
			arguments["project_token"] = stale
			client.refuse(t, name, arguments, "project_changed")
		})
	}
}
