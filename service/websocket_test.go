package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestWebSocketConnectionControlRoutesAndEvents(t *testing.T) {
	t.Parallel()

	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t)
	stream, events := connectEventStream(t, control.URL)
	defer stream.Body.Close()

	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
	defer connection.Close()
	response, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		response.Body.Close()
		t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusSwitchingProtocols, response.StatusCode)
	}

	openedData := readWebSocketEventData(t, events, "websocket.opened")
	var opened struct {
		ID        uuid.UUID `json:"id"`
		RequestID uuid.UUID `json:"request_id"`
		State     string    `json:"state"`
	}
	if err := json.Unmarshal([]byte(openedData), &opened); err != nil {
		t.Fatalf("decoding websocket.opened: %v", err)
	}
	if opened.ID == uuid.Nil || opened.RequestID == uuid.Nil || opened.State != "open" {
		t.Fatalf("\nwanted:\nconnection and request IDs with state open\ngot:\n%s", openedData)
	}

	connectionPath := "/websocket/" + opened.ID.String()
	openedBody := waitForWebSocketState(t, control.URL+connectionPath, "open")
	if got := string(openedBody); got != openedData+"\n" {
		t.Fatalf("\nwanted event and get to have the same connection JSON:\n%s\ngot:\n%s", openedData+"\n", got)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(openedBody, &fields); err != nil {
		t.Fatalf("decoding websocket connection: %v", err)
	}
	for _, name := range []string{"id", "request_id", "state", "transport", "host", "path", "started_at", "closed_at", "close_code", "close_reason", "deflate", "removed_extensions", "message_count"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("\nwanted:\n%s field\ngot:\n%s", name, openedBody)
		}
	}
	if _, ok := fields["connection_id"]; ok {
		t.Fatalf("\nwanted:\nno connection_id field\ngot:\n%s", openedBody)
	}
	if string(fields["closed_at"]) != "null" {
		t.Fatalf("\nwanted:\nclosed_at null\ngot:\n%s", fields["closed_at"])
	}
	var startedAt string
	if err := json.Unmarshal(fields["started_at"], &startedAt); err != nil {
		t.Fatalf("decoding started_at: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, startedAt); err != nil {
		t.Fatalf("started_at is not RFC3339: %s", startedAt)
	}

	assertWebSocketControlResponse(t, control.URL+"/traffic/"+opened.RequestID.String()+"/websocket", http.StatusOK, openedBody)
	assertWebSocketControlResponse(t, control.URL+"/websocket/"+opened.RequestID.String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
	assertWebSocketControlResponse(t, control.URL+"/traffic/"+opened.ID.String()+"/websocket", http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
	assertWebSocketControlResponse(t, control.URL+"/websocket/not-a-uuid", http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
	assertWebSocketControlResponse(t, control.URL+"/traffic/not-a-uuid/websocket", http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
	unknownID := uuid.New()
	assertWebSocketControlResponse(t, control.URL+"/websocket/"+unknownID.String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
	assertWebSocketControlResponse(t, control.URL+"/traffic/"+unknownID.String()+"/websocket", http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))

	if err := marasiws.WriteFrame(connection, marasiws.Frame{
		Fin:     true,
		Opcode:  marasiws.OpClose,
		Payload: []byte{0x03, 0xe8},
	}, true); err != nil {
		t.Fatalf("sending websocket close frame: %v", err)
	}
	closedData := readWebSocketEventData(t, events, "websocket.closed")
	closedBody := waitForWebSocketState(t, control.URL+connectionPath, "closed")
	if got := string(closedBody); got != closedData+"\n" {
		t.Fatalf("\nwanted event and closed get to have the same connection JSON:\n%s\ngot:\n%s", closedData+"\n", got)
	}
	assertWebSocketControlResponse(t, control.URL+"/traffic/"+opened.RequestID.String()+"/websocket", http.StatusOK, closedBody)
}

func TestWebSocketHandshakeEndedEvent(t *testing.T) {
	t.Parallel()

	t.Run("should publish failed when the upstream accepts what the proxy cannot honour", func(t *testing.T) {
		control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t)
		stream, events := connectEventStream(t, control.URL)
		defer stream.Body.Close()

		// The fixture origin accepts client_max_window_bits=10, above the offered 9.
		connection, _ := upgradeWebSocketThroughProxy(t, proxyAddress, originURL, "permessage-deflate; client_max_window_bits=9")
		defer connection.Close()

		assertWebSocketHandshakeEnded(t, control.URL, events, "failed")
	})

	t.Run("should publish dropped when Checkpoint drops the upgrade response", func(t *testing.T) {
		control, originURL, proxyAddress, proxy, _ := newWebSocketControlFixture(t)
		stream, events := connectEventStream(t, control.URL)
		defer stream.Body.Close()
		proxy.SetIntercept(true)

		connection, _ := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
		defer connection.Close()
		requestItem := waitForCheckpointItem(t, control.URL, "request")
		postWebSocketControl(t, control.URL+"/checkpoint/"+requestItem.String()+"/forward", `{}`)
		responseItem := waitForCheckpointItem(t, control.URL, "response")
		postWebSocketControl(t, control.URL+"/checkpoint/"+responseItem.String()+"/drop", `{}`)

		assertWebSocketHandshakeEnded(t, control.URL, events, "dropped")
	})
}

// assertWebSocketHandshakeEnded reads websocket.handshake_ended and requires
// GET /traffic/{request_id} to show its state as soon as the event arrives.
func assertWebSocketHandshakeEnded(t *testing.T, controlURL string, events *bufio.Reader, state string) {
	t.Helper()
	data := readWebSocketEventData(t, events, "websocket.handshake_ended")
	var ended struct {
		RequestID uuid.UUID `json:"request_id"`
		State     string    `json:"state"`
	}
	if err := json.Unmarshal([]byte(data), &ended); err != nil {
		t.Fatalf("decoding websocket.handshake_ended: %v", err)
	}
	if want := fmt.Sprintf(`{"request_id":%q,"state":%q}`, ended.RequestID, state); data != want {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, data)
	}

	response, err := http.Get(controlURL + "/traffic/" + ended.RequestID.String())
	if err != nil {
		t.Fatalf("getting traffic: %v", err)
	}
	defer response.Body.Close()
	var pair struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.NewDecoder(response.Body).Decode(&pair); err != nil {
		t.Fatalf("decoding traffic: %v", err)
	}
	if got := pair.Metadata["websocket.state"]; got != state {
		t.Fatalf("\nwanted websocket.state:\n%s\ngot:\n%v", state, got)
	}
}

// waitForCheckpointItem returns the ID of the first held Checkpoint item of itemType.
func waitForCheckpointItem(t *testing.T, controlURL, itemType string) uuid.UUID {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		response, err := http.Get(controlURL + "/checkpoint")
		if err == nil {
			var list struct {
				Items []struct {
					ID   uuid.UUID `json:"id"`
					Type string    `json:"type"`
				} `json:"items"`
			}
			decodeErr := json.NewDecoder(response.Body).Decode(&list)
			response.Body.Close()
			for _, item := range list.Items {
				if decodeErr == nil && item.Type == itemType {
					return item.ID
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for a held %s Checkpoint item", itemType)
	return uuid.Nil
}

func postWebSocketControl(t *testing.T, endpoint, body string) {
	t.Helper()
	response, err := http.Post(endpoint, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("posting %s: %v", endpoint, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		got, _ := io.ReadAll(response.Body)
		t.Fatalf("\nwanted:\n%d from %s\ngot:\n%d %s", http.StatusOK, endpoint, response.StatusCode, got)
	}
}

func TestWebSocketConnectionNegotiatedExtensions(t *testing.T) {
	t.Parallel()

	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t)
	stream, events := connectEventStream(t, control.URL)
	defer stream.Body.Close()

	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL, "x-foo, permessage-deflate; client_max_window_bits")
	defer connection.Close()
	response, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	response.Body.Close()
	if got := response.Header.Get("Sec-WebSocket-Extensions"); got != "permessage-deflate; server_no_context_takeover; client_max_window_bits=10" {
		t.Fatalf("\nwanted:\nthe origin's deflate accept\ngot:\n%q", got)
	}

	openedData := readWebSocketEventData(t, events, "websocket.opened")
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(openedData), &fields); err != nil {
		t.Fatalf("decoding websocket.opened: %v", err)
	}
	wantDeflate := `{"server_no_context_takeover":true,"client_no_context_takeover":false,"server_max_window_bits":15,"client_max_window_bits":10}`
	if got := string(fields["deflate"]); got != wantDeflate {
		t.Fatalf("\nwanted deflate:\n%s\ngot:\n%s", wantDeflate, got)
	}
	if got := string(fields["removed_extensions"]); got != `["x-foo"]` {
		t.Fatalf("\nwanted removed_extensions:\n%s\ngot:\n%s", `["x-foo"]`, got)
	}

	var opened struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal([]byte(openedData), &opened); err != nil {
		t.Fatalf("decoding websocket.opened: %v", err)
	}
	body := waitForWebSocketState(t, control.URL+"/websocket/"+opened.ID.String(), "open")
	if got := string(body); got != openedData+"\n" {
		t.Fatalf("\nwanted stored connection JSON:\n%s\ngot:\n%s", openedData+"\n", got)
	}
}

func TestWebSocketInjectCompression(t *testing.T) {
	t.Parallel()

	upstreamFrames := make(chan marasiws.Frame, 4)
	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t, upstreamFrames)
	stream, events := connectEventStream(t, control.URL)
	t.Cleanup(func() { stream.Body.Close() })
	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL, "permessage-deflate; client_max_window_bits")
	t.Cleanup(func() { connection.Close() })
	upgrade, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	upgrade.Body.Close()
	var opened struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal([]byte(readWebSocketEventData(t, events, "websocket.opened")), &opened); err != nil {
		t.Fatalf("decoding opened connection: %v", err)
	}
	path := control.URL + "/websocket/" + opened.ID.String() + "/inject"
	waitForWebSocketState(t, control.URL+"/websocket/"+opened.ID.String(), "open")
	text := strings.Repeat("a", 200)
	encoded := base64.StdEncoding.EncodeToString([]byte(text))

	for _, test := range []struct {
		name       string
		compress   string
		compressed bool
	}{
		{name: "should compress by default on a deflate connection", compressed: true},
		{name: "should compress when compress is auto", compress: `,"compress":"auto"`, compressed: true},
		{name: "should not compress when compress is never", compress: `,"compress":"never"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"direction":"client","opcode":1,"payload":"` + encoded + `"` + test.compress + `}`
			response, err := http.Post(path, "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("injecting: %v", err)
			}
			var stored struct {
				Payload    []byte `json:"payload"`
				Compressed bool   `json:"compressed"`
			}
			err = json.NewDecoder(response.Body).Decode(&stored)
			response.Body.Close()
			readWebSocketEventData(t, events, "websocket.message")
			if err != nil || response.StatusCode != http.StatusOK || stored.Compressed != test.compressed || string(stored.Payload) != text {
				t.Fatalf("\nwanted:\n200, compressed %v, the uncompressed payload\ngot:\n%d, %+v, %v", test.compressed, response.StatusCode, stored, err)
			}
			select {
			case frame := <-upstreamFrames:
				if frame.Rsv1 != test.compressed || test.compressed == (string(frame.Payload) == text) {
					t.Fatalf("\nwanted upstream frame:\nRSV1 %v\ngot:\n%+v", test.compressed, frame)
				}
			case <-time.After(time.Second):
				t.Fatal("upstream did not receive injected frame")
			}
		})
	}

	t.Run("should reject an unknown compress value", func(t *testing.T) {
		for _, compress := range []string{`"sometimes"`, `null`, `true`} {
			assertWebSocketInjectError(t, path, `{"direction":"client","opcode":1,"compress":`+compress+`}`, http.StatusBadRequest, "invalid_websocket_request")
		}
	})
}

