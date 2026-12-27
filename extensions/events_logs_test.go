package extensions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestRuntime_LogRingBufferAndLineCap(t *testing.T) {
	t.Parallel()

	t.Run("should retain only the newest 500 log entries in FIFO order", func(t *testing.T) {
		rt := &Runtime{Data: &domain.Extension{ID: uuid.New(), Name: "ring"}}
		for i := 1; i <= 525; i++ {
			rt.RecordLog(ExtensionLog{
				Level:  ExtensionLogLevelInfo,
				Source: ExtensionLogSourcePrint,
				Text:   fmt.Sprintf("line-%03d", i),
			})
		}

		logs := rt.LogSnapshot()
		if len(logs) != MaxExtensionLogEntries {
			t.Fatalf("\nwanted:\n%d entries\ngot:\n%d", MaxExtensionLogEntries, len(logs))
		}
		if logs[0].Text != "line-026" {
			t.Fatalf("\nwanted:\noldest entry line-026\ngot:\n%q", logs[0].Text)
		}
		if logs[len(logs)-1].Text != "line-525" {
			t.Fatalf("\nwanted:\nnewest entry line-525\ngot:\n%q", logs[len(logs)-1].Text)
		}
	})

	t.Run("should cap log lines at 8 KiB on valid UTF-8 boundaries", func(t *testing.T) {
		rt := &Runtime{Data: &domain.Extension{ID: uuid.New(), Name: "cap"}}
		var observed []ExtensionLog
		rt.OnLog = func(entry ExtensionLog) error {
			observed = append(observed, entry)
			return nil
		}

		// Multi-byte UTF-8 rune ("é" is 2 bytes, "€" is 3 bytes) spanning the 8 KiB boundary.
		longASCII := strings.Repeat("a", MaxExtensionLogLineBytes+256)
		longUTF8 := strings.Repeat("€", MaxExtensionLogLineBytes) // 3 * 8192 bytes

		rt.RecordLog(ExtensionLog{Level: ExtensionLogLevelInfo, Source: ExtensionLogSourcePrint, Text: longASCII})
		rt.RecordLog(ExtensionLog{Level: ExtensionLogLevelInfo, Source: ExtensionLogSourcePrint, Text: longUTF8})

		logs := rt.LogSnapshot()
		if len(logs) != 2 || len(observed) != 2 {
			t.Fatalf("\nwanted:\n2 logs\ngot:\nring=%d observed=%d", len(logs), len(observed))
		}
		if len(logs[0].Text) != MaxExtensionLogLineBytes || len(observed[0].Text) != MaxExtensionLogLineBytes {
			t.Fatalf("\nwanted:\n%d bytes\ngot:\nring=%d observed=%d", MaxExtensionLogLineBytes, len(logs[0].Text), len(observed[0].Text))
		}
		if len(logs[1].Text) > MaxExtensionLogLineBytes || len(logs[1].Text)%3 != 0 {
			t.Fatalf("\nwanted:\nUTF-8 aligned length <= %d\ngot:\n%d", MaxExtensionLogLineBytes, len(logs[1].Text))
		}
	})
}

func TestRuntime_EmitPayloadCapAndHandlerLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("should enforce 64 KiB encoded payload cap on marasi:emit and wire ExtensionWithEmitHandler", func(t *testing.T) {
		pkgID := "tfkr/emitter"
		routesSrc := `
return {
	emit_ok = function()
		marasi:emit("tick", { ok = true, empty = marasi.empty_object() })
		return { ok = true }
	end,
	emit_exact = function()
		-- JSON string with quotes takes len+2 bytes; 65534 chars -> 65536 bytes exact.
		local s = marasi.strings["repeat"](marasi.strings, "a", 65534)
		marasi:emit("exact", s)
		return { ok = true }
	end,
	emit_too_big = function()
		local s = marasi.strings["repeat"](marasi.strings, "a", 65535)
		marasi:emit("huge", s)
		return { ok = true }
	end,
}
`
		rt := &Runtime{
			Data: &domain.Extension{
				ID:        uuid.New(),
				Name:      "Emitter",
				PackageID: &pkgID,
				Enabled:   true,
			},
		}
		var emitted []struct {
			event   string
			payload any
		}
		emitOpt := ExtensionWithEmitHandler(func(event string, payload any) error {
			emitted = append(emitted, struct {
				event   string
				payload any
			}{event: event, payload: payload})
			return nil
		})

		spec := PackageSpec{
			PackageID: pkgID,
			RoutesLua: &routesSrc,
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{},
				Routes: map[string]domain.ExtensionIndexRoute{
					"emit_ok":      {},
					"emit_exact":   {},
					"emit_too_big": {},
				},
			},
		}
		if err := rt.PreparePackage(context.Background(), &mockProxyService{}, []func(*Runtime) error{emitOpt}, spec); err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		if _, err := rt.CallRoute(context.Background(), "emit_ok", map[string]any{}); err != nil {
			t.Fatalf("emit_ok: %v", err)
		}
		if _, err := rt.CallRoute(context.Background(), "emit_exact", map[string]any{}); err != nil {
			t.Fatalf("emit_exact: %v", err)
		}
		if len(emitted) != 2 || emitted[0].event != "tick" || emitted[1].event != "exact" {
			t.Fatalf("\nwanted:\n2 emitted events (tick, exact)\ngot:\n%#v", emitted)
		}

		if _, err := rt.CallRoute(context.Background(), "emit_too_big", map[string]any{}); err == nil {
			t.Fatal("\nwanted:\nerror when marasi:emit payload exceeds 64 KiB\ngot:\nnil")
		}
		if len(emitted) != 2 {
			t.Fatalf("\nwanted:\noversized emit not delivered\ngot:\n%d events", len(emitted))
		}

		// ReloadPackage should re-apply emitOpt cleanly without failing "already has an emit handler".
		if err := rt.ReloadPackage(context.Background(), spec, nil); err != nil {
			t.Fatalf("ReloadPackage: %v", err)
		}
		if _, err := rt.CallRoute(context.Background(), "emit_ok", map[string]any{}); err != nil {
			t.Fatalf("emit_ok after reload: %v", err)
		}
		if len(emitted) != 3 {
			t.Fatalf("\nwanted:\n3 emitted events after reload\ngot:\n%d", len(emitted))
		}

		// UnloadVM clears OnEmit.
		rt.UnloadVM()
		if rt.OnEmit != nil {
			t.Fatal("\nwanted:\nOnEmit cleared after UnloadVM")
		}
	})
}

