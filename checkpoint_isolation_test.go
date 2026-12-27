package marasi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestCheckpointIsolation(t *testing.T) {
	t.Parallel()

	t.Run("should run Checkpoint predicates without any extension in LoadedExtensions", func(t *testing.T) {
		proxy, err := New(WithCheckpoint(domain.CheckpointConfig{
			Enabled:    true,
			LuaContent: `function interceptRequest(req) return req:path() == "/hold" end`,
		}))
		if err != nil {
			t.Fatalf("creating proxy: %v", err)
		}
		if len(proxy.LoadedExtensions()) != 0 {
			t.Fatalf("\nwanted:\n0 extensions\ngot:\n%d", len(proxy.LoadedExtensions()))
		}

		// Non-matching request passes without holding.
		passPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/pass", nil))
		if err := SetupRequestModifier(proxy, passPair); err != nil {
			t.Fatal(err)
		}
		if err := CheckpointRequestModifier(proxy, passPair); err != nil {
			t.Fatalf("CheckpointRequestModifier on /pass: %v", err)
		}
		if passPair.Dropped() {
			t.Fatal("\nwanted:\nnon-matching request not dropped\ngot:\ndropped=true")
		}

		// Matching request is held until forwarded.
		held := make(chan domain.CheckpointItem, 1)
		proxy.OnIntercept = func(item domain.CheckpointItem) error {
			held <- item
			return nil
		}
		holdPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/hold", nil))
		if err := SetupRequestModifier(proxy, holdPair); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- CheckpointRequestModifier(proxy, holdPair)
		}()
		item := awaitValue(t, held, "expected /hold request to be held by Checkpoint")
		if err := proxy.ForwardCheckpoint(item.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding held request: %v", err)
		}
		if err := awaitValue(t, done, "expected modifier to return after forward"); err != nil {
			t.Fatalf("modifier error: %v", err)
		}
	})

	t.Run("should keep manual switches working when script is untrusted or errored, and skip all when disabled", func(t *testing.T) {
		for _, mode := range []string{"untrusted", "script_error"} {
			t.Run(mode, func(t *testing.T) {
				rt := extensions.NewCheckpointRuntime(domain.CheckpointConfig{
					Enabled:    true,
					LuaContent: `function interceptRequest(req) return true end`,
				})
				if mode == "untrusted" {
					rt.SetUntrusted()
				} else {
					rt.SetScriptError("syntax error")
				}
				proxy, err := New(WithCheckpointRuntime(rt))
				if err != nil {
					t.Fatal(err)
				}

				// Without manual switch, predicate evaluates false.
				pair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
				if err := SetupRequestModifier(proxy, pair); err != nil {
					t.Fatal(err)
				}
				if err := CheckpointRequestModifier(proxy, pair); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if shouldInterceptWebSocketMessage(proxy, &marasiws.Message{}) {
					t.Fatal("\nwanted:\nws predicate false when quarantined\ngot:\ntrue")
				}
				if shouldInterceptStreamMessage(proxy, &stream.LiveMessage{}) {
					t.Fatal("\nwanted:\nstream predicate false when quarantined\ngot:\ntrue")
				}

				// Manual switches STILL hold!
				proxy.SetIntercept(true)
				proxy.SetWebSocketIntercept(true)
				proxy.SetStreamIntercept(true)
				if !shouldInterceptWebSocketMessage(proxy, &marasiws.Message{}) {
					t.Fatal("\nwanted:\nmanual websocket_intercept true when quarantined\ngot:\nfalse")
				}
				if !shouldInterceptStreamMessage(proxy, &stream.LiveMessage{}) {
					t.Fatal("\nwanted:\nmanual stream_intercept true when quarantined\ngot:\nfalse")
				}
				if !shouldInterceptTrailers(proxy) {
					t.Fatal("\nwanted:\nmanual stream_intercept trailers true when quarantined\ngot:\nfalse")
				}

				held := make(chan domain.CheckpointItem, 1)
				proxy.OnIntercept = func(item domain.CheckpointItem) error {
					held <- item
					return nil
				}
				holdPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
				if err := SetupRequestModifier(proxy, holdPair); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- CheckpointRequestModifier(proxy, holdPair) }()
				item := awaitValue(t, held, "manual HTTP intercept must hold when script is quarantined")
				if err := proxy.ForwardCheckpoint(item.ID, CheckpointForward{}); err != nil {
					t.Fatal(err)
				}
				if err := awaitValue(t, done, "modifier should finish"); err != nil {
					t.Fatal(err)
				}
			})
		}

		// Disabled checkpoint skips manual switches too.
		proxy, err := New(WithCheckpoint(domain.CheckpointConfig{
			Enabled:    false,
			LuaContent: `function interceptRequest(req) return true end`,
		}))
		if err != nil {
			t.Fatal(err)
		}
		proxy.SetIntercept(true)
		proxy.SetWebSocketIntercept(true)
		proxy.SetStreamIntercept(true)
		pair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
		if err := SetupRequestModifier(proxy, pair); err != nil {
			t.Fatal(err)
		}
		if err := CheckpointRequestModifier(proxy, pair); err != nil {
			t.Fatal(err)
		}
		if shouldInterceptWebSocketMessage(proxy, &marasiws.Message{}) {
			t.Fatal("\nwanted:\ndisabled checkpoint to skip websocket_intercept\ngot:\ntrue")
		}
		if shouldInterceptStreamMessage(proxy, &stream.LiveMessage{}) {
			t.Fatal("\nwanted:\ndisabled checkpoint to skip stream_intercept\ngot:\ntrue")
		}
		if shouldInterceptTrailers(proxy) {
			t.Fatal("\nwanted:\ndisabled checkpoint to skip trailers\ngot:\ntrue")
		}
	})

	t.Run("should fail closed on predicate budget timeout and fail open on runtime error without extension_id", func(t *testing.T) {
		repo := newTestRepository(t)
		t.Cleanup(func() { repo.Close() })

		// 1. Timeout fails closed (drops request, response, ws, stream).
		rt := extensions.NewCheckpointRuntime(domain.CheckpointConfig{
			Enabled: true,
			LuaContent: `
				function interceptRequest(req) while true do end end
				function interceptResponse(res) while true do end end
				function interceptWebSocketMessage(msg) while true do end end
				function interceptStreamMessage(msg) while true do end end
			`,
		})
		rt.Budget = 40 * time.Millisecond
		if err := rt.Load(context.Background()); err != nil {
			t.Fatal(err)
		}
		proxy, err := New(WithCheckpointRuntime(rt), WithLogRepository(repo))
		if err != nil {
			t.Fatal(err)
		}

		reqPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
		if err := SetupRequestModifier(proxy, reqPair); err != nil {
			t.Fatal(err)
		}
		if err := CheckpointRequestModifier(proxy, reqPair); err != nil {
			t.Fatal(err)
		}
		if !reqPair.Dropped() {
			t.Fatal("\nwanted:\ntimed-out interceptRequest dropped\ngot:\ndropped=false")
		}

		res := &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    httptest.NewRequest(http.MethodGet, "https://example.com/", nil),
		}
		resPair := newResponsePair(res)
		if err := CheckpointResponseModifier(proxy, resPair); err != nil {
			t.Fatal(err)
		}
		if !resPair.Dropped() {
			t.Fatal("\nwanted:\ntimed-out interceptResponse dropped\ngot:\ndropped=false")
		}

		wsMsg := &marasiws.Message{ID: uuid.New()}
		if shouldInterceptWebSocketMessage(proxy, wsMsg) || !wsMsg.Dropped {
			t.Fatal("\nwanted:\ntimed-out interceptWebSocketMessage dropped\ngot:\nnot dropped")
		}

		streamMsg := &stream.LiveMessage{ID: uuid.New()}
		if shouldInterceptStreamMessage(proxy, streamMsg) || !streamMsg.Dropped {
			t.Fatal("\nwanted:\ntimed-out interceptStreamMessage dropped\ngot:\nnot dropped")
		}

		// 2. Runtime error (e.g. calling forbidden marasi:builder) fails open, mutates nothing, logs with nil extension_id.
		if err := rt.Reload(context.Background(), `function interceptRequest(req) marasi:builder(); return true end`); err != nil {
			t.Fatal(err)
		}
		errPair := NewTestPair(httptest.NewRequest(http.MethodPost, "https://example.com/safe", bytes.NewBufferString("keep")))
		if err := SetupRequestModifier(proxy, errPair); err != nil {
			t.Fatal(err)
		}
		if err := CheckpointRequestModifier(proxy, errPair); err != nil {
			t.Fatal(err)
		}
		if errPair.Dropped() {
			t.Fatal("\nwanted:\nordinary Lua runtime error to fail open\ngot:\ndropped=true")
		}

		close(proxy.DBWriteChannel)
		proxy.WriteToDB()
		logs, err := repo.GetLogs()
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) == 0 {
			t.Fatal("\nwanted:\npersisted Checkpoint error logs\ngot:\n0 logs")
		}
		for _, entry := range logs {
			if entry.ExtensionID != nil {
				t.Fatalf("\nwanted:\nnil ExtensionID on Checkpoint log\ngot:\n%v", entry.ExtensionID)
			}
		}
	})
}
