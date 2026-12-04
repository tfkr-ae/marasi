package db

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

func messageIndexJobState(t *testing.T, repo *Repository) JobState {
	t.Helper()
	jobs, err := repo.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	for _, job := range jobs {
		if job.Name == domain.JobMessageIndex {
			return job
		}
	}
	t.Fatalf("\nwanted:\na %s job\ngot:\n%+v", domain.JobMessageIndex, jobs)
	return JobState{}
}

// insertLegacyWSMessage writes a WebSocket message directly into SQLite
// without queueing it or advancing high_water, simulating an older binary.
func insertLegacyWSMessage(t *testing.T, repo *Repository, connID uuid.UUID, payload string) uuid.UUID {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.writer.Exec(`INSERT INTO websocket_messages
		(id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata)
		VALUES (?, ?, 'client', 1, 1, 0, ?, 0, ?, '{}')`,
		id, connID, []byte(payload), time.Now().UTC())
	if err != nil {
		t.Fatalf("inserting legacy ws message: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	return id
}

// insertLegacyStreamMessage writes a stream message directly into SQLite
// without queueing it or advancing high_water, simulating an older binary.
func insertLegacyStreamMessage(t *testing.T, repo *Repository, pairID uuid.UUID, framing string, payload []byte) uuid.UUID {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.writer.Exec(`INSERT INTO stream_messages
		(id, request_id, direction, framing, flags, payload, compressed, created_at, metadata)
		VALUES (?, ?, 'request', ?, 0, ?, 0, ?, '{}')`,
		id, pairID, framing, payload, time.Now().UTC())
	if err != nil {
		t.Fatalf("inserting legacy stream message: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	return id
}

func TestMessageIndexBuild(t *testing.T) {
	t.Parallel()

	t.Run("should start complete on an empty or pair-only project", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: true}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		// Capturing HTTP pairs without messages keeps message_index complete on reopen.
		insertPairWithHeaders(t, repo, []byte("GET /only-http HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		repo = reopenProject(t, repo)
		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: true}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		indexed, remaining, err := repo.IndexMissingMessages(indexAll)
		if err != nil || indexed != 0 || remaining {
			t.Fatalf("\nwanted:\n0, false, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
	})

	t.Run("should backfill WebSocket and stream messages newest-first in size-capped batches", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, wsPair)
		grpcPair := insertPairWithHeaders(t, repo, []byte("POST /svc/Call HTTP/1.1\r\nHost: a.example\r\nContent-Type: application/grpc\r\n\r\n"), nil, "")

		pad := func(tag string, size int) string {
			return tag + strings.Repeat(".", size-len(tag))
		}
		// Interleave WebSocket and stream messages in chronological order (m1 oldest .. m5 newest).
		// Each payload is ~1000 bytes, so a 2500-byte budget fits 2 per batch.
		m1 := insertLegacyWSMessage(t, repo, connID, pad("msg-m1-", 1000))
		m2 := insertLegacyStreamMessage(t, repo, grpcPair, "grpc", mustEncodeProto(t, `1:LEN {"`+pad("msg-m2-", 1000)+`"}`))
		m3 := insertLegacyWSMessage(t, repo, connID, pad("msg-m3-", 1000))
		m4 := insertLegacyStreamMessage(t, repo, grpcPair, "grpc", mustEncodeProto(t, `1:LEN {"`+pad("msg-m4-", 1000)+`"}`))
		m5 := insertLegacyWSMessage(t, repo, connID, pad("msg-m5-", 1000))

		repo = reopenProject(t, repo)
		if indexComplete(t, repo) {
			t.Fatalf("\nwanted:\nindex incomplete before message backfill\ngot:\ncomplete")
		}
		if got := messageIndexJobState(t, repo); got.Complete || got.Done != 0 {
			t.Fatalf("\nwanted:\nincomplete with done=0\ngot:\n%+v", got)
		}

		// Batch 1: newest two (m5, m4).
		indexed, remaining, err := repo.IndexMissingMessages(2500)
		if err != nil || indexed != 2 || !remaining {
			t.Fatalf("\nwanted:\n2, true, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: false, Done: 2, Total: 5}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		if hits := messageIndexMatches(t, repo, `payload : "msg-m5-"`); !slices.Equal(hits, []uuid.UUID{m5}) {
			t.Fatalf("\nwanted:\nm5 indexed in batch 1\ngot:\n%v", hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "msg-m4-"`); !slices.Equal(hits, []uuid.UUID{m4}) {
			t.Fatalf("\nwanted:\nm4 indexed in batch 1\ngot:\n%v", hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "msg-m3-"`); len(hits) != 0 {
			t.Fatalf("\nwanted:\nm3 not indexed yet\ngot:\n%v", hits)
		}

		// Close and reopen mid-way: progress must be preserved.
		repo = reopenProject(t, repo)
		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: false, Done: 2, Total: 5}); got != want {
			t.Fatalf("\nwanted:\nprogress preserved across reopen %+v\ngot:\n%+v", want, got)
		}

		// Batch 2: m3, m2.
		indexed, remaining, err = repo.IndexMissingMessages(2500)
		if err != nil || indexed != 2 || !remaining {
			t.Fatalf("\nwanted:\n2, true, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: false, Done: 4, Total: 5}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}

		// Batch 3: m1 (last).
		indexed, remaining, err = repo.IndexMissingMessages(2500)
		if err != nil || indexed != 1 || remaining {
			t.Fatalf("\nwanted:\n1, false, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: true, Done: 5, Total: 5}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		if !indexComplete(t, repo) {
			t.Fatalf("\nwanted:\nindexComplete true once message_index finishes\ngot:\nfalse")
		}
		if hits := messageIndexMatches(t, repo, `payload : "msg-m1-"`); !slices.Equal(hits, []uuid.UUID{m1}) {
			t.Fatalf("\nwanted:\nm1 indexed [%s]\ngot:\n%v", m1, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "msg-m2-"`); !slices.Equal(hits, []uuid.UUID{m2}) {
			t.Fatalf("\nwanted:\nm2 indexed [%s]\ngot:\n%v", m2, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "msg-m3-"`); !slices.Equal(hits, []uuid.UUID{m3}) {
			t.Fatalf("\nwanted:\nm3 indexed [%s]\ngot:\n%v", m3, hits)
		}
	})

	t.Run("should index a message larger than maxBytes in a batch of its own", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, wsPair)

		small1 := insertLegacyWSMessage(t, repo, connID, "small1-"+strings.Repeat("x", 1000))
		large := insertLegacyWSMessage(t, repo, connID, "large-"+strings.Repeat("y", 10000))
		small2 := insertLegacyWSMessage(t, repo, connID, "small2-"+strings.Repeat("z", 1000))

		repo = reopenProject(t, repo)
		for _, wantID := range []uuid.UUID{small2, large, small1} {
			indexed, _, err := repo.IndexMissingMessages(2500)
			if err != nil || indexed != 1 {
				t.Fatalf("\nwanted:\n1 message indexed in batch for %s\ngot:\n%d, %v", wantID, indexed, err)
			}
		}
		if !messageIndexJobState(t, repo).Complete {
			t.Fatalf("\nwanted:\ncomplete\ngot:\nincomplete")
		}
	})

	t.Run("should retry a corrupt message 3 times then skip it without stalling", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, wsPair)

		good1 := insertLegacyWSMessage(t, repo, connID, "good-message-one")
		broken := insertLegacyWSMessage(t, repo, connID, "broken-message")
		good2 := insertLegacyWSMessage(t, repo, connID, "good-message-two")
		if _, err := repo.writer.Exec(`UPDATE websocket_messages SET metadata = 'not json' WHERE id = ?`, broken); err != nil {
			t.Fatal(err)
		}

		repo = reopenProject(t, repo)
		for attempt := 1; attempt < indexPairAttempts; attempt++ {
			_, _, err := repo.IndexMissingMessages(indexAll)
			var skipped *SkippedMessageError
			if err == nil || errors.As(err, &skipped) {
				t.Fatalf("\nwanted:\nattempt %d to fail without skipping\ngot:\n%v", attempt, err)
			}
		}
		_, _, err := repo.IndexMissingMessages(indexAll)
		var skipped *SkippedMessageError
		if !errors.As(err, &skipped) || skipped.ID != broken || skipped.Kind != string(messageKindWebSocket) {
			t.Fatalf("\nwanted:\nthird attempt to return SkippedMessageError for %s\ngot:\n%v", broken, err)
		}

		indexed, remaining, err := repo.IndexMissingMessages(indexAll)
		if err != nil || indexed != 2 || remaining {
			t.Fatalf("\nwanted:\n2, false, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if !messageIndexJobState(t, repo).Complete {
			t.Fatalf("\nwanted:\ncomplete once only skipped message remains\ngot:\nincomplete")
		}
		if hits := messageIndexMatches(t, repo, `payload : "good-message-"`); len(hits) != 2 || !slices.Contains(hits, good1) || !slices.Contains(hits, good2) {
			t.Fatalf("\nwanted:\nboth healthy messages indexed\ngot:\n%v", hits)
		}
	})

	t.Run("should not skip messages while the database itself is locked", func(t *testing.T) {
		path := t.TempDir() + "/project.marasi"
		repo := openTestProjectFile(t, path)
		wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, wsPair)
		m1 := insertLegacyWSMessage(t, repo, connID, "lock-retry-one")
		repo = reopenProject(t, repo)
		if _, err := repo.writer.Exec(`PRAGMA busy_timeout = 100`); err != nil {
			t.Fatal(err)
		}

		holder, err := sqlx.Connect("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Close()
		lock, err := holder.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lock.Exec(`UPDATE background_job SET version = version`); err != nil {
			t.Fatal(err)
		}
		for attempt := 1; attempt <= 5; attempt++ {
			_, _, err := repo.IndexMissingMessages(indexAll)
			var skipped *SkippedMessageError
			if err == nil || errors.As(err, &skipped) {
				t.Fatalf("\nwanted:\nattempt %d to fail without skipping\ngot:\n%v", attempt, err)
			}
		}
		if err := lock.Rollback(); err != nil {
			t.Fatal(err)
		}

		indexed, remaining, err := repo.IndexMissingMessages(indexAll)
		if err != nil || indexed != 1 || remaining {
			t.Fatalf("\nwanted:\n1, false, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if hits := messageIndexMatches(t, repo, `payload : "lock-retry-one"`); !slices.Equal(hits, []uuid.UUID{m1}) {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", m1, hits)
		}
	})

	t.Run("should reopen when an older binary adds a message on an existing pair", func(t *testing.T) {
		path := t.TempDir() + "/project.marasi"
		repo := openTestProjectFile(t, path)
		wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, wsPair)
		firstID, _ := uuid.NewV7()
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: firstID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1,
			Payload: []byte("initial-ws-msg"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}
		repo.Close()

		// Simulate an older binary writing a second message to the SAME existing pair/connection.
		older := openTestProjectFile(t, path)
		secondID := insertLegacyWSMessage(t, older, connID, "later-older-binary-msg")
		older.Close()

		reopened := openTestProjectFile(t, path)
		defer reopened.Close()
		if got := messageIndexJobState(t, reopened); got.Complete || got.Done != 0 || got.Total != 1 {
			t.Fatalf("\nwanted:\nreopened with done=0 total=1\ngot:\n%+v", got)
		}
		if indexComplete(t, reopened) {
			t.Fatalf("\nwanted:\nindexComplete false\ngot:\ntrue")
		}

		indexed, remaining, err := reopened.IndexMissingMessages(indexAll)
		if err != nil || indexed != 1 || remaining {
			t.Fatalf("\nwanted:\n1, false, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if hits := messageIndexMatches(t, reopened, `payload : "later-older-binary-msg"`); !slices.Equal(hits, []uuid.UUID{secondID}) {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", secondID, hits)
		}
	})

	t.Run("should rebuild message_index from scratch by re-keying and re-indexing all messages", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()
		wsPair := insertPairWithHeaders(t, repo, []byte("GET /ws HTTP/1.1\r\nHost: a.example\r\n\r\n"), nil, "")
		connID := insertWSConn(t, repo, wsPair)
		wsID, _ := uuid.NewV7()
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: wsID, ConnectionID: connID, Direction: "client", Opcode: 1, FrameCount: 1,
			Payload: []byte("rebuild-ws-needle"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}
		streamID, _ := uuid.NewV7()
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID: streamID, PairID: wsPair, Direction: domain.StreamDirectionResponse, Framing: "sse",
			Payload: []byte("data: rebuild-stream-needle\n\n"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.flushMessageIndexQueue(); err != nil {
			t.Fatal(err)
		}
		var maxKeyBefore int64
		if err := repo.reader.Get(&maxKeyBefore, `SELECT max(id) FROM message_index_key`); err != nil {
			t.Fatal(err)
		}

		if err := repo.RebuildJob(domain.JobMessageIndex); err != nil {
			t.Fatalf("RebuildJob: %v", err)
		}
		if got := messageIndexJobState(t, repo); got.Complete || got.Done != 0 {
			t.Fatalf("\nwanted:\nincomplete with done=0\ngot:\n%+v", got)
		}
		if indexComplete(t, repo) {
			t.Fatalf("\nwanted:\nindexComplete false during rebuild\ngot:\ntrue")
		}
		var keyCount int
		if err := repo.reader.Get(&keyCount, `SELECT count(*) FROM message_index_key`); err != nil || keyCount != 0 {
			t.Fatalf("\nwanted:\n0 keys after rebuild discard\ngot:\n%d, %v", keyCount, err)
		}
		if hits := messageIndexMatches(t, repo, `payload : "rebuild-ws-needle"`); len(hits) != 0 {
			t.Fatalf("\nwanted:\nno hits before rebuild runs\ngot:\n%v", hits)
		}

		// Bulk text selection must refuse while message_index is incomplete!
		sel := domain.Selection{Query: &domain.SelectionQuery{Text: `"rebuild"`, AsOf: wsPair}}
		_, err := repo.SetHighlight(sel, 1)
		var incomplete *domain.SelectionIncompleteError
		if !errors.As(err, &incomplete) || !slices.Equal(incomplete.Jobs, []domain.JobName{domain.JobMessageIndex}) {
			t.Fatalf("\nwanted:\nSelectionIncompleteError([message_index])\ngot:\n%v", err)
		}

		indexed, remaining, err := repo.IndexMissingMessages(indexAll)
		if err != nil || indexed != 2 || remaining {
			t.Fatalf("\nwanted:\n2, false, nil\ngot:\n%d, %v, %v", indexed, remaining, err)
		}
		if got, want := messageIndexJobState(t, repo), (JobState{Name: domain.JobMessageIndex, Complete: true, Done: 2, Total: 2}); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		var minKeyAfter int64
		if err := repo.reader.Get(&minKeyAfter, `SELECT min(id) FROM message_index_key`); err != nil {
			t.Fatal(err)
		}
		if minKeyAfter <= maxKeyBefore {
			t.Fatalf("\nwanted:\nre-keyed message_index_key ids > %d\ngot:\n%d", maxKeyBefore, minKeyAfter)
		}
		if hits := messageIndexMatches(t, repo, `payload : "rebuild-ws-needle"`); !slices.Equal(hits, []uuid.UUID{wsID}) {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", wsID, hits)
		}
		if hits := messageIndexMatches(t, repo, `payload : "rebuild-stream-needle"`); !slices.Equal(hits, []uuid.UUID{streamID}) {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%v", streamID, hits)
		}
	})
}
