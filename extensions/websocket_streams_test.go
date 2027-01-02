package extensions

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoschema"
	"github.com/tfkr-ae/marasi/stream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

type wsStreamsMockProxy struct {
	*mockProxyService
	repo    *db.Repository
	schemas stream.ProtoSchemas
}

func (p *wsStreamsMockProxy) GetTrafficRepo() (domain.TrafficRepository, error) {
	return p.repo, nil
}

func (p *wsStreamsMockProxy) GetWebSocketRepo() (domain.WebSocketRepository, error) {
	return p.repo, nil
}

func (p *wsStreamsMockProxy) GetStreamRepo() (domain.StreamRepository, error) {
	return p.repo, nil
}

func (p *wsStreamsMockProxy) ProtoSchemas() stream.ProtoSchemas {
	return p.schemas
}

func newTestSQLiteRepo(t *testing.T) *db.Repository {
	t.Helper()
	conn, err := db.New(filepath.Join(t.TempDir(), "test.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	repo := db.NewProxyRepo(conn)
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func newEchoProtoSchemaIndex(t *testing.T) stream.ProtoSchemas {
	t.Helper()
	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("echo.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("Ping"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:     proto.String("name"),
						Number:   proto.Int32(1),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						JsonName: proto.String("name"),
					},
				},
			},
			{
				Name: proto.String("Pong"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:     proto.String("reply"),
						Number:   proto.Int32(1),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						JsonName: proto.String("reply"),
					},
				},
			},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{
			{
				Name: proto.String("Echo"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{
						Name:       proto.String("Say"),
						InputType:  proto.String(".test.Ping"),
						OutputType: proto.String(".test.Pong"),
					},
				},
			},
		},
	}
	raw, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{fd}})
	if err != nil {
		t.Fatalf("marshal descriptor set: %v", err)
	}
	schema, err := protoschema.Compile(domain.ProtoSchema{
		Name:          "echo",
		DescriptorSet: raw,
		AddedAt:       time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("protoschema.Compile: %v", err)
	}
	return protoschema.NewIndex([]*protoschema.Schema{schema})
}

func mustUUIDv7(t *testing.T) uuid.UUID {
	t.Helper()
	// Sleep 1ms between calls when strict ordering matters.
	time.Sleep(2 * time.Millisecond)
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid.NewV7: %v", err)
	}
	return id
}

