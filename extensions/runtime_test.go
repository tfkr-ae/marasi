package extensions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func setupPackagedHooksTest(t *testing.T, hooksLua string, hooks []domain.ExtensionHook, perms []domain.ExtensionPermission) (*Runtime, *mockProxyService) {
	t.Helper()
	pkgID := "tfkr/hooks-test"
	src := hooksLua
	rt := &Runtime{
		Data: &domain.Extension{
			ID:        uuid.Must(uuid.NewV7()),
			PackageID: &pkgID,
			Name:      "hooks-test",
			HooksLua:  &src,
			Enabled:   true,
		},
	}
	rt.SetParentExecutionContext(context.Background())
	t.Cleanup(rt.UnloadVM)
	mockProxy := &mockProxyService{}
	if err := rt.PreparePackage(context.Background(), mockProxy, nil, PackageSpec{
		PackageID:          pkgID,
		HooksLua:           &src,
		Index:              &domain.ExtensionIndex{Hooks: hooks, Routes: map[string]domain.ExtensionIndexRoute{}},
		Permissions:        perms,
		GrantedPermissions: perms,
	}); err != nil {
		t.Fatalf("PreparePackage: %v", err)
	}
	return rt, mockProxy
}

func TestRuntime_Sandbox(t *testing.T) {
	restrictedGlobals := []string{
		"os",
		"io",
		"dofile",
		"loadfile",
		"load",
		"loadstring",
		"debug",
		"collectgarbage",
		"string",
		"extension_id",
	}

	for _, global := range restrictedGlobals {
		t.Run(fmt.Sprintf("%s should be nil", global), func(t *testing.T) {
			ext, _ := setupTestExtension(t, "")

			val, err := evalInVM(ext, VMRoutes, fmt.Sprintf(`
				if %s == nil then return "nil" end
				return "exists"
			`, global))
			if err != nil {
				t.Fatalf("executing lua: %v", err)
			}
			if val != "nil" {
				t.Errorf("\nwanted:\nnil\ngot:\n%v", val)
			}
		})
	}
}

func TestRuntime_LuaStandardLibraries(t *testing.T) {
	tests := []struct {
		name    string
		luaCode string
		want    any
	}{
		{
			name:    "math library should be available",
			luaCode: `return math.abs(-10)`,
			want:    10.0,
		},
		{
			name:    "table library should be available",
			luaCode: `local t = {1, 2, 3}; return table.concat(t, "-")`,
			want:    "1-2-3",
		},
		{
			name:    "bit32 library should be available",
			luaCode: `return bit32.band(10, 2)`,
			want:    2.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext, _ := setupTestExtension(t, "")

			got, err := evalInVM(ext, VMRoutes, tt.luaCode)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if got != tt.want {
				t.Errorf("\nwanted:\n%v\ngot:\n%v", tt.want, got)
			}
		})
	}
}

