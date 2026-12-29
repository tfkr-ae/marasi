package service

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/tfkr-ae/marasi/domain"
)

func TestMCPCheckpointTools(t *testing.T) {
	t.Parallel()

	server, proxy := newCheckpointServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}

	t.Run("should switch each kind of intercept", func(t *testing.T) {
		if got := mcpCall[checkpointListOutput](t, client, "checkpoint_websocket_intercept", with(map[string]any{"websocket_intercept": true})); !got.WebsocketIntercept || got.Intercept {
			t.Fatalf("\nwanted:\nonly WebSocket intercept on\ngot:\n%+v", got)
		}
		if got := mcpCall[checkpointListOutput](t, client, "checkpoint_stream_intercept", with(map[string]any{"stream_intercept": true})); !got.StreamIntercept {
			t.Fatalf("\nwanted:\nstream intercept on\ngot:\n%+v", got)
		}
		if got := mcpCall[checkpointListOutput](t, client, "checkpoint_intercept", with(map[string]any{"intercept": true})); !got.Intercept || !got.Enabled || got.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\nHTTP intercept on\ngot:\n%+v", got)
		}
	})

	t.Run("should get a held request, forward it edited, and drop its response", func(t *testing.T) {
		pair, id, result := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		listed := mcpCall[checkpointListOutput](t, client, "checkpoint_list", with(map[string]any{"kind": "http"}))
		if len(listed.Items) != 1 || listed.Items[0].ID != id || listed.Items[0].Type != "request" {
			t.Fatalf("\nwanted:\nthe held request %s\ngot:\n%+v", id, listed.Items)
		}
		if other := mcpCall[checkpointListOutput](t, client, "checkpoint_list", map[string]any{"kind": "stream"}); len(other.Items) != 0 {
			t.Fatalf("\nwanted:\nno stream items\ngot:\n%+v", other.Items)
		}
		item := mcpCall[checkpointItemOutput](t, client, "checkpoint_get", map[string]any{"id": id})
		if !strings.HasPrefix(string(item.Raw), "GET https://marasi.app HTTP/1.1\r\n") {
			t.Fatalf("\nwanted:\nthe raw request\ngot:\n%q", item.Raw)
		}
		edited := []byte(strings.Replace(string(item.Raw), "marasi.app ", "marasi.app/edited ", 1))
		after := mcpCall[checkpointListOutput](t, client, "checkpoint_forward", with(map[string]any{"id": id, "raw": edited}))
		if len(after.Items) != 0 {
			t.Fatalf("\nwanted:\nnothing held\ngot:\n%+v", after.Items)
		}
		if err := receiveCheckpointHold(t, result); err != nil {
			t.Fatal(err)
		}
		if pair.Request.URL.Path != "/edited" {
			t.Fatalf("\nwanted:\n/edited\ngot:\n%s", pair.Request.URL.Path)
		}

		id, result = startCheckpointHTTPResponseHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		if item := mcpCall[checkpointItemOutput](t, client, "checkpoint_get", map[string]any{"id": id}); item.Type != "response" {
			t.Fatalf("\nwanted:\na response\ngot:\n%+v", item)
		}
		mcpCall[checkpointListOutput](t, client, "checkpoint_drop", with(map[string]any{"id": id}))
		if err := receiveCheckpointHold(t, result); err != errHoldDropped {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", errHoldDropped, err)
		}
	})

	t.Run("should show a held WebSocket message, and count what a bulk call resolved", func(t *testing.T) {
		message, id, result := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		item := mcpCall[checkpointItemOutput](t, client, "checkpoint_get", map[string]any{"id": id})
		if item.Type != "websocket" || string(item.Payload) != "held" || item.Opcode != 1 || item.ConnectionID != message.ConnectionID {
			t.Fatalf("\nwanted:\nthe held text message\ngot:\n%+v", item)
		}
		mcpCall[checkpointListOutput](t, client, "checkpoint_forward", with(map[string]any{"id": id, "payload": []byte("changed"), "opcode": 2}))
		if err := receiveCheckpointHold(t, result); err != nil {
			t.Fatal(err)
		}
		if string(message.Payload) != "changed" || message.Opcode != 2 {
			t.Fatalf("\nwanted:\nchanged, opcode 2\ngot:\n%q, opcode %d", message.Payload, message.Opcode)
		}

		_, first, firstResult := startCheckpointHTTPHold(t, proxy)
		_, second, secondResult := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		if got := mcpCall[checkpointBulkResult](t, client, "checkpoint_bulk_forward", with(map[string]any{"ids": []uuid.UUID{first, uuid.New()}})); got != (checkpointBulkResult{Done: 1, Gone: 1}) {
			t.Fatalf("\nwanted:\n1 done, 1 gone\ngot:\n%+v", got)
		}
		if got := mcpCall[checkpointBulkResult](t, client, "checkpoint_bulk_drop", with(map[string]any{"ids": []uuid.UUID{second}})); got != (checkpointBulkResult{Done: 1}) {
			t.Fatalf("\nwanted:\n1 done\ngot:\n%+v", got)
		}
		if err := receiveCheckpointHold(t, firstResult); err != nil {
			t.Fatal(err)
		}
		if err := receiveCheckpointHold(t, secondResult); err != errHoldDropped {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", errHoldDropped, err)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "checkpoint_get", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "checkpoint_drop", with(map[string]any{"id": uuid.New()}), "not_found")
		client.refuse(t, "checkpoint_bulk_drop", with(map[string]any{"ids": []uuid.UUID{}}), "invalid_checkpoint_request")

		_, id, result := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		client.refuse(t, "checkpoint_forward", with(map[string]any{"id": id, "payload": []byte("not for HTTP")}), "invalid_checkpoint_request")
		mcpCall[checkpointListOutput](t, client, "checkpoint_drop", with(map[string]any{"id": id}))
		drainCheckpointHold(t, result)
	})
}

