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
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

type streamQueryProject struct {
	database    *db.DB
	repo        *db.Repository
	server      *Server
	grpcPairID  uuid.UUID
	ssePairID   uuid.UUID
	jsonPairID  uuid.UUID
	otherPairID uuid.UUID
	msgIDs      map[string]uuid.UUID
	baseTime    time.Time
}

func testProtoLenField(fieldNum byte, s string) []byte {
	out := []byte{(fieldNum << 3) | 2}
	n := len(s)
	for n >= 0x80 {
		out = append(out, byte(n)|0x80)
		n >>= 7
	}
	out = append(out, byte(n))
	return append(out, s...)
}

func testProtoVarintField(fieldNum byte, v uint64) []byte {
	out := []byte{fieldNum << 3}
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func setupStreamQueryProject(t *testing.T) *streamQueryProject {
	t.Helper()
	database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := db.NewProxyRepo(database)
	t.Cleanup(func() { _ = repo.Close() })

	proxy := &marasi.Proxy{
		TrafficRepo: repo,
		StreamRepo:  repo,
	}
	p := &streamQueryProject{
		database: database,
		repo:     repo,
		server:   newTestServer(proxy, func() {}),
		msgIDs:   map[string]uuid.UUID{},
		baseTime: time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC),
	}

	makePair := func(host, path, reqCT, respCT string) uuid.UUID {
		pairID := uuid.Must(uuid.NewV7())
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          pairID,
			Scheme:      "https",
			Method:      "POST",
			Host:        host,
			Path:        path,
			Raw:         []byte("POST " + path + " HTTP/2\r\n:authority: " + host + "\r\ncontent-type: " + reqCT + "\r\n\r\n"),
			Metadata:    map[string]any{},
			RequestedAt: p.baseTime,
		}); err != nil {
			t.Fatalf("inserting request %s: %v", path, err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          pairID,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: respCT,
			Raw:         []byte("HTTP/2 200\r\ncontent-type: " + respCT + "\r\n\r\n"),
			Metadata:    map[string]any{},
			RespondedAt: p.baseTime.Add(time.Second),
		}); err != nil {
			t.Fatalf("inserting response %s: %v", path, err)
		}
		return pairID
	}

	p.grpcPairID = makePair("grpc.example.com", "/users.UserService/Watch", "application/grpc", "application/grpc")
	p.ssePairID = makePair("events.example.com", "/stream", "text/plain", "text/event-stream")
	p.jsonPairID = makePair("connect.example.com", "/demo.Feed/Tail", "application/connect+json", "application/connect+json")
	p.otherPairID = makePair("grpc.other.test", "/users.UserService/Watch", "application/grpc", "application/grpc")

	flag := func(v uint8) *uint8 { return &v }

	seed := []struct {
		name       string
		pairID     uuid.UUID
		direction  string
		framing    string
		flags      *uint8
		compressed bool
		payload    []byte
		offset     time.Duration
		metadata   map[string]any
	}{
		{
			name:       "s1_grpc_req_proto",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionRequest,
			framing:    "grpc",
			flags:      flag(0),
			compressed: false,
			payload:    append(testProtoLenField(1, "GetUser alice"), testProtoVarintField(2, 150)...),
			offset:     1 * time.Second,
			metadata:   map[string]any{"tag": "lookup", "seq": 10, "flag": true, "nested": map[string]any{"role": "admin"}},
		},
		{
			name:       "s2_grpc_resp_gzip",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc",
			flags:      flag(1),
			compressed: true,
			payload:    testProtoLenField(1, "welcome token=abc12345"),
			offset:     2 * time.Second,
			metadata:   map[string]any{"encoding": "gzip", "tag": "welcome", "note": "greeting_meta"},
		},
		{
			name:       "s3_grpcweb_resp_trailers",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc-web",
			flags:      flag(128),
			compressed: false,
			payload:    testProtoLenField(3, "trailer-payload"),
			offset:     3 * time.Second,
			metadata:   map[string]any{"kind": "trailers", "seq": 20},
		},
		{
			name:       "s4_connect_req_eos",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionRequest,
			framing:    "connect",
			flags:      flag(2),
			compressed: false,
			payload:    []byte{},
			offset:     4 * time.Second,
			metadata:   map[string]any{"empty_flag": nil},
		},
		{
			name:       "s5_grpc_snappy_undecoded",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc",
			flags:      flag(1),
			compressed: true,
			payload:    testProtoLenField(1, "hidden_snappy_secret"),
			offset:     5 * time.Second,
			metadata:   map[string]any{"encoding": "snappy", "note": "snappy_meta_visible"},
		},
		{
			name:       "s6_grpc_inflate_error",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc",
			flags:      flag(1),
			compressed: true,
			payload:    testProtoLenField(1, "hidden_inflate_secret"),
			offset:     6 * time.Second,
			metadata:   map[string]any{"encoding": "gzip", "inflate_error": "corrupt deflate block"},
		},
		{
			name:       "s7_sse_no_flags",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "sse",
			flags:      nil,
			compressed: false,
			payload:    []byte("event: tick\ndata: sse_payload_item\n\n"),
			offset:     7 * time.Second,
			metadata:   map[string]any{"channel": "live"},
		},
		{
			name:       "s8_ndjson_no_flags",
			pairID:     p.grpcPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "ndjson",
			flags:      nil,
			compressed: false,
			payload:    []byte(`{"line":"ndjson_payload_item"}` + "\n"),
			offset:     8 * time.Second,
			metadata:   map[string]any{},
		},
		// Dedicated SSE pair for real text/event-stream Content-Type.
		{
			name:       "sse_event_1",
			pairID:     p.ssePairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "sse",
			flags:      nil,
			compressed: false,
			payload:    []byte("event: update\ndata: hello_sse_stream\n\n"),
			offset:     9 * time.Second,
			metadata:   map[string]any{},
		},
		// Dedicated Connect+JSON pair for +json codec.
		{
			name:       "connect_json_1",
			pairID:     p.jsonPairID,
			direction:  domain.StreamDirectionResponse,
			framing:    "connect",
			flags:      flag(0),
			compressed: false,
			payload:    []byte(`{"status":"connect_json_ok","code":42}`),
			offset:     10 * time.Second,
			metadata:   map[string]any{},
		},
		// Message on another pair with overlapping payload/metadata: must NEVER leak.
		{
			name:       "other_pair_msg",
			pairID:     p.otherPairID,
			direction:  domain.StreamDirectionRequest,
			framing:    "grpc",
			flags:      flag(0),
			compressed: false,
			payload:    testProtoLenField(1, "GetUser alice welcome token=abc12345"),
			offset:     11 * time.Second,
			metadata:   map[string]any{"tag": "lookup", "note": "greeting_meta"},
		},
	}

	for _, item := range seed {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID:         id,
			PairID:     item.pairID,
			Direction:  item.direction,
			Framing:    item.framing,
			Flags:      item.flags,
			Payload:    item.payload,
			Compressed: item.compressed,
			CreatedAt:  p.baseTime.Add(item.offset),
			Metadata:   item.metadata,
		}); err != nil {
			t.Fatalf("inserting stream message %s: %v", item.name, err)
		}
		p.msgIDs[item.name] = id
	}
	return p
}