func TestRuntime_CallWebSocketMessageHandler(t *testing.T) {
	t.Run("should execute ws_message hook successfully", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {
			ws_message = function(message)
				message:set_payload("modified")
			end,
		}`, []domain.ExtensionHook{"ws_message"}, []domain.ExtensionPermission{domain.PermissionHooksWrite})
		message := &marasiws.Message{}

		if err := ext.CallWebSocketMessageHandler(message); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if string(message.Payload) != "modified" {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", "modified", message.Payload)
		}
	})

	t.Run("should return nil when ws_message is not exported", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {}`, []domain.ExtensionHook{}, []domain.ExtensionPermission{domain.PermissionHooksRead})

		if err := ext.CallWebSocketMessageHandler(&marasiws.Message{}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
	})

	t.Run("should return error if ws_message hook fails", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {
			ws_message = function(message)
				error("forced error")
			end,
		}`, []domain.ExtensionHook{"ws_message"}, []domain.ExtensionPermission{domain.PermissionHooksRead})

		if err := ext.CallWebSocketMessageHandler(&marasiws.Message{}); err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
	})
}

func TestRuntime_CallRequestHandler(t *testing.T) {
	t.Run("should execute request hook successfully", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {
			request = function(req)
				print("request executed")
			end,
		}`, []domain.ExtensionHook{"request"}, []domain.ExtensionPermission{domain.PermissionHooksRead})
		req, _ := http.NewRequest("GET", "https://marasi.app", nil)

		if err := ext.CallRequestHandler(&Request{Request: req}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		logs := ext.LogSnapshot()
		if len(logs) != 1 || logs[0].Text != "request executed" {
			t.Fatalf("\nwanted:\n1 log 'request executed'\ngot:\n%+v", logs)
		}
	})

	t.Run("should return error if request hook fails", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {
			request = function(req)
				error("forced error")
			end,
		}`, []domain.ExtensionHook{"request"}, []domain.ExtensionPermission{domain.PermissionHooksRead})
		req, _ := http.NewRequest("GET", "https://marasi.app", nil)

		if err := ext.CallRequestHandler(&Request{Request: req}); err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
	})
}

func TestRuntime_CallResponseHandler(t *testing.T) {
	t.Run("should execute response hook successfully", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {
			response = function(res)
				print("response executed")
			end,
		}`, []domain.ExtensionHook{"response"}, []domain.ExtensionPermission{domain.PermissionHooksRead})

		if err := ext.CallResponseHandler(&http.Response{}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		logs := ext.LogSnapshot()
		if len(logs) != 1 || logs[0].Text != "response executed" {
			t.Fatalf("\nwanted:\n1 log 'response executed'\ngot:\n%+v", logs)
		}
	})

	t.Run("should return error if response hook fails", func(t *testing.T) {
		ext, _ := setupPackagedHooksTest(t, `return {
			response = function(res)
				error("forced error")
			end,
		}`, []domain.ExtensionHook{"response"}, []domain.ExtensionPermission{domain.PermissionHooksRead})

		if err := ext.CallResponseHandler(&http.Response{}); err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
	})
}

// The go-lua fork in go.mod fixes this; upstream overwrites live registers when
// a method is looked up on a Marasi object after a concatenation.
func TestRuntime_MethodLookupAfterConcatenation(t *testing.T) {
	tests := []struct {
		name string
		lua  string
		want string
	}{
		{
			name: "should pass a method call's result through nested calls",
			lua: `local head = response:status() .. "\n"
				print(pack(pack(head, response:body())))`,
			want: "200 OK\n|hello",
		},
		{
			name: "should keep the locals assigned beside a method",
			lua: `local head = response:status() .. "\n"
				local a, b, method = 1, 2, response.body
				print(type(a) .. "," .. type(b) .. "," .. type(method))`,
			want: "number,number,function",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext, _ := setupPackagedHooksTest(t, `
				local function pack(a, b) return b and a .. "|" .. b or a end
				return { response = function(response) `+tt.lua+` end }
			`, []domain.ExtensionHook{"response"}, []domain.ExtensionPermission{domain.PermissionHooksRead})
			err := ext.CallResponseHandler(&http.Response{
				Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader("hello")),
			})
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			logs := ext.LogSnapshot()
			if len(logs) != 1 || logs[0].Text != tt.want {
				t.Fatalf("\nwanted:\n1 log %q\ngot:\n%+v", tt.want, logs)
			}
		})
	}
}

func TestRuntime_MarasiModules(t *testing.T) {
	modules := []string{
		"marasi.id",
		"marasi.state",
		"marasi.secrets",
		"marasi.documents",
		"marasi.traffic",
		"marasi.logbook",
		"marasi.launchpad",
		"marasi.emit",
		"marasi.empty_object",
		"marasi.bytes",
		"marasi.error",
		"marasi.null",
		"marasi.log",
		"marasi.scope",
		"marasi.request_builder",

		"marasi.strings",
		"marasi.regex",
		"marasi.crypto",
		"marasi.utils",
		"marasi.random",
		"marasi.encoding",

		"marasi.encoding.base64",
		"marasi.encoding.hex",
		"marasi.encoding.json",
		"marasi.encoding.url",
		"marasi.encoding.html",
	}

	for _, module := range modules {
		t.Run(fmt.Sprintf("%s should not be nil", module), func(t *testing.T) {
			ext, _ := setupTestExtension(t, "")
			val, err := evalInVM(ext, VMRoutes, fmt.Sprintf(`if %s == nil then return "nil" end return "exists"`, module))
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if val != "exists" {
				t.Errorf("\nwanted:\nexists\ngot:\n%v", val)
			}
		})
	}

	removed := []string{
		"marasi.config",
		"marasi.builder",
		"marasi.repo",
		"marasi.gui",
	}
	for _, module := range removed {
		t.Run(fmt.Sprintf("%s should be removed (nil)", module), func(t *testing.T) {
			ext, _ := setupTestExtension(t, "")
			val, err := evalInVM(ext, VMRoutes, fmt.Sprintf(`if %s == nil then return "nil" end return "exists"`, module))
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if val != "nil" {
				t.Errorf("\nwanted:\nnil\ngot:\n%v", val)
			}
		})
	}
}

