package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/service"
)

func TestServiceSettingsCLI(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should fail before contacting an instance when set has no flags", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		_, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "missing", "service", "settings", "set")
		if err == nil || !strings.Contains(stderr, "specify at least one setting flag") {
			t.Fatalf("\nwanted:\nusage error before dialing instance\ngot:\n%v %s", err, stderr)
		}
	})

	t.Run("should get, update, reset, and reject invalid machine settings through the CLI", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startNamedInstance(t, binary, configDir, "work", "--project-name", "work")
		t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })
		_, events, closeEvents := connectInstanceEvents(t, filepath.Join(configDir, "instances", "work.sock"))
		defer closeEvents()

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "settings", "get")
		if err != nil {
			t.Fatalf("\nwanted:\nservice settings get ok\ngot:\n%v %s", err, stderr)
		}
		if !strings.Contains(stdout, "body_threshold: 67108864 (default)\n") ||
			!strings.Contains(stdout, "documents.client_quota_bytes: unlimited (default)\n") {
			t.Fatalf("\nwanted:\nhuman output with defaults\ngot:\n%s", stdout)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "settings", "set",
			"--body-threshold", "1048576",
			"--documents-max-body-bytes", "8192",
			"--documents-client-quota-bytes", "65536",
			"--json",
		)
		if err != nil || stderr != "" {
			t.Fatalf("\nwanted:\njson update ok with empty stderr\ngot:\n%v stdout=%s stderr=%s", err, stdout, stderr)
		}
		var updated service.MachineSettingsSnapshot
		if err := json.Unmarshal([]byte(stdout), &updated); err != nil {
			t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v %s", err, stdout)
		}
		if updated.Configured.BodyThreshold != 1048576 ||
			updated.Effective.Documents.MaxBodyBytes != 8192 ||
			updated.Effective.Documents.ClientQuotaBytes != 65536 {
			t.Fatalf("\nwanted:\nupdated overrides\ngot:\n%+v", updated)
		}

		_, eventData := readEventNamed(t, events, "service.settings.updated")
		var fromEvent service.MachineSettingsSnapshot
		if err := json.Unmarshal([]byte(eventData), &fromEvent); err != nil || fromEvent != updated {
			t.Fatalf("\nwanted:\nevent matching %+v\ngot:\n%s (err %v)", updated, eventData, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "settings", "get")
		if err != nil {
			t.Fatalf("\nwanted:\nservice settings get ok\ngot:\n%v %s", err, stderr)
		}
		if !strings.Contains(stdout, "body_threshold: 1048576 (override; default 67108864)\n") ||
			!strings.Contains(stdout, "documents.client_quota_bytes: 65536 (override; default unlimited)\n") {
			t.Fatalf("\nwanted:\nhuman output showing overrides\ngot:\n%s", stdout)
		}

		// Reset body_threshold to 0 in human mode.
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "settings", "set", "--body-threshold", "0")
		if err != nil || stdout != "" || stderr != "service settings updated\n" {
			t.Fatalf("\nwanted:\nhuman confirmation on stderr\ngot:\nerr=%v stdout=%q stderr=%q", err, stdout, stderr)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "settings", "get", "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nservice settings get --json ok\ngot:\n%v %s", err, stderr)
		}
		var afterReset service.MachineSettingsSnapshot
		if err := json.Unmarshal([]byte(stdout), &afterReset); err != nil {
			t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v", err)
		}
		if afterReset.Configured.BodyThreshold != 0 || afterReset.Effective.BodyThreshold != marasi.DefaultBodyThreshold {
			t.Fatalf("\nwanted:\nbody_threshold reset to default\ngot:\n%+v", afterReset)
		}

		// Negative value is refused with invalid_settings.
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "settings", "set", "--body-threshold", "-5", "--json")
		if err == nil || stderr != "" || !strings.Contains(stdout, "invalid_settings") {
			t.Fatalf("\nwanted:\nJSON invalid_settings error on stdout\ngot:\nerr=%v stdout=%s stderr=%s", err, stdout, stderr)
		}
	})
}
