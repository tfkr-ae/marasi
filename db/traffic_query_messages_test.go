package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
)

// The trigram query a pattern gives, and the literals the check requires before
// running RE2, must never leave out a real match on message_index:
// regex(websocket_message, ...) and regex(stream_message, ...) return exactly
// the pairs Go's regexp finds in the same indexed payload and metadata text.
func TestTrafficRepo_RegexOnMessageIndexIsSound(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		t.Skip("one goroutine sweeping many regex queries; the race detector only slows it")
	}
	repo, teardown := setupTestDB(t)
	defer teardown()
	r := rand.New(rand.NewPCG(7, 2))

	type storedPairTexts struct {
		id         uuid.UUID
		wsTexts    []string
		streamText []string
	}

	var pairs []storedPairTexts
	var corpus []string
	for i := range 36 {
		time.Sleep(time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		isProto := i%3 == 0
		reqCT := "text/event-stream"
		respCT := "text/event-stream"
		framing := "sse"
		if isProto {
			reqCT = "application/grpc"
			respCT = "application/grpc"
			framing = "grpc"
		}
		reqRaw := []byte(fmt.Sprintf("POST /%d HTTP/1.1\r\nHost: sound.example.com\r\nContent-Type: %s\r\n\r\n", i, reqCT))
		respRaw := []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: %s\r\n\r\n", respCT))
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "POST", Host: "sound.example.com", Path: fmt.Sprintf("/%d", i),
			Raw: reqRaw, Metadata: map[string]any{}, RequestedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("InsertRequest %d: %v", i, err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200, ContentType: respCT,
			Raw: respRaw, Metadata: map[string]any{}, RespondedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("InsertResponse %d: %v", i, err)
		}

		// Attach a WebSocket connection with 2 messages (one text, one UTF-8 binary).
		connID := uuid.Must(uuid.NewV7())
		if err := repo.InsertConnection(&domain.WebSocketConnection{
			ID: connID, RequestID: id, State: "open", Transport: "wss",
			Host: "sound.example.com", Path: fmt.Sprintf("/ws/%d", i), StartedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("InsertConnection %d: %v", i, err)
		}
		var wsTexts []string
		for j := range 2 {
			payloadStr := soundText(r, 15+r.IntN(30))
			metaVal := soundText(r, 8+r.IntN(15))
			metaMap := map[string]any{"k": metaVal}
			metaJSON, err := json.Marshal(metaMap)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.InsertMessage(&domain.WebSocketMessage{
				ID: uuid.Must(uuid.NewV7()), ConnectionID: connID, Direction: "client",
				Opcode: 1 + j, FrameCount: 1, Payload: []byte(payloadStr), IsBinary: j == 1,
				CreatedAt: time.Now().UTC(), Metadata: metaMap,
			}); err != nil {
				t.Fatalf("InsertMessage %d/%d: %v", i, j, err)
			}
			if pText, _ := messagePayloadColumn.webSocketText([]byte(payloadStr), sql.NullString{String: string(metaJSON), Valid: true}); pText != nil {
				wsTexts = append(wsTexts, pText.(string))
				corpus = append(corpus, pText.(string))
			}
			if mText, _ := messageMetadataColumn.webSocketText([]byte(payloadStr), sql.NullString{String: string(metaJSON), Valid: true}); mText != nil {
				wsTexts = append(wsTexts, mText.(string))
				corpus = append(corpus, mText.(string))
			}
		}

		// Attach a stream message (protobuf for every 3rd pair, SSE otherwise).
		var streamTexts []string
		metaVal := soundText(r, 8+r.IntN(15))
		metaMap := map[string]any{"s": metaVal}
		metaJSON, err := json.Marshal(metaMap)
		if err != nil {
			t.Fatal(err)
		}
		var streamPayload []byte
		if isProto {
			// Safe printable ASCII+Unicode inside protoscope string literal.
			rawVal := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ").Replace(soundText(r, 15+r.IntN(30)))
			streamPayload, err = protoscope.Encode(fmt.Sprintf("1:LEN {%q}\n", rawVal))
			if err != nil {
				t.Fatalf("protoscope.Encode %d: %v", i, err)
			}
		} else {
			streamPayload = []byte(soundText(r, 15+r.IntN(30)))
		}
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID: uuid.Must(uuid.NewV7()), PairID: id, Direction: domain.StreamDirectionResponse,
			Framing: framing, Payload: streamPayload, CreatedAt: time.Now().UTC(), Metadata: metaMap,
		}); err != nil {
			t.Fatalf("InsertStreamMessage %d: %v", i, err)
		}
		textIn := streamMessageTextInput{
			Payload:             streamPayload,
			Direction:           domain.StreamDirectionResponse,
			Metadata:            sql.NullString{String: string(metaJSON), Valid: true},
			RequestRaw:          reqRaw,
			ResponseRaw:         respRaw,
			ResponseContentType: respCT,
		}
		if pText, _ := messagePayloadColumn.streamText(textIn); pText != nil {
			streamTexts = append(streamTexts, pText.(string))
			corpus = append(corpus, pText.(string))
		}
		if mText, _ := messageMetadataColumn.streamText(textIn); mText != nil {
			streamTexts = append(streamTexts, mText.(string))
			corpus = append(corpus, mText.(string))
		}

		pairs = append(pairs, storedPairTexts{id: id, wsTexts: wsTexts, streamText: streamTexts})
	}

	accepted, matched := 0, 0
	for range 1500 {
		prefix := []string{"", "", "(?i)", "(?m)", "(?s)", "(?im)"}[r.IntN(6)]
		pattern := prefix + soundPattern(r, corpus, 0)
		if r.IntN(2) == 0 {
			text := []rune(corpus[r.IntN(len(corpus))])
			if len(text) > 9 {
				start := r.IntN(len(text) - 9)
				literal := regexp.QuoteMeta(string(text[start : start+3+r.IntN(6)]))
				pattern = prefix + soundPattern(r, corpus, 3) + "(?:" + literal + "|" + soundPattern(r, corpus, 2) + ")" + soundPattern(r, corpus, 3)
				if r.IntN(2) == 0 {
					pattern = prefix + literal
				}
			}
		}
		re := regexp.MustCompile(pattern)
		for _, field := range []string{"websocket_message", "stream_message"} {
			query := "regex(" + field + ", " + queryString(pattern) + ")"
			items, _, _, err := listPage(repo, nil, 200, query)
			var queryErr *domain.QueryError
			if errors.As(err, &queryErr) && strings.Contains(queryErr.Message, "needs a literal") {
				continue
			}
			if err != nil {
				t.Fatalf("%s\nwanted:\nnil\ngot:\n%v", query, err)
			}
			var want []uuid.UUID
			for _, pair := range slices.Backward(pairs) {
				texts := pair.wsTexts
				if field == "stream_message" {
					texts = pair.streamText
				}
				if slices.ContainsFunc(texts, re.MatchString) {
					want = append(want, pair.id)
				}
			}
			if got := idsOf(items); !slices.Equal(got, want) {
				t.Fatalf("%s\nwanted:\n%d pairs %v\ngot:\n%d pairs %v", query, len(want), want, len(got), got)
			}
			accepted++
			matched += len(want)
		}
	}
	if accepted < 500 || matched < 250 {
		t.Fatalf("\nwanted:\nat least 500 accepted patterns and 250 matches\ngot:\n%d accepted, %d matches", accepted, matched)
	}
}