func (p *streamQueryProject) getMessages(t *testing.T, pairID uuid.UUID, rawQuery string) (*httptest.ResponseRecorder, streamMessagePage) {
	t.Helper()
	target := "/stream/" + pairID.String() + "/message"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	w := httptest.NewRecorder()
	p.server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	var page streamMessagePage
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("decoding response %q: %v", w.Body.String(), err)
		}
	}
	return w, page
}

func (p *streamQueryProject) namesOf(items []streamMessagePageItem) []string {
	byID := make(map[uuid.UUID]string, len(p.msgIDs))
	for name, id := range p.msgIDs {
		byID[id] = name
	}
	out := make([]string, len(items))
	for i, item := range items {
		if name, ok := byID[item.ID]; ok {
			out[i] = name
		} else {
			out[i] = item.ID.String()
		}
	}
	return out
}

func TestStreamMessageQueryScopingPaginationAndCompleteness(t *testing.T) {
	p := setupStreamQueryProject(t)

	t.Run("should scope strictly to the pair, preserve oldest-first pagination, and report index.complete", func(t *testing.T) {
		q := url.QueryEscape(`direction = "response"`)
		// Matching on grpcPairID, oldest-first: s2, s3, s5, s6, s7, s8 (6 items)
		wantAll := []string{
			"s2_grpc_resp_gzip",
			"s3_grpcweb_resp_trailers",
			"s5_grpc_snappy_undecoded",
			"s6_grpc_inflate_error",
			"s7_sse_no_flags",
			"s8_ndjson_no_flags",
		}
		var collected []string
		var cursor string
		for pageNum := 0; pageNum < 5; pageNum++ {
			params := "limit=2&q=" + q
			if cursor != "" {
				params += "&cursor=" + cursor
			}
			w, page := p.getMessages(t, p.grpcPairID, params)
			if w.Code != http.StatusOK {
				t.Fatalf("page %d\nwanted:\n200\ngot:\n%d %s", pageNum, w.Code, w.Body)
			}
			if !page.Index.Complete {
				t.Fatalf("page %d\nwanted:\nindex.complete=true\ngot:\nfalse", pageNum)
			}
			for _, item := range page.Items {
				if item.PairID != p.grpcPairID {
					t.Fatalf("leaked message from pair %s", item.PairID)
				}
			}
			collected = append(collected, p.namesOf(page.Items)...)
			if page.NextCursor == nil {
				break
			}
			cursor = page.NextCursor.String()
		}
		if !slices.Equal(collected, wantAll) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantAll, collected)
		}
	})

	t.Run("should report index.complete false when message_index job is incomplete", func(t *testing.T) {
		if _, err := p.database.Writer().Exec(`UPDATE background_job SET complete = 0 WHERE name = ?`, string(domain.JobMessageIndex)); err != nil {
			t.Fatalf("marking message_index incomplete: %v", err)
		}
		t.Cleanup(func() {
			_, _ = p.database.Writer().Exec(`UPDATE background_job SET complete = 1 WHERE name = ?`, string(domain.JobMessageIndex))
		})

		w, page := p.getMessages(t, p.grpcPairID, "q="+url.QueryEscape(`direction = "request"`))
		if w.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", w.Code, w.Body)
		}
		if page.Index.Complete {
			t.Fatalf("\nwanted:\nindex.complete=false\ngot:\ntrue")
		}
		if got := p.namesOf(page.Items); !slices.Equal(got, []string{"s1_grpc_req_proto", "s4_connect_req_eos"}) {
			t.Fatalf("\nwanted:\n[s1_grpc_req_proto s4_connect_req_eos]\ngot:\n%v", got)
		}
	})
}

