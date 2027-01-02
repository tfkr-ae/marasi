package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestExtensionProjectAPI_WebSocketAndStreams(t *testing.T) {
	t.Parallel()

	t.Run("should expose stored WebSocket and stream reads to rigs and Workshop with Control API parity", func(t *testing.T) {
		server, lifecycle, _, _ := newProjectOpenServer(t)

		// Seed a WebSocket upgrade pair, connection, and messages (including binary 0..255).
		wsPairID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.proxy.TrafficRepo.InsertRequest(&domain.ProxyRequest{
			ID:          wsPairID,
			Scheme:      "wss",
			Method:      "GET",
			Host:        "ws.target.test",
			Path:        "/socket?v=2",
			Raw:         []byte("GET /socket?v=2 HTTP/1.1\r\nHost: ws.target.test\r\nUpgrade: websocket\r\n\r\n"),
			RequestedAt: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		closedAt := time.Date(2026, 12, 21, 9, 5, 0, 500000000, time.UTC)
		if err := lifecycle.proxy.WebSocketRepo.InsertConnection(&domain.WebSocketConnection{
			ID:                connID,
			RequestID:         wsPairID,
			State:             "closed",
			Transport:         "wss",
			Host:              "ws.target.test",
			Path:              "/socket?v=2",
			StartedAt:         time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
			ClosedAt:          &closedAt,
			CloseCode:         1000,
			CloseReason:       "normal",
			Deflate:           &domain.WebSocketDeflate{ServerNoContextTakeover: true, ClientMaxWindowBits: 15, ServerMaxWindowBits: 15},
			RemovedExtensions: []string{"permessage-bzip2"},
		}); err != nil {
			t.Fatal(err)
		}

		binaryPayload := make([]byte, 256)
		for i := range binaryPayload {
			binaryPayload[i] = byte(i)
		}
		time.Sleep(2 * time.Millisecond)
		wsMsg1, _ := uuid.NewV7()
		time.Sleep(2 * time.Millisecond)
		wsMsg2, _ := uuid.NewV7()
		for _, m := range []*domain.WebSocketMessage{
			{
				ID: wsMsg1, ConnectionID: connID, RequestID: wsPairID,
				Direction: "client", Opcode: 1, FrameCount: 1, Compressed: false,
				Payload: []byte(`{"op":"subscribe","channel":"orders"}`), IsBinary: false,
				CreatedAt: time.Date(2026, 12, 21, 9, 0, 1, 0, time.UTC),
				Metadata:  map[string]any{"note": "sub"},
			},
			{
				ID: wsMsg2, ConnectionID: connID, RequestID: wsPairID,
				Direction: "server", Opcode: 2, FrameCount: 3, Compressed: true,
				Payload: binaryPayload, IsBinary: true,
				CreatedAt: time.Date(2026, 12, 21, 9, 0, 2, 0, time.UTC),
				Metadata:  map[string]any{"frame": "bin"},
			},
		} {
			if err := lifecycle.proxy.WebSocketRepo.InsertMessage(m); err != nil {
				t.Fatal(err)
			}
		}

		// Seed a gRPC streamed pair and add the echo protobuf schema.
		grpcPairID, _ := uuid.NewV7()
		if err := lifecycle.proxy.TrafficRepo.InsertRequest(&domain.ProxyRequest{
			ID:          grpcPairID,
			Scheme:      "https",
			Method:      "POST",
			Host:        "grpc.target.test",
			Path:        "/test.Echo/PingPong",
			Raw:         []byte("POST /test.Echo/PingPong HTTP/2\r\n:authority: grpc.target.test\r\ncontent-type: application/grpc+proto\r\n\r\n"),
			RequestedAt: time.Date(2026, 12, 21, 9, 10, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.proxy.TrafficRepo.InsertResponse(&domain.ProxyResponse{
			ID:          grpcPairID,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "application/grpc+proto",
			Raw:         []byte("HTTP/2 200\r\ncontent-type: application/grpc+proto\r\n\r\n"),
			RespondedAt: time.Date(2026, 12, 21, 9, 10, 1, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
		if resp := requestControlAPI(server, http.MethodPost, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, echoFile))); resp.Code != http.StatusOK {
			t.Fatalf("add proto schema: %d %s", resp.Code, resp.Body.String())
		}

		flags0 := uint8(0)
		time.Sleep(2 * time.Millisecond)
		stMsg1, _ := uuid.NewV7()
		time.Sleep(2 * time.Millisecond)
		stMsg2, _ := uuid.NewV7()
		for _, m := range []*domain.StreamMessage{
			{
				ID: stMsg1, PairID: grpcPairID, Direction: domain.StreamDirectionRequest,
				Framing: "grpc", Flags: &flags0,
				Payload:   []byte{0x0a, 0x05, 'a', 'l', 'i', 'c', 'e'},
				CreatedAt: time.Date(2026, 12, 21, 9, 10, 0, 100000000, time.UTC),
				Metadata:  map[string]any{},
			},
			{
				ID: stMsg2, PairID: grpcPairID, Direction: domain.StreamDirectionResponse,
				Framing: "grpc", Flags: &flags0, Compressed: true,
				Payload:   []byte{0x0a, 0x03, 'b', 'o', 'b'},
				CreatedAt: time.Date(2026, 12, 21, 9, 10, 0, 200000000, time.UTC),
				Metadata:  map[string]any{"encoding": "gzip"},
			},
		} {
			if err := lifecycle.proxy.StreamRepo.InsertStreamMessage(m); err != nil {
				t.Fatal(err)
			}
		}

		// Install a rig with traffic:read that wraps payload bytes with marasi.bytes().
		ext := installAndApprovePackage(t, server, map[string]string{
			"manifest.json": `{
				"id": "tfkr/ws-stream-inspector",
				"name": "WS Stream Inspector",
				"version": "1.0.0",
				"permissions": ["traffic:read"]
			}`,
			"index.json": `{
				"hooks": [],
				"routes": {
					"ws_list": {"readonly": true},
					"ws_get": {"readonly": true},
					"ws_by_req": {"readonly": true},
					"ws_msgs": {"readonly": true},
					"ws_msg": {"readonly": true},
					"st_msgs": {"readonly": true},
					"st_msg": {"readonly": true}
				}
			}`,
			"routes.lua": `
local function normalize_msg(item)
	item.payload = marasi.bytes(item.payload)
	if type(item.metadata) == "table" and next(item.metadata) == nil then
		item.metadata = marasi.empty_object()
	end
	return item
end
local function encode_payloads(page)
	for _, item in ipairs(page.items) do
		normalize_msg(item)
	end
	return page
end
return {
	ws_list = { readonly = true, handler = function(i) return marasi:websocket():list(i.opts) end },
	ws_get = { readonly = true, handler = function(i) return marasi:websocket():get(i.id) end },
	ws_by_req = { readonly = true, handler = function(i) return marasi:websocket():get_by_request(i.request_id) end },
	ws_msgs = { readonly = true, handler = function(i) return encode_payloads(marasi:websocket():messages(i.id, i.opts)) end },
	ws_msg = { readonly = true, handler = function(i)
		return normalize_msg(marasi:websocket():message(i.connection_id, i.message_id))
	end },
	st_msgs = { readonly = true, handler = function(i) return encode_payloads(marasi:streams():messages(i.pair_id, i.opts)) end },
	st_msg = { readonly = true, handler = function(i)
		return normalize_msg(marasi:streams():message(i.pair_id, i.message_id, i.opts))
	end },
}
`,
		})

		// 1. Verify websocket:list, get, get_by_request match Control API.
		luaList := callExtensionFn(t, server, ext.ID.String(), "ws_list", `{}`)
		if luaList.Code != http.StatusOK {
			t.Fatalf("ws_list: %d %s", luaList.Code, luaList.Body.String())
		}
		var luaWSList webSocketConnectionList
		decodeResponse(t, luaList, &luaWSList)

		apiList := requestControlAPI(server, http.MethodGet, "/websocket", "")
		var apiWSList webSocketConnectionList
		decodeResponse(t, apiList, &apiWSList)
		if len(luaWSList.Items) != 1 || luaWSList.Items[0].ID != apiWSList.Items[0].ID || luaWSList.Items[0].MessageCount != 2 {
			t.Fatalf("ws_list mismatch:\nlua=%+v\napi=%+v", luaWSList, apiWSList)
		}

		luaByReq := callExtensionFn(t, server, ext.ID.String(), "ws_by_req", fmt.Sprintf(`{"request_id":%q}`, wsPairID))
		var byReqConn webSocketConnectionResponse
		decodeResponse(t, luaByReq, &byReqConn)
		if byReqConn.ID != connID || byReqConn.State != "closed" {
			t.Fatalf("ws_by_req unexpected: %+v", byReqConn)
		}

		// 2. Verify websocket:messages with direction + payload_prefix matches Control API.
		luaMsgs := callExtensionFn(t, server, ext.ID.String(), "ws_msgs", fmt.Sprintf(`{"id":%q,"opts":{"direction":"server","payload_prefix":10}}`, connID))
		if luaMsgs.Code != http.StatusOK {
			t.Fatalf("ws_msgs: %d %s", luaMsgs.Code, luaMsgs.Body.String())
		}
		var luaWSPage webSocketMessageList
		decodeResponse(t, luaMsgs, &luaWSPage)

		apiMsgs := requestControlAPI(server, http.MethodGet, "/websocket/"+connID.String()+"/message?direction=server&payload_prefix=10", "")
		if apiMsgs.Code != http.StatusOK {
			t.Fatalf("GET /websocket/.../message?direction=server: %d %s", apiMsgs.Code, apiMsgs.Body.String())
		}
		var apiWSPage webSocketMessageList
		decodeResponse(t, apiMsgs, &apiWSPage)

		if len(luaWSPage.Items) != 1 || len(apiWSPage.Items) != 1 {
			t.Fatalf("wanted 1 server message, lua=%d api=%d", len(luaWSPage.Items), len(apiWSPage.Items))
		}
		if !bytes.Equal(luaWSPage.Items[0].Payload, binaryPayload[:10]) || !bytes.Equal(apiWSPage.Items[0].Payload, binaryPayload[:10]) {
			t.Fatalf("payload_prefix mismatch: lua=%x api=%x", luaWSPage.Items[0].Payload, apiWSPage.Items[0].Payload)
		}
		if luaWSPage.Items[0].PayloadSize == nil || *luaWSPage.Items[0].PayloadSize != 256 || luaWSPage.Items[0].PayloadTruncated == nil || !*luaWSPage.Items[0].PayloadTruncated {
			t.Fatalf("unexpected payload_size/truncated: %+v", luaWSPage.Items[0])
		}

		// Control API invalid direction -> 400
		if badDir := requestControlAPI(server, http.MethodGet, "/websocket/"+connID.String()+"/message?direction=bogus", ""); badDir.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid websocket direction, got %d", badDir.Code)
		}

		// 3. Verify websocket:message returns full 256-byte binary payload.
		luaFull := callExtensionFn(t, server, ext.ID.String(), "ws_msg", fmt.Sprintf(`{"connection_id":%q,"message_id":%q}`, connID, wsMsg2))
		var fullMsg webSocketMessageResponse
		decodeResponse(t, luaFull, &fullMsg)
		if !bytes.Equal(fullMsg.Payload, binaryPayload) {
			t.Fatalf("full binary payload mismatch: len=%d", len(fullMsg.Payload))
		}

		// 4. Verify streams:messages with direction filter matches Control API.
		luaStMsgs := callExtensionFn(t, server, ext.ID.String(), "st_msgs", fmt.Sprintf(`{"pair_id":%q,"opts":{"direction":"response"}}`, grpcPairID))
		if luaStMsgs.Code != http.StatusOK {
			t.Fatalf("st_msgs: %d %s", luaStMsgs.Code, luaStMsgs.Body.String())
		}
		var luaStPage streamMessageList
		decodeResponse(t, luaStMsgs, &luaStPage)

		apiStMsgs := requestControlAPI(server, http.MethodGet, "/stream/"+grpcPairID.String()+"/message?direction=response", "")
		if apiStMsgs.Code != http.StatusOK {
			t.Fatalf("GET /stream/.../message?direction=response: %d %s", apiStMsgs.Code, apiStMsgs.Body.String())
		}
		var apiStPage streamMessageList
		decodeResponse(t, apiStMsgs, &apiStPage)

		if len(luaStPage.Items) != 1 || len(apiStPage.Items) != 1 || luaStPage.Items[0].ID != stMsg2 || apiStPage.Items[0].ID != stMsg2 {
			t.Fatalf("streams direction=response mismatch: lua=%+v api=%+v", luaStPage, apiStPage)
		}
		if badDir := requestControlAPI(server, http.MethodGet, "/stream/"+grpcPairID.String()+"/message?direction=client", ""); badDir.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid stream direction, got %d", badDir.Code)
		}

		// 5. Verify streams:message decodes named protobuf form via open project's ProtoSchemas and matches GET /stream/{pair_id}/message/{id}.
		luaStMsg := callExtensionFn(t, server, ext.ID.String(), "st_msg", fmt.Sprintf(`{"pair_id":%q,"message_id":%q}`, grpcPairID, stMsg1))
		if luaStMsg.Code != http.StatusOK {
			t.Fatalf("st_msg: %d %s", luaStMsg.Code, luaStMsg.Body.String())
		}
		var luaStDetail streamMessageWithText
		decodeResponse(t, luaStMsg, &luaStDetail)

		apiStMsg := requestControlAPI(server, http.MethodGet, "/stream/"+grpcPairID.String()+"/message/"+stMsg1.String(), "")
		var apiStDetail streamMessageWithText
		decodeResponse(t, apiStMsg, &apiStDetail)

		if luaStDetail.Form == nil || *luaStDetail.Form != "named" || luaStDetail.Text == nil || *luaStDetail.Text != *apiStDetail.Text {
			t.Fatalf("streams:message text/form mismatch:\nlua=%+v\napi=%+v", luaStDetail, apiStDetail)
		}

		// 6. Verify Workshop Bench script can also call marasi:websocket() and marasi:streams().
		wsScript := fmt.Sprintf(`
local conns = marasi:websocket():list()
local msg = marasi:websocket():message(%q, %q)
local sm = marasi:streams():message(%q, %q)
return {
	conns = #conns.items,
	ws_b64 = marasi.bytes(msg.payload),
	st_form = sm.form,
	st_text = sm.text,
}
`, connID, wsMsg2, grpcPairID, stMsg1)
		scriptBody, _ := json.Marshal(map[string]any{"code": wsScript})
		runResp := requestControlAPI(server, http.MethodPost, "/workshop/run", string(scriptBody))
		if runResp.Code != http.StatusOK {
			t.Fatalf("workshop run: %d %s", runResp.Code, runResp.Body.String())
		}
		var runOut struct {
			Run struct {
				Status string         `json:"status"`
				Result map[string]any `json:"result"`
			} `json:"run"`
		}
		decodeResponse(t, runResp, &runOut)
		if runOut.Run.Status != "ok" && runOut.Run.Status != "completed" {
			t.Fatalf("unexpected workshop status: %+v (%s)", runOut, runResp.Body.String())
		}
		if runOut.Run.Result["conns"] != float64(1) || runOut.Run.Result["st_form"] != "named" {
			t.Fatalf("unexpected workshop result: %+v", runOut)
		}
		if gotBytes, err := base64.StdEncoding.DecodeString(runOut.Run.Result["ws_b64"].(string)); err != nil || !bytes.Equal(gotBytes, binaryPayload) {
			t.Fatalf("workshop binary payload mismatch: len=%d err=%v", len(gotBytes), err)
		}
		if !strings.Contains(runOut.Run.Result["st_text"].(string), `name: "alice"`) {
			t.Fatalf("unexpected workshop stream text: %v", runOut.Run.Result["st_text"])
		}
	})
}
