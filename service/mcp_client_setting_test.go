package service

import (
	"encoding/json"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestMCPClientSettingTools(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should set, read, list and delete a setting", func(t *testing.T) {
		const value = `{"order":["host","<path>"],"id":9007199254740993}`
		for _, key := range []string{"ledger/columns", "ledger/view", "theme"} {
			set := mcpCall[domain.ClientSetting](t, client, "settings_set", map[string]any{"client": "agent", "key": key, "value": json.RawMessage(value), "project_token": token})
			if set.Client != "agent" || set.Key != key || !sameJSON(t, set.Value, []byte(value)) {
				t.Fatalf("\nwanted:\nagent %s %s\ngot:\n%+v", key, value, set)
			}
		}
		got := mcpCall[domain.ClientSetting](t, client, "settings_get", map[string]any{"client": "agent", "key": "ledger/columns"})
		if !sameJSON(t, got.Value, []byte(value)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", value, got.Value)
		}
		list := mcpCall[clientSettingList](t, client, "settings_list", map[string]any{"client": "agent", "prefix": "ledger/", "project_token": token})
		if len(list.Items) != 2 || list.Items[0].Key != "ledger/columns" || list.Items[1].Key != "ledger/view" {
			t.Fatalf("\nwanted:\nledger/columns and ledger/view\ngot:\n%+v", list.Items)
		}
		deleted := mcpCall[clientSettingAddress](t, client, "settings_delete", map[string]any{"client": "agent", "key": "ledger/view", "project_token": token})
		if deleted != (clientSettingAddress{Client: "agent", Key: "ledger/view"}) {
			t.Fatalf("\nwanted:\nagent ledger/view\ngot:\n%+v", deleted)
		}
		client.refuse(t, "settings_get", map[string]any{"client": "agent", "key": "ledger/view"}, "not_found")
	})

	t.Run("should list no settings, and store null and empty values as they are", func(t *testing.T) {
		if list := mcpCall[clientSettingList](t, client, "settings_list", map[string]any{"client": "nobody"}); len(list.Items) != 0 {
			t.Fatalf("\nwanted:\nno settings\ngot:\n%+v", list.Items)
		}
		for _, value := range []string{`null`, `[]`, `""`, `false`} {
			client.call(t, "settings_set", map[string]any{"client": "values", "key": "k", "value": json.RawMessage(value), "project_token": token})
			if got := mcpCall[domain.ClientSetting](t, client, "settings_get", map[string]any{"client": "values", "key": "k"}); string(got.Value) != value {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", value, got.Value)
			}
		}
	})

	t.Run("should reach a key whose slashes and dots would change a path", func(t *testing.T) {
		for _, key := range []string{"/lead", "trail/", "a//b", ".", "..", "../../service/stop", "100% a?b#c"} {
			client.call(t, "settings_set", map[string]any{"client": "paths", "key": key, "value": key, "project_token": token})
			got := mcpCall[domain.ClientSetting](t, client, "settings_get", map[string]any{"client": "paths", "key": key})
			if want, _ := json.Marshal(key); got.Key != key || string(got.Value) != string(want) {
				t.Fatalf("\nwanted:\n%s\ngot:\n%+v", key, got)
			}
			client.call(t, "settings_delete", map[string]any{"client": "paths", "key": key, "project_token": token})
		}
		if list := mcpCall[clientSettingList](t, client, "settings_list", map[string]any{"client": "paths"}); len(list.Items) != 0 {
			t.Fatalf("\nwanted:\nno settings\ngot:\n%+v", list.Items)
		}
	})

	t.Run("should pass on refusals and require the open project's token to change a setting", func(t *testing.T) {
		client.refuse(t, "settings_set", map[string]any{"client": "marasi", "key": "k", "value": 1, "project_token": token}, "reserved_client")
		client.refuse(t, "settings_get", map[string]any{"client": "Not Valid", "key": "k"}, "invalid_client_setting")
		client.refuse(t, "settings_get", map[string]any{"client": "agent", "key": ""}, "invalid_client_setting")
		client.refuse(t, "settings_get", map[string]any{"client": "..", "key": "k"}, "invalid_arguments")
		client.refuse(t, "settings_set", map[string]any{"client": "agent", "key": "k", "project_token": token}, "invalid_arguments")
		change := map[string]any{"client": "agent", "key": "theme", "value": 1}
		for _, name := range []string{"settings_set", "settings_delete"} {
			if name == "settings_delete" {
				delete(change, "value")
			}
			delete(change, "project_token")
			client.refuse(t, name, change, "invalid_arguments")
			change["project_token"] = "stale.0"
			client.refuse(t, name, change, "project_changed")
		}
		client.refuse(t, "settings_list", map[string]any{"client": "agent", "project_token": "stale.0"}, "project_changed")
	})
}
