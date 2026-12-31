package db

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestWebSocketRepo_InsertConnection(t *testing.T) {
	t.Parallel()
	t.Run("should insert a connection", func(t *testing.T) {
		repo := setupTestDB(t)

		wantID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		testReqUUID := testRequest(t, repo, map[string]any{})
		wantTime := time.Now().UTC().Truncate(time.Millisecond)

		want := &domain.WebSocketConnection{
			ID:        wantID,
			RequestID: testReqUUID,
			State:     "open",
			Transport: "wss",
			Host:      "marasi.app",
			Path:      "/ws",
			StartedAt: wantTime,
		}

		err = repo.InsertConnection(want)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetConnection(wantID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should fail when creating a second connection with a duplicate request ID", func(t *testing.T) {
		repo := setupTestDB(t)

		firstID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		secondID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		testReqUUID := testRequest(t, repo, map[string]any{})

		err = repo.InsertConnection(&domain.WebSocketConnection{
			ID:        firstID,
			RequestID: testReqUUID,
			State:     "open",
			Transport: "ws",
			Host:      "marasi.app",
			Path:      "/ws",
			StartedAt: time.Now().UTC().Truncate(time.Millisecond),
		})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		err = repo.InsertConnection(&domain.WebSocketConnection{
			ID:        secondID,
			RequestID: testReqUUID,
			State:     "open",
			Transport: "ws",
			Host:      "other.app",
			Path:      "/",
			StartedAt: time.Now().UTC().Truncate(time.Millisecond),
		})
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			t.Fatalf("\nwanted:\nerror containing 'UNIQUE constraint failed'\ngot:\n%v", err)
		}
	})
	t.Run("should fail when request ID does not exist", func(t *testing.T) {
		repo := setupTestDB(t)

		wantID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		missingReqID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		err = repo.InsertConnection(&domain.WebSocketConnection{
			ID:        wantID,
			RequestID: missingReqID,
			State:     "open",
			Transport: "ws",
			Host:      "marasi.app",
			Path:      "/ws",
			StartedAt: time.Now().UTC().Truncate(time.Millisecond),
		})

		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("\nwanted:\nerror containing 'FOREIGN KEY'\ngot:\n%v", err)
		}
	})
}

