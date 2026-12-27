package extensions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// TestCheckpointPredicateVMContract asserts the exact allow-listed Lua surface
// exposed by Checkpoint's isolated predicate VM: sandboxed pure Lua stdlib
// without print/load/loadfile/dofile/require/collectgarbage, pure-helper-only
// marasi table without sleep or privileged APIs, and read-only userdata types
// with zero mutators.
func TestCheckpointPredicateVMContract(t *testing.T) {
	t.Parallel()

	rt := NewCheckpointRuntime(domain.CheckpointConfig{
		Enabled:    true,
		LuaContent: domain.DefaultCheckpointScript,
	})
	if err := rt.Load(context.Background()); err != nil {
		t.Fatalf("loading default checkpoint script: %v", err)
	}
	l := rt.LuaState
	if l == nil {
		t.Fatal("\nwanted:\nlive LuaState after loading default checkpoint script\ngot:\nnil")
	}

	// 1. Globals: exact sandboxed pure Lua (no print, no extension_id, no load/dofile/loadfile/require/collectgarbage).
	wantGlobals := map[string]bool{
		"_G":           true,
		"_VERSION":     true,
		"assert":       true,
		"bit32":        true,
		"error":        true,
		"getmetatable": true,
		"ipairs":       true,
		"marasi":       true,
		"math":         true,
		"next":         true,
		"pairs":        true,
		"pcall":        true,
		"rawequal":     true,
		"rawget":       true,
		"rawlen":       true,
		"rawset":       true,
		"select":       true,
		"setmetatable": true,
		"table":        true,
		"tonumber":     true,
		"tostring":     true,
		"type":         true,
		"xpcall":       true,
		// Hooks defined by DefaultCheckpointScript:
		"interceptRequest":          true,
		"interceptResponse":         true,
		"interceptWebSocketMessage": true,
		"interceptStreamMessage":    true,
	}
	liveGlobals := map[string]bool{}
	l.PushGlobalTable()
	l.PushNil()
	for l.Next(-2) {
		if name, ok := l.ToString(-2); ok {
			liveGlobals[name] = true
		}
		l.Pop(1)
	}
	l.Pop(1)
	compareExactNames(t, "checkpoint global", liveGlobals, wantGlobals)

	for _, forbidden := range []string{"print", "extension_id", "load", "loadfile", "dofile", "require", "collectgarbage", "os", "io", "debug", "package", "coroutine", "string"} {
		if liveGlobals[forbidden] {
			t.Errorf("\nwanted:\nno forbidden global %q\ngot:\npresent in checkpoint predicate VM", forbidden)
		}
	}

	// 2. marasi table: pure helpers only (strings, encoding, crypto, pure utils minus sleep).
	wantMarasiFuncs := map[string]bool{
		// marasi.strings
		"marasi.strings:upper":       true,
		"marasi.strings:lower":       true,
		"marasi.strings:reverse":     true,
		"marasi.strings:len":         true,
		"marasi.strings:replace":     true,
		"marasi.strings:contains":    true,
		"marasi.strings:has_prefix":  true,
		"marasi.strings:has_suffix":  true,
		"marasi.strings:split":       true,
		"marasi.strings:trim":        true,
		"marasi.strings:substring":   true,
		"marasi.strings:index":       true,
		"marasi.strings:last_index":  true,
		"marasi.strings:join":        true,
		"marasi.strings:trim_prefix": true,
		"marasi.strings:trim_suffix": true,
		"marasi.strings:repeat":      true,
		"marasi.strings:format":      true,
		// marasi.regex
		"marasi.regex:compile": true,
		"marasi.regex:match":   true,
		// marasi.encoding
		"marasi.encoding.base64:encode": true,
		"marasi.encoding.base64:decode": true,
		"marasi.encoding.hex:encode":    true,
		"marasi.encoding.hex:decode":    true,
		"marasi.encoding.url:encode":    true,
		"marasi.encoding.url:decode":    true,
		"marasi.encoding.html:escape":   true,
		"marasi.encoding.html:unescape": true,
		"marasi.encoding.json:encode":   true,
		"marasi.encoding.json:decode":   true,
		// marasi.crypto
		"marasi.crypto:md5":                   true,
		"marasi.crypto:sha1":                  true,
		"marasi.crypto:sha256":                true,
		"marasi.crypto:hmac_sha256":           true,
		"marasi.crypto.aes:generate_key":      true,
		"marasi.crypto.aes.gcm:generate_iv":   true,
		"marasi.crypto.aes.gcm:encrypt":       true,
		"marasi.crypto.aes.gcm:decrypt":       true,
		"marasi.crypto.aes.cbc:generate_iv":   true,
		"marasi.crypto.aes.cbc:encrypt":       true,
		"marasi.crypto.aes.cbc:decrypt":       true,
		"marasi.crypto.rsa:generate_pair":     true,
		"marasi.crypto.rsa:encrypt":           true,
		"marasi.crypto.rsa:decrypt":           true,
		"marasi.crypto.ed25519:generate_pair": true,
		"marasi.crypto.ed25519:sign":          true,
		"marasi.crypto.ed25519:verify":        true,
		// marasi.utils (pure subset only: NO sleep)
		"marasi.utils:uuid":      true,
		"marasi.utils:timestamp": true,
		"marasi.utils:cookie":    true,
		"marasi.utils:url":       true,
	}
	liveMarasiFuncs := map[string]bool{}
	l.Global("marasi")
	walkLibrary(l, "marasi", liveMarasiFuncs)
	l.Pop(1)
	compareExactNames(t, "checkpoint marasi function", liveMarasiFuncs, wantMarasiFuncs)

	// Explicitly verify privileged marasi fields are nil.
	l.Global("marasi")
	for _, forbidden := range []string{"builder", "repo", "scope", "config", "log", "settings", "gui", "random"} {
		l.Field(-1, forbidden)
		if !l.IsNil(-1) {
			t.Errorf("\nwanted:\nnil marasi.%s\ngot:\npresent in checkpoint predicate VM", forbidden)
		}
		l.Pop(1)
	}
	l.Field(-1, "utils")
	l.Field(-1, "sleep")
	if !l.IsNil(-1) {
		t.Error("\nwanted:\nnil marasi.utils.sleep\ngot:\npresent in checkpoint predicate VM")
	}
	l.Pop(3)

	// 3. Userdata types: ONLY the 7 read-only types, and zero mutator methods.
	wantTypes := map[string][]string{
		"req": {
			"id", "method", "url", "path", "host", "scheme", "proto", "protocol",
			"remote_addr", "body", "headers", "content_type", "cookie", "cookies", "metadata",
		},
		"res": {
			"id", "method", "url", "status", "protocol", "status_code", "length",
			"body", "headers", "content_type", "cookie", "cookies", "metadata", "request",
		},
		"wsmsg": {
			"id", "connection_id", "request_id", "direction", "opcode", "payload",
			"length", "frame_count", "compressed", "is_binary", "metadata",
		},
		"streammsg": {
			"id", "pair_id", "direction", "framing", "flags", "payload", "text",
			"length", "compressed", "encoding", "editable", "metadata",
		},
		"url": {
			"string", "scheme", "host", "path", "query", "get_param",
		},
		"header": {
			"get", "values", "to_table", "has",
		},
		"cookie": {
			"name", "value", "domain", "path", "expires", "secure", "http_only",
			"max_age", "same_site", "serialize",
		},
		"regexp": {
			"match", "is_anchored_match", "find_submatch_indices", "find_named_submatch",
			"find_all", "replace", "split", "pattern", "find", "find_submatch", "find_all_submatches",
		},
	}

	liveTypes := map[string]bool{}
	l.PushValue(lua.RegistryIndex)
	l.PushNil()
	for l.Next(-2) {
		if l.TypeOf(-2) == lua.TypeString && l.IsTable(-1) {
			name, _ := l.ToString(-2)
			l.Field(-1, "__index")
			if l.IsGoFunction(-1) {
				liveTypes[name] = true
			}
			l.Pop(1)
		}
		l.Pop(1)
	}
	l.Pop(1)

	wantTypeSet := map[string]bool{}
	for name := range wantTypes {
		wantTypeSet[name] = true
	}
	compareExactNames(t, "checkpoint userdata type", liveTypes, wantTypeSet)

	// Verify every allow-listed read-only method exists and every known mutator is absent.
	mutatorsByType := map[string][]string{
		"req":       {"set_host", "set_body", "set_cookie", "set_cookies", "set_metadata", "drop", "skip", "set_highlight"},
		"res":       {"set_status_code", "set_body", "set_cookie", "set_cookies", "set_metadata", "drop", "skip", "set_highlight"},
		"wsmsg":     {"set_opcode", "set_payload", "set_metadata", "drop", "skip"},
		"streammsg": {"set_payload", "set_text", "set_metadata", "drop", "skip"},
		"url":       {"set_scheme", "set_host", "set_path", "set_query", "set_param", "del_param"},
		"header":    {"set", "add", "delete"},
		"cookie":    {"set_name", "set_value", "set_domain", "set_path", "set_expires", "set_secure", "set_http_only", "set_max_age", "set_same_site"},
	}

	for typeName, methods := range wantTypes {
		for _, method := range methods {
			if !hasMethod(l, typeName, method) {
				t.Errorf("\nwanted:\nread-only method %s:%s\ngot:\nnil", typeName, method)
			}
		}
		for _, forbidden := range mutatorsByType[typeName] {
			if hasMethod(l, typeName, forbidden) {
				t.Errorf("\nwanted:\nno mutator %s:%s\ngot:\nexposed in checkpoint predicate VM", typeName, forbidden)
			}
		}
	}

	// Also cross-check against full extension Reference() so any future method
	// added to full extension types cannot silently leak into the predicate VM.
	ref := Reference()
	for _, typ := range ref.Types {
		allowedList, ok := wantTypes[typ.Name]
		if !ok {
			if liveTypes[typ.Name] {
				t.Errorf("\nwanted:\nno non-allowlisted extension type %q\ngot:\npresent in checkpoint predicate VM", typ.Name)
			}
			continue
		}
		allowed := map[string]bool{}
		for _, m := range allowedList {
			allowed[m] = true
		}
		for _, m := range typ.Methods {
			if !allowed[m.Name] && hasMethod(l, typ.Name, m.Name) {
				t.Errorf("\nwanted:\nno non-allowlisted method %s:%s\ngot:\npresent in checkpoint predicate VM", typ.Name, m.Name)
			}
		}
	}
}

