package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestCheckpointControlRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should list empty pending items with current flags", func(t *testing.T) {
		server, _ := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint", ""), http.StatusOK, `{"items":[],"intercept":false,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should list held http items in hold order with raw included", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		proxy.SetIntercept(true)
		firstPair, firstID, firstDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		secondPair, secondID, secondDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(firstID)
			_ = proxy.DropCheckpoint(secondID)
			drainCheckpointHold(t, firstDone)
			drainCheckpointHold(t, secondDone)
		})

		firstRaw := dumpCheckpointRequest(t, firstPair.Request)
		secondRaw := dumpCheckpointRequest(t, secondPair.Request)
		want := fmt.Sprintf(
			`{"items":[{"id":"%s","type":"request","raw":"%s","intercepted_at":"%s"},{"id":"%s","type":"request","raw":"%s","intercepted_at":"%s"}],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n",
			firstID, firstRaw, checkpointHeldAt(t, proxy, firstID), secondID, secondRaw, checkpointHeldAt(t, proxy, secondID),
		)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint", ""), http.StatusOK, want)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint?extra=1", ""), http.StatusOK, want)
	})

	t.Run("should filter list by kind and reject an unknown kind", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		proxy.SetIntercept(true)
		pair, reqID, reqDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		_, messageID, messageDone := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(reqID)
			_ = proxy.DropCheckpoint(messageID)
			drainCheckpointHold(t, reqDone)
			drainCheckpointHold(t, messageDone)
		})

		raw := dumpCheckpointRequest(t, pair.Request)
		httpBody := fmt.Sprintf(
			`{"items":[{"id":"%s","type":"request","raw":"%s","intercepted_at":"%s"}],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n",
			reqID, raw, checkpointHeldAt(t, proxy, reqID),
		)
		wsBody := fmt.Sprintf(
			`{"items":[{"id":"%s","type":"websocket","payload":"%s","opcode":1,"direction":"client","connection_id":"%s","request_id":"%s","frame_count":3,"compressed":true,"metadata":{"tag":"seen"},"intercepted_at":"`+checkpointMessageHeldAt+`"}],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n",
			messageID, base64.StdEncoding.EncodeToString([]byte("held")), uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809"), uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a"),
		)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint?kind=http", ""), http.StatusOK, httpBody)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint?kind=websocket", ""), http.StatusOK, wsBody)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint?kind=other", ""), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
	})

	t.Run("should get one item without flags", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		proxy.SetIntercept(true)
		pair, reqID, done := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(reqID)
			drainCheckpointHold(t, done)
		})

		want := fmt.Sprintf(`{"id":"%s","type":"request","raw":"%s","intercepted_at":"%s"}`+"\n", reqID, dumpCheckpointRequest(t, pair.Request), checkpointHeldAt(t, proxy, reqID))
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/"+reqID.String(), ""), http.StatusOK, want)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/not-a-uuid", ""), http.StatusBadRequest, `{"error":"bad_request"}`+"\n")
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/0193802f-f0e7-73d9-a764-06d21e367809", ""), http.StatusNotFound, `{"error":"not_found"}`+"\n")
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/intercept", ""), http.StatusBadRequest, `{"error":"bad_request"}`+"\n")
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/websocket-intercept", ""), http.StatusBadRequest, `{"error":"bad_request"}`+"\n")
	})

	t.Run("should forward originals and return the remaining list", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, reqID, done := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)

		response := requestControlAPI(server, http.MethodPost, "/checkpoint/"+reqID.String()+"/forward", `{}`)
		assertControlAPIResponse(t, response, http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		if err := receiveCheckpointHold(t, done); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		assertEvent(t, subscriber, "checkpoint.forwarded", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"forwarded"}`, reqID))
	})

	t.Run("should forward several items in one call and count done and gone", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, reqID, reqDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		_, messageID, messageDone := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		drainCheckpointHeld(t, subscriber)
		drainCheckpointHeld(t, subscriber)

		missing := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e3678ff")
		body := fmt.Sprintf(`{"ids":["%s","%s","%s","%s"]}`, reqID, missing, messageID, reqID)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/forward", body), http.StatusOK, `{"done":2,"gone":1,"failed":0}`+"\n")
		if err := receiveCheckpointHold(t, reqDone); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if err := receiveCheckpointHold(t, messageDone); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		assertEvent(t, subscriber, "checkpoint.forwarded", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"forwarded"}`, reqID))
		assertEvent(t, subscriber, "checkpoint.forwarded", fmt.Sprintf(`{"id":"%s","type":"websocket","request_id":"0193802f-f0e7-73d9-a764-06d21e36780a","reason":"forwarded"}`, messageID))
		assertNoEvent(t, subscriber)

		// Every id is resolved now, so a repeat finds them all gone.
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/forward", body), http.StatusOK, `{"done":0,"gone":3,"failed":0}`+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should drop several items in one call and count done and gone", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, firstID, firstDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		_, secondID, secondDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		drainCheckpointHeld(t, subscriber)
		drainCheckpointHeld(t, subscriber)

		missing := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e3678ff")
		body := fmt.Sprintf(`{"ids":["%s","%s","%s"]}`, secondID, missing, firstID)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/drop", body), http.StatusOK, `{"done":2,"gone":1,"failed":0}`+"\n")
		for _, done := range []<-chan error{firstDone, secondDone} {
			if err := receiveCheckpointHold(t, done); !errors.Is(err, errHoldDropped) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", errHoldDropped, err)
			}
		}
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"dropped"}`, secondID))
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"dropped"}`, firstID))
		assertNoEvent(t, subscriber)
		if items := proxy.CheckpointItems(); len(items) != 0 {
			t.Fatalf("\nwanted:\nno items\ngot:\n%v", items)
		}
	})

	t.Run("should refuse a bulk body without ids", func(t *testing.T) {
		server, _ := newCheckpointServer(t)
		want := `{"error":"invalid_checkpoint_request","message":"send {\"ids\": [...]} with at least one Checkpoint item UUID"}` + "\n"
		for _, path := range []string{"/checkpoint/forward", "/checkpoint/drop"} {
			for _, body := range []string{``, `{}`, `{"ids":[]}`, `{"ids":null}`, `{"ids":["nope"]}`, `{"ids":["0193802f-f0e7-73d9-a764-06d21e3678ff"],"raw":"x"}`} {
				assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path, body), http.StatusBadRequest, want)
			}
		}
	})

	t.Run("should drop an item and ignore a second resolve", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, firstID, firstDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)
		secondPair, secondID, secondDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		drainCheckpointHeld(t, subscriber)

		wantRemaining := fmt.Sprintf(
			`{"items":[{"id":"%s","type":"request","raw":"%s","intercepted_at":"%s"}],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n",
			secondID, dumpCheckpointRequest(t, secondPair.Request), checkpointHeldAt(t, proxy, secondID),
		)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+firstID.String()+"/drop", ""), http.StatusOK, wantRemaining)
		if err := receiveCheckpointHold(t, firstDone); !errors.Is(err, errHoldDropped) {
			t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
		}
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"dropped"}`, firstID))
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+secondID.String()+"/drop", `{}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		if err := receiveCheckpointHold(t, secondDone); !errors.Is(err, errHoldDropped) {
			t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
		}
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"dropped"}`, secondID))
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+secondID.String()+"/drop", ""), http.StatusNotFound, `{"error":"not_found"}`+"\n")
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+secondID.String()+"/forward", `{}`), http.StatusNotFound, `{"error":"not_found"}`+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should publish checkpoint.dropped when a held item's client leaves", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, reqID, done := startCheckpointHTTPHoldContext(t, proxy, ctx)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)

		cancel()
		if err := receiveCheckpointHold(t, done); !errors.Is(err, errHoldDropped) {
			t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
		}
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"abandoned"}`, reqID))
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint", ""), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should reject invalid forward drop and flag bodies without events", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, reqID, done := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(reqID)
			drainCheckpointHold(t, done)
		})
		drainCheckpointHeld(t, subscriber)

		for _, body := range []string{
			`null`, `[]`, `{"raw":null}`, `{"raw":"@@@"}`, `{"payload":"YQ=="}`, `{"extra":true}`, `{} {}`,
		} {
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+reqID.String()+"/forward", body), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
		}
		for _, body := range []string{`null`, `{"extra":true}`, `{"raw":"YQ=="}`, `{} {}`} {
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+reqID.String()+"/drop", body), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
		}
		for _, body := range []string{``, `null`, `{}`, `{"intercept":null}`, `{"intercept":"true"}`, `{"intercept":true,"extra":true}`, `{"intercept":true} {}`} {
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", body), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
		}
		assertNoEvent(t, subscriber)
		if !proxy.HasPendingCheckpoint() {
			t.Fatal("invalid bodies resolved the pending item")
		}
	})

	t.Run("should accept intercept_response on a held request", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		pair, reqID, done := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+reqID.String()+"/forward", `{"intercept_response":true}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		if err := receiveCheckpointHold(t, done); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		assertEvent(t, subscriber, "checkpoint.forwarded", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"forwarded"}`, reqID))
		if !pair.InterceptResponse {
			t.Fatal("\nwanted:\nthe pair marked to hold its response\ngot:\nnot marked")
		}
	})

	t.Run("should reject intercept_response on a response item", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		responseID, done := startCheckpointHTTPResponseHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(responseID)
			drainCheckpointHold(t, done)
		})
		drainCheckpointHeld(t, subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+responseID.String()+"/forward", `{"intercept_response":true}`), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
		assertNoEvent(t, subscriber)
		if !proxy.HasPendingCheckpoint() {
			t.Fatal("wanted response to stay pending")
		}
	})

	t.Run("should set flags idempotently and emit updated only on change", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":false}`), http.StatusOK, `{"items":[],"intercept":false,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		assertNoEvent(t, subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":true}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		assertEvent(t, subscriber, "checkpoint.updated", `{"intercept":true,"websocket_intercept":false,"stream_intercept":false}`)
		if !proxy.GetIntercept() || proxy.GetWebSocketIntercept() {
			t.Fatalf("wanted http intercept only, got http=%t websocket=%t", proxy.GetIntercept(), proxy.GetWebSocketIntercept())
		}

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/websocket-intercept", `{"websocket_intercept":true}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":true,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		assertEvent(t, subscriber, "checkpoint.updated", `{"intercept":true,"websocket_intercept":true,"stream_intercept":false}`)
		if !proxy.GetIntercept() || !proxy.GetWebSocketIntercept() {
			t.Fatal("wanted both flags true")
		}

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/websocket-intercept", `{"websocket_intercept":true}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":true,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		assertNoEvent(t, subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/stream-intercept", `{"stream_intercept":true}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":true,"stream_intercept":true,"enabled":true,"script_status":"ready"}`+"\n")
		assertEvent(t, subscriber, "checkpoint.updated", `{"intercept":true,"websocket_intercept":true,"stream_intercept":true}`)
		if !proxy.GetStreamIntercept() {
			t.Fatal("wanted the stream switch on")
		}
		for _, body := range []string{`{}`, `{"stream_intercept":null}`, `{"websocket_intercept":true}`} {
			assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/stream-intercept", body), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
		}
	})

	t.Run("should report intercepted_at as the RFC 3339 time of each hold", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		proxy.SetIntercept(true)
		before := time.Now()
		_, reqID, reqDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		after := time.Now()
		_, messageID, messageDone := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(reqID)
			_ = proxy.DropCheckpoint(messageID)
			drainCheckpointHold(t, reqDone)
			drainCheckpointHold(t, messageDone)
		})

		var list struct {
			Items []struct {
				ID            uuid.UUID `json:"id"`
				InterceptedAt string    `json:"intercepted_at"`
			} `json:"items"`
		}
		response := requestControlAPI(server, http.MethodGet, "/checkpoint", "")
		if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
			t.Fatalf("decoding checkpoint list: %v", err)
		}
		if len(list.Items) != 2 || list.Items[0].ID != reqID || list.Items[1].ID != messageID {
			t.Fatalf("\nwanted:\n%s %s\ngot:\n%s", reqID, messageID, response.Body)
		}
		heldAt, err := time.Parse(time.RFC3339, list.Items[0].InterceptedAt)
		if err != nil || heldAt.Before(before) || heldAt.After(after) {
			t.Fatalf("\nwanted:\nRFC 3339 time between %s and %s\ngot:\n%q (%v)", before, after, list.Items[0].InterceptedAt, err)
		}
		if list.Items[1].InterceptedAt != checkpointMessageHeldAt {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", checkpointMessageHeldAt, list.Items[1].InterceptedAt)
		}
	})

	t.Run("should publish held as the get-by-id object", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)

		pair, reqID, done := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(reqID)
			drainCheckpointHold(t, done)
		})

		want := fmt.Sprintf(`{"id":"%s","type":"request","raw":"%s","intercepted_at":"%s"}`, reqID, dumpCheckpointRequest(t, pair.Request), checkpointHeldAt(t, proxy, reqID))
		waitCheckpointEvent(t, subscriber, "checkpoint.held", want)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/"+reqID.String(), ""), http.StatusOK, want+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should publish websocket held as the get-by-id object", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		_, messageID, done := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(messageID)
			drainCheckpointHold(t, done)
		})

		want := fmt.Sprintf(
			`{"id":"%s","type":"websocket","payload":"%s","opcode":1,"direction":"client","connection_id":"%s","request_id":"%s","frame_count":3,"compressed":true,"metadata":{"tag":"seen"},"intercepted_at":"`+checkpointMessageHeldAt+`"}`,
			messageID, base64.StdEncoding.EncodeToString([]byte("held")),
			uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809"),
			uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a"),
		)
		waitCheckpointEvent(t, subscriber, "checkpoint.held", want)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/"+messageID.String(), ""), http.StatusOK, want+"\n")
	})

	t.Run("should forward a websocket payload and opcode", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		message, messageID, done := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)

		payload := base64.StdEncoding.EncodeToString([]byte("edited"))
		body := fmt.Sprintf(`{"payload":"%s","opcode":2}`, payload)
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+messageID.String()+"/forward", body), http.StatusOK, `{"items":[],"intercept":false,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		if err := receiveCheckpointHold(t, done); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		assertEvent(t, subscriber, "checkpoint.forwarded", fmt.Sprintf(`{"id":"%s","type":"websocket","request_id":"%s","reason":"forwarded"}`, messageID, uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a")))
		if string(message.Payload) != "edited" || message.Opcode != marasiws.OpBinary {
			t.Fatalf("\nwanted:\nedited with opcode %d\ngot:\n%s with opcode %d", marasiws.OpBinary, message.Payload, message.Opcode)
		}
	})

	t.Run("should publish a websocket drop with its request_id", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		_, messageID, done := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+messageID.String()+"/drop", ""), http.StatusOK, `{"items":[],"intercept":false,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		drainCheckpointHold(t, done)
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(
			`{"id":"%s","type":"websocket","request_id":"%s","reason":"dropped"}`,
			messageID, uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a"),
		))
	})

	t.Run("should reject intercept_response on a websocket item", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		_, messageID, done := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(messageID)
			drainCheckpointHold(t, done)
		})
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+messageID.String()+"/forward", `{"intercept_response":true}`), http.StatusBadRequest, `{"error":"invalid_checkpoint_request"}`+"\n")
	})

	t.Run("should rebuild http raw on forward and reject a rebuild failure", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, reqID, done := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		t.Cleanup(func() {
			_ = proxy.DropCheckpoint(reqID)
			drainCheckpointHold(t, done)
		})
		drainCheckpointHeld(t, subscriber)

		badRaw := base64.StdEncoding.EncodeToString([]byte("not an HTTP request"))
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+reqID.String()+"/forward", `{"raw":"`+badRaw+`"}`), http.StatusBadRequest, `{"error":"invalid_checkpoint_request","message":"cannot rebuild request: recalculating content length: no blank line ends the headers"}`+"\n")
		assertNoEvent(t, subscriber)
		if !proxy.HasPendingCheckpoint() {
			t.Fatal("rebuild failure resolved the pending item")
		}

		edited := base64.StdEncoding.EncodeToString([]byte("GET /edited HTTP/1.1\r\nHost: marasi.app\r\n\r\n"))
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/checkpoint/"+reqID.String()+"/forward", `{"raw":"`+edited+`"}`), http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		if err := receiveCheckpointHold(t, done); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		assertEvent(t, subscriber, "checkpoint.forwarded", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"forwarded"}`, reqID))
	})

	t.Run("should set intercept without waiting on the project write gate", func(t *testing.T) {
		lifecycle, proxy, dir := newTestProjectLifecycle(t)
		current := canonicalProjectPath(t, filepath.Join(dir, "current.marasi"))
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatalf("opening current project: %v", err)
		}
		server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycle, func() {}, "dev", "default", current)
		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting work: %v", err)
		}
		defer release()

		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			result <- requestControlAPI(server, http.MethodPost, "/checkpoint/intercept", `{"intercept":true}`)
		}()
		select {
		case response := <-result:
			assertControlAPIResponse(t, response, http.StatusOK, `{"items":[],"intercept":true,"websocket_intercept":false,"stream_intercept":false,"enabled":true,"script_status":"ready"}`+"\n")
		case <-time.After(30 * time.Second):
			t.Fatal("checkpoint flag post waited on the project write gate")
		}
	})
}

