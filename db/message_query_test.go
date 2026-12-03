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
