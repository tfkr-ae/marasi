package marasi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/scope"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func newPackagedHooksTestProxy(t *testing.T, pkgID, hooksLua string, hooks []domain.ExtensionHook, granted []domain.ExtensionPermission) (*Proxy, *extensions.Runtime, func() []*domain.Log) {
	t.Helper()
	var (
		mu   sync.Mutex
		logs []*domain.Log
	)
	proxy := &Proxy{
		Scope:                scope.NewMemory(),
		Extensions:           make([]*extensions.Runtime, 0),
		DBWriteChannel:       make(chan any, 64),
		checkpoint:           newCheckpointState(),
		WebSocketInterceptor: marasiws.NewInterceptor(),
	}

	pkgIDCopy := pkgID
	hooksCopy := hooksLua
	ext := &domain.Extension{
		ID:        uuid.Must(uuid.NewV7()),
		PackageID: &pkgIDCopy,
		Name:      "Test Packaged Extension",
		HooksLua:  &hooksCopy,
		Enabled:   true,
	}
	rt := &extensions.Runtime{Data: ext}
	rt.SetParentExecutionContext(context.Background())
	t.Cleanup(rt.UnloadVM)

	if err := rt.PreparePackage(context.Background(), proxy, nil, extensions.PackageSpec{
		PackageID:          pkgID,
		HooksLua:           &hooksCopy,
		Index:              &domain.ExtensionIndex{Hooks: hooks, Routes: map[string]domain.ExtensionIndexRoute{}},
		Permissions:        granted,
		GrantedPermissions: granted,
	}); err != nil {
		t.Fatalf("PreparePackage: %v", err)
	}
	proxy.Extensions = append(proxy.Extensions, rt)

	getLogs := func() []*domain.Log {
		mu.Lock()
		defer mu.Unlock()
		for {
			select {
			case item := <-proxy.DBWriteChannel:
				if entry, ok := item.(*domain.Log); ok {
					copied := *entry
					logs = append(logs, &copied)
				}
			default:
				return append([]*domain.Log(nil), logs...)
			}
		}
	}
	return proxy, rt, getLogs
}

