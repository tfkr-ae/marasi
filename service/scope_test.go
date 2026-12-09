package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
)

func TestScopeCheckValidation(t *testing.T) {
	t.Parallel()

	t.Run("should validate the body and URL before checking for a missing scope", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		tests := []struct {
			name   string
			body   string
			status int
			want   string
		}{
			{name: "non-object body", body: `[]`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "invalid JSON", body: `{`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "extra JSON after object", body: `{"url":"https://example.com"} {}`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "missing URL", body: `{}`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "null URL", body: `{"url":null}`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "non-string URL", body: `{"url":17}`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "unknown field", body: `{"url":"https://example.com","extra":true}`, status: http.StatusBadRequest, want: "invalid_scope_request"},
			{name: "empty URL", body: `{"url":""}`, status: http.StatusBadRequest, want: "bad_request"},
			{name: "whitespace URL", body: `{"url":" \t "}`, status: http.StatusBadRequest, want: "bad_request"},
			{name: "unparseable URL", body: `{"url":"https://%zz"}`, status: http.StatusBadRequest, want: "bad_request"},
			{name: "unclosed IPv6 host", body: `{"url":"https://[::1"}`, status: http.StatusBadRequest, want: "bad_request"},
			{name: "valid URL and missing scope", body: `{"url":"https://example.com"}`, status: http.StatusNotFound, want: "not_found"},
		}
		for _, test := range tests {
			t.Run("should reject "+test.name, func(t *testing.T) {
				request := httptest.NewRequest(http.MethodPost, "/scope/check", strings.NewReader(test.body))
				response := httptest.NewRecorder()
				server.ServeHTTP(response, request)

				want := `{"error":"` + test.want + `"}` + "\n"
				if response.Code != test.status || response.Body.String() != want {
					t.Fatalf("\nwanted:\n%d %s\ngot:\n%d %s", test.status, want, response.Code, response.Body.String())
				}
			})
		}
		select {
		case event := <-subscriber.events:
			t.Fatalf("\nwanted:\nno event\ngot:\n%s", event.name)
		default:
		}
	})

	t.Run("should return method not allowed and not found for unknown routes", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		for _, test := range []struct {
			method string
			path   string
			status int
		}{
			{method: http.MethodGet, path: "/scope/check", status: http.StatusMethodNotAllowed},
			{method: http.MethodPost, path: "/scope/unknown", status: http.StatusNotFound},
		} {
			request := httptest.NewRequest(test.method, test.path, nil)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("\n%s %s wanted:\n%d\ngot:\n%d", test.method, test.path, test.status, response.Code)
			}
		}
	})
}
