package service

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

type wsQueryProject struct {
	database     *db.DB
	repo         *db.Repository
	server       *Server
	connectionID uuid.UUID
	otherConnID  uuid.UUID
	msgIDs       map[string]uuid.UUID
	baseTime     time.Time
}

func setupWSQueryProject(t *testing.T) *wsQueryProject {
	t.Helper()
	database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := db.NewProxyRepo(database)
	t.Cleanup(func() { _ = repo.Close() })

	proxy := &marasi.Proxy{
		TrafficRepo:   repo,
		WebSocketRepo: repo,
	}
	p := &wsQueryProject{
		database: database,
		repo:     repo,
		server:   newTestServer(proxy, func() {}),
		msgIDs:   map[string]uuid.UUID{},
		baseTime: time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC),
	}

	makeConn := func(host, path string) uuid.UUID {
		reqID := uuid.Must(uuid.NewV7())
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          reqID,
			Scheme:      "https",
			Method:      "GET",
			Host:        host,
			Path:        path,
			Raw:         []byte("GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\n\r\n"),
			Metadata:    map[string]any{},
			RequestedAt: p.baseTime,
		}); err != nil {
			t.Fatalf("inserting upgrade request: %v", err)
		}
		connID := uuid.Must(uuid.NewV7())
		if err := repo.InsertConnection(&domain.WebSocketConnection{
			ID:        connID,
			RequestID: reqID,
			State:     "open",
			Transport: "wss",
			Host:      host,
			Path:      path,
			StartedAt: p.baseTime,
		}); err != nil {
			t.Fatalf("inserting websocket connection: %v", err)
		}
		return connID
	}

	p.connectionID = makeConn("ws.example.com", "/chat")
	p.otherConnID = makeConn("ws.other.test", "/other")

	seed := []struct {
		name       string
		connID     uuid.UUID
		direction  string
		opcode     int
		frameCount int
		compressed bool
		isBinary   bool
		payload    []byte
		offset     time.Duration
		metadata   map[string]any
	}{
		{
			name:       "m1_client_text",
			connID:     p.connectionID,
			direction:  "client",
			opcode:     1,
			frameCount: 1,
			compressed: false,
			isBinary:   false,
			payload:    []byte(`{"action":"subscribe","channel":"alerts"}`),
			offset:     1 * time.Second,
			metadata:   map[string]any{"tag": "auth", "seq": 10, "flag": true, "nested": map[string]any{"role": "admin"}},
		},
		{
			name:       "m2_server_text_compressed",
			connID:     p.connectionID,
			direction:  "server",
			opcode:     1,
			frameCount: 3,
			compressed: true,
			isBinary:   false,
			payload:    []byte("welcome token=abc12345"),
			offset:     2 * time.Second,
			metadata:   map[string]any{"tag": "welcome", "note": "greeting_meta"},
		},
		{
			name:       "m3_client_binary_utf8",
			connID:     p.connectionID,
			direction:  "client",
			opcode:     2,
			frameCount: 2,
			compressed: false,
			isBinary:   true,
			payload:    []byte(`{"binary_utf8":"searchable-in-binary"}`),
			offset:     3 * time.Second,
			metadata:   map[string]any{"kind": "json_in_binary"},
		},
		{
			name:       "m4_server_binary_opaque",
			connID:     p.connectionID,
			direction:  "server",
			opcode:     2,
			frameCount: 1,
			compressed: false,
			isBinary:   true,
			payload:    []byte{0x00, 0x01, 'o', 'p', 'a', 'q', 'u', 'e', 0xff, 0xfe},
			offset:     4 * time.Second,
			metadata:   map[string]any{},
		},
		{
			name:       "m5_client_ping",
			connID:     p.connectionID,
			direction:  "client",
			opcode:     9,
			frameCount: 1,
			compressed: false,
			isBinary:   false,
			payload:    nil,
			offset:     5 * time.Second,
			metadata:   map[string]any{"heartbeat": true},
		},
		{
			name:       "m6_server_pong",
			connID:     p.connectionID,
			direction:  "server",
			opcode:     10,
			frameCount: 1,
			compressed: false,
			isBinary:   false,
			payload:    []byte("pong"),
			offset:     6 * time.Second,
			metadata:   map[string]any{},
		},
		{
			name:       "m7_server_close",
			connID:     p.connectionID,
			direction:  "server",
			opcode:     8,
			frameCount: 1,
			compressed: false,
			isBinary:   false,
			payload:    []byte{0x03, 0xe8},
			offset:     7 * time.Second,
			metadata:   map[string]any{"reason": "normal"},
		},
		{
			name:       "other_conn_msg",
			connID:     p.otherConnID,
			direction:  "client",
			opcode:     1,
			frameCount: 1,
			compressed: false,
			isBinary:   false,
			payload:    []byte(`{"action":"subscribe","channel":"alerts"}`),
			offset:     8 * time.Second,
			metadata:   map[string]any{"tag": "auth"},
		},
	}

	for _, item := range seed {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID:           id,
			ConnectionID: item.connID,
			Direction:    item.direction,
			Opcode:       item.opcode,
			FrameCount:   item.frameCount,
			Compressed:   item.compressed,
			IsBinary:     item.isBinary,
			Payload:      item.payload,
			CreatedAt:    p.baseTime.Add(item.offset),
			Metadata:     item.metadata,
		}); err != nil {
			t.Fatalf("inserting websocket message %s: %v", item.name, err)
		}
		p.msgIDs[item.name] = id
	}
	return p
}

