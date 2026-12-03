package service

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
)

type messageQueryProject struct {
	repo   *db.Repository
	server *Server
	pairs  map[string]uuid.UUID
	conns  map[string]uuid.UUID
}

func setupMessageQueryProject(t *testing.T) *messageQueryProject {
	t.Helper()
	database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := db.NewProxyRepo(database)
	proxy := &marasi.Proxy{
		TrafficRepo:   repo,
		WebSocketRepo: repo,
		StreamRepo:    repo,
		ReportingRepo: repo,
		LaunchpadRepo: repo,
	}
	p := &messageQueryProject{
		repo:   repo,
		server: newTestServer(proxy, func() {}),
		pairs:  map[string]uuid.UUID{},
		conns:  map[string]uuid.UUID{},
	}

	insertPair := func(name, method, host, path string, status int, reqCT, respCT, body string, reqFraming, respFraming string) uuid.UUID {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		reqRaw := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: %s\r\n", method, path, host)
		if reqCT != "" {
			reqRaw += "Content-Type: " + reqCT + "\r\n"
		}
		reqRaw += "\r\n"
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          id,
			Scheme:      "https",
			Method:      method,
			Host:        host,
			Path:        path,
			Raw:         []byte(reqRaw),
			Metadata:    map[string]any{},
			RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest %s: %v", name, err)
		}
		respRaw := fmt.Sprintf("HTTP/1.1 %d OK\r\n", status)
		if respCT != "" {
			respRaw += "Content-Type: " + respCT + "\r\n"
		}
		respRaw += "\r\n" + body
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          id,
			Status:      fmt.Sprintf("%d OK", status),
			StatusCode:  status,
			ContentType: respCT,
			Length:      fmt.Sprintf("%d", len(body)),
			Raw:         []byte(respRaw),
			Metadata:    map[string]any{},
			RespondedAt: now.Add(time.Millisecond),
		}); err != nil {
			t.Fatalf("InsertResponse %s: %v", name, err)
		}
		if reqFraming != "" || respFraming != "" {
			var state domain.StreamedState
			if reqFraming != "" {
				state.Request = &domain.StreamedDirectionState{Framing: reqFraming}
			}
			if respFraming != "" {
				state.Response = &domain.StreamedDirectionState{Framing: respFraming}
			}
			if err := repo.RecordStreamedPair(&domain.StreamedPairRecord{PairID: id, State: state}); err != nil {
				t.Fatalf("RecordStreamedPair %s: %v", name, err)
			}
		}
		p.pairs[name] = id
		return id
	}

	insertPair("http", "GET", "plain.example.com", "/index", 200, "", "text/plain", "plain http payload", "", "")

	wsMsgsPair := insertPair("ws_msgs", "GET", "ws.example.com", "/chat", 101, "", "", "", "", "")
	connMsgs := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connMsgs, RequestID: wsMsgsPair, State: "open", Transport: "wss",
		Host: "ws.example.com", Path: "/chat", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection ws_msgs: %v", err)
	}
	p.conns["ws_msgs"] = connMsgs

	wsEmptyPair := insertPair("ws_empty", "GET", "ws.example.com", "/idle", 101, "", "", "", "", "")
	connEmpty := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connEmpty, RequestID: wsEmptyPair, State: "open", Transport: "wss",
		Host: "ws.example.com", Path: "/idle", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection ws_empty: %v", err)
	}
	p.conns["ws_empty"] = connEmpty

	insertWSMsg := func(connID uuid.UUID, opcode int, isBinary bool, payload []byte, meta map[string]any) {
		t.Helper()
		time.Sleep(time.Millisecond)
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID:           uuid.Must(uuid.NewV7()),
			ConnectionID: connID,
			Direction:    "client",
			Opcode:       opcode,
			FrameCount:   1,
			Payload:      payload,
			IsBinary:     isBinary,
			CreatedAt:    time.Now().UTC(),
			Metadata:     meta,
		}); err != nil {
			t.Fatalf("InsertMessage: %v", err)
		}
	}
	insertWSMsg(connMsgs, 1, false, []byte("hello subscribe user_42 aaaaaa"), map[string]any{"channel": "orders", "tag": "wsmeta"})
	insertWSMsg(connMsgs, 2, true, []byte(`{"event":"binutf8_token"}`), map[string]any{})
	insertWSMsg(connMsgs, 2, true, []byte{0x00, 0xff, 'o', 'p', 'a', 'q', 'u', 'e', 'b', 'i', 'n'}, map[string]any{})
	insertWSMsg(connMsgs, 1, false, []byte("Café über ws-unicode"), map[string]any{})

	grpcPair := insertPair("grpc", "POST", "grpc.example.com", "/users.Service/GetUser", 200, "application/grpc", "application/grpc", "", "grpc", "grpc")
	grpcWebPair := insertPair("grpcweb", "POST", "grpcweb.example.com", "/users.Service/Web", 200, "application/grpc-web+proto", "application/grpc-web+proto", "", "grpc-web", "grpc-web")
	connectPair := insertPair("connect", "POST", "connect.example.com", "/users.Service/Connect", 200, "application/connect+proto", "application/connect+proto", "", "connect", "connect")
	ssePair := insertPair("sse", "GET", "sse.example.com", "/events", 200, "", "text/event-stream", "", "", "sse")
	ndjsonPair := insertPair("ndjson", "GET", "ndjson.example.com", "/feed", 200, "", "application/x-ndjson", "", "", "ndjson")
	insertPair("stream_empty", "GET", "empty.example.com", "/stream-idle", 200, "", "text/event-stream", "", "", "sse")

	insertStreamMsg := func(pairID uuid.UUID, direction, framing string, compressed bool, payload []byte, meta map[string]any) {
		t.Helper()
		time.Sleep(time.Millisecond)
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID:         uuid.Must(uuid.NewV7()),
			PairID:     pairID,
			Direction:  direction,
			Framing:    framing,
			Payload:    payload,
			Compressed: compressed,
			CreatedAt:  time.Now().UTC(),
			Metadata:   meta,
		}); err != nil {
			t.Fatalf("InsertStreamMessage: %v", err)
		}
	}

	protoReq, err := protoscope.Encode("1:LEN {\"GetUserRequest token=abc123 aaaaaa\"}\n")
	if err != nil {
		t.Fatalf("protoscope.Encode req: %v", err)
	}
	insertStreamMsg(grpcPair, domain.StreamDirectionRequest, "grpc", false, protoReq, map[string]any{"trace": "grpcmeta"})

	protoResp, err := protoscope.Encode("1:LEN {\"ProtoResponseDecoded\"}\n")
	if err != nil {
		t.Fatalf("protoscope.Encode resp: %v", err)
	}
	insertStreamMsg(grpcPair, domain.StreamDirectionResponse, "grpc", true, protoResp, map[string]any{"encoding": "gzip"})
	insertStreamMsg(grpcPair, domain.StreamDirectionResponse, "grpc", true, []byte("unreadable_zstd_payload"), map[string]any{"encoding": "zstd"})
	insertStreamMsg(grpcPair, domain.StreamDirectionResponse, "grpc", true, []byte("failed_inflate_payload"), map[string]any{"encoding": "gzip", "inflate_error": "corrupt"})

	protoWeb, err := protoscope.Encode("1:LEN {\"GrpcWebProtoHit\"}\n")
	if err != nil {
		t.Fatalf("protoscope.Encode grpcweb: %v", err)
	}
	insertStreamMsg(grpcWebPair, domain.StreamDirectionRequest, "grpc-web", false, protoWeb, map[string]any{})

	protoConnect, err := protoscope.Encode("1:LEN {\"ConnectProtoHit\"}\n")
	if err != nil {
		t.Fatalf("protoscope.Encode connect: %v", err)
	}
	insertStreamMsg(connectPair, domain.StreamDirectionRequest, "connect", false, protoConnect, map[string]any{})

	insertStreamMsg(ssePair, domain.StreamDirectionResponse, "sse", false, []byte("data: sse_event_payload\n\n"), map[string]any{"event": "ssemeta"})
	insertStreamMsg(ndjsonPair, domain.StreamDirectionResponse, "ndjson", false, []byte(`{"chunk":"ndjson_hit"}`), map[string]any{})

	return p
}

