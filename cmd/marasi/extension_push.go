package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/service"
)

var extensionPushWatch bool

func init() {
	extensionPushCmd.Flags().BoolVar(&extensionPushWatch, "watch", false, "Keep running, and approve and start every save in the open project")
	extensionCmd.AddCommand(extensionPushCmd, extensionUpdateCmd)
}

var extensionPushCmd = &cobra.Command{
	Use:   "push [DIR]",
	Short: "Pack a folder and put it into the open project",
	Long: `Pack the folder DIR, which defaults to the current directory, and put it into
the open project (POST /extensions?replace=true). The folder is packed as
"extension pack" does it, and no package file is written.

Over an installed copy with the same package ID, it keeps the installation UUID,
documents, and enabled state. The old version stops, and the new one waits for
"extension approve". Pushing the installed package digest again changes at most
its development mark.
Without an installed copy, it installs the package.

A package digest already approved on this instance machine starts at once, but
only when the extension has no saved data in the project.

A push never changes the extension library.

--watch pushes the folder and then every save, until you interrupt it. Starting
it is the approval: each save is approved and running at once, without
"extension approve", whatever permissions it adds and whatever data is saved.
It runs whatever lands in the folder, including code from a "git pull". A
disabled extension is replaced but stays disabled. A save that is not a valid
package or does not load is reported, the version in the project keeps running,
and the watch goes on. It stops with an error when the open project changes or
the instance restarts, and sends nothing to the other project.

The installation has development set to true while its version came from --watch.
Any other install, push, or update clears it.

Text output writes the installation UUID, the status, and any packing warnings
on stderr. --json prints the full installation detail without the warnings,
which "extension pack --json" reports. replaced_permissions lists what the last
approved version that was replaced could do; it is absent when there is none.
--watch also prints the permissions it starts with, then each new one. With
--json it writes one line per save: the installation, or an object with error
when the save was not loaded.`,
	Example: `  marasi extension push ./my-extension
  marasi extension approve tfkr/my-extension
  marasi extension push ./my-extension --watch`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := "."
		if len(args) == 1 {
			dir = args[0]
		}
		if extensionPushWatch {
			return watchExtension(cmd, dir)
		}
		packed, err := extensions.PackFolder(cmd.Context(), dir, service.APILevel)
		if err != nil {
			return fmt.Errorf("packing extension: %w", err)
		}
		if err := writePackWarnings(cmd, packed); err != nil {
			return err
		}
		body, err := sendControlRequest(cmd, http.MethodPost, "/extensions?replace=true", "pushing extension", "application/zip", bytes.NewReader(packed.Archive), http.StatusOK)
		if err != nil {
			return err
		}
		return writeReplacement(cmd, body, "pushed")
	},
}

var extensionUpdateCmd = &cobra.Command{
	Use:   "update EXTENSION",
	Short: "Replace the project's copy of an extension with the library's",
	Long: `Replace an extension installed in the open project with the extension library's
copy (POST /extensions), whichever version is higher. "extension get" shows
whether the two differ.

It keeps the installation UUID, documents, and enabled state. The old version
stops, and the new one waits for "extension approve", unless its package digest
is already approved on this instance machine and the extension has no saved data
in the project. When the copies are the same, only the development mark of
"extension push --watch" is cleared.

Text output writes the installation UUID and status on stderr. --json prints the
full installation detail, where replaced_permissions lists what the last approved
version that was replaced could do.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionPath(cmd, args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting extension", nil)
		if err != nil {
			return err
		}
		var installed struct {
			PackageID     string                `json:"package_id"`
			State         domain.ExtensionState `json:"state"`
			LibraryDigest string                `json:"library_digest"`
		}
		if err := json.Unmarshal(body, &installed); err != nil {
			return fmt.Errorf("decoding extension: %w", err)
		}
		// Replacing installs a package that is not there, so check that it is.
		if installed.State == domain.ExtensionStateRemoved {
			return fmt.Errorf("updating extension: %s is not installed", args[0])
		}
		if installed.LibraryDigest == "" {
			return fmt.Errorf("updating extension: %s is not in the extension library", installed.PackageID)
		}
		payload, err := json.Marshal(struct {
			PackageID string `json:"package_id"`
			Replace   bool   `json:"replace"`
		}{PackageID: installed.PackageID, Replace: true})
		if err != nil {
			return fmt.Errorf("encoding extension update: %w", err)
		}
		body, err = runControlRequest(cmd, http.MethodPost, "/extensions", "updating extension", payload)
		if err != nil {
			return err
		}
		return writeReplacement(cmd, body, "updated from the library")
	},
}

// writePackWarnings writes what packing warned about in text output.
func writePackWarnings(cmd *cobra.Command, packed *extensions.PackedExtension) error {
	if jsonOutput {
		return nil
	}
	for _, warning := range packed.Warnings {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), extensions.FormatDiagnostic("warning", warning)); err != nil {
			return err
		}
	}
	return nil
}

// writeReplacement reports the installation in body after action put a package
// into the project, and how to start it when it waits for approval.
func writeReplacement(cmd *cobra.Command, body []byte, action string) error {
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	var installed struct {
		ID        string                 `json:"id"`
		PackageID string                 `json:"package_id"`
		Version   string                 `json:"version"`
		Status    domain.ExtensionStatus `json:"status"`
		ErrorCode string                 `json:"error_code"`
	}
	if err := json.Unmarshal(body, &installed); err != nil {
		return fmt.Errorf("decoding extension: %w", err)
	}
	status := string(installed.Status)
	if installed.ErrorCode != "" {
		status += ": " + installed.ErrorCode
	}
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "extension %s %s %s as %s (%s)\n", installed.PackageID, installed.Version, action, installed.ID, status); err != nil {
		return err
	}
	if installed.Status != domain.ExtensionStatusUntrusted {
		return nil
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "to start it: marasi extension approve %s\n", installed.PackageID)
	return err
}