func (p *wsQueryProject) getMessages(t *testing.T, connID uuid.UUID, rawQuery string) (*httptest.ResponseRecorder, webSocketMessageList) {
	t.Helper()
	path := "/websocket/" + connID.String() + "/message"
	if rawQuery != "" {
		path += "?" + rawQuery
	}
	w := httptest.NewRecorder()
	p.server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	var page webSocketMessageList
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("decoding response for %s: %v\nbody: %s", path, err, w.Body.String())
		}
	}
	return w, page
}

func (p *wsQueryProject) namesOf(items []webSocketMessageResponse) []string {
	byID := make(map[uuid.UUID]string, len(p.msgIDs))
	for name, id := range p.msgIDs {
		byID[id] = name
	}
	names := make([]string, len(items))
	for i, item := range items {
		if name, ok := byID[item.ID]; ok {
			names[i] = name
		} else {
			names[i] = item.ID.String()
		}
	}
	return names
}

func TestWebSocketMessageQueryStructuredFieldsAndPagination(t *testing.T) {
	p := setupWSQueryProject(t)

	t.Run("should report index completeness and scope strictly to connection_id", func(t *testing.T) {
		w, page := p.getMessages(t, p.connectionID, "")
		if w.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", w.Code, w.Body)
		}
		if !page.Index.Complete {
			t.Fatalf("\nwanted:\nindex.complete true\ngot:\nfalse (%s)", w.Body)
		}
		want := []string{
			"m7_server_close",
			"m6_server_pong",
			"m5_client_ping",
			"m4_server_binary_opaque",
			"m3_client_binary_utf8",
			"m2_server_text_compressed",
			"m1_client_text",
		}
		if got := p.namesOf(page.Items); !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		// Mark message_index job incomplete and verify index.complete flips to false.
		if err := p.repo.RebuildJob(domain.JobMessageIndex); err != nil {
			t.Fatalf("rebuilding message_index: %v", err)
		}
		w, page = p.getMessages(t, p.connectionID, "")
		if w.Code != http.StatusOK || page.Index.Complete {
			t.Fatalf("\nwanted:\n200 with index.complete false\ngot:\n%d %s", w.Code, w.Body)
		}
		// Finish backfill so subsequent subtests see complete index.
		for {
			_, remaining, err := p.repo.RunJobBatch(domain.JobMessageIndex, 1<<20)
			if err != nil {
				t.Fatalf("running message_index batch: %v", err)
			}
			if !remaining {
				break
			}
		}
	})

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "direction exact equals",
			query: `direction = "client"`,
			want:  []string{"m5_client_ping", "m3_client_binary_utf8", "m1_client_text"},
		},
		{
			name:  "direction not equals",
			query: `direction != "client"`,
			want:  []string{"m7_server_close", "m6_server_pong", "m4_server_binary_opaque", "m2_server_text_compressed"},
		},
		{
			name:  "direction wildcard",
			query: `direction = "ser*"`,
			want:  []string{"m7_server_close", "m6_server_pong", "m4_server_binary_opaque", "m2_server_text_compressed"},
		},
		{
			name:  "direction regex",
			query: `regex(direction, "^cli")`,
			want:  []string{"m5_client_ping", "m3_client_binary_utf8", "m1_client_text"},
		},
		{
			name:  "opcode integer equals",
			query: `opcode = 1`,
			want:  []string{"m2_server_text_compressed", "m1_client_text"},
		},
		{
			name:  "opcode integer range",
			query: `opcode >= 8`,
			want:  []string{"m7_server_close", "m6_server_pong", "m5_client_ping"},
		},
		{
			name:  "opcode name case-insensitive text",
			query: `opcode = "TEXT"`,
			want:  []string{"m2_server_text_compressed", "m1_client_text"},
		},
		{
			name:  "opcode name binary",
			query: `opcode = "Binary"`,
			want:  []string{"m4_server_binary_opaque", "m3_client_binary_utf8"},
		},
		{
			name:  "opcode name close",
			query: `opcode = "close"`,
			want:  []string{"m7_server_close"},
		},
		{
			name:  "opcode name ping",
			query: `opcode = "ping"`,
			want:  []string{"m5_client_ping"},
		},
		{
			name:  "opcode name pong",
			query: `opcode = "PONG"`,
			want:  []string{"m6_server_pong"},
		},
		{
			name:  "opcode name not equals",
			query: `opcode != "text" AND opcode < 8`,
			want:  []string{"m4_server_binary_opaque", "m3_client_binary_utf8"},
		},
		{
			name:  "frame_count comparison",
			query: `frame_count >= 2`,
			want:  []string{"m3_client_binary_utf8", "m2_server_text_compressed"},
		},
		{
			name:  "length zero matches empty payload",
			query: `length = 0`,
			want:  []string{"m5_client_ping"},
		},
		{
			name:  "length greater than",
			query: `length > 30`,
			want:  []string{"m3_client_binary_utf8", "m1_client_text"},
		},
		{
			name:  "compressed true",
			query: `compressed = true`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "compressed not true",
			query: `compressed != true AND opcode = "text"`,
			want:  []string{"m1_client_text"},
		},
		{
			name:  "is_binary true",
			query: `is_binary = true`,
			want:  []string{"m4_server_binary_opaque", "m3_client_binary_utf8"},
		},
		{
			name:  "is_binary false and direction client",
			query: `is_binary = false AND direction = "client"`,
			want:  []string{"m5_client_ping", "m1_client_text"},
		},
		{
			name:  "created_at range",
			query: `created_at >= "2026-05-10T12:00:05Z" AND created_at <= "2026-05-10T12:00:06Z"`,
			want:  []string{"m6_server_pong", "m5_client_ping"},
		},
		{
			name:  "metadata key string equals",
			query: `metadata.tag = "auth"`,
			want:  []string{"m1_client_text"},
		},
		{
			name:  "metadata key string not equals",
			query: `metadata.tag != "auth" AND metadata.tag:*`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "metadata nested key equals",
			query: `metadata.nested.role = "admin"`,
			want:  []string{"m1_client_text"},
		},
		{
			name:  "metadata key int equals",
			query: `metadata.seq = 10`,
			want:  []string{"m1_client_text"},
		},
		{
			name:  "metadata key bool equals",
			query: `metadata.heartbeat = true`,
			want:  []string{"m5_client_ping"},
		},
		{
			name:  "metadata key presence",
			query: `metadata.tag:*`,
			want:  []string{"m2_server_text_compressed", "m1_client_text"},
		},
		{
			name:  "metadata key regex",
			query: `regex(metadata.tag, "^wel")`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "NOT and OR combination",
			query: `(opcode = "ping" OR opcode = "pong") AND NOT direction = "client"`,
			want:  []string{"m6_server_pong"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, page := p.getMessages(t, p.connectionID, "q="+url.QueryEscape(tc.query))
			if w.Code != http.StatusOK {
				t.Fatalf("q=%q\nwanted:\n200\ngot:\n%d %s", tc.query, w.Code, w.Body)
			}
			if got := p.namesOf(page.Items); !slices.Equal(got, tc.want) {
				t.Fatalf("q=%q\nwanted:\n%v\ngot:\n%v", tc.query, tc.want, got)
			}
		})
	}

	t.Run("should preserve newest-first cursor pagination under a query", func(t *testing.T) {
		q := url.QueryEscape(`direction = "server"`)
		w1, page1 := p.getMessages(t, p.connectionID, "limit=2&q="+q)
		if w1.Code != http.StatusOK {
			t.Fatalf("page 1: %d %s", w1.Code, w1.Body)
		}
		if got, want := p.namesOf(page1.Items), []string{"m7_server_close", "m6_server_pong"}; !slices.Equal(got, want) {
			t.Fatalf("page 1\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if page1.NextCursor == nil {
			t.Fatal("page 1: wanted next_cursor, got nil")
		}
		w2, page2 := p.getMessages(t, p.connectionID, "limit=2&cursor="+page1.NextCursor.String()+"&q="+q)
		if w2.Code != http.StatusOK {
			t.Fatalf("page 2: %d %s", w2.Code, w2.Body)
		}
		if got, want := p.namesOf(page2.Items), []string{"m4_server_binary_opaque", "m2_server_text_compressed"}; !slices.Equal(got, want) {
			t.Fatalf("page 2\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if page2.NextCursor != nil {
			t.Fatalf("page 2: wanted nil next_cursor, got %v", page2.NextCursor)
		}
	})
}

func TestWebSocketMessageQueryTextAndRegex(t *testing.T) {
	p := setupWSQueryProject(t)

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "bare text matches payload case-insensitively and stays scoped to connection",
			query: `"SUBSCRIBE"`,
			want:  []string{"m1_client_text"},
		},
		{
			name:  "bare text matches metadata",
			query: `greeting_meta`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "bare text matches UTF-8 text in binary frame",
			query: `"searchable-in-binary"`,
			want:  []string{"m3_client_binary_utf8"},
		},
		{
			name:  "bare text skips opaque binary blob",
			query: `"opaque"`,
			want:  []string{},
		},
		{
			name:  "payload matches payload only and not metadata",
			query: `payload:"greeting_meta"`,
			want:  []string{},
		},
		{
			name:  "metadata matches metadata only and not payload",
			query: `metadata:"subscribe"`,
			want:  []string{},
		},
		{
			name:  "metadata matches metadata value",
			query: `metadata:"greeting_meta"`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "payload matches UTF-8 in binary frame",
			query: `payload:"binary_utf8"`,
			want:  []string{"m3_client_binary_utf8"},
		},
		{
			name:  "regex on payload matches with RE2 candidate verification",
			query: `regex(payload, "token=[a-z]{3}\\d{5}")`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "regex on payload verifies candidate and rejects non-matching pattern with same trigram",
			query: `regex(payload, "token=\\d{5}")`,
			want:  []string{},
		},
		{
			name:  "regex on payload case-sensitive by default",
			query: `regex(payload, "TOKEN=[a-z]{3}")`,
			want:  []string{},
		},
		{
			name:  "regex on payload case-insensitive with (?i)",
			query: `regex(payload, "(?i)TOKEN=[a-z]{3}")`,
			want:  []string{"m2_server_text_compressed"},
		},
		{
			name:  "regex on payload matches UTF-8 in binary frame and skips opaque binary",
			query: `regex(payload, "searchable-in-[a-z]+")`,
			want:  []string{"m3_client_binary_utf8"},
		},
		{
			name:  "regex on payload alternation with 3-char literals per branch",
			query: `regex(payload, "(subscribe|welcome)")`,
			want:  []string{"m2_server_text_compressed", "m1_client_text"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, page := p.getMessages(t, p.connectionID, "q="+url.QueryEscape(tc.query))
			if w.Code != http.StatusOK {
				t.Fatalf("q=%q\nwanted:\n200\ngot:\n%d %s", tc.query, w.Code, w.Body)
			}
			if got := p.namesOf(page.Items); !slices.Equal(got, tc.want) {
				t.Fatalf("q=%q\nwanted:\n%v\ngot:\n%v", tc.query, tc.want, got)
			}
		})
	}

	t.Run("should flush pending message index before text and regex queries", func(t *testing.T) {
		time.Sleep(2 * time.Millisecond)
		freshID := uuid.Must(uuid.NewV7())
		if err := p.repo.InsertMessage(&domain.WebSocketMessage{
			ID:           freshID,
			ConnectionID: p.connectionID,
			Direction:    "server",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("fresh_queued_token_9999"),
			CreatedAt:    p.baseTime.Add(20 * time.Second),
			Metadata:     map[string]any{"source": "fresh_meta_val"},
		}); err != nil {
			t.Fatalf("inserting fresh message: %v", err)
		}
		// Immediately query without waiting for the 250ms debounce timer.
		for _, q := range []string{
			`"fresh_queued_token_9999"`,
			`payload:"fresh_queued_token"`,
			`metadata:"fresh_meta_val"`,
			`regex(payload, "fresh_queued_token_\\d+")`,
		} {
			w, page := p.getMessages(t, p.connectionID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != freshID {
				t.Fatalf("q=%q\nwanted:\n[%s]\ngot:\n%d %+v", q, freshID, w.Code, page.Items)
			}
		}
	})

	t.Run("should settle repeated-trigram queries without false positives", func(t *testing.T) {
		time.Sleep(2 * time.Millisecond)
		shortRunID := uuid.Must(uuid.NewV7())
		if err := p.repo.InsertMessage(&domain.WebSocketMessage{
			ID:           shortRunID,
			ConnectionID: p.connectionID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("prefix zzzz suffix"),
			CreatedAt:    p.baseTime.Add(21 * time.Second),
			Metadata:     map[string]any{},
		}); err != nil {
			t.Fatalf("inserting short run message: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		longRunID := uuid.Must(uuid.NewV7())
		if err := p.repo.InsertMessage(&domain.WebSocketMessage{
			ID:           longRunID,
			ConnectionID: p.connectionID,
			Direction:    "client",
			Opcode:       1,
			FrameCount:   1,
			Payload:      []byte("prefix zzzzzzzz suffix"),
			CreatedAt:    p.baseTime.Add(22 * time.Second),
			Metadata:     map[string]any{},
		}); err != nil {
			t.Fatalf("inserting long run message: %v", err)
		}

		for _, q := range []string{`"zzzzzzzz"`, `payload:"zzzzzzzz"`} {
			w, page := p.getMessages(t, p.connectionID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != longRunID {
				t.Fatalf("q=%q\nwanted:\nonly [%s]\ngot:\n%d %+v", q, longRunID, w.Code, page.Items)
			}
		}
	})

	t.Run("should respect the 256 KB message payload indexing cap", func(t *testing.T) {
		time.Sleep(2 * time.Millisecond)
		bigID := uuid.Must(uuid.NewV7())
		payload := make([]byte, (256<<10)+64)
		for i := range payload {
			payload[i] = 'x'
		}
		copy(payload[0:], "before_cap_marker")
		copy(payload[(256<<10)+10:], "after_cap_marker")
		if err := p.repo.InsertMessage(&domain.WebSocketMessage{
			ID:           bigID,
			ConnectionID: p.connectionID,
			Direction:    "server",
			Opcode:       1,
			FrameCount:   1,
			Payload:      payload,
			CreatedAt:    p.baseTime.Add(23 * time.Second),
			Metadata:     map[string]any{},
		}); err != nil {
			t.Fatalf("inserting oversized message: %v", err)
		}

		for _, q := range []string{`payload:"before_cap_marker"`, `regex(payload, "before_cap_\\w+")`} {
			w, page := p.getMessages(t, p.connectionID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != bigID {
				t.Fatalf("q=%q\nwanted:\n[%s]\ngot:\n%d %+v", q, bigID, w.Code, page.Items)
			}
		}
		for _, q := range []string{`payload:"after_cap_marker"`, `regex(payload, "after_cap_\\w+")`} {
			w, page := p.getMessages(t, p.connectionID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 0 {
				t.Fatalf("q=%q\nwanted:\nempty\ngot:\n%d %+v", q, w.Code, page.Items)
			}
		}
	})
}

func TestWebSocketMessageQueryErrorsAndScopeValidation(t *testing.T) {
	p := setupWSQueryProject(t)
	noProjectServer := newTestServer(&marasi.Proxy{}, func() {})

	invalidCases := []struct {
		name         string
		query        string
		wantPosition int
	}{
		{name: "unknown traffic field in websocket_message scope", query: `host = "example.com"`, wantPosition: 1},
		{name: "unknown opcode name", query: `opcode = "bogus"`, wantPosition: 10},
		{name: "unknown opcode name continuation", query: `opcode = "continuation"`, wantPosition: 10},
		{name: "range operator on opcode name", query: `opcode > "text"`, wantPosition: 1},
		{name: "bare text shorter than 3 chars", query: `"ab"`, wantPosition: 1},
		{name: "payload shorter than 3 chars", query: `payload:"ab"`, wantPosition: 9},
		{name: "metadata shorter than 3 chars", query: `metadata:"ab"`, wantPosition: 10},
		{name: "regex on payload without 3-char literal", query: `regex(payload, "\\d{5}")`, wantPosition: 16},
		{name: "regex invalid syntax", query: `regex(direction, "[unclosed")`, wantPosition: 18},
		{name: "regex on metadata without key", query: `regex(metadata, "foo")`, wantPosition: 7},
		{name: "regex on unsupported field", query: `regex(opcode, "1")`, wantPosition: 7},
		{name: "boolean rejects quoted string", query: `compressed = "true"`, wantPosition: 14},
		{name: "boolean rejects integer", query: `is_binary = 1`, wantPosition: 13},
		{name: "boolean rejects range operator", query: `compressed > true`, wantPosition: 1},
		{name: "integer rejects string", query: `frame_count = "two"`, wantPosition: 15},
		{name: "length rejects float", query: `length = 1.5`, wantPosition: 10},
		{name: "created_at rejects invalid timestamp", query: `created_at > "not-a-date"`, wantPosition: 14},
		{name: "payload rejects equals", query: `payload = "abc"`, wantPosition: 1},
		{name: "direction rejects colon", query: `direction:"client"`, wantPosition: 1},
		{name: "direction rejects range operator", query: `direction > "a"`, wantPosition: 1},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			escaped := url.QueryEscape(tc.query)
			listResp, _ := p.getMessages(t, p.connectionID, "q="+escaped)
			if listResp.Code != http.StatusBadRequest {
				t.Fatalf("GET /websocket/{id}/message?q=%s\nwanted:\n400\ngot:\n%d %s", tc.query, listResp.Code, listResp.Body)
			}
			var decoded invalidQuery
			if err := json.Unmarshal(listResp.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("decoding error body %q: %v", listResp.Body.String(), err)
			}
			if decoded.Error != "invalid_query" || decoded.Message == "" || decoded.Position != tc.wantPosition {
				t.Fatalf("q=%q\nwanted:\ninvalid_query at position %d\ngot:\n%+v", tc.query, tc.wantPosition, decoded)
			}

			// GET /traffic/query?scope=websocket_message must return the exact same 400 body,
			// with or without an open project.
			for label, srv := range map[string]*Server{"open": p.server, "no_project": noProjectServer} {
				valResp := httptest.NewRecorder()
				srv.ServeHTTP(valResp, httptest.NewRequest(http.MethodGet, "/traffic/query?scope=websocket_message&q="+escaped, nil))
				if valResp.Code != http.StatusBadRequest || valResp.Body.String() != listResp.Body.String() {
					t.Fatalf("GET /traffic/query (%s) q=%q\nwanted:\n400 %s\ngot:\n%d %s", label, tc.query, listResp.Body, valResp.Code, valResp.Body)
				}
			}
		})
	}

	t.Run("should validate valid websocket_message queries with no project open", func(t *testing.T) {
		for _, valid := range []string{
			"",
			`direction = "client" AND opcode = "text"`,
			`opcode >= 8 OR is_binary = true`,
			`payload:"hello" AND regex(payload, "token=\\w+")`,
			`metadata.tag:* AND regex(metadata.tag, "^auth$")`,
			`frame_count >= 1 AND length > 0 AND compressed = false`,
			`created_at >= "2026-05-10T12:00:00Z"`,
		} {
			w := httptest.NewRecorder()
			noProjectServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/traffic/query?scope=websocket_message&q="+url.QueryEscape(valid), nil))
			if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
				t.Fatalf("q=%q\nwanted:\n204 empty\ngot:\n%d %s", valid, w.Code, w.Body)
			}
		}
	})

	t.Run("should accept explicit scope=traffic and reject unknown scopes or traffic-only params on message scope", func(t *testing.T) {
		w := httptest.NewRecorder()
		noProjectServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/traffic/query?scope=traffic&q="+url.QueryEscape(`host = "example.com"`)+"&exclude=image/*&order_by=length+desc", nil))
		if w.Code != http.StatusNoContent {
			t.Fatalf("scope=traffic\nwanted:\n204\ngot:\n%d %s", w.Code, w.Body)
		}

		for _, rawURL := range []string{
			"/traffic/query?scope=bogus&q=" + url.QueryEscape(`direction = "client"`),
			"/traffic/query?scope=websocket_message&exclude=image/*",
			"/traffic/query?scope=websocket_message&order_by=length+desc",
		} {
			w := httptest.NewRecorder()
			noProjectServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, rawURL, nil))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s\nwanted:\n400\ngot:\n%d %s", rawURL, w.Code, w.Body)
			}
			var decoded invalidQuery
			if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s: decoding error body %q: %v", rawURL, w.Body.String(), err)
			}
			if decoded.Error != "bad_request" || decoded.Message == "" {
				t.Fatalf("%s\nwanted:\nbad_request with message\ngot:\n%+v", rawURL, decoded)
			}
		}
	})
}