// Bare-text queries that match WebSocket messages and stream messages —
// including late-arriving messages on long-lived older connections whose
// message_index_key.id is higher than newer pairs' messages — must return
// identical pages under both the index plan and the walk plan, across complete
// and partially built indexes.
func TestTrafficRepo_BareTextMessageWalkAndIndexPlansAgree(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		t.Skip("one goroutine sweeping many walk/index plans; the race detector only slows it")
	}
	repo, teardown := setupTestDB(t)
	defer teardown()

	ids := planPairs(t, repo, 60)
	indexCapturedTraffic(t, repo)

	// Open a long-lived WebSocket connection on an OLD in-flight pair (ids[5], no response body)
	// and another on ids[15], plus a newer WS connection on ids[50] and a newer stream on ids[55].
	oldWSConn := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: oldWSConn, RequestID: ids[5], State: "open", Transport: "wss",
		Host: "a.example", Path: "/old-ws", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection oldWSConn: %v", err)
	}
	midWSConn := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: midWSConn, RequestID: ids[15], State: "open", Transport: "wss",
		Host: "d.test", Path: "/mid-ws", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection midWSConn: %v", err)
	}
	newWSConn := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: newWSConn, RequestID: ids[50], State: "open", Transport: "wss",
		Host: "c.test", Path: "/new-ws", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection newWSConn: %v", err)
	}

	// Insert messages on NEWER pairs first so their message_index_key.id values are LOW.
	for i := range 5 {
		time.Sleep(time.Millisecond)
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: uuid.Must(uuid.NewV7()), ConnectionID: newWSConn, Direction: "client",
			Opcode: 1, FrameCount: 1, Payload: []byte(fmt.Sprintf("early msg %d on new pair @example.com", i)),
			CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("InsertMessage newWSConn: %v", err)
		}
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID: uuid.Must(uuid.NewV7()), PairID: ids[55], Direction: domain.StreamDirectionResponse,
			Framing: "sse", Payload: []byte(fmt.Sprintf("early stream %d on new pair", i)),
			CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatalf("InsertStreamMessage ids[55]: %v", err)
		}
	}
	if err := repo.flushMessageIndexQueue(); err != nil {
		t.Fatalf("flushMessageIndexQueue early: %v", err)
	}

	// Now insert LATE-ARRIVING messages on the OLD pairs (ids[5] WS, ids[8] stream, ids[15] WS)
	// so their message_index_key.id is MUCH HIGHER than newer pairs' messages!
	time.Sleep(2 * time.Millisecond)
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: uuid.Must(uuid.NewV7()), ConnectionID: oldWSConn, Direction: "server",
		Opcode: 1, FrameCount: 1, Payload: []byte("late-ws-arrival user9@example.com bbbbbb"),
		CreatedAt: time.Now().UTC(), Metadata: map[string]any{"src": "late-ws-meta"},
	}); err != nil {
		t.Fatalf("InsertMessage oldWSConn late: %v", err)
	}
	if err := repo.InsertMessage(&domain.WebSocketMessage{
		ID: uuid.Must(uuid.NewV7()), ConnectionID: midWSConn, Direction: "client",
		Opcode: 1, FrameCount: 1, Payload: []byte("mid-ws-only payload"),
		CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
	}); err != nil {
		t.Fatalf("InsertMessage midWSConn late: %v", err)
	}
	if err := repo.InsertStreamMessage(&domain.StreamMessage{
		ID: uuid.Must(uuid.NewV7()), PairID: ids[8], Direction: domain.StreamDirectionResponse,
		Framing: "sse", Payload: []byte("late-stream-arrival user8@example.com bbbbbb"),
		CreatedAt: time.Now().UTC(), Metadata: map[string]any{"src": "late-stream-meta"},
	}); err != nil {
		t.Fatalf("InsertStreamMessage ids[8] late: %v", err)
	}
	if err := repo.flushMessageIndexQueue(); err != nil {
		t.Fatalf("flushMessageIndexQueue late: %v", err)
	}

	readAll := func(query, orderBy string, exclusion []string, limit int) []uuid.UUID {
		t.Helper()
		var out []uuid.UUID
		q := domain.TrafficQuery{Text: query, OrderBy: orderBy, Exclusion: exclusion, Limit: limit}
		for {
			page, err := repo.ListTraffic(q)
			if err != nil {
				t.Fatalf("ListTraffic(%+v): %v", q, err)
			}
			for _, item := range page.Items {
				out = append(out, item.ID)
			}
			if page.NextCursor == nil {
				break
			}
			q.Cursor, q.AsOf = *page.NextCursor, page.AsOf
		}
		return out
	}

	queries := []string{
		`"@example.com"`,
		`"late-ws-arrival"`,
		`"late-stream-arrival"`,
		`"late-ws-meta"`,
		`"bbbbbb"`,
		`NOT "late-ws-arrival"`,
		`"@example.com" AND host = "a.example"`,
	}

	// Sanity check: late messages on old pairs ids[5] and ids[8] are actually found!
	repo.textPlan, repo.walkCap = textPlanIndex, 0
	if got := readAll(`"late-ws-arrival"`, "", nil, 10); !slices.Equal(got, []uuid.UUID{ids[5]}) {
		t.Fatalf("sanity check late-ws-arrival\nwanted: %v\ngot: %v", []uuid.UUID{ids[5]}, got)
	}
	if got := readAll(`"late-stream-arrival"`, "", nil, 10); !slices.Equal(got, []uuid.UUID{ids[8]}) {
		t.Fatalf("sanity check late-stream-arrival\nwanted: %v\ngot: %v", []uuid.UUID{ids[8]}, got)
	}
	if got := readAll(`"bbbbbb"`, "", nil, 10); !slices.Equal(got, []uuid.UUID{ids[8], ids[5]}) {
		t.Fatalf("sanity check bbbbbb\nwanted: %v\ngot: %v", []uuid.UUID{ids[8], ids[5]}, got)
	}

	compare := func(t *testing.T, state string) {
		t.Helper()
		for _, query := range queries {
			for _, orderBy := range []string{"", "host", "status_code", "number desc"} {
				for _, exclusion := range [][]string{nil, {"image/png"}} {
					repo.textPlan, repo.walkCap = textPlanIndex, 0
					want := readAll(query, orderBy, exclusion, 5)
					for _, cap := range []int{1, 7, 25, 1000} {
						repo.textPlan, repo.walkCap = textPlanWalk, cap
						if got := readAll(query, orderBy, exclusion, 5); !reflect.DeepEqual(got, want) {
							t.Fatalf("%s (%s, order=%q, excl=%v, cap=%d)\nwanted: %v\ngot:    %v", state, query, orderBy, exclusion, cap, want, got)
						}
					}
					repo.textPlan, repo.walkCap = textPlanAuto, 0
					if got := readAll(query, orderBy, exclusion, 5); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s (%s, order=%q, excl=%v, auto)\nwanted: %v\ngot:    %v", state, query, orderBy, exclusion, want, got)
					}
				}
			}
		}
	}

	t.Run("should agree when both indexes are complete", func(t *testing.T) {
		compare(t, "complete indexes")
	})

	t.Run("should agree while traffic_index is building (old pairs have no traffic_index_key yet)", func(t *testing.T) {
		if err := repo.RebuildJob(domain.JobTrafficIndex); err != nil {
			t.Fatal(err)
		}
		if _, remaining := indexMissing(t, repo, 500); !remaining {
			t.Fatal("expected remaining unindexed traffic pairs")
		}
		compare(t, "traffic_index building")
		finishJob(t, repo, domain.JobTrafficIndex)
	})

	t.Run("should agree while message_index is building", func(t *testing.T) {
		if err := repo.RebuildJob(domain.JobMessageIndex); err != nil {
			t.Fatal(err)
		}
		// Index only 1 tiny batch (the newest messages, which are the late arrivals on old pairs!).
		_, remaining, err := repo.RunJobBatch(domain.JobMessageIndex, 1)
		if err != nil {
			t.Fatalf("RunJobBatch(message_index): %v", err)
		}
		if !remaining {
			t.Fatal("expected remaining unindexed messages")
		}
		compare(t, "message_index building")
	})
}