func TestMCPCheckpointStreamTools(t *testing.T) {
	t.Parallel()

	tools, err := builtMCPTools()
	if err != nil {
		t.Fatal(err)
	}
	f := newStreamCheckpointFixture(t)
	client := connectMCP(t, f.control.URL+mcpPath, f.control.Client(), mcpVersionStateless, tools)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}
	mcpCall[checkpointListOutput](t, client, "checkpoint_stream_intercept", with(map[string]any{"stream_intercept": true}))
	body, sender := io.Pipe()
	defer sender.Close()
	responses := f.call(t, body, -1)
	go func() { _, _ = sender.Write(grpcFrame([]byte{0x08, 0x96, 0x01})) }()

	t.Run("should read a held stream message as text and forward it edited", func(t *testing.T) {
		held := f.held(t, 1)[0]
		item := mcpCall[checkpointItemOutput](t, client, "checkpoint_get", map[string]any{"id": held.ID, "form": "protoscope"})
		if item.Type != "stream" || item.Text == nil || *item.Text != "1:VARINT 150\n" || item.Form == nil || *item.Form != "protoscope" || item.PairID != held.PairID {
			t.Fatalf("\nwanted:\nthe message as protoscope text\ngot:\n%+v", item)
		}
		client.refuse(t, "checkpoint_get", map[string]any{"id": held.ID, "form": "named"}, "no_protobuf_schema")
		mcpCall[checkpointListOutput](t, client, "checkpoint_forward", with(map[string]any{"id": held.ID, "text": "1:VARINT 5\n", "form": "protoscope"}))
		if got := f.receive(t); string(got) != "\x08\x05" {
			t.Fatalf("\nwanted:\n0805\ngot:\n%x", got)
		}
	})

	t.Run("should show a held trailer block and forward it edited", func(t *testing.T) {
		reply := f.held(t, 1)[0]
		mcpCall[checkpointListOutput](t, client, "checkpoint_forward", with(map[string]any{"id": reply.ID}))
		sender.Close()
		held := f.heldTrailers(t, 1)[0]
		listed := mcpCall[checkpointListOutput](t, client, "checkpoint_list", map[string]any{"kind": "trailer"})
		if len(listed.Items) != 1 || listed.Items[0].ID != held.ID || !strings.Contains(strings.ToLower(string(listed.Items[0].Raw)), "grpc-status: 0") {
			t.Fatalf("\nwanted:\nthe trailers with grpc-status 0\ngot:\n%+v", listed.Items)
		}
		mcpCall[checkpointListOutput](t, client, "checkpoint_forward", with(map[string]any{"id": held.ID, "raw": []byte("grpc-status: 7\r\n")}))
		response := <-responses
		if _, err := io.ReadAll(response.Body); err != nil {
			t.Fatal(err)
		}
		if got := response.Trailer.Get("Grpc-Status"); got != "7" {
			t.Fatalf("\nwanted:\ngrpc-status 7\ngot:\n%q", got)
		}
	})
}

func TestMCPCheckpointScriptTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}
	const script = "function interceptRequest(request) return request:path() == '/held' end\n"

	t.Run("should update, approve, switch off and reset the script", func(t *testing.T) {
		if got := mcpCall[checkpointScriptResponse](t, client, "checkpoint_script_get", nil); !got.IsDefault || !got.Enabled {
			t.Fatalf("\nwanted:\nthe enabled default script\ngot:\n%+v", got)
		}
		updated := mcpCall[checkpointScriptResponse](t, client, "checkpoint_script_update", with(map[string]any{"lua_content": script}))
		if updated.IsDefault || updated.LuaContent != script || updated.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\nthe new script, ready\ngot:\n%+v", updated)
		}
		client.refuse(t, "checkpoint_script_approve", with(map[string]any{"digest": strings.Repeat("0", 64)}), "checkpoint_script_changed")
		if got := mcpCall[checkpointScriptResponse](t, client, "checkpoint_script_approve", with(map[string]any{"digest": updated.Digest})); got.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\nready\ngot:\n%+v", got)
		}
		if got := mcpCall[checkpointScriptResponse](t, client, "checkpoint_enable", with(map[string]any{"enabled": false})); got.Enabled {
			t.Fatalf("\nwanted:\nthe script off\ngot:\n%+v", got)
		}
		if got := mcpCall[checkpointScriptResponse](t, client, "checkpoint_script_reset", with(map[string]any{})); !got.IsDefault {
			t.Fatalf("\nwanted:\nthe default script\ngot:\n%+v", got)
		}
	})

	t.Run("should hold nothing while Checkpoint is off, even with intercept on", func(t *testing.T) {
		mcpCall[checkpointListOutput](t, client, "checkpoint_intercept", with(map[string]any{"intercept": true}))
		mcpCall[checkpointScriptResponse](t, client, "checkpoint_enable", with(map[string]any{"enabled": false}))
		_, _, result := startCheckpointHTTPHold(t, lifecycle.proxy)
		if err := receiveCheckpointHold(t, result); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("should refuse a script that does not compile", func(t *testing.T) {
		client.refuse(t, "checkpoint_script_update", with(map[string]any{"lua_content": "function ("}), "lua_error")
	})
}

func TestMCPCheckpointProjectSwitch(t *testing.T) {
	t.Parallel()

	server, lifecycle, dir, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	with := func(arguments map[string]any) map[string]any {
		arguments["project_token"] = token
		return arguments
	}
	mcpCall[checkpointListOutput](t, client, "checkpoint_intercept", with(map[string]any{"intercept": true}))
	_, first, firstResult := startCheckpointHTTPHold(t, lifecycle.proxy)
	_, second, secondResult := startCheckpointHTTPHold(t, lifecycle.proxy)
	waitForCheckpointItems(t, lifecycle.proxy, 2)
	opened := make(chan error, 1)
	go func() {
		opened <- lifecycle.Open(t.Context(), canonicalProjectPath(t, filepath.Join(dir, "next.marasi")))
	}()
	waitForProjectPause(t, lifecycle)

	t.Run("should list, get and resolve held items while a project switch waits for them", func(t *testing.T) {
		if got := mcpCall[checkpointListOutput](t, client, "checkpoint_list", with(map[string]any{})); len(got.Items) != 2 {
			t.Fatalf("\nwanted:\n2 held items\ngot:\n%+v", got.Items)
		}
		mcpCall[checkpointItemOutput](t, client, "checkpoint_get", with(map[string]any{"id": first}))
		mcpCall[checkpointListOutput](t, client, "checkpoint_intercept", with(map[string]any{"intercept": false}))
		mcpCall[checkpointListOutput](t, client, "checkpoint_forward", with(map[string]any{"id": first}))
		select {
		case err := <-opened:
			t.Fatalf("\nwanted:\nthe switch to wait for the second item\ngot:\n%v", err)
		default:
		}
		mcpCall[checkpointBulkResult](t, client, "checkpoint_bulk_drop", with(map[string]any{"ids": []uuid.UUID{second}}))
		if err := receiveCheckpointHold(t, firstResult); err != nil {
			t.Fatal(err)
		}
		if err := receiveCheckpointHold(t, secondResult); err != errHoldDropped {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", errHoldDropped, err)
		}
		if err := receiveCheckpointHold(t, opened); err != nil {
			t.Fatalf("opening the next project: %v", err)
		}
	})

	for name, arguments := range map[string]map[string]any{
		"checkpoint_forward":             {"id": first},
		"checkpoint_drop":                {"id": first},
		"checkpoint_bulk_forward":        {"ids": []uuid.UUID{first}},
		"checkpoint_bulk_drop":           {"ids": []uuid.UUID{first}},
		"checkpoint_intercept":           {"intercept": true},
		"checkpoint_websocket_intercept": {"websocket_intercept": true},
		"checkpoint_stream_intercept":    {"stream_intercept": true},
		"checkpoint_script_update":       {"lua_content": "x = 1"},
		"checkpoint_script_approve":      {"digest": strings.Repeat("0", 64)},
		"checkpoint_script_reset":        {},
		"checkpoint_enable":              {"enabled": false},
	} {
		t.Run("should refuse "+name+" with a missing or stale token", func(t *testing.T) {
			client.refuse(t, name, arguments, "invalid_arguments")
			client.refuse(t, name, with(arguments), "project_changed")
		})
	}
}