func TestPackagedHooks_TimeoutAndInterruptSemantics(t *testing.T) {
	t.Parallel()

	allHooks := []domain.ExtensionHook{"request", "response", "stream_message", "ws_message"}

	t.Run("should fail open and log alert on timeout when holding only hooks:read", func(t *testing.T) {
		hooksLua := `
return {
	request = function(req) pcall(function() while true do end end) end,
	response = function(res) while true do end end,
	ws_message = function(msg) while true do end end,
	stream_message = function(msg) while true do end end,
}
`
		proxy, rt, getLogs := newPackagedHooksTestProxy(t, "tfkr/read-timeout", hooksLua, allHooks, []domain.ExtensionPermission{
			domain.PermissionHooksRead,
		})
		rt.SetHooksBudget(30 * time.Millisecond)

		// 1. Request
		reqPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/a", nil))
		if err := ExtensionsRequestModifier(proxy, reqPair); err != nil {
			t.Fatalf("ExtensionsRequestModifier: %v", err)
		}
		if reqPair.Dropped() {
			t.Fatal("wanted hooks:read timeout on request to fail open (not drop)")
		}

		// 2. Response
		res := testResponse("ok")
		res.Request = httptest.NewRequest(http.MethodGet, "https://example.com/a", nil)
		resPair := newResponsePair(res)
		if err := ExtensionsResponseModifier(proxy, resPair); err != nil {
			t.Fatalf("ExtensionsResponseModifier: %v", err)
		}
		if resPair.Dropped() {
			t.Fatal("wanted hooks:read timeout on response to fail open (not drop)")
		}

		// 3. WebSocket message
		wsMsg := &marasiws.Message{ID: uuid.New(), Opcode: 1, Payload: []byte("hi")}
		processWebSocketMessageExtensions(proxy, wsMsg)
		if wsMsg.Dropped {
			t.Fatal("wanted hooks:read timeout on ws_message to fail open (not drop)")
		}

		// 4. Stream message
		streamMsg := &stream.LiveMessage{ID: uuid.New(), Framing: stream.FramingSSE, Payload: []byte("ev"), Metadata: map[string]any{}}
		processStreamMessageExtensions(proxy, uuid.Nil, streamMsg)
		if streamMsg.Dropped {
			t.Fatal("wanted hooks:read timeout on stream_message to fail open (not drop)")
		}

		logs := getLogs()
		if len(logs) < 4 {
			t.Fatalf("wanted at least 4 ERROR alert logs, got %d", len(logs))
		}
		for _, entry := range logs {
			if entry.Level != "ERROR" || !strings.Contains(entry.Message, "interrupted") {
				t.Errorf("wanted ERROR interrupted alert log, got %s: %q", entry.Level, entry.Message)
			}
		}
	})

	t.Run("should fail closed (drop) and log alert on timeout when holding hooks:write", func(t *testing.T) {
		hooksLua := `
return {
	request = function(req) pcall(function() while true do end end) end,
	response = function(res) while true do end end,
	ws_message = function(msg) while true do end end,
	stream_message = function(msg) while true do end end,
}
`
		proxy, rt, getLogs := newPackagedHooksTestProxy(t, "tfkr/write-timeout", hooksLua, allHooks, []domain.ExtensionPermission{
			domain.PermissionHooksWrite,
		})
		rt.SetHooksBudget(30 * time.Millisecond)

		// 1. Request
		reqPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/a", nil))
		if err := ExtensionsRequestModifier(proxy, reqPair); err != nil {
			t.Fatalf("ExtensionsRequestModifier: %v", err)
		}
		if !reqPair.Dropped() {
			t.Fatal("wanted hooks:write timeout on request to fail closed (drop)")
		}

		// 2. Response
		res := testResponse("ok")
		res.Request = httptest.NewRequest(http.MethodGet, "https://example.com/a", nil)
		resPair := newResponsePair(res)
		if err := ExtensionsResponseModifier(proxy, resPair); err != nil {
			t.Fatalf("ExtensionsResponseModifier: %v", err)
		}
		if !resPair.Dropped() {
			t.Fatal("wanted hooks:write timeout on response to fail closed (drop)")
		}

		// 3. WebSocket message
		wsMsg := &marasiws.Message{ID: uuid.New(), Opcode: 1, Payload: []byte("hi")}
		processWebSocketMessageExtensions(proxy, wsMsg)
		if !wsMsg.Dropped {
			t.Fatal("wanted hooks:write timeout on ws_message to fail closed (drop)")
		}

		// 4. Stream message
		streamMsg := &stream.LiveMessage{ID: uuid.New(), Framing: stream.FramingSSE, Payload: []byte("ev"), Metadata: map[string]any{}}
		processStreamMessageExtensions(proxy, uuid.Nil, streamMsg)
		if !streamMsg.Dropped {
			t.Fatal("wanted hooks:write timeout on stream_message to fail closed (drop)")
		}

		logs := getLogs()
		if len(logs) < 4 {
			t.Fatalf("wanted at least 4 ERROR alert logs, got %d", len(logs))
		}
	})

	t.Run("should fail open on context cancel under hooks:read and fail closed under hooks:write", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			perm       domain.ExtensionPermission
			wantDrop   bool
			cancelKind string
		}{
			{name: "hooks:read request cancel", perm: domain.PermissionHooksRead, wantDrop: false, cancelKind: "request"},
			{name: "hooks:read exec cancel", perm: domain.PermissionHooksRead, wantDrop: false, cancelKind: "exec"},
			{name: "hooks:write request cancel", perm: domain.PermissionHooksWrite, wantDrop: true, cancelKind: "request"},
			{name: "hooks:write exec cancel", perm: domain.PermissionHooksWrite, wantDrop: true, cancelKind: "exec"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hooksLua := `
return {
	request = function(req)
		print("entered")
		while true do end
	end,
}
`
				proxy, rt, _ := newPackagedHooksTestProxy(t, "tfkr/cancel-test", hooksLua, []domain.ExtensionHook{"request"}, []domain.ExtensionPermission{tc.perm})
				entered := make(chan struct{})
				var once sync.Once
				rt.OnLog = func(extensions.ExtensionLog) error {
					once.Do(func() { close(entered) })
					return nil
				}

				reqCtx, cancelReq := context.WithCancel(context.Background())
				defer cancelReq()
				pair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/c", nil).WithContext(reqCtx))

				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = ExtensionsRequestModifier(proxy, pair)
				}()

				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("hook did not enter Lua")
				}
				if tc.cancelKind == "request" {
					cancelReq()
				} else {
					rt.UnloadVM()
				}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("hook did not finish after cancel")
				}

				if pair.Dropped() != tc.wantDrop {
					t.Fatalf("\nwanted:\ndropped=%v\ngot:\ndropped=%v", tc.wantDrop, pair.Dropped())
				}
			})
		}
	})

	t.Run("should fail open and log on ordinary Lua runtime errors under both hooks:read and hooks:write", func(t *testing.T) {
		for _, perm := range []domain.ExtensionPermission{domain.PermissionHooksRead, domain.PermissionHooksWrite} {
			hooksLua := `
return {
	request = function(req) error("boom-req") end,
	response = function(res) error("boom-res") end,
	ws_message = function(msg) error("boom-ws") end,
	stream_message = function(msg) error("boom-stream") end,
}
`
			proxy, _, getLogs := newPackagedHooksTestProxy(t, "tfkr/lua-err", hooksLua, allHooks, []domain.ExtensionPermission{perm})

			reqPair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
			_ = ExtensionsRequestModifier(proxy, reqPair)
			if reqPair.Dropped() {
				t.Fatalf("%s: ordinary request Lua error must fail open", perm)
			}

			res := testResponse("ok")
			res.Request = httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
			resPair := newResponsePair(res)
			_ = ExtensionsResponseModifier(proxy, resPair)
			if resPair.Dropped() {
				t.Fatalf("%s: ordinary response Lua error must fail open", perm)
			}

			wsMsg := &marasiws.Message{ID: uuid.New(), Opcode: 1, Payload: []byte("hi")}
			processWebSocketMessageExtensions(proxy, wsMsg)
			if wsMsg.Dropped {
				t.Fatalf("%s: ordinary ws_message Lua error must fail open", perm)
			}

			streamMsg := &stream.LiveMessage{ID: uuid.New(), Framing: stream.FramingSSE, Payload: []byte("ev"), Metadata: map[string]any{}}
			processStreamMessageExtensions(proxy, uuid.Nil, streamMsg)
			if streamMsg.Dropped {
				t.Fatalf("%s: ordinary stream_message Lua error must fail open", perm)
			}

			if len(getLogs()) < 4 {
				t.Fatalf("%s: expected at least 4 ERROR logs, got %d", perm, len(getLogs()))
			}
		}
	})
}