func (p *messageQueryProject) listTraffic(t *testing.T, query string) (*httptest.ResponseRecorder, []string) {
	t.Helper()
	resp := httptest.NewRecorder()
	target := "/traffic?q=" + url.QueryEscape(query)
	p.server.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, target, nil))
	if resp.Code != http.StatusOK {
		return resp, nil
	}
	var body trafficPageBody
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /traffic body: %v", err)
	}
	names := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		for name, id := range p.pairs {
			if id == item.ID {
				names = append(names, name)
				break
			}
		}
	}
	return resp, names
}

func TestTrafficMessageQuery_WebSocketConnection(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)

	allExcept := func(exclude ...string) []string {
		order := []string{"http", "ws_msgs", "ws_empty", "grpc", "grpcweb", "connect", "sse", "ndjson", "stream_empty"}
		skip := map[string]bool{}
		for _, name := range exclude {
			skip[name] = true
		}
		var out []string
		for _, name := range order {
			if !skip[name] {
				out = append(out, name)
			}
		}
		return out
	}

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "websocket:* matches pairs with a WebSocket connection", query: `websocket:*`, want: []string{"ws_msgs", "ws_empty"}},
		{name: "NOT websocket:* excludes pairs with a WebSocket connection", query: `NOT websocket:*`, want: allExcept("ws_msgs", "ws_empty")},
		{name: "websocket = uuid matches owning pair", query: fmt.Sprintf(`websocket = %q`, p.conns["ws_msgs"]), want: []string{"ws_msgs"}},
		{name: "websocket = empty conn uuid matches owning pair", query: fmt.Sprintf(`websocket = %q`, p.conns["ws_empty"]), want: []string{"ws_empty"}},
		{name: "websocket != uuid excludes owning pair", query: fmt.Sprintf(`websocket != %q`, p.conns["ws_msgs"]), want: allExcept("ws_msgs")},
		{name: "websocket = unknown uuid matches none", query: fmt.Sprintf(`websocket = %q`, uuid.Must(uuid.NewV7())), want: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, got := p.listTraffic(t, tc.query)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", tc.query, resp.Code, resp.Body.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", tc.query, tc.want, got)
			}
		})
	}
}

