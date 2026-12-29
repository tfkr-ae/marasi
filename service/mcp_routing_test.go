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

	t.Run("should add, update, list and remove a waypoint", func(t *testing.T) {
		wantList(t, mcpCall[waypointList](t, client, "waypoint_add", with(map[string]any{"hostname": "api.test:443", "override": "127.0.0.1:8443"})), "127.0.0.1:8443")
		client.refuse(t, "waypoint_add", with(map[string]any{"hostname": "api.test:443", "override": "127.0.0.1:1"}), "waypoint_already_exists")
		wantList(t, mcpCall[waypointList](t, client, "waypoint_update", with(map[string]any{"hostname": "api.test:443", "override": "127.0.0.1:9443"})), "127.0.0.1:9443")
		wantList(t, mcpCall[waypointList](t, client, "waypoint_list", with(map[string]any{})), "127.0.0.1:9443")
		if got := mcpCall[waypointList](t, client, "waypoint_remove", with(map[string]any{"hostname": "api.test:443"})); len(got.Items) != 0 {
			t.Fatalf("\nwanted:\nno waypoints\ngot:\n%+v", got.Items)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "waypoint_add", with(map[string]any{"hostname": "api.test", "override": "127.0.0.1:1"}), "invalid_waypoint_request")
		client.refuse(t, "waypoint_remove", with(map[string]any{"hostname": "api.test:443"}), "not_found")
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
		"waypoint_add":    {"hostname": "a.test:1", "override": "b.test:1"},
		"waypoint_update": {"hostname": "a.test:1", "override": "b.test:1"},
		"waypoint_remove": {"hostname": "a.test:1"},
		"upstream_use":    {"name": ""},
	} {
		t.Run("should refuse "+name+" with a missing or stale token", func(t *testing.T) {
			client.refuse(t, name, arguments, "invalid_arguments")
			arguments["project_token"] = stale
			client.refuse(t, name, arguments, "project_changed")
		})
	}
}
