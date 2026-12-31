package marasi

import (
	"context"
	"errors"
	"fmt"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// ErrInvalidMachineSettings reports that one or more machine settings values
// cannot be used (for example, a negative limit or quota).
var ErrInvalidMachineSettings = errors.New("invalid machine settings")

// MachineSettings holds the machine-level size limits and document quotas
// kept in marasi.db. Zero values select the built-in defaults (and
// unlimited aggregate bytes for Documents.ClientQuotaBytes).
type MachineSettings struct {
	BodyThreshold           int64           `json:"body_threshold"`
	WebSocketMaxMessageSize int64           `json:"websocket_max_message_size"`
	StreamMaxMessageSize    int64           `json:"stream_max_message_size"`
	Documents               DocumentsConfig `json:"documents"`
}

// MachineSettingsUpdate changes one or more machine settings. Nil fields stay
// as they are; a pointer to 0 restores that field to its built-in default.
type MachineSettingsUpdate struct {
	BodyThreshold           *int64                 `json:"body_threshold,omitempty"`
	WebSocketMaxMessageSize *int64                 `json:"websocket_max_message_size,omitempty"`
	StreamMaxMessageSize    *int64                 `json:"stream_max_message_size,omitempty"`
	Documents               *DocumentsConfigUpdate `json:"documents,omitempty"`
}

// DocumentsConfigUpdate changes one or more project document limits or quotas.
// Nil fields stay as they are; a pointer to 0 restores the built-in default
// (unlimited aggregate bytes for ClientQuotaBytes).
type DocumentsConfigUpdate struct {
	MaxBodyBytes        *int64 `json:"max_body_bytes,omitempty"`
	MaxAttachmentBytes  *int64 `json:"max_attachment_bytes,omitempty"`
	ExtensionQuotaBytes *int64 `json:"rig_quota_bytes,omitempty"`
	ExtensionMaxCount   *int64 `json:"rig_max_count,omitempty"`
	ClientQuotaBytes    *int64 `json:"client_quota_bytes,omitempty"`
}

// DefaultMachineSettings returns the built-in default machine settings.
func DefaultMachineSettings() MachineSettings {
	docDefaults := domain.DefaultDocumentLimits()
	return MachineSettings{
		BodyThreshold:           DefaultBodyThreshold,
		WebSocketMaxMessageSize: marasiws.DefaultMaxMessageSize,
		StreamMaxMessageSize:    stream.DefaultMaxMessageSize,
		Documents: DocumentsConfig{
			MaxBodyBytes:        docDefaults.MaxBodyBytes,
			MaxAttachmentBytes:  docDefaults.MaxAttachmentBytes,
			ExtensionQuotaBytes: docDefaults.ExtensionQuotaBytes,
			ExtensionMaxCount:   docDefaults.ExtensionMaxCount,
			ClientQuotaBytes:    docDefaults.ClientQuotaBytes,
		},
	}
}

// Effective returns s with any non-positive fields replaced by their built-in
// defaults. Documents.ClientQuotaBytes stays 0 (unlimited) unless set to a
// positive value.
func (s MachineSettings) Effective() MachineSettings {
	defaults := DefaultMachineSettings()
	if s.BodyThreshold <= 0 {
		s.BodyThreshold = defaults.BodyThreshold
	}
	if s.WebSocketMaxMessageSize <= 0 {
		s.WebSocketMaxMessageSize = defaults.WebSocketMaxMessageSize
	}
	if s.StreamMaxMessageSize <= 0 {
		s.StreamMaxMessageSize = defaults.StreamMaxMessageSize
	}
	docEffective := s.Documents.Effective()
	s.Documents = DocumentsConfig{
		MaxBodyBytes:        docEffective.MaxBodyBytes,
		MaxAttachmentBytes:  docEffective.MaxAttachmentBytes,
		ExtensionQuotaBytes: docEffective.ExtensionQuotaBytes,
		ExtensionMaxCount:   docEffective.ExtensionMaxCount,
		ClientQuotaBytes:    docEffective.ClientQuotaBytes,
	}
	return s
}

// Validate rejects negative values in deterministic field order.
func (s MachineSettings) Validate() error {
	if s.WebSocketMaxMessageSize < 0 {
		return fmt.Errorf("%w: websocket_max_message_size is %d: use 0 for the 64 MiB default or a positive number of bytes", ErrInvalidMachineSettings, s.WebSocketMaxMessageSize)
	}
	if s.StreamMaxMessageSize < 0 {
		return fmt.Errorf("%w: stream_max_message_size is %d: use 0 for the 64 MiB default or a positive number of bytes", ErrInvalidMachineSettings, s.StreamMaxMessageSize)
	}
	if s.BodyThreshold < 0 {
		return fmt.Errorf("%w: body_threshold is %d: use 0 for the 64 MiB default or a positive number of bytes", ErrInvalidMachineSettings, s.BodyThreshold)
	}
	if s.Documents.MaxBodyBytes < 0 {
		return fmt.Errorf("%w: documents.max_body_bytes is %d: use 0 for the 5 MiB default or a positive number of bytes", ErrInvalidMachineSettings, s.Documents.MaxBodyBytes)
	}
	if s.Documents.MaxAttachmentBytes < 0 {
		return fmt.Errorf("%w: documents.max_attachment_bytes is %d: use 0 for the 20 MiB default or a positive number of bytes", ErrInvalidMachineSettings, s.Documents.MaxAttachmentBytes)
	}
	if s.Documents.ExtensionQuotaBytes < 0 {
		return fmt.Errorf("%w: documents.rig_quota_bytes is %d: use 0 for the 50 MiB default or a positive number of bytes", ErrInvalidMachineSettings, s.Documents.ExtensionQuotaBytes)
	}
	if s.Documents.ExtensionMaxCount < 0 {
		return fmt.Errorf("%w: documents.rig_max_count is %d: use 0 for the 1000 default or a positive count", ErrInvalidMachineSettings, s.Documents.ExtensionMaxCount)
	}
	if s.Documents.ClientQuotaBytes < 0 {
		return fmt.Errorf("%w: documents.client_quota_bytes is %d: use 0 for unlimited or a positive number of bytes", ErrInvalidMachineSettings, s.Documents.ClientQuotaBytes)
	}
	return nil
}

// MachineSettings returns the configured machine settings in cfg.
func (cfg *Config) MachineSettings() MachineSettings {
	return MachineSettings{
		BodyThreshold:           cfg.BodyThreshold,
		WebSocketMaxMessageSize: cfg.WebSocketMaxMessageSize,
		StreamMaxMessageSize:    cfg.StreamMaxMessageSize,
		Documents:               cfg.Documents,
	}
}

// UpdateMachineSettings validates and saves the fields set in update into
// marasi.db, leaving omitted fields untouched.
func (cfg *Config) UpdateMachineSettings(update MachineSettingsUpdate) error {
	check := MachineSettings{}
	if update.BodyThreshold != nil {
		check.BodyThreshold = *update.BodyThreshold
	}
	if update.WebSocketMaxMessageSize != nil {
		check.WebSocketMaxMessageSize = *update.WebSocketMaxMessageSize
	}
	if update.StreamMaxMessageSize != nil {
		check.StreamMaxMessageSize = *update.StreamMaxMessageSize
	}
	if update.Documents != nil {
		if update.Documents.MaxBodyBytes != nil {
			check.Documents.MaxBodyBytes = *update.Documents.MaxBodyBytes
		}
		if update.Documents.MaxAttachmentBytes != nil {
			check.Documents.MaxAttachmentBytes = *update.Documents.MaxAttachmentBytes
		}
		if update.Documents.ExtensionQuotaBytes != nil {
			check.Documents.ExtensionQuotaBytes = *update.Documents.ExtensionQuotaBytes
		}
		if update.Documents.ExtensionMaxCount != nil {
			check.Documents.ExtensionMaxCount = *update.Documents.ExtensionMaxCount
		}
		if update.Documents.ClientQuotaBytes != nil {
			check.Documents.ClientQuotaBytes = *update.Documents.ClientQuotaBytes
		}
	}
	if err := check.Validate(); err != nil {
		return err
	}
	var updated localstore.MachineSettingsRecord
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		var updateErr error
		updated, updateErr = store.UpdateMachineSettings(context.Background(), MachineSettingsUpdateToRecord(update))
		return updateErr
	})
	if err != nil {
		return err
	}
	applied := MachineSettingsFromRecord(updated)
	cfg.BodyThreshold = applied.BodyThreshold
	cfg.WebSocketMaxMessageSize = applied.WebSocketMaxMessageSize
	cfg.StreamMaxMessageSize = applied.StreamMaxMessageSize
	cfg.Documents = applied.Documents
	return nil
}

