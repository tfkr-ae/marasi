package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var (
	extensionInstallFile         string
	extensionInstallPackageID    string
	extensionInstallReattachFrom string
	extensionRemoveDeleteData    bool
	extensionCallInput           string
	extensionCallFile            string
	extensionApproveSet          []string
)

func init() {
	extensionInstallCmd.Flags().StringVar(&extensionInstallFile, "file", "", "Read a .marasi-rig package archive from a file. If omitted with no --package-id, read archive bytes from stdin")
	extensionInstallCmd.Flags().StringVar(&extensionInstallPackageID, "package-id", "", "Install a package by author-qualified package ID from the instance machine's rig library")
	extensionInstallCmd.Flags().StringVar(&extensionInstallReattachFrom, "reattach-from", "", "Installation UUID of the removed copy whose owned documents to reattach. A package ID is not accepted, because several removed copies can share one")

	extensionRemoveCmd.Flags().BoolVar(&extensionRemoveDeleteData, "delete-data", false, "Also delete owned project documents and attachments instead of keeping a dormant record")

	extensionApproveCmd.Flags().StringArrayVar(&extensionApproveSet, "set", nil, "Save the setting KEY=VALUE before the rig starts. Repeat it for more settings")

	extensionCallCmd.Flags().StringVar(&extensionCallInput, "input", "", "JSON input value passed to ROUTE (defaults to {})")
	extensionCallCmd.Flags().StringVar(&extensionCallFile, "file", "", "Read the JSON input value from a file")

	extensionCmd.AddCommand(
		extensionListCmd,
		extensionGetCmd,
		extensionInstallCmd,
		extensionApproveCmd,
		extensionRemoveCmd,
		extensionLogsCmd,
		extensionCallCmd,
		extensionEnableCmd,
		extensionDisableCmd,
	)
	rootCmd.AddCommand(extensionCmd)
}

var extensionCmd = &cobra.Command{
	Use:   "rig",
	Short: "Pack and manage rigs, their secrets and approvals, and the rig library",
	Long: `Manage packaged rigs installed in the open project.

Build a rig package from a folder with "rig pack". Install a package
with "rig install"; unless its digest is already approved here with no
saved project data to review, it starts untrusted until approved with
"rig approve". Actions a rig declares are run with "rig run",
and any exported route in routes.lua is invoked with "rig call". While
developing, "rig push" puts a folder over the installed copy. Keep
packages for other projects with "rig library", and replace the project's
copy with the library's with "rig update".

RIG is an installation UUID or the package ID of an installed rig,
such as tfkr/archive. Name a removed copy by its UUID.

Use "rig api" to inspect the Lua API available to rigs.
"rig pack" and "rig api" need no running service.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var extensionListCmd = &cobra.Command{
	Use:   "list",
	Short: "List rigs installed in the open project",
	Long: `List rigs installed in the open project (GET /rigs), including
untrusted, disabled, errored, and dormant removed records.

DEVELOPMENT is true when the current version came from "rig push --watch".
In --json, development is left out when it is false.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/rigs", "listing rigs", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeExtensionList(body, cmd.OutOrStdout())
	},
}