func TestStreamMessageQueryFieldsAndOperators(t *testing.T) {
	p := setupStreamQueryProject(t)

	allGRPC := []string{
		"s1_grpc_req_proto",
		"s2_grpc_resp_gzip",
		"s3_grpcweb_resp_trailers",
		"s4_connect_req_eos",
		"s5_grpc_snappy_undecoded",
		"s6_grpc_inflate_error",
		"s7_sse_no_flags",
		"s8_ndjson_no_flags",
	}

	cases := []struct {
		name   string
		pairID uuid.UUID
		query  string
		want   []string
	}{
		{
			name:   "empty query returns all messages oldest first",
			pairID: p.grpcPairID,
			query:  "",
			want:   allGRPC,
		},
		{
			name:   "bare text matches protobuf payload and ignores other pair",
			pairID: p.grpcPairID,
			query:  `"getuser"`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "bare text matches protoscope varint field form",
			pairID: p.grpcPairID,
			query:  `"2:VARINT 150"`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "bare text matches metadata",
			pairID: p.grpcPairID,
			query:  `"greeting_meta"`,
			want:   []string{"s2_grpc_resp_gzip"},
		},
		{
			name:   "bare text matches metadata on undecoded snappy message",
			pairID: p.grpcPairID,
			query:  `"snappy_meta_visible"`,
			want:   []string{"s5_grpc_snappy_undecoded"},
		},
		{
			name:   "payload colon matches decoded gzip protobuf",
			pairID: p.grpcPairID,
			query:  `payload:"token=abc12345"`,
			want:   []string{"s2_grpc_resp_gzip"},
		},
		{
			name:   "payload colon skips undecoded snappy payload",
			pairID: p.grpcPairID,
			query:  `payload:"hidden_snappy_secret"`,
			want:   []string{},
		},
		{
			name:   "payload colon skips inflate_error payload",
			pairID: p.grpcPairID,
			query:  `payload:"hidden_inflate_secret"`,
			want:   []string{},
		},
		{
			name:   "payload colon matches SSE UTF-8 pair",
			pairID: p.ssePairID,
			query:  `payload:"hello_sse_stream"`,
			want:   []string{"sse_event_1"},
		},
		{
			name:   "payload colon matches Connect+JSON UTF-8 pair",
			pairID: p.jsonPairID,
			query:  `payload:"connect_json_ok"`,
			want:   []string{"connect_json_1"},
		},
		{
			name:   "regex on payload matches protobuf text form",
			pairID: p.grpcPairID,
			query:  `regex(payload, "token=[a-z]+\\d+")`,
			want:   []string{"s2_grpc_resp_gzip"},
		},
		{
			name:   "regex on payload skips undecoded and inflate_error messages",
			pairID: p.grpcPairID,
			query:  `regex(payload, "hidden_\\w+_secret")`,
			want:   []string{},
		},
		{
			name:   "regex on payload matches SSE pair",
			pairID: p.ssePairID,
			query:  `regex(payload, "data: hello_sse_\\w+")`,
			want:   []string{"sse_event_1"},
		},
		{
			name:   "regex on payload matches Connect+JSON pair",
			pairID: p.jsonPairID,
			query:  `regex(payload, "\"code\":\\d+")`,
			want:   []string{"connect_json_1"},
		},
		{
			name:   "metadata colon searches metadata JSON text",
			pairID: p.grpcPairID,
			query:  `metadata:"deflate block"`,
			want:   []string{"s6_grpc_inflate_error"},
		},
		{
			name:   "metadata key string equality",
			pairID: p.grpcPairID,
			query:  `metadata.tag = "lookup"`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "metadata key nested equality",
			pairID: p.grpcPairID,
			query:  `metadata.nested.role = "admin"`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "metadata key integer equality",
			pairID: p.grpcPairID,
			query:  `metadata.seq = 20`,
			want:   []string{"s3_grpcweb_resp_trailers"},
		},
		{
			name:   "metadata key boolean equality",
			pairID: p.grpcPairID,
			query:  `metadata.flag = true`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "metadata key null equality",
			pairID: p.grpcPairID,
			query:  `metadata.empty_flag = null`,
			want:   []string{"s4_connect_req_eos"},
		},
		{
			name:   "metadata key presence",
			pairID: p.grpcPairID,
			query:  `metadata.inflate_error:*`,
			want:   []string{"s6_grpc_inflate_error"},
		},
		{
			name:   "metadata key not equal includes missing",
			pairID: p.grpcPairID,
			query:  `metadata.tag != "lookup" AND direction = "request"`,
			want:   []string{"s4_connect_req_eos"},
		},
		{
			name:   "metadata key regex matches only text values",
			pairID: p.grpcPairID,
			query:  `regex(metadata.encoding, "^(gzip|snappy)$")`,
			want:   []string{"s2_grpc_resp_gzip", "s5_grpc_snappy_undecoded", "s6_grpc_inflate_error"},
		},
		{
			name:   "metadata key regex ignores non-text values",
			pairID: p.grpcPairID,
			query:  `regex(metadata.seq, "10")`,
			want:   []string{},
		},
		{
			name:   "direction exact equality",
			pairID: p.grpcPairID,
			query:  `direction = "request"`,
			want:   []string{"s1_grpc_req_proto", "s4_connect_req_eos"},
		},
		{
			name:   "direction not equal",
			pairID: p.grpcPairID,
			query:  `direction != "response"`,
			want:   []string{"s1_grpc_req_proto", "s4_connect_req_eos"},
		},
		{
			name:   "direction wildcard",
			pairID: p.grpcPairID,
			query:  `direction = "req*"`,
			want:   []string{"s1_grpc_req_proto", "s4_connect_req_eos"},
		},
		{
			name:   "direction regex",
			pairID: p.grpcPairID,
			query:  `regex(direction, "^req")`,
			want:   []string{"s1_grpc_req_proto", "s4_connect_req_eos"},
		},
		{
			name:   "framing exact equality",
			pairID: p.grpcPairID,
			query:  `framing = "grpc-web"`,
			want:   []string{"s3_grpcweb_resp_trailers"},
		},
		{
			name:   "framing prefix wildcard",
			pairID: p.grpcPairID,
			query:  `framing = "grpc*"`,
			want:   []string{"s1_grpc_req_proto", "s2_grpc_resp_gzip", "s3_grpcweb_resp_trailers", "s5_grpc_snappy_undecoded", "s6_grpc_inflate_error"},
		},
		{
			name:   "framing suffix wildcard",
			pairID: p.grpcPairID,
			query:  `framing = "*json"`,
			want:   []string{"s8_ndjson_no_flags"},
		},
		{
			name:   "framing not equal",
			pairID: p.grpcPairID,
			query:  `framing != "grpc" AND framing != "grpc-web"`,
			want:   []string{"s4_connect_req_eos", "s7_sse_no_flags", "s8_ndjson_no_flags"},
		},
		{
			name:   "framing regex",
			pairID: p.grpcPairID,
			query:  `regex(framing, "^(sse|ndjson)$")`,
			want:   []string{"s7_sse_no_flags", "s8_ndjson_no_flags"},
		},
		{
			name:   "flags presence matches messages with a flags byte",
			pairID: p.grpcPairID,
			query:  `flags:*`,
			want:   []string{"s1_grpc_req_proto", "s2_grpc_resp_gzip", "s3_grpcweb_resp_trailers", "s4_connect_req_eos", "s5_grpc_snappy_undecoded", "s6_grpc_inflate_error"},
		},
		{
			name:   "NOT flags presence matches messages without a flags byte",
			pairID: p.grpcPairID,
			query:  `NOT flags:*`,
			want:   []string{"s7_sse_no_flags", "s8_ndjson_no_flags"},
		},
		{
			name:   "flags exact equality excludes null",
			pairID: p.grpcPairID,
			query:  `flags = 0`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "flags range comparison excludes null",
			pairID: p.grpcPairID,
			query:  `flags >= 2`,
			want:   []string{"s3_grpcweb_resp_trailers", "s4_connect_req_eos"},
		},
		{
			name:   "flags less than comparison excludes null",
			pairID: p.grpcPairID,
			query:  `flags < 1`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "flags not equal combined with flags presence",
			pairID: p.grpcPairID,
			query:  `flags:* AND flags != 1`,
			want:   []string{"s1_grpc_req_proto", "s3_grpcweb_resp_trailers", "s4_connect_req_eos"},
		},
		{
			name:   "length zero payload",
			pairID: p.grpcPairID,
			query:  `length = 0`,
			want:   []string{"s4_connect_req_eos"},
		},
		{
			name:   "length greater than",
			pairID: p.grpcPairID,
			query:  `length > 30`,
			want:   []string{"s7_sse_no_flags", "s8_ndjson_no_flags"},
		},
		{
			name:   "compressed true",
			pairID: p.grpcPairID,
			query:  `compressed = true`,
			want:   []string{"s2_grpc_resp_gzip", "s5_grpc_snappy_undecoded", "s6_grpc_inflate_error"},
		},
		{
			name:   "compressed not true",
			pairID: p.grpcPairID,
			query:  `compressed != true`,
			want:   []string{"s1_grpc_req_proto", "s3_grpcweb_resp_trailers", "s4_connect_req_eos", "s7_sse_no_flags", "s8_ndjson_no_flags"},
		},
		{
			name:   "created_at range comparisons",
			pairID: p.grpcPairID,
			query:  `created_at >= "2026-05-10T12:00:02Z" AND created_at <= "2026-05-10T12:00:04Z"`,
			want:   []string{"s2_grpc_resp_gzip", "s3_grpcweb_resp_trailers", "s4_connect_req_eos"},
		},
		{
			name:   "created_at timestamp function syntax",
			pairID: p.grpcPairID,
			query:  `created_at = timestamp("2026-05-10T12:00:01Z")`,
			want:   []string{"s1_grpc_req_proto"},
		},
		{
			name:   "boolean combination with parentheses and NOT",
			pairID: p.grpcPairID,
			query:  `(framing = "grpc" OR framing = "connect") AND NOT compressed = true`,
			want:   []string{"s1_grpc_req_proto", "s4_connect_req_eos"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, page := p.getMessages(t, tc.pairID, "q="+url.QueryEscape(tc.query))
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
		f0 := uint8(0)
		if err := p.repo.InsertStreamMessage(&domain.StreamMessage{
			ID:         freshID,
			PairID:     p.grpcPairID,
			Direction:  domain.StreamDirectionResponse,
			Framing:    "grpc",
			Flags:      &f0,
			Payload:    testProtoLenField(1, "fresh_stream_token_7777"),
			Compressed: false,
			CreatedAt:  p.baseTime.Add(20 * time.Second),
			Metadata:   map[string]any{"source": "fresh_stream_meta"},
		}); err != nil {
			t.Fatalf("inserting fresh stream message: %v", err)
		}
		// Query immediately without waiting for the 250ms debounce timer.
		for _, q := range []string{
			`"fresh_stream_token_7777"`,
			`payload:"fresh_stream_token"`,
			`metadata:"fresh_stream_meta"`,
			`regex(payload, "fresh_stream_token_\\d+")`,
		} {
			w, page := p.getMessages(t, p.grpcPairID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != freshID {
				t.Fatalf("q=%q\nwanted:\n[%s]\ngot:\n%d %+v", q, freshID, w.Code, page.Items)
			}
		}
	})

	t.Run("should settle repeated-trigram queries without false positives", func(t *testing.T) {
		f0 := uint8(0)
		time.Sleep(2 * time.Millisecond)
		shortID := uuid.Must(uuid.NewV7())
		if err := p.repo.InsertStreamMessage(&domain.StreamMessage{
			ID:        shortID,
			PairID:    p.grpcPairID,
			Direction: domain.StreamDirectionRequest,
			Framing:   "grpc",
			Flags:     &f0,
			Payload:   testProtoLenField(1, "prefix zzzz suffix"),
			CreatedAt: p.baseTime.Add(21 * time.Second),
			Metadata:  map[string]any{},
		}); err != nil {
			t.Fatalf("inserting short run message: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		longID := uuid.Must(uuid.NewV7())
		if err := p.repo.InsertStreamMessage(&domain.StreamMessage{
			ID:        longID,
			PairID:    p.grpcPairID,
			Direction: domain.StreamDirectionRequest,
			Framing:   "grpc",
			Flags:     &f0,
			Payload:   testProtoLenField(1, "prefix zzzzzzzz suffix"),
			CreatedAt: p.baseTime.Add(22 * time.Second),
			Metadata:  map[string]any{},
		}); err != nil {
			t.Fatalf("inserting long run message: %v", err)
		}

		for _, q := range []string{`"zzzzzzzz"`, `payload:"zzzzzzzz"`} {
			w, page := p.getMessages(t, p.grpcPairID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != longID {
				t.Fatalf("q=%q\nwanted:\nonly [%s]\ngot:\n%d %+v", q, longID, w.Code, page.Items)
			}
		}
	})

	t.Run("should respect the 256 KB message payload indexing cap", func(t *testing.T) {
		time.Sleep(2 * time.Millisecond)
		bigID := uuid.Must(uuid.NewV7())
		f0 := uint8(0)
		bigText := "before_stream_cap_marker" + strings.Repeat("x", (256<<10)+64) + "after_stream_cap_marker"
		if err := p.repo.InsertStreamMessage(&domain.StreamMessage{
			ID:        bigID,
			PairID:    p.grpcPairID,
			Direction: domain.StreamDirectionResponse,
			Framing:   "grpc",
			Flags:     &f0,
			Payload:   testProtoLenField(1, bigText),
			CreatedAt: p.baseTime.Add(23 * time.Second),
			Metadata:  map[string]any{},
		}); err != nil {
			t.Fatalf("inserting oversized stream message: %v", err)
		}

		for _, q := range []string{`payload:"before_stream_cap_marker"`, `regex(payload, "before_stream_cap_\\w+")`} {
			w, page := p.getMessages(t, p.grpcPairID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != bigID {
				t.Fatalf("q=%q\nwanted:\n[%s]\ngot:\n%d %+v", q, bigID, w.Code, page.Items)
			}
		}
		for _, q := range []string{`payload:"after_stream_cap_marker"`, `regex(payload, "after_stream_cap_\\w+")`} {
			w, page := p.getMessages(t, p.grpcPairID, "q="+url.QueryEscape(q))
			if w.Code != http.StatusOK || len(page.Items) != 0 {
				t.Fatalf("q=%q\nwanted:\nempty\ngot:\n%d %+v", q, w.Code, page.Items)
			}
		}
	})

	t.Run("should decode protobuf for grpc-web, connect+proto, live pairs without response head, and UTF-8 for ndjson", func(t *testing.T) {
		f0 := uint8(0)
		cases := []struct {
			name      string
			reqCT     string
			respCT    string
			hasResp   bool
			direction string
			framing   string
			flags     *uint8
			payload   []byte
			query     string
		}{
			{
				name:      "grpc-web protobuf",
				reqCT:     "application/grpc-web+proto",
				respCT:    "application/grpc-web+proto",
				hasResp:   true,
				direction: domain.StreamDirectionResponse,
				framing:   "grpc-web",
				flags:     &f0,
				payload:   testProtoLenField(4, "grpcweb_proto_val"),
				query:     `regex(payload, "4:LEN \\{\"grpcweb_proto_\\w+")`,
			},
			{
				name:      "connect protobuf",
				reqCT:     "application/connect+proto",
				respCT:    "application/connect+proto",
				hasResp:   true,
				direction: domain.StreamDirectionRequest,
				framing:   "connect",
				flags:     &f0,
				payload:   testProtoLenField(5, "connect_proto_val"),
				query:     `payload:"connect_proto_val"`,
			},
			{
				name:      "live grpc response before response row stored",
				reqCT:     "application/grpc",
				hasResp:   false,
				direction: domain.StreamDirectionResponse,
				framing:   "grpc",
				flags:     &f0,
				payload:   testProtoLenField(1, "live_response_proto"),
				query:     `regex(payload, "1:LEN \\{\"live_response_\\w+")`,
			},
			{
				name:      "ndjson UTF-8 response",
				reqCT:     "application/json",
				respCT:    "application/x-ndjson",
				hasResp:   true,
				direction: domain.StreamDirectionResponse,
				framing:   "ndjson",
				flags:     nil,
				payload:   []byte(`{"event":"ndjson_dedicated_hit"}` + "\n"),
				query:     `payload:"ndjson_dedicated_hit"`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pairID := uuid.Must(uuid.NewV7())
				if err := p.repo.InsertRequest(&domain.ProxyRequest{
					ID:          pairID,
					Scheme:      "https",
					Method:      "POST",
					Host:        "stream.test",
					Path:        "/call",
					Raw:         []byte("POST /call HTTP/2\r\n:authority: stream.test\r\ncontent-type: " + tc.reqCT + "\r\n\r\n"),
					Metadata:    map[string]any{},
					RequestedAt: p.baseTime,
				}); err != nil {
					t.Fatalf("inserting request: %v", err)
				}
				if tc.hasResp {
					if err := p.repo.InsertResponse(&domain.ProxyResponse{
						ID:          pairID,
						Status:      "200 OK",
						StatusCode:  200,
						ContentType: tc.respCT,
						Raw:         []byte("HTTP/2 200\r\ncontent-type: " + tc.respCT + "\r\n\r\n"),
						Metadata:    map[string]any{},
						RespondedAt: p.baseTime.Add(time.Second),
					}); err != nil {
						t.Fatalf("inserting response: %v", err)
					}
				}
				msgID := uuid.Must(uuid.NewV7())
				if err := p.repo.InsertStreamMessage(&domain.StreamMessage{
					ID:        msgID,
					PairID:    pairID,
					Direction: tc.direction,
					Framing:   tc.framing,
					Flags:     tc.flags,
					Payload:   tc.payload,
					CreatedAt: p.baseTime.Add(2 * time.Second),
					Metadata:  map[string]any{},
				}); err != nil {
					t.Fatalf("inserting stream message: %v", err)
				}
				w, page := p.getMessages(t, pairID, "q="+url.QueryEscape(tc.query))
				if w.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != msgID {
					t.Fatalf("q=%q\nwanted:\n[%s]\ngot:\n%d %+v", tc.query, msgID, w.Code, page.Items)
				}
			})
		}
	})
}

func TestStreamMessageQueryErrorsAndScopeValidation(t *testing.T) {
	p := setupStreamQueryProject(t)
	noProjectServer := newTestServer(&marasi.Proxy{}, func() {})

	invalidCases := []struct {
		name         string
		query        string
		wantPosition int
	}{
		{name: "unknown traffic field in stream_message scope", query: `host = "example.com"`, wantPosition: 1},
		{name: "unknown websocket field opcode", query: `opcode = "text"`, wantPosition: 1},
		{name: "unknown websocket field frame_count", query: `frame_count = 1`, wantPosition: 1},
		{name: "unknown websocket field is_binary", query: `is_binary = true`, wantPosition: 1},
		{name: "bare text shorter than 3 chars", query: `"ab"`, wantPosition: 1},
		{name: "payload shorter than 3 chars", query: `payload:"ab"`, wantPosition: 9},
		{name: "metadata shorter than 3 chars", query: `metadata:"ab"`, wantPosition: 10},
		{name: "regex on payload without 3-char literal", query: `regex(payload, "\\d{5}")`, wantPosition: 16},
		{name: "regex invalid syntax", query: `regex(framing, "[unclosed")`, wantPosition: 16},
		{name: "regex on metadata without key", query: `regex(metadata, "foo")`, wantPosition: 7},
		{name: "regex on unsupported field flags", query: `regex(flags, "1")`, wantPosition: 7},
		{name: "boolean rejects quoted string", query: `compressed = "true"`, wantPosition: 14},
		{name: "boolean rejects integer", query: `compressed = 1`, wantPosition: 14},
		{name: "boolean rejects range operator", query: `compressed > true`, wantPosition: 1},
		{name: "flags rejects string", query: `flags = "zero"`, wantPosition: 9},
		{name: "flags colon requires star", query: `flags:0`, wantPosition: 1},
		{name: "length rejects float", query: `length = 1.5`, wantPosition: 10},
		{name: "created_at rejects invalid timestamp", query: `created_at > "not-a-date"`, wantPosition: 14},
		{name: "payload rejects equals", query: `payload = "abc"`, wantPosition: 1},
		{name: "direction rejects colon", query: `direction:"request"`, wantPosition: 1},
		{name: "framing rejects colon", query: `framing:"grpc"`, wantPosition: 1},
		{name: "framing rejects range operator", query: `framing > "a"`, wantPosition: 1},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			escaped := url.QueryEscape(tc.query)
			listResp, _ := p.getMessages(t, p.grpcPairID, "q="+escaped)
			if listResp.Code != http.StatusBadRequest {
				t.Fatalf("GET /stream/{id}/message?q=%s\nwanted:\n400\ngot:\n%d %s", tc.query, listResp.Code, listResp.Body)
			}
			var decoded invalidQuery
			if err := json.Unmarshal(listResp.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("decoding error body %q: %v", listResp.Body.String(), err)
			}
			if decoded.Error != "invalid_query" || decoded.Message == "" || decoded.Position != tc.wantPosition {
				t.Fatalf("q=%q\nwanted:\ninvalid_query at position %d\ngot:\n%+v", tc.query, tc.wantPosition, decoded)
			}

			// GET /traffic/query?scope=stream_message must return the exact same 400 body,
			// with or without an open project.
			for label, srv := range map[string]*Server{"open": p.server, "no_project": noProjectServer} {
				valResp := httptest.NewRecorder()
				srv.ServeHTTP(valResp, httptest.NewRequest(http.MethodGet, "/traffic/query?scope=stream_message&q="+escaped, nil))
				if valResp.Code != http.StatusBadRequest || valResp.Body.String() != listResp.Body.String() {
					t.Fatalf("GET /traffic/query (%s) q=%q\nwanted:\n400 %s\ngot:\n%d %s", label, tc.query, listResp.Body, valResp.Code, valResp.Body)
				}
			}
		})
	}

	t.Run("should validate valid stream_message queries with no project open", func(t *testing.T) {
		for _, valid := range []string{
			"",
			`direction = "request" AND framing = "grpc"`,
			`framing = "grpc*" AND flags:* AND flags >= 1`,
			`NOT flags:* AND regex(framing, "^(sse|ndjson)$")`,
			`payload:"hello" AND regex(payload, "token=\\w+")`,
			`metadata.encoding:* AND regex(metadata.encoding, "^gzip$")`,
			`length > 0 AND compressed = false`,
			`created_at >= "2026-05-10T12:00:00Z"`,
		} {
			w := httptest.NewRecorder()
			noProjectServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/traffic/query?scope=stream_message&q="+url.QueryEscape(valid), nil))
			if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
				t.Fatalf("q=%q\nwanted:\n204 empty\ngot:\n%d %s", valid, w.Code, w.Body)
			}
		}
	})

	t.Run("should reject traffic-only params on scope=stream_message", func(t *testing.T) {
		for _, rawURL := range []string{
			"/traffic/query?scope=stream_message&exclude=image/*",
			"/traffic/query?scope=stream_message&order_by=length+desc",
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
