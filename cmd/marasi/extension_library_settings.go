package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var (
	extensionLibrarySettingsReset   []string
	extensionLibrarySettingsIfMatch string
	extensionLibraryResetIfMatch    string
)

func init() {
	extensionLibrarySettingsSetCmd.Flags().StringArrayVar(&extensionLibrarySettingsReset, "reset", nil, "Reset the setting KEY to its package default. Repeat it for more settings")
	extensionLibrarySettingsSetCmd.Flags().StringVar(&extensionLibrarySettingsIfMatch, "if-match", "", "Expected settings_token for optimistic concurrency (sent as If-Match; conflicts fail with rig_settings_changed)")
	extensionLibrarySettingsResetCmd.Flags().StringVar(&extensionLibraryResetIfMatch, "if-match", "", "Expected settings_token for optimistic concurrency (sent as If-Match; conflicts fail with rig_settings_changed)")

	extensionLibrarySettingsCmd.AddCommand(
		extensionLibrarySettingsGetCmd,
		extensionLibrarySettingsSetCmd,
		extensionLibrarySettingsResetCmd,
	)
	extensionLibraryCmd.AddCommand(extensionLibrarySettingsCmd)
}

var extensionLibrarySettingsCmd = &cobra.Command{
	Use:   "settings",
	Short: "Read, change, and reset global settings for a rig library package",
	Long: `Read, change, and reset global settings stored on the instance
machine for a package in the rig library.

Global settings are copied once into a project's rig settings Document on
fresh install (auto-included in new projects, installed from the library, or
uploaded/pushed with a matching package ID). Changing or resetting them never
alters rigs already installed in existing projects.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionLibrarySettingsGetCmd = &cobra.Command{
	Use:   "get PACKAGE_ID [KEY]",
	Short: "Show a library package's global settings",
	Long: `Show the effective global settings of a rig library package
(GET /rigs/library/{author}/{slug}/settings), or the effective value of KEY
alone.

Text output prints a table with KEY, TYPE, VALUE, DEFAULT, and SOURCE (global
when explicitly overridden in the library, or default when inherited from the
package manifest). A package without declared settings prints nothing. With
KEY, only its value is printed, unquoted. --json prints the full settings
response (package_id, settings, overrides, settings_token, and updated_at), or
with KEY the one value.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		packageID := args[0]
		pkgPath, err := extensionLibraryPath(packageID, "")
		if err != nil {
			return err
		}
		settingsPath, err := extensionLibraryPath(packageID, "/settings")
		if err != nil {
			return err
		}
		pkgBody, err := runControlRequest(cmd, http.MethodGet, pkgPath, "getting library package", nil)
		if err != nil {
			return err
		}
		declared, err := decodeLibraryDeclaredSettings(pkgBody)
		if err != nil {
			return err
		}
		settingsBody, err := runControlRequest(cmd, http.MethodGet, settingsPath, "getting library rig settings", nil)
		if err != nil {
			return err
		}
		state, err := decodeLibrarySettingsState(settingsBody)
		if err != nil {
			return err
		}
		if len(args) == 2 {
			if _, err := declared.lookup(args[1]); err != nil {
				return err
			}
			value := state.Settings[args[1]]
			if text, ok := value.(string); ok && !jsonOutput {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), text)
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(value)
		}
		if jsonOutput {
			return writeJSONBody(cmd, settingsBody)
		}
		table := newListTable(cmd.OutOrStdout(), "KEY", "TYPE", "VALUE", "DEFAULT", "SOURCE")
		for _, setting := range declared.Declared {
			source := "default"
			if _, overridden := state.Overrides[setting.Key]; overridden {
				source = "global"
			}
			table.row(
				setting.Key,
				string(setting.Type),
				formatSettingValue(state.Settings[setting.Key]),
				formatSettingValue(setting.Default),
				source,
			)
		}
		return table.flush()
	},
}

