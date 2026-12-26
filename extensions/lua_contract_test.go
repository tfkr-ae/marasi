package extensions

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// failingReader fails every read with message.
type failingReader string

func (r failingReader) Read([]byte) (int, error) { return 0, errors.New(string(r)) }

// setGlobalObject puts value in the Lua global name as a registered type.
func setGlobalObject(ext *Runtime, name, typeName string, value any) {
	ext.LuaState.PushUserData(value)
	lua.SetMetaTableNamed(ext.LuaState, typeName)
	ext.LuaState.SetGlobal(name)
}

// luaError is the error value a pcall of code catches, "" for none.
func luaError(t *testing.T, ext *Runtime, code string) string {
	t.Helper()
	if err := ext.ExecuteLua("failure = nil\nlocal ok, err = pcall(function() " + code + " end)\nif not ok then failure = tostring(err) end"); err != nil {
		t.Fatalf("running %q: %v", code, err)
	}
	failure, _ := ext.GetGlobal("failure").(string)
	return failure
}

func TestLuaErrors_KeepTheirText(t *testing.T) {
	const cause = "dial [fe80::1%en0]: %s 100%"

	t.Run("should report a log error that holds percent signs", func(t *testing.T) {
		ext, proxy := setupTestExtension(t, "")
		proxy.WriteLogFunc = func(string, string, ...func(*domain.Log) error) error { return errors.New(cause) }
		if got := luaError(t, ext, `marasi:log("x")`); !strings.HasSuffix(got, "writing log : "+cause) {
			t.Fatalf("\nwanted:\nan error ending %q\ngot:\n%q", cause, got)
		}
	})

	t.Run("should report a body error that holds percent signs", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		body := io.NopCloser(failingReader(cause))
		setGlobalObject(ext, "r", "req", &Request{Request: &http.Request{Body: body, Header: http.Header{}}})
		setGlobalObject(ext, "s", "res", &http.Response{Body: body})
		for _, code := range []string{"r:body()", "s:body()"} {
			if got := luaError(t, ext, code); !strings.HasSuffix(got, "reading body : "+cause) {
				t.Errorf("%s\nwanted:\nan error ending %q\ngot:\n%q", code, cause, got)
			}
		}
	})

	t.Run("should say why a default scope policy was refused", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		got := luaError(t, ext, `marasi:scope():set_default("invalid")`)
		if !strings.Contains(got, `setting the default policy to "invalid": `) || strings.Contains(got, "lua_pushfstring") {
			t.Fatalf("\nwanted:\nthe scope's refusal\ngot:\n%q", got)
		}
	})

	t.Run("should say why settings could not be read", func(t *testing.T) {
		ext, proxy := setupTestExtension(t, "")
		proxy.GetExtensionRepoFunc = func() (domain.ExtensionRepository, error) { return &failingSettingsRepo{}, nil }
		id := uuid.New()
		if err := ext.ExecuteLua(`extension_id = "` + id.String() + `"`); err != nil {
			t.Fatal(err)
		}
		want := "getting extension " + id.String() + " settings: settings are gone"
		if got := luaError(t, ext, "marasi.settings:get()"); !strings.HasSuffix(got, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})
}

type failingSettingsRepo struct{ mockExtensionRepo }

func (*failingSettingsRepo) GetExtensionSettingsByUUID(uuid.UUID) (map[string]any, error) {
	return nil, errors.New("settings are gone")
}

func TestGetExtensionID_IgnoresOtherTypes(t *testing.T) {
	for _, value := range []string{"true", "{}", "function() end", "12"} {
		t.Run("should return no id when extension_id is "+value, func(t *testing.T) {
			ext, _ := setupTestExtension(t, "extension_id = "+value)
			if got := GetExtensionID(ext.LuaState); got != uuid.Nil {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", uuid.Nil, got)
			}
		})
	}
}

func TestAESCBC_RefusesPaddingOverOneBlock(t *testing.T) {
	t.Run("should refuse 32 bytes of padding", func(t *testing.T) {
		key, iv := make([]byte, 16), make([]byte, aes.BlockSize)
		block, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		data := []byte(strings.Repeat(" ", 32)) // 32 bytes of value 32
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(data, data)
		ext, _ := setupTestExtension(t, "")
		code := `marasi.crypto.aes.cbc:decrypt("` + hex.EncodeToString(key) + `", "` + hex.EncodeToString(data) + `", "` + hex.EncodeToString(iv) + `")`
		if got := luaError(t, ext, code); !strings.Contains(got, "invalid padding") {
			t.Fatalf("\nwanted:\ninvalid padding\ngot:\n%q", got)
		}
	})
}

func TestLuaNilReturns(t *testing.T) {
	t.Run("should return one nil for a value that is missing", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		setGlobalObject(ext, "r", "req", &Request{Request: httptest.NewRequest(http.MethodGet, "http://example.com/", nil)})
		setGlobalObject(ext, "s", "res", &http.Response{})
		for _, call := range []string{"r:id()", `r:cookie("session")`, "s:id()", "s:method()"} {
			if err := ext.ExecuteLua(`count = select("#", ` + call + `); value = tostring(` + call + `)`); err != nil {
				t.Errorf("%s: %v", call, err)
				continue
			}
			if count, value := ext.GetGlobal("count"), ext.GetGlobal("value"); count != float64(1) || value != "nil" {
				t.Errorf("%s\nwanted:\n1 value, nil\ngot:\n%v values, %v", call, count, value)
			}
		}
	})
}