func TestWebSocketConnectionList(t *testing.T) {
	t.Parallel()

	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t)

	t.Run("should return an empty page", func(t *testing.T) {
		assertWebSocketControlResponse(t, control.URL+"/websocket", http.StatusOK, []byte("{\"items\":[],\"next_cursor\":null}\n"))
	})

	t.Run("should reject invalid paging and ignore unknown parameters", func(t *testing.T) {
		for _, query := range []string{"limit=0", "limit=501", "limit=abc", "limit=1.5", "limit=", "cursor=bad", "cursor="} {
			assertWebSocketControlResponse(t, control.URL+"/websocket?"+query, http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
		}
		assertWebSocketControlResponse(t, control.URL+"/websocket?state=closed", http.StatusOK, []byte("{\"items\":[],\"next_cursor\":null}\n"))
	})

	t.Run("should page saved open closed and error connections by id", func(t *testing.T) {
		stream, events := connectEventStream(t, control.URL)
		defer stream.Body.Close()
		var ids []uuid.UUID
		var bodies []string
		for i := range 3 {
			connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
			t.Cleanup(func() { connection.Close() })
			response, err := http.ReadResponse(bufio.NewReader(connection), request)
			if err != nil {
				t.Fatalf("\nwanted:\nwebsocket upgrade response\ngot:\n%v", err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("\nwanted:\n101 upgrade\ngot:\n%d", response.StatusCode)
			}
			var opened struct {
				ID uuid.UUID `json:"id"`
			}
			if err := json.Unmarshal([]byte(readWebSocketEventData(t, events, "websocket.opened")), &opened); err != nil {
				t.Fatalf("\nwanted:\ndecoded websocket.opened event\ngot:\n%v", err)
			}
			ids = append(ids, opened.ID)
			path := control.URL + "/websocket/" + opened.ID.String()
			waitForWebSocketState(t, path, "open")
			if i == 1 {
				if err := marasiws.WriteFrame(connection, marasiws.Frame{Fin: true, Opcode: marasiws.OpClose, Payload: []byte{0x03, 0xe8}}, true); err != nil {
					t.Fatalf("\nwanted:\nwebsocket close frame sent\ngot:\n%v", err)
				}
				bodies = append(bodies, strings.TrimSpace(string(waitForWebSocketState(t, path, "closed"))))
			} else if i == 2 {
				connection.Close()
				bodies = append(bodies, strings.TrimSpace(string(waitForWebSocketState(t, path, "error"))))
			} else {
				bodies = append(bodies, strings.TrimSpace(string(waitForWebSocketState(t, path, "open"))))
			}
		}
		if !(ids[0].String() < ids[1].String() && ids[1].String() < ids[2].String()) {
			t.Fatalf("\nwanted:\nascending connection IDs from sequential upgrades\ngot:\n%v", ids)
		}
		firstPage := fmt.Sprintf(`{"items":[%s,%s],"next_cursor":"%s"}`+"\n", bodies[2], bodies[1], ids[1])
		assertWebSocketControlResponse(t, control.URL+"/websocket?limit=2&state=open", http.StatusOK, []byte(firstPage))
		assertWebSocketControlResponse(t, control.URL+"/websocket?limit=2&cursor="+ids[1].String(), http.StatusOK, []byte(fmt.Sprintf(`{"items":[%s],"next_cursor":null}`+"\n", bodies[0])))
		assertWebSocketControlResponse(t, control.URL+"/websocket?cursor="+uuid.Nil.String(), http.StatusOK, []byte("{\"items\":[],\"next_cursor\":null}\n"))
		assertWebSocketControlResponse(t, control.URL+"/websocket", http.StatusOK, []byte(fmt.Sprintf(`{"items":[%s,%s,%s],"next_cursor":null}`+"\n", bodies[2], bodies[1], bodies[0])))
	})
}

func TestWebSocketMessageList(t *testing.T) {
	t.Parallel()

	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t)
	stream, events := connectEventStream(t, control.URL)
	defer stream.Body.Close()
	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
	t.Cleanup(func() { connection.Close() })
	response, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("\nwanted:\n101 upgrade\ngot:\n%d", response.StatusCode)
	}
	var opened struct {
		ID        uuid.UUID `json:"id"`
		RequestID uuid.UUID `json:"request_id"`
	}
	if err := json.Unmarshal([]byte(readWebSocketEventData(t, events, "websocket.opened")), &opened); err != nil {
		t.Fatalf("decoding websocket.opened: %v", err)
	}
	path := control.URL + "/websocket/" + opened.ID.String() + "/message"
	waitForWebSocketState(t, control.URL+"/websocket/"+opened.ID.String(), "open")
	assertWebSocketControlResponse(t, path, http.StatusOK, []byte("{\"items\":[],\"next_cursor\":null,\"index\":{\"complete\":true}}\n"))
	assertWebSocketControlResponse(t, control.URL+"/websocket/"+uuid.New().String()+"/message", http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
	assertWebSocketControlResponse(t, control.URL+"/websocket/not-a-uuid/message", http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
	for _, query := range []string{"limit=0", "limit=501", "limit=abc", "limit=", "cursor=bad", "cursor="} {
		assertWebSocketControlResponse(t, path+"?"+query, http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
	}
	for _, rawQuery := range []string{"limit=%ZZ", "cursor=%ZZ"} {
		req, err := http.NewRequest(http.MethodGet, path, nil)
		if err != nil {
			t.Fatalf("creating message page request: %v", err)
		}
		req.URL.RawQuery = rawQuery
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("getting malformed message page: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("reading malformed message page: %v", err)
		}
		if res.StatusCode != http.StatusBadRequest || string(body) != "{\"error\":\"bad_request\"}\n" {
			t.Fatalf("\nwanted:\n400 bad_request for %s\ngot:\n%d %s", rawQuery, res.StatusCode, body)
		}
	}
	for _, rawQuery := range []string{"limit=1&ignored=%ZZ", "limit=1&ignored=a;b"} {
		req, err := http.NewRequest(http.MethodGet, path, nil)
		if err != nil {
			t.Fatalf("creating message page request: %v", err)
		}
		req.URL.RawQuery = rawQuery
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("getting page with unknown parameter: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("reading page with unknown parameter: %v", err)
		}
		if res.StatusCode != http.StatusOK || string(body) != "{\"items\":[],\"next_cursor\":null,\"index\":{\"complete\":true}}\n" {
			t.Fatalf("\nwanted:\n200 empty page for %s\ngot:\n%d %s", rawQuery, res.StatusCode, body)
		}
	}
	assertWebSocketControlResponse(t, path+"/"+uuid.New().String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
	wrongMethod, err := http.Post(path, "application/json", nil)
	if err != nil {
		t.Fatalf("posting to message list: %v", err)
	}
	wrongMethod.Body.Close()
	if wrongMethod.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("\nwanted:\n405 for POST /message\ngot:\n%d", wrongMethod.StatusCode)
	}

	type messageEvent struct {
		ID           uuid.UUID `json:"id"`
		ConnectionID uuid.UUID `json:"connection_id"`
		RequestID    uuid.UUID `json:"request_id"`
		Direction    string    `json:"direction"`
		Opcode       int       `json:"opcode"`
		FrameCount   int       `json:"frame_count"`
		Payload      string    `json:"payload"`
		IsBinary     bool      `json:"is_binary"`
		CreatedAt    string    `json:"created_at"`
	}
	waitForPage := func(t *testing.T, query, want string) {
		t.Helper()
		var page []byte
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			res, err := http.Get(path + query)
			if err != nil {
				t.Fatalf("getting message page: %v", err)
			}
			page, err = io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatalf("reading message page: %v", err)
			}
			if string(page) == want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, page)
	}
	var topPage string

	t.Run("should store a control frame at once and a fragmented message once complete", func(t *testing.T) {
		for _, frame := range []marasiws.Frame{
			{Fin: false, Opcode: marasiws.OpText, Payload: []byte("first")},
			{Fin: true, Opcode: marasiws.OpPing},
		} {
			if err := marasiws.WriteFrame(connection, frame, true); err != nil {
				t.Fatalf("writing websocket frame: %v", err)
			}
		}
		progressData := readWebSocketEventData(t, events, "websocket.progress")
		var progress struct {
			MessageID    uuid.UUID `json:"message_id"`
			ConnectionID uuid.UUID `json:"connection_id"`
			RequestID    uuid.UUID `json:"request_id"`
			Direction    string    `json:"direction"`
			Opcode       int       `json:"opcode"`
			Bytes        int64     `json:"bytes"`
			Frames       int       `json:"frames"`
		}
		if err := json.Unmarshal([]byte(progressData), &progress); err != nil {
			t.Fatalf("decoding progress event: %v", err)
		}
		if progress.MessageID == uuid.Nil || progress.ConnectionID != opened.ID || progress.RequestID != opened.RequestID || progress.Direction != "client" || progress.Opcode != 1 || progress.Bytes != 5 || progress.Frames != 1 {
			t.Fatalf("\nwanted:\nprogress for a 5-byte client text message, 1 frame\ngot:\n%s", progressData)
		}

		ping := readWebSocketEventData(t, events, "websocket.message")
		var second messageEvent
		if err := json.Unmarshal([]byte(ping), &second); err != nil {
			t.Fatalf("decoding ping event: %v", err)
		}
		if second.ID == uuid.Nil || second.ID == progress.MessageID || second.ConnectionID != opened.ID || second.RequestID != opened.RequestID || second.Direction != "client" || second.Opcode != 9 || second.FrameCount != 1 || second.Payload != "" || second.IsBinary || second.CreatedAt == "" || !strings.Contains(ping, `"metadata":{}`) || strings.Contains(ping, `"fin"`) {
			t.Fatalf("\nwanted:\nempty client ping with full message fields and no fin\ngot:\n%s", ping)
		}
		// The event precedes the asynchronous database flush. The unfinished
		// message is not stored yet.
		waitForPage(t, "?limit=1&ignored=yes", fmt.Sprintf(`{"items":[%s],"next_cursor":null,"index":{"complete":true}}`+"\n", ping))
		topPage = fmt.Sprintf(`{"items":[%s],"next_cursor":"%s","index":{"complete":true}}`+"\n", ping, second.ID)

		if err := marasiws.WriteFrame(connection, marasiws.Frame{Fin: true, Opcode: marasiws.OpContinuation, Payload: []byte(" last")}, true); err != nil {
			t.Fatalf("finishing fragment: %v", err)
		}
		whole := readWebSocketEventData(t, events, "websocket.message")
		var first messageEvent
		if err := json.Unmarshal([]byte(whole), &first); err != nil {
			t.Fatalf("decoding message event: %v", err)
		}
		if first.ID != progress.MessageID || first.ConnectionID != opened.ID || first.RequestID != opened.RequestID || first.Direction != "client" || first.Opcode != 1 || first.FrameCount != 2 || first.Payload != "Zmlyc3QgbGFzdA==" || first.IsBinary || first.CreatedAt == "" {
			t.Fatalf("\nwanted:\nwhole client text message with the progress ID, 2 frames\ngot:\n%s", whole)
		}
		if _, err := time.Parse(time.RFC3339, first.CreatedAt); err != nil {
			t.Fatalf("invalid message timestamp %q: %v", first.CreatedAt, err)
		}
		// The message keeps the ID it got when its first frame arrived.
		waitForPage(t, "?limit=1&cursor="+second.ID.String(), fmt.Sprintf(`{"items":[%s],"next_cursor":null,"index":{"complete":true}}`+"\n", whole))
		assertWebSocketControlResponse(t, path+"?limit=1", http.StatusOK, []byte(topPage))
		assertWebSocketControlResponse(t, path+"?cursor="+uuid.Nil.String(), http.StatusOK, []byte("{\"items\":[],\"next_cursor\":null,\"index\":{\"complete\":true}}\n"))
	})

	t.Run("should publish a dropped frame only after Checkpoint resolves it", func(t *testing.T) {
		wantContinuation := topPage
		res, err := http.Post(control.URL+"/checkpoint/websocket-intercept", "application/json", strings.NewReader(`{"websocket_intercept":true}`))
		if err != nil {
			t.Fatalf("enabling websocket Checkpoint: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("\nwanted:\n200 enabling Checkpoint\ngot:\n%d", res.StatusCode)
		}
		if err := marasiws.WriteFrame(connection, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte("drop me")}, true); err != nil {
			t.Fatalf("sending held frame: %v", err)
		}
		held := readWebSocketEventData(t, events, "checkpoint.held")
		var item struct {
			ID uuid.UUID `json:"id"`
		}
		if err := json.Unmarshal([]byte(held), &item); err != nil || item.ID == uuid.Nil {
			t.Fatalf("\nwanted:\ncheckpoint.held with a message ID\ngot:\n%s, %v", held, err)
		}
		// While held, the message has not been stored or published as websocket.message.
		assertWebSocketControlResponse(t, path+"?limit=1", http.StatusOK, []byte(wantContinuation))
		res, err = http.Post(control.URL+"/checkpoint/"+item.ID.String()+"/drop", "application/json", nil)
		if err != nil {
			t.Fatalf("dropping held frame: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("\nwanted:\n200 dropping frame\ngot:\n%d", res.StatusCode)
		}
		dropped := readWebSocketEventData(t, events, "websocket.message")
		var message struct {
			ID       uuid.UUID      `json:"id"`
			Payload  string         `json:"payload"`
			Metadata map[string]any `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(dropped), &message); err != nil {
			t.Fatalf("decoding dropped event: %v", err)
		}
		if message.ID != item.ID || message.Payload != "ZHJvcCBtZQ==" || message.Metadata["dropped"] != true {
			t.Fatalf("\nwanted:\nstored dropped frame with held ID and original payload\ngot:\n%s", dropped)
		}
		waitForPage(t, "?limit=1", fmt.Sprintf(`{"items":[%s],"next_cursor":"%s","index":{"complete":true}}`+"\n", dropped, item.ID))
	})
}

func TestWebSocketInject(t *testing.T) {
	t.Parallel()

	upstreamFrames := make(chan marasiws.Frame, 4)
	control, originURL, proxyAddress, proxy, _ := newWebSocketControlFixture(t, upstreamFrames)
	stream, events := connectEventStream(t, control.URL)
	t.Cleanup(func() { stream.Body.Close() })
	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
	t.Cleanup(func() { connection.Close() })
	upgrade, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	upgrade.Body.Close()
	if upgrade.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("\nwanted:\n101 upgrade\ngot:\n%d", upgrade.StatusCode)
	}
	var opened struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal([]byte(readWebSocketEventData(t, events, "websocket.opened")), &opened); err != nil {
		t.Fatalf("decoding opened connection: %v", err)
	}
	path := "/websocket/" + opened.ID.String() + "/inject"
	waitForWebSocketState(t, control.URL+"/websocket/"+opened.ID.String(), "open")

	t.Run("should inject client and server frames and return the stored message", func(t *testing.T) {
		for _, test := range []struct {
			direction string
			opcode    int
			payload   string
		}{
			{direction: "client", opcode: 1, payload: "aGVsbG8="},
			{direction: "server", opcode: 2, payload: "AAEC"},
		} {
			body := fmt.Sprintf(`{"direction":%q,"opcode":%d,"payload":%q}`, test.direction, test.opcode, test.payload)
			response, err := http.Post(control.URL+path, "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("injecting %s frame: %v", test.direction, err)
			}
			stored, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				t.Fatalf("reading injection response: %v", err)
			}
			event := readWebSocketEventData(t, events, "websocket.message")
			if response.StatusCode != http.StatusOK || string(stored) != event+"\n" {
				t.Fatalf("\nwanted:\n200 and message event %s\ngot:\n%d %s", event, response.StatusCode, stored)
			}
			var message struct {
				ConnectionID uuid.UUID      `json:"connection_id"`
				Direction    string         `json:"direction"`
				Opcode       int            `json:"opcode"`
				Payload      string         `json:"payload"`
				Metadata     map[string]any `json:"metadata"`
			}
			if err := json.Unmarshal(stored, &message); err != nil {
				t.Fatalf("decoding injected message: %v", err)
			}
			if message.ConnectionID != opened.ID || message.Direction != test.direction || message.Opcode != test.opcode || message.Payload != test.payload || message.Metadata["injected"] != true {
				t.Fatalf("\nwanted:\n%s opcode %d payload %q and injected metadata\ngot:\n%s", test.direction, test.opcode, test.payload, stored)
			}
			if test.direction == "client" {
				select {
				case frame := <-upstreamFrames:
					if !frame.Masked || string(frame.Payload) != "hello" {
						t.Fatalf("\nwanted:\nmasked upstream hello\ngot:\n%+v", frame)
					}
				case <-time.After(time.Second):
					t.Fatal("upstream did not receive injected frame")
				}
			} else {
				frame, err := marasiws.ReadFrame(connection)
				if err != nil || frame.Masked || string(frame.Payload) != string([]byte{0, 1, 2}) {
					t.Fatalf("\nwanted:\nunmasked browser frame with binary payload\ngot:\n%+v, %v", frame, err)
				}
			}
		}
	})

	t.Run("should reject malformed input and distinguish missing from non-live connections", func(t *testing.T) {
		for _, body := range []string{`{}`, `null`, `{"direction":"client"}`, `{"direction":"sideways","opcode":1}`, `{"direction":"client","opcode":-1}`, `{"direction":"client","opcode":16}`, `{"direction":"client","opcode":1.5}`, `{"direction":"client","opcode":null}`, `{"direction":null,"opcode":1}`, `{"direction":"client","opcode":1,"payload":null}`, `{"direction":"client","opcode":1,"payload":"bad!"}`, `{"direction":"client","opcode":1,"payload":[1,2]}`, `{"direction":"client","opcode":1,"extra":true}`, `{"direction":"client","opcode":1} {}`} {
			assertWebSocketInjectError(t, control.URL+path, body, http.StatusBadRequest, "invalid_websocket_request")
		}
		assertWebSocketInjectError(t, control.URL+"/websocket/not-a-uuid/inject", `{}`, http.StatusBadRequest, "bad_request")
		assertWebSocketInjectError(t, control.URL+"/websocket/"+uuid.New().String()+"/inject", `{"direction":"client","opcode":1}`, http.StatusNotFound, "not_found")
		live, exists := proxy.WebSocketRegistry.Get(opened.ID)
		if !exists {
			t.Fatal("opened connection missing from live registry")
		}
		proxy.WebSocketRegistry.Remove(opened.ID)
		t.Cleanup(func() {
			if _, exists := proxy.WebSocketRegistry.Get(opened.ID); !exists {
				_ = proxy.WebSocketRegistry.Add(live)
			}
		})
		assertWebSocketInjectError(t, control.URL+path, `{"direction":"client","opcode":1}`, http.StatusConflict, "websocket_not_open")
		if err := proxy.WebSocketRegistry.Add(live); err != nil {
			t.Fatalf("restoring live connection: %v", err)
		}
	})

	t.Run("should send an empty frame when payload is omitted", func(t *testing.T) {
		response, err := http.Post(control.URL+path, "application/json", strings.NewReader(`{"direction":"client","opcode":9}`))
		if err != nil {
			t.Fatalf("injecting empty ping: %v", err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"payload":""`) {
			t.Fatalf("\nwanted:\n200 with empty payload\ngot:\n%d %s, %v", response.StatusCode, body, err)
		}
		readWebSocketEventData(t, events, "websocket.message")
		select {
		case frame := <-upstreamFrames:
			if frame.Opcode != marasiws.OpPing || len(frame.Payload) != 0 {
				t.Fatalf("\nwanted:\nempty ping upstream\ngot:\n%+v", frame)
			}
		case <-time.After(time.Second):
			t.Fatal("upstream did not receive empty ping")
		}
	})

	t.Run("should block for Checkpoint then return the edited or dropped stored message", func(t *testing.T) {
		response, err := http.Post(control.URL+"/checkpoint/websocket-intercept", "application/json", strings.NewReader(`{"websocket_intercept":true}`))
		if err != nil {
			t.Fatalf("enabling Checkpoint: %v", err)
		}
		response.Body.Close()
		for _, test := range []struct {
			name    string
			resolve string
			payload string
			dropped bool
		}{
			{name: "forward", resolve: "/forward", payload: "ZWRpdGVk"},
			{name: "drop", resolve: "/drop", payload: "aG9sZA==", dropped: true},
		} {
			t.Run("should "+test.name, func(t *testing.T) {
				result := make(chan *http.Response, 1)
				failures := make(chan error, 1)
				go func() {
					res, err := http.Post(control.URL+path, "application/json", strings.NewReader(`{"direction":"client","opcode":1,"payload":"aG9sZA=="}`))
					if err != nil {
						failures <- err
						return
					}
					result <- res
				}()
				held := readWebSocketEventData(t, events, "checkpoint.held")
				var item struct {
					ID uuid.UUID `json:"id"`
				}
				if err := json.Unmarshal([]byte(held), &item); err != nil || item.ID == uuid.Nil {
					t.Fatalf("decoding held message %s: %v", held, err)
				}
				select {
				case res := <-result:
					res.Body.Close()
					t.Fatal("inject returned before Checkpoint resolved the frame")
				case err := <-failures:
					t.Fatalf("inject failed before resolution: %v", err)
				default:
				}
				resolutionBody := `{}`
				if !test.dropped {
					resolutionBody = `{"payload":"ZWRpdGVk"}`
				}
				resolved, err := http.Post(control.URL+"/checkpoint/"+item.ID.String()+test.resolve, "application/json", strings.NewReader(resolutionBody))
				if err != nil {
					t.Fatalf("resolving held frame: %v", err)
				}
				resolved.Body.Close()
				if resolved.StatusCode != http.StatusOK {
					t.Fatalf("\nwanted:\n200 resolving Checkpoint\ngot:\n%d", resolved.StatusCode)
				}
				var injection *http.Response
				select {
				case injection = <-result:
				case err := <-failures:
					t.Fatalf("injecting after resolution: %v", err)
				case <-time.After(30 * time.Second):
					t.Fatal("inject did not return after resolution")
				}
				body, err := io.ReadAll(injection.Body)
				injection.Body.Close()
				if err != nil {
					t.Fatalf("reading inject response: %v", err)
				}
				event := readWebSocketEventData(t, events, "websocket.message")
				if injection.StatusCode != http.StatusOK || string(body) != event+"\n" {
					t.Fatalf("\nwanted:\n200 stored message %s\ngot:\n%d %s", event, injection.StatusCode, body)
				}
				var message struct {
					ID       uuid.UUID      `json:"id"`
					Payload  string         `json:"payload"`
					Metadata map[string]any `json:"metadata"`
				}
				if err := json.Unmarshal(body, &message); err != nil {
					t.Fatalf("decoding inject response: %v", err)
				}
				if message.ID != item.ID || message.Payload != test.payload || message.Metadata["injected"] != true || (message.Metadata["dropped"] == true) != test.dropped {
					t.Fatalf("\nwanted:\nheld ID %s, payload %s, dropped %t\ngot:\n%s", item.ID, test.payload, test.dropped, body)
				}
				wantPage := fmt.Sprintf(`{"items":[%s],"next_cursor":`, strings.TrimSpace(string(body)))
				var page []byte
				deadline := time.Now().Add(30 * time.Second)
				for time.Now().Before(deadline) {
					res, err := http.Get(control.URL + "/websocket/" + opened.ID.String() + "/message?limit=1")
					if err != nil {
						t.Fatalf("reading message list: %v", err)
					}
					page, err = io.ReadAll(res.Body)
					res.Body.Close()
					if err != nil {
						t.Fatalf("reading message page: %v", err)
					}
					if res.StatusCode == http.StatusOK && strings.HasPrefix(string(page), wantPage) {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if !strings.HasPrefix(string(page), wantPage) {
					t.Fatalf("\nwanted:\nmessage list containing injected frame %s\ngot:\n%s", body, page)
				}
				// A dropped frame is checked by its absence for a moment; a
				// forwarded one gets long enough to arrive on a loaded machine.
				wait := 5 * time.Second
				if test.dropped {
					wait = 100 * time.Millisecond
				}
				select {
				case frame := <-upstreamFrames:
					if test.dropped || string(frame.Payload) != "edited" {
						t.Fatalf("\nwanted:\n%s upstream frame\ngot:\n%+v", test.name, frame)
					}
				case <-time.After(wait):
					if !test.dropped {
						t.Fatal("forwarded frame did not reach upstream")
					}
				}
			})
		}
	})

	t.Run("should reject injection after the connection closes", func(t *testing.T) {
		connection.Close()
		waitForWebSocketState(t, control.URL+"/websocket/"+opened.ID.String(), "error")
		assertWebSocketInjectError(t, control.URL+path, `{"direction":"client","opcode":1}`, http.StatusConflict, "websocket_not_open")
	})
}

func TestWebSocketClose(t *testing.T) {
	t.Parallel()

	control, originURL, proxyAddress, _, dbConnection := newWebSocketControlFixture(t)
	stream, events := connectEventStream(t, control.URL)
	t.Cleanup(func() { stream.Body.Close() })
	connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
	t.Cleanup(func() { connection.Close() })
	upgrade, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatalf("reading websocket upgrade response: %v", err)
	}
	upgrade.Body.Close()
	if upgrade.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("\nwanted:\n101 upgrade\ngot:\n%d", upgrade.StatusCode)
	}
	var opened struct {
		ID        uuid.UUID `json:"id"`
		RequestID uuid.UUID `json:"request_id"`
		StartedAt string    `json:"started_at"`
	}
	if err := json.Unmarshal([]byte(readWebSocketEventData(t, events, "websocket.opened")), &opened); err != nil {
		t.Fatalf("decoding opened connection: %v", err)
	}
	path := control.URL + "/websocket/" + opened.ID.String() + "/close"
	waitForWebSocketState(t, control.URL+"/websocket/"+opened.ID.String(), "open")

	for _, body := range []string{"null", `{"code":null}`, `{"reason":null}`, `{"code":"1000"}`, `{"code":1005}`, `{"reason":"` + strings.Repeat("é", 62) + `"}`, string([]byte{'{', '"', 'r', 'e', 'a', 's', 'o', 'n', '"', ':', '"', 0xff, '"', '}'}), `{"extra":1}`, `{} {}`} {
		assertWebSocketInjectError(t, path, body, http.StatusBadRequest, "invalid_websocket_request")
	}
	assertWebSocketInjectError(t, control.URL+"/websocket/bad/close", `{}`, http.StatusBadRequest, "bad_request")
	assertWebSocketInjectError(t, control.URL+"/websocket/"+uuid.New().String()+"/close", `{}`, http.StatusNotFound, "not_found")
	method, err := http.Get(path)
	if err != nil {
		t.Fatalf("getting close route: %v", err)
	}
	method.Body.Close()
	if method.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("\nwanted:\n405 for GET /close\ngot:\n%d", method.StatusCode)
	}
	unknown, err := http.Post(path+"/extra", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("posting unknown close path: %v", err)
	}
	unknown.Body.Close()
	if unknown.StatusCode != http.StatusNotFound {
		t.Fatalf("\nwanted:\n404 for unknown path\ngot:\n%d", unknown.StatusCode)
	}

	// The stored open row is already visible. Block subsequent writes to show
	// that the close response comes from the running connection, not SQLite.
	dbSession, err := dbConnection.Writer().Conn(context.Background())
	if err != nil {
		t.Fatalf("holding database connection: %v", err)
	}
	t.Cleanup(func() { dbSession.Close() })

	closeRequest, err := http.NewRequest(http.MethodPost, path, strings.NewReader(`{"code":0,"reason":"done"}`))
	if err != nil {
		t.Fatalf("creating close request: %v", err)
	}
	closeRequest.Header.Set("Content-Type", "application/json")
	closed, err := (&http.Client{Timeout: 2 * time.Second}).Do(closeRequest)
	if err != nil {
		t.Fatalf("closing websocket: %v", err)
	}
	defer closed.Body.Close()
	body, err := io.ReadAll(closed.Body)
	if err != nil {
		t.Fatalf("reading close response: %v", err)
	}
	var result struct {
		ID          uuid.UUID `json:"id"`
		State       string    `json:"state"`
		CloseCode   int       `json:"close_code"`
		CloseReason string    `json:"close_reason"`
		ClosedAt    *string   `json:"closed_at"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decoding closed connection: %v", err)
	}
	if closed.StatusCode != http.StatusOK || result.ID != opened.ID || result.State != "closed" || result.CloseCode != 1000 || result.CloseReason != "done" || result.ClosedAt == nil {
		t.Fatalf("\nwanted:\n200 closed connection with code 1000 and reason done\ngot:\n%d %s", closed.StatusCode, body)
	}
	frame, err := marasiws.ReadFrame(connection)
	if err != nil {
		t.Fatalf("reading peer close frame: %v", err)
	}
	code, reason, err := marasiws.ParseClosePayload(frame.Payload)
	if err != nil || frame.Opcode != marasiws.OpClose || code != 1000 || reason != "done" {
		t.Fatalf("\nwanted:\nclose frame with 1000 done\ngot:\n%+v, %d %q, %v", frame, code, reason, err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("setting close deadline: %v", err)
	}
	var next [1]byte
	if n, err := connection.Read(next[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("\nwanted:\npeer connection EOF after close frame\ngot:\n%d bytes and %v", n, err)
	}
	want := fmt.Sprintf(`{"id":%q,"request_id":%q,"state":"closed","transport":"ws","host":%q,"path":"/socket?test=1","started_at":%q,"closed_at":%q,"close_code":1000,"close_reason":"done","deflate":null,"removed_extensions":[],"message_count":2}`+"\n", opened.ID, opened.RequestID, strings.TrimPrefix(originURL, "http://"), opened.StartedAt, *result.ClosedAt)
	if string(body) != want {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, body)
	}
	if event := readWebSocketEventData(t, events, "websocket.closed"); event+"\n" != want {
		t.Fatalf("\nwanted:\nclosed event %s\ngot:\n%s", want, event)
	}
	if err := dbSession.Close(); err != nil {
		t.Fatalf("releasing database connection: %v", err)
	}
	assertWebSocketInjectError(t, path, `{}`, http.StatusConflict, "websocket_not_open")
}

func TestWebSocketCloseDefaults(t *testing.T) {
	t.Parallel()

	control, originURL, proxyAddress, _, _ := newWebSocketControlFixture(t)
	stream, events := connectEventStream(t, control.URL)
	t.Cleanup(func() { stream.Body.Close() })
	for _, body := range []string{"", `{}`} {
		t.Run("should close normally with body "+body, func(t *testing.T) {
			connection, request := upgradeWebSocketThroughProxy(t, proxyAddress, originURL)
			t.Cleanup(func() { connection.Close() })
			upgrade, err := http.ReadResponse(bufio.NewReader(connection), request)
			if err != nil {
				t.Fatalf("reading websocket upgrade response: %v", err)
			}
			upgrade.Body.Close()
			if upgrade.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("\nwanted:\n101 upgrade\ngot:\n%d", upgrade.StatusCode)
			}
			var opened struct {
				ID uuid.UUID `json:"id"`
			}
			if err := json.Unmarshal([]byte(readWebSocketEventData(t, events, "websocket.opened")), &opened); err != nil {
				t.Fatalf("decoding opened connection: %v", err)
			}
			response, err := http.Post(control.URL+"/websocket/"+opened.ID.String()+"/close", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("closing websocket: %v", err)
			}
			defer response.Body.Close()
			closed, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("reading close response: %v", err)
			}
			var record struct {
				State       string `json:"state"`
				CloseCode   int    `json:"close_code"`
				CloseReason string `json:"close_reason"`
			}
			if err := json.Unmarshal(closed, &record); err != nil {
				t.Fatalf("decoding close response: %v", err)
			}
			if response.StatusCode != http.StatusOK || record.State != "closed" || record.CloseCode != 1000 || record.CloseReason != "" {
				t.Fatalf("\nwanted:\n200 closed connection with code 1000 and empty reason\ngot:\n%d %s", response.StatusCode, closed)
			}
			if event := readWebSocketEventData(t, events, "websocket.closed"); event+"\n" != string(closed) {
				t.Fatalf("\nwanted:\nclosed event matching response %s\ngot:\n%s", closed, event)
			}
		})
	}
}

func assertWebSocketInjectError(t *testing.T, endpoint, request string, status int, code string) {
	t.Helper()
	response, err := http.Post(endpoint, "application/json", strings.NewReader(request))
	if err != nil {
		t.Fatalf("posting inject request: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != status || string(body) != fmt.Sprintf(`{"error":%q}`+"\n", code) {
		t.Fatalf("\nwanted:\n%d %s for %s\ngot:\n%d %s, %v", status, code, request, response.StatusCode, body, err)
	}
}

func newWebSocketControlFixture(t *testing.T, upstreamFrames ...chan marasiws.Frame) (*httptest.Server, string, string, *marasi.Proxy, *db.DB) {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		connection, buffered, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer connection.Close()

		accept := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		extensions := ""
		if strings.Contains(r.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate; client_max_window_bits") {
			extensions = "Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover; client_max_window_bits=10\r\n"
		}
		if _, err := fmt.Fprintf(buffered, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n%s\r\n", base64.StdEncoding.EncodeToString(accept[:]), extensions); err != nil {
			return
		}
		if err := buffered.Flush(); err != nil {
			return
		}
		for {
			frame, err := marasiws.ReadFrame(buffered)
			if err != nil {
				return
			}
			if len(upstreamFrames) != 0 && frame.Opcode != marasiws.OpClose {
				upstreamFrames[0] <- frame
			}
			if frame.Opcode == marasiws.OpClose {
				_ = marasiws.WriteFrame(buffered, frame, false)
				_ = buffered.Flush()
				return
			}
		}
	}))
	t.Cleanup(origin.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dbConnection, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), logger)
	if err != nil {
		t.Fatalf("creating database: %v", err)
	}
	repository := db.NewProxyRepo(dbConnection)
	defaultExtensions, err := repository.GetExtensions()
	if err != nil {
		_ = repository.Close()
		t.Fatalf("getting default extensions: %v", err)
	}
	proxy, err := marasi.New(
		marasi.WithConfigDir(t.TempDir()),
		marasi.WithDefaultRepositories(repository),
	)
	if err != nil {
		_ = repository.Close()
		t.Fatalf("creating proxy: %v", err)
	}
	proxy.Scope = scope.NewMemory()
	proxy.Waypoints = make(map[string]string)
	if err := proxy.WithOptions(
		marasi.WithExtensions(defaultExtensions),
		marasi.WithBasePipeline(),
		marasi.WithDefaultModifierPipeline(),
	); err != nil {
		_ = proxy.Close()
		t.Fatalf("configuring proxy pipeline: %v", err)
	}
	server := newTestServer(proxy, func() {})
	server.heartbeatInterval = 50 * time.Millisecond
	if err := proxy.WithOptions(
		marasi.WithRequestHandler(server.HandleRequest),
		marasi.WithResponseHandler(server.HandleResponse),
		marasi.WithWebSocketOpenHandler(server.HandleWebSocketOpen),
		marasi.WithWebSocketMessageHandler(server.HandleWebSocketMessage),
		marasi.WithWebSocketProgressHandler(server.HandleWebSocketProgress),
		marasi.WithWebSocketCloseHandler(server.HandleWebSocketClose),
		marasi.WithWebSocketInterceptHandler(server.HandleWebSocketIntercept),
		marasi.WithWebSocketHandshakeEndedHandler(server.HandleWebSocketHandshakeEnded),
	); err != nil {
		_ = proxy.Close()
		t.Fatalf("installing service handlers: %v", err)
	}
	proxyListener, err := proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		_ = proxy.Close()
		t.Fatalf("creating proxy listener: %v", err)
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- proxy.Serve(proxyListener) }()
	control := httptest.NewServer(server)
	t.Cleanup(func() {
		control.Close()
		if err := proxy.Close(); err != nil {
			t.Errorf("closing proxy: %v", err)
		}
		select {
		case <-serveResult:
		case <-time.After(30 * time.Second):
			t.Error("proxy serve did not stop")
		}
	})

	return control, origin.URL, net.JoinHostPort(proxy.Addr, proxy.Port), proxy, dbConnection
}

// upgradeWebSocketThroughProxy sends an upgrade request through the proxy.
// extensionOffer, when given, is sent as Sec-WebSocket-Extensions.
func upgradeWebSocketThroughProxy(t *testing.T, proxyAddress, originURL string, extensionOffer ...string) (net.Conn, *http.Request) {
	t.Helper()
	connection, err := net.Dial("tcp", proxyAddress)
	if err != nil {
		t.Fatalf("dialing proxy: %v", err)
	}
	if err := connection.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		connection.Close()
		t.Fatalf("setting websocket deadline: %v", err)
	}
	parsedOrigin, err := url.Parse(originURL)
	if err != nil {
		connection.Close()
		t.Fatalf("parsing origin URL: %v", err)
	}
	target := originURL + "/socket?test=1"
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		connection.Close()
		t.Fatalf("creating websocket request: %v", err)
	}
	request.Header.Set("Host", parsedOrigin.Host)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Key", key)
	request.Header.Set("Sec-WebSocket-Version", "13")
	extensions := ""
	for _, offer := range extensionOffer {
		extensions += "Sec-WebSocket-Extensions: " + offer + "\r\n"
	}
	if _, err := fmt.Fprintf(connection, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n%s\r\n", request.URL.String(), parsedOrigin.Host, key, extensions); err != nil {
		connection.Close()
		t.Fatalf("writing websocket request: %v", err)
	}
	return connection, request
}

func websocketEventData(t *testing.T, frame, name string) string {
	t.Helper()
	wantPrefix := "event: " + name + "\ndata: "
	if !strings.HasPrefix(frame, wantPrefix) || !strings.HasSuffix(frame, "\n\n") {
		t.Fatalf("\nwanted event frame:\n%s\ngot:\n%s", wantPrefix+"<json>\n\n", frame)
	}
	return strings.TrimSuffix(strings.TrimPrefix(frame, wantPrefix), "\n\n")
}

func readWebSocketEventData(t *testing.T, reader *bufio.Reader, name string) string {
	t.Helper()
	for range 20 {
		frame := readEventFrame(t, reader)
		if strings.HasPrefix(frame, "event: "+name+"\n") {
			return websocketEventData(t, frame, name)
		}
	}
	t.Fatalf("timed out waiting for %s event", name)
	return ""
}

func waitForWebSocketState(t *testing.T, endpoint, state string) []byte {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		response, err := http.Get(endpoint)
		if err == nil {
			body, readErr := io.ReadAll(response.Body)
			response.Body.Close()
			if readErr == nil && response.StatusCode == http.StatusOK {
				var current struct {
					State string `json:"state"`
				}
				if json.Unmarshal(body, &current) == nil && current.State == state {
					return body
				}
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for websocket connection state %q at %s", state, endpoint)
	return nil
}

func assertWebSocketControlResponse(t *testing.T, endpoint string, status int, body []byte) {
	t.Helper()
	response, err := http.Get(endpoint)
	if err != nil {
		t.Fatalf("getting %s: %v", endpoint, err)
	}
	defer response.Body.Close()
	got, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading %s: %v", endpoint, err)
	}
	if response.StatusCode != status || string(got) != string(body) {
		t.Fatalf("\nwanted status and body:\n%d %s\ngot:\n%d %s", status, body, response.StatusCode, got)
	}
}

func TestWebSocketMessagePayloadPrefixAndGet(t *testing.T) {
	t.Parallel()

	database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := db.NewProxyRepo(database)
	t.Cleanup(func() { _ = repo.Close() })

	proxy := &marasi.Proxy{TrafficRepo: repo, WebSocketRepo: repo}
	server := newTestServer(proxy, func() {})
	control := httptest.NewServer(server)
	t.Cleanup(control.Close)

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	makeConn := func(path string) (uuid.UUID, uuid.UUID) {
		reqID := uuid.Must(uuid.NewV7())
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          reqID,
			Scheme:      "wss",
			Method:      "GET",
			Host:        "ws.example.test",
			Path:        path,
			Raw:         []byte("GET " + path + " HTTP/1.1\r\nHost: ws.example.test\r\nUpgrade: websocket\r\n\r\n"),
			Metadata:    map[string]any{},
			RequestedAt: now,
		}); err != nil {
			t.Fatalf("inserting request: %v", err)
		}
		connID := uuid.Must(uuid.NewV7())
		if err := repo.InsertConnection(&domain.WebSocketConnection{
			ID:        connID,
			RequestID: reqID,
			State:     "open",
			Transport: "wss",
			Host:      "ws.example.test",
			Path:      path,
			StartedAt: now,
		}); err != nil {
			t.Fatalf("inserting connection: %v", err)
		}
		return connID, reqID
	}

	conn1, req1 := makeConn("/one")
	conn2, _ := makeConn("/two")

	insertMsg := func(connID uuid.UUID, payload []byte, offset time.Duration) uuid.UUID {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID:           id,
			ConnectionID: connID,
			Direction:    "server",
			Opcode:       1,
			FrameCount:   1,
			Payload:      payload,
			CreatedAt:    now.Add(offset),
			Metadata:     map[string]any{"tag": "sample"},
		}); err != nil {
			t.Fatalf("inserting message: %v", err)
		}
		return id
	}

	emptyID := insertMsg(conn1, nil, time.Second)
	shortID := insertMsg(conn1, []byte("hello"), 2*time.Second)
	largePayload := bytes.Repeat([]byte("A"), 100<<10)
	largeID := insertMsg(conn1, largePayload, 3*time.Second)
	otherMsgID := insertMsg(conn2, []byte("other connection"), 4*time.Second)

	t.Run("should report message_count on connection endpoints", func(t *testing.T) {
		for _, endpoint := range []string{
			control.URL + "/websocket/" + conn1.String(),
			control.URL + "/traffic/" + req1.String() + "/websocket",
		} {
			res, err := http.Get(endpoint)
			if err != nil {
				t.Fatalf("getting %s: %v", endpoint, err)
			}
			var conn webSocketConnectionResponse
			err = json.NewDecoder(res.Body).Decode(&conn)
			res.Body.Close()
			if err != nil || res.StatusCode != http.StatusOK || conn.MessageCount != 3 {
				t.Fatalf("%s\nwanted:\n200 message_count=3\ngot:\n%d %+v %v", endpoint, res.StatusCode, conn, err)
			}
		}
		res, err := http.Get(control.URL + "/websocket")
		if err != nil {
			t.Fatalf("listing connections: %v", err)
		}
		var list webSocketConnectionList
		err = json.NewDecoder(res.Body).Decode(&list)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || len(list.Items) != 2 || list.Items[0].MessageCount != 1 || list.Items[1].MessageCount != 3 {
			t.Fatalf("\nwanted:\nconn2=1, conn1=3\ngot:\n%d %+v %v", res.StatusCode, list, err)
		}
	})

	t.Run("should leave message list unchanged without payload_prefix", func(t *testing.T) {
		res, err := http.Get(control.URL + "/websocket/" + conn1.String() + "/message")
		if err != nil {
			t.Fatalf("listing messages: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s %v", res.StatusCode, body, err)
		}
		if strings.Contains(string(body), "payload_size") || strings.Contains(string(body), "payload_truncated") {
			t.Fatalf("\nwanted:\nno payload_size or payload_truncated without payload_prefix\ngot:\n%s", body)
		}
		var list webSocketMessageList
		if err := json.Unmarshal(body, &list); err != nil {
			t.Fatalf("decoding list: %v", err)
		}
		if len(list.Items) != 3 || !bytes.Equal(list.Items[0].Payload, largePayload) {
			t.Fatalf("\nwanted:\nfull 100 KiB payload in items[0]\ngot:\nlen=%d", len(list.Items[0].Payload))
		}
	})

	t.Run("should return prefixes, payload_size and payload_truncated when payload_prefix is set", func(t *testing.T) {
		res, err := http.Get(control.URL + "/websocket/" + conn1.String() + "/message?payload_prefix=5")
		if err != nil {
			t.Fatalf("listing prefixed messages: %v", err)
		}
		var list webSocketMessageList
		err = json.NewDecoder(res.Body).Decode(&list)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || len(list.Items) != 3 {
			t.Fatalf("\nwanted:\n200 with 3 items\ngot:\n%d %+v %v", res.StatusCode, list, err)
		}
		// Newest first: largeID (100 KiB -> truncated), shortID (5 B -> exact), emptyID (0 B -> not truncated).
		if list.Items[0].ID != largeID || string(list.Items[0].Payload) != "AAAAA" || *list.Items[0].PayloadSize != int64(len(largePayload)) || !*list.Items[0].PayloadTruncated {
			t.Fatalf("\nwanted:\nlarge item truncated to 5 bytes\ngot:\n%+v", list.Items[0])
		}
		if list.Items[1].ID != shortID || string(list.Items[1].Payload) != "hello" || *list.Items[1].PayloadSize != 5 || *list.Items[1].PayloadTruncated {
			t.Fatalf("\nwanted:\nshort item whole with truncated=false\ngot:\n%+v", list.Items[1])
		}
		if list.Items[2].ID != emptyID || len(list.Items[2].Payload) != 0 || *list.Items[2].PayloadSize != 0 || *list.Items[2].PayloadTruncated {
			t.Fatalf("\nwanted:\nempty item with size=0 truncated=false\ngot:\n%+v", list.Items[2])
		}

		res0, err := http.Get(control.URL + "/websocket/" + conn1.String() + "/message?payload_prefix=0")
		if err != nil {
			t.Fatalf("listing 0-prefix messages: %v", err)
		}
		var list0 webSocketMessageList
		err = json.NewDecoder(res0.Body).Decode(&list0)
		res0.Body.Close()
		if err != nil || res0.StatusCode != http.StatusOK || len(list0.Items) != 3 {
			t.Fatalf("\nwanted:\n200 with 3 items\ngot:\n%d %+v %v", res0.StatusCode, list0, err)
		}
		if len(list0.Items[0].Payload) != 0 || *list0.Items[0].PayloadSize != int64(len(largePayload)) || !*list0.Items[0].PayloadTruncated ||
			len(list0.Items[2].Payload) != 0 || *list0.Items[2].PayloadSize != 0 || *list0.Items[2].PayloadTruncated {
			t.Fatalf("\nwanted:\n0-byte payloads with accurate size and truncated flags\ngot:\n%+v", list0.Items)
		}
	})

	t.Run("should reject invalid payload_prefix values", func(t *testing.T) {
		base := control.URL + "/websocket/" + conn1.String() + "/message"
		for _, q := range []string{"payload_prefix=-1", "payload_prefix=abc", "payload_prefix=1.5", "payload_prefix=", "payload_prefix=%ZZ"} {
			req, err := http.NewRequest(http.MethodGet, base, nil)
			if err != nil {
				t.Fatalf("creating request: %v", err)
			}
			req.URL.RawQuery = q
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("requesting %s: %v", q, err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusBadRequest || string(body) != "{\"error\":\"bad_request\"}\n" {
				t.Fatalf("q=%s\nwanted:\n400 bad_request\ngot:\n%d %s", q, res.StatusCode, body)
			}
		}
	})

	t.Run("should read one message in full and refuse cross-connection or bad ids", func(t *testing.T) {
		res, err := http.Get(control.URL + "/websocket/" + conn1.String() + "/message/" + largeID.String())
		if err != nil {
			t.Fatalf("getting single message: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s %v", res.StatusCode, body, err)
		}
		if strings.Contains(string(body), "payload_size") || strings.Contains(string(body), "payload_truncated") {
			t.Fatalf("\nwanted:\nno prefix fields on full message read\ngot:\n%s", body)
		}
		var got webSocketMessageResponse
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decoding message: %v", err)
		}
		if got.ID != largeID || got.ConnectionID != conn1 || got.RequestID != req1 || !bytes.Equal(got.Payload, largePayload) || got.Metadata["tag"] != "sample" {
			t.Fatalf("\nwanted:\nfull 100 KiB message for conn1/req1\ngot:\n%+v (payload len=%d)", got, len(got.Payload))
		}

		// Cross-connection refusal: otherMsgID belongs to conn2, not conn1.
		assertWebSocketControlResponse(t, control.URL+"/websocket/"+conn1.String()+"/message/"+otherMsgID.String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
		assertWebSocketControlResponse(t, control.URL+"/websocket/"+conn2.String()+"/message/"+largeID.String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
		assertWebSocketControlResponse(t, control.URL+"/websocket/"+uuid.New().String()+"/message/"+largeID.String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
		assertWebSocketControlResponse(t, control.URL+"/websocket/"+conn1.String()+"/message/"+uuid.New().String(), http.StatusNotFound, []byte("{\"error\":\"not_found\"}\n"))
		assertWebSocketControlResponse(t, control.URL+"/websocket/not-a-uuid/message/"+largeID.String(), http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
		assertWebSocketControlResponse(t, control.URL+"/websocket/"+conn1.String()+"/message/not-a-uuid", http.StatusBadRequest, []byte("{\"error\":\"bad_request\"}\n"))
	})
}

func TestWebSocketMessageEventPayloadPrefix(t *testing.T) {
	t.Parallel()

	server := newTestServer(nil, func() {})
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	t.Run("should reject invalid websocket_payload_prefix on GET /events", func(t *testing.T) {
		for _, q := range []string{"websocket_payload_prefix=-1", "websocket_payload_prefix=65537", "websocket_payload_prefix=abc", "websocket_payload_prefix=", "websocket_payload_prefix=%ZZ"} {
			req, err := http.NewRequest(http.MethodGet, httpServer.URL+"/events", nil)
			if err != nil {
				t.Fatalf("creating request: %v", err)
			}
			req.URL.RawQuery = q
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("requesting %s: %v", q, err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusBadRequest || string(body) != "{\"error\":\"bad_request\"}\n" {
				t.Fatalf("q=%s\nwanted:\n400 bad_request\ngot:\n%d %s", q, res.StatusCode, body)
			}
		}
	})

	openEvents := func(rawQuery string) (*http.Response, *bufio.Reader) {
		endpoint := httpServer.URL + "/events"
		if rawQuery != "" {
			endpoint += "?" + rawQuery
		}
		res, err := http.Get(endpoint)
		if err != nil {
			t.Fatalf("connecting to %s: %v", endpoint, err)
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			t.Fatalf("\nwanted:\n200 for %s\ngot:\n%d", endpoint, res.StatusCode)
		}
		reader := bufio.NewReader(res.Body)
		if line, err := reader.ReadString('\n'); err != nil || line != ": connected\n" {
			res.Body.Close()
			t.Fatalf("reading connected comment: %q %v", line, err)
		}
		_, _ = reader.ReadString('\n')
		// Consume initial stream.connected when not resuming.
		if !strings.Contains(rawQuery, "last_event_id=") {
			if frame := readStreamFrame(t, reader); frame.name != "stream.connected" {
				res.Body.Close()
				t.Fatalf("\nwanted:\nstream.connected\ngot:\n%+v", frame)
			}
		}
		return res, reader
	}

	// Open four subscribers simultaneously:
	// 1. Default (legacy marasi-app): full payloads, no payload_size/payload_truncated.
	// 2. Prefix 16 bytes.
	// 3. Prefix 0 bytes.
	// 4. Max prefix 64 KiB.
	legacyRes, legacyReader := openEvents("")
	defer legacyRes.Body.Close()
	prefix16Res, prefix16Reader := openEvents("websocket_payload_prefix=16")
	defer prefix16Res.Body.Close()
	prefix0Res, prefix0Reader := openEvents("websocket_payload_prefix=0")
	defer prefix0Res.Body.Close()
	prefix64kRes, prefix64kReader := openEvents("websocket_payload_prefix=65536")
	defer prefix64kRes.Body.Close()

	beforeID := server.events.currentID()
	connID := uuid.Must(uuid.NewV7())
	reqID := uuid.Must(uuid.NewV7())
	at := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)

	messages := []domain.WebSocketMessage{
		{ID: uuid.Must(uuid.NewV7()), ConnectionID: connID, RequestID: reqID, Direction: "client", Opcode: 9, FrameCount: 1, Payload: nil, CreatedAt: at, Metadata: map[string]any{}},
		{ID: uuid.Must(uuid.NewV7()), ConnectionID: connID, RequestID: reqID, Direction: "client", Opcode: 1, FrameCount: 1, Payload: []byte("0123456789"), CreatedAt: at, Metadata: map[string]any{}},
		{ID: uuid.Must(uuid.NewV7()), ConnectionID: connID, RequestID: reqID, Direction: "server", Opcode: 1, FrameCount: 1, Payload: bytes.Repeat([]byte("x"), 64<<10), CreatedAt: at, Metadata: map[string]any{}},
		{ID: uuid.Must(uuid.NewV7()), ConnectionID: connID, RequestID: reqID, Direction: "server", Opcode: 2, FrameCount: 1, Payload: bytes.Repeat([]byte("y"), (64<<10)+100), IsBinary: true, CreatedAt: at, Metadata: map[string]any{}},
	}
	for _, msg := range messages {
		if err := server.HandleWebSocketMessage(msg); err != nil {
			t.Fatalf("publishing websocket message: %v", err)
		}
	}

	checkSubscriber := func(name string, reader *bufio.Reader, prefix *int) {
		t.Helper()
		for i, want := range messages {
			frame := readStreamFrame(t, reader)
			if frame.name != "websocket.message" {
				t.Fatalf("%s[%d]: wanted websocket.message, got %+v", name, i, frame)
			}
			var got webSocketMessageResponse
			if err := json.Unmarshal([]byte(frame.data), &got); err != nil {
				t.Fatalf("%s[%d]: decoding frame: %v", name, i, err)
			}
			if got.ID != want.ID {
				t.Fatalf("%s[%d]: wanted id %s, got %s", name, i, want.ID, got.ID)
			}
			if prefix == nil {
				if strings.Contains(frame.data, "payload_size") || strings.Contains(frame.data, "payload_truncated") {
					t.Fatalf("%s[%d]: wanted no prefix fields, got %s", name, i, frame.data)
				}
				if !bytes.Equal(got.Payload, want.Payload) {
					t.Fatalf("%s[%d]: wanted full payload len %d, got %d", name, i, len(want.Payload), len(got.Payload))
				}
				continue
			}
			wantSize := int64(len(want.Payload))
			wantTruncated := wantSize > int64(*prefix)
			wantPayload := want.Payload
			if wantTruncated {
				wantPayload = want.Payload[:*prefix]
			}
			if got.PayloadSize == nil || *got.PayloadSize != wantSize ||
				got.PayloadTruncated == nil || *got.PayloadTruncated != wantTruncated ||
				!bytes.Equal(got.Payload, wantPayload) {
				t.Fatalf("%s[%d]: wanted payload len=%d size=%d truncated=%t, got payload len=%d size=%v truncated=%v",
					name, i, len(wantPayload), wantSize, wantTruncated, len(got.Payload), got.PayloadSize, got.PayloadTruncated)
			}
		}
	}

	p16, p0, p64k := 16, 0, 65536
	checkSubscriber("legacy", legacyReader, nil)
	checkSubscriber("prefix16", prefix16Reader, &p16)
	checkSubscriber("prefix0", prefix0Reader, &p0)
	checkSubscriber("prefix64k", prefix64kReader, &p64k)

	// Replayed events on resume must also honor websocket_payload_prefix (and keep legacy full).
	resumedLegacyRes, resumedLegacyReader := openEvents("last_event_id=" + url.QueryEscape(beforeID))
	defer resumedLegacyRes.Body.Close()
	checkSubscriber("resumed-legacy", resumedLegacyReader, nil)

	resumedPrefixRes, resumedPrefixReader := openEvents("last_event_id=" + url.QueryEscape(beforeID) + "&websocket_payload_prefix=16")
	defer resumedPrefixRes.Body.Close()
	checkSubscriber("resumed-prefix16", resumedPrefixReader, &p16)
}
