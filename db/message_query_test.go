package db

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestWebSocketMessageQueryRegexSoundnessAndRepeatedTrigrams(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()

	base := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	reqID := uuid.Must(uuid.NewV7())
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID:          reqID,
		Scheme:      "https",
		Method:      "GET",
		Host:        "ws.sound.test",
		Path:        "/feed",
		Raw:         []byte("GET /feed HTTP/1.1\r\nHost: ws.sound.test\r\nUpgrade: websocket\r\n\r\n"),
		Metadata:    map[string]any{},
		RequestedAt: base,
	}); err != nil {
		t.Fatalf("inserting request: %v", err)
	}
	connID := uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID:        connID,
		RequestID: reqID,
		State:     "open",
		Transport: "wss",
		Host:      "ws.sound.test",
		Path:      "/feed",
		StartedAt: base,
	}); err != nil {
		t.Fatalf("inserting connection: %v", err)
	}

	corpus := []struct {
		name     string
		payload  []byte
		isBinary bool
	}{
		{name: "json_card", payload: []byte(`{"card":"card=4111111111111111","user":"alice"}`)},
		{name: "json_card_upper", payload: []byte(`{"card":"CARD=4111111111111111","user":"ALICE"}`)},
		{name: "token_hex", payload: []byte("auth token=deadbeef01 ok")},
		{name: "token_short", payload: []byte("auth token=zz not hex")},
		{name: "binary_utf8", payload: []byte("binary payload token=cafe1234 end"), isBinary: true},
		{name: "binary_opaque", payload: []byte{0x00, 't', 'o', 'k', 'e', 'n', '=', 'a', 'b', 'c', 'd', 0xff}, isBinary: true},
		{name: "unicode_repeat", payload: []byte("café éééééé trailing")},
		{name: "unicode_short", payload: []byte("café ééé trailing")},
	}

	idsByName := make(map[string]uuid.UUID, len(corpus))
	textByID := make(map[uuid.UUID]string, len(corpus))
	for i, item := range corpus {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		opcode := 1
		if item.isBinary {
			opcode = 2
		}
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID:           id,
			ConnectionID: connID,
			Direction:    "server",
			Opcode:       opcode,
			FrameCount:   1,
			IsBinary:     item.isBinary,
			Payload:      item.payload,
			CreatedAt:    base.Add(time.Duration(i+1) * time.Second),
			Metadata:     map[string]any{},
		}); err != nil {
			t.Fatalf("inserting message %s: %v", item.name, err)
		}
		idsByName[item.name] = id
		if indexed, ok := webSocketMessageIndexPayload(item.payload).(string); ok {
			textByID[id] = indexed
		}
	}

	patterns := []string{
		`card=\d{16}`,
		`(?i)card=\d{16}`,
		`token=[0-9a-f]{8}`,
		`(card=|token=)[0-9a-f]+`,
		`^binary payload`,
		`café é{6}`,
		`(?i)alice`,
	}

	for _, pattern := range patterns {
		t.Run("regex soundness "+pattern, func(t *testing.T) {
			re := regexp.MustCompile(pattern)
			var want []uuid.UUID
			for _, item := range corpus {
				id := idsByName[item.name]
				text, ok := textByID[id]
				if ok && re.MatchString(text) {
					want = append(want, id)
				}
			}
			// QueryMessages returns newest-first, so reverse corpus order.
			slices.Reverse(want)

			quoted := strings.ReplaceAll(pattern, `\`, `\\`)
			page, err := repo.QueryMessages(connID, domain.WebSocketMessageQuery{
				Text:  `regex(payload, "` + quoted + `")`,
				Limit: 100,
			})
			if err != nil {
				t.Fatalf("QueryMessages(%q): %v", pattern, err)
			}
			got := make([]uuid.UUID, len(page.Items))
			for i, msg := range page.Items {
				got[i] = msg.ID
			}
			if !slices.Equal(got, want) {
				t.Fatalf("pattern %q\nwanted:\n%v\ngot:\n%v", pattern, want, got)
			}
		})
	}

	t.Run("should settle non-ASCII repeated trigrams via FTS5 fallback", func(t *testing.T) {
		page, err := repo.QueryMessages(connID, domain.WebSocketMessageQuery{
			Text:  `payload:"éééééé"`,
			Limit: 100,
		})
		if err != nil {
			t.Fatalf("QueryMessages non-ASCII repeated trigram: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].ID != idsByName["unicode_repeat"] {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%+v", idsByName["unicode_repeat"], page.Items)
		}
	})
}

func TestValidateWebSocketMessageQueryGuards(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		query    string
		contains string
		position int
	}{
		{
			name:     "over length cap",
			query:    strings.Repeat(" ", maxQueryLength) + `direction = "client"`,
			contains: "query is longer than",
			position: 1,
		},
		{
			name:     "over nesting depth cap",
			query:    strings.Repeat(`"abc" AND `, maxQueryDepth) + `"abc"`,
			contains: "query nests more than",
			position: 1,
		},
		{
			name:     "invalid escape in regex string",
			query:    `regex(payload, "tok\d+")`,
			contains: `invalid escape \d`,
			position: 20,
		},
		{
			name:     "backspace escape rejected in regex",
			query:    `regex(payload, "token\b")`,
			contains: `\b in a quoted string is a backspace`,
			position: 16,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWebSocketMessageQuery(tc.query)
			var qErr *domain.QueryError
			if !errors.As(err, &qErr) {
				t.Fatalf("\nwanted:\n*domain.QueryError\ngot:\n%T %v", err, err)
			}
			if !strings.Contains(qErr.Message, tc.contains) || qErr.Position != tc.position {
				t.Fatalf("\nwanted:\nmessage containing %q at %d\ngot:\n%q at %d", tc.contains, tc.position, qErr.Message, qErr.Position)
			}
		})
	}
}

func protoLenField(fieldNum byte, s string) []byte {
	out := []byte{(fieldNum << 3) | 2}
	n := len(s)
	for n >= 0x80 {
		out = append(out, byte(n)|0x80)
		n >>= 7
	}
	out = append(out, byte(n))
	return append(out, s...)
}

func TestStreamMessageQueryRegexSoundnessAndRepeatedTrigrams(t *testing.T) {
	t.Parallel()
	repo, teardown := setupTestDB(t)
	defer teardown()

	base := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	pairID := uuid.Must(uuid.NewV7())
	reqRaw := []byte("POST /demo.Service/Stream HTTP/2\r\n:authority: grpc.sound.test\r\ncontent-type: application/grpc\r\n\r\n")
	respRaw := []byte("HTTP/2 200\r\ncontent-type: application/grpc\r\n\r\n")
	if err := repo.InsertRequest(&domain.ProxyRequest{
		ID:          pairID,
		Scheme:      "https",
		Method:      "POST",
		Host:        "grpc.sound.test",
		Path:        "/demo.Service/Stream",
		Raw:         reqRaw,
		Metadata:    map[string]any{},
		RequestedAt: base,
	}); err != nil {
		t.Fatalf("inserting request: %v", err)
	}
	if err := repo.InsertResponse(&domain.ProxyResponse{
		ID:          pairID,
		Status:      "200 OK",
		StatusCode:  200,
		ContentType: "application/grpc",
		Raw:         respRaw,
		Metadata:    map[string]any{},
		RespondedAt: base.Add(time.Second),
	}); err != nil {
		t.Fatalf("inserting response: %v", err)
	}

	flag0 := uint8(0)
	flag1 := uint8(1)
	corpus := []struct {
		name       string
		direction  string
		framing    string
		flags      *uint8
		compressed bool
		payload    []byte
		metadata   map[string]any
	}{
		{
			name:      "proto_card",
			direction: domain.StreamDirectionRequest,
			framing:   "grpc",
			flags:     &flag0,
			payload:   protoLenField(1, "card=4111111111111111 alice"),
			metadata:  map[string]any{},
		},
		{
			name:      "proto_card_upper",
			direction: domain.StreamDirectionResponse,
			framing:   "grpc",
			flags:     &flag0,
			payload:   protoLenField(1, "CARD=4111111111111111 ALICE"),
			metadata:  map[string]any{},
		},
		{
			name:       "proto_gzip_decoded",
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc",
			flags:      &flag1,
			compressed: true,
			payload:    protoLenField(2, "token=deadbeef01"),
			metadata:   map[string]any{"encoding": "gzip"},
		},
		{
			name:       "proto_snappy_undecoded",
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc",
			flags:      &flag1,
			compressed: true,
			payload:    protoLenField(2, "token=deadbeef99"),
			metadata:   map[string]any{"encoding": "snappy"},
		},
		{
			name:       "proto_inflate_error",
			direction:  domain.StreamDirectionResponse,
			framing:    "grpc",
			flags:      &flag1,
			compressed: true,
			payload:    protoLenField(2, "token=deadbeef88"),
			metadata:   map[string]any{"encoding": "gzip", "inflate_error": "corrupt stream"},
		},
		{
			name:      "proto_unicode_repeat",
			direction: domain.StreamDirectionRequest,
			framing:   "grpc",
			flags:     &flag0,
			payload:   protoLenField(1, "café éééééé trailing"),
			metadata:  map[string]any{},
		},
		{
			name:      "proto_unicode_short",
			direction: domain.StreamDirectionRequest,
			framing:   "grpc",
			flags:     &flag0,
			payload:   protoLenField(1, "café ééé trailing"),
			metadata:  map[string]any{},
		},
	}

	idsByName := make(map[string]uuid.UUID, len(corpus))
	textByID := make(map[uuid.UUID]string, len(corpus))
	for i, item := range corpus {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertStreamMessage(&domain.StreamMessage{
			ID:         id,
			PairID:     pairID,
			Direction:  item.direction,
			Framing:    item.framing,
			Flags:      item.flags,
			Payload:    item.payload,
			Compressed: item.compressed,
			CreatedAt:  base.Add(time.Duration(i+1) * time.Second),
			Metadata:   item.metadata,
		}); err != nil {
			t.Fatalf("inserting stream message %s: %v", item.name, err)
		}
		idsByName[item.name] = id
		if indexed, ok := streamMessageIndexPayload("application/grpc", item.payload, item.compressed, item.metadata).(string); ok {
			textByID[id] = indexed
		}
	}

	patterns := []string{
		`card=\d{16}`,
		`(?i)card=\d{16}`,
		`token=[0-9a-f]{10}`,
		`1:LEN \{"card=\d{16}`,
		`2:LEN \{"token=[0-9a-f]+`,
		`(card=|token=)[0-9a-f]+`,
		`café é{6}`,
		`(?i)alice`,
	}

	for _, pattern := range patterns {
		t.Run("regex soundness "+pattern, func(t *testing.T) {
			re := regexp.MustCompile(pattern)
			var want []uuid.UUID
			for _, item := range corpus {
				id := idsByName[item.name]
				text, ok := textByID[id]
				if ok && re.MatchString(text) {
					want = append(want, id)
				}
			}
			// QueryStreamMessages returns oldest-first (matching corpus insertion order).
			quoted := strings.ReplaceAll(strings.ReplaceAll(pattern, `\`, `\\`), `"`, `\"`)
			page, err := repo.QueryStreamMessages(pairID, domain.StreamMessageQuery{
				Text:  `regex(payload, "` + quoted + `")`,
				Limit: 100,
			})
			if err != nil {
				t.Fatalf("QueryStreamMessages(%q): %v", pattern, err)
			}
			got := make([]uuid.UUID, len(page.Items))
			for i, msg := range page.Items {
				got[i] = msg.ID
			}
			if !slices.Equal(got, want) {
				t.Fatalf("pattern %q\nwanted:\n%v\ngot:\n%v", pattern, want, got)
			}
		})
	}

	t.Run("should settle non-ASCII repeated trigrams via FTS5 fallback", func(t *testing.T) {
		page, err := repo.QueryStreamMessages(pairID, domain.StreamMessageQuery{
			Text:  `payload:"éééééé"`,
			Limit: 100,
		})
		if err != nil {
			t.Fatalf("QueryStreamMessages non-ASCII repeated trigram: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].ID != idsByName["proto_unicode_repeat"] {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%+v", idsByName["proto_unicode_repeat"], page.Items)
		}
	})
}

func TestValidateStreamMessageQueryGuards(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		query    string
		contains string
		position int
	}{
		{
			name:     "over length cap",
			query:    strings.Repeat(" ", maxQueryLength) + `direction = "request"`,
			contains: "query is longer than",
			position: 1,
		},
		{
			name:     "over nesting depth cap",
			query:    strings.Repeat(`"abc" AND `, maxQueryDepth) + `"abc"`,
			contains: "query nests more than",
			position: 1,
		},
		{
			name:     "invalid escape in regex string",
			query:    `regex(payload, "tok\d+")`,
			contains: `invalid escape \d`,
			position: 20,
		},
		{
			name:     "backspace escape rejected in regex",
			query:    `regex(payload, "token\b")`,
			contains: `\b in a quoted string is a backspace`,
			position: 16,
		},
		{
			name:     "flags colon requires star",
			query:    `flags:1`,
			contains: "operator : on flags takes only *",
			position: 1,
		},
		{
			name:     "websocket-only field rejected in stream_message scope",
			query:    `opcode = "text"`,
			contains: `unknown field "opcode"`,
			position: 1,
		},
		{
			name:     "regex on unsupported field names framing",
			query:    `regex(flags, "1")`,
			contains: "payload, direction, framing, or a metadata key",
			position: 7,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateStreamMessageQuery(tc.query)
			var qErr *domain.QueryError
			if !errors.As(err, &qErr) {
				t.Fatalf("\nwanted:\n*domain.QueryError\ngot:\n%T %v", err, err)
			}
			if !strings.Contains(qErr.Message, tc.contains) || qErr.Position != tc.position {
				t.Fatalf("\nwanted:\nmessage containing %q at %d\ngot:\n%q at %d", tc.contains, tc.position, qErr.Message, qErr.Position)
			}
		})
	}
}
