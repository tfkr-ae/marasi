package extensions

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

func TestMarasiLog(t *testing.T) {
	t.Run("marasi:log should write to proxy log with correct extension ID", func(t *testing.T) {
		ext, mockProxy := setupTestExtension(t, "")

		var capturedLog *domain.Log

		mockProxy.WriteLogFunc = func(level, msg string, opts ...func(*domain.Log) error) error {
			log := &domain.Log{
				Message: msg,
				Level:   level,
			}
			for _, option := range opts {
				if err := option(log); err != nil {
					return err
				}
			}
			capturedLog = log
			return nil
		}

		if _, err := evalInVM(ext, VMRoutes, `marasi:log("hello from lua", "WARN")`); err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		if capturedLog == nil {
			t.Fatal("wanted:\nlog called\ngot:\nnil")
		}

		if capturedLog.Message != "hello from lua" {
			t.Errorf("wanted:\n%q\ngot:\n%q", "hello from lua", capturedLog.Message)
		}

		if capturedLog.Level != "WARN" {
			t.Errorf("wanted:\n%q\ngot:\n%q", "WARN", capturedLog.Level)
		}

		if capturedLog.ExtensionID == nil {
			t.Fatal("wanted:\nextension ID set\ngot:\nnil")
		}

		if *capturedLog.ExtensionID != ext.Data.ID {
			t.Errorf("wanted:\n%v\ngot:\n%v", ext.Data.ID, *capturedLog.ExtensionID)
		}
	})

	t.Run("marasi:log should default to INFO level if not provided", func(t *testing.T) {
		ext, mockProxy := setupTestExtension(t, "")
		var capturedLog *domain.Log

		mockProxy.WriteLogFunc = func(level, msg string, opts ...func(*domain.Log) error) error {
			capturedLog = &domain.Log{Level: level, Message: msg}
			return nil
		}

		if _, err := evalInVM(ext, VMRoutes, `marasi:log("default level check")`); err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		if capturedLog.Level != "INFO" {
			t.Errorf("wanted:\nINFO\ngot:\n%q", capturedLog.Level)
		}
	})

	t.Run("marasi:log should return error string to lua if WriteLog fails", func(t *testing.T) {
		ext, mockProxy := setupTestExtension(t, "")

		mockProxy.WriteLogFunc = func(level, msg string, opts ...func(*domain.Log) error) error {
			return errors.New("log write failed")
		}

		result, err := evalInVM(ext, VMRoutes, `
			local ok, res = pcall(marasi.log, marasi, "fail", "INFO")
			if ok then
				return "expected error"
			end
			return res
		`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		errStr, ok := result.(string)
		if !ok {
			t.Fatalf("wanted:\nstring error\ngot:\n%T", result)
		}

		if !strings.Contains(errStr, "writing log : log write failed") {
			t.Errorf("wanted:\nerror containing 'writing log : log write failed'\ngot:\n%v", errStr)
		}
	})
}

func TestMarasiRequestBuilder(t *testing.T) {
	t.Run("should return a new empty RequestBuilder from marasi:request_builder()", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")

		got, err := evalInVM(ext, VMRoutes, `return marasi:request_builder()`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		builder, ok := got.(*RequestBuilder)
		if !ok {
			t.Fatalf("\nwanted:\n*RequestBuilder\ngot:\n%T", got)
		}

		if builder.method != "" {
			t.Errorf("\nwanted:\nempty method\ngot:\n%q", builder.method)
		}
		if builder.body != "" {
			t.Errorf("\nwanted:\nempty body\ngot:\n%q", builder.body)
		}
		if builder.url.String() != "" {
			t.Errorf("\nwanted:\nempty url\ngot:\n%q", builder.url.String())
		}
		if len(builder.headers) != 0 {
			t.Errorf("\nwanted:\n0 headers\ngot:\n%d", len(builder.headers))
		}
		if len(builder.cookies) != 0 {
			t.Errorf("\nwanted:\n0 cookies\ngot:\n%d", len(builder.cookies))
		}
		if len(builder.metadata) != 0 {
			t.Errorf("\nwanted:\n0 metadata items\ngot:\n%d", len(builder.metadata))
		}
	})

	t.Run("should initialize builder from request with marasi:request_builder(req)", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")

		bodyContent := `{"marasi":"app"}`
		req, _ := http.NewRequest("POST", "https://marasi.app/test", strings.NewReader(bodyContent))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Add("X-Custom", "Marasi")

		setVMGlobal(ext, VMHooks, "test_req", "req", &Request{Request: req})

		got, err := evalInVM(ext, VMHooks, `return marasi:request_builder(test_req)`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		builder, ok := got.(*RequestBuilder)
		if !ok {
			t.Fatalf("\nwanted:\n*RequestBuilder\ngot:\n%T", got)
		}

		if builder.method != "POST" {
			t.Errorf("\nwanted:\nPOST\ngot:\n%q", builder.method)
		}
		if builder.url.String() != "https://marasi.app/test" {
			t.Errorf("\nwanted:\nhttps://marasi.app/test\ngot:\n%q", builder.url.String())
		}
		if builder.body != bodyContent {
			t.Errorf("\nwanted:\n%q\ngot:\n%q", bodyContent, builder.body)
		}
		if !reflect.DeepEqual(builder.headers, req.Header) {
			t.Errorf("\nwanted:\n%v\ngot:\n%v", req.Header, builder.headers)
		}
		if !reflect.DeepEqual(builder.cookies, req.Cookies()) {
			t.Errorf("\nwanted:\n%v\ngot:\n%v", req.Cookies(), builder.cookies)
		}
	})

	t.Run("should error with invalid arguments to marasi:request_builder()", func(t *testing.T) {
		ext, _ := setupTestExtension(t, "")

		result, err := evalInVM(ext, VMRoutes, `
			local ok, res = pcall(marasi.request_builder, marasi, "not-a-request-object")
			if ok then
				return "expected error"
			end
			return res
		`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		errStr, ok := result.(string)
		if !ok {
			t.Fatalf("\nwanted:\nstring error\ngot:\n%T", result)
		}

		if !strings.Contains(errStr, "expected request object") {
			t.Errorf("\nwanted:\nerror containing 'expected request object'\ngot:\n%v", errStr)
		}
	})
}

func TestMarasiScope(t *testing.T) {
	t.Run("marasi:scope() should return the scope user data", func(t *testing.T) {
		ext, mockProxy := setupTestExtension(t, "")
		want := scope.NewMemory()

		mockProxy.GetScopeFunc = func() (*scope.Store, error) {
			return want, nil
		}

		got, err := evalInVM(ext, VMRoutes, `return marasi:scope()`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}
		if got != want {
			t.Errorf("wanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should raise error from marasi:scope() if GetScope fails", func(t *testing.T) {
		ext, mockProxy := setupTestExtension(t, "")

		mockProxy.GetScopeFunc = func() (*scope.Store, error) {
			return nil, errors.New("scope error")
		}

		result, err := evalInVM(ext, VMRoutes, `
			local ok, res = pcall(marasi.scope, marasi)
			if ok then
				return "expected error"
			end
			return res
		`)
		if err != nil {
			t.Fatalf("executing lua: %v", err)
		}

		errStr, ok := result.(string)
		if !ok {
			t.Fatalf("wanted:\nstring error\ngot:\n%T", result)
		}

		if !strings.Contains(errStr, "getting scope : scope error") {
			t.Errorf("wanted:\nerror containing 'getting scope : scope error'\ngot:\n%v", errStr)
		}
	})
}
