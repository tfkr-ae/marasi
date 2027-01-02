package service

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestExtensionNotifyEvent(t *testing.T) {
	t.Parallel()

	const pairID = "01937d13-9632-7f84-add5-14ec2c2c7f43"
	server, _, reader := openExtensionEventServer(t)
	ext := installAndApproveTestPackage(t, server, map[string]string{
		"manifest.json": `{"id":"tfkr/notifier","name":"Notifier","version":"1.0.0"}`,
		"index.json":    `{"hooks":[],"routes":{"send":{}}}`,
		"routes.lua":    `return { send = function(input) marasi:emit(input.event, input.payload) return { ok = true } end }`,
	})
	for _, want := range []string{"rig.added", "rig.updated"} {
		if got := nextHTTPServiceEvent(t, reader); got.name != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got.name)
		}
	}
	send := func(body string) (int, string) {
		response := requestControlAPI(server, http.MethodPost, "/rigs/"+ext.ID.String()+"/fn/send", body)
		return response.Code, response.Body.String()
	}
	nextExtensionEvent := func(t *testing.T) (name string, payload any) {
		t.Helper()
		got := nextHTTPServiceEvent(t, reader)
		var event struct {
			Event     string `json:"event"`
			PackageID string `json:"package_id"`
			Payload   any    `json:"payload"`
		}
		if err := json.Unmarshal(got.data, &event); err != nil {
			t.Fatal(err)
		}
		if got.name != "rig.event" || event.PackageID != "tfkr/notifier" {
			t.Fatalf("\nwanted:\nextension.event from tfkr/notifier\ngot:\n%s %s", got.name, got.data)
		}
		return event.Event, event.Payload
	}

	for _, test := range []struct{ name, payload, want string }{
		{"a message alone", `{"message":"Done"}`, `{"message":"Done"}`},
		{"a pair", `{"message":"Done","open":{"type":"pair","id":"` + pairID + `"}}`, `{"message":"Done","open":{"type":"pair","id":"` + pairID + `"}}`},
		{"a query", `{"message":"Done","open":{"type":"query","query":"highlight = 3"}}`, `{"message":"Done","open":{"type":"query","query":"highlight = 3"}}`},
		{"its own interface", `{"message":"Done","open":{"type":"interface"}}`, `{"message":"Done","open":{"type":"interface"}}`},
		{"its own interface with focus", `{"message":"Done","open":{"type":"interface","focus":"bypass-42"}}`, `{"message":"Done","open":{"type":"interface","focus":"bypass-42"}}`},
		{"no extra id on interface open", `{"message":"Done","open":{"type":"interface","id":"` + pairID + `"}}`, `{"message":"Done"}`},
		{"no extra rig_id on interface open", `{"message":"Done","open":{"type":"interface","rig_id":"` + pairID + `","focus":"bypass-42"}}`, `{"message":"Done"}`},
		{"no blank focus on interface open", `{"message":"Done","open":{"type":"interface","focus":"   "}}`, `{"message":"Done"}`},
		{"no web address", `{"message":"Done","open":{"type":"url","url":"https://marasi.app"}}`, `{"message":"Done"}`},
		{"no malformed id", `{"message":"Done","open":{"type":"finding","id":"../settings"}}`, `{"message":"Done"}`},
	} {
		t.Run("should send notify with "+test.name, func(t *testing.T) {
			if code, body := send(`{"event":"notify","payload":` + test.payload + `}`); code != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", code, body)
			}
			var want any
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if name, got := nextExtensionEvent(t); name != "notify" || !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\nnotify %v\ngot:\n%s %v", want, name, got)
			}
		})
	}

	t.Run("should raise an error for notify without a message", func(t *testing.T) {
		for _, payload := range []string{`null`, `"Done"`, `{}`, `{"message":" "}`, `{"message":7}`, `{"open":{"type":"pair","id":"` + pairID + `"}}`} {
			if code, body := send(`{"event":"notify","payload":` + payload + `}`); code != http.StatusBadRequest || !strings.Contains(body, "notify needs a message") {
				t.Errorf("%s\nwanted:\n400 notify needs a message\ngot:\n%d %s", payload, code, body)
			}
			// The error reaches the log, and no notification comes before it.
			if got := nextHTTPServiceEvent(t, reader); got.name == "rig.event" {
				t.Errorf("%s\nwanted:\nno notification\ngot:\n%s", payload, got.data)
			}
		}
	})
}