var extensionGetCmd = &cobra.Command{
	Use:   "get RIG",
	Short: "Get one rig installation",
	Long: `Get metadata, trust status, permissions, manifest, and index for one
rig installation (GET /rigs/{uuid}).

When the rig library has the same package, differs_from_library says
whether its bytes differ from the project's copy, and library_version and
library_digest name the library's. --json also has the current value of every
setting and its settings_token precondition; "rig settings get" prints the
settings.

After a replacement, replaced_permissions lists what the last approved version
that was replaced could do. It is absent when there is none.

development is true when the current version came from "rig push --watch".
It is absent otherwise.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionPath(cmd, args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting rig", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeExtensionGet(body, cmd.OutOrStdout())
	},
}

var extensionInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install a packaged rig into the open project",
	Long: `Install a .marasi-rig rig package into the open project
(POST /rigs) from --file, piped stdin, or the local rig library
via --package-id.

A package starts untrusted (no Lua VM allocated) until approved with
"rig approve RIG", unless its digest is already approved on this instance
machine and there is no saved project data to review (a fresh install then
starts enabled at once). Installing with --reattach-from always starts
untrusted so the preserved data is reviewed first. Text output writes the
installation UUID and status on stderr; --json prints the full installation
detail.

A package that is already installed is refused with rig_already_installed
(409). Replace it with "rig push" or "rig update".`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		fileSet := cmd.Flags().Changed("file")
		pkgSet := cmd.Flags().Changed("package-id")
		if fileSet && pkgSet {
			return errors.New("rig install accepts --file or --package-id, not both")
		}

		var reattachID string
		if cmd.Flags().Changed("reattach-from") {
			parsed, err := uuid.Parse(strings.TrimSpace(extensionInstallReattachFrom))
			if err != nil {
				if domain.ValidatePackageID(strings.TrimSpace(extensionInstallReattachFrom)) == nil {
					return errors.New("--reattach-from takes an installation UUID, not a package ID, because several removed copies can share one; run marasi rig list to find it")
				}
				return fmt.Errorf("invalid uuid %q", extensionInstallReattachFrom)
			}
			reattachID = parsed.String()
		}

		var body []byte
		var err error
		if pkgSet {
			if err := domain.ValidatePackageID(extensionInstallPackageID); err != nil {
				return fmt.Errorf("validating package id %q: %w", extensionInstallPackageID, err)
			}
			payload, err := json.Marshal(struct {
				PackageID    string `json:"package_id"`
				ReattachFrom string `json:"reattach_from,omitempty"`
			}{
				PackageID:    extensionInstallPackageID,
				ReattachFrom: reattachID,
			})
			if err != nil {
				return fmt.Errorf("encoding rig install: %w", err)
			}
			body, err = runControlRequest(cmd, http.MethodPost, "/rigs", "installing rig", payload)
			if err != nil {
				return err
			}
		} else {
			archive, given, err := readFileOrStdin(cmd, "file", extensionInstallFile, "rig archive")
			if err != nil {
				return err
			}
			if !given || len(archive) == 0 {
				return errors.New("rig install requires --file, --package-id, or piped stdin")
			}
			path := "/rigs"
			if reattachID != "" {
				path += "?" + url.Values{"reattach_from": {reattachID}}.Encode()
			}
			body, err = sendControlRequest(cmd, http.MethodPost, path, "installing rig", "application/zip", bytes.NewReader(archive), http.StatusOK)
			if err != nil {
				return err
			}
		}

		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var installed struct {
			ID        string `json:"id"`
			PackageID string `json:"package_id"`
			Name      string `json:"name"`
			Status    string `json:"status"`
		}
		if err := json.Unmarshal(body, &installed); err != nil {
			return fmt.Errorf("decoding rig: %w", err)
		}
		label := installed.PackageID
		if label == "" {
			label = installed.Name
		}
		if label == "" {
			label = "package"
		}
		if installed.Status != "" {
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "rig %s installed as %s (%s)\n", label, installed.ID, installed.Status)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "rig %s installed as %s\n", label, installed.ID)
		return err
	},
}

var extensionApproveCmd = &cobra.Command{
	Use:   "approve RIG",
	Short: "Show what a rig can do, then approve and start it",
	Long: `Read the installed rig (GET /rigs/{uuid}), show its version, package
digest, permissions and settings on stderr, with a warning if it can send project
data outside Marasi, then approve that digest (POST /rigs/{uuid}/approve).

There is no confirmation step: to review without approving, use
"rig get RIG". Approving trusts the digest and its permissions on this
instance machine, accepts the saved data the project has for the rig, and
starts it if it is enabled. It never deletes saved data.

Settings are shown with the values the rig will start with, and the
default beside each one that differs, since values can come with a shared
project. --set KEY=VALUE changes one in the same request. If a value does not
fit the setting, nothing is saved or approved.

If the installed package changes in between, the approval is refused with
rig_changed (409), if a saved setting changes, with rig_settings_changed
(409), and if another project opens, with project_changed (409). Nothing is
approved or saved then. With --json, only the approved installation is printed,
including its digest and permissions.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		// A clone of the project holds the same installation and digest with
		// settings that were never shown, so review and approve in one project.
		if projectToken == "" {
			token, err := openProjectToken(cmd.Context())
			if err != nil {
				return fmt.Errorf("approving rig: %w", err)
			}
			projectToken = token
		}
		path, err := extensionPath(cmd, args[0], "")
		if err != nil {
			return err
		}
		review, err := readExtensionReview(cmd, path)
		if err != nil {
			return err
		}
		values, err := review.settings.parse(extensionApproveSet)
		if err != nil {
			return err
		}
		maps.Copy(review.settings.Current, values)
		if !jsonOutput {
			if err := review.write(cmd.ErrOrStderr()); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(struct {
			Digest        string         `json:"digest"`
			SettingsToken string         `json:"settings_token,omitempty"`
			Settings      map[string]any `json:"settings,omitempty"`
		}{Digest: review.Digest, SettingsToken: review.SettingsToken, Settings: values})
		if err != nil {
			return fmt.Errorf("encoding rig approval: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, path+"/approve", "approving rig", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var approved struct {
			Status    string `json:"status"`
			ErrorCode string `json:"error_code"`
		}
		if err := json.Unmarshal(body, &approved); err == nil && approved.Status == "error" && approved.ErrorCode != "" {
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "rig %s approved (error: %s)\n", args[0], approved.ErrorCode)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "rig %s approved\n", args[0])
		return err
	},
}

