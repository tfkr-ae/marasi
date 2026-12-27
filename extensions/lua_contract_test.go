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

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// failingReader fails every read with message.
type failingReader string

func (r failingReader) Read([]byte) (int, error) { return 0, errors.New(string(r)) }

// luaErrorInVM is the error value a pcall of code catches in kind VM, "" for none.
func luaErrorInVM(t *testing.T, ext *Runtime, kind VMScope, code string) string {
	t.Helper()
	got, err := evalInVM(ext, kind, "local ok, err = pcall(function() "+code+" end)\nif not ok then return tostring(err) end\nreturn \"\"")
	if err != nil {
		t.Fatalf("running %q: %v", code, err)
	}
	failure, _ := got.(string)
	return failure
}

// luaError is the error value a pcall of code catches in the routes VM, "" for none.
func luaError(t *testing.T, ext *Runtime, code string) string {
	return luaErrorInVM(t, ext, VMRoutes, code)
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
		setVMGlobal(ext, VMHooks, "r", "req", &Request{Request: &http.Request{Body: body, Header: http.Header{}}})
		setVMGlobal(ext, VMHooks, "s", "res", &http.Response{Body: body})
		for _, code := range []string{"r:body()", "s:body()"} {
			if got := luaErrorInVM(t, ext, VMHooks, code); !strings.HasSuffix(got, "reading body : "+cause) {
				t.Errorf("%s\nwanted:\nan error ending %q\ngot:\n%q", code, cause, got)
			}
		}
	})

	t.Run("should say why a scope rule was refused", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")
		got := luaError(t, ext, `marasi:scope():add_rule({ action = "invalid", host = "%s" })`)
		if !strings.Contains(got, "adding a rule:") || strings.Contains(got, "lua_pushfstring") {
			t.Fatalf("\nwanted:\nthe scope's refusal\ngot:\n%q", got)
		}
	})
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
		setVMGlobal(ext, VMHooks, "r", "req", &Request{Request: httptest.NewRequest(http.MethodGet, "http://example.com/", nil)})
		setVMGlobal(ext, VMHooks, "s", "res", &http.Response{})
		for _, call := range []string{"r:id()", `r:cookie("session")`, "s:id()", "s:method()"} {
			got, err := evalInVM(ext, VMHooks, `return { count = select("#", `+call+`), value = tostring(`+call+`) }`)
			if err != nil {
				t.Errorf("%s: %v", call, err)
				continue
			}
			m := got.(map[string]any)
			if m["count"] != float64(1) || m["value"] != "nil" {
				t.Errorf("%s\nwanted:\n1 value, nil\ngot:\n%v", call, m)
			}
		}
	})
}

func TestSetMetadata_Arguments(t *testing.T) {
	ext, proxy := setupTestExtension(t, "")
	traffic := &mockTrafficRepo{metadataStore: map[uuid.UUID]map[string]any{}}
	proxy.GetTrafficRepoFunc = func() (domain.TrafficRepository, error) { return traffic, nil }
	setVMGlobal(ext, VMHooks, "r", "req", &Request{Request: httptest.NewRequest(http.MethodGet, "http://example.com/", nil), Metadata: map[string]any{}})
	setVMGlobal(ext, VMHooks, "w", "wsmsg", &marasiws.Message{})
	setVMGlobal(ext, VMRoutes, "b", "RequestBuilder", NewRequestBuilder(http.DefaultClient))
	trafficCall := `marasi:traffic():set_metadata("` + uuid.NewString() + `", `

	for _, tc := range []struct {
		kind VMScope
		call string
	}{
		{VMHooks, "r:set_metadata("},
		{VMHooks, "w:set_metadata("},
		{VMRoutes, "b:set_metadata("},
		{VMRoutes, trafficCall},
	} {
		t.Run("should accept an empty table and refuse anything but a key-value table in "+tc.call, func(t *testing.T) {
			if got := luaErrorInVM(t, ext, tc.kind, tc.call+"{})"); got != "" {
				t.Errorf("an empty table\nwanted:\nno error\ngot:\n%q", got)
			}
			for _, bad := range []string{`"x"`, "nil", `{"a", "b"}`} {
				if got := luaErrorInVM(t, ext, tc.kind, tc.call+bad+")"); !strings.Contains(got, "metadata must be a key-value table") {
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
		setVMGlobal(ext, VMRoutes, "b", "RequestBuilder", builder)
		if _, err := evalInVM(ext, VMRoutes, `b:set_method("GET"):set_url("`+origin.URL+`"); b:send(); b:send()`); err != nil {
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
		setVMGlobal(ext, VMRoutes, "r", "req", &Request{Request: req})
		if _, err := evalInVM(ext, VMRoutes, `marasi:request_builder(r):send()`); err != nil {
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
		ext, _ := setupTestExtension(t, "")
		if _, err := evalInVM(ext, VMRoutes, `marasi:request_builder():set_method("GET"):set_url("`+origin.URL+`"):send_async(function(res) marasi:state():set("got", res:body()) end)`); err != nil {
			t.Fatal(err)
		}
		<-headed
		// Long enough for the client to have read the head.
		time.Sleep(50 * time.Millisecond)
		called := make(chan error, 1)
		go func() {
			_, err := ext.CallRoute(context.Background(), "noop", nil)
			called <- err
		}()
		select {
		case err := <-called:
			if err != nil {
				t.Errorf("calling noop: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("a call waited for the response body")
		}
		close(release)
		ext.WaitExecution()
		got, err := evalInVM(ext, VMRoutes, `return marasi:state():get("got")`)
		if err != nil || got != "late" {
			t.Fatalf("\nwanted:\nlate\ngot:\n%v (err=%v)", got, err)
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
		if _, err := evalInVM(ext, VMRoutes, `marasi:request_builder():set_method("GET"):set_url("`+origin.URL+`"):send_async(function() error("boom") end)`); err != nil {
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
