package service

import (
	"bufio"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestMCPWebSocketTools(t *testing.T) {
	t.Parallel()

	upstream := make(chan marasiws.Frame, 4)
	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t, upstream)
	client, token := connectMCPTo(t, control)
	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL, "permessage-deflate; client_max_window_bits")
	t.Cleanup(func() { connection.Close() })
	upgrade, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	upgrade.Body.Close()

	var opened webSocketConnectionResponse
	deadline := time.Now().Add(5 * time.Second)
	for {
		page := mcpCall[webSocketConnectionList](t, client, "websocket_list", map[string]any{"limit": 1})
		if len(page.Items) == 1 {
			opened = page.Items[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("\nwanted:\n1 stored connection\ngot:\nnone")
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Run("should get the open connection by its id and by its pair's id", func(t *testing.T) {
		byID := mcpCall[webSocketConnectionResponse](t, client, "websocket_get", map[string]any{"connection_id": opened.ID})
		byPair := mcpCall[webSocketConnectionResponse](t, client, "traffic_websocket", map[string]any{"request_id": opened.RequestID})
		if byID.ID != opened.ID || byPair.ID != opened.ID || byID.State != "open" || byID.ClosedAt != nil || byID.Deflate == nil || byID.MessageCount != 0 {
			t.Fatalf("\nwanted:\n%s twice, open, with deflate and message_count 0\ngot:\n%+v\n%+v", opened.ID, byID, byPair)
		}
	})

	var ids []uuid.UUID
	t.Run("should inject messages the origin receives", func(t *testing.T) {
		for _, text := range []string{"first message", "second message"} {
			message := mcpCall[webSocketMessageResponse](t, client, "websocket_inject", map[string]any{
				"connection_id": opened.ID, "direction": "client", "opcode": 1, "payload": base64.StdEncoding.EncodeToString([]byte(text)), "compress": "never", "project_token": token,
			})
			if message.ConnectionID != opened.ID || string(message.Payload) != text || message.Metadata["injected"] != true {
				t.Fatalf("\nwanted:\n%q injected into %s\ngot:\n%+v", text, opened.ID, message)
			}
			ids = append(ids, message.ID)
			select {
			case frame := <-upstream:
				if string(frame.Payload) != text {
					t.Fatalf("\nwanted:\nthe origin to receive %q\ngot:\n%q", text, frame.Payload)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("\nwanted:\nthe origin to receive %q\ngot:\nnothing in 5 s", text)
			}
		}
	})

	t.Run("should page a connection's messages newest first, and search them", func(t *testing.T) {
		var first webSocketMessageList
		deadline := time.Now().Add(5 * time.Second)
		for {
			first = mcpCall[webSocketMessageList](t, client, "websocket_messages", map[string]any{"connection_id": opened.ID, "limit": 1, "cursor": nil})
			if first.NextCursor != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("\nwanted:\nboth messages stored\ngot:\n%+v", first)
			}
			time.Sleep(5 * time.Millisecond)
		}
		second := mcpCall[webSocketMessageList](t, client, "websocket_messages", map[string]any{"connection_id": opened.ID, "limit": 1, "cursor": first.NextCursor})
		if len(second.Items) != 1 || first.Items[0].ID != ids[1] || second.Items[0].ID != ids[0] {
			t.Fatalf("\nwanted:\n%s, then %s\ngot:\n%+v\n%+v", ids[1], ids[0], first, second)
		}
		found := mcpCall[webSocketMessageList](t, client, "websocket_messages", map[string]any{"connection_id": opened.ID, "q": `opcode = "text" AND payload:"first"`})
		if len(found.Items) != 1 || found.Items[0].ID != ids[0] {
			t.Fatalf("\nwanted:\nonly %s\ngot:\n%+v", ids[0], found.Items)
		}
		// The other examples in the tool's description.
		for _, query := range []string{`direction = "client" AND opcode = "text"`, `payload:"token" AND length > 100`, `regex(payload, "id=\\d+")`} {
			client.call(t, "websocket_messages", map[string]any{"connection_id": opened.ID, "q": query})
		}
	})

	t.Run("should support payload_prefix on websocket_messages, read one message in full, and report message_count", func(t *testing.T) {
		conn := mcpCall[webSocketConnectionResponse](t, client, "websocket_get", map[string]any{"connection_id": opened.ID})
		if conn.MessageCount != 2 {
			t.Fatalf("\nwanted:\nmessage_count 2\ngot:\n%d", conn.MessageCount)
		}
		prefixed := mcpCall[webSocketMessageList](t, client, "websocket_messages", map[string]any{"connection_id": opened.ID, "payload_prefix": 5})
		if len(prefixed.Items) != 2 {
			t.Fatalf("\nwanted:\n2 prefixed messages\ngot:\n%+v", prefixed)
		}
		firstItem := prefixed.Items[0]
		if string(firstItem.Payload) != "secon" || firstItem.PayloadSize == nil || *firstItem.PayloadSize != int64(len("second message")) || firstItem.PayloadTruncated == nil || !*firstItem.PayloadTruncated {
			t.Fatalf("\nwanted:\n5-byte prefix of second message with size and truncated=true\ngot:\n%+v", firstItem)
		}
		zeroPrefixed := mcpCall[webSocketMessageList](t, client, "websocket_messages", map[string]any{"connection_id": opened.ID, "payload_prefix": 0})
		if len(zeroPrefixed.Items) != 2 || len(zeroPrefixed.Items[0].Payload) != 0 || zeroPrefixed.Items[0].PayloadSize == nil || *zeroPrefixed.Items[0].PayloadSize != int64(len("second message")) || zeroPrefixed.Items[0].PayloadTruncated == nil || !*zeroPrefixed.Items[0].PayloadTruncated {
			t.Fatalf("\nwanted:\n0-byte prefix with size and truncated=true\ngot:\n%+v", zeroPrefixed.Items)
		}
		full := mcpCall[webSocketMessageResponse](t, client, "websocket_message", map[string]any{"connection_id": opened.ID, "id": ids[1]})
		if full.ID != ids[1] || full.ConnectionID != opened.ID || full.RequestID != opened.RequestID || string(full.Payload) != "second message" || full.PayloadSize != nil || full.PayloadTruncated != nil {
			t.Fatalf("\nwanted:\nfull second message without prefix fields\ngot:\n%+v", full)
		}
		// Another connection cannot read this message id.
		otherConn, otherReq := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
		t.Cleanup(func() { otherConn.Close() })
		otherUpgrade, err := http.ReadResponse(bufio.NewReader(otherConn), otherReq)
		if err != nil {
			t.Fatalf("reading second upgrade: %v", err)
		}
		otherUpgrade.Body.Close()
		var otherID uuid.UUID
		deadline := time.Now().Add(5 * time.Second)
		for {
			list := mcpCall[webSocketConnectionList](t, client, "websocket_list", map[string]any{"limit": 2})
			if len(list.Items) == 2 && list.Items[0].ID != opened.ID {
				otherID = list.Items[0].ID
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("\nwanted:\nsecond stored connection\ngot:\ntimeout")
			}
			time.Sleep(5 * time.Millisecond)
		}
		client.refuse(t, "websocket_message", map[string]any{"connection_id": otherID, "id": ids[1]}, "not_found")
		client.refuse(t, "websocket_message", map[string]any{"connection_id": opened.ID, "id": uuid.New()}, "not_found")
		client.refuse(t, "websocket_message", map[string]any{"connection_id": opened.ID, "id": ids[1], "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "websocket_messages", map[string]any{"connection_id": opened.ID, "payload_prefix": -1}, "bad_request")
	})

	t.Run("should refuse bad reads and changes", func(t *testing.T) {
		unknown := uuid.New()
		client.refuse(t, "websocket_list", map[string]any{"limit": 501}, "bad_request")
		client.refuse(t, "websocket_get", map[string]any{"connection_id": unknown}, "not_found")
		client.refuse(t, "traffic_websocket", map[string]any{"request_id": unknown}, "not_found")
		client.refuse(t, "websocket_messages", map[string]any{"connection_id": unknown}, "not_found")
		client.refuse(t, "websocket_messages", map[string]any{"connection_id": opened.ID, "q": "opcode ="}, "invalid_query")
		for _, name := range []string{"websocket_list", "websocket_get", "traffic_websocket", "websocket_messages"} {
			arguments := map[string]any{"project_token": "stale.0"}
			switch name {
			case "traffic_websocket":
				arguments["request_id"] = opened.RequestID
			case "websocket_get", "websocket_messages":
				arguments["connection_id"] = opened.ID
			}
			client.refuse(t, name, arguments, "project_changed")
		}

		client.refuse(t, "websocket_inject", map[string]any{"connection_id": opened.ID, "direction": "client", "opcode": 16, "project_token": token}, "invalid_websocket_request")
		client.refuse(t, "websocket_inject", map[string]any{"connection_id": opened.ID, "direction": "request", "opcode": 1, "project_token": token}, "invalid_arguments")
		client.refuse(t, "websocket_inject", map[string]any{"connection_id": opened.ID, "direction": "client", "opcode": 1, "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "websocket_inject", map[string]any{"connection_id": opened.ID, "direction": "client", "opcode": 1}, "invalid_arguments")
		client.refuse(t, "websocket_close", map[string]any{"connection_id": opened.ID, "code": 1005, "project_token": token}, "invalid_websocket_request")
		client.refuse(t, "websocket_close", map[string]any{"connection_id": opened.ID, "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "websocket_close", map[string]any{"connection_id": opened.ID}, "invalid_arguments")
	})

	t.Run("should close the connection, and refuse to use it afterwards", func(t *testing.T) {
		closed := mcpCall[webSocketConnectionResponse](t, client, "websocket_close", map[string]any{"connection_id": opened.ID, "code": 1001, "reason": "done", "project_token": token})
		if closed.State != "closed" || closed.CloseCode != 1001 || closed.CloseReason != "done" || closed.ClosedAt == nil {
			t.Fatalf("\nwanted:\nclosed with 1001 done\ngot:\n%+v", closed)
		}
		client.refuse(t, "websocket_close", map[string]any{"connection_id": opened.ID, "project_token": token}, "websocket_not_open")
		client.refuse(t, "websocket_inject", map[string]any{"connection_id": opened.ID, "direction": "server", "opcode": 1, "project_token": token}, "websocket_not_open")
	})
}