// Verify that inside a walk window, message_index is bounded by the window's
// request_id range via idx_message_index_key_request_kind_id — never by
// message_index_key.id.
func TestTrafficRepo_WalkPlanBoundsMessageIndexByRequestID(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()

	ids := planPairs(t, repo, 10)
	indexCapturedTraffic(t, repo)

	planner := &textPlanner{
		force: textPlanWalk,
		limit: 10,
		cap:   100,
		window: &keyWindow{
			from:        1,
			to:          10,
			hasReqRange: true,
			reqFrom:     ids[2].String(),
			reqTo:       ids[7].String(),
			hasMsgRange: true,
			msgFrom:     1,
			msgTo:       500,
		},
	}

	// Verify walkSegment's message-key span lookup uses the covering
	// (request_id, kind, id) index.
	spanPlan := queryPlan(t, repo,
		`SELECT min(id), max(id) FROM message_index_key WHERE request_id BETWEEN ? AND ?`,
		ids[2].String(), ids[7].String())
	if !strings.Contains(spanPlan, "idx_message_index_key_request_kind_id") {
		t.Fatalf("expected message_index_key span lookup to use idx_message_index_key_request_kind_id, got plan:\n%s", spanPlan)
	}

	for _, query := range []string{`"@example.com"`, `"bbbbbb"`} {
		translated, err := translateTrafficQuery(noScope, query, nil, planner)
		if err != nil {
			t.Fatalf("translateTrafficQuery(noScope, %q): %v", query, err)
		}
		if !translated.walked {
			t.Fatalf("expected walked=true for %q", query)
		}
		if !strings.Contains(translated.where, "k.request_id BETWEEN ? AND ?") {
			t.Fatalf("expected walk plan to filter message_index_key by k.request_id BETWEEN ? AND ? for %q, got SQL:\n%s", query, translated.where)
		}
		// Ensure SQLite drives from message_index with a range scan (one FTS5
		// cursor) rather than issuing per-message rowid = k.id point probes.
		plan := queryPlan(t, repo, "SELECT request.id FROM request WHERE "+translated.where, translated.args...)
		if !strings.Contains(plan, "message_index VIRTUAL TABLE INDEX") {
			t.Fatalf("expected query plan for %q to scan message_index virtual table, got plan:\n%s", query, plan)
		}
		if strings.Contains(plan, "message_index_key AS k USING COVERING INDEX idx_message_index_key_request_kind_id") {
			t.Fatalf("walk plan must not drive from message_index_key into per-message FTS5 point probes for %q, got plan:\n%s", query, plan)
		}
	}

	// When a walk window has no messages at all (hasMsgRange == false), the
	// message_index branch is skipped completely.
	emptyPlanner := &textPlanner{
		force: textPlanWalk,
		limit: 10,
		cap:   100,
		window: &keyWindow{
			from:        1,
			to:          10,
			hasReqRange: true,
			reqFrom:     ids[2].String(),
			reqTo:       ids[7].String(),
			hasMsgRange: false,
		},
	}
	translated, err := translateTrafficQuery(noScope, `"@example.com"`, nil, emptyPlanner)
	if err != nil {
		t.Fatalf("translateTrafficQuery(noScope, empty msg window): %v", err)
	}
	if !strings.Contains(translated.where, "SELECT request_id FROM message_index_key WHERE 0") {
		t.Fatalf("expected empty message window to skip message_index, got SQL:\n%s", translated.where)
	}
}