func TestTrafficMessageQuery_BareText(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "HTTP body still matches", query: `"plain http"`, want: []string{"http"}},
		{name: "WebSocket text payload", query: `"subscribe"`, want: []string{"ws_msgs"}},
		{name: "WebSocket text payload case-insensitive", query: `"SUBSCRIBE"`, want: []string{"ws_msgs"}},
		{name: "WebSocket UTF-8 binary payload", query: `"binutf8_token"`, want: []string{"ws_msgs"}},
		{name: "WebSocket opaque binary skipped", query: `"opaquebin"`, want: []string{}},
		{name: "WebSocket metadata", query: `"wsmeta"`, want: []string{"ws_msgs"}},
		{name: "WebSocket Unicode", query: `"café"`, want: []string{"ws_msgs"}},
		{name: "gRPC protobuf text form", query: `"GetUserRequest"`, want: []string{"grpc"}},
		{name: "gRPC metadata", query: `"grpcmeta"`, want: []string{"grpc"}},
		{name: "gRPC decoded compressed protobuf", query: `"ProtoResponseDecoded"`, want: []string{"grpc"}},
		{name: "gRPC unsupported compression skipped", query: `"unreadable_zstd"`, want: []string{}},
		{name: "gRPC inflate_error skipped", query: `"failed_inflate"`, want: []string{}},
		{name: "gRPC-Web protobuf text form", query: `"GrpcWebProtoHit"`, want: []string{"grpcweb"}},
		{name: "Connect protobuf text form", query: `"ConnectProtoHit"`, want: []string{"connect"}},
		{name: "SSE payload", query: `"sse_event_payload"`, want: []string{"sse"}},
		{name: "SSE metadata", query: `"ssemeta"`, want: []string{"sse"}},
		{name: "NDJSON payload", query: `"ndjson_hit"`, want: []string{"ndjson"}},
		{name: "repeated trigram across WS and gRPC", query: `"aaaaaa"`, want: []string{"ws_msgs", "grpc"}},
		{name: "repeated trigram longer than stored does not match", query: `"aaaaaaa"`, want: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, got := p.listTraffic(t, tc.query)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", tc.query, resp.Code, resp.Body.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", tc.query, tc.want, got)
			}
		})
	}

	t.Run("should flush message_index_pending before reading", func(t *testing.T) {
		if err := p.repo.InsertMessage(&domain.WebSocketMessage{
			ID:           uuid.Must(uuid.NewV7()),
			ConnectionID: p.conns["ws_empty"],
			Direction:    "server",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("just_arrived_ws_token"),
			CreatedAt:    time.Now().UTC(),
			Metadata:     map[string]any{},
		}); err != nil {
			t.Fatalf("InsertMessage: %v", err)
		}
		// Read immediately without waiting for the 250ms debounce timer.
		resp, got := p.listTraffic(t, `"just_arrived_ws_token"`)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET /traffic: %d %s", resp.Code, resp.Body.String())
		}
		if want := []string{"ws_empty"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("bare text after fresh WS insert\nwanted: %v\ngot: %v", want, got)
		}
	})
}