var extensionLibrarySettingsSetCmd = &cobra.Command{
	Use:   "set PACKAGE_ID [KEY=VALUE...] [--reset KEY...]",
	Short: "Change or reset global settings for a library package",
	Long: `Save global setting overrides for a package in the rig library
(PUT /rigs/library/{author}/{slug}/settings), keeping other saved global
overrides. A number is written as 3 or 0.5, a boolean as true or false, and
text and choices as they are. --reset KEY removes that global override so it
falls back to the package default.

Values are checked against the library package's manifest, and one that does
not fit changes nothing. The current settings_token (or --if-match) is sent as
If-Match; if another client changes the global settings in between, the command
fails with rig_settings_changed and saves nothing.

Changes apply only to new projects and future fresh installs, never to rigs
already installed in existing projects. --json prints the saved settings state.`,
	Example: `  marasi rig library settings set tfkr/auto-highlighter header=X-Api-Key highlight=5
  marasi rig library settings set tfkr/auto-highlighter --reset highlight`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 && len(extensionLibrarySettingsReset) == 0 {
			return errors.New("rig library settings set requires KEY=VALUE or --reset KEY")
		}
		packageID := args[0]
		pkgPath, err := extensionLibraryPath(packageID, "")
		if err != nil {
			return err
		}
		settingsPath, err := extensionLibraryPath(packageID, "/settings")
		if err != nil {
			return err
		}
		pkgBody, err := runControlRequest(cmd, http.MethodGet, pkgPath, "getting library package", nil)
		if err != nil {
			return err
		}
		declared, err := decodeLibraryDeclaredSettings(pkgBody)
		if err != nil {
			return err
		}
		changes, err := declared.parse(args[1:])
		if err != nil {
			return err
		}
		for _, key := range extensionLibrarySettingsReset {
			if _, err := declared.lookup(key); err != nil {
				return err
			}
			if _, ok := changes[key]; ok {
				return fmt.Errorf("setting %q is given more than once", key)
			}
		}

		settingsBody, err := runControlRequest(cmd, http.MethodGet, settingsPath, "getting library rig settings", nil)
		if err != nil {
			return err
		}
		state, err := decodeLibrarySettingsState(settingsBody)
		if err != nil {
			return err
		}

		values := declared.Declared.Usable(state.Overrides)
		maps.Copy(values, changes)
		for _, key := range extensionLibrarySettingsReset {
			delete(values, key)
		}

		payload, err := json.Marshal(struct {
			Settings map[string]any `json:"settings"`
		}{Settings: values})
		if err != nil {
			return fmt.Errorf("encoding library rig settings: %w", err)
		}
		token := strings.TrimSpace(extensionLibrarySettingsIfMatch)
		if token == "" {
			token = state.SettingsToken
		}
		headers := http.Header{}
		if token != "" {
			headers.Set("If-Match", formatIfMatchHeader(token))
		}
		body, err := runControlRequestWithHeaders(cmd, http.MethodPut, settingsPath, "saving library rig settings", headers, payload)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "rig %s library settings saved\n", packageID)
	},
}

var extensionLibrarySettingsResetCmd = &cobra.Command{
	Use:   "reset PACKAGE_ID [KEY]",
	Short: "Reset one or all global settings of a library package to package defaults",
	Long: `Reset a library package's global settings back to package defaults:
without KEY, clears every saved global override
(DELETE /rigs/library/{author}/{slug}/settings); with KEY, clears only that
key's override (DELETE /rigs/library/{author}/{slug}/settings/{key}).

Existing project installations are not changed. --json prints the updated
settings state.`,
	Example: `  marasi rig library settings reset tfkr/auto-highlighter highlight
  marasi rig library settings reset tfkr/auto-highlighter`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		packageID := args[0]
		headers := http.Header{}
		if token := strings.TrimSpace(extensionLibraryResetIfMatch); token != "" {
			headers.Set("If-Match", formatIfMatchHeader(token))
		}
		if len(args) == 2 {
			key := args[1]
			path, err := extensionLibraryPath(packageID, "/settings/"+url.PathEscape(key))
			if err != nil {
				return err
			}
			body, err := runControlRequestWithHeaders(cmd, http.MethodDelete, path, "resetting library rig setting", headers, nil)
			if err != nil {
				return err
			}
			return writeConfirmation(cmd, body, "rig %s library setting %s reset\n", packageID, key)
		}
		path, err := extensionLibraryPath(packageID, "/settings")
		if err != nil {
			return err
		}
		body, err := runControlRequestWithHeaders(cmd, http.MethodDelete, path, "resetting library rig settings", headers, nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "rig %s library settings reset\n", packageID)
	},
}

type librarySettingsState struct {
	PackageID     string         `json:"package_id"`
	Settings      map[string]any `json:"settings"`
	Overrides     map[string]any `json:"overrides"`
	SettingsToken string         `json:"settings_token"`
}

func decodeLibraryDeclaredSettings(body []byte) (installedSettings, error) {
	var pkg struct {
		Manifest struct {
			Settings domain.ExtensionSettings `json:"settings"`
		} `json:"manifest"`
	}
	if err := json.Unmarshal(body, &pkg); err != nil {
		return installedSettings{}, fmt.Errorf("decoding library package: %w", err)
	}
	return installedSettings{Declared: pkg.Manifest.Settings}, nil
}

func decodeLibrarySettingsState(body []byte) (librarySettingsState, error) {
	var state librarySettingsState
	if err := json.Unmarshal(body, &state); err != nil {
		return librarySettingsState{}, fmt.Errorf("decoding library rig settings: %w", err)
	}
	if state.Settings == nil {
		state.Settings = map[string]any{}
	}
	if state.Overrides == nil {
		state.Overrides = map[string]any{}
	}
	return state, nil
}

func formatIfMatchHeader(token string) string {
	trimmed := strings.TrimSpace(token)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		return trimmed
	}
	return strconv.Quote(trimmed)
}