func TestCheckpointRuntime_PredicatesAndIsolation(t *testing.T) {
	t.Parallel()

	t.Run("should evaluate all four predicates using read-only getters and pure helpers without calling startup", func(t *testing.T) {
		script := `
			startup_ran = false
			function startup()
				startup_ran = true
			end
			function interceptRequest(req)
				local data = marasi.encoding.json:decode(req:body())
				local digest = marasi.crypto:sha256(data.token)
				local u = marasi.utils:url("https://example.com/check?flag=yes")
				local c = marasi.utils:cookie("sid", "123")
				local re = marasi.regex:compile("^/admin/[a-z]+$")
				local formatted = marasi.strings:format("%s:%d", marasi.strings:trim_prefix(req:path(), "/"), marasi.strings:index(req:path(), "users"))
				return req:method() == "POST"
					and marasi.strings:contains(req:path(), "/admin")
					and re:match(req:path())
					and marasi.regex:match("^[a-f0-9]{64}$", digest)
					and formatted == "admin/users:7"
					and req:headers():get("X-Test") == "ok"
					and u:get_param("flag") == "yes"
					and c:value() == "123"
					and #digest == 64
			end
			function interceptResponse(res)
				return res:status_code() == 201 and marasi.strings:has_prefix(res:body(), "created:")
			end
			function interceptWebSocketMessage(msg)
				return msg:direction() == "client" and marasi.encoding.base64:encode(msg:payload()) == "aGVsbG8="
			end
			function interceptStreamMessage(msg)
				return msg:framing() == "grpc" and msg:payload() == "ping"
			end
		`
		rt := NewCheckpointRuntime(domain.CheckpointConfig{Enabled: true, LuaContent: script})
		if err := rt.Load(context.Background()); err != nil {
			t.Fatalf("loading script: %v", err)
		}

		// Verify startup() was never called.
		rt.Mu.Lock()
		rt.LuaState.Global("startup_ran")
		ran := rt.LuaState.ToBoolean(-1)
		rt.LuaState.Pop(1)
		rt.Mu.Unlock()
		if ran {
			t.Fatal("\nwanted:\nstartup() not called\ngot:\nstartup_ran=true")
		}

		req := httptest.NewRequest(http.MethodPost, "https://example.com/admin/users", bytes.NewBufferString(`{"token":"abc"}`))
		req.Header.Set("X-Test", "ok")
		gotReq, err := rt.ShouldInterceptRequest(&Request{ID: uuid.New(), Request: req, Metadata: map[string]any{}})
		if err != nil || !gotReq {
			t.Fatalf("\nwanted:\ninterceptRequest true, nil\ngot:\n%v, %v", gotReq, err)
		}

		res := &http.Response{
			StatusCode: 201,
			Status:     "201 Created",
			Header:     http.Header{"Content-Type": {"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("created:42")),
			Request:    req,
		}
		gotRes, err := rt.ShouldInterceptResponse(res)
		if err != nil || !gotRes {
			t.Fatalf("\nwanted:\ninterceptResponse true, nil\ngot:\n%v, %v", gotRes, err)
		}

		wsMsg := &marasiws.Message{ID: uuid.New(), Direction: "client", Opcode: 1, Payload: []byte("hello")}
		gotWS, err := rt.ShouldInterceptWebSocketMessage(wsMsg)
		if err != nil || !gotWS {
			t.Fatalf("\nwanted:\ninterceptWebSocketMessage true, nil\ngot:\n%v, %v", gotWS, err)
		}

		streamMsg := &stream.LiveMessage{ID: uuid.New(), PairID: uuid.New(), Direction: "request", Framing: stream.FramingGRPC, Payload: []byte("ping")}
		gotStream, err := rt.ShouldInterceptStreamMessage(streamMsg)
		if err != nil || !gotStream {
			t.Fatalf("\nwanted:\ninterceptStreamMessage true, nil\ngot:\n%v, %v", gotStream, err)
		}
	})

	t.Run("should reject privileged API calls and userdata mutators as runtime errors", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"builder", `marasi:builder()`},
			{"repo", `marasi:repo()`},
			{"scope", `marasi:scope()`},
			{"config", `marasi:config()`},
			{"log", `marasi:log("hi")`},
			{"settings", `marasi.settings:get()`},
			{"gui", `marasi.gui:render("<x/>")`},
			{"sleep", `marasi.utils:sleep(10)`},
			{"print", `print("hi")`},
			{"req_set_body", `req:set_body("hacked")`},
			{"req_drop", `req:drop()`},
			{"req_skip", `req:skip()`},
			{"header_set", `req:headers():set("X-Bad", "1")`},
			{"url_set_path", `req:url():set_path("/evil")`},
			{"cookie_set_value", `marasi.utils:cookie("a", "b"):set_value("c")`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				script := "function interceptRequest(req) " + tc.body + "; return true end"
				rt := NewCheckpointRuntime(domain.CheckpointConfig{Enabled: true, LuaContent: script})
				if err := rt.Load(context.Background()); err != nil {
					t.Fatalf("loading script: %v", err)
				}
				req := httptest.NewRequest(http.MethodGet, "https://example.com/ok", bytes.NewBufferString("orig"))
				hookReq := &Request{ID: uuid.New(), Request: req, Metadata: map[string]any{}}
				intercept, err := rt.ShouldInterceptRequest(hookReq)
				if err == nil {
					t.Fatalf("\nwanted:\nruntime error for %s\ngot:\nnil (intercept=%v)", tc.name, intercept)
				}
				if errors.Is(err, ErrCheckpointInterrupted) {
					t.Fatalf("\nwanted:\nordinary runtime error\ngot:\n%v", err)
				}
				if intercept {
					t.Fatal("\nwanted:\nintercept=false on runtime error\ngot:\ntrue")
				}
				if hookReq.Drop || hookReq.Skip || req.URL.Path != "/ok" || req.Header.Get("X-Bad") != "" {
					t.Fatalf("\nwanted:\nrequest untouched by forbidden call %s\ngot:\ndrop=%v skip=%v path=%q hdr=%q", tc.name, hookReq.Drop, hookReq.Skip, req.URL.Path, req.Header.Get("X-Bad"))
				}
			})
		}
	})

	t.Run("should enforce execution budget and fail closed with ErrCheckpointInterrupted even under pcall", func(t *testing.T) {
		script := `
			function interceptRequest(req)
				pcall(function() while true do end end)
				while true do end
				return true
			end
		`
		rt := NewCheckpointRuntime(domain.CheckpointConfig{Enabled: true, LuaContent: script})
		rt.Budget = 50 * time.Millisecond
		if err := rt.Load(context.Background()); err != nil {
			t.Fatalf("loading script: %v", err)
		}

		start := time.Now()
		req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		intercept, err := rt.ShouldInterceptRequest(&Request{ID: uuid.New(), Request: req, Metadata: map[string]any{}})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrCheckpointInterrupted) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrCheckpointInterrupted, err)
		}
		if intercept {
			t.Fatal("\nwanted:\nintercept=false on interruption\ngot:\ntrue")
		}
		if elapsed > 2*time.Second {
			t.Fatalf("\nwanted:\nelapsed <= 2s\ngot:\n%v", elapsed)
		}
	})

	t.Run("should hold zero VM when untrusted or errored and evaluate predicates false", func(t *testing.T) {
		rt := NewCheckpointRuntime(domain.CheckpointConfig{
			Enabled:    true,
			LuaContent: `function interceptRequest(req) return true end`,
		})
		rt.SetUntrusted()
		if rt.LuaState != nil {
			t.Fatal("\nwanted:\nnil LuaState in untrusted_script state\ngot:\nnon-nil")
		}
		if rt.ScriptStatus() != domain.CheckpointScriptStatusUntrusted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.CheckpointScriptStatusUntrusted, rt.ScriptStatus())
		}
		req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		got, err := rt.ShouldInterceptRequest(&Request{ID: uuid.New(), Request: req})
		if err != nil || got {
			t.Fatalf("\nwanted:\nfalse, nil for untrusted script\ngot:\n%v, %v", got, err)
		}
	})

	t.Run("should reload transactionally and preserve previous working VM on syntax error or store failure", func(t *testing.T) {
		rt := NewCheckpointRuntime(domain.CheckpointConfig{
			Enabled:    true,
			LuaContent: `function interceptRequest(req) return req:path() == "/old" end`,
		})
		if err := rt.Load(context.Background()); err != nil {
			t.Fatalf("loading initial script: %v", err)
		}

		// Syntax error leaves previous VM untouched.
		if err := rt.ReloadAndStore(context.Background(), `function interceptRequest(`, func() (*domain.CheckpointConfig, error) {
			t.Fatal("store must not be called on Lua syntax error")
			return nil, nil
		}); err == nil {
			t.Fatal("\nwanted:\nsyntax error on bad script\ngot:\nnil")
		}
		// Store failure leaves previous VM untouched.
		storeFail := errors.New("disk full")
		if err := rt.ReloadAndStore(context.Background(), `function interceptRequest(req) return req:path() == "/new" end`, func() (*domain.CheckpointConfig, error) {
			return nil, storeFail
		}); !errors.Is(err, storeFail) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", storeFail, err)
		}

		// Old predicate still works!
		oldReq := httptest.NewRequest(http.MethodGet, "https://example.com/old", nil)
		got, err := rt.ShouldInterceptRequest(&Request{ID: uuid.New(), Request: oldReq})
		if err != nil || !got {
			t.Fatalf("\nwanted:\nprevious VM active (true, nil)\ngot:\n%v, %v", got, err)
		}
	})
}

func compareExactNames(t *testing.T, kind string, live, want map[string]bool) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if !want[name] {
			t.Errorf("\nwanted:\nno unexpected %s %q\ngot:\npresent in checkpoint predicate VM", kind, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if !live[name] {
			t.Errorf("\nwanted:\n%s %q in checkpoint predicate VM\ngot:\nmissing", kind, name)
		}
	}
}