func TestTrafficMessageQuery_WebSocketMessage(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)

	allExcept := func(exclude ...string) []string {
		order := []string{"http", "ws_msgs", "ws_empty", "grpc", "grpcweb", "connect", "sse", "ndjson", "stream_empty"}
		skip := map[string]bool{}
		for _, name := range exclude {
			skip[name] = true
		}
		var out []string
		for _, name := range order {
			if !skip[name] {
				out = append(out, name)
			}
		}
		return out
	}

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "websocket_message:* matches only pairs with at least one WS message", query: `websocket_message:*`, want: []string{"ws_msgs"}},
		{name: "NOT websocket_message:* includes ws_empty and non-WS pairs", query: `NOT websocket_message:*`, want: allExcept("ws_msgs")},
		{name: "websocket_message payload substring", query: `websocket_message:"subscribe"`, want: []string{"ws_msgs"}},
		{name: "websocket_message UTF-8 binary payload", query: `websocket_message:"binutf8_token"`, want: []string{"ws_msgs"}},
		{name: "websocket_message opaque binary skipped", query: `websocket_message:"opaquebin"`, want: []string{}},
		{name: "websocket_message metadata", query: `websocket_message:"wsmeta"`, want: []string{"ws_msgs"}},
		{name: "websocket_message repeated trigram", query: `websocket_message:"aaaaaa"`, want: []string{"ws_msgs"}},
		{name: "websocket_message repeated trigram miss", query: `websocket_message:"aaaaaaa"`, want: []string{}},
		{name: "websocket_message Unicode case fold", query: `websocket_message:"CAFÉ"`, want: []string{"ws_msgs"}},
		{name: "websocket_message does not match stream messages", query: `websocket_message:"GetUserRequest"`, want: []string{}},
		{name: "websocket_message does not match HTTP bodies", query: `websocket_message:"plain http"`, want: []string{}},
		{name: "NOT websocket_message:text excludes matching WS pair", query: `NOT websocket_message:"subscribe"`, want: allExcept("ws_msgs")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, got := p.listTraffic(t, tc.query)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", tc.query, resp.Code, resp.Body.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", tc.query, tc.want, got)
			}
		})
	}
}

func TestTrafficMessageQuery_StreamMessage(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)

	allExcept := func(exclude ...string) []string {
		order := []string{"http", "ws_msgs", "ws_empty", "grpc", "grpcweb", "connect", "sse", "ndjson", "stream_empty"}
		skip := map[string]bool{}
		for _, name := range exclude {
			skip[name] = true
		}
		var out []string
		for _, name := range order {
			if !skip[name] {
				out = append(out, name)
			}
		}
		return out
	}

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "stream_message:* matches only pairs with at least one stream message", query: `stream_message:*`, want: []string{"grpc", "grpcweb", "connect", "sse", "ndjson"}},
		{name: "NOT stream_message:* includes stream_empty and non-stream pairs", query: `NOT stream_message:*`, want: allExcept("grpc", "grpcweb", "connect", "sse", "ndjson")},
		{name: "stream_message gRPC protobuf text form", query: `stream_message:"GetUserRequest"`, want: []string{"grpc"}},
		{name: "stream_message gRPC metadata", query: `stream_message:"grpcmeta"`, want: []string{"grpc"}},
		{name: "stream_message decoded compressed protobuf", query: `stream_message:"ProtoResponseDecoded"`, want: []string{"grpc"}},
		{name: "stream_message unsupported compression skipped", query: `stream_message:"unreadable_zstd"`, want: []string{}},
		{name: "stream_message inflate_error skipped", query: `stream_message:"failed_inflate"`, want: []string{}},
		{name: "stream_message gRPC-Web protobuf", query: `stream_message:"GrpcWebProtoHit"`, want: []string{"grpcweb"}},
		{name: "stream_message Connect protobuf", query: `stream_message:"ConnectProtoHit"`, want: []string{"connect"}},
		{name: "stream_message SSE payload", query: `stream_message:"sse_event_payload"`, want: []string{"sse"}},
		{name: "stream_message SSE metadata", query: `stream_message:"ssemeta"`, want: []string{"sse"}},
		{name: "stream_message NDJSON payload", query: `stream_message:"ndjson_hit"`, want: []string{"ndjson"}},
		{name: "stream_message repeated trigram", query: `stream_message:"aaaaaa"`, want: []string{"grpc"}},
		{name: "stream_message repeated trigram miss", query: `stream_message:"aaaaaaa"`, want: []string{}},
		{name: "stream_message does not match WS messages", query: `stream_message:"subscribe"`, want: []string{}},
		{name: "stream_message does not match HTTP bodies", query: `stream_message:"plain http"`, want: []string{}},
		{name: "NOT stream_message:text excludes matching stream pair", query: `NOT stream_message:"GetUserRequest"`, want: allExcept("grpc")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, got := p.listTraffic(t, tc.query)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", tc.query, resp.Code, resp.Body.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", tc.query, tc.want, got)
			}
		})
	}
}