func TestWebSocketRepo_UpdateConnection(t *testing.T) {
	t.Parallel()
	t.Run("should update lifecyle fields", func(t *testing.T) {
		repo := setupTestDB(t)

		testReqUUID := testRequest(t, repo, map[string]any{})

		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		startedAt := time.Now().UTC().Truncate(time.Millisecond)
		closedAt := time.Now().UTC().Truncate(time.Millisecond)

		want := &domain.WebSocketConnection{
			ID:          connID,
			RequestID:   testReqUUID,
			State:       "closed",
			Transport:   "wss",
			Host:        "marasi.app",
			Path:        "/ws",
			StartedAt:   startedAt,
			ClosedAt:    &closedAt,
			CloseCode:   1000,
			CloseReason: "bye",
		}

		err = repo.InsertConnection(&domain.WebSocketConnection{
			ID:        connID,
			RequestID: testReqUUID,
			State:     "open",
			Transport: "wss",
			Host:      "marasi.app",
			Path:      "/ws",
			StartedAt: startedAt,
		})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		err = repo.UpdateConnection(&domain.WebSocketConnection{
			ID:          connID,
			State:       "closed",
			ClosedAt:    &closedAt,
			CloseCode:   1000,
			CloseReason: "bye",
			Host:        "should-not-change.example",
			Path:        "/nope",
		})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetConnection(connID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should fail if connection doesn't exist", func(t *testing.T) {
		repo := setupTestDB(t)

		missingID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		err = repo.UpdateConnection(&domain.WebSocketConnection{
			ID:    missingID,
			State: "closed",
		})
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !strings.Contains(err.Error(), "no websocket connection found") {
			t.Fatalf("\nwanted:\nerror containing 'no websocket connection found'\ngot:\n%v", err)
		}
	})
}

func TestWebSocketRepo_GetConnection(t *testing.T) {
	t.Parallel()
	t.Run("should return negotiated deflate and removed extensions", func(t *testing.T) {
		repo := setupTestDB(t)

		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		want := &domain.WebSocketConnection{
			ID:        connID,
			RequestID: testRequest(t, repo, map[string]any{}),
			State:     "open",
			Transport: "ws",
			Host:      "marasi.app",
			Path:      "/ws",
			StartedAt: time.Now().UTC().Truncate(time.Millisecond),
			Deflate: &domain.WebSocketDeflate{
				ServerNoContextTakeover: true,
				ClientNoContextTakeover: false,
				ServerMaxWindowBits:     15,
				ClientMaxWindowBits:     10,
			},
			RemovedExtensions: []string{"x-webkit-deflate-frame", "foo"},
		}

		if err := repo.InsertConnection(want); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if err := repo.UpdateConnection(&domain.WebSocketConnection{ID: connID, State: "closed"}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want.State = "closed"

		byID, err := repo.GetConnection(connID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		byRequest, err := repo.GetConnectionByRequestID(want.RequestID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		listed, _, err := repo.ListConnections(nil, 10)
		if err != nil || len(listed) != 1 {
			t.Fatalf("\nwanted:\none connection\ngot:\n%v %v", listed, err)
		}

		for _, got := range []*domain.WebSocketConnection{byID, byRequest, listed[0]} {
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
			}
		}
	})

	t.Run("should error if connection does not exist", func(t *testing.T) {
		repo := setupTestDB(t)

		missingID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		_, err = repo.GetConnection(missingID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "getting websocket connection") {
			t.Fatalf("\nwanted:\nerror containing 'getting websocket connection'\ngot:\n%v", err)
		}
	})
}

func TestWebSocketRepo_GetConnectionByRequestID(t *testing.T) {
	t.Parallel()
	t.Run("should error if no connection exists for request", func(t *testing.T) {
		repo := setupTestDB(t)

		testReqUUID := testRequest(t, repo, map[string]any{})

		_, err := repo.GetConnectionByRequestID(testReqUUID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !strings.Contains(err.Error(), "getting websocket connection for request") {
			t.Fatalf("\nwanted:\nerror containing 'getting websocket connection for request'\ngot:\n%v", err)
		}
	})
}

// insertTestConnection stores an open connection for messages to belong to.
func insertTestConnection(t *testing.T, repo *Repository, connID, requestID uuid.UUID) {
	t.Helper()
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connID, RequestID: requestID, State: "open", Transport: "wss",
		Host: "marasi.app", Path: "/ws", StartedAt: time.Now().UTC().Truncate(time.Millisecond),
	}); err != nil {
		t.Fatalf("inserting the connection: %v", err)
	}
}

func TestWebSocketRepo_InsertMessage(t *testing.T) {
	t.Parallel()
	t.Run("should insert a message", func(t *testing.T) {
		repo := setupTestDB(t)

		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		msgID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		testReqUUID := testRequest(t, repo, map[string]any{})
		wantTime := time.Now().UTC().Truncate(time.Millisecond)

		want := &domain.WebSocketMessage{
			ID:           msgID,
			ConnectionID: connID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   3,
			Compressed:   true,
			Payload:      []byte("hello"),
			IsBinary:     false,
			CreatedAt:    wantTime,
			Metadata:     map[string]any{"key": "value"},
		}

		insertTestConnection(t, repo, connID, testReqUUID)

		err = repo.InsertMessage(want)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetMessagesByRequestID(testReqUUID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if want := []*domain.WebSocketMessage{want}; !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should fail when connection ID does not exist", func(t *testing.T) {
		repo := setupTestDB(t)

		msgID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		missingConnID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		err = repo.InsertMessage(&domain.WebSocketMessage{
			ID:           msgID,
			ConnectionID: missingConnID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("hello"),
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{},
		})
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("\nwanted:\nerror containing 'FOREIGN KEY'\ngot:\n%v", err)
		}
	})

	t.Run("should fail when message ID already exists", func(t *testing.T) {
		repo := setupTestDB(t)

		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		msgID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		testReqUUID := testRequest(t, repo, map[string]any{})

		msg := &domain.WebSocketMessage{
			ID:           msgID,
			ConnectionID: connID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("first"),
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{},
		}

		insertTestConnection(t, repo, connID, testReqUUID)

		err = repo.InsertMessage(msg)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		err = repo.InsertMessage(&domain.WebSocketMessage{
			ID:           msgID,
			ConnectionID: connID,
			Direction:    "server",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("dup"),
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{},
		})
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			t.Fatalf("\nwanted:\nerror containing 'UNIQUE constraint failed'\ngot:\n%v", err)
		}
	})
}

func TestWebSocketRepo_GetMessagesByRequestID(t *testing.T) {
	t.Parallel()
	t.Run("should return messages for upgrade request ordered by id ascending", func(t *testing.T) {
		repo := setupTestDB(t)

		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		firstID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		secondID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		testReqUUID := testRequest(t, repo, map[string]any{})
		otherReqUUID := testRequest(t, repo, map[string]any{})

		otherConnID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		otherMsgID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		first := &domain.WebSocketMessage{
			ID:           firstID,
			ConnectionID: connID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("one"),
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{},
		}

		second := &domain.WebSocketMessage{
			ID:           secondID,
			ConnectionID: connID,
			Direction:    "server",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("two"),
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{},
		}

		insertTestConnection(t, repo, connID, testReqUUID)

		err = repo.InsertMessage(first)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		err = repo.InsertMessage(second)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		insertTestConnection(t, repo, otherConnID, otherReqUUID)

		err = repo.InsertMessage(&domain.WebSocketMessage{
			ID:           otherMsgID,
			ConnectionID: otherConnID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("other"),
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetMessagesByRequestID(testReqUUID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		want := []*domain.WebSocketMessage{first, second}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return an empty slice when request has no connection", func(t *testing.T) {
		repo := setupTestDB(t)

		testReqUUID := testRequest(t, repo, map[string]any{})

		got, err := repo.GetMessagesByRequestID(testReqUUID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(got))
		}
	})

	t.Run("should return an empty slice when connection has no messages", func(t *testing.T) {
		repo := setupTestDB(t)

		connID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		testReqUUID := testRequest(t, repo, map[string]any{})

		insertTestConnection(t, repo, connID, testReqUUID)

		got, err := repo.GetMessagesByRequestID(testReqUUID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(got))
		}
	})

	t.Run("should page newest-first using idx_ws_msgs_connection_id_id without temp B-tree sort", func(t *testing.T) {
		repo := setupTestDB(t)

		connID := uuid.Must(uuid.NewV7())
		plan := queryPlan(t, repo,
			`SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, m.payload, m.is_binary, m.created_at, m.metadata
			 FROM websocket_messages m
			 WHERE m.connection_id = ?
			 ORDER BY m.id DESC LIMIT 201`,
			connID)
		if !strings.Contains(plan, "idx_ws_msgs_connection_id_id") {
			t.Fatalf("expected QueryMessages plan to use idx_ws_msgs_connection_id_id, got:\n%s", plan)
		}
		if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("expected QueryMessages plan to avoid temp B-tree sort, got:\n%s", plan)
		}
	})
}

func TestWebSocketRepo_GetMessage(t *testing.T) {
	t.Parallel()

	t.Run("should return one stored message in full with its request id", func(t *testing.T) {
		repo := setupTestDB(t)
		reqID := testRequest(t, repo, map[string]any{})
		connID := uuid.Must(uuid.NewV7())
		msgID := uuid.Must(uuid.NewV7())
		insertTestConnection(t, repo, connID, reqID)

		want := &domain.WebSocketMessage{
			ID:           msgID,
			ConnectionID: connID,
			RequestID:    reqID,
			Direction:    "server",
			Opcode:       2,
			FrameCount:   2,
			Compressed:   true,
			Payload:      bytes.Repeat([]byte{0xde, 0xad}, 1024),
			IsBinary:     true,
			CreatedAt:    time.Now().UTC().Truncate(time.Millisecond),
			Metadata:     map[string]any{"tag": "full"},
		}
		if err := repo.InsertMessage(want); err != nil {
			t.Fatalf("inserting message: %v", err)
		}

		got, err := repo.GetMessage(msgID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
	})

	t.Run("should return ErrWebSocketMessageNotFound for an unknown id", func(t *testing.T) {
		repo := setupTestDB(t)
		_, err := repo.GetMessage(uuid.Must(uuid.NewV7()))
		if !errors.Is(err, domain.ErrWebSocketMessageNotFound) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrWebSocketMessageNotFound, err)
		}
	})
}