// MachineSettingsFromRecord converts a localstore settings record into
// MachineSettings.
func MachineSettingsFromRecord(record localstore.MachineSettingsRecord) MachineSettings {
	return MachineSettings{
		BodyThreshold:           record.BodyThreshold,
		WebSocketMaxMessageSize: record.WebSocketMaxMessageSize,
		StreamMaxMessageSize:    record.StreamMaxMessageSize,
		Documents: DocumentsConfig{
			MaxBodyBytes:        record.DocumentsMaxBodyBytes,
			MaxAttachmentBytes:  record.DocumentsMaxAttachmentBytes,
			ExtensionQuotaBytes: record.DocumentsRigQuotaBytes,
			ExtensionMaxCount:   record.DocumentsRigMaxCount,
			ClientQuotaBytes:    record.DocumentsClientQuotaBytes,
		},
	}
}

// MachineSettingsUpdateToRecord converts a MachineSettingsUpdate into a
// localstore update record.
func MachineSettingsUpdateToRecord(update MachineSettingsUpdate) localstore.MachineSettingsUpdateRecord {
	record := localstore.MachineSettingsUpdateRecord{
		BodyThreshold:           update.BodyThreshold,
		WebSocketMaxMessageSize: update.WebSocketMaxMessageSize,
		StreamMaxMessageSize:    update.StreamMaxMessageSize,
	}
	if update.Documents != nil {
		record.DocumentsMaxBodyBytes = update.Documents.MaxBodyBytes
		record.DocumentsMaxAttachmentBytes = update.Documents.MaxAttachmentBytes
		record.DocumentsRigQuotaBytes = update.Documents.ExtensionQuotaBytes
		record.DocumentsRigMaxCount = update.Documents.ExtensionMaxCount
		record.DocumentsClientQuotaBytes = update.Documents.ClientQuotaBytes
	}
	return record
}

// ApplyMachineSettings updates the running proxy's effective machine settings
// atomically so new requests, WebSocket connections, streamed pairs, and
// document operations use them immediately without restarting
// (docs/adr/2026-12-30-machine-settings-take-effect-immediately-over-the-control-api.md).
func (proxy *Proxy) ApplyMachineSettings(settings MachineSettings) {
	if proxy == nil {
		return
	}
	copied := settings
	proxy.machineSettings.Store(&copied)
}

// webSocketMaxMessageSize returns the per-message size limit in bytes for a
// new WebSocket connection.
func (proxy *Proxy) webSocketMaxMessageSize() int64 {
	if proxy == nil {
		return marasiws.DefaultMaxMessageSize
	}
	if settings := proxy.machineSettings.Load(); settings != nil {
		return settings.Effective().WebSocketMaxMessageSize
	}
	if proxy.Config != nil && proxy.Config.WebSocketMaxMessageSize > 0 {
		return proxy.Config.WebSocketMaxMessageSize
	}
	return marasiws.DefaultMaxMessageSize
}
