package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/service"
)

var (
	serviceSettingBodyThreshold         int64
	serviceSettingWebSocketMaxMessage   int64
	serviceSettingStreamMaxMessage      int64
	serviceSettingDocMaxBodyBytes       int64
	serviceSettingDocMaxAttachmentBytes int64
	serviceSettingDocRigQuotaBytes      int64
	serviceSettingDocRigMaxCount        int64
	serviceSettingDocClientQuotaBytes   int64
)

func init() {
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingBodyThreshold, "body-threshold", 0, "HTTP body pass-through threshold in bytes (0 restores the 64 MiB default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingWebSocketMaxMessage, "websocket-max-message-size", 0, "WebSocket per-message size limit in bytes for new connections (0 restores the 64 MiB default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingStreamMaxMessage, "stream-max-message-size", 0, "Stream per-message size limit in bytes for new streamed pairs (0 restores the 64 MiB default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingDocMaxBodyBytes, "documents-max-body-bytes", 0, "Maximum project document body size in bytes (0 restores the 5 MiB default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingDocMaxAttachmentBytes, "documents-max-attachment-bytes", 0, "Maximum project document attachment size in bytes (0 restores the 20 MiB default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingDocRigQuotaBytes, "documents-rig-quota-bytes", 0, "Maximum aggregate document and attachment bytes per rig in a project (0 restores the 50 MiB default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingDocRigMaxCount, "documents-rig-max-count", 0, "Maximum number of documents per rig in a project (0 restores the 1000 default)")
	serviceSettingsSetCmd.Flags().Int64Var(&serviceSettingDocClientQuotaBytes, "documents-client-quota-bytes", 0, "Maximum aggregate document and attachment bytes per client in a project (0 means unlimited)")

	serviceSettingsCmd.AddCommand(serviceSettingsGetCmd, serviceSettingsSetCmd)
	serviceCmd.AddCommand(serviceSettingsCmd)
}

var serviceSettingsCmd = &cobra.Command{
	Use:   "settings",
	Short: "Inspect and update machine-level service settings",
	Long: `Inspect and update machine-level service settings stored in
marasi_config.yaml and shared by every service instance using the same config
directory. Changes take effect immediately on the running instance for new
HTTP pairs, new WebSocket connections, new streamed pairs, and document
operations. For project-level client settings, use "marasi settings".`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var serviceSettingsGetCmd = &cobra.Command{
	Use:   "get",
	Short: "Print machine-level service settings",
	Long: `Print machine-level service settings from marasi_config.yaml, showing
each effective value alongside whether it comes from the built-in default or
a configured override. With --json, prints configured, effective, and defaults.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/service/settings", "getting service settings", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var snapshot service.MachineSettingsSnapshot
		if err := json.Unmarshal(body, &snapshot); err != nil {
			return fmt.Errorf("decoding service settings: %w", err)
		}
		return writeMachineSettingsHuman(cmd.OutOrStdout(), snapshot)
	},
}

var serviceSettingsSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Update machine-level service settings",
	Long: `Update one or more machine-level service settings in marasi_config.yaml.
Only the flags you pass change; omitted settings stay as they are. Pass 0 to
restore a setting to its built-in default (or unlimited for
--documents-client-quota-bytes). Negative values are refused. Changes take
effect immediately on the running instance.`,
	Example: `  marasi service settings set --body-threshold 16777216
  marasi service settings set --documents-max-body-bytes 10485760 --documents-rig-max-count 2000
  marasi service settings set --body-threshold 0`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		update, changed := buildMachineSettingsUpdate(cmd)
		if !changed {
			return errors.New("specify at least one setting flag to update")
		}
		payload, err := json.Marshal(update)
		if err != nil {
			return fmt.Errorf("encoding service settings: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPut, "/service/settings", "updating service settings", payload)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "service settings updated\n")
	},
}

func buildMachineSettingsUpdate(cmd *cobra.Command) (marasi.MachineSettingsUpdate, bool) {
	flags := cmd.Flags()
	var update marasi.MachineSettingsUpdate
	changed := false

	if flags.Changed("body-threshold") {
		v := serviceSettingBodyThreshold
		update.BodyThreshold = &v
		changed = true
	}
	if flags.Changed("websocket-max-message-size") {
		v := serviceSettingWebSocketMaxMessage
		update.WebSocketMaxMessageSize = &v
		changed = true
	}
	if flags.Changed("stream-max-message-size") {
		v := serviceSettingStreamMaxMessage
		update.StreamMaxMessageSize = &v
		changed = true
	}

	var docs marasi.DocumentsConfigUpdate
	docsChanged := false
	if flags.Changed("documents-max-body-bytes") {
		v := serviceSettingDocMaxBodyBytes
		docs.MaxBodyBytes = &v
		docsChanged = true
	}
	if flags.Changed("documents-max-attachment-bytes") {
		v := serviceSettingDocMaxAttachmentBytes
		docs.MaxAttachmentBytes = &v
		docsChanged = true
	}
	if flags.Changed("documents-rig-quota-bytes") {
		v := serviceSettingDocRigQuotaBytes
		docs.ExtensionQuotaBytes = &v
		docsChanged = true
	}
	if flags.Changed("documents-rig-max-count") {
		v := serviceSettingDocRigMaxCount
		docs.ExtensionMaxCount = &v
		docsChanged = true
	}
	if flags.Changed("documents-client-quota-bytes") {
		v := serviceSettingDocClientQuotaBytes
		docs.ClientQuotaBytes = &v
		docsChanged = true
	}
	if docsChanged {
		update.Documents = &docs
		changed = true
	}
	return update, changed
}

func writeMachineSettingsHuman(w io.Writer, snapshot service.MachineSettingsSnapshot) error {
	rows := []struct {
		name       string
		configured int64
		effective  int64
		def        int64
		zeroMeans  string
	}{
		{"body_threshold", snapshot.Configured.BodyThreshold, snapshot.Effective.BodyThreshold, snapshot.Defaults.BodyThreshold, ""},
		{"websocket_max_message_size", snapshot.Configured.WebSocketMaxMessageSize, snapshot.Effective.WebSocketMaxMessageSize, snapshot.Defaults.WebSocketMaxMessageSize, ""},
		{"stream_max_message_size", snapshot.Configured.StreamMaxMessageSize, snapshot.Effective.StreamMaxMessageSize, snapshot.Defaults.StreamMaxMessageSize, ""},
		{"documents.max_body_bytes", snapshot.Configured.Documents.MaxBodyBytes, snapshot.Effective.Documents.MaxBodyBytes, snapshot.Defaults.Documents.MaxBodyBytes, ""},
		{"documents.max_attachment_bytes", snapshot.Configured.Documents.MaxAttachmentBytes, snapshot.Effective.Documents.MaxAttachmentBytes, snapshot.Defaults.Documents.MaxAttachmentBytes, ""},
		{"documents.rig_quota_bytes", snapshot.Configured.Documents.ExtensionQuotaBytes, snapshot.Effective.Documents.ExtensionQuotaBytes, snapshot.Defaults.Documents.ExtensionQuotaBytes, ""},
		{"documents.rig_max_count", snapshot.Configured.Documents.ExtensionMaxCount, snapshot.Effective.Documents.ExtensionMaxCount, snapshot.Defaults.Documents.ExtensionMaxCount, ""},
		{"documents.client_quota_bytes", snapshot.Configured.Documents.ClientQuotaBytes, snapshot.Effective.Documents.ClientQuotaBytes, snapshot.Defaults.Documents.ClientQuotaBytes, "unlimited"},
	}

	for _, row := range rows {
		effectiveLabel := fmt.Sprintf("%d", row.effective)
		if row.effective == 0 && row.zeroMeans != "" {
			effectiveLabel = row.zeroMeans
		}
		defaultLabel := fmt.Sprintf("%d", row.def)
		if row.def == 0 && row.zeroMeans != "" {
			defaultLabel = row.zeroMeans
		}
		var err error
		if row.configured == 0 {
			_, err = fmt.Fprintf(w, "%s: %s (default)\n", row.name, effectiveLabel)
		} else {
			_, err = fmt.Fprintf(w, "%s: %s (override; default %s)\n", row.name, effectiveLabel, defaultLabel)
		}
		if err != nil {
			return fmt.Errorf("writing service settings: %w", err)
		}
	}
	return nil
}
