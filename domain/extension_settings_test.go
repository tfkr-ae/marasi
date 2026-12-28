package domain

import (
	"strings"
	"testing"
)

func TestExtensionSettingsCheck(t *testing.T) {
	t.Parallel()

	t.Run("should always name the first of two bad keys in key order", func(t *testing.T) {
		settings := ExtensionSettings{{Key: "colour", Type: ExtensionSettingNumber}}
		for range 50 {
			err := settings.Check(map[string]any{"zebra": 1.0, "colour": "red"})
			if err == nil || !strings.Contains(err.Error(), `"colour"`) {
				t.Fatalf("\nwanted:\nan error about colour\ngot:\n%v", err)
			}
		}
	})
}
