package service

import (
	"encoding/json"
	"testing"

	"github.com/tfkr-ae/marasi"
)

func TestMCPMachineSettingsTools(t *testing.T) {
	t.Parallel()

	t.Run("should read, update, reset, and wait for machine settings changes through MCP", func(t *testing.T) {
		server, _, _ := newMachineSettingsTestServer(t)
		client := newMCPTestClient(t, server)

		initial := mcpCall[MachineSettingsSnapshot](t, client, "service_settings_get", nil)
		if initial.Effective != marasi.DefaultMachineSettings() || initial.Configured != (marasi.MachineSettings{}) {
			t.Fatalf("\nwanted:\ndefaults with zero overrides\ngot:\n%+v", initial)
		}

		cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil)

		updated := mcpCall[MachineSettingsSnapshot](t, client, "service_settings_set", map[string]any{
			"body_threshold":             1024 * 1024,
			"websocket_max_message_size": 2 * 1024 * 1024,
			"documents": map[string]any{
				"max_body_bytes":  2048,
				"rig_quota_bytes": 65536,
				"rig_max_count":   42,
			},
		})
		if updated.Configured.BodyThreshold != 1024*1024 ||
			updated.Configured.WebSocketMaxMessageSize != 2*1024*1024 ||
			updated.Configured.Documents.MaxBodyBytes != 2048 ||
			updated.Configured.Documents.ExtensionQuotaBytes != 65536 ||
			updated.Configured.Documents.ExtensionMaxCount != 42 {
			t.Fatalf("\nwanted:\nupdated machine settings\ngot:\n%+v", updated)
		}

		waited := mcpCall[eventsWaitResult](t, client, "events_wait", map[string]any{
			"after":      cursor.After,
			"types":      []string{"service.settings.updated"},
			"timeout_ms": 1000,
		})
		if waited.TimedOut || len(waited.Events) != 1 || waited.Events[0].Event != "service.settings.updated" {
			t.Fatalf("\nwanted:\none service.settings.updated event\ngot:\n%+v", waited)
		}
		var eventSnapshot MachineSettingsSnapshot
		if err := json.Unmarshal(waited.Events[0].Data, &eventSnapshot); err != nil || eventSnapshot != updated {
			t.Fatalf("\nwanted:\nevent matching updated snapshot %+v\ngot:\n%+v (err %v)", updated, eventSnapshot, err)
		}

		reset := mcpCall[MachineSettingsSnapshot](t, client, "service_settings_set", map[string]any{
			"body_threshold": 0,
		})
		if reset.Configured.BodyThreshold != 0 || reset.Effective.BodyThreshold != marasi.DefaultBodyThreshold {
			t.Fatalf("\nwanted:\nbody_threshold restored to default\ngot:\n%+v", reset)
		}
		if reset.Configured.WebSocketMaxMessageSize != 2*1024*1024 {
			t.Fatalf("\nwanted:\nuntouched websocket_max_message_size preserved\ngot:\n%+v", reset.Configured)
		}
	})

	t.Run("should refuse empty, negative, null, and unknown arguments", func(t *testing.T) {
		server, _, _ := newMachineSettingsTestServer(t)
		client := newMCPTestClient(t, server)

		client.refuse(t, "service_settings_set", nil, "invalid_settings")
		client.refuse(t, "service_settings_set", map[string]any{}, "invalid_settings")
		client.refuse(t, "service_settings_set", map[string]any{"documents": map[string]any{}}, "invalid_settings")
		client.refuse(t, "service_settings_set", map[string]any{"body_threshold": -1}, "invalid_settings")
		client.refuse(t, "service_settings_set", map[string]any{"documents": map[string]any{"rig_max_count": -2}}, "invalid_settings")
		client.refuse(t, "service_settings_set", map[string]any{"body_threshold": nil}, "invalid_arguments")
		client.refuse(t, "service_settings_set", map[string]any{"unknown_field": 1}, "invalid_arguments")
		client.refuse(t, "service_settings_set", map[string]any{"documents": map[string]any{"unknown_doc_field": 1}}, "invalid_arguments")
	})
}
