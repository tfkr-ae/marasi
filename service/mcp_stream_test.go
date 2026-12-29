package service

import (
	"encoding/base64"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// connectMCPTo connects an MCP client to a running control API, and returns
// it with the open project's token.
func connectMCPTo(t *testing.T, control *httptest.Server) (*mcpTestClient, string) {
	t.Helper()
	tools, err := builtMCPTools()
	if err != nil {
		t.Fatalf("building tools: %v", err)
	}
	client := connectMCP(t, control.URL+mcpPath, control.Client(), mcpVersionStateless, tools)
	return client, mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
}

func TestMCPStreamReadTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	pair := seedTrafficPair(t, lifecycle, "GET", "events.example.com", "/feed", 200)
	var ids []uuid.UUID
	for _, payload := range []string{"data: first\n\n", "data: second\n\n", "data: third\n\n"} {
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		// Server-sent events have no flags byte, so flags is null.
		if err := lifecycle.proxy.StreamRepo.InsertStreamMessage(&domain.StreamMessage{
			ID: id, PairID: pair, Direction: domain.StreamDirectionResponse, Framing: "sse",
			Payload: []byte(payload), CreatedAt: time.Now(), Metadata: map[string]any{"seen": 1},
		}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	client := newMCPTestClient(t, server)

	t.Run("should name pair_id to an agent that passes id", func(t *testing.T) {
		want := "id is not an input of stream_messages, which takes pair_id, q, limit, cursor, project_token; pair_id is required: id of the streamed pair, from traffic_list"
		if got := client.refuse(t, "stream_messages", map[string]any{"id": uuid.New()}, "invalid_arguments"); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should page a pair's messages oldest first, starting from a null cursor", func(t *testing.T) {
		first := mcpCall[streamMessageList](t, client, "stream_messages", map[string]any{"pair_id": pair, "limit": 2, "cursor": nil})
		if len(first.Items) != 2 || first.Items[0].ID != ids[0] || first.Items[0].Flags != nil || first.NextCursor == nil {
			t.Fatalf("\nwanted:\n2 messages from %s, with no flags, and a next cursor\ngot:\n%+v", ids[0], first)
		}
		second := mcpCall[streamMessageList](t, client, "stream_messages", map[string]any{"pair_id": pair, "limit": 2, "cursor": first.NextCursor})
		if len(second.Items) != 1 || second.Items[0].ID != ids[2] || second.NextCursor != nil {
			t.Fatalf("\nwanted:\nonly %s and no next cursor\ngot:\n%+v", ids[2], second)
		}
	})

	t.Run("should list the messages that match a query", func(t *testing.T) {
		page := mcpCall[streamMessageList](t, client, "stream_messages", map[string]any{"pair_id": pair, "q": `direction = "response" AND payload:"second"`})
		if len(page.Items) != 1 || string(page.Items[0].Payload) != "data: second\n\n" {
			t.Fatalf("\nwanted:\nonly the second message\ngot:\n%+v", page.Items)
		}
		// The other examples in the tool's description.
		for _, query := range []string{`flags:* AND length > 1000`, `regex(payload, "id=\\d+")`} {
			client.call(t, "stream_messages", map[string]any{"pair_id": pair, "q": query})
		}
	})

	t.Run("should get a message with no text form", func(t *testing.T) {
		message := mcpCall[streamMessageWithText](t, client, "stream_get", map[string]any{"pair_id": pair, "id": ids[0]})
		if message.ID != ids[0] || message.Text != nil || message.Form != nil {
			t.Fatalf("\nwanted:\n%s with no text\ngot:\n%+v", ids[0], message)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "stream_messages", map[string]any{"pair_id": uuid.New()}, "not_found")
		client.refuse(t, "stream_messages", map[string]any{"pair_id": pair, "q": "payload ="}, "invalid_query")
		client.refuse(t, "stream_messages", map[string]any{"pair_id": pair, "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "stream_get", map[string]any{"pair_id": pair, "id": uuid.New()}, "not_found")
		client.refuse(t, "stream_get", map[string]any{"pair_id": pair, "id": ids[0], "form": "hex"}, "invalid_arguments")
		client.refuse(t, "stream_get", map[string]any{"pair_id": pair, "id": ids[0], "project_token": "stale.0"}, "project_changed")
	})
}

func TestMCPStreamInjectAndCancelTools(t *testing.T) {
	t.Parallel()

	f := newStreamCheckpointFixture(t)
	client, token := connectMCPTo(t, f.control)
	body, sender := io.Pipe()
	defer sender.Close()
	responses := f.call(t, body, -1)
	go func() { _, _ = sender.Write(grpcFrame([]byte("one"))) }()
	f.receive(t)
	pair := f.pairOf(t)
	response := <-responses
	defer response.Body.Close()

	t.Run("should inject a base64 payload the origin receives", func(t *testing.T) {
		message := mcpCall[streamMessageResponse](t, client, "stream_inject", map[string]any{
			"pair_id": pair, "direction": "request", "payload": base64.StdEncoding.EncodeToString([]byte("injected")), "compress": "never", "project_token": token,
		})
		if message.PairID != pair || message.Metadata["injected"] != true || message.Flags == nil {
			t.Fatalf("\nwanted:\nan injected message of %s with flags\ngot:\n%+v", pair, message)
		}
		if got := f.receive(t); string(got) != "injected" {
			t.Fatalf("\nwanted:\nthe origin to receive %q\ngot:\n%q", "injected", got)
		}
	})

	t.Run("should inject protoscope text, encoded", func(t *testing.T) {
		client.call(t, "stream_inject", map[string]any{
			"pair_id": pair, "direction": "request", "text": `1:LEN {"hi"}`, "form": "protoscope", "project_token": token,
		})
		if got := f.receive(t); string(got) != "\x0a\x02hi" {
			t.Fatalf("\nwanted:\nthe origin to receive %q\ngot:\n%q", "\x0a\x02hi", got)
		}
	})

	t.Run("should refuse a bad injection, and a missing or stale project token", func(t *testing.T) {
		inject := func(changes map[string]any) map[string]any {
			arguments := map[string]any{"pair_id": pair, "direction": "request", "payload": "", "project_token": token}
			for name, value := range changes {
				arguments[name] = value
			}
			return arguments
		}
		client.refuse(t, "stream_inject", inject(map[string]any{"direction": "client"}), "invalid_arguments")
		client.refuse(t, "stream_inject", inject(map[string]any{"text": "both"}), "invalid_stream_request")
		client.refuse(t, "stream_inject", inject(map[string]any{"pair_id": uuid.New()}), "not_found")
		client.refuse(t, "stream_inject", inject(map[string]any{"project_token": "stale.0"}), "project_changed")
		client.refuse(t, "stream_inject", map[string]any{"pair_id": pair, "direction": "request", "payload": ""}, "invalid_arguments")
		client.refuse(t, "stream_cancel", map[string]any{"pair_id": pair, "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "stream_cancel", map[string]any{"pair_id": pair}, "invalid_arguments")
		client.refuse(t, "stream_cancel", map[string]any{"pair_id": uuid.New(), "project_token": token}, "not_found")
	})

	t.Run("should cancel the running call, and refuse to inject into it afterwards", func(t *testing.T) {
		cancelled := mcpCall[streamCancelResponse](t, client, "stream_cancel", map[string]any{"pair_id": pair, "project_token": token})
		if cancelled.PairID != pair || !cancelled.Cancelled {
			t.Fatalf("\nwanted:\n%s cancelled\ngot:\n%+v", pair, cancelled)
		}
		// The client sees the reset only once the call has ended.
		if _, err := io.ReadAll(response.Body); err == nil {
			t.Fatal("\nwanted:\nthe client's stream to be reset\ngot:\nits normal end")
		}
		arguments := map[string]any{"pair_id": pair, "direction": "request", "payload": "", "project_token": token}
		deadline := time.Now().Add(5 * time.Second)
		for {
			result := client.callTool(t, "stream_inject", arguments)
			if text := mcpText(t, result); result.IsError && strings.Contains(text, "stream_not_open") {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("\nwanted:\nstream_not_open\ngot:\n%s", text)
			}
			time.Sleep(10 * time.Millisecond)
		}
		client.refuse(t, "stream_inject", arguments, "stream_not_open")
	})
}
