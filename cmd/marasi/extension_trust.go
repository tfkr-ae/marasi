package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

func init() {
	extensionTrustCmd.AddCommand(extensionTrustListCmd, extensionTrustRevokeCmd)
	extensionCmd.AddCommand(extensionTrustCmd)
}

var extensionTrustCmd = &cobra.Command{
	Use:   "trust",
	Short: "List and revoke approvals in the trust registry",
	Long: `Manage the trust registry: the instance machine's record of the package digests
and Checkpoint scripts approved on it. It applies to every project opened on the
machine and is never written to a project file.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionTrustListCmd = &cobra.Command{
	Use:   "list",
	Short: "List approved package digests and Checkpoint scripts",
	Long: `List what is approved on the instance machine, oldest first, packages before
Checkpoint scripts (GET /extensions/trust). A package has one entry for each
approved version.

Text output prints a table with DIGEST, KIND, PACKAGE, APPROVED AT and
PERMISSIONS. An empty list prints nothing. --json prints
{"packages": [...], "checkpoint_scripts": [...]}.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/extensions/trust", "listing trust registry", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var response struct {
			Packages []struct {
				Digest             string   `json:"digest"`
				PackageID          string   `json:"package_id"`
				GrantedPermissions []string `json:"granted_permissions"`
				ApprovedAt         string   `json:"approved_at"`
			} `json:"packages"`
			CheckpointScripts []struct {
				Digest     string `json:"digest"`
				ApprovedAt string `json:"approved_at"`
			} `json:"checkpoint_scripts"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return fmt.Errorf("decoding trust registry: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "DIGEST", "KIND", "PACKAGE", "APPROVED AT", "PERMISSIONS")
		for _, item := range response.Packages {
			table.row(item.Digest, "extension", item.PackageID, item.ApprovedAt, orDash(strings.Join(item.GrantedPermissions, ", ")))
		}
		for _, item := range response.CheckpointScripts {
			table.row(item.Digest, "checkpoint script", "-", item.ApprovedAt, "-")
		}
		return table.flush()
	},
}

var extensionTrustRevokeCmd = &cobra.Command{
	Use:   "revoke DIGEST",
	Short: "Revoke an approval and stop what it allowed",
	Long: `Revoke one approved package digest or Checkpoint script
(DELETE /extensions/trust/{digest}). An extension in the open project running
that exact version stops at once and becomes untrusted until it is approved
again. Its saved data stays.

DIGEST comes from "extension trust list". Other approved versions of the same
package stay approved.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		digest := args[0]
		if err := domain.ValidatePackageDigest(digest); err != nil {
			return fmt.Errorf("%w; copy the digest from marasi extension trust list", err)
		}
		return runMutation(cmd, http.MethodDelete, "/extensions/trust/"+digest, "revoking trust", nil, "trust in "+digest+" revoked")
	},
}
