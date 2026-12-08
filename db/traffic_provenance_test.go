package db

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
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
			m, err := newTrafficMatch(noScope, q, nil)
			if err != nil {
				t.Fatalf("newTrafficMatch(noScope, %q): %v", q, err)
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
			m, err := newTrafficMatch(noScope, q, nil)
			if err != nil {
				t.Fatalf("newTrafficMatch(noScope, %q): %v", q, err)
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
			m, err := newTrafficMatch(noScope, q, nil)
			if err != nil {
				t.Fatalf("newTrafficMatch(noScope, %q): %v", q, err)
			}
			if !m.provenance.needsDynamicEval() {
				t.Errorf("query %q: expected dynamic evaluation (needsDynamicEval() == true)", q)
			}
		}
	})
}

func TestTrafficProvenance_BatchedMessageRangeScanPath(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()

	// Create more than provenancePerPairLimit WebSocket pairs on one page so
	// evalKindMessageContentProbes exercises the batched range-scan path for
	// simple phrases, repeated trigrams, and regexes without per-message probes.
	const total = provenancePerPairLimit + 4
	wantSimple := map[uuid.UUID]bool{}
	wantRepeat := map[uuid.UUID]bool{}
	wantRegex := map[uuid.UUID]bool{}
	for i := range total {
		time.Sleep(time.Millisecond)
		pairID := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: pairID, Scheme: "https", Method: "GET", Host: "ws-batch.test", Path: fmt.Sprintf("/ws/%d", i),
			Raw: []byte("GET /ws HTTP/1.1\r\nHost: ws-batch.test\r\nUpgrade: websocket\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest %d: %v", i, err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: pairID, Status: "101 Switching Protocols", StatusCode: 101, ContentType: "application/octet-stream",
			Raw: []byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"), Metadata: map[string]any{}, RespondedAt: now,
		}); err != nil {
			t.Fatalf("InsertResponse %d: %v", i, err)
		}
		connID := uuid.Must(uuid.NewV7())
		if err := repo.InsertConnection(&domain.WebSocketConnection{
			ID: connID, RequestID: pairID, State: "open", Transport: "wss",
			Host: "ws-batch.test", Path: fmt.Sprintf("/ws/%d", i), StartedAt: now,
		}); err != nil {
			t.Fatalf("InsertConnection %d: %v", i, err)
		}
		payload := fmt.Sprintf("ordinary message %d", i)
		if i%2 == 0 {
			payload += " batchhit"
			wantSimple[pairID] = true
		}
		if i%3 == 0 {
			payload += " zzzzzz"
			wantRepeat[pairID] = true
		}
		if i%4 == 0 {
			payload += " regtok_9988"
			wantRegex[pairID] = true
		}
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: uuid.Must(uuid.NewV7()), ConnectionID: connID, Direction: "server",
			Opcode: 1, FrameCount: 1, Payload: []byte(payload), CreatedAt: now, Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("InsertMessage %d: %v", i, err)
		}
	}

	check := func(query string, want map[uuid.UUID]bool) {
		t.Helper()
		page, err := repo.ListTraffic(domain.TrafficQuery{Text: query, Limit: 50})
		if err != nil {
			t.Fatalf("ListTraffic(%q): %v", query, err)
		}
		if len(page.Items) != total {
			t.Fatalf("ListTraffic(%q): got %d items, want %d", query, len(page.Items), total)
		}
		for _, item := range page.Items {
			hasWS := false
			for _, src := range item.MatchedIn {
				if src == "websocket_message" {
					hasWS = true
				}
			}
			if hasWS != want[item.ID] {
				t.Errorf("query %q pair %s: matched_in=%v (hasWS=%v), want %v", query, item.ID, item.MatchedIn, hasWS, want[item.ID])
			}
		}
	}

	check(`host = "ws-batch.test" OR websocket_message:"batchhit"`, wantSimple)
	check(`host = "ws-batch.test" OR websocket_message:"zzzzzz"`, wantRepeat)
	check(`host = "ws-batch.test" OR regex(websocket_message, "regtok_\\d{4}")`, wantRegex)
}

