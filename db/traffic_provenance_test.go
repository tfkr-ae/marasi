package db

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestTrafficProvenance_WalkPlanAndPaginationEquivalence(t *testing.T) {
	repo, teardown := setupTestDB(t)
	defer teardown()

	insertPair := func(host, path, reqBody, respBody, note string, meta map[string]any) uuid.UUID {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		if meta == nil {
			meta = map[string]any{}
		}
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          id,
			Scheme:      "https",
			Method:      "POST",
			Host:        host,
			Path:        path,
			Raw:         []byte(fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\n\r\n%s", path, host, reqBody)),
			Metadata:    meta,
			RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          id,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "text/plain",
			Length:      fmt.Sprintf("%d", len(respBody)),
			Raw:         []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n%s", respBody)),
			Metadata:    map[string]any{},
			RespondedAt: now.Add(time.Millisecond),
		}); err != nil {
			t.Fatalf("InsertResponse: %v", err)
		}
		if note != "" {
			if err := repo.UpdateNote(id, note); err != nil {
				t.Fatalf("UpdateNote: %v", err)
			}
		}
		return id
	}

	// Seed an older WebSocket upgrade pair whose message arrives AFTER several
	// newer pairs, exercising walk-plan windowing and backward pagination.
	wsPair := insertPair("ws.example.com", "/chat", "", "", "", nil)
	connID := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connID, RequestID: wsPair, State: "open", Transport: "wss",
		Host: "ws.example.com", Path: "/chat", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection: %v", err)
	}

	p1 := insertPair("a.example.com", "/1", "shared_needle", "", "", nil)
	p2 := insertPair("b.example.com", "/2", "", "shared_needle", "note shared_needle", nil)
	p3 := insertPair("c.example.com", "/3", "", "", "", map[string]any{"k": "shared_needle"})
	p4 := insertPair("d.example.com", "/4", "", "other", "past_ws_cap", nil)

	// WebSocket message on wsPair carrying shared_needle + a >256 KB message on
	// p4 whose payload has past_ws_cap ONLY past 256 KB.
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID:           uuid.Must(uuid.NewV7()),
		ConnectionID: connID,
		Direction:    "client",
		Opcode:       1,
		FrameCount:   1,
		Payload:      []byte("late arrival shared_needle"),
		CreatedAt:    time.Now().UTC(),
		Metadata:     map[string]any{},
	}); err != nil {
		t.Fatalf("InsertMessage wsPair: %v", err)
	}

	connCap := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: connCap, RequestID: p4, State: "open", Transport: "wss",
		Host: "d.example.com", Path: "/4", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection p4: %v", err)
	}
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID:           uuid.Must(uuid.NewV7()),
		ConnectionID: connCap,
		Direction:    "server",
		Opcode:       1,
		FrameCount:   1,
		Payload:      []byte(strings.Repeat("z", 260<<10) + " past_ws_cap"),
		CreatedAt:    time.Now().UTC(),
		Metadata:     map[string]any{},
	}); err != nil {
		t.Fatalf("InsertMessage p4: %v", err)
	}

	want := map[uuid.UUID][]string{
		wsPair: {"websocket_message"},
		p1:     {"request_body"},
		p2:     {"note", "response_body"},
		p3:     {"metadata"},
	}

	t.Run("should produce identical matched_in under walk plan and index plan", func(t *testing.T) {
		for _, plan := range []textPlan{textPlanIndex, textPlanWalk} {
			repo.textPlan = plan
			repo.walkCap = 2
			page, err := repo.ListTraffic(domain.TrafficQuery{Text: `"shared_needle"`, Limit: 10})
			if err != nil {
				t.Fatalf("plan %v: ListTraffic error = %v", plan, err)
			}
			got := map[uuid.UUID][]string{}
			for _, item := range page.Items {
				got[item.ID] = item.MatchedIn
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("plan %v:\nwanted: %v\ngot:    %v", plan, want, got)
			}
		}
		repo.textPlan = textPlanAuto
		repo.walkCap = 0
	})

	t.Run("should preserve matched_in alignment across forward and backward pagination", func(t *testing.T) {
		first, err := repo.ListTraffic(domain.TrafficQuery{Text: `"shared_needle"`, Limit: 2})
		if err != nil {
			t.Fatalf("first page: %v", err)
		}
		if len(first.Items) != 2 || first.NextCursor == nil {
			t.Fatalf("expected 2 items and next_cursor, got %d items, next=%v", len(first.Items), first.NextCursor)
		}
		second, err := repo.ListTraffic(domain.TrafficQuery{Text: `"shared_needle"`, Limit: 2, Cursor: *first.NextCursor, AsOf: first.AsOf})
		if err != nil {
			t.Fatalf("second page: %v", err)
		}
		if len(second.Items) != 2 || second.PrevCursor == nil {
			t.Fatalf("expected 2 items and prev_cursor, got %d items, prev=%v", len(second.Items), second.PrevCursor)
		}
		back, err := repo.ListTraffic(domain.TrafficQuery{
			Text:      `"shared_needle"`,
			Limit:     2,
			Cursor:    *second.PrevCursor,
			Direction: domain.Backward,
			AsOf:      first.AsOf,
		})
		if err != nil {
			t.Fatalf("backward page: %v", err)
		}
		if len(back.Items) != 2 {
			t.Fatalf("expected 2 items on backward page, got %d", len(back.Items))
		}
		for i, item := range back.Items {
			if item.ID != first.Items[i].ID || !reflect.DeepEqual(item.MatchedIn, want[item.ID]) {
				t.Errorf("backward item %d: got id=%s matched_in=%v, want id=%s matched_in=%v",
					i, item.ID, item.MatchedIn, first.Items[i].ID, want[first.Items[i].ID])
			}
		}
	})

	t.Run("should respect 256 KB message payload cap in matched_in", func(t *testing.T) {
		page, err := repo.ListTraffic(domain.TrafficQuery{Text: `"past_ws_cap"`, Limit: 10})
		if err != nil {
			t.Fatalf("ListTraffic: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].ID != p4 {
			t.Fatalf("expected only p4, got %d items", len(page.Items))
		}
		if !reflect.DeepEqual(page.Items[0].MatchedIn, []string{"note"}) {
			t.Errorf("p4 matched_in = %v, want [note] (term in WS message is past 256 KB cap)", page.Items[0].MatchedIn)
		}
	})

	t.Run("should take zero-cost fast paths for structured-only, negated, and top-level AND queries", func(t *testing.T) {
		for _, q := range []string{"", `host = "a.example.com" AND status_code >= 200`, `NOT "shared_needle"`, `NOT finding:"x"`} {
			m, err := newTrafficMatch(q, nil)
			if err != nil {
				t.Fatalf("newTrafficMatch(%q): %v", q, err)
			}
			if m.provenance.hasAny() {
				t.Errorf("query %q: expected provenance.hasAny() == false", q)
			}
		}
		for _, q := range []string{
			`note:"todo"`,
			`finding.severity = "high" AND finding.cvss_score >= 7.0`,
			`response_body:"abc" AND note:"def"`,
			`note:"todo" AND (note:"urgent" OR host = "a.example.com")`,
		} {
			m, err := newTrafficMatch(q, nil)
			if err != nil {
				t.Fatalf("newTrafficMatch(%q): %v", q, err)
			}
			if !m.provenance.hasAny() {
				t.Errorf("query %q: expected provenance.hasAny() == true", q)
			}
			if m.provenance.needsDynamicEval() {
				t.Errorf("query %q: expected single/guaranteed fast path (needsDynamicEval() == false)", q)
			}
		}
		for _, q := range []string{
			`"shared_needle"`,
			`host = "a.example.com" OR note:"todo"`,
			`note:"todo" OR finding:"xss"`,
		} {
			m, err := newTrafficMatch(q, nil)
			if err != nil {
				t.Fatalf("newTrafficMatch(%q): %v", q, err)
			}
			if !m.provenance.needsDynamicEval() {
				t.Errorf("query %q: expected dynamic evaluation (needsDynamicEval() == true)", q)
			}
		}
	})
}