func TestTrafficMessageQuery_ValidationErrors(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)
	// No open project server for GET /traffic/query validation.
	noProjectServer := newTestServer(&marasi.Proxy{}, func() {})

	cases := []struct {
		name    string
		query   string
		wantPos int
		wantSub string
	}{
		{name: "websocket invalid UUID", query: `websocket = "not-a-uuid"`, wantPos: 13, wantSub: "UUID"},
		{name: "websocket unquoted UUID", query: `websocket = 01937f5d-351a-7e68-936d-61a7a25661a3`, wantPos: 13, wantSub: "quote the UUID"},
		{name: "websocket unsupported operator >", query: `websocket > "01937f5d-351a-7e68-936d-61a7a25661a3"`, wantPos: 1, wantSub: "not supported"},
		{name: "websocket :text rejected", query: `websocket:"abc"`, wantPos: 1, wantSub: "takes only *"},
		{name: "websocket member rejected", query: `websocket.id = "01937f5d-351a-7e68-936d-61a7a25661a3"`, wantPos: 1, wantSub: "has no member"},
		{name: "websocket_message short term", query: `websocket_message:"ab"`, wantPos: 19, wantSub: "shorter than 3"},
		{name: "websocket_message quoted star is short term", query: `websocket_message:"*"`, wantPos: 19, wantSub: "shorter than 3"},
		{name: "websocket_message = rejected", query: `websocket_message = "abc"`, wantPos: 1, wantSub: "not supported"},
		{name: "websocket_message member rejected", query: `websocket_message.payload:"abc"`, wantPos: 1, wantSub: "has no member"},
		{name: "stream_message short term", query: `stream_message:"ab"`, wantPos: 16, wantSub: "shorter than 3"},
		{name: "stream_message quoted star is short term", query: `stream_message:"*"`, wantPos: 16, wantSub: "shorter than 3"},
		{name: "stream_message = rejected", query: `stream_message = "abc"`, wantPos: 1, wantSub: "not supported"},
		{name: "stream_message member rejected", query: `stream_message.payload:"abc"`, wantPos: 1, wantSub: "has no member"},
		{name: "regex websocket rejected", query: `regex(websocket, "abc")`, wantPos: 7, wantSub: "regex is not supported on websocket"},
		{name: "regex websocket_message no 3-char literal", query: `regex(websocket_message, "\\d+")`, wantPos: 26, wantSub: "needs a literal of at least 3"},
		{name: "regex stream_message no 3-char literal", query: `regex(stream_message, "\\d+")`, wantPos: 23, wantSub: "needs a literal of at least 3"},
		{name: "regex websocket_message invalid pattern", query: `regex(websocket_message, "[unclosed")`, wantPos: 26, wantSub: "error parsing regexp"},
		{name: "regex stream_message invalid pattern", query: `regex(stream_message, "[unclosed")`, wantPos: 23, wantSub: "error parsing regexp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Check GET /traffic
			listResp := httptest.NewRecorder()
			p.server.ServeHTTP(listResp, httptest.NewRequest(http.MethodGet, "/traffic?q="+url.QueryEscape(tc.query), nil))
			if listResp.Code != http.StatusBadRequest {
				t.Fatalf("GET /traffic?q=%s\nwanted: 400\ngot: %d %s", tc.query, listResp.Code, listResp.Body.String())
			}
			var listErr invalidQuery
			if err := json.Unmarshal(listResp.Body.Bytes(), &listErr); err != nil {
				t.Fatalf("decoding /traffic error: %v", err)
			}
			if listErr.Error != "invalid_query" || listErr.Position != tc.wantPos || !strings.Contains(listErr.Message, tc.wantSub) {
				t.Fatalf("GET /traffic?q=%s\nwanted: invalid_query containing %q at %d\ngot: %+v", tc.query, tc.wantSub, tc.wantPos, listErr)
			}

			// Check GET /traffic/query with no open project matches identically
			valResp := httptest.NewRecorder()
			noProjectServer.ServeHTTP(valResp, httptest.NewRequest(http.MethodGet, "/traffic/query?q="+url.QueryEscape(tc.query), nil))
			if valResp.Code != http.StatusBadRequest {
				t.Fatalf("GET /traffic/query?q=%s\nwanted: 400\ngot: %d %s", tc.query, valResp.Code, valResp.Body.String())
			}
			if valResp.Body.String() != listResp.Body.String() {
				t.Fatalf("GET /traffic/query mismatch\nlist: %s\nval:  %s", listResp.Body.String(), valResp.Body.String())
			}
		})
	}

	// Valid queries return 204 on GET /traffic/query with no open project.
	for _, valid := range []string{
		`websocket:*`,
		`NOT websocket:*`,
		`websocket = "01937f5d-351a-7e68-936d-61a7a25661a3"`,
		`websocket_message:*`,
		`websocket_message:"subscribe"`,
		`regex(websocket_message, "user_\\d+")`,
		`stream_message:*`,
		`stream_message:"GetUser"`,
		`regex(stream_message, "token=[a-f0-9]+")`,
	} {
		valResp := httptest.NewRecorder()
		noProjectServer.ServeHTTP(valResp, httptest.NewRequest(http.MethodGet, "/traffic/query?q="+url.QueryEscape(valid), nil))
		if valResp.Code != http.StatusNoContent {
			t.Fatalf("GET /traffic/query?q=%s\nwanted: 204\ngot: %d %s", valid, valResp.Code, valResp.Body.String())
		}
	}
}