// extensionReview is what someone approving an installed rig is shown.
type extensionReview struct {
	PackageID     string                       `json:"package_id"`
	Version       string                       `json:"version"`
	Digest        string                       `json:"digest"`
	SettingsToken string                       `json:"settings_token"`
	Permissions   []domain.ExtensionPermission `json:"permissions"`
	settings      installedSettings
}

// readExtensionReview reads the installation at path, refusing one that has no
// package digest to approve.
func readExtensionReview(cmd *cobra.Command, path string) (extensionReview, error) {
	body, err := runControlRequest(cmd, http.MethodGet, path, "getting rig", nil)
	if err != nil {
		return extensionReview{}, err
	}
	var installed struct {
		extensionReview
		Status    string `json:"status"`
		ErrorCode string `json:"error_code"`
	}
	if err := json.Unmarshal(body, &installed); err != nil {
		return extensionReview{}, fmt.Errorf("decoding rig: %w", err)
	}
	if installed.Digest == "" {
		return extensionReview{}, fmt.Errorf("approving rig: no package to approve (%s)", cmp.Or(installed.ErrorCode, installed.Status, "no digest"))
	}
	settings, err := decodeInstalledSettings(body)
	if err != nil {
		return extensionReview{}, err
	}
	installed.settings = settings
	return installed.extensionReview, nil
}

