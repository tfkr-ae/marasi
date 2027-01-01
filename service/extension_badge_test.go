package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestExtensionBadgeEvent(t *testing.T) {
	t.Parallel()

	server, _, reader := openExtensionEventServer(t)
	ext := installAndApproveTestPackage(t, server, map[string]string{
		"manifest.json": `{"id":"tfkr/badger","name":"Badger","version":"1.0.0","permissions":["hooks:read"]}`,
		"index.json":    `{"hooks":["request"],"routes":{"send":{},"send_empty":{},"send_nil":{},"send_empty_object":{},"readonly_emit":{"readonly":true}}}`,
		"hooks.lua": `return {
			request = function(req)
				marasi:emit("badge", { count = 4, tone = "warning" })
			end,
		}`,
		"routes.lua": `return {
			send = function(input)
				marasi:emit("badge", input.payload)
				return { ok = true }
			end,
			send_empty = function()
				marasi:emit("badge", {})
				return { ok = true }
			end,
			send_nil = function()
				marasi:emit("badge")
				return { ok = true }
			end,
			send_empty_object = function()
				marasi:emit("badge", marasi:empty_object())
				return { ok = true }
			end,
			readonly_emit = {
				readonly = true,
				handler = function()
					marasi:emit("badge", { count = 1 })
					return { ok = true }
				end,
			},
		}`,
	})
	for _, want := range []string{"rig.added", "rig.updated"} {
		if got := nextHTTPServiceEvent(t, reader); got.name != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got.name)
		}
	}

	callRoute := func(route, body string) (int, string) {
		response := requestControlAPI(server, http.MethodPost, "/rigs/"+ext.ID.String()+"/fn/"+route, body)
		return response.Code, response.Body.String()
	}

	nextBadgeEvent := func(t *testing.T) any {
		t.Helper()
		got := readStreamFrame(t, reader)
		if got.id != "" {
			t.Fatalf("\nwanted:\nlive-only rig.event without SSE id\ngot:\nid=%q", got.id)
		}
		var event struct {
			ID        string `json:"id"`
			Event     string `json:"event"`
			PackageID string `json:"package_id"`
			Payload   any    `json:"payload"`
		}
		if err := json.Unmarshal([]byte(got.data), &event); err != nil {
			t.Fatal(err)
		}
		if got.name != "rig.event" || event.ID != ext.ID.String() || event.PackageID != "tfkr/badger" || event.Event != domain.ExtensionEventBadge {
			t.Fatalf("\nwanted:\nrig.event badge from %s\ngot:\n%s %s", ext.ID, got.name, got.data)
		}
		return event.Payload
	}

	for _, test := range []struct {
		name, route, body, want string
	}{
		{"count and error tone", "send", `{"payload":{"count":3,"tone":"error"}}`, `{"count":3,"tone":"error"}`},
		{"count alone", "send", `{"payload":{"count":5}}`, `{"count":5}`},
		{"dot and warning tone", "send", `{"payload":{"dot":true,"tone":"warning"}}`, `{"dot":true,"tone":"warning"}`},
		{"count and dot and neutral tone", "send", `{"payload":{"count":2,"dot":true,"tone":"neutral"}}`, `{"count":2,"dot":true,"tone":"neutral"}`},
		{"zero count with dot true", "send", `{"payload":{"count":0,"dot":true,"tone":"warning"}}`, `{"dot":true,"tone":"warning"}`},
		{"clear with count zero", "send", `{"payload":{"count":0}}`, `{}`},
		{"clear with dot false", "send", `{"payload":{"dot":false}}`, `{}`},
		{"clear with count zero and dot false", "send", `{"payload":{"count":0,"dot":false}}`, `{}`},
		{"clear with count zero and tone", "send", `{"payload":{"count":0,"tone":"error"}}`, `{}`},
		{"clear with empty Lua table", "send_empty", `{}`, `{}`},
		{"clear with omitted payload", "send_nil", `{}`, `{}`},
		{"clear with marasi:empty_object()", "send_empty_object", `{}`, `{}`},
		{"clear with explicit null payload", "send", `{"payload":null}`, `{}`},
	} {
		t.Run("should emit badge for "+test.name, func(t *testing.T) {
			if code, body := callRoute(test.route, test.body); code != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", code, body)
			}
			var want any
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if got := nextBadgeEvent(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
			}
		})
	}

	t.Run("should raise an error and emit nothing for invalid badge payloads", func(t *testing.T) {
		for _, test := range []struct {
			payload string
			wantErr string
		}{
			{`{"count":-1}`, "non-negative integer"},
			{`{"count":1.5}`, "non-negative integer"},
			{`{"count":"3"}`, "non-negative integer"},
			{`{"dot":"yes"}`, "boolean"},
			{`{"count":1,"tone":"info"}`, "tone"},
			{`{"count":0,"tone":"danger"}`, "tone"},
			{`{"count":1,"rig_id":"` + ext.ID.String() + `"}`, "unknown field"},
			{`"3"`, "object"},
			{`7`, "object"},
			{`true`, "object"},
			{`[1,2]`, "object"},
		} {
			if code, body := callRoute("send", `{"payload":`+test.payload+`}`); code != http.StatusBadRequest || !strings.Contains(body, test.wantErr) {
				t.Errorf("%s\nwanted:\n400 containing %q\ngot:\n%d %s", test.payload, test.wantErr, code, body)
			}
			if got := nextHTTPServiceEvent(t, reader); got.name == "rig.event" {
				t.Errorf("%s\nwanted:\nno badge event\ngot:\n%s", test.payload, got.data)
			}
		}
	})

	t.Run("should block badge emit inside readonly routes", func(t *testing.T) {
		code, body := callRoute("readonly_emit", `{}`)
		if code != http.StatusBadRequest || !strings.Contains(body, "readonly") {
			t.Fatalf("\nwanted:\n400 readonly refusal\ngot:\n%d %s", code, body)
		}
		if got := nextHTTPServiceEvent(t, reader); got.name == "rig.event" {
			t.Fatalf("\nwanted:\nno badge event from readonly route\ngot:\n%s", got.data)
		}
	})

	t.Run("should emit badge from hooks VM on proxied traffic", func(t *testing.T) {
		hookServer, _, listener := newFullExtensionEventServer(t)
		httpServer := httptest.NewServer(hookServer)
		defer httpServer.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer origin.Close()

		status, err := listener.Start(context.Background(), listenerSettings("127.0.0.1", 0))
		if err != nil {
			t.Fatalf("starting proxy listener: %v", err)
		}

		hookExt := installAndApproveTestPackage(t, hookServer, map[string]string{
			"manifest.json": `{"id":"tfkr/hook-badger","name":"Hook Badger","version":"1.0.0","permissions":["hooks:read"]}`,
			"index.json":    `{"hooks":["request"],"routes":{}}`,
			"hooks.lua": `return {
				request = function(req)
					marasi:emit("badge", { count = 4, tone = "warning" })
				end,
			}`,
		})

		sseResp, sseReader := connectResumedStream(t, httpServer.URL, "", "")
		defer sseResp.Body.Close()

		proxyURL, err := url.Parse("http://" + *status.ProxyListener)
		if err != nil {
			t.Fatalf("parsing proxy url: %v", err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
		resp, err := client.Get(origin.URL + "/badge-hook")
		if err != nil {
			t.Fatalf("proxied GET: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()

		evFrame := readUntilSSE(t, sseReader, "rig.event")
		if evFrame.id != "" {
			t.Fatalf("\nwanted:\nlive-only rig.event without SSE id\ngot:\nid=%q", evFrame.id)
		}
		var event struct {
			ID      string         `json:"id"`
			Event   string         `json:"event"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal([]byte(evFrame.data), &event); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"count": float64(4), "tone": "warning"}
		if event.ID != hookExt.ID.String() || event.Event != domain.ExtensionEventBadge || !reflect.DeepEqual(event.Payload, want) {
			t.Fatalf("\nwanted:\nbadge %v from %s\ngot:\n%s %v from %s", want, hookExt.ID, event.Event, event.Payload, event.ID)
		}
	})
}
