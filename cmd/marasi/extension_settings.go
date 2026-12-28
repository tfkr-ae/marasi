package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var extensionSettingsReset []string

func init() {
	extensionSettingsSetCmd.Flags().StringArrayVar(&extensionSettingsReset, "reset", nil, "Reset the setting KEY to its default. Repeat it for more settings")
	extensionSettingsCmd.AddCommand(extensionSettingsGetCmd, extensionSettingsSetCmd)
	extensionCmd.AddCommand(extensionSettingsCmd)
}

var extensionSettingsCmd = &cobra.Command{
	Use:   "settings",
	Short: "Read and change an extension's settings in the open project",
	Long: `Read and change the settings an extension declares in its manifest. Values
belong to the open project, and the extension can read them but never change
them. EXTENSION is an installation UUID or a package ID.

A running extension uses a change the next time it reads the setting, without a
reload or a new approval. Settings that hold no saved value use their default.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionSettingsGetCmd = &cobra.Command{
	Use:   "get EXTENSION [KEY]",
	Short: "Show an extension's current settings",
	Long: `Show the current value of every setting an extension declares
(GET /extensions/{uuid}), or of the setting KEY alone.

Text output prints a table with KEY, TYPE, VALUE and DEFAULT, with text quoted.
An extension without settings prints nothing. With KEY, only its value is
printed, unquoted. --json prints an object of keys and values, or with KEY the
one value.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionPath(cmd, args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting extension settings", nil)
		if err != nil {
			return err
		}
		settings, err := decodeInstalledSettings(body)
		if err != nil {
			return err
		}
		if len(args) == 2 {
			if _, err := settings.lookup(args[1]); err != nil {
				return err
			}
			value := settings.Current[args[1]]
			if text, ok := value.(string); ok && !jsonOutput {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), text)
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(value)
		}
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(settings.Current)
		}
		table := newListTable(cmd.OutOrStdout(), "KEY", "TYPE", "VALUE", "DEFAULT")
		for _, setting := range settings.Declared {
			table.row(setting.Key, string(setting.Type), formatSettingValue(settings.Current[setting.Key]), formatSettingValue(setting.Default))
		}
		return table.flush()
	},
}

var extensionSettingsSetCmd = &cobra.Command{
	Use:   "set EXTENSION [KEY=VALUE...] [--reset KEY...]",
	Short: "Change or reset an extension's settings",
	Long: `Save setting values for an extension in the open project, keeping the other
saved ones. A number is written as 3 or 0.5, a boolean as true or false, and
text and choices as they are. --reset KEY goes back to the default.

Values are checked against the extension's manifest, and one that does not fit
changes nothing. They are saved in the extension's document of kind
marasi.settings (POST or PUT /documents/extension/{uuid}). If another client
changes it in between, the command fails with revision_conflict and saves
nothing. --json prints the saved document.`,
	Example: `  marasi extension settings set tfkr/auto-highlighter header=X-Api-Key highlight=5
  marasi extension settings set tfkr/auto-highlighter --reset highlight`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 && len(extensionSettingsReset) == 0 {
			return errors.New("extension settings set requires KEY=VALUE or --reset KEY")
		}
		id, err := resolveExtensionID(cmd, args[0])
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, "/extensions/"+id, "getting extension settings", nil)
		if err != nil {
			return err
		}
		settings, err := decodeInstalledSettings(body)
		if err != nil {
			return err
		}
		changes, err := settings.parse(args[1:])
		if err != nil {
			return err
		}
		for _, key := range extensionSettingsReset {
			if _, err := settings.lookup(key); err != nil {
				return err
			}
			if _, ok := changes[key]; ok {
				return fmt.Errorf("setting %q is given more than once", key)
			}
		}

		ownerPath := "/documents/" + string(domain.DocumentOwnerExtension) + "/" + id
		saved, err := readSavedSettings(cmd, ownerPath)
		if err != nil {
			return err
		}
		values := settings.Declared.Usable(saved.values)
		maps.Copy(values, changes)
		for _, key := range extensionSettingsReset {
			delete(values, key)
		}
		return saved.write(cmd, ownerPath, id, values)
	},
}

// installedSettings are the settings an installed extension declares and their
// current values.
type installedSettings struct {
	Declared domain.ExtensionSettings
	Current  map[string]any
}