// write writes the review. The version comes from a package nobody has approved
// yet, so its unprintable characters are replaced: a terminal escape in it could
// otherwise hide the permissions.
func (review extensionReview) write(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\ndigest: %s\n", review.PackageID, printableText(review.Version), review.Digest)
	if len(review.Permissions) == 0 {
		b.WriteString("permissions: none\n")
	} else {
		b.WriteString("permissions:\n")
	}
	canSendData := false
	for _, permission := range review.Permissions {
		info, known := domain.LookupExtensionPermission(permission)
		if !known {
			info.Description = "Not known to this version of marasi."
		}
		canSendData = canSendData || info.ExfiltrationWarning
		fmt.Fprintf(&b, "  %s: %s\n", permission, info.Description)
	}
	if canSendData {
		b.WriteString("warning: can send project data outside Marasi\n")
	}
	if len(review.settings.Declared) > 0 {
		b.WriteString("settings:\n")
	}
	for _, setting := range review.settings.Declared {
		value := review.settings.Current[setting.Key]
		fmt.Fprintf(&b, "  %s: %s", setting.Key, formatSettingValue(value))
		if value != setting.Default {
			fmt.Fprintf(&b, " (default %s)", formatSettingValue(setting.Default))
		}
		b.WriteString("\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

var extensionRemoveCmd = &cobra.Command{
	Use:   "remove RIG",
	Short: "Remove a rig and the scope rules it owns",
	Long: `Remove a rig from the open project (DELETE /rigs/{uuid}): its
Lua VMs stop, and the scope rules it owns are deleted.

By default, owned project documents are preserved under a dormant removed
record so a future install can pass --reattach-from. Pass --delete-data to
permanently delete owned documents and attachments as well.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionPath(cmd, args[0], "")
		if err != nil {
			return err
		}
		if extensionRemoveDeleteData {
			path += "?delete_data=true"
		}
		body, err := runControlRequest(cmd, http.MethodDelete, path, "removing rig", nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "rig %s removed\n", args[0])
	},
}

var extensionLogsCmd = &cobra.Command{
	Use:   "logs RIG",
	Short: "List rig logs",
	Long: `List the bounded in-memory log ring buffer (print lines and Lua hook/route
runtime errors) for a rig installation (GET /rigs/{uuid}/logs).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := extensionPath(cmd, args[0], "/logs")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "listing rig logs", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeExtensionLogs(body, cmd.OutOrStdout())
	},
}

var extensionCallCmd = &cobra.Command{
	Use:   "call RIG ROUTE",
	Short: "Call an exported rig route",
	Long: `Invoke an exported route in an enabled rig's routes.lua
(POST /rigs/{uuid}/fn/{route}) with a JSON input value and print its
JSON return value to stdout.

Pass input with --input, --file, or piped stdin. If omitted, an empty JSON
object {} is sent.

Refusals: function_not_found (404), rig_untrusted / rig_disabled /
rig_error / rig_removed (409), rig_busy (503), lua_error
(400), or custom marasi.error refusals.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		route := args[1]
		if err := domain.ValidateExtensionRouteName(route); err != nil {
			return fmt.Errorf("validating route name %q: %w", route, err)
		}
		if _, err := parseExtensionArgument(args[0]); err != nil {
			return err
		}
		payload, err := readExtensionCallInput(cmd)
		if err != nil {
			return err
		}
		path, err := extensionPath(cmd, args[0], "/fn/"+route)
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "calling rig", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		_, err = cmd.OutOrStdout().Write(body)
		return err
	},
}

var extensionEnableCmd = &cobra.Command{
	Use:   "enable RIG",
	Short: "Enable a rig",
	Long:  "Enable a trusted rig installation in the open project (POST /rigs/{uuid}/enable).",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runExtensionEnableDisable(cmd, args[0], true, "enabling rig", "enabled")
	},
}

var extensionDisableCmd = &cobra.Command{
	Use:   "disable RIG",
	Short: "Disable a rig",
	Long:  "Disable a rig installation in the open project and unload its Lua VMs (POST /rigs/{uuid}/enable).",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runExtensionEnableDisable(cmd, args[0], false, "disabling rig", "disabled")
	},
}

func runExtensionEnableDisable(cmd *cobra.Command, id string, enabled bool, operation, state string) error {
	payload, err := json.Marshal(struct {
		Enabled bool `json:"enabled"`
	}{Enabled: enabled})
	if err != nil {
		return fmt.Errorf("encoding rig %s: %w", state, err)
	}
	path, err := extensionPath(cmd, id, "/enable")
	if err != nil {
		return err
	}
	body, err := runControlRequest(cmd, http.MethodPost, path, operation, payload)
	if err != nil {
		return err
	}
	return writeConfirmation(cmd, body, "rig %s %s\n", id, state)
}

func readExtensionCallInput(cmd *cobra.Command) ([]byte, error) {
	inputSet := cmd.Flags().Changed("input")
	fileSet := cmd.Flags().Changed("file")
	if inputSet && fileSet {
		return nil, errors.New("rig call accepts --input or --file, not both")
	}

	var raw []byte
	switch {
	case inputSet:
		raw = []byte(extensionCallInput)
	case fileSet:
		var err error
		raw, _, err = readFileOrStdin(cmd, "file", extensionCallFile, "rig input")
		if err != nil {
			return nil, err
		}
	default:
		stdinRaw, given, err := readFileOrStdin(cmd, "file", "", "rig input")
		if err != nil {
			return nil, err
		}
		if !given || len(bytes.TrimSpace(stdinRaw)) == 0 {
			return []byte("{}"), nil
		}
		raw = stdinRaw
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}"), nil
	}
	var parsed any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decoding rig input: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("decoding rig input: trailing data after JSON value")
	}
	return trimmed, nil
}

func writeExtensionList(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			ID          string `json:"id"`
			PackageID   string `json:"package_id"`
			Name        string `json:"name"`
			Version     string `json:"version"`
			Status      string `json:"status"`
			Enabled     bool   `json:"enabled"`
			Development bool   `json:"development"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding rig list: %w", err)
	}
	table := newListTable(stdout, "ID", "PACKAGE", "NAME", "VERSION", "STATUS", "DEVELOPMENT")
	for _, item := range response.Items {
		status := item.Status
		if status == "" {
			if item.Enabled {
				status = "enabled"
			} else {
				status = "disabled"
			}
		}
		pkg := item.PackageID
		if pkg == "" {
			pkg = "-"
		}
		version := item.Version
		if version == "" {
			version = "-"
		}
		table.row(item.ID, pkg, item.Name, version, status, strconv.FormatBool(item.Development))
	}
	return table.flush()
}

func writeExtensionGet(body []byte, stdout io.Writer) error {
	var detail struct {
		ID                  string    `json:"id"`
		PackageID           string    `json:"package_id"`
		Name                string    `json:"name"`
		Version             string    `json:"version"`
		Author              string    `json:"author"`
		Description         string    `json:"description"`
		Status              string    `json:"status"`
		Enabled             bool      `json:"enabled"`
		TrustReason         string    `json:"trust_reason"`
		Digest              string    `json:"digest"`
		Permissions         []string  `json:"permissions"`
		GrantedPermissions  []string  `json:"granted_permissions"`
		ReplacedPermissions *[]string `json:"replaced_permissions"`
		Development         bool      `json:"development"`
		ErrorCode           string    `json:"error_code"`
		ErrorMessage        string    `json:"error_message"`
		DiffersFromLibrary  bool      `json:"differs_from_library"`
		LibraryVersion      string    `json:"library_version"`
		LibraryDigest       string    `json:"library_digest"`
		Index               *struct {
			Hooks  []string       `json:"hooks"`
			Routes map[string]any `json:"routes"`
			OnLoad bool           `json:"on_load"`
		} `json:"index"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return fmt.Errorf("decoding rig: %w", err)
	}
	status := detail.Status
	if status == "" {
		if detail.Enabled {
			status = "enabled"
		} else {
			status = "disabled"
		}
	}
	var b strings.Builder
	writeField := func(label, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s: %s\n", label, value)
		}
	}
	writeField("id", detail.ID)
	writeField("package_id", detail.PackageID)
	writeField("name", detail.Name)
	writeField("version", detail.Version)
	writeField("author", detail.Author)
	writeField("description", detail.Description)
	writeField("status", status)
	writeField("trust_reason", detail.TrustReason)
	writeField("digest", detail.Digest)
	if detail.Development {
		writeField("development", "true")
	}
	if detail.LibraryDigest != "" {
		writeField("differs_from_library", strconv.FormatBool(detail.DiffersFromLibrary))
		writeField("library_version", detail.LibraryVersion)
		writeField("library_digest", detail.LibraryDigest)
	}
	if len(detail.Permissions) > 0 {
		writeField("permissions", strings.Join(detail.Permissions, ", "))
	}
	if len(detail.GrantedPermissions) > 0 {
		writeField("granted_permissions", strings.Join(detail.GrantedPermissions, ", "))
	}
	if detail.ReplacedPermissions != nil {
		writeField("replaced_permissions", cmp.Or(strings.Join(*detail.ReplacedPermissions, ", "), "none"))
	}
	if detail.Index != nil {
		if len(detail.Index.Hooks) > 0 {
			writeField("hooks", strings.Join(detail.Index.Hooks, ", "))
		}
		if detail.Index.OnLoad {
			writeField("on_load", "true")
		}
		if len(detail.Index.Routes) > 0 {
			names := make([]string, 0, len(detail.Index.Routes))
			for name := range detail.Index.Routes {
				names = append(names, name)
			}
			slices.Sort(names)
			writeField("routes", strings.Join(names, ", "))
		}
	}
	if detail.ErrorCode != "" || detail.ErrorMessage != "" {
		if detail.ErrorCode != "" && detail.ErrorMessage != "" {
			writeField("error", detail.ErrorCode+": "+detail.ErrorMessage)
		} else if detail.ErrorCode != "" {
			writeField("error", detail.ErrorCode)
		} else {
			writeField("error", detail.ErrorMessage)
		}
	}
	_, err := io.WriteString(stdout, b.String())
	return err
}

func writeExtensionLogs(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			Time   time.Time `json:"time"`
			Level  string    `json:"level"`
			Source string    `json:"source"`
			Text   string    `json:"text"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding rig logs: %w", err)
	}
	for _, item := range response.Items {
		var err error
		switch {
		case item.Level != "" && item.Source != "":
			_, err = fmt.Fprintf(stdout, "%s %s [%s] %s\n", item.Time.Format(time.RFC3339), item.Level, item.Source, item.Text)
		case item.Level != "":
			_, err = fmt.Fprintf(stdout, "%s %s %s\n", item.Time.Format(time.RFC3339), item.Level, item.Text)
		default:
			_, err = fmt.Fprintf(stdout, "%s %s\n", item.Time.Format(time.RFC3339), item.Text)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