// Verify top-level OR -> UNION optimization and text-index dependency flags
// for websocket, websocket_message, and stream_message.
func TestTranslateTrafficQuery_MessageUnionAndTextFlags(t *testing.T) {
	t.Parallel()
	id := uuid.Must(uuid.NewV7()).String()

	for _, tc := range []struct {
		query     string
		wantUnion bool
		wantText  bool
	}{
		{query: `websocket:*`, wantUnion: false, wantText: false},
		{query: fmt.Sprintf(`websocket = %q`, id), wantUnion: false, wantText: false},
		{query: fmt.Sprintf(`websocket != %q`, id), wantUnion: false, wantText: false},
		{query: `websocket_message:*`, wantUnion: false, wantText: false},
		{query: `stream_message:*`, wantUnion: false, wantText: false},
		{query: `websocket_message:"subscribe"`, wantUnion: false, wantText: true},
		{query: `stream_message:"GetUser"`, wantUnion: false, wantText: true},
		{query: `regex(websocket_message, "user_\\d+")`, wantUnion: false, wantText: true},
		{query: `regex(stream_message, "token=\\w+")`, wantUnion: false, wantText: true},
		{query: `websocket:* OR host = "a.example"`, wantUnion: true, wantText: false},
		{query: fmt.Sprintf(`websocket = %q OR host = "a.example"`, id), wantUnion: true, wantText: false},
		{query: `websocket_message:* OR stream_message:*`, wantUnion: true, wantText: false},
		{query: `websocket_message:"subscribe" OR stream_message:"GetUser"`, wantUnion: true, wantText: true},
		{query: `regex(websocket_message, "user_\\d+") OR regex(stream_message, "token=\\w+")`, wantUnion: true, wantText: true},
		{query: fmt.Sprintf(`websocket != %q OR host = "a.example"`, id), wantUnion: false, wantText: false},
		{query: `NOT websocket:* OR host = "a.example"`, wantUnion: false, wantText: false},
		{query: `NOT websocket_message:* OR host = "a.example"`, wantUnion: false, wantText: false},
	} {
		translated, err := translateTrafficQuery(noScope, tc.query, nil, nil)
		if err != nil {
			t.Fatalf("translateTrafficQuery(noScope, %q): %v", tc.query, err)
		}
		if gotUnion := strings.Contains(translated.where, " UNION "); gotUnion != tc.wantUnion {
			t.Errorf("%q: UNION=%v, want %v (SQL: %s)", tc.query, gotUnion, tc.wantUnion, translated.where)
		}
		if translated.text != tc.wantText {
			t.Errorf("%q: text=%v, want %v", tc.query, translated.text, tc.wantText)
		}
	}
}