// decodeInstalledSettings reads the settings in an installation's details.
func decodeInstalledSettings(body []byte) (installedSettings, error) {
	var detail struct {
		Manifest *struct {
			Settings domain.ExtensionSettings `json:"settings"`
		} `json:"manifest"`
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return installedSettings{}, fmt.Errorf("decoding extension settings: %w", err)
	}
	settings := installedSettings{Current: detail.Settings}
	if settings.Current == nil {
		settings.Current = map[string]any{}
	}
	if detail.Manifest != nil {
		settings.Declared = detail.Manifest.Settings
	}
	return settings, nil
}

func (settings installedSettings) lookup(key string) (domain.ExtensionSetting, error) {
	setting, ok := settings.Declared.Lookup(key)
	if !ok {
		return setting, fmt.Errorf("setting %q is not declared by the extension", key)
	}
	return setting, nil
}

// parse reads KEY=VALUE arguments as the types their settings declare.
func (settings installedSettings) parse(arguments []string) (map[string]any, error) {
	values := make(map[string]any, len(arguments))
	for _, argument := range arguments {
		key, raw, ok := strings.Cut(argument, "=")
		if !ok {
			return nil, fmt.Errorf("invalid setting %q: expected KEY=VALUE", argument)
		}
		setting, err := settings.lookup(key)
		if err != nil {
			return nil, err
		}
		if _, ok := values[key]; ok {
			return nil, fmt.Errorf("setting %q is given more than once", key)
		}
		var value any = raw
		if setting.Type == domain.ExtensionSettingNumber || setting.Type == domain.ExtensionSettingBoolean {
			// Anything that is not JSON stays text, which the check refuses.
			var decoded any
			if json.Unmarshal([]byte(raw), &decoded) == nil {
				value = decoded
			}
		}
		if err := setting.CheckValue(value); err != nil {
			return nil, fmt.Errorf("setting %q: %w", key, err)
		}
		values[key] = value
	}
	return values, nil
}

// formatSettingValue writes a value on one line. Quoting text also escapes
// control characters, because a value can come with someone else's project.
func formatSettingValue(value any) string {
	if text, ok := value.(string); ok {
		return strconv.Quote(text)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

// savedSettings is an extension's settings document. Its id is empty when
// nothing is saved yet.
type savedSettings struct {
	id       string
	revision int64
	values   map[string]any
}

func readSavedSettings(cmd *cobra.Command, ownerPath string) (savedSettings, error) {
	body, err := runControlRequest(cmd, http.MethodGet, ownerPath+"?include_body=true&limit=1&kind="+domain.ExtensionSettingsDocumentKind, "reading saved extension settings", nil)
	if err != nil {
		return savedSettings{}, err
	}
	var page struct {
		Items []struct {
			ID       string          `json:"id"`
			Revision int64           `json:"revision"`
			Body     json.RawMessage `json:"body"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return savedSettings{}, fmt.Errorf("decoding saved extension settings: %w", err)
	}
	if len(page.Items) == 0 {
		return savedSettings{}, nil
	}
	// A body that is not an object holds no usable value, and is replaced.
	values, _ := domain.ParseExtensionSettingValues(page.Items[0].Body)
	return savedSettings{id: page.Items[0].ID, revision: page.Items[0].Revision, values: values}, nil
}

// write saves values over the document that was read.
func (saved savedSettings) write(cmd *cobra.Command, ownerPath, extensionID string, values map[string]any) error {
	type document struct {
		Kind string         `json:"kind,omitempty"`
		Name string         `json:"name,omitempty"`
		Body map[string]any `json:"body"`
	}
	method, path := http.MethodPost, ownerPath
	input := document{Kind: domain.ExtensionSettingsDocumentKind, Name: domain.ExtensionSettingsDocumentName, Body: values}
	headers := http.Header{}
	if saved.id != "" {
		method, path = http.MethodPut, ownerPath+"/"+saved.id
		input = document{Body: values}
		headers.Set("If-Match", strconv.Quote(strconv.FormatInt(saved.revision, 10)))
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encoding extension settings: %w", err)
	}
	body, err := runControlRequestWithHeaders(cmd, method, path, "saving extension settings", headers, payload)
	if err != nil {
		return err
	}
	return writeConfirmation(cmd, body, "extension %s settings saved\n", extensionID)
}
