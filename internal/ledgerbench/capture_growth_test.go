package ledgerbench_test

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/ledgerbench/fixture"
)

// TestCaptureCostDoesNotGrowWithProjectSize captures into a new project the
// way the proxy does, InsertRequest then InsertResponse with 50 pairs in
// flight, and checks that the last pairs cost about what the first did.
// Case 22 cannot see this: it captures a few pairs into a project that is
// already full size. A new project that slows down as it fills ran at 80
// pairs/s at the start and 2 to 4 pairs/s by 20k pairs.
//
// It takes seconds, and minutes under the race detector, which also distorts
// what it times, so it skips there. db's
// TestRepository_SearchIndexMergesReadByRowid checks the cause cheaply.
func TestCaptureCostDoesNotGrowWithProjectSize(t *testing.T) {
	if testing.Short() {
		t.Skip("captures 1500 pairs")
	}
	if raceEnabled {
		t.Skip("times capture, which the race detector slows about 30 times")
	}
	const (
		pairs    = 1500
		window   = 300
		inFlight = 50
	)
	conn, err := db.New(filepath.Join(t.TempDir(), "capture.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	repo := db.NewProxyRepo(conn)
	t.Cleanup(func() { repo.Close() })

	captured := fixture.NewPairs(1, pairs, fixture.End, 16<<10)
	var waiting []int
	respond := func() {
		i := waiting[0]
		waiting = waiting[1:]
		if r := captured[i].Response; r != nil {
			if err := repo.InsertResponse(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Capture leaves its pairs queued for the search index (docs/adr/2026-10-09-traffic-index-builds-in-the-background.md). A text
	// search indexes everything queued first, so each window ends with one
	// and pays for indexing its own pairs.
	indexed := func() {
		if _, err := repo.ListTraffic(domain.TrafficQuery{Text: `"no-such-text"`, Limit: 1}); err != nil {
			t.Fatal(err)
		}
	}
	// The first window starts after a warm-up window: indexing into an
	// empty index merges nothing, so the very first pairs cost about half
	// of what every later window does, at any project size.
	var first, last time.Duration
	var started time.Time
	for i, pair := range captured {
		if err := repo.InsertRequest(pair.Request); err != nil {
			t.Fatal(err)
		}
		waiting = append(waiting, i)
		if len(waiting) >= inFlight {
			respond()
		}
		switch i + 1 {
		case window:
			indexed()
			started = time.Now()
		case 2 * window:
			indexed()
			first = time.Since(started)
		case pairs - window:
			indexed()
			started = time.Now()
		}
	}
	indexed()
	last = time.Since(started)
	for len(waiting) > 0 {
		respond()
	}

	t.Logf("first %d pairs: %s, last %d pairs: %s", window, first, window, last)
	if last > 2*first {
		t.Errorf("the last %d pairs took %s, more than twice the first %d (%s): capture cost grows with project size", window, last, window, first)
	}
}

// TestMessageCaptureCostDoesNotGrowWithMessageCount captures WebSocket and
// stream messages into a new project, flushing message_index_pending at each
// window boundary, and checks that the last window costs about what the first
// window did.
func TestMessageCaptureCostDoesNotGrowWithMessageCount(t *testing.T) {
	if testing.Short() {
		t.Skip("captures 3000 messages")
	}
	if raceEnabled {
		t.Skip("times capture, which the race detector slows about 30 times")
	}
	const (
		total  = 3000
		window = 500
	)
	conn, err := db.New(filepath.Join(t.TempDir(), "capture-msgs.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	repo := db.NewProxyRepo(conn)
	t.Cleanup(func() { repo.Close() })

	now := time.Now().UTC()
	wsPairID := uuid.Must(uuid.NewV7())
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID: wsPairID, Scheme: "wss", Method: "GET", Host: "capture.test", Path: "/ws",
		Raw: []byte("GET /ws HTTP/1.1\r\nHost: capture.test\r\nUpgrade: websocket\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID: wsPairID, Status: "101 Switching Protocols", StatusCode: 101, ContentType: "application/octet-stream",
		Raw: []byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"), Metadata: map[string]any{}, RespondedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	wsConnID := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: wsConnID, RequestID: wsPairID, State: "open", Transport: "wss",
		Host: "capture.test", Path: "/ws", StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	streamPairID := uuid.Must(uuid.NewV7())
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID: streamPairID, Scheme: "https", Method: "POST", Host: "capture.test", Path: "/events",
		Raw: []byte("POST /events HTTP/1.1\r\nHost: capture.test\r\nContent-Type: text/event-stream\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID: streamPairID, Status: "200 OK", StatusCode: 200, ContentType: "text/event-stream",
		Raw: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n"), Metadata: map[string]any{}, RespondedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	flushed := func() {
		if _, err := repo.QueryMessages(wsConnID, domain.WebSocketMessageQuery{Text: `"no-such-message"`, Limit: 1}); err != nil {
			t.Fatal(err)
		}
	}

	var first, last time.Duration
	var started time.Time
	for i := range total {
		if i%2 == 0 {
			if err := repo.InsertMessage(&domain.WebSocketMessage{
				ID: uuid.Must(uuid.NewV7()), ConnectionID: wsConnID, RequestID: wsPairID,
				Direction: "server", Opcode: 1, FrameCount: 1,
				Payload:   fmt.Appendf(nil, `{"type":"event","seq":%d,"body":"websocket message payload %d"}`, i, i),
				CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := repo.InsertStreamMessage(&domain.StreamMessage{
				ID: uuid.Must(uuid.NewV7()), PairID: streamPairID,
				Direction: domain.StreamDirectionResponse, Framing: "sse",
				Payload:   fmt.Appendf(nil, "event: update\ndata: {\"seq\":%d,\"body\":\"stream message payload %d\"}\n\n", i, i),
				CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
			}); err != nil {
				t.Fatal(err)
			}
		}
		switch i + 1 {
		case window:
			flushed()
			started = time.Now()
		case 2 * window:
			flushed()
			first = time.Since(started)
		case total - window:
			flushed()
			started = time.Now()
		}
	}
	flushed()
	last = time.Since(started)

	t.Logf("first %d messages: %s, last %d messages: %s", window, first, window, last)
	if last > 2*first {
		t.Errorf("the last %d messages took %s, more than twice the first %d (%s): message capture cost grows with index size", window, last, window, first)
	}
}