func TestRuntime_CustomPrint(t *testing.T) {
	tests := []struct {
		name          string
		luaCode       string
		validatorFunc func(t *testing.T, got []ExtensionLog)
	}{
		{
			name:    "basic strings and numbers should log with tabs",
			luaCode: `print("hello", "marasi", 1234)`,
			validatorFunc: func(t *testing.T, got []ExtensionLog) {
				want := "hello\tmarasi\t1234"
				if len(got) != 1 || want != got[0].Text {
					t.Fatalf("\nwanted:\n1 log %q\ngot:\n%+v", want, got)
				}
			},
		},
		{
			name:    "printing nil value should print a 'nil' string and boolean should print string value",
			luaCode: `print(nil,true)`,
			validatorFunc: func(t *testing.T, got []ExtensionLog) {
				want := "nil\ttrue"
				if len(got) != 1 || want != got[0].Text {
					t.Fatalf("\nwanted:\n1 log %q\ngot:\n%+v", want, got)
				}
			},
		},
		{
			name: "print should use tostring for UserData",
			luaCode: `
				local c = marasi.utils:cookie("session_id", "marasi-1234")
				print(c)
			`,
			validatorFunc: func(t *testing.T, got []ExtensionLog) {
				want := "session_id=marasi-1234; Path=/"
				if len(got) != 1 || want != got[0].Text {
					t.Fatalf("\nwanted:\n1 log %q\ngot:\n%+v", want, got)
				}
			},
		},
		{
			name: "calling print multiple times should append to the ExtensionLog ring",
			luaCode: `
				print("test-marasi")
				print("test-2-marasi")
			`,
			validatorFunc: func(t *testing.T, got []ExtensionLog) {
				if len(got) != 2 || got[0].Text != "test-marasi" || got[1].Text != "test-2-marasi" {
					t.Fatalf("\nwanted:\n2 logs\ngot:\n%+v", got)
				}
			},
		},
		{
			name:    "print should add the correct timestamp",
			luaCode: `print("test-marasi")`,
			validatorFunc: func(t *testing.T, got []ExtensionLog) {
				if len(got) != 1 {
					t.Fatalf("\nwanted:\n1 log\ngot:\n%d", len(got))
				}
				diff := time.Since(got[0].Time)
				if diff < 0 || diff > 500*time.Millisecond {
					t.Fatalf("\nwanted:\nrecent timestamp\ngot:\n%v (diff %v)", got[0].Time, diff)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext, _ := setupTestExtension(t, "")
			var onLogCalled []ExtensionLog
			ext.logsMu.Lock()
			ext.OnLog = func(el ExtensionLog) error {
				onLogCalled = append(onLogCalled, el)
				return nil
			}
			ext.logsMu.Unlock()

			if _, err := evalInVM(ext, VMRoutes, tt.luaCode); err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}

			logs := ext.LogSnapshot()
			tt.validatorFunc(t, logs)
			if len(onLogCalled) != len(logs) {
				t.Fatalf("\nwanted:\n%d onLog calls\ngot:\n%d onLog calls", len(logs), len(onLogCalled))
			}
		})
	}
}

func TestRuntime_HelperFunctions(t *testing.T) {
	t.Run("should cast empty []any to map[string]any in asMap", func(t *testing.T) {
		got := asMap([]any{})
		if got == nil || !reflect.DeepEqual(map[string]any{}, got) {
			t.Fatalf("\nwanted:\nempty map\ngot:\n%#v", got)
		}
	})

	t.Run("asMap should return nil for non empty slices", func(t *testing.T) {
		if got := asMap([]any{1}); got != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%#v", got)
		}
	})

	t.Run("asMap should return nil for invalid types", func(t *testing.T) {
		if got := asMap("marasi-test"); got != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%#v", got)
		}
	})
}

