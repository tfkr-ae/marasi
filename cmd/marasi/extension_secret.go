package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var extensionSecretSetFile string

func init() {
	extensionSecretSetCmd.Flags().StringVar(&extensionSecretSetFile, "file", "", "Read the value from a file")
	extensionSecretCmd.AddCommand(extensionSecretListCmd, extensionSecretSetCmd, extensionSecretRemoveCmd)
	extensionCmd.AddCommand(extensionSecretCmd)
}

var extensionSecretCmd = &cobra.Command{
	Use:   "secret",
	Short: "List, set and remove an extension's secrets",
	Long: `Manage extension secrets, such as API keys, on the instance machine.

A secret is stored under the extension's package ID, so every project on the
machine that uses the package shares it. It is never written to a project file,
survives uninstalling the extension, and its value is never printed. EXTENSION
is a package ID or an installation UUID.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionSecretListCmd = &cobra.Command{
	Use:   "list EXTENSION",
	Short: "List an extension's secret keys",
	Long: `List the keys of an extension's stored secrets, never their values
(GET /extensions/library/{author}/{slug}/secrets).

Text output prints a table with KEY and UPDATED AT. An empty list prints
nothing. --json prints {"items": [{"key", "updated_at"}]}.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		packageID, err := resolveExtensionPackageID(cmd, args[0])
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, extensionSecretsPath(packageID), "listing extension secrets", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var response struct {
			Items []struct {
				Key       string `json:"key"`
				UpdatedAt string `json:"updated_at"`
			} `json:"items"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return fmt.Errorf("decoding extension secrets: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "KEY", "UPDATED AT")
		for _, item := range response.Items {
			table.row(item.Key, item.UpdatedAt)
		}
		return table.flush()
	},
}

var extensionSecretSetCmd = &cobra.Command{
	Use:   "set EXTENSION KEY",
	Short: "Set an extension secret from a prompt, a file or stdin",
	Long: `Set or replace one extension secret
(PUT /extensions/library/{author}/{slug}/secrets/{key}).

The value comes from --file, piped stdin, or a prompt that does not show what
is typed. It is never taken as an argument, where shell history and process
lists would keep it. One final line ending is dropped. The extension must be
installed in the open project or be in the extension library.

--json prints {"key", "updated_at"}, without the value.`,
	Example: `  marasi extension secret set tfkr/archive API_KEY
  pass show archive/key | marasi extension secret set tfkr/archive API_KEY`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 2 {
			return errors.New("extension secret set never takes the value as an argument; use --file, piped stdin, or the prompt")
		}
		return cobra.ExactArgs(2)(cmd, args)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		key := args[1]
		if err := domain.ValidateSecretKey(key); err != nil {
			return err
		}
		packageID, err := resolveExtensionPackageID(cmd, args[0])
		if err != nil {
			return err
		}
		if err := requireKnownPackage(cmd, packageID); err != nil {
			return err
		}
		value, err := readSecretValue(cmd, fmt.Sprintf("Value for %s %s: ", packageID, key))
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			Value string `json:"value"`
		}{value})
		if err != nil {
			return fmt.Errorf("encoding extension secret: %w", err)
		}
		return runMutation(cmd, http.MethodPut, extensionSecretsPath(packageID)+"/"+key, "setting extension secret", payload,
			fmt.Sprintf("extension %s secret %s set", packageID, key))
	},
}

var extensionSecretRemoveCmd = &cobra.Command{
	Use:   "remove EXTENSION KEY",
	Short: "Remove an extension secret",
	Long: `Delete one extension secret from the instance machine
(DELETE /extensions/library/{author}/{slug}/secrets/{key}). A package ID works
even after the extension is uninstalled.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		key := args[1]
		if err := domain.ValidateSecretKey(key); err != nil {
			return err
		}
		packageID, err := resolveExtensionPackageID(cmd, args[0])
		if err != nil {
			return err
		}
		return runMutation(cmd, http.MethodDelete, extensionSecretsPath(packageID)+"/"+key, "removing extension secret", nil,
			fmt.Sprintf("extension %s secret %s removed", packageID, key))
	},
}

// extensionSecretsPath returns the secrets path of a valid package ID, whose
// author/slug form is two path segments.
func extensionSecretsPath(packageID string) string {
	return "/extensions/library/" + packageID + "/secrets"
}

// requireKnownPackage fails when packageID is neither in the extension library
// nor installed. The control API stores a secret under any package ID, so a
// mistyped one would otherwise look set.
func requireKnownPackage(cmd *cobra.Command, packageID string) error {
	body, err := runControlRequest(cmd, http.MethodGet, "/extensions/library", "listing extension library", nil)
	if err != nil {
		return err
	}
	var library struct {
		Items []struct {
			PackageID string `json:"package_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &library); err != nil {
		return fmt.Errorf("decoding extension library: %w", err)
	}
	for _, item := range library.Items {
		if item.PackageID == packageID {
			return nil
		}
	}
	_, err = resolveExtensionID(cmd, packageID)
	return err
}

// readSecretValue reads a secret from --file, piped stdin, or a hidden prompt.
func readSecretValue(cmd *cobra.Command, prompt string) (string, error) {
	raw, given, err := readFileOrStdin(cmd, "file", extensionSecretSetFile, "secret value")
	if err != nil {
		return "", err
	}
	if !given {
		if raw, err = promptSecret(cmd, prompt); err != nil {
			return "", err
		}
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if value == "" {
		return "", errors.New("the secret value is empty")
	}
	if !utf8.ValidString(value) {
		// JSON would replace the invalid bytes and store a different value.
		return "", errors.New("the secret value is not valid UTF-8 text")
	}
	return value, nil
}
