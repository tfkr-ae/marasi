package service

import (
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/extensions"
)

// Names of the events that announce a change to an installation, the rig
// library, or a rig secret.
const (
	eventExtensionAdded            = "rig.added"
	eventExtensionUpdated          = "rig.updated"
	eventExtensionEnabled          = "rig.enabled"
	eventExtensionRemoved          = "rig.removed"
	eventRigLibraryAdded           = "rig.library.added"
	eventRigLibraryUpdated         = "rig.library.updated"
	eventRigLibraryRemoved         = "rig.library.removed"
	eventRigLibrarySettingsUpdated = "rig.library.settings.updated"
	eventRigSecretUpdated          = "rig.secret.updated"
	eventRigSecretRemoved          = "rig.secret.removed"
)

// extensionEvent is the JSON body of a live-only extension.event SSE frame.
type extensionEvent struct {
	ID        uuid.UUID `json:"id"`
	PackageID string    `json:"package_id,omitempty"`
	Name      string    `json:"name"`
	Event     string    `json:"event"`
	Payload   any       `json:"payload"`
	Time      time.Time `json:"time"`
}

// extensionLogEvent is the JSON body of a live-only extension.log SSE frame.
type extensionLogEvent struct {
	ID        uuid.UUID                     `json:"id"`                   // extension UUID
	PackageID string                        `json:"package_id,omitempty"` // package ID for packaged extensions
	Name      string                        `json:"name"`                 // extension name
	Time      time.Time                     `json:"time"`                 // when the log entry was created
	Level     extensions.ExtensionLogLevel  `json:"level"`                // "info", "warn", or "error"
	Source    extensions.ExtensionLogSource `json:"source"`               // "print", "hook", or "route"
	Text      string                        `json:"text"`                 // log message (capped at 8 KiB)
}

// ExtensionEvents is an extension option for NewProjectLifecycle. It announces
// an enabled extension's print/error logs (extension.log) and marasi:emit
// payloads (extension.event) live-only on /events.
func (l *listenerLifecycle) ExtensionEvents(runtime *extensions.Runtime) error {
	id := runtime.Data.ID
	err := extensions.ExtensionWithLogHandler(func(entry extensions.ExtensionLog) error {
		data := runtime.MetadataSnapshot()
		if data.Enabled {
			var packageID string
			if data.PackageID != nil {
				packageID = *data.PackageID
			}
			l.events.publishExtensionLive(id, "rig.log", extensionLogEvent{
				ID:        id,
				PackageID: packageID,
				Name:      data.Name,
				Time:      entry.Time,
				Level:     entry.Level,
				Source:    entry.Source,
				Text:      entry.Text,
			})
		}
		return nil
	})(runtime)
	if err != nil {
		return err
	}
	return extensions.ExtensionWithEmitHandler(func(eventName string, payload any) error {
		data := runtime.MetadataSnapshot()
		if data.Enabled {
			var packageID string
			if data.PackageID != nil {
				packageID = *data.PackageID
			}
			l.events.publishExtensionLive(id, "rig.event", extensionEvent{
				ID:        id,
				PackageID: packageID,
				Name:      data.Name,
				Event:     eventName,
				Payload:   payload,
				Time:      time.Now().UTC(),
			})
		}
		return nil
	})(runtime)
}