func TestCheckpointServiceStop(t *testing.T) {
	t.Parallel()

	t.Run("should drop pending http and websocket items then emit dropped", func(t *testing.T) {
		server, proxy := newCheckpointServer(t)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		proxy.SetIntercept(true)
		_, reqID, reqDone := startCheckpointHTTPHold(t, proxy)
		waitForCheckpointItems(t, proxy, 1)
		drainCheckpointHeld(t, subscriber)
		_, messageID, messageDone := startCheckpointWebSocketHold(t, proxy)
		waitForCheckpointItems(t, proxy, 2)
		drainCheckpointHeld(t, subscriber)

		assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, "/service/stop", ""), http.StatusAccepted, `{"status":"shutdown_in_progress"}`+"\n")
		if err := receiveCheckpointHold(t, reqDone); !errors.Is(err, errHoldDropped) {
			t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
		}
		if err := receiveCheckpointHold(t, messageDone); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"request","request_id":null,"reason":"shutdown"}`, reqID))
		assertEvent(t, subscriber, "checkpoint.dropped", fmt.Sprintf(`{"id":"%s","type":"websocket","request_id":"%s","reason":"shutdown"}`, messageID, uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a")))
		if proxy.HasPendingCheckpoint() {
			t.Fatal("wanted no pending checkpoint items after stop")
		}
	})
}

func TestCheckpointEventFrames(t *testing.T) {
	t.Parallel()

	server, proxy := newCheckpointServer(t)
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	stream, reader := connectEventStream(t, httpServer.URL)
	defer stream.Body.Close()

	proxy.SetIntercept(true)
	pair, reqID, done := startCheckpointHTTPHold(t, proxy)
	waitForCheckpointItems(t, proxy, 1)
	wantHeld := fmt.Sprintf(
		"event: checkpoint.held\ndata: {\"id\":\"%s\",\"type\":\"request\",\"raw\":\"%s\",\"intercepted_at\":\"%s\"}\n\n",
		reqID, dumpCheckpointRequest(t, pair.Request), checkpointHeldAt(t, proxy, reqID),
	)
	if got := readEventFrame(t, reader); got != wantHeld {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantHeld, got)
	}

	response := sendControlRequest(t, http.MethodPost, httpServer.URL+"/checkpoint/"+reqID.String()+"/forward", `{}`)
	response.Body.Close()
	wantForwarded := fmt.Sprintf("event: checkpoint.forwarded\ndata: {\"id\":\"%s\",\"type\":\"request\",\"request_id\":null,\"reason\":\"forwarded\"}\n\n", reqID)
	if got := readEventFrame(t, reader); got != wantForwarded {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantForwarded, got)
	}
	if err := receiveCheckpointHold(t, done); err != nil {
		t.Fatalf("wanted: nil\ngot: %v", err)
	}

	_, dropID, dropDone := startCheckpointHTTPHold(t, proxy)
	waitForCheckpointItems(t, proxy, 1)
	if got := readEventFrame(t, reader); !strings.HasPrefix(got, "event: checkpoint.held\n") {
		t.Fatalf("\nwanted:\ncheckpoint.held frame\ngot:\n%s", got)
	}
	response = sendControlRequest(t, http.MethodPost, httpServer.URL+"/checkpoint/"+dropID.String()+"/drop", "")
	response.Body.Close()
	wantDropped := fmt.Sprintf("event: checkpoint.dropped\ndata: {\"id\":\"%s\",\"type\":\"request\",\"request_id\":null,\"reason\":\"dropped\"}\n\n", dropID)
	if got := readEventFrame(t, reader); got != wantDropped {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantDropped, got)
	}
	if err := receiveCheckpointHold(t, dropDone); !errors.Is(err, errHoldDropped) {
		t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
	}

	response = sendControlRequest(t, http.MethodPost, httpServer.URL+"/checkpoint/intercept", `{"intercept":false}`)
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatalf("reading intercept response: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("setting intercept: %d %s", response.StatusCode, body)
	}
	wantUpdated := "event: checkpoint.updated\ndata: {\"intercept\":false,\"websocket_intercept\":false,\"stream_intercept\":false}\n\n"
	if got := readEventFrame(t, reader); got != wantUpdated {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantUpdated, got)
	}
}

func newCheckpointServer(t *testing.T) (*Server, *marasi.Proxy) {
	t.Helper()
	proxy, err := marasi.New()
	if err != nil {
		t.Fatalf("creating proxy: %v", err)
	}
	if err := proxy.WithOptions(marasi.WithCheckpoint(domain.CheckpointConfig{
		Enabled:    true,
		LuaContent: domain.DefaultCheckpointScript,
	})); err != nil {
		t.Fatalf("loading checkpoint: %v", err)
	}
	server := newTestServer(proxy, func() {})
	if err := proxy.WithOptions(
		marasi.WithInterceptHandler(server.HandleIntercept),
		marasi.WithCheckpointAbandonedHandler(server.HandleCheckpointAbandoned),
		marasi.WithWebSocketInterceptHandler(server.HandleWebSocketIntercept),
	); err != nil {
		t.Fatalf("installing checkpoint notify: %v", err)
	}
	return server, proxy
}

func startCheckpointHTTPHold(t *testing.T, proxy *marasi.Proxy) (*marasi.Pair, uuid.UUID, <-chan error) {
	t.Helper()
	return startCheckpointHTTPHoldContext(t, proxy, context.Background())
}

// startCheckpointHTTPHoldContext holds a request whose context is ctx, so cancelling
// ctx stands in for its client leaving.
func startCheckpointHTTPHoldContext(t *testing.T, proxy *marasi.Proxy, ctx context.Context) (*marasi.Pair, uuid.UUID, <-chan error) {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://marasi.app", nil)
	pair := marasi.NewTestPair(req)
	if err := marasi.SetupRequestModifier(proxy, pair); err != nil {
		t.Fatalf("running SetupRequestModifier: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- holdResult(pair, marasi.CheckpointRequestModifier(proxy, pair))
	}()
	return pair, pair.ID, done
}

func startCheckpointHTTPResponseHold(t *testing.T, proxy *marasi.Proxy) (uuid.UUID, <-chan error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "https://marasi.app", nil)
	pair := marasi.NewTestPair(req)
	pair.Response = &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Body:       http.NoBody,
		Request:    req,
	}
	done := make(chan error, 1)
	go func() {
		done <- holdResult(pair, marasi.CheckpointResponseModifier(proxy, pair))
	}()
	return pair.ID, done
}

// checkpointMessageHeldAt is the intercepted_at of the message startCheckpointWebSocketHold holds.
const checkpointMessageHeldAt = "2026-10-31T09:00:00Z"

func startCheckpointWebSocketHold(t *testing.T, proxy *marasi.Proxy) (*marasiws.Message, uuid.UUID, <-chan error) {
	t.Helper()
	messageID := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780b")
	message := &marasiws.Message{
		ID:           messageID,
		ConnectionID: uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809"),
		RequestID:    uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e36780a"),
		Direction:    marasiws.DirectionFromClient,
		Opcode:       marasiws.OpText, Payload: []byte("held"),
		// A compressed three-frame message with metadata, so the item proves
		// each field comes from the held message rather than a zero value.
		FrameCount: 3, Compressed: true, Metadata: map[string]any{"tag": "seen"},
		CreatedAt: time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC),
	}
	done := make(chan error, 1)
	go func() {
		done <- proxy.WebSocketInterceptor.Intercept(message, func(snapshot domain.WebSocketMessage) {
			if proxy.OnWebSocketIntercept == nil {
				return
			}
			_ = proxy.OnWebSocketIntercept(snapshot)
		})
	}()
	return message, messageID, done
}

func waitForCheckpointItems(t *testing.T, proxy *marasi.Proxy, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if len(proxy.CheckpointItems()) == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d checkpoint items, got %d", n, len(proxy.CheckpointItems()))
}

// errHoldDropped is what a hold's result channel carries when Checkpoint
// dropped the pair.
var errHoldDropped = errors.New("checkpoint dropped the pair")

// holdResult is the result of a Checkpoint modifier: its error, or
// errHoldDropped when it dropped the pair.
func holdResult(pair *marasi.Pair, err error) error {
	if err == nil && pair.Dropped() {
		return errHoldDropped
	}
	return err
}

func receiveCheckpointHold(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for checkpoint hold")
		return nil
	}
}

func drainCheckpointHold(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case <-result:
	case <-time.After(2 * time.Second):
	}
}

// checkpointHeldAt returns the held HTTP item's hold time as the control API writes it.
func checkpointHeldAt(t *testing.T, proxy *marasi.Proxy, id uuid.UUID) string {
	t.Helper()
	item, ok := proxy.GetCheckpoint(id)
	if !ok {
		t.Fatalf("checkpoint item %s missing", id)
	}
	return item.InterceptedAt.Format(time.RFC3339Nano)
}

func dumpCheckpointRequest(t *testing.T, req *http.Request) string {
	t.Helper()
	raw, err := httputil.DumpRequest(req, true)
	if err != nil {
		t.Fatalf("dumping request: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func drainCheckpointHeld(t *testing.T, subscriber *eventSubscriber) {
	t.Helper()
	select {
	case event := <-subscriber.events:
		if event.name != "checkpoint.held" {
			t.Fatalf("wanted held event, got %s %s", event.name, event.data)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for checkpoint.held")
	}
}

func waitCheckpointEvent(t *testing.T, subscriber *eventSubscriber, name, data string) {
	t.Helper()
	select {
	case event := <-subscriber.events:
		if event.name != name || string(event.data) != data {
			t.Fatalf("\nwanted:\n%s %s\ngot:\n%s %s", name, data, event.name, event.data)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("\nwanted:\n%s event\ngot:\ntimeout", name)
	}
}

func assertEvent(t *testing.T, subscriber *eventSubscriber, name, data string) {
	t.Helper()
	select {
	case event := <-subscriber.events:
		if event.name != name || string(event.data) != data {
			t.Fatalf("\nwanted:\n%s %s\ngot:\n%s %s", name, data, event.name, event.data)
		}
	default:
		t.Fatalf("\nwanted:\n%s event\ngot:\nno event", name)
	}
}

func assertNoEvent(t *testing.T, subscriber *eventSubscriber) {
	t.Helper()
	select {
	case event := <-subscriber.events:
		t.Fatalf("\nwanted:\nno event\ngot:\n%s %s", event.name, event.data)
	default:
	}
}