func TestWebSocketLuaAPI(t *testing.T) {
	t.Parallel()

	repo := newTestSQLiteRepo(t)
	req1 := mustUUIDv7(t)
	req2 := mustUUIDv7(t)
	for i, reqID := range []uuid.UUID{req1, req2} {
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          reqID,
			Scheme:      "wss",
			Method:      "GET",
			Host:        "ws.example.com",
			Path:        "/chat",
			Raw:         []byte("GET /chat HTTP/1.1\r\nHost: ws.example.com\r\n\r\n"),
			RequestedAt: time.Date(2026, 12, 20, 10, i, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	conn1 := mustUUIDv7(t)
	closedAt := time.Date(2026, 12, 20, 10, 5, 0, 123000000, time.UTC)
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID:                conn1,
		RequestID:         req1,
		State:             "closed",
		Transport:         "wss",
		Host:              "ws.example.com",
		Path:              "/chat?room=1",
		StartedAt:         time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
		ClosedAt:          &closedAt,
		CloseCode:         1000,
		CloseReason:       "bye",
		Deflate:           &domain.WebSocketDeflate{ServerNoContextTakeover: true, ClientNoContextTakeover: false, ServerMaxWindowBits: 15, ClientMaxWindowBits: 12},
		RemovedExtensions: []string{"x-custom"},
	}); err != nil {
		t.Fatalf("InsertConnection conn1: %v", err)
	}

	conn2 := mustUUIDv7(t)
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID:        conn2,
		RequestID: req2,
		State:     "open",
		Transport: "ws",
		Host:      "ws.example.com",
		Path:      "/live",
		StartedAt: time.Date(2026, 12, 20, 10, 1, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("InsertConnection conn2: %v", err)
	}

	allBytes := make([]byte, 256)
	for i := range allBytes {
		allBytes[i] = byte(i)
	}
	msg1 := mustUUIDv7(t)
	msg2 := mustUUIDv7(t)
	msg3 := mustUUIDv7(t)
	msgOther := mustUUIDv7(t)

	for _, m := range []*domain.WebSocketMessage{
		{
			ID: msg1, ConnectionID: conn1, RequestID: req1,
			Direction: "client", Opcode: 1, FrameCount: 1, Compressed: false,
			Payload: []byte("hello world token123"), IsBinary: false,
			CreatedAt: time.Date(2026, 12, 20, 10, 0, 1, 0, time.UTC),
			Metadata:  map[string]any{"tag": "greet"},
		},
		{
			ID: msg2, ConnectionID: conn1, RequestID: req1,
			Direction: "server", Opcode: 2, FrameCount: 2, Compressed: true,
			Payload: allBytes, IsBinary: true,
			CreatedAt: time.Date(2026, 12, 20, 10, 0, 2, 0, time.UTC),
			Metadata:  map[string]any{"kind": "binary"},
		},
		{
			ID: msg3, ConnectionID: conn1, RequestID: req1,
			Direction: "client", Opcode: 1, FrameCount: 1, Compressed: false,
			Payload: []byte("second client message"), IsBinary: false,
			CreatedAt: time.Date(2026, 12, 20, 10, 0, 3, 0, time.UTC),
			Metadata:  map[string]any{},
		},
		{
			ID: msgOther, ConnectionID: conn2, RequestID: req2,
			Direction: "server", Opcode: 1, FrameCount: 1, Compressed: false,
			Payload: []byte("other connection"), IsBinary: false,
			CreatedAt: time.Date(2026, 12, 20, 10, 1, 1, 0, time.UTC),
		},
	} {
		if err := repo.InsertMessage(m); err != nil {
			t.Fatalf("InsertMessage: %v", err)
		}
	}

	rt, baseProxy := newPackagedTestRuntime(t, "tfkr/ws-reader")
	proxy := &wsStreamsMockProxy{mockProxyService: baseProxy, repo: repo}
	err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
		PackageID: "tfkr/ws-reader",
		RoutesLua: strPtr(`
return {
	list = {
		readonly = true,
		handler = function(input)
			return marasi:websocket():list(input.opts)
		end,
	},
	get = {
		readonly = true,
		handler = function(input)
			return marasi:websocket():get(input.id)
		end,
	},
	get_by_request = {
		readonly = true,
		handler = function(input)
			return marasi:websocket():get_by_request(input.request_id)
		end,
	},
	messages = {
		readonly = true,
		handler = function(input)
			local page = marasi:websocket():messages(input.id, input.opts)
			for _, m in ipairs(page.items) do
				m.payload_b64 = marasi.bytes(m.payload)
				m.payload_len = #m.payload
				m.payload = nil
			end
			return page
		end,
	},
	message = {
		readonly = true,
		handler = function(input)
			local m = marasi:websocket():message(input.connection_id, input.message_id)
			m.payload_b64 = marasi.bytes(m.payload)
			m.payload_len = #m.payload
			m.payload = nil
			return m
		end,
	},
}
`),
		Index: &domain.ExtensionIndex{
			Hooks: []domain.ExtensionHook{},
			Routes: map[string]domain.ExtensionIndexRoute{
				"list":           {ReadOnly: true},
				"get":            {ReadOnly: true},
				"get_by_request": {ReadOnly: true},
				"messages":       {ReadOnly: true},
				"message":        {ReadOnly: true},
			},
		},
		Permissions:        []domain.ExtensionPermission{domain.PermissionTrafficRead},
		GrantedPermissions: []domain.ExtensionPermission{domain.PermissionTrafficRead},
	})
	if err != nil {
		t.Fatalf("PreparePackage: %v", err)
	}

	callJSON := func(t *testing.T, route string, input map[string]any) map[string]any {
		t.Helper()
		res, err := rt.CallRoute(context.Background(), route, input)
		if err != nil {
			t.Fatalf("CallRoute %s: %v", route, err)
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("marshal %s: %v", route, err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", route, err)
		}
		return out
	}

	t.Run("should paginate websocket:list newest first and expose all connection fields", func(t *testing.T) {
		p1 := callJSON(t, "list", map[string]any{"opts": map[string]any{"limit": 1}})
		items1 := p1["items"].([]any)
		if len(items1) != 1 {
			t.Fatalf("wanted 1 item, got %d", len(items1))
		}
		c2 := items1[0].(map[string]any)
		if c2["id"] != conn2.String() || c2["request_id"] != req2.String() || c2["state"] != "open" || c2["transport"] != "ws" || c2["message_count"] != float64(1) {
			t.Fatalf("unexpected conn2: %#v", c2)
		}
		if _, hasClosed := c2["closed_at"]; hasClosed {
			t.Fatalf("open connection should omit closed_at (nil in Lua), got %#v", c2["closed_at"])
		}
		cursor, _ := p1["next_cursor"].(string)
		if cursor != conn2.String() {
			t.Fatalf("wanted next_cursor=%s, got %q", conn2, cursor)
		}

		p2 := callJSON(t, "list", map[string]any{"opts": map[string]any{"limit": 1, "cursor": cursor}})
		items2 := p2["items"].([]any)
		if len(items2) != 1 {
			t.Fatalf("wanted 1 item on page 2, got %d", len(items2))
		}
		c1 := items2[0].(map[string]any)
		if c1["id"] != conn1.String() || c1["state"] != "closed" || c1["close_code"] != float64(1000) || c1["close_reason"] != "bye" || c1["message_count"] != float64(3) {
			t.Fatalf("unexpected conn1: %#v", c1)
		}
		if c1["closed_at"] != "2026-12-20T10:05:00.123Z" {
			t.Fatalf("wanted UTC RFC3339Nano closed_at, got %#v", c1["closed_at"])
		}
		deflate := c1["deflate"].(map[string]any)
		if deflate["server_no_context_takeover"] != true || deflate["client_max_window_bits"] != float64(12) {
			t.Fatalf("unexpected deflate: %#v", deflate)
		}
		if removed := c1["removed_extensions"].([]any); len(removed) != 1 || removed[0] != "x-custom" {
			t.Fatalf("unexpected removed_extensions: %#v", removed)
		}
		if p2["next_cursor"] != nil {
			t.Fatalf("wanted nil next_cursor on last page, got %#v", p2["next_cursor"])
		}
	})

	t.Run("should get by connection id and by request id, and error on missing", func(t *testing.T) {
		got := callJSON(t, "get", map[string]any{"id": conn1.String()})
		if got["id"] != conn1.String() || got["host"] != "ws.example.com" || got["path"] != "/chat?room=1" {
			t.Fatalf("unexpected get: %#v", got)
		}
		byReq := callJSON(t, "get_by_request", map[string]any{"request_id": req1.String()})
		if byReq["id"] != conn1.String() {
			t.Fatalf("unexpected get_by_request: %#v", byReq)
		}
		if _, err := rt.CallRoute(context.Background(), "get", map[string]any{"id": uuid.NewString()}); err == nil {
			t.Fatal("expected error for missing connection")
		}
		if _, err := rt.CallRoute(context.Background(), "get_by_request", map[string]any{"request_id": uuid.NewString()}); err == nil {
			t.Fatal("expected error for missing request_id")
		}
	})

	t.Run("should paginate, filter by direction and query, apply payload_prefix, and read full binary message", func(t *testing.T) {
		// Pagination (newest first: msg3, msg2, msg1)
		p1 := callJSON(t, "messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"limit": 2}})
		items1 := p1["items"].([]any)
		if len(items1) != 2 || items1[0].(map[string]any)["id"] != msg3.String() || items1[1].(map[string]any)["id"] != msg2.String() {
			t.Fatalf("unexpected messages page 1: %#v", items1)
		}
		if items1[0].(map[string]any)["request_id"] != req1.String() {
			t.Fatalf("expected request_id populated on list item: %#v", items1[0])
		}
		p2 := callJSON(t, "messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"limit": 2, "cursor": p1["next_cursor"]}})
		items2 := p2["items"].([]any)
		if len(items2) != 1 || items2[0].(map[string]any)["id"] != msg1.String() || p2["next_cursor"] != nil {
			t.Fatalf("unexpected messages page 2: %#v", p2)
		}

		// Direction filter + query filter (including OR precedence safety)
		dirOnly := callJSON(t, "messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"direction": "server"}})
		if items := dirOnly["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != msg2.String() {
			t.Fatalf("direction=server: %#v", items)
		}
		combined := callJSON(t, "messages", map[string]any{
			"id": conn1.String(),
			"opts": map[string]any{
				"direction": "client",
				"query":     `opcode = "text" OR opcode = "binary"`,
			},
		})
		if items := combined["items"].([]any); len(items) != 2 {
			t.Fatalf("direction=client AND (text OR binary) should return 2 client messages, got %#v", items)
		}
		textSearch := callJSON(t, "messages", map[string]any{
			"id":   conn1.String(),
			"opts": map[string]any{"q": `payload:"token123"`},
		})
		if items := textSearch["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != msg1.String() {
			t.Fatalf("q text search: %#v", items)
		}

		// payload_prefix caps bytes and adds payload_size + payload_truncated
		prefixed := callJSON(t, "messages", map[string]any{
			"id":   conn1.String(),
			"opts": map[string]any{"direction": "server", "payload_prefix": 8},
		})
		prefItem := prefixed["items"].([]any)[0].(map[string]any)
		if prefItem["payload_len"] != float64(8) || prefItem["payload_size"] != float64(256) || prefItem["payload_truncated"] != true {
			t.Fatalf("unexpected payload_prefix item: %#v", prefItem)
		}
		decodedPref, err := base64.StdEncoding.DecodeString(prefItem["payload_b64"].(string))
		if err != nil || !bytes.Equal(decodedPref, allBytes[:8]) {
			t.Fatalf("payload_prefix bytes mismatch: %x (%v)", decodedPref, err)
		}

		// Full binary payload via websocket:message
		full := callJSON(t, "message", map[string]any{"connection_id": conn1.String(), "message_id": msg2.String()})
		if full["payload_len"] != float64(256) || full["is_binary"] != true || full["compressed"] != true || full["frame_count"] != float64(2) {
			t.Fatalf("unexpected full message: %#v", full)
		}
		if _, hasSize := full["payload_size"]; hasSize {
			t.Fatalf("full message should not carry payload_size: %#v", full)
		}
		decodedFull, err := base64.StdEncoding.DecodeString(full["payload_b64"].(string))
		if err != nil || !bytes.Equal(decodedFull, allBytes) {
			t.Fatalf("full binary payload mismatch: len=%d err=%v", len(decodedFull), err)
		}

		// Cross-connection message id must fail
		if _, err := rt.CallRoute(context.Background(), "message", map[string]any{"connection_id": conn1.String(), "message_id": msgOther.String()}); err == nil {
			t.Fatal("expected error when message belongs to another connection")
		}
		// Unknown connection id must fail
		if _, err := rt.CallRoute(context.Background(), "messages", map[string]any{"id": uuid.NewString()}); err == nil {
			t.Fatal("expected error for unknown connection id")
		}
	})

	t.Run("should validate option bounds and types", func(t *testing.T) {
		badCalls := []struct {
			route string
			input map[string]any
		}{
			{"list", map[string]any{"opts": map[string]any{"limit": 0}}},
			{"list", map[string]any{"opts": map[string]any{"limit": 501}}},
			{"list", map[string]any{"opts": map[string]any{"cursor": "not-a-uuid"}}},
			{"list", map[string]any{"opts": map[string]any{"unknown": true}}},
			{"messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"direction": "request"}}},
			{"messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"payload_prefix": -1}}},
			{"messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"limit": 501}}},
			{"messages", map[string]any{"id": conn1.String(), "opts": map[string]any{"unknown": 1}}},
			{"get", map[string]any{"id": "not-a-uuid"}},
		}
		for _, tc := range badCalls {
			if _, err := rt.CallRoute(context.Background(), tc.route, tc.input); err == nil {
				t.Errorf("%s(%v): expected argument error, got nil", tc.route, tc.input)
			}
		}
	})
}

func TestStreamsLuaAPI(t *testing.T) {
	t.Parallel()

	repo := newTestSQLiteRepo(t)
	grpcPair := mustUUIDv7(t)
	ssePair := mustUUIDv7(t)
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID:          grpcPair,
		Scheme:      "https",
		Method:      "POST",
		Host:        "grpc.example.com",
		Path:        "/test.Echo/Say",
		Raw:         []byte("POST /test.Echo/Say HTTP/2\r\n:authority: grpc.example.com\r\ncontent-type: application/grpc+proto\r\n\r\n"),
		RequestedAt: time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("InsertRequest grpc: %v", err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID:          grpcPair,
		Status:      "200 OK",
		StatusCode:  200,
		ContentType: "application/grpc+proto",
		Raw:         []byte("HTTP/2 200\r\ncontent-type: application/grpc+proto\r\n\r\n"),
		RespondedAt: time.Date(2026, 12, 20, 11, 0, 1, 0, time.UTC),
	}); err != nil {
		t.Fatalf("InsertResponse grpc: %v", err)
	}
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID:          ssePair,
		Scheme:      "https",
		Method:      "GET",
		Host:        "sse.example.com",
		Path:        "/events",
		Raw:         []byte("GET /events HTTP/1.1\r\nHost: sse.example.com\r\n\r\n"),
		RequestedAt: time.Date(2026, 12, 20, 11, 1, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("InsertRequest sse: %v", err)
	}

	flagsZero := uint8(0)
	flagsOne := uint8(1)
	gMsg1 := mustUUIDv7(t)
	gMsg2 := mustUUIDv7(t)
	gMsgUndecoded := mustUUIDv7(t)
	sseMsg := mustUUIDv7(t)

	for _, m := range []*domain.StreamMessage{
		{
			ID: gMsg1, PairID: grpcPair, Direction: domain.StreamDirectionRequest,
			Framing: "grpc", Flags: &flagsZero,
			Payload:   []byte{0x0a, 0x05, 'h', 'e', 'l', 'l', 'o'}, // field 1 = "hello"
			CreatedAt: time.Date(2026, 12, 20, 11, 0, 0, 100000000, time.UTC),
			Metadata:  map[string]any{"tag": "req1"},
		},
		{
			ID: gMsg2, PairID: grpcPair, Direction: domain.StreamDirectionResponse,
			Framing: "grpc", Flags: &flagsOne, Compressed: true,
			Payload:   []byte{0x0a, 0x05, 'w', 'o', 'r', 'l', 'd'}, // field 1 = "world"
			CreatedAt: time.Date(2026, 12, 20, 11, 0, 0, 200000000, time.UTC),
			Metadata:  map[string]any{"encoding": "gzip"},
		},
		{
			ID: gMsgUndecoded, PairID: grpcPair, Direction: domain.StreamDirectionResponse,
			Framing: "grpc", Flags: &flagsOne, Compressed: true,
			Payload:   []byte{0xff, 0xfe, 0x00, 0x01},
			CreatedAt: time.Date(2026, 12, 20, 11, 0, 0, 300000000, time.UTC),
			Metadata:  map[string]any{"encoding": "snappy"},
		},
		{
			ID: sseMsg, PairID: ssePair, Direction: domain.StreamDirectionResponse,
			Framing: "sse", Flags: nil,
			Payload:   []byte("data: hi\n\n"),
			CreatedAt: time.Date(2026, 12, 20, 11, 1, 0, 100000000, time.UTC),
			Metadata:  map[string]any{},
		},
	} {
		if err := repo.InsertStreamMessage(m); err != nil {
			t.Fatalf("InsertStreamMessage: %v", err)
		}
	}

	buildRuntime := func(t *testing.T, schemas stream.ProtoSchemas) *Runtime {
		t.Helper()
		rt, baseProxy := newPackagedTestRuntime(t, "tfkr/streams-reader")
		proxy := &wsStreamsMockProxy{mockProxyService: baseProxy, repo: repo, schemas: schemas}
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/streams-reader",
			RoutesLua: strPtr(`
return {
	messages = {
		readonly = true,
		handler = function(input)
			local page = marasi:streams():messages(input.pair_id, input.opts)
			for _, m in ipairs(page.items) do
				m.payload_b64 = marasi.bytes(m.payload)
				m.payload = nil
			end
			return page
		end,
	},
	message = {
		readonly = true,
		handler = function(input)
			local m = marasi:streams():message(input.pair_id, input.message_id, input.opts)
			m.payload_b64 = marasi.bytes(m.payload)
			m.payload = nil
			return m
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"messages": {ReadOnly: true},
					"message":  {ReadOnly: true},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionTrafficRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionTrafficRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}
		return rt
	}

	callJSON := func(t *testing.T, rt *Runtime, route string, input map[string]any) map[string]any {
		t.Helper()
		res, err := rt.CallRoute(context.Background(), route, input)
		if err != nil {
			t.Fatalf("CallRoute %s: %v", route, err)
		}
		raw, _ := json.Marshal(res)
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out
	}

	t.Run("should paginate oldest-first, filter by direction and query, and decode protoscope without schema", func(t *testing.T) {
		rt := buildRuntime(t, nil)

		p1 := callJSON(t, rt, "messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"limit": 2}})
		items1 := p1["items"].([]any)
		if len(items1) != 2 || items1[0].(map[string]any)["id"] != gMsg1.String() || items1[1].(map[string]any)["id"] != gMsg2.String() {
			t.Fatalf("unexpected page 1: %#v", items1)
		}
		p2 := callJSON(t, rt, "messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"limit": 2, "cursor": p1["next_cursor"]}})
		items2 := p2["items"].([]any)
		if len(items2) != 1 || items2[0].(map[string]any)["id"] != gMsgUndecoded.String() || p2["next_cursor"] != nil {
			t.Fatalf("unexpected page 2: %#v", p2)
		}

		// Direction filter
		reqOnly := callJSON(t, rt, "messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"direction": "request"}})
		if items := reqOnly["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != gMsg1.String() {
			t.Fatalf("direction=request: %#v", items)
		}

		// Combined direction + query
		respCompressed := callJSON(t, rt, "messages", map[string]any{
			"pair_id": grpcPair.String(),
			"opts":    map[string]any{"direction": "response", "query": `metadata.encoding = "gzip"`},
		})
		if items := respCompressed["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != gMsg2.String() {
			t.Fatalf("direction=response + encoding=gzip: %#v", items)
		}

		// Without schema: message decodes to protoscope
		m := callJSON(t, rt, "message", map[string]any{"pair_id": grpcPair.String(), "message_id": gMsg1.String()})
		if m["form"] != "protoscope" || !strings.Contains(m["text"].(string), "hello") {
			t.Fatalf("expected protoscope text, got %#v", m)
		}
		// Asking for form=named with no schema must error
		if _, err := rt.CallRoute(context.Background(), "message", map[string]any{
			"pair_id": grpcPair.String(), "message_id": gMsg1.String(), "opts": map[string]any{"form": "named"},
		}); err == nil || !strings.Contains(err.Error(), "no protobuf schema") {
			t.Fatalf("expected no protobuf schema error, got %v", err)
		}

		// Undecoded compressed message returns nil text/form and full raw binary payload
		undec := callJSON(t, rt, "message", map[string]any{"pair_id": grpcPair.String(), "message_id": gMsgUndecoded.String()})
		if _, hasText := undec["text"]; hasText {
			t.Fatalf("undecoded message should have nil text, got %#v", undec["text"])
		}
		rawBytes, _ := base64.StdEncoding.DecodeString(undec["payload_b64"].(string))
		if !bytes.Equal(rawBytes, []byte{0xff, 0xfe, 0x00, 0x01}) {
			t.Fatalf("undecoded payload mismatch: %x", rawBytes)
		}

		// SSE message has nil flags, nil text, nil form
		sse := callJSON(t, rt, "message", map[string]any{"pair_id": ssePair.String(), "message_id": sseMsg.String()})
		if _, hasFlags := sse["flags"]; hasFlags {
			t.Fatalf("SSE message should have nil flags, got %#v", sse["flags"])
		}
		if _, hasText := sse["text"]; hasText {
			t.Fatalf("SSE message should have nil text, got %#v", sse["text"])
		}

		// Cross-pair message_id must fail
		if _, err := rt.CallRoute(context.Background(), "message", map[string]any{"pair_id": grpcPair.String(), "message_id": sseMsg.String()}); err == nil {
			t.Fatal("expected error for cross-pair message_id")
		}
		// Unknown pair_id must fail
		if _, err := rt.CallRoute(context.Background(), "messages", map[string]any{"pair_id": uuid.NewString()}); err == nil {
			t.Fatal("expected error for unknown pair_id")
		}
	})

	t.Run("should decode protobuf named form when schema matches and allow explicit protoscope override", func(t *testing.T) {
		rt := buildRuntime(t, newEchoProtoSchemaIndex(t))

		named := callJSON(t, rt, "message", map[string]any{"pair_id": grpcPair.String(), "message_id": gMsg1.String()})
		if named["form"] != "named" || !strings.Contains(named["text"].(string), `name: "hello"`) {
			t.Fatalf("expected named form, got %#v", named)
		}
		protoOverride := callJSON(t, rt, "message", map[string]any{
			"pair_id": grpcPair.String(), "message_id": gMsg1.String(), "opts": map[string]any{"form": "protoscope"},
		})
		if protoOverride["form"] != "protoscope" {
			t.Fatalf("expected protoscope override, got %#v", protoOverride)
		}
	})

	t.Run("should validate invalid options", func(t *testing.T) {
		rt := buildRuntime(t, nil)
		for _, tc := range []struct {
			route string
			input map[string]any
		}{
			{"messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"direction": "client"}}},
			{"messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"limit": 0}}},
			{"messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"limit": 501}}},
			{"messages", map[string]any{"pair_id": grpcPair.String(), "opts": map[string]any{"unknown": 1}}},
			{"message", map[string]any{"pair_id": grpcPair.String(), "message_id": gMsg1.String(), "opts": map[string]any{"form": "invalid"}}},
			{"message", map[string]any{"pair_id": grpcPair.String(), "message_id": gMsg1.String(), "opts": map[string]any{"form": ""}}},
			{"message", map[string]any{"pair_id": grpcPair.String(), "message_id": gMsg1.String(), "opts": map[string]any{"unknown": 1}}},
		} {
			if _, err := rt.CallRoute(context.Background(), tc.route, tc.input); err == nil {
				t.Errorf("%s(%v): expected argument error, got nil", tc.route, tc.input)
			}
		}
	})
}

func TestWebSocketAndStreams_PermissionsAndVMRestrictions(t *testing.T) {
	t.Parallel()

	repo := newTestSQLiteRepo(t)
	pairID := mustUUIDv7(t)
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID: pairID, Scheme: "wss", Method: "GET", Host: "example.com", Path: "/ws",
		Raw: []byte("GET /ws HTTP/1.1\r\nHost: example.com\r\n\r\n"), RequestedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	connID := mustUUIDv7(t)
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connID, RequestID: pairID, State: "open", Transport: "wss", Host: "example.com", Path: "/ws", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	wsMsgID := mustUUIDv7(t)
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: wsMsgID, ConnectionID: connID, RequestID: pairID, Direction: "client", Opcode: 1, FrameCount: 1, Payload: []byte("hi"), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	streamMsgID := mustUUIDv7(t)
	if err := repo.InsertStreamMessage(&domain.StreamMessage{
		ID: streamMsgID, PairID: pairID, Direction: domain.StreamDirectionResponse, Framing: "sse", Payload: []byte("data: 1\n\n"), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("should deny every websocket and streams method without traffic:read", func(t *testing.T) {
		rt, baseProxy := newPackagedTestRuntime(t, "tfkr/no-read")
		proxy := &wsStreamsMockProxy{mockProxyService: baseProxy, repo: repo}
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/no-read",
			RoutesLua: strPtr(`
return {
	ws_list = function() return marasi:websocket():list() end,
	ws_get = function(i) return marasi:websocket():get(i.id) end,
	ws_by_req = function(i) return marasi:websocket():get_by_request(i.id) end,
	ws_msgs = function(i) return marasi:websocket():messages(i.id) end,
	ws_msg = function(i) return marasi:websocket():message(i.cid, i.mid) end,
	st_msgs = function(i) return marasi:streams():messages(i.id) end,
	st_msg = function(i) return marasi:streams():message(i.pid, i.mid) end,
}
`),
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"ws_list":   {},
					"ws_get":    {},
					"ws_by_req": {},
					"ws_msgs":   {},
					"ws_msg":    {},
					"st_msgs":   {},
					"st_msg":    {},
				},
			},
			// traffic:write does NOT imply traffic:read!
			Permissions:        []domain.ExtensionPermission{domain.PermissionTrafficWrite},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionTrafficWrite},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		for _, tc := range []struct {
			route string
			input map[string]any
		}{
			{"ws_list", map[string]any{}},
			{"ws_get", map[string]any{"id": connID.String()}},
			{"ws_by_req", map[string]any{"id": pairID.String()}},
			{"ws_msgs", map[string]any{"id": connID.String()}},
			{"ws_msg", map[string]any{"cid": connID.String(), "mid": wsMsgID.String()}},
			{"st_msgs", map[string]any{"id": pairID.String()}},
			{"st_msg", map[string]any{"pid": pairID.String(), "mid": streamMsgID.String()}},
		} {
			if _, err := rt.CallRoute(context.Background(), tc.route, tc.input); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s: wanted permission denied, got %v", tc.route, err)
			}
		}
	})

	t.Run("should forbid marasi:websocket() and marasi:streams() in Hooks VM even with traffic:read", func(t *testing.T) {
		rt, baseProxy := newPackagedTestRuntime(t, "tfkr/hooks-blocked")
		proxy := &wsStreamsMockProxy{mockProxyService: baseProxy, repo: repo}
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/hooks-blocked",
			HooksLua: strPtr(`
return {
	request = function(req)
		local ws_ok, ws_err = pcall(function() return marasi:websocket() end)
		local st_ok, st_err = pcall(function() return marasi:streams() end)
		marasi:state():set("ws_ok", ws_ok)
		marasi:state():set("ws_err", ws_ok and "" or tostring(ws_err))
		marasi:state():set("st_ok", st_ok)
		marasi:state():set("st_err", st_ok and "" or tostring(st_err))
	end,
}
`),
			RoutesLua: strPtr(`
return {
	report = {
		readonly = true,
		handler = function()
			return {
				ws_ok = marasi:state():get("ws_ok"),
				ws_err = marasi:state():get("ws_err"),
				st_ok = marasi:state():get("st_ok"),
				st_err = marasi:state():get("st_err"),
			}
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{domain.ExtensionHookRequest},
				Routes: map[string]domain.ExtensionIndexRoute{"report": {ReadOnly: true}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionTrafficRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionTrafficRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		req := &Request{Request: httptest.NewRequest(http.MethodGet, "https://example.com/ws", nil), Metadata: map[string]any{}}
		if err := rt.CallRequestHandler(req); err != nil {
			t.Fatalf("CallRequestHandler: %v", err)
		}
		res, err := rt.CallRoute(context.Background(), "report", map[string]any{})
		if err != nil {
			t.Fatalf("CallRoute report: %v", err)
		}
		got := res.(map[string]any)
		if got["ws_ok"] != false || !strings.Contains(got["ws_err"].(string), "Routes VM") {
			t.Fatalf("expected Routes VM error for marasi:websocket() in hook, got %#v", got)
		}
		if got["st_ok"] != false || !strings.Contains(got["st_err"].(string), "Routes VM") {
			t.Fatalf("expected Routes VM error for marasi:streams() in hook, got %#v", got)
		}
	})

	t.Run("should handle concurrent route calls safely under -race", func(t *testing.T) {
		rt, baseProxy := newPackagedTestRuntime(t, "tfkr/ws-race")
		proxy := &wsStreamsMockProxy{mockProxyService: baseProxy, repo: repo}
		err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
			PackageID: "tfkr/ws-race",
			RoutesLua: strPtr(`
return {
	read = {
		readonly = true,
		handler = function(i)
			local conns = marasi:websocket():list()
			local wsMsgs = marasi:websocket():messages(i.conn_id)
			local stMsgs = marasi:streams():messages(i.pair_id)
			return { c = #conns.items, w = #wsMsgs.items, s = #stMsgs.items }
		end,
	},
}
`),
			Index: &domain.ExtensionIndex{
				Hooks:  []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{"read": {ReadOnly: true}},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionTrafficRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionTrafficRead},
		})
		if err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := rt.CallRoute(context.Background(), "read", map[string]any{
					"conn_id": connID.String(),
					"pair_id": pairID.String(),
				})
				if err != nil {
					errs <- err
					return
				}
				m := res.(map[string]any)
				if m["c"] != float64(1) || m["w"] != float64(1) || m["s"] != float64(1) {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent read error: %v", err)
			}
		}
	})
}
