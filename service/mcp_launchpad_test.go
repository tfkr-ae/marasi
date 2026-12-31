package service

import (
	"crypto/tls"
	"encoding/base64"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMCPLaunchpadTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=1&b=<2>", 200)
	second := seedTrafficPair(t, lifecycle, "POST", "api.example.com", "/v1/orders", 201)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	create := func(t *testing.T, name string) uuid.UUID {
		t.Helper()
		return mcpCall[launchpadSummary](t, client, "launchpad_create", map[string]any{"name": name, "project_token": token}).ID
	}
	link := func(t *testing.T, launchpadID uuid.UUID, requestIDs ...uuid.UUID) {
		t.Helper()
		for _, id := range requestIDs {
			client.call(t, "launchpad_link", map[string]any{"id": launchpadID, "request_id": id, "project_token": token})
		}
	}
	entries := func(t *testing.T, arguments map[string]any) []uuid.UUID {
		t.Helper()
		var ids []uuid.UUID
		for _, entry := range mcpCall[launchpadDetail](t, client, "launchpad_get", arguments).Items {
			ids = append(ids, entry.ID)
		}
		return ids
	}

	t.Run("should create, list, update and delete a launchpad", func(t *testing.T) {
		created := mcpCall[launchpadSummary](t, client, "launchpad_create", map[string]any{"name": "Login", "description": "auth", "project_token": token})
		if created.Name != "Login" || created.Description != "auth" {
			t.Fatalf("\nwanted:\nLogin, auth\ngot:\n%v", created)
		}
		list := mcpCall[launchpadList](t, client, "launchpad_list", nil)
		if !slices.ContainsFunc(list.Items, func(item launchpadListItem) bool {
			return item.ID == created.ID && item.EntryCount == 0 && item.LastStatusCode == nil && item.Hosts != nil && len(item.Hosts) == 0
		}) {
			t.Fatalf("\nwanted:\nan empty launchpad %s with empty hosts\ngot:\n%v", created.ID, list.Items)
		}
		updated := mcpCall[launchpadSummary](t, client, "launchpad_update", map[string]any{"id": created.ID, "name": "Sign in", "project_token": token})
		if updated.Name != "Sign in" || updated.Description != "auth" {
			t.Fatalf("\nwanted:\nthe new name and the old description\ngot:\n%v", updated)
		}
		deleted := mcpCall[launchpadDeleted](t, client, "launchpad_delete", map[string]any{"id": created.ID, "project_token": token})
		if deleted.ID != created.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", created.ID, deleted.ID)
		}
		client.refuse(t, "launchpad_get", map[string]any{"id": created.ID}, "not_found")
	})

	t.Run("should report ordered launchpad hosts in launchpad_list", func(t *testing.T) {
		third := seedTrafficPair(t, lifecycle, "GET", "Auth.Example.com:8443", "/login", 200)
		launchpadID := create(t, "Hosts")
		t.Cleanup(func() {
			client.call(t, "launchpad_delete", map[string]any{"id": launchpadID, "project_token": token})
		})
		link(t, launchpadID, first, second, third)
		list := mcpCall[launchpadList](t, client, "launchpad_list", nil)
		wantHosts := []string{"api.example.com", "auth.example.com:8443"}
		if !slices.ContainsFunc(list.Items, func(item launchpadListItem) bool {
			return item.ID == launchpadID && item.EntryCount == 3 && slices.Equal(item.Hosts, wantHosts)
		}) {
			t.Fatalf("\nwanted:\nlaunchpad %s with hosts %v\ngot:\n%v", launchpadID, wantHosts, list.Items)
		}
	})

	t.Run("should link, rename and unlink an entry", func(t *testing.T) {
		launchpadID := create(t, "Entries")
		link(t, launchpadID, first)
		client.refuse(t, "launchpad_link", map[string]any{"id": launchpadID, "request_id": first, "project_token": token}, "already_linked")
		detail := mcpCall[launchpadDetail](t, client, "launchpad_get", map[string]any{"id": launchpadID, "project_token": token})
		if len(detail.Items) != 1 || detail.Items[0].Name != "/v1/users?a=1&b=<2>" {
			t.Fatalf("\nwanted:\none entry named after its path\ngot:\n%v", detail.Items)
		}
		for _, name := range []string{"Login as admin", ""} {
			renamed := mcpCall[launchpadEntryRenamed](t, client, "launchpad_rename", map[string]any{"id": launchpadID, "request_id": first, "name": name, "project_token": token})
			if renamed.Name != name || renamed.RequestID != first {
				t.Fatalf("\nwanted:\n%s named %q\ngot:\n%v", first, name, renamed)
			}
		}
		unlinked := mcpCall[launchpadLink](t, client, "launchpad_unlink", map[string]any{"id": launchpadID, "request_id": first, "project_token": token})
		if unlinked != (launchpadLink{LaunchpadID: launchpadID, RequestID: first}) {
			t.Fatalf("\nwanted:\n%s unlinked from %s\ngot:\n%v", first, launchpadID, unlinked)
		}
		client.refuse(t, "launchpad_unlink", map[string]any{"id": launchpadID, "request_id": first, "project_token": token}, "not_found")
	})

	t.Run("should narrow and sort a launchpad's entries, and search every launchpad", func(t *testing.T) {
		launchpadID := create(t, "Queries")
		link(t, launchpadID, first, second)
		if got := entries(t, map[string]any{"id": launchpadID, "q": `method = "POST"`}); !slices.Equal(got, []uuid.UUID{second}) {
			t.Fatalf("\nwanted:\nonly %s\ngot:\n%v", second, got)
		}
		if got := entries(t, map[string]any{"id": launchpadID, "order_by": "status_code desc"}); !slices.Equal(got, []uuid.UUID{second, first}) {
			t.Fatalf("\nwanted:\n%s, %s\ngot:\n%v", second, first, got)
		}
		if got := entries(t, map[string]any{"id": launchpadID, "exclude": []string{"image/*", "application/json"}}); len(got) != 0 {
			t.Fatalf("\nwanted:\nno entries\ngot:\n%v", got)
		}
		matches := mcpCall[launchpadMatches](t, client, "launchpad_search", map[string]any{"q": `method = "POST"`})
		if want := (launchpadMatches{launchpadID.String(): {second}}); !maps.EqualFunc(matches, want, slices.Equal) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, matches)
		}
		if none := mcpCall[launchpadMatches](t, client, "launchpad_search", map[string]any{"q": `method = "PATCH"`}); len(none) != 0 {
			t.Fatalf("\nwanted:\nno matches\ngot:\n%v", none)
		}
		client.refuse(t, "launchpad_search", map[string]any{"q": "host ="}, "invalid_query")
		client.refuse(t, "launchpad_get", map[string]any{"id": launchpadID, "q": "host ="}, "invalid_query")
	})

	t.Run("should move entries within a launchpad and to another", func(t *testing.T) {
		source, target := create(t, "Source"), create(t, "Target")
		link(t, source, first, second)
		client.call(t, "launchpad_move", map[string]any{"id": source, "request_ids": []uuid.UUID{second}, "before_request_id": first, "project_token": token})
		if got := entries(t, map[string]any{"id": source}); !slices.Equal(got, []uuid.UUID{second, first}) {
			t.Fatalf("\nwanted:\n%s, %s\ngot:\n%v", second, first, got)
		}
		moved := mcpCall[launchpadEntriesMoved](t, client, "launchpad_move", map[string]any{"id": source, "request_ids": []uuid.UUID{second}, "target_launchpad_id": target, "before_request_id": nil, "project_token": token})
		if moved.TargetLaunchpadID != target || !slices.Equal(moved.RequestIDs, []uuid.UUID{second}) {
			t.Fatalf("\nwanted:\n%s in %s\ngot:\n%v", second, target, moved)
		}
		client.refuse(t, "launchpad_move", map[string]any{"id": source, "request_ids": []uuid.UUID{first}, "before_request_id": first, "project_token": token}, "invalid_placement")
		client.refuse(t, "launchpad_move", map[string]any{"id": source, "request_ids": []uuid.UUID{}, "project_token": token}, "invalid_launchpad_request")
	})

	t.Run("should refuse a change without the project token or with a stale one", func(t *testing.T) {
		launchpadID, id := create(t, "Tokens"), uuid.New()
		for name, arguments := range map[string]map[string]any{
			"launchpad_create":           {"name": "Login"},
			"launchpad_update":           {"id": launchpadID, "name": "Login"},
			"launchpad_delete":           {"id": launchpadID},
			"launchpad_link":             {"id": launchpadID, "request_id": first},
			"launchpad_rename":           {"id": launchpadID, "request_id": first, "name": ""},
			"launchpad_unlink":           {"id": launchpadID, "request_id": first},
			"launchpad_move":             {"id": launchpadID, "request_ids": []uuid.UUID{first}},
			"launchpad_launch":           {"id": launchpadID, "raw": "", "scheme": "http"},
			"launchpad_cancel":           {"id": id},
			"launchpad_connection_open":  {"host": "127.0.0.1"},
			"launchpad_connection_close": {"id": id},
		} {
			if message := client.refuse(t, name, arguments, "invalid_arguments"); !strings.Contains(message, "project_token is required") {
				t.Fatalf("%s\nwanted:\na message naming project_token\ngot:\n%s", name, message)
			}
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		}
		for name, arguments := range map[string]map[string]any{
			"launchpad_list":            {},
			"launchpad_get":             {"id": launchpadID},
			"launchpad_search":          {},
			"launchpad_pending":         {},
			"launchpad_status":          {"id": id},
			"launchpad_connection_list": {},
			"launchpad_connection_get":  {"id": id},
		} {
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		}
	})
}