func TestTrafficProvenance_FTSColumnFastPathMatchesGoFallback(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()

	insert := func(host, reqHead, reqBody, respHead, respBody, note string, meta map[string]any) uuid.UUID {
		t.Helper()
		time.Sleep(time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		if meta == nil {
			meta = map[string]any{}
		}
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "POST", Host: host, Path: "/",
			Raw:      []byte(fmt.Sprintf("POST / HTTP/1.1\r\nHost: %s\r\n%s\r\n%s", host, reqHead, reqBody)),
			Metadata: meta, RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200, ContentType: "text/plain",
			Length:   fmt.Sprint(len(respBody)),
			Raw:      []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n%s\r\n%s", respHead, respBody)),
			Metadata: map[string]any{}, RespondedAt: now,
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

	pReqHead := insert("a.test", "X-Tag: prismtoken\r\n", "", "", "ordinary", "", nil)
	pReqBody := insert("b.test", "", "payload prismtoken", "", "ordinary", "", nil)
	pRespHead := insert("c.test", "", "", "X-Ref: prismtoken\r\n", "ordinary", "", nil)
	pRespBody := insert("d.test", "", "", "", "body prismtoken", "", nil)
	pMeta := insert("e.test", "", "", "", "ordinary", "", map[string]any{"tag": "prismtoken"})
	pNote := insert("f.test", "", "", "", "ordinary", "note prismtoken", nil)
	pMulti := insert("g.test", "X-Tag: prismtoken\r\n", "", "", "body prismtoken", "note prismtoken", map[string]any{"k": "prismtoken"})

	// Flush pending indexes so traffic_index and traffic_annotation_index are complete.
	if err := repo.flushIndexQueue(); err != nil {
		t.Fatalf("flushIndexQueue: %v", err)
	}

	want := map[uuid.UUID][]string{
		pReqHead:  {"request_head"},
		pReqBody:  {"request_body"},
		pRespHead: {"response_head"},
		pRespBody: {"response_body"},
		pMeta:     {"metadata"},
		pNote:     {"note"},
		pMulti:    {"metadata", "note", "request_head", "response_body"},
	}

	// Compare complete (FTS5 column-direct fast path) vs incomplete (Go fallback).
	for _, complete := range []map[domain.JobName]bool{
		{domain.JobTrafficIndex: true, domain.JobAnnotationIndex: true},
		{domain.JobTrafficIndex: false, domain.JobAnnotationIndex: false},
	} {
		match, err := newTrafficMatch(noScope, `"prismtoken"`, nil)
		if err != nil {
			t.Fatalf("newTrafficMatch: %v", err)
		}
		rows := []provenancePageRow{
			{id: pReqHead}, {id: pReqBody}, {id: pRespHead}, {id: pRespBody},
			{id: pMeta, metadata: map[string]any{"tag": "prismtoken"}},
			{id: pNote},
			{id: pMulti, metadata: map[string]any{"k": "prismtoken"}},
		}
		var got map[uuid.UUID][]string
		if err := repo.inReadTx(func(tx *sqlx.Tx) error {
			var err error
			got, err = computeMatchedIn(t.Context(), tx, match.provenance, rows, complete)
			return err
		}); err != nil {
			t.Fatalf("computeMatchedIn(complete=%v): %v", complete, err)
		}
		for id, wantSrc := range want {
			if !reflect.DeepEqual(got[id], wantSrc) {
				t.Errorf("complete=%v pair %s: got %v, want %v", complete, id, got[id], wantSrc)
			}
		}
	}
}

func TestTrafficProvenance_BooleanBranchesAndDoubleNegation(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()

	insert := func(host string, statusCode int, respBody, note string) uuid.UUID {
		t.Helper()
		time.Sleep(time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: host, Path: "/",
			Raw:      []byte(fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s\r\n\r\n", host)),
			Metadata: map[string]any{}, RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: fmt.Sprintf("%d Status", statusCode), StatusCode: statusCode, ContentType: "text/plain",
			Length:   fmt.Sprint(len(respBody)),
			Raw:      []byte(fmt.Sprintf("HTTP/1.1 %d Status\r\nContent-Type: text/plain\r\n\r\n%s", statusCode, respBody)),
			Metadata: map[string]any{}, RespondedAt: now,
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

	linkFinding := func(pairID uuid.UUID, title string) {
		t.Helper()
		fID := uuid.Must(uuid.NewV7())
		if err := repo.SaveFinding(&domain.Finding{
			ID: fID, Title: title, Severity: "high", WriteUp: "details " + title,
		}); err != nil {
			t.Fatalf("SaveFinding: %v", err)
		}
		if err := repo.LinkRequestToFinding(fID, pairID); err != nil {
			t.Fatalf("LinkRequestToFinding: %v", err)
		}
	}

	// pMineAlphaGamma: host=mine.com, status=200, body=alpha, note=gamma, finding=idor-secret
	pMineAlphaGamma := insert("mine.com", 200, "alpha payload", "gamma note")
	linkFinding(pMineAlphaGamma, "idor-secret")

	// pOtherAlpha: host=other.com, status=404, body=alpha, note=""
	pOtherAlpha := insert("other.com", 404, "alpha payload", "")

	// pOtherAlphaGamma: host=other.com, status=200, body=alpha, note=gamma, finding=idor-secret
	pOtherAlphaGamma := insert("other.com", 200, "alpha payload", "gamma note")
	linkFinding(pOtherAlphaGamma, "idor-secret")

	// pOtherZzzGamma: host=other.com, status=200, body=zzz, note=gamma
	pOtherZzzGamma := insert("other.com", 200, "zzz payload", "gamma note")

	// pOther404FindingGamma: host=other.com, status=404, body=zzz, note=gamma, finding=idor-secret
	pOther404FindingGamma := insert("other.com", 404, "zzz payload", "gamma note")
	linkFinding(pOther404FindingGamma, "idor-secret")

	// pBetaOnly: host=other.com, status=200, body=zzz, note=beta
	pBetaOnly := insert("other.com", 200, "zzz payload", "beta note")

	// pOther404BetaFinding: host=other.com, status=404, body=zzz, note=beta, finding=idor-secret
	pOther404BetaFinding := insert("other.com", 404, "zzz payload", "beta note")
	linkFinding(pOther404BetaFinding, "idor-secret")

	check := func(t *testing.T, query string, want map[uuid.UUID][]string) {
		t.Helper()
		page, err := repo.ListTraffic(domain.TrafficQuery{Text: query, Limit: 50})
		if err != nil {
			t.Fatalf("ListTraffic(%q): %v", query, err)
		}
		got := make(map[uuid.UUID][]string, len(page.Items))
		for _, item := range page.Items {
			got[item.ID] = item.MatchedIn
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("query %q\nwanted:\n%v\ngot:\n%v", query, want, got)
		}
	}

	t.Run("should emit matched_in for double negation", func(t *testing.T) {
		check(t, `NOT (NOT response_body:"alpha")`, map[uuid.UUID][]string{
			pMineAlphaGamma:  {"response_body"},
			pOtherAlpha:      {"response_body"},
			pOtherAlphaGamma: {"response_body"},
		})
	})

	t.Run("should not leak response_body when only note branch matches in OR of AND", func(t *testing.T) {
		check(t, `(host = "other.com" AND response_body:"alpha") OR note:"gamma"`, map[uuid.UUID][]string{
			pMineAlphaGamma:       {"note"},
			pOtherAlpha:           {"response_body"},
			pOtherAlphaGamma:      {"note", "response_body"},
			pOtherZzzGamma:        {"note"},
			pOther404FindingGamma: {"note"},
		})
	})

	t.Run("should isolate matched_in across nested structured-and-content OR branches", func(t *testing.T) {
		check(t, `(host = "other.com" AND finding:"idor-secret") OR (status_code = 200 AND note:"gamma")`, map[uuid.UUID][]string{
			pMineAlphaGamma:       {"note"},
			pOtherAlphaGamma:      {"finding", "note"},
			pOtherZzzGamma:        {"note"},
			pOther404FindingGamma: {"finding"},
			pOther404BetaFinding:  {"finding"},
		})
	})

	t.Run("should not leak partial match from content-only AND branch inside OR", func(t *testing.T) {
		check(t, `(response_body:"alpha" AND note:"beta") OR finding:"idor-secret"`, map[uuid.UUID][]string{
			pMineAlphaGamma:       {"finding"},
			pOtherAlphaGamma:      {"finding"},
			pOther404FindingGamma: {"finding"},
			pOther404BetaFinding:  {"finding"},
		})
	})

	t.Run("should handle mixed structured-and-content OR nested inside AND inside OR", func(t *testing.T) {
		check(t, `(host = "other.com" AND (status_code = 200 OR response_body:"alpha") AND note:"beta") OR finding:"idor-secret"`, map[uuid.UUID][]string{
			pMineAlphaGamma:       {"finding"},
			pOtherAlphaGamma:      {"finding"},
			pOther404FindingGamma: {"finding"},
			pBetaOnly:             {"note"},
			pOther404BetaFinding:  {"finding"},
		})
	})

	t.Run("should handle De Morgan NOT of OR inside OR", func(t *testing.T) {
		check(t, `NOT (host = "mine.com" OR NOT response_body:"alpha") OR note:"gamma"`, map[uuid.UUID][]string{
			pMineAlphaGamma:       {"note"},
			pOtherAlpha:           {"response_body"},
			pOtherAlphaGamma:      {"note", "response_body"},
			pOtherZzzGamma:        {"note"},
			pOther404FindingGamma: {"note"},
		})
	})
}
