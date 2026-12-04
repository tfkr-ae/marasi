package db

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
)

// storedMessageIndexMatches returns the message_ids whose stored message_index
// row matches the FTS5 expression match, read on a separate read-only
// connection so nothing in the capturing repository runs first.
func storedMessageIndexMatches(t *testing.T, path, match string) []uuid.UUID {
	t.Helper()
	reader, err := sqlx.Connect("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("opening the stored message index: %v", err)
	}
	defer reader.Close()
	var ids []uuid.UUID
	err = reader.Select(&ids, `SELECT k.message_id FROM message_index
		JOIN message_index_key k ON k.id = message_index.rowid
		WHERE message_index MATCH ?
		ORDER BY k.message_id`, match)
	if err != nil {
		t.Fatalf("reading the stored message index: %v", err)
	}
	return ids
}

// stopMessageIndexQueue stops repo's scheduled message index flushes without a
// final flush, and waits for any flush already in progress.
func stopMessageIndexQueue(repo *Repository) {
	repo.messageIndexQueue.stop()
}

func TestMessageIndexQueue_CapturedMessagesAreIndexedWithinASecond(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	path := projectFile(t, repo)

	wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
	connID := insertWSConn(t, repo, wsPair)
	wsMsgID, _ := uuid.NewV7()
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: wsMsgID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1,
		Payload: []byte("ws-debounced-needle"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatalf("InsertMessage: %v", err)
	}

	grpcPair := insertPairWithHeaders(t, repo, []byte(":method: POST\r\n:path: /svc/Call\r\ncontent-type: application/grpc\r\n\r\n"), nil, "")
	streamMsgID, _ := uuid.NewV7()
	if err := repo.InsertStreamMessage(&domain.StreamMessage{
		ID: streamMsgID, PairID: grpcPair, Direction: domain.StreamDirectionRequest, Framing: "grpc",
		Payload: mustEncodeProto(t, "1:LEN {\"stream-debounced-needle\"}\n"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatalf("InsertStreamMessage: %v", err)
	}

	for match, want := range map[string]uuid.UUID{
		`payload : "ws-debounced-needle"`:     wsMsgID,
		`payload : "stream-debounced-needle"`: streamMsgID,
	} {
		deadline := time.Now().Add(1500 * time.Millisecond)
		for {
			got := storedMessageIndexMatches(t, path, match)
			if len(got) == 1 && got[0] == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s\nwanted:\n%v\ngot:\n%v", match, []uuid.UUID{want}, got)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func TestMessageIndexQueue_EmptyQueueChecksReaderWithoutWriterContention(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/project.marasi"
	repo := openTestProjectFile(t, path)
	defer repo.Close()

	// Hold the SQLite write lock on a separate connection. If flushMessageIndexQueue
	// tried to acquire the writer, it would block for busy_timeout and fail.
	holder, err := sqlx.Connect("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("opening lock holder: %v", err)
	}
	defer holder.Close()
	lock, err := holder.Beginx()
	if err != nil {
		t.Fatalf("starting lock tx: %v", err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`UPDATE background_job SET version = version`); err != nil {
		t.Fatalf("taking write lock: %v", err)
	}

	start := time.Now()
	if err := repo.flushMessageIndexQueue(); err != nil {
		t.Fatalf("flushMessageIndexQueue on empty queue: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("empty queue flush took %v; expected instant reader-pool fast path", elapsed)
	}
}

func TestMessageIndexQueue_FlushesOnClose(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/project.marasi"
	repo := openTestProjectFile(t, path)

	// Stop the timer so only Close() can flush the queued messages.
	stopMessageIndexQueue(repo)
	wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
	connID := insertWSConn(t, repo, wsPair)
	wsMsgID, _ := uuid.NewV7()
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: wsMsgID, ConnectionID: connID, Direction: "server", Opcode: 1, FrameCount: 1,
		Payload: []byte("flush-on-close-ws"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	streamMsgID, _ := uuid.NewV7()
	if err := repo.InsertStreamMessage(&domain.StreamMessage{
		ID: streamMsgID, PairID: wsPair, Direction: domain.StreamDirectionResponse, Framing: "sse",
		Payload: []byte("data: flush-on-close-sse\n\n"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}

	if err := repo.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	if got := storedMessageIndexMatches(t, path, `payload : "flush-on-close-ws"`); len(got) != 1 || got[0] != wsMsgID {
		t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", wsMsgID, got)
	}
	if got := storedMessageIndexMatches(t, path, `payload : "flush-on-close-sse"`); len(got) != 1 || got[0] != streamMsgID {
		t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", streamMsgID, got)
	}
}

func TestMessageIndexQueue_CrashRecoveryResumesOnReopen(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	path := projectFile(t, repo)

	stopMessageIndexQueue(repo)
	wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
	connID := insertWSConn(t, repo, wsPair)
	wsMsgID, _ := uuid.NewV7()
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: wsMsgID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1,
		Payload: []byte("crash-recovery-ws"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	streamMsgID, _ := uuid.NewV7()
	if err := repo.InsertStreamMessage(&domain.StreamMessage{
		ID: streamMsgID, PairID: wsPair, Direction: domain.StreamDirectionResponse, Framing: "ndjson",
		Payload: []byte(`{"k":"crash-recovery-stream"}`), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}

	var queued int
	if err := repo.reader.Get(&queued, `SELECT count(*) FROM message_index_pending`); err != nil || queued != 2 {
		t.Fatalf("\nwanted:\n2 queued messages before crash\ngot:\n%d, %v", queued, err)
	}

	// Simulate process crash (no close flush).
	stopIndexQueue(repo)
	stopMessageIndexQueue(repo)
	_ = repo.db.Close()

	reopened := openTestProjectFile(t, path)
	defer reopened.Close()

	// Reopening resumes the message index queue automatically.
	for match, want := range map[string]uuid.UUID{
		`payload : "crash-recovery-ws"`:     wsMsgID,
		`payload : "crash-recovery-stream"`: streamMsgID,
	} {
		deadline := time.Now().Add(1500 * time.Millisecond)
		for {
			got := storedMessageIndexMatches(t, path, match)
			if len(got) == 1 && got[0] == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s\nwanted:\n%v\ngot:\n%v", match, []uuid.UUID{want}, got)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func TestMessageIndexQueue_DropsCorruptRowWithoutWedgingQueue(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	stopMessageIndexQueue(repo)

	pair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
	connID := insertWSConn(t, repo, pair)
	badID, _ := uuid.NewV7()
	goodID, _ := uuid.NewV7()
	for _, m := range []*domain.WebSocketMessage{
		{ID: badID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1, Payload: []byte("bad-row-payload"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
		{ID: goodID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1, Payload: []byte("good-row-payload"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{}},
	} {
		if err := repo.InsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.writer.Exec(`UPDATE websocket_messages SET metadata = 'not json' WHERE id = ?`, badID); err != nil {
		t.Fatal(err)
	}

	if err := repo.flushMessageIndexQueue(); err != nil {
		t.Fatalf("flushMessageIndexQueue: %v", err)
	}
	var pending int
	if err := repo.reader.Get(&pending, `SELECT count(*) FROM message_index_pending`); err != nil || pending != 0 {
		t.Fatalf("\nwanted:\n0 pending after flush\ngot:\n%d, %v", pending, err)
	}
	if hits := messageIndexMatches(t, repo, `payload : "good-row-payload"`); len(hits) != 1 || hits[0] != goodID {
		t.Fatalf("\nwanted:\ngood message indexed [%s]\ngot:\n%v", goodID, hits)
	}
}

func TestMessageIndexQueue_FlushesBeforeTextReadsAndBulkAsOfDrain(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	stopIndexQueue(repo)
	stopMessageIndexQueue(repo)

	pair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
	connID := insertWSConn(t, repo, pair)

	// 1. A text traffic read (CountTraffic with text term) must flush message_index_pending.
	msg1, _ := uuid.NewV7()
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: msg1, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1,
		Payload: []byte("flush-before-read-token"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `"anything"`}); err != nil {
		t.Fatalf("CountTraffic: %v", err)
	}
	if hits := messageIndexMatches(t, repo, `payload : "flush-before-read-token"`); len(hits) != 1 || hits[0] != msg1 {
		t.Fatalf("\nwanted:\nmsg1 flushed before text read [%s]\ngot:\n%v", msg1, hits)
	}

	// 2. A message arriving between bulkInTx's pre-flush and its transaction is
	// drained inside the bulk transaction when its pair is <= AsOf.
	var msg2 uuid.UUID
	repo.afterBulkFlush = func() {
		msg2, _ = uuid.NewV7()
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: msg2, ConnectionID: connID, Direction: "server", Opcode: 1, FrameCount: 1,
			Payload: []byte("bulk-asof-drain-token"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Errorf("InsertMessage in afterBulkFlush: %v", err)
		}
	}
	sel := domain.Selection{Query: &domain.SelectionQuery{Text: `"anything"`, AsOf: pair}}
	if _, err := repo.SetHighlight(sel, 2); err != nil {
		t.Fatalf("SetHighlight: %v", err)
	}
	if hits := messageIndexMatches(t, repo, `payload : "bulk-asof-drain-token"`); len(hits) != 1 || hits[0] != msg2 {
		t.Fatalf("\nwanted:\nmsg2 drained inside bulk tx [%s]\ngot:\n%v", msg2, hits)
	}
}

func TestMessageIndexQueue_InsertResponseRequeuesLiveStreamMessages(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	stopIndexQueue(repo)
	stopMessageIndexQueue(repo)

	t.Run("should re-index live response stream messages as protobuf text form once InsertResponse stores response Content-Type", func(t *testing.T) {
		pairID := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		// Request head has a non-protobuf Content-Type and response is still live (not yet stored).
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          pairID,
			Scheme:      "https",
			Method:      "POST",
			Host:        "grpc.example.com",
			Path:        "/pkg.Svc/Stream",
			Raw:         []byte("POST /pkg.Svc/Stream HTTP/1.1\r\nHost: grpc.example.com\r\nContent-Type: application/json\r\n\r\n"),
			RequestedAt: now,
			Metadata:    map[string]any{},
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}

		// Encode a protobuf payload whose text form contains "VARINT 4242" (and a NUL varint so raw bytes are not UTF-8 text).
		protoPayload, err := protoscope.Encode("1:VARINT 0\n2:VARINT 4242\n3:LEN {\"live-proto-secret\"}\n")
		if err != nil {
			t.Fatalf("protoscope.Encode: %v", err)
		}
		msgID := uuid.Must(uuid.NewV7())
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID:        msgID,
			PairID:    pairID,
			Direction: domain.StreamDirectionResponse,
			Framing:   "grpc",
			Payload:   protoPayload,
			CreatedAt: now,
			Metadata:  map[string]any{},
		}); err != nil {
			t.Fatalf("InsertStreamMessage: %v", err)
		}

		// Simulate the debounced queue flushing while the streamed response is still live.
		if err := repo.flushMessageIndexQueue(); err != nil {
			t.Fatalf("flushMessageIndexQueue before InsertResponse: %v", err)
		}
		beforePage, err := repo.QueryStreamMessages(pairID, domain.StreamMessageQuery{
			Text:  `payload:"VARINT 4242"`,
			Limit: 10,
		})
		if err != nil {
			t.Fatalf("QueryStreamMessages before InsertResponse: %v", err)
		}
		if len(beforePage.Items) != 0 {
			t.Fatalf("\nwanted:\n0 matches before InsertResponse stores protobuf Content-Type\ngot:\n%d", len(beforePage.Items))
		}

		// Now commit the response with protobuf Content-Type; InsertResponse must re-queue the response stream message.
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          pairID,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "application/grpc",
			Length:      "0",
			Raw:         []byte("HTTP/1.1 200 OK\r\nContent-Type: application/grpc\r\n\r\n"),
			RespondedAt: now,
			Metadata:    map[string]any{},
		}); err != nil {
			t.Fatalf("InsertResponse: %v", err)
		}

		var pending int
		if err := repo.reader.Get(&pending, `SELECT count(*) FROM message_index_pending WHERE kind = 'stream' AND message_id = ?`, msgID); err != nil || pending != 1 {
			t.Fatalf("\nwanted:\nresponse stream message re-queued in message_index_pending (1)\ngot:\n%d, %v", pending, err)
		}

		// Scoped stream message query flushes pending and finds the protobuf text form.
		afterStreamPage, err := repo.QueryStreamMessages(pairID, domain.StreamMessageQuery{
			Text:  `payload:"VARINT 4242"`,
			Limit: 10,
		})
		if err != nil {
			t.Fatalf("QueryStreamMessages after InsertResponse: %v", err)
		}
		if len(afterStreamPage.Items) != 1 || afterStreamPage.Items[0].ID != msgID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", msgID, afterStreamPage.Items)
		}

		// Universal traffic query also finds the pair via stream_message and reports matched_in.
		trafficPage, err := repo.ListTraffic(domain.TrafficQuery{
			Text:  `stream_message:"VARINT 4242"`,
			Limit: 10,
		})
		if err != nil {
			t.Fatalf("ListTraffic after InsertResponse: %v", err)
		}
		if len(trafficPage.Items) != 1 || trafficPage.Items[0].ID != pairID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", pairID, trafficPage.Items)
		}
	})
}

func TestMessageIndexQueue_PagesPendingWithoutTempSortAndDrainsAll(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()
	stopIndexQueue(repo)
	stopMessageIndexQueue(repo)

	// Verify the paged queue read uses the WITHOUT ROWID primary key without a temp B-tree sort.
	type planRow struct {
		ID      int    `db:"id"`
		Parent  int    `db:"parent"`
		NotUsed int    `db:"notused"`
		Detail  string `db:"detail"`
	}
	var plan []planRow
	if err := repo.reader.Select(&plan, `EXPLAIN QUERY PLAN SELECT kind, message_id FROM message_index_pending ORDER BY kind, message_id LIMIT ?`, messageIndexQueuePageSize); err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	for _, row := range plan {
		if strings.Contains(strings.ToUpper(row.Detail), "TEMP B-TREE") {
			t.Fatalf("\nwanted:\nPK-ordered scan of message_index_pending without temp B-tree\ngot:\n%v", plan)
		}
	}

	// Queue more than messageIndexQueuePageSize messages and confirm flushMessageIndexQueue drains all pages.
	pair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), nil, "")
	connID := insertWSConn(t, repo, pair)
	const count = messageIndexQueuePageSize + 25
	now := time.Now().UTC()
	var lastID uuid.UUID
	if err := repo.inTx(func(tx *sqlx.Tx) error {
		for i := range count {
			id := uuid.Must(uuid.NewV7())
			lastID = id
			payload := fmt.Sprintf("paged-queue-token-%04d", i)
			if _, err := tx.Exec(`INSERT INTO websocket_messages (id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata)
				VALUES (?, ?, 'client', 1, 1, 0, ?, 0, ?, '{}')`, id, connID, []byte(payload), now); err != nil {
				return err
			}
			if err := queueMessageIndex(tx, messageKindWebSocket, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seeding %d queued messages: %v", count, err)
	}

	if err := repo.flushMessageIndexQueue(); err != nil {
		t.Fatalf("flushMessageIndexQueue: %v", err)
	}
	var remaining int
	if err := repo.reader.Get(&remaining, `SELECT count(*) FROM message_index_pending`); err != nil || remaining != 0 {
		t.Fatalf("\nwanted:\n0 pending after full flush\ngot:\n%d, %v", remaining, err)
	}
	wantNeedle := fmt.Sprintf(`payload : "paged-queue-token-%04d"`, count-1)
	if hits := messageIndexMatches(t, repo, wantNeedle); len(hits) != 1 || hits[0] != lastID {
		t.Fatalf("\nwanted:\nlast queued message indexed [%s]\ngot:\n%v", lastID, hits)
	}
}