func TestRuntime_HookAndRouteErrorLogging(t *testing.T) {
	t.Parallel()

	t.Run("should record hook and route Lua runtime errors in ring buffer and OnLog, but not structured marasi.error", func(t *testing.T) {
		pkgID := "tfkr/errlog"
		hooksSrc := `
return {
	request = function(req) error("hook req boom") end,
	response = function(res) error("hook res boom") end,
	ws_message = function(msg) error("hook ws boom") end,
	stream_message = function(msg) error("hook stream boom") end,
}
`
		routesSrc := `
return {
	print_only = function()
		print("hello from route")
		return { ok = true }
	end,
	fail_runtime = function()
		error("route runtime boom")
	end,
	fail_structured = function()
		marasi.error("bad_input", "expected id", 422)
	end,
}
`
		rt := &Runtime{
			Data: &domain.Extension{
				ID:        uuid.New(),
				Name:      "ErrLog",
				PackageID: &pkgID,
				Enabled:   true,
			},
		}
		var liveLogs []ExtensionLog
		logOpt := ExtensionWithLogHandler(func(entry ExtensionLog) error {
			liveLogs = append(liveLogs, entry)
			return nil
		})
		spec := PackageSpec{
			PackageID: pkgID,
			HooksLua:  &hooksSrc,
			RoutesLua: &routesSrc,
			Index: &domain.ExtensionIndex{
				Hooks: []domain.ExtensionHook{"request", "response", "stream_message", "ws_message"},
				Routes: map[string]domain.ExtensionIndexRoute{
					"print_only":      {},
					"fail_runtime":    {},
					"fail_structured": {},
				},
			},
			Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
			GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		}
		if err := rt.PreparePackage(context.Background(), &mockProxyService{}, []func(*Runtime) error{logOpt}, spec); err != nil {
			t.Fatalf("PreparePackage: %v", err)
		}

		// 1. print -> level=info, source=print
		if _, err := rt.CallRoute(context.Background(), "print_only", map[string]any{}); err != nil {
			t.Fatalf("print_only: %v", err)
		}

		// 2. All four hooks fail -> level=error, source=hook
		req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
		if err := rt.CallRequestHandler(&Request{Request: req}); err == nil {
			t.Fatal("expected request hook error")
		}
		if err := rt.CallResponseHandler(&http.Response{Request: req}); err == nil {
			t.Fatal("expected response hook error")
		}
		if err := rt.CallWebSocketMessageHandler(&marasiws.Message{}); err == nil {
			t.Fatal("expected ws_message hook error")
		}
		if err := rt.CallStreamMessageHandler(&stream.LiveMessage{}); err == nil {
			t.Fatal("expected stream_message hook error")
		}

		// 3. Route runtime error -> level=error, source=route
		if _, err := rt.CallRoute(context.Background(), "fail_runtime", map[string]any{}); err == nil {
			t.Fatal("expected route runtime error")
		}

		// 4. Structured marasi.error -> NOT a runtime error log
		if _, err := rt.CallRoute(context.Background(), "fail_structured", map[string]any{}); err == nil {
			t.Fatal("expected RouteError")
		} else if _, ok := errors.AsType[*RouteError](err); !ok {
			t.Fatalf("expected *RouteError, got %T %v", err, err)
		}

		logs := rt.LogSnapshot()
		if len(logs) != 6 || len(liveLogs) != 6 {
			t.Fatalf("\nwanted:\n6 logs (1 print + 4 hook + 1 route)\ngot:\nring=%d live=%d (%+v)", len(logs), len(liveLogs), logs)
		}

		want := []struct {
			level  ExtensionLogLevel
			source ExtensionLogSource
			substr string
		}{
			{ExtensionLogLevelInfo, ExtensionLogSourcePrint, "hello from route"},
			{ExtensionLogLevelError, ExtensionLogSourceHook, "hook req boom"},
			{ExtensionLogLevelError, ExtensionLogSourceHook, "hook res boom"},
			{ExtensionLogLevelError, ExtensionLogSourceHook, "hook ws boom"},
			{ExtensionLogLevelError, ExtensionLogSourceHook, "hook stream boom"},
			{ExtensionLogLevelError, ExtensionLogSourceRoute, "route runtime boom"},
		}
		for i, w := range want {
			if logs[i].Level != w.level || logs[i].Source != w.source || !strings.Contains(logs[i].Text, w.substr) {
				t.Fatalf("entry[%d]:\nwanted:\nlevel=%s source=%s contains=%q\ngot:\n%+v", i, w.level, w.source, w.substr, logs[i])
			}
			if liveLogs[i] != logs[i] {
				t.Fatalf("liveLogs[%d] != ring[%d]: %+v vs %+v", i, i, liveLogs[i], logs[i])
			}
		}
	})
}
