package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var extensionLibraryAddFile string

func init() {
	extensionLibraryAddCmd.Flags().StringVar(&extensionLibraryAddFile, "file", "", "Read a .marasi-ext package archive from a file. If omitted with no EXTENSION, read archive bytes from stdin")

	extensionLibraryCmd.AddCommand(
		extensionLibraryListCmd,
		extensionLibraryAddCmd,
		extensionLibraryRemoveCmd,
		extensionLibraryAutoIncludeCmd,
	)
	extensionCmd.AddCommand(extensionLibraryCmd)
}

var extensionLibraryCmd = &cobra.Command{
	Use:   "library",
	Short: "List, add, remove, and auto-include extension library packages",
	Long: `Manage the extension library: the instance machine's own collection of
extension packages, shared by all its projects. It holds one version of each
package, and never documents, settings, or secrets.

Install a library package into the open project with "extension install
--package-id", or replace the project's copy with "extension update".
"extension get" shows whether the project's copy differs from the library's.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionLibraryListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the packages in the extension library",
	Long: `List the packages in the extension library (GET /extensions/library) and
whether each is added to new projects.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/extensions/library", "listing extension library", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeExtensionLibraryList(body, cmd.OutOrStdout())
	},
}

var extensionLibraryAddCmd = &cobra.Command{
	Use:   "add [EXTENSION]",
	Short: "Add a package to the extension library from a file or the open project",
	Long: `Add a package to the extension library (POST /extensions/library) from
--file, piped stdin, or the extension installed in the open project as
EXTENSION (an installation UUID or a package ID).

Adding an installed extension copies its package only: its documents, settings,
and secrets stay behind. Adding a file does not install it, and leaves the file
in place.

The library holds one version of each package, so this replaces any version
already there, whichever is higher. The auto-include setting is kept, and
projects that use the package are not changed.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		const operation = "adding extension to library"
		var body []byte
		if len(args) == 1 {
			if cmd.Flags().Changed("file") {
				return errors.New("extension library add accepts EXTENSION or --file, not both")
			}
			id, err := resolveExtensionID(cmd, args[0])
			if err != nil {
				return err
			}
			payload, err := json.Marshal(struct {
				InstallationUUID string `json:"installation_id"`
			}{InstallationUUID: id})
			if err != nil {
				return fmt.Errorf("encoding extension library add: %w", err)
			}
			if body, err = runControlRequest(cmd, http.MethodPost, "/extensions/library", operation, payload); err != nil {
				return err
			}
		} else {
			archive, _, err := readFileOrStdin(cmd, "file", extensionLibraryAddFile, "extension archive")
			if err != nil {
				return err
			}
			if len(archive) == 0 {
				return errors.New("extension library add requires EXTENSION, --file, or piped stdin")
			}
			if body, err = sendControlRequest(cmd, http.MethodPost, "/extensions/library", operation, "application/zip", bytes.NewReader(archive), http.StatusOK); err != nil {
				return err
			}
		}
		var added struct {
			PackageID string `json:"package_id"`
			Version   string `json:"version"`
		}
		if !jsonOutput {
			if err := json.Unmarshal(body, &added); err != nil {
				return fmt.Errorf("decoding library package: %w", err)
			}
		}
		return writeConfirmation(cmd, body, "extension %s %s added to the library\n", added.PackageID, added.Version)
	},
}

var extensionLibraryRemoveCmd = &cobra.Command{
	Use:   "remove PACKAGE_ID",
	Short: "Remove a package from the extension library",
	Long: `Remove a package from the extension library
(DELETE /extensions/library/{author}/{slug}). Projects that use it keep their
own copy, and new projects no longer get it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionLibraryPath(args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodDelete, path, "removing extension from library", nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "extension %s removed from the library\n", args[0])
	},
}

var extensionLibraryAutoIncludeCmd = &cobra.Command{
	Use:   "auto-include PACKAGE_ID on|off",
	Short: "Set whether new projects start with a library package",
	Long: `Set whether every new project starts with a library package installed
(POST /extensions/library/{author}/{slug}/auto-include).

In a new project it runs at once when its digest is already approved on the
instance machine, and otherwise waits for "extension approve". Projects that
already exist are not changed.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if args[1] != "on" && args[1] != "off" {
			return errors.New("extension library auto-include requires on or off")
		}
		path, err := extensionLibraryPath(args[0], "/auto-include")
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			AutoInclude bool `json:"auto_include"`
		}{AutoInclude: args[1] == "on"})
		if err != nil {
			return fmt.Errorf("encoding extension auto-include: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "setting extension auto-include", payload)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "extension %s auto-include %s\n", args[0], args[1])
	},
}

// extensionLibraryPath returns the route of the library package packageID.
func extensionLibraryPath(packageID, suffix string) (string, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return "", fmt.Errorf("validating package id %q: %w", packageID, err)
	}
	return "/extensions/library/" + packageID + suffix, nil
}

func writeExtensionLibraryList(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			PackageID string `json:"package_id"`
			Version   string `json:"version"`
			Manifest  struct {
				Name string `json:"name"`
			} `json:"manifest"`
			AutoInclude bool `json:"auto_include"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding extension library: %w", err)
	}
	table := newListTable(stdout, "PACKAGE", "NAME", "VERSION", "AUTO-INCLUDE")
	for _, item := range response.Items {
		autoInclude := "off"
		if item.AutoInclude {
			autoInclude = "on"
		}
		table.row(item.PackageID, item.Manifest.Name, item.Version, autoInclude)
	}
	return table.flush()
}