func TestSetMetadata_Arguments(t *testing.T) {
	ext, proxy := setupTestExtension(t, "")
	traffic := &mockTrafficRepo{metadataStore: map[uuid.UUID]map[string]any{}}
	proxy.GetTrafficRepoFunc = func() (domain.TrafficRepository, error) { return traffic, nil }
	setGlobalObject(ext, "r", "req", &Request{Request: httptest.NewRequest(http.MethodGet, "http://example.com/", nil), Metadata: map[string]any{}})
	setGlobalObject(ext, "w", "wsmsg", &marasiws.Message{})
	setGlobalObject(ext, "b", "RequestBuilder", NewRequestBuilder(http.DefaultClient))
	repoCall := `marasi.repo:set_metadata("` + uuid.NewString() + `", `

	for _, call := range []string{"r:set_metadata(", "w:set_metadata(", "b:set_metadata(", repoCall} {
		t.Run("should accept an empty table and refuse anything but a key-value table in "+call, func(t *testing.T) {
			if got := luaError(t, ext, call+"{})"); got != "" {
				t.Errorf("an empty table\nwanted:\nno error\ngot:\n%q", got)
			}
			for _, bad := range []string{`"x"`, "nil", `{"a", "b"}`} {
				if got := luaError(t, ext, call+bad+")"); !strings.Contains(got, "metadata must be a key-value table") {
					t.Errorf("%s\nwanted:\nmetadata must be a key-value table\ngot:\n%q", bad, got)
				}
			}
		})
	}
}

func TestRequestBuilder_SendLeavesTheBuilderAlone(t *testing.T) {
	var mu sync.Mutex
	var cookies []string
	origin := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		cookies = append(cookies, strings.Join(r.Header.Values("Cookie"), " | "))
	}))
	defer origin.Close()
	sent := func() []string {
		mu.Lock()
		defer mu.Unlock()
		defer func() { cookies = nil }()
		return cookies
	}

	t.Run("should send each cookie once on every send", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		builder := NewRequestBuilder(origin.Client())
		builder.cookies = []*http.Cookie{{Name: "s", Value: "1"}}
		setGlobalObject(ext, "b", "RequestBuilder", builder)
		if err := ext.ExecuteLua(`b:set_method("GET"):set_url("` + origin.URL + `"); b:send(); b:send()`); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(sent(), ", "); got != "s=1, s=1" {
			t.Errorf("\nwanted:\ns=1, s=1\ngot:\n%s", got)
		}
		if len(builder.headers) != 0 || len(builder.metadata) != 0 {
			t.Errorf("\nwanted:\nno headers or metadata added\ngot:\n%v %v", builder.headers, builder.metadata)
		}
	})

	t.Run("should send the cookies of the request it was made from once, and keep what is not a cookie", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		req := httptest.NewRequest(http.MethodGet, origin.URL, nil)
		req.Header.Set("Cookie", "a=1; b=2; =odd")
		setGlobalObject(ext, "r", "req", &Request{Request: req})
		if err := ext.ExecuteLua(`marasi:builder(r):send()`); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(sent(), ", "); strings.Count(got, "a=1") != 1 || strings.Count(got, "b=2") != 1 || !strings.Contains(got, "=odd") {
			t.Fatalf("\nwanted:\na=1, b=2 and =odd once each\ngot:\n%s", got)
		}
		if got := req.Header.Get("Cookie"); got != "a=1; b=2; =odd" {
			t.Fatalf("the request's own header\nwanted:\nunchanged\ngot:\n%q", got)
		}
	})
}

func TestSendAsync(t *testing.T) {
	t.Run("should leave the extension free while the response body is on its way", func(t *testing.T) {
		headed, release := make(chan struct{}), make(chan struct{})
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			close(headed)
			<-release
			_, _ = io.WriteString(w, "late")
		}))
		defer origin.Close()
		ext, _ := setupTestExtension(t, "function ping() end")
		if err := ext.ExecuteLua(`marasi:builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function(res) got = res:body() end)`); err != nil {
			t.Fatal(err)
		}
		<-headed
		// Long enough for the client to have read the head.
		time.Sleep(50 * time.Millisecond)
		called := make(chan error, 1)
		go func() { called <- ext.CallFunctionContext(context.Background(), "ping") }()
		select {
		case err := <-called:
			if err != nil {
				t.Errorf("calling ping: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("a call waited for the response body")
		}
		close(release)
		ext.WaitExecution()
		if got := ext.GetGlobal("got"); got != "late" {
			t.Fatalf("\nwanted:\nlate\ngot:\n%v", got)
		}
	})

	t.Run("should log an error its callback raises", func(t *testing.T) {
		origin := httptest.NewServer(http.NotFoundHandler())
		defer origin.Close()
		logged := make(chan string, 1)
		ext, proxy := setupTestExtension(t, "")
		proxy.WriteLogFunc = func(level, message string, _ ...func(*domain.Log) error) error {
			logged <- level + " " + message
			return nil
		}
		if err := ext.ExecuteLua(`marasi:builder():set_method("GET"):set_url("` + origin.URL + `"):send_async(function() error("boom") end)`); err != nil {
			t.Fatal(err)
		}
		ext.WaitExecution()
		select {
		case got := <-logged:
			if !strings.HasPrefix(got, "ERROR Running send_async callback : ") || !strings.HasSuffix(got, "boom") {
				t.Fatalf("\nwanted:\nthe callback's error\ngot:\n%q", got)
			}
		default:
			t.Fatal("\nwanted:\na proxy log\ngot:\nnone")
		}
	})
}