func TestTrafficMessageQuery_Regex(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)

	allExcept := func(exclude ...string) []string {
		order := []string{"http", "ws_msgs", "ws_empty", "grpc", "grpcweb", "connect", "sse", "ndjson", "stream_empty"}
		skip := map[string]bool{}
		for _, name := range exclude {
			skip[name] = true
		}
		var out []string
		for _, name := range order {
			if !skip[name] {
				out = append(out, name)
			}
		}
		return out
	}

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "regex websocket_message payload match", query: `regex(websocket_message, "user_\\d+")`, want: []string{"ws_msgs"}},
		{name: "regex websocket_message RE2 rejects trigram false positive", query: `regex(websocket_message, "user_\\d{4}")`, want: []string{}},
		{name: "regex websocket_message case-sensitive miss", query: `regex(websocket_message, "USER_\\d+")`, want: []string{}},
		{name: "regex websocket_message case-insensitive match", query: `regex(websocket_message, "(?i)USER_\\d+")`, want: []string{"ws_msgs"}},
		{name: "regex websocket_message UTF-8 binary payload", query: `regex(websocket_message, "binutf8_\\w+")`, want: []string{"ws_msgs"}},
		{name: "regex websocket_message metadata match", query: `regex(websocket_message, "\"tag\":\"wsmeta\"")`, want: []string{"ws_msgs"}},
		{name: "regex websocket_message does not span payload and metadata", query: `regex(websocket_message, "subscribe.*wsmeta")`, want: []string{}},
		{name: "regex websocket_message unsatisfiable pattern", query: `regex(websocket_message, "subscribe^impossible")`, want: []string{}},
		{name: "NOT regex websocket_message", query: `NOT regex(websocket_message, "user_\\d+")`, want: allExcept("ws_msgs")},
		{name: "regex stream_message gRPC protobuf text form", query: `regex(stream_message, "token=[a-f0-9]+")`, want: []string{"grpc"}},
		{name: "regex stream_message RE2 rejects trigram false positive", query: `regex(stream_message, "token=[0-9]{6}")`, want: []string{}},
		{name: "regex stream_message decoded compressed protobuf", query: `regex(stream_message, "ProtoResponse\\w+")`, want: []string{"grpc"}},
		{name: "regex stream_message undecodable compressed skipped", query: `regex(stream_message, "unreadable_\\w+")`, want: []string{}},
		{name: "regex stream_message gRPC-Web protobuf", query: `regex(stream_message, "GrpcWeb\\w+")`, want: []string{"grpcweb"}},
		{name: "regex stream_message Connect protobuf", query: `regex(stream_message, "ConnectProto\\w+")`, want: []string{"connect"}},
		{name: "regex stream_message SSE payload", query: `regex(stream_message, "sse_event_\\w+")`, want: []string{"sse"}},
		{name: "regex stream_message SSE metadata", query: `regex(stream_message, "\"event\":\"ssemeta\"")`, want: []string{"sse"}},
		{name: "regex stream_message does not span payload and metadata", query: `regex(stream_message, "GetUserRequest.*grpcmeta")`, want: []string{}},
		{name: "regex stream_message unsatisfiable pattern", query: `regex(stream_message, "GetUser^impossible")`, want: []string{}},
		{name: "NOT regex stream_message", query: `NOT regex(stream_message, "token=[a-f0-9]+")`, want: allExcept("grpc")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, got := p.listTraffic(t, tc.query)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /traffic?q=%s\nwanted: 200\ngot: %d %s", tc.query, resp.Code, resp.Body.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GET /traffic?q=%s\nwanted: %v\ngot: %v", tc.query, tc.want, got)
			}
		})
	}
}

