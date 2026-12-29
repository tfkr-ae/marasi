package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi"
)

func TestMCPListenerTools(t *testing.T) {
	t.Parallel()

	lifecycle := newListenerLifecycle(newListenerTestProxy(), nil)
	t.Cleanup(func() { lifecycle.Shutdown() })
	client := newMCPTestClient(t, NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "/work/scratchpad.marasi"))
	loopback := map[string]any{"address": "127.0.0.1", "port": 0}

	t.Run("should start, move and stop the proxy listener", func(t *testing.T) {
		client.refuse(t, "listener_update", loopback, "listener_inactive")
		started := mcpCall[ListenerStatus](t, client, "listener_start", loopback)
		if started.Status != ListenerActive || started.ProxyListener == nil || strings.HasSuffix(*started.ProxyListener, ":0") {
			t.Fatalf("\nwanted:\nactive on a free port\ngot:\n%+v", started)
		}
		if status := mcpCall[ListenerStatus](t, client, "listener_status", nil); *status.ProxyListener != *started.ProxyListener {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", *started.ProxyListener, *status.ProxyListener)
		}
		client.refuse(t, "listener_start", loopback, "listener_already_active")
		if moved := mcpCall[ListenerStatus](t, client, "listener_update", loopback); *moved.ProxyListener == *started.ProxyListener {
			t.Fatalf("\nwanted:\nanother port\ngot:\n%s", *moved.ProxyListener)
		}
		if stopped := mcpCall[ListenerStatus](t, client, "listener_stop", nil); stopped.Status != ListenerInactive || stopped.ProxyListener != nil {
			t.Fatalf("\nwanted:\ninactive\ngot:\n%+v", stopped)
		}
	})

	t.Run("should refuse an incomplete address before the route", func(t *testing.T) {
		client.refuse(t, "listener_start", map[string]any{"address": "127.0.0.1"}, "invalid_arguments")
		client.refuse(t, "listener_start", map[string]any{"address": "127.0.0.1", "port": 65536}, "invalid_arguments")
		client.refuse(t, "listener_start", map[string]any{"address": "", "port": 0}, "invalid_listener_request")
	})

	t.Run("should list the addresses it can bind", func(t *testing.T) {
		listed := mcpCall[listenerInterfaceList](t, client, "listener_interfaces", nil)
		if !slices.ContainsFunc(listed.Items, func(item ListenerInterface) bool { return item.Address == "127.0.0.1" }) {
			t.Fatalf("\nwanted:\n127.0.0.1 listed\ngot:\n%+v", listed)
		}
		if all := mcpCall[listenerInterfaceList](t, client, "listener_interfaces", map[string]any{"all": true}); len(all.Items) < len(listed.Items) {
			t.Fatalf("\nwanted:\nat least %d addresses\ngot:\n%d", len(listed.Items), len(all.Items))
		}
	})
}

func TestMCPControlListenerTools(t *testing.T) {
	t.Parallel()

	loopback := map[string]any{"address": "127.0.0.1", "port": 0}

	t.Run("should start, change and stop the network address through the socket", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		control := server.EnableControlAddress("", nil, io.Discard)
		t.Cleanup(func() { _ = control.Shutdown(context.Background()) })
		client := newMCPTestClient(t, server)

		client.refuse(t, "service_control_stop", nil, "listener_inactive")
		client.refuse(t, "service_control_start", map[string]any{"address": "0.0.0.0", "port": 0}, "password_required")
		client.refuse(t, "service_control_start", changed(loopback, "allowed_origins", []string{"http://a/b"}), "invalid_origin")
		started := mcpCall[ControlListenerStatus](t, client, "service_control_start", changed(loopback, "password", "first password"))
		if !started.PasswordSet || started.ControlListener == nil {
			t.Fatalf("\nwanted:\nan address with a password\ngot:\n%+v", started)
		}
		if message := client.refuse(t, "service_control_update", map[string]any{"password": " padded"}, "invalid_password"); strings.Contains(message, "padded") {
			t.Fatalf("\nwanted:\nno password in the refusal\ngot:\n%s", message)
		}
		client.refuse(t, "service_control_update", nil, "invalid_listener_request")
		opened := mcpCall[ControlListenerStatus](t, client, "service_control_update", map[string]any{"no_password": true, "allowed_origins": []string{"http://localhost:5173"}})
		if opened.PasswordSet || *opened.ControlListener != *started.ControlListener || !slices.Equal(opened.AllowedOrigins, []string{"http://localhost:5173"}) {
			t.Fatalf("\nwanted:\nthe same address, no password and one origin\ngot:\n%+v", opened)
		}
		if cleared := mcpCall[ControlListenerStatus](t, client, "service_control_update", map[string]any{"allowed_origins": []string{}}); len(cleared.AllowedOrigins) != 0 {
			t.Fatalf("\nwanted:\nno origins\ngot:\n%+v", cleared)
		}
		if stopped := mcpCall[ControlListenerStatus](t, client, "service_control_stop", nil); stopped.Status != ListenerInactive {
			t.Fatalf("\nwanted:\ninactive\ngot:\n%+v", stopped)
		}
		if status := mcpCall[ControlListenerStatus](t, client, "service_control_status", nil); status.ControlListener != nil {
			t.Fatalf("\nwanted:\nno address\ngot:\n%+v", status)
		}
	})

	const password, replacement = "old password", "new password"
	for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
		for _, change := range []struct {
			name, tool, arguments, want string
			moves                       bool
		}{
			{"changing the password", "service_control_update", `{"password":"` + replacement + `"}`, `"password_set":true`, false},
			{"moving the address", "service_control_update", `{"address":"127.0.0.1","port":0}`, `"status":"active"`, true},
			{"stopping the address", "service_control_stop", `{}`, `"status":"inactive"`, true},
		} {
			t.Run("should answer a network client "+change.name+" with "+version+", then close its connection", func(t *testing.T) {
				server := newTestServer(&marasi.Proxy{}, func() {})
				address := startMCPNetworkAddress(t, server, password)
				newCall := func(password, tool, arguments string) *http.Request {
					request := rawMCPCall(t, t.Context(), address+mcpPath, version, tool, arguments)
					request.Header.Set("Authorization", "Bearer "+password)
					return request
				}
				// A bare connection, since http.Client would close its own
				// side on Connection: close and hide what the server does.
				conn, err := net.Dial("tcp", strings.TrimPrefix(address, "http://"))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				request := newCall(password, change.tool, change.arguments)
				if err := request.Write(conn); err != nil {
					t.Fatal(err)
				}
				reader := bufio.NewReader(conn)
				response, err := http.ReadResponse(reader, request)
				if err != nil {
					t.Fatal(err)
				}
				answer, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != http.StatusOK || !response.Close || !strings.Contains(string(answer), change.want) || strings.Contains(string(answer), `"isError":true`) {
					t.Fatalf("\nwanted:\n200 with %s and Connection: close\ngot:\n%d close %v %s, %v", change.want, response.StatusCode, response.Close, answer, err)
				}
				if _, err := reader.ReadByte(); err != io.EOF {
					t.Fatalf("\nwanted:\nthe server to close the connection\ngot:\n%v", err)
				}

				send := func(password, tool string) (int, string, error) {
					client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
					response, err := client.Do(newCall(password, tool, `{}`))
					if err != nil {
						return 0, "", err
					}
					defer response.Body.Close()
					body, err := io.ReadAll(response.Body)
					return response.StatusCode, string(body), err
				}
				status, body, err := send(password, "service_status")
				if change.moves {
					if err == nil {
						t.Fatalf("\nwanted:\nnothing at the old address\ngot:\n%d %s", status, body)
					}
					return
				}
				if err != nil || status != http.StatusUnauthorized {
					t.Fatalf("\nwanted:\n401 for the old password\ngot:\n%d %s, %v", status, body, err)
				}
				if _, body, err = send(replacement, "service_control_pair"); err != nil || !strings.Contains(body, replacement) {
					t.Fatalf("\nwanted:\nthe new password to work\ngot:\n%s, %v", body, err)
				}
			})
		}
	}
}