// newMCPLaunchClient connects a client to a service whose proxy listens and
// whose one launchpad is launchpadID, and returns its project token.
func newMCPLaunchClient(t *testing.T, launchpadID uuid.UUID) (*mcpTestClient, string) {
	t.Helper()
	server, _ := newLaunchConnectionServer(t, launchpadID)
	client := newMCPTestClient(t, server)
	return client, mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
}

// waitForMCPLaunch polls launchpad_status until the launch ends.
func waitForMCPLaunch(t *testing.T, client *mcpTestClient, id uuid.UUID) launchRecord {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		launch := mcpCall[launchRecord](t, client, "launchpad_status", map[string]any{"id": id})
		if launch.Status != "pending" {
			return launch
		}
		if time.Now().After(deadline) {
			t.Fatalf("\nwanted:\nlaunch %s to end\ngot:\npending", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMCPLaunchTools(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.New()
	encode := func(raw string) string { return base64.StdEncoding.EncodeToString([]byte(raw)) }

	t.Run("should return the pending launch, list it, and cancel it", func(t *testing.T) {
		t.Parallel()
		received := make(chan string, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- r.URL.Path
			<-r.Context().Done()
		}))
		defer origin.Close()
		client, token := newMCPLaunchClient(t, launchpadID)

		started := mcpCall[launchStarted](t, client, "launchpad_launch", map[string]any{
			"id": launchpadID, "scheme": "http", "project_token": token,
			"raw": encode("GET /slow HTTP/1.1\r\nHost: " + origin.Listener.Addr().String() + "\r\n\r\n"),
		})
		if started.Status != "pending" || started.LaunchID == uuid.Nil {
			t.Fatalf("\nwanted:\na pending launch\ngot:\n%v", started)
		}
		if path := <-received; path != "/slow" {
			t.Fatalf("\nwanted:\n/slow\ngot:\n%s", path)
		}
		pending := launchRecord{LaunchID: started.LaunchID, LaunchpadID: launchpadID, Status: "pending"}
		if list := mcpCall[launchList](t, client, "launchpad_pending", nil); !slices.Equal(list.Items, []launchRecord{pending}) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", pending, list.Items)
		}
		cancelled := mcpCall[launchRecord](t, client, "launchpad_cancel", map[string]any{"id": started.LaunchID, "project_token": token})
		if cancelled.Status != "cancelled" {
			t.Fatalf("\nwanted:\ncancelled\ngot:\n%v", cancelled)
		}
		if ended := waitForMCPLaunch(t, client, started.LaunchID); ended != cancelled {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", cancelled, ended)
		}
		client.refuse(t, "launchpad_cancel", map[string]any{"id": started.LaunchID, "project_token": token}, "launch_finished")
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		t.Parallel()
		client, token := newMCPLaunchClient(t, launchpadID)
		raw := encode("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		client.refuse(t, "launchpad_launch", map[string]any{"id": launchpadID, "raw": raw, "project_token": token}, "invalid_launchpad_request")
		client.refuse(t, "launchpad_launch", map[string]any{"id": uuid.New(), "raw": raw, "scheme": "http", "project_token": token}, "not_found")
		client.refuse(t, "launchpad_launch", map[string]any{"id": launchpadID, "raw": raw, "connection_id": uuid.New(), "project_token": token}, "not_found")
		message := client.refuse(t, "launchpad_launch", map[string]any{
			"id": launchpadID, "raw": raw, "target": map[string]any{"host": "127.0.0.1", "tls": true, "alpn": []string{}}, "project_token": token,
		}, "invalid_launchpad_request")
		if !strings.Contains(message, "only valid for raw launches") {
			t.Fatalf("\nwanted:\nan empty alpn refused on a normal launch\ngot:\n%s", message)
		}
		client.refuse(t, "launchpad_status", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "launchpad_connection_get", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "launchpad_connection_open", map[string]any{"host": "127.0.0.1", "sni": "x", "project_token": token}, "invalid_launch_connection_request")
	})

	t.Run("should offer the origin a different ALPN list for [], null and none", func(t *testing.T) {
		t.Parallel()
		offered := make(chan []string, 1)
		origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
		origin.TLS = &tls.Config{
			NextProtos: []string{"http/1.1"},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				offered <- hello.SupportedProtos
				return nil, nil
			},
		}
		origin.StartTLS()
		defer origin.Close()
		host, port := splitOriginAddr(t, origin.Listener.Addr().String())
		client, token := newMCPLaunchClient(t, launchpadID)

		for _, tc := range []struct {
			name string
			alpn []any // no element leaves alpn out
			want []string
		}{
			{"none", nil, []string{"http/1.1"}},
			{"null", []any{nil}, []string{"http/1.1"}},
			{"[]", []any{[]string{}}, nil},
			{"a list", []any{[]string{"foo", "http/1.1"}}, []string{"foo", "http/1.1"}},
		} {
			target := map[string]any{"host": host, "port": port, "tls": true}
			if len(tc.alpn) > 0 {
				target["alpn"] = tc.alpn[0]
			}
			started := mcpCall[launchStarted](t, client, "launchpad_launch", map[string]any{
				"id": launchpadID, "mode": "raw", "target": target, "read_timeout_ms": 5000, "project_token": token,
				"raw": encode("GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"),
			})
			if got := <-offered; !slices.Equal(got, tc.want) {
				t.Fatalf("launch with %s\nwanted:\n%v offered\ngot:\n%v", tc.name, tc.want, got)
			}
			if ended := waitForMCPLaunch(t, client, started.LaunchID); ended.Status != "completed" {
				t.Fatalf("launch with %s\nwanted:\ncompleted\ngot:\n%v", tc.name, ended)
			}

			open := maps.Clone(target)
			open["project_token"] = token
			connection := mcpCall[launchConnectionRecord](t, client, "launchpad_connection_open", open)
			if got := <-offered; !slices.Equal(got, tc.want) {
				t.Fatalf("connection with %s\nwanted:\n%v offered\ngot:\n%v", tc.name, tc.want, got)
			}
			// Only a connection opened with a list, even an empty one, reports the choice.
			if listed := len(tc.alpn) > 0 && tc.alpn[0] != nil; (connection.NegotiatedALPN != nil) != listed || (connection.ALPN != nil) != listed {
				t.Fatalf("connection with %s\nwanted:\nalpn and negotiated_alpn present: %v\ngot:\n%v", tc.name, listed, connection)
			}
		}
	})

	t.Run("should open, reuse, list, read and close a launch connection", func(t *testing.T) {
		t.Parallel()
		connections := make(chan struct{}, 4)
		origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
		origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections <- struct{}{}
			}
		}
		origin.Start()
		defer origin.Close()
		host, port := splitOriginAddr(t, origin.Listener.Addr().String())
		client, token := newMCPLaunchClient(t, launchpadID)

		opened := mcpCall[launchConnectionRecord](t, client, "launchpad_connection_open", map[string]any{"host": host, "port": port, "name": "keep", "project_token": token})
		if opened.State != "open" || opened.Name != "keep" {
			t.Fatalf("\nwanted:\nkeep, open\ngot:\n%v", opened)
		}
		for range 2 {
			started := mcpCall[launchStarted](t, client, "launchpad_launch", map[string]any{
				"id": launchpadID, "connection_id": opened.ID, "project_token": token,
				"raw": encode("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
			})
			if ended := waitForMCPLaunch(t, client, started.LaunchID); ended.Status != "completed" {
				t.Fatalf("\nwanted:\ncompleted\ngot:\n%v", ended)
			}
		}
		if got := len(connections); got != 1 {
			t.Fatalf("\nwanted:\n1 connection for both launches\ngot:\n%d", got)
		}
		if list := mcpCall[launchConnectionList](t, client, "launchpad_connection_list", nil); len(list.Items) != 1 || list.Items[0].ID != opened.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%v", opened.ID, list.Items)
		}
		closed := mcpCall[launchConnectionRecord](t, client, "launchpad_connection_close", map[string]any{"id": opened.ID, "project_token": token})
		if closed.State != "closed" || closed.Reason != "user" {
			t.Fatalf("\nwanted:\nclosed by the user\ngot:\n%v", closed)
		}
		if got := mcpCall[launchConnectionRecord](t, client, "launchpad_connection_get", map[string]any{"id": opened.ID}); got.ClosedAt == "" || got.ClosedAt != closed.ClosedAt {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", closed, got)
		}
		client.refuse(t, "launchpad_connection_close", map[string]any{"id": opened.ID, "project_token": token}, "connection_closed")
		client.refuse(t, "launchpad_launch", map[string]any{"id": launchpadID, "connection_id": opened.ID, "raw": encode("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), "project_token": token}, "connection_closed")
	})
}
