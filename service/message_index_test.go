package service

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
)

// seedProjectWithUnindexedMessages creates a project whose pairs are already
// indexed (traffic_index and annotation_index complete), but whose WebSocket
// and stream messages were written without message_index rows — matching an
// upgraded project or an older binary's messages.
func seedProjectWithUnindexedMessages(t *testing.T, path string, wsCount, streamCount int) (wsPair, grpcPair uuid.UUID, wsMsgIDs, streamMsgIDs []uuid.UUID) {
	t.Helper()
	conn, err := db.New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	repo := db.NewProxyRepo(conn)

	wsPair, _ = uuid.NewV7()
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID: wsPair, Scheme: "https", Method: "GET", Host: "example.com", Path: "/ws",
		Raw: []byte("GET /ws HTTP/1.1\r\nHost: example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertRequest wsPair: %v", err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID: wsPair, Status: "101 Switching Protocols", StatusCode: 101,
		Raw: []byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"), Metadata: map[string]any{}, RespondedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertResponse wsPair: %v", err)
	}
	connID, _ := uuid.NewV7()
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connID, RequestID: wsPair, State: "open", Transport: "wss",
		Host: "example.com", Path: "/ws", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection: %v", err)
	}

	grpcPair, _ = uuid.NewV7()
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID: grpcPair, Scheme: "https", Method: "POST", Host: "example.com", Path: "/svc/Call",
		Raw: []byte(":method: POST\r\n:path: /svc/Call\r\ncontent-type: application/grpc\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertRequest grpcPair: %v", err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID: grpcPair, Status: "200 OK", StatusCode: 200, ContentType: "application/grpc",
		Raw: []byte(":status: 200\r\ncontent-type: application/grpc\r\n\r\n"), Metadata: map[string]any{}, RespondedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertResponse grpcPair: %v", err)
	}

	// Close repo cleanly so traffic_index / annotation_index are flushed and complete.
	if err := repo.Close(); err != nil {
		t.Fatalf("repo.Close: %v", err)
	}

	// Write messages directly into SQLite (no message_index rows, no high_water update,
	// no message_index background_job row) to simulate an upgraded project from pre-38.
	raw, err := sqlx.Connect("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("raw connect: %v", err)
	}
	defer raw.Close()

	tx, err := raw.Beginx()
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer tx.Rollback()
	for i := range wsCount {
		id, _ := uuid.NewV7()
		wsMsgIDs = append(wsMsgIDs, id)
		_, err := tx.Exec(`INSERT INTO websocket_messages
			(id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata)
			VALUES (?, ?, 'client', 1, 1, 0, ?, 0, ?, '{}')`,
			id, connID, []byte(fmt.Sprintf("upgrade-ws-message-%d", i)), time.Now().UTC())
		if err != nil {
			t.Fatalf("seeding ws message: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	for i := range streamCount {
		id, _ := uuid.NewV7()
		streamMsgIDs = append(streamMsgIDs, id)
		payload, err := protoscope.Encode(fmt.Sprintf("1:LEN {\"upgrade-grpc-message-%d\"}\n", i))
		if err != nil {
			t.Fatalf("protoscope.Encode: %v", err)
		}
		_, err = tx.Exec(`INSERT INTO stream_messages
			(id, request_id, direction, framing, flags, payload, compressed, created_at, metadata)
			VALUES (?, ?, 'request', 'grpc', 0, ?, 0, ?, '{}')`,
			id, grpcPair, payload, time.Now().UTC())
		if err != nil {
			t.Fatalf("seeding stream message: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	// Delete the message_index job row to simulate upgrading from migration 37.
	if _, err := tx.Exec(`DELETE FROM background_job WHERE name = ?`, domain.JobMessageIndex); err != nil {
		t.Fatalf("deleting message_index job row: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	return wsPair, grpcPair, wsMsgIDs, streamMsgIDs
}

func messageIndexCount(t *testing.T, path string) (docsize, keys, pending int) {
	t.Helper()
	conn, err := sqlx.Connect("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("opening project read-only: %v", err)
	}
	defer conn.Close()
	if err := conn.Get(&docsize, `SELECT count(*) FROM message_index_docsize`); err != nil {
		t.Fatalf("counting message_index_docsize: %v", err)
	}
	if err := conn.Get(&keys, `SELECT count(*) FROM message_index_key`); err != nil {
		t.Fatalf("counting message_index_key: %v", err)
	}
	if err := conn.Get(&pending, `SELECT count(*) FROM message_index_pending`); err != nil {
		t.Fatalf("counting message_index_pending: %v", err)
	}
	return docsize, keys, pending
}

func TestMessageIndex_ServiceLifecycle(t *testing.T) {
	t.Run("should backfill upgraded messages, report index.complete, refuse text bulk selection while incomplete, and announce traffic.index_complete once", func(t *testing.T) {
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "upgrade.marasi"))
		_, grpcPair, _, _ := seedProjectWithUnindexedMessages(t, path, 4, 3)

		server, lifecycle, subscriber := newIndexServer(t)
		pacer := paceIndexBuild(lifecycle, path)

		openProjectPath(t, lifecycle, path)
		pacer.waitBatch(t)

		// While message_index is incomplete, GET /traffic and GET /traffic/count report index.complete: false.
		if listIndexComplete(t, server) {
			t.Fatalf("\nwanted:\nindex.complete false while message_index builds\ngot:\ntrue")
		}
		if countIndexComplete(t, server) {
			t.Fatalf("\nwanted:\ncount index.complete false while message_index builds\ngot:\ntrue")
		}

		// Bulk selection on a text query must refuse with 409 selection_incomplete naming message_index.
		bulkBody := fmt.Sprintf(`{"selection":{"query":"\"example\"","as_of":%q},"highlight":2}`, grpcPair)
		bulkResp := requestListener(t, server, http.MethodPost, "/traffic/bulk/highlight", bulkBody)
		if bulkResp.Code != http.StatusConflict {
			t.Fatalf("\nwanted:\n409 Conflict while message_index is incomplete\ngot:\n%d %s", bulkResp.Code, bulkResp.Body.String())
		}
		var refusal struct {
			Error string           `json:"error"`
			Jobs  []domain.JobName `json:"jobs"`
		}
		if err := json.Unmarshal(bulkResp.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("decoding refusal %s: %v", bulkResp.Body.String(), err)
		}
		if refusal.Error != "selection_incomplete" || !slices.Equal(refusal.Jobs, []domain.JobName{domain.JobMessageIndex}) {
			t.Fatalf("\nwanted:\nselection_incomplete [message_index]\ngot:\n%+v", refusal)
		}

		// Release the build and wait for job.complete + traffic.index_complete.
		pacer.release()
		gotEvents := eventsUntil(subscriber, "traffic.index_complete", 30*time.Second)
		wantEvents := []string{
			fmt.Sprintf(`job.complete {"name":"message_index","project":%q}`, path),
			fmt.Sprintf(`traffic.index_complete {"project":%q}`, path),
		}
		if strings.Join(gotEvents, "\n") != strings.Join(wantEvents, "\n") {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", strings.Join(wantEvents, "\n"), strings.Join(gotEvents, "\n"))
		}
		if got := nextIndexEvent(subscriber, 200*time.Millisecond); got != "" {
			t.Fatalf("\nwanted:\nno second traffic.index_complete event\ngot:\n%s", got)
		}

		// Now index.complete is true, GET /jobs shows 7/7, and bulk selection succeeds!
		if !listIndexComplete(t, server) || !countIndexComplete(t, server) {
			t.Fatalf("\nwanted:\nindex.complete true after message_index finishes\ngot:\nfalse")
		}
		jobs := listJob(t, server, domain.JobMessageIndex)
		wantJob := []listedJob{{Name: domain.JobMessageIndex, Complete: true, Done: 7, Total: 7}}
		if fmt.Sprint(jobs) != fmt.Sprint(wantJob) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", wantJob, jobs)
		}
		docsize, keys, pending := messageIndexCount(t, path)
		if docsize != 7 || keys != 7 || pending != 0 {
			t.Fatalf("\nwanted:\ndocsize=7 keys=7 pending=0\ngot:\ndocsize=%d keys=%d pending=%d", docsize, keys, pending)
		}
		bulkResp = requestListener(t, server, http.MethodPost, "/traffic/bulk/highlight", bulkBody)
		if bulkResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK after message_index finishes\ngot:\n%d %s", bulkResp.Code, bulkResp.Body.String())
		}
	})

	t.Run("should skip a corrupt message row during backfill, log it, and still announce completion", func(t *testing.T) {
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "corrupt-msg.marasi"))
		_, _, wsMsgIDs, _ := seedProjectWithUnindexedMessages(t, path, 3, 2)
		broken := wsMsgIDs[1]

		raw, err := sqlx.Connect("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`UPDATE websocket_messages SET metadata = 'not json' WHERE id = ?`, broken); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		raw.Close()

		_, lifecycle, subscriber := newIndexServer(t)
		logs := &lockedBuffer{}
		lifecycle.logger = slog.New(slog.NewTextHandler(logs, nil))

		openProjectPath(t, lifecycle, path)

		want := fmt.Sprintf("traffic.index_complete {\"project\":%q}", path)
		if got := nextIndexEvent(subscriber, 30*time.Second); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%q", want, got)
		}
		docsize, keys, _ := messageIndexCount(t, path)
		if docsize != 4 || keys != 4 {
			t.Fatalf("\nwanted:\n4 healthy messages indexed\ngot:\ndocsize=%d keys=%d", docsize, keys)
		}
		if !strings.Contains(logs.String(), "Skipped a message the message index could not index") || !strings.Contains(logs.String(), "id="+broken.String()) {
			t.Fatalf("\nwanted:\nskip warning for %s\ngot:\n%s", broken, logs.String())
		}
	})

	t.Run("should cancel message_index backfill on project switch and resume on reopen", func(t *testing.T) {
		dir := t.TempDir()
		path := canonicalProjectPath(t, filepath.Join(dir, "messages.marasi"))
		other := canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))
		seedProjectWithUnindexedMessages(t, path, 5, 5)

		server, lifecycle, subscriber := newIndexServer(t)
		pacer := paceIndexBuild(lifecycle, path)
		pacer.batchBytes = 1

		openProjectPath(t, lifecycle, path)
		pacer.waitBatch(t)
		pacer.step <- struct{}{}
		held := pacer.waitBatch(t)

		openProjectPath(t, lifecycle, other)
		select {
		case <-held.ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("project switch did not cancel message_index backfill")
		}
		docsize, _, _ := messageIndexCount(t, path)
		if docsize != 1 {
			t.Fatalf("\nwanted:\n1 message indexed before switch\ngot:\n%d", docsize)
		}

		pacer.release()
		openProjectPath(t, lifecycle, path)
		if !jobCompleted(subscriber, domain.JobMessageIndex, 30*time.Second) {
			t.Fatal("message_index did not complete after reopen")
		}
		if !listIndexComplete(t, server) {
			t.Fatalf("\nwanted:\nindex.complete true after resumed build\ngot:\nfalse")
		}
		docsize, keys, _ := messageIndexCount(t, path)
		if docsize != 10 || keys != 10 {
			t.Fatalf("\nwanted:\nall 10 messages indexed after resume\ngot:\ndocsize=%d keys=%d", docsize, keys)
		}
	})

	t.Run("should rebuild message_index via POST /jobs/message_index/rebuild and clean up deleted pairs via POST /traffic/bulk/delete", func(t *testing.T) {
		path := canonicalProjectPath(t, filepath.Join(t.TempDir(), "rebuild-delete.marasi"))
		wsPair, grpcPair, _, _ := seedProjectWithUnindexedMessages(t, path, 2, 2)

		server, lifecycle, subscriber := newIndexServer(t)
		openProjectPath(t, lifecycle, path)
		if !jobCompleted(subscriber, domain.JobMessageIndex, 30*time.Second) {
			t.Fatal("initial message_index backfill did not complete")
		}

		// Rebuild message_index via HTTP API.
		pacer := paceIndexBuild(lifecycle, path)
		resp := requestListener(t, server, http.MethodPost, "/jobs/message_index/rebuild", "")
		if resp.Code != http.StatusAccepted {
			t.Fatalf("\nwanted:\n202 Accepted\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		pacer.waitBatch(t)
		if listIndexComplete(t, server) {
			t.Fatalf("\nwanted:\nindex.complete false while message_index rebuilds\ngot:\ntrue")
		}
		pacer.release()
		if !jobCompleted(subscriber, domain.JobMessageIndex, 30*time.Second) {
			t.Fatal("rebuilt message_index did not complete")
		}
		if !listIndexComplete(t, server) {
			t.Fatalf("\nwanted:\nindex.complete true after rebuild\ngot:\nfalse")
		}
		docsize, keys, pending := messageIndexCount(t, path)
		if docsize != 4 || keys != 4 || pending != 0 {
			t.Fatalf("\nwanted:\ndocsize=4 keys=4 pending=0\ngot:\ndocsize=%d keys=%d pending=%d", docsize, keys, pending)
		}

		// Delete wsPair via HTTP POST /traffic/bulk/delete and verify its 2 WebSocket messages
		// are removed from message_index and message_index_key while grpcPair's 2 stream messages remain.
		delResp := requestListener(t, server, http.MethodPost, "/traffic/bulk/delete", fmt.Sprintf(`{"selection":{"ids":[%q]}}`, wsPair))
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK deleting wsPair\ngot:\n%d %s", delResp.Code, delResp.Body.String())
		}
		docsize, keys, pending = messageIndexCount(t, path)
		if docsize != 2 || keys != 2 || pending != 0 {
			t.Fatalf("\nwanted:\nonly grpcPair's 2 messages left (docsize=2 keys=2 pending=0)\ngot:\ndocsize=%d keys=%d pending=%d", docsize, keys, pending)
		}
		// Delete grpcPair too and verify 0 rows remain.
		delResp = requestListener(t, server, http.MethodPost, "/traffic/bulk/delete", fmt.Sprintf(`{"selection":{"ids":[%q]}}`, grpcPair))
		if delResp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 OK deleting grpcPair\ngot:\n%d %s", delResp.Code, delResp.Body.String())
		}
		docsize, keys, pending = messageIndexCount(t, path)
		if docsize != 0 || keys != 0 || pending != 0 {
			t.Fatalf("\nwanted:\n0 message index rows after deleting both pairs\ngot:\ndocsize=%d keys=%d pending=%d", docsize, keys, pending)
		}
	})
}
