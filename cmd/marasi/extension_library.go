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
	extensionLibraryAddCmd.Flags().StringVar(&extensionLibraryAddFile, "file", "", "Read a .marasi-rig package archive from a file. If omitted with no RIG, read archive bytes from stdin")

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
	Short: "List, add, remove, auto-include, and configure rig library packages",
	Long: `Manage the rig library: the instance machine's own collection of
rig packages, shared by all its projects. It holds one version of each
package and optional global settings copied into new projects and fresh
installs, never project documents or secrets.

Install a library package into the open project with "rig install
--package-id", or replace the project's copy with "rig update".
"rig get" shows whether the project's copy differs from the library's.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionLibraryListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the packages in the rig library",
	Long: `List the packages in the rig library (GET /rigs/library) and
whether each is added to new projects.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/rigs/library", "listing rig library", nil)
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
	Use:   "add [RIG]",
	Short: "Add a package to the rig library from a file or the open project",
	Long: `Add a package to the rig library (POST /rigs/library) from
--file, piped stdin, or the rig installed in the open project as
RIG (an installation UUID or a package ID).

Adding an installed rig copies its package only: its documents, settings,
and secrets stay behind. Adding a file does not install it, and leaves the file
in place.

The library holds one version of each package, so this replaces any version
already there, whichever is higher. The auto-include setting is kept, still-valid
global settings are kept while removed or invalid ones are dropped, and
projects that use the package are not changed.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		const operation = "adding rig to library"
		var body []byte
		if len(args) == 1 {
			if cmd.Flags().Changed("file") {
				return errors.New("rig library add accepts RIG or --file, not both")
			}
			id, err := resolveExtensionID(cmd, args[0])
			if err != nil {
				return err
			}
			payload, err := json.Marshal(struct {
				InstallationUUID string `json:"installation_id"`
			}{InstallationUUID: id})
			if err != nil {
				return fmt.Errorf("encoding rig library add: %w", err)
			}
			if body, err = runControlRequest(cmd, http.MethodPost, "/rigs/library", operation, payload); err != nil {
				return err
			}
		} else {
			archive, _, err := readFileOrStdin(cmd, "file", extensionLibraryAddFile, "rig archive")
			if err != nil {
				return err
			}
			if len(archive) == 0 {
				return errors.New("rig library add requires RIG, --file, or piped stdin")
			}
			if body, err = sendControlRequest(cmd, http.MethodPost, "/rigs/library", operation, "application/zip", bytes.NewReader(archive), http.StatusOK); err != nil {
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
		return writeConfirmation(cmd, body, "rig %s %s added to the library\n", added.PackageID, added.Version)
	},
}

var extensionLibraryRemoveCmd = &cobra.Command{
	Use:   "remove PACKAGE_ID",
	Short: "Remove a package from the rig library",
	Long: `Remove a package from the rig library
(DELETE /rigs/library/{author}/{slug}), along with any saved global
settings for it. Projects that use it keep their own copy, and new
projects no longer get it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionLibraryPath(args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodDelete, path, "removing rig from library", nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "rig %s removed from the library\n", args[0])
	},
}

var extensionLibraryAutoIncludeCmd = &cobra.Command{
	Use:   "auto-include PACKAGE_ID on|off",
	Short: "Set whether new projects start with a library package",
	Long: `Set whether every new project starts with a library package installed
(POST /rigs/library/{author}/{slug}/auto-include).

In a new project it runs at once when its digest is already approved on the
instance machine, and otherwise waits for "rig approve". Projects that
already exist are not changed.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if args[1] != "on" && args[1] != "off" {
			return errors.New("rig library auto-include requires on or off")
		}
		path, err := extensionLibraryPath(args[0], "/auto-include")
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			AutoInclude bool `json:"auto_include"`
		}{AutoInclude: args[1] == "on"})
		if err != nil {
			return fmt.Errorf("encoding rig auto-include: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "setting rig auto-include", payload)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "rig %s auto-include %s\n", args[0], args[1])
	},
}

// extensionLibraryPath returns the route of the library package packageID.
func extensionLibraryPath(packageID, suffix string) (string, error) {
	if err := domain.ValidatePackageID(packageID); err != nil {
		return "", fmt.Errorf("validating package id %q: %w", packageID, err)
	}
	return "/rigs/library/" + packageID + suffix, nil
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
		return fmt.Errorf("decoding rig library: %w", err)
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