func TestMCPServiceStop(t *testing.T) {
	t.Parallel()

	t.Run("should return the result before the instance goes away", func(t *testing.T) {
		tools, err := builtMCPTools()
		if err != nil {
			t.Fatal(err)
		}
		for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
			var service *httptest.Server
			stopped := make(chan error, 1)
			// As the instance does: stop closes the control listener once
			// the requests in flight are answered.
			server := newTestServer(&marasi.Proxy{}, func() { go func() { stopped <- service.Config.Shutdown(context.Background()) }() })
			service = httptest.NewServer(server)
			t.Cleanup(service.Close)
			client := connectMCP(t, service.URL+mcpPath, service.Client(), version, tools)
			if got := string(client.call(t, "service_stop", nil)); got != `{"status":"shutdown_in_progress"}` {
				t.Fatalf("\nwanted:\nshutdown_in_progress\ngot:\n%s", got)
			}
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("\nwanted:\nthe instance to stop\ngot:\nstill running")
			}
		}
	})
}

func TestMCPServiceRestart(t *testing.T) {
	t.Parallel()

	t.Run("should return the successor before the old instance goes away", func(t *testing.T) {
		server, _ := newRestartServer(t, newRestartListener())
		proxyListener := "127.0.0.1:8080"
		server.EnableRestart(func(context.Context, Handover) (Successor, error) {
			return Successor{Version: "21.10.2026", ProxyListener: &proxyListener}, nil
		})
		client := newMCPTestClient(t, server)
		client.refuse(t, "service_restart", map[string]any{"force": "yes"}, "invalid_arguments")
		want := restartResponse{Instance: "work", Status: "restarted", Version: "21.10.2026", ProxyListener: &proxyListener}
		got := mcpCall[restartResponse](t, client, "service_restart", nil)
		if got.ProxyListener == nil || *got.ProxyListener != proxyListener {
			t.Fatalf("\nwanted:\n%s\ngot:\n%v", proxyListener, got.ProxyListener)
		}
		got.ProxyListener = &proxyListener
		if got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
	})

	t.Run("should refuse to drop held Checkpoint items unless forced", func(t *testing.T) {
		server, lifecycle := newRestartServer(t, newRestartListener())
		server.EnableRestart(func(context.Context, Handover) (Successor, error) {
			return Successor{Version: "21.10.2026"}, nil
		})
		_, _, holdDone := startCheckpointWebSocketHold(t, lifecycle.proxy)
		waitForCheckpointItems(t, lifecycle.proxy, 1)
		client := newMCPTestClient(t, server)
		result := client.callTool(t, "service_restart", nil)
		var refusal struct {
			Error string            `json:"error"`
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal([]byte(mcpText(t, result)), &refusal); err != nil || !result.IsError || refusal.Error != "checkpoint_items_held" || len(refusal.Items) != 1 {
			t.Fatalf("\nwanted:\ncheckpoint_items_held with the item\ngot:\n%s", mcpText(t, result))
		}
		mcpCall[restartResponse](t, client, "service_restart", map[string]any{"force": true})
		drainCheckpointHold(t, holdDone)
	})
}