func TestWebSocketRepo_QueryMessagesPayloadPrefixAndMessageCount(t *testing.T) {
	t.Parallel()

	repo := setupTestDB(t)
	req1 := testRequest(t, repo, map[string]any{})
	req2 := testRequest(t, repo, map[string]any{})
	conn1 := uuid.Must(uuid.NewV7())
	conn2 := uuid.Must(uuid.NewV7())
	insertTestConnection(t, repo, conn1, req1)
	insertTestConnection(t, repo, conn2, req2)

	now := time.Now().UTC().Truncate(time.Millisecond)
	insert := func(connID uuid.UUID, payload []byte, offset time.Duration) uuid.UUID {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID:           id,
			ConnectionID: connID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      payload,
			CreatedAt:    now.Add(offset),
			Metadata:     map[string]any{},
		}); err != nil {
			t.Fatalf("inserting message: %v", err)
		}
		return id
	}

	emptyID := insert(conn1, nil, time.Second)
	exactID := insert(conn1, []byte("12345"), 2*time.Second)
	longID := insert(conn1, []byte("0123456789abcdef"), 3*time.Second)
	insert(conn2, []byte("other"), 4*time.Second)

	t.Run("should report message_count on get, get by request, and list", func(t *testing.T) {
		got1, err := repo.GetConnection(conn1)
		if err != nil || got1.MessageCount != 3 {
			t.Fatalf("\nwanted:\nmessage_count 3\ngot:\n%+v %v", got1, err)
		}
		got1ByReq, err := repo.GetConnectionByRequestID(req1)
		if err != nil || got1ByReq.MessageCount != 3 {
			t.Fatalf("\nwanted:\nmessage_count 3\ngot:\n%+v %v", got1ByReq, err)
		}
		listed, _, err := repo.ListConnections(nil, 10)
		if err != nil || len(listed) != 2 {
			t.Fatalf("\nwanted:\n2 connections\ngot:\n%+v %v", listed, err)
		}
		// Newest first: conn2 (1 message), then conn1 (3 messages).
		if listed[0].ID != conn2 || listed[0].MessageCount != 1 || listed[1].ID != conn1 || listed[1].MessageCount != 3 {
			t.Fatalf("\nwanted:\nconn2=1, conn1=3\ngot:\n%s=%d, %s=%d", listed[0].ID, listed[0].MessageCount, listed[1].ID, listed[1].MessageCount)
		}
	})

	t.Run("should keep full payloads and nil prefix metadata when PayloadPrefix is nil", func(t *testing.T) {
		page, err := repo.QueryMessages(conn1, domain.WebSocketMessageQuery{Limit: 10})
		if err != nil || len(page.Items) != 3 {
			t.Fatalf("\nwanted:\n3 messages\ngot:\n%+v %v", page.Items, err)
		}
		if string(page.Items[0].Payload) != "0123456789abcdef" || page.Items[0].PayloadSize != nil || page.Items[0].PayloadTruncated != nil {
			t.Fatalf("\nwanted:\nfull payload with nil size/truncated\ngot:\n%+v", page.Items[0])
		}
	})

	t.Run("should slice payload prefix and report full size and truncation", func(t *testing.T) {
		prefix := 5
		page, err := repo.QueryMessages(conn1, domain.WebSocketMessageQuery{Limit: 10, PayloadPrefix: &prefix})
		if err != nil || len(page.Items) != 3 {
			t.Fatalf("\nwanted:\n3 messages\ngot:\n%+v %v", page.Items, err)
		}
		type wantItem struct {
			id        uuid.UUID
			payload   string
			size      int64
			truncated bool
		}
		wants := []wantItem{
			{id: longID, payload: "01234", size: 16, truncated: true},
			{id: exactID, payload: "12345", size: 5, truncated: false},
			{id: emptyID, payload: "", size: 0, truncated: false},
		}
		for i, want := range wants {
			got := page.Items[i]
			if got.ID != want.id || string(got.Payload) != want.payload ||
				got.PayloadSize == nil || *got.PayloadSize != want.size ||
				got.PayloadTruncated == nil || *got.PayloadTruncated != want.truncated {
				t.Fatalf("item %d\nwanted:\n%+v\ngot:\nid=%s payload=%q size=%v truncated=%v",
					i, want, got.ID, string(got.Payload), got.PayloadSize, got.PayloadTruncated)
			}
		}
	})

	t.Run("should support zero payload prefix without returning payload bytes", func(t *testing.T) {
		prefix := 0
		page, err := repo.QueryMessages(conn1, domain.WebSocketMessageQuery{Limit: 10, PayloadPrefix: &prefix})
		if err != nil || len(page.Items) != 3 {
			t.Fatalf("\nwanted:\n3 messages\ngot:\n%+v %v", page.Items, err)
		}
		// longID (16 bytes -> truncated), exactID (5 bytes -> truncated), emptyID (0 bytes -> not truncated).
		if len(page.Items[0].Payload) != 0 || *page.Items[0].PayloadSize != 16 || !*page.Items[0].PayloadTruncated {
			t.Fatalf("long item got payload=%q size=%v truncated=%v", page.Items[0].Payload, page.Items[0].PayloadSize, page.Items[0].PayloadTruncated)
		}
		if len(page.Items[1].Payload) != 0 || *page.Items[1].PayloadSize != 5 || !*page.Items[1].PayloadTruncated {
			t.Fatalf("exact item got payload=%q size=%v truncated=%v", page.Items[1].Payload, page.Items[1].PayloadSize, page.Items[1].PayloadTruncated)
		}
		if len(page.Items[2].Payload) != 0 || *page.Items[2].PayloadSize != 0 || *page.Items[2].PayloadTruncated {
			t.Fatalf("empty item got payload=%q size=%v truncated=%v", page.Items[2].Payload, page.Items[2].PayloadSize, page.Items[2].PayloadTruncated)
		}
	})

	t.Run("should reject negative payload prefix", func(t *testing.T) {
		neg := -1
		if _, err := repo.QueryMessages(conn1, domain.WebSocketMessageQuery{Limit: 10, PayloadPrefix: &neg}); err == nil {
			t.Fatal("\nwanted:\nerror for negative payload prefix\ngot:\nnil")
		}
	})

	t.Run("should preserve idx_ws_msgs_connection_id_id plan for prefix query", func(t *testing.T) {
		plan := queryPlan(t, repo,
			`SELECT m.id, m.connection_id, m.direction, m.opcode, m.frame_count, m.compressed, substr(m.payload, 1, ?) AS payload, coalesce(octet_length(m.payload), 0) AS payload_size, m.is_binary, m.created_at, m.metadata
			 FROM websocket_messages m
			 WHERE m.connection_id = ?
			 ORDER BY m.id DESC LIMIT 201`,
			256, conn1)
		if !strings.Contains(plan, "idx_ws_msgs_connection_id_id") || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("unexpected query plan:\n%s", plan)
		}
	})
}