func TestTrafficMessageQuery_AllEndpointsAndBulkCompleteness(t *testing.T) {
	t.Parallel()
	p := setupMessageQueryProject(t)

	// Build sitemap so sitemap reads see all pairs.
	for {
		_, remaining, err := p.repo.RunJobBatch(domain.JobSitemap, 1<<20)
		if err != nil {
			t.Fatalf("building sitemap: %v", err)
		}
		if !remaining {
			break
		}
	}

	// Create a launchpad containing ws_msgs, grpc, http.
	lpID, err := p.repo.CreateLaunchpad("msg-lp", "")
	if err != nil {
		t.Fatalf("CreateLaunchpad: %v", err)
	}
	for _, name := range []string{"http", "ws_msgs", "grpc"} {
		if err := p.repo.LinkRequestToLaunchpad(p.pairs[name], lpID); err != nil {
			t.Fatalf("LinkRequestToLaunchpad(%s): %v", name, err)
		}
	}

	// Query matches ws_msgs (101) and grpc (200) and sse (200): 3 pairs.
	query := `websocket_message:"subscribe" OR regex(stream_message, "token=[a-f0-9]+") OR stream_message:"sse_event_payload"`
	asOf := p.pairs["stream_empty"].String()

	// 1. GET /traffic
	resp, gotList := p.listTraffic(t, query)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /traffic: %d %s", resp.Code, resp.Body)
	}
	if want := []string{"ws_msgs", "grpc", "sse"}; !reflect.DeepEqual(gotList, want) {
		t.Fatalf("GET /traffic\nwanted: %v\ngot: %v", want, gotList)
	}

	// 2. GET /traffic/count (total and with after)
	countResp := httptest.NewRecorder()
	p.server.ServeHTTP(countResp, httptest.NewRequest(http.MethodGet, "/traffic/count?q="+url.QueryEscape(query), nil))
	if countResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/count: %d %s", countResp.Code, countResp.Body)
	}
	var countBody struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(countResp.Body.Bytes(), &countBody); err != nil {
		t.Fatalf("decoding count: %v", err)
	}
	if countBody.Count != 3 {
		t.Fatalf("GET /traffic/count: wanted 3, got %d", countBody.Count)
	}

	afterResp := httptest.NewRecorder()
	p.server.ServeHTTP(afterResp, httptest.NewRequest(http.MethodGet, "/traffic/count?after="+p.pairs["ws_empty"].String()+"&q="+url.QueryEscape(query), nil))
	if afterResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/count?after: %d %s", afterResp.Code, afterResp.Body)
	}
	var afterBody struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(afterResp.Body.Bytes(), &afterBody); err != nil {
		t.Fatalf("decoding count?after: %v", err)
	}
	// Pairs after ws_empty that match: grpc and sse (2 pairs).
	if afterBody.Count != 2 {
		t.Fatalf("GET /traffic/count?after: wanted 2, got %d", afterBody.Count)
	}

	// 3. GET /traffic/count/by-field
	fieldResp := httptest.NewRecorder()
	p.server.ServeHTTP(fieldResp, httptest.NewRequest(http.MethodGet, "/traffic/count/by-field?field=status_code&q="+url.QueryEscape(query), nil))
	if fieldResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/count/by-field: %d %s", fieldResp.Code, fieldResp.Body)
	}
	var fieldBody trafficFieldCounts
	if err := json.Unmarshal(fieldResp.Body.Bytes(), &fieldBody); err != nil {
		t.Fatalf("decoding count/by-field: %v", err)
	}
	gotByCode := map[string]int{}
	for _, c := range fieldBody.Items {
		gotByCode[c.Value] = c.Count
	}
	if want := map[string]int{"101": 1, "200": 2}; !reflect.DeepEqual(gotByCode, want) {
		t.Fatalf("GET /traffic/count/by-field\nwanted: %v\ngot: %v", want, gotByCode)
	}

	// 4. GET /traffic/sitemap (scope=matching)
	smResp := httptest.NewRecorder()
	p.server.ServeHTTP(smResp, httptest.NewRequest(http.MethodGet, "/traffic/sitemap?scope=matching&as_of="+asOf+"&q="+url.QueryEscape(query), nil))
	if smResp.Code != http.StatusOK {
		t.Fatalf("GET /traffic/sitemap: %d %s", smResp.Code, smResp.Body)
	}
	var smBody struct {
		Items []struct {
			Name     string `json:"name"`
			Matching *int64 `json:"matching"`
		} `json:"items"`
	}
	if err := json.Unmarshal(smResp.Body.Bytes(), &smBody); err != nil {
		t.Fatalf("decoding sitemap: %v", err)
	}
	if len(smBody.Items) != 3 {
		t.Fatalf("GET /traffic/sitemap matching origins: wanted 3, got %d (%+v)", len(smBody.Items), smBody.Items)
	}

	// 5. POST /traffic/sitemap/levels
	levelsReq := fmt.Sprintf(`{"nodes":[""],"scope":"matching","selection":{"query":%q,"as_of":%q}}`, query, asOf)
	levelsResp := requestControlAPI(p.server, http.MethodPost, "/traffic/sitemap/levels", levelsReq)
	if levelsResp.Code != http.StatusOK {
		t.Fatalf("POST /traffic/sitemap/levels: %d %s", levelsResp.Code, levelsResp.Body)
	}
	var levelsBody sitemapLevelsBody
	if err := json.Unmarshal(levelsResp.Body.Bytes(), &levelsBody); err != nil {
		t.Fatalf("decoding sitemap/levels: %v", err)
	}
	if len(levelsBody.Levels) != 1 || len(levelsBody.Levels[0].Items) != 3 {
		t.Fatalf("POST /traffic/sitemap/levels: wanted 3 matching origins, got %+v", levelsBody.Levels)
	}

	// 6. POST /traffic/bulk/highlight
	bulkBody := fmt.Sprintf(`{"selection":{"query":%q,"as_of":%q},"highlight":4}`, query, asOf)
	bulkResp := requestControlAPI(p.server, http.MethodPost, "/traffic/bulk/highlight", bulkBody)
	if bulkResp.Code != http.StatusOK {
		t.Fatalf("POST /traffic/bulk/highlight: %d %s", bulkResp.Code, bulkResp.Body)
	}
	var bulkResult struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(bulkResp.Body.Bytes(), &bulkResult); err != nil {
		t.Fatalf("decoding bulk highlight: %v", err)
	}
	if bulkResult.Count != 3 {
		t.Fatalf("POST /traffic/bulk/highlight: wanted count 3, got %d", bulkResult.Count)
	}

	// 7. GET /launchpad/{id}?q=...
	lpResp := httptest.NewRecorder()
	p.server.ServeHTTP(lpResp, httptest.NewRequest(http.MethodGet, "/launchpad/"+lpID.String()+"?q="+url.QueryEscape(query), nil))
	if lpResp.Code != http.StatusOK {
		t.Fatalf("GET /launchpad/{id}: %d %s", lpResp.Code, lpResp.Body)
	}
	var lpBody struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(lpResp.Body.Bytes(), &lpBody); err != nil {
		t.Fatalf("decoding launchpad items: %v", err)
	}
	gotLP := make([]uuid.UUID, len(lpBody.Items))
	for i, item := range lpBody.Items {
		gotLP[i] = item.ID
	}
	// Launchpad holds http, ws_msgs, grpc -> query matches ws_msgs, grpc.
	if want := []uuid.UUID{p.pairs["ws_msgs"], p.pairs["grpc"]}; !reflect.DeepEqual(gotLP, want) {
		t.Fatalf("GET /launchpad/{id}?q=...\nwanted: %v\ngot: %v", want, gotLP)
	}

	// 8. Bulk completeness while message_index is incomplete:
	//    - message_index-backed queries must refuse with 409 selection_incomplete naming message_index
	//    - direct base-table queries (websocket:*, websocket = uuid, websocket_message:*, stream_message:*) succeed
	if err := p.repo.RebuildJob(domain.JobMessageIndex); err != nil {
		t.Fatalf("RebuildJob(message_index): %v", err)
	}
	for _, blockedQuery := range []string{
		`websocket_message:"subscribe"`,
		`stream_message:"GetUserRequest"`,
		`regex(websocket_message, "user_\\d+")`,
		`regex(stream_message, "token=\\w+")`,
		`"subscribe"`,
	} {
		reqBody := fmt.Sprintf(`{"selection":{"query":%q,"as_of":%q},"highlight":5}`, blockedQuery, asOf)
		r := requestControlAPI(p.server, http.MethodPost, "/traffic/bulk/highlight", reqBody)
		if r.Code != http.StatusConflict {
			t.Fatalf("bulk(%s) while message_index incomplete\nwanted: 409\ngot: %d %s", blockedQuery, r.Code, r.Body.String())
		}
		var refusal struct {
			Error string           `json:"error"`
			Jobs  []domain.JobName `json:"jobs"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("decoding refusal: %v", err)
		}
		if refusal.Error != "selection_incomplete" || !slices.Contains(refusal.Jobs, domain.JobMessageIndex) {
			t.Fatalf("bulk(%s)\nwanted: selection_incomplete naming message_index\ngot: %+v", blockedQuery, refusal)
		}
	}

	for i, direct := range []struct {
		query string
		want  int
	}{
		{query: `websocket:*`, want: 2},
		{query: fmt.Sprintf(`websocket = %q`, p.conns["ws_msgs"]), want: 1},
		{query: `websocket_message:*`, want: 1},
		{query: `stream_message:*`, want: 5},
	} {
		reqBody := fmt.Sprintf(`{"selection":{"query":%q,"as_of":%q},"highlight":%d}`, direct.query, asOf, i+5)
		r := requestControlAPI(p.server, http.MethodPost, "/traffic/bulk/highlight", reqBody)
		if r.Code != http.StatusOK {
			t.Fatalf("bulk(%s) while message_index incomplete\nwanted: 200\ngot: %d %s", direct.query, r.Code, r.Body.String())
		}
		var res struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &res); err != nil {
			t.Fatalf("decoding bulk result: %v", err)
		}
		if res.Count != direct.want {
			t.Fatalf("bulk(%s): wanted count %d, got %d", direct.query, direct.want, res.Count)
		}
	}
}