func TestExtensionWithLogHandler(t *testing.T) {
	t.Run("should return error if log handler is already set", func(t *testing.T) {
		handler := func(log ExtensionLog) error { return nil }
		option := ExtensionWithLogHandler(handler)
		ext := &Runtime{OnLog: handler}
		err := option(ext)
		if err == nil || !strings.Contains(err.Error(), "already has a log handler") {
			t.Fatalf("\nwanted:\nerror containing 'already has a log handler'\ngot:\n%v", err)
		}
	})
}

func TestGoValue(t *testing.T) {
	t.Run("should convert all supported types correctly", func(t *testing.T) {
		l := lua.NewState()

		l.PushNil()
		l.PushBoolean(true)
		l.PushNumber(42.5)
		l.PushString("test_string")

		l.NewTable()
		l.PushString("key")
		l.PushString("value")
		l.SetTable(-3)

		type testStruct struct{ Data string }
		uData := &testStruct{Data: "custom_data"}
		l.PushUserData(uData)

		l.PushGoFunction(func(l *lua.State) int { return 0 })

		if val := GoValue(l, -1); val != nil {
			t.Errorf("\nwanted:\nnil (for function)\ngot:\n%v", val)
		}
		if val := GoValue(l, -2); val != uData {
			t.Errorf("\nwanted:\n%v\ngot:\n%v", uData, val)
		}
		mapVal := GoValue(l, -3)
		if m, ok := mapVal.(map[string]any); !ok || m["key"] != "value" {
			t.Errorf("\nwanted:\nmap[key:value]\ngot:\n%v", mapVal)
		}
		if val := GoValue(l, -4); val != "test_string" {
			t.Errorf("\nwanted:\ntest_string\ngot:\n%v", val)
		}
		if val := GoValue(l, -5); val != 42.5 {
			t.Errorf("\nwanted:\n42.5\ngot:\n%v", val)
		}
		if val := GoValue(l, -6); val != true {
			t.Errorf("\nwanted:\ntrue\ngot:\n%v", val)
		}
		if val := GoValue(l, -7); val != nil {
			t.Errorf("\nwanted:\nnil\ngot:\n%v", val)
		}
	})
}

func TestParseTable(t *testing.T) {
	run := func(t *testing.T, code string) any {
		t.Helper()
		l := lua.NewState()
		if err := lua.DoString(l, code); err != nil {
			t.Fatalf("lua error: %v", err)
		}
		return ParseTable(l, -1, nil)
	}

	t.Run("should parse sequential array as slice", func(t *testing.T) {
		got := run(t, `return {10, 20, 30}`)
		if want := []any{10.0, 20.0, 30.0}; !reflect.DeepEqual(want, got) {
			t.Errorf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should parse map as map[string]any", func(t *testing.T) {
		got := run(t, `return {name="marasi", ver=1}`).(map[string]any)
		if got["name"] != "marasi" || got["ver"] != 1.0 {
			t.Errorf("\nwanted:\nmap[name:marasi ver:1]\ngot:\n%v", got)
		}
	})

	t.Run("should parse sparse array as map", func(t *testing.T) {
		got := run(t, `local t = {}; t[1] = "first"; t[3] = "third"; return t`).(map[string]any)
		if got["1"] != "first" || got["3"] != "third" {
			t.Errorf("\nwanted:\nmap[1:first 3:third]\ngot:\n%v", got)
		}
	})

	t.Run("should parse mixed keys as map", func(t *testing.T) {
		got := run(t, `return {100, key="val"}`).(map[string]any)
		if got["1"] != 100.0 || got["key"] != "val" {
			t.Errorf("\nwanted:\nmap[1:100 key:val]\ngot:\n%v", got)
		}
	})

	t.Run("should use custom converter if provided", func(t *testing.T) {
		l := lua.NewState()
		if err := lua.DoString(l, `return {1, 2}`); err != nil {
			t.Fatalf("lua error: %v", err)
		}
		got := ParseTable(l, -1, func(l *lua.State, idx int) any {
			val, _ := l.ToNumber(idx)
			return val * 2
		})
		if want := []any{2.0, 4.0}; !reflect.DeepEqual(want, got) {
			t.Errorf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should handle empty table as empty slice", func(t *testing.T) {
		got, ok := run(t, `return {}`).([]any)
		if !ok || len(got) != 0 {
			t.Errorf("\nwanted:\nempty []any\ngot:\n%#v", got)
		}
	})
}
