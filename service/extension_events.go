package service

import (
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/extensions"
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
	ID        uuid.UUID `json:"id"`                   // extension UUID
	PackageID string    `json:"package_id,omitempty"` // package ID for packaged extensions
	Name      string    `json:"name"`                 // extension name
	Time      time.Time `json:"time"`                 // when the log entry was created
	Level     string    `json:"level"`                // "info", "warn", or "error"
	Source    string    `json:"source"`               // "print", "hook", or "route"
	Text      string    `json:"text"`                 // log message (capped at 8 KiB)
}

// extensionGUIRenderedEvent is the JSON body of an extension.gui.rendered SSE event.
type extensionGUIRenderedEvent struct {
	ID     uuid.UUID `json:"id"`     // extension UUID
	Name   string    `json:"name"`   // extension name
	Target string    `json:"target"` // "toast", or where the client draws schema
	Schema any       `json:"schema"` // the table passed to marasi.gui:render
}

// extensionGUIUpdatedEvent is the JSON body of an extension.gui.updated SSE event.
type extensionGUIUpdatedEvent struct {
	ID    uuid.UUID `json:"id"`    // extension UUID
	Name  string    `json:"name"`  // extension name
	Key   string    `json:"key"`   // UI state key
	Value any       `json:"value"` // the value passed to marasi.gui:update
}

// extensionUI is the body of GET /extension/{id}/ui: what the extension last
// drew per render target, other than a toast, and its last UI state per key.
type extensionUI struct {
	ID      uuid.UUID      `json:"id"`
	Name    string         `json:"name"`
	Renders map[string]any `json:"renders"`
	State   map[string]any `json:"state"`
}

// ExtensionEvents is an extension option for NewProjectLifecycle. It gives the
// extension marasi.gui and announces its print lines and marasi.gui calls on
// /events, which is how a client of a service instance draws extension UI.
func (l *listenerLifecycle) ExtensionEvents(runtime *extensions.Runtime) error {
	id := runtime.Data.ID
	err := extensions.ExtensionWithLogHandler(func(entry extensions.ExtensionLog) error {
		data := runtime.MetadataSnapshot()
		if data.Enabled {
			var packageID string
			if data.PackageID != nil {
				packageID = *data.PackageID
			}
			l.events.publishExtensionLive(id, "extension.log", extensionLogEvent{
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
	err = extensions.ExtensionWithEmitHandler(func(eventName string, payload any) error {
		data := runtime.MetadataSnapshot()
		if data.Enabled {
			var packageID string
			if data.PackageID != nil {
				packageID = *data.PackageID
			}
			l.events.publishExtensionLive(id, "extension.event", extensionEvent{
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
	if err != nil {
		return err
	}
	// What an enabled extension draws is kept for GET /extension/{id}/ui,
	// so a client that joins later can draw it.
	return extensions.WithGUI(extensions.GUI{
		Type: extensions.ServiceGUIType,
		Render: func(target string, schema any) {
			data := runtime.MetadataSnapshot()
			if !data.Enabled {
				return
			}
			runtime.KeepRender(target, schema)
			l.events.publish("extension.gui.rendered", extensionGUIRenderedEvent{ID: id, Name: data.Name, Target: target, Schema: schema})
		},
		Update: func(key string, value any) {
			data := runtime.MetadataSnapshot()
			if !data.Enabled {
				return
			}
			runtime.KeepUpdate(key, value)
			l.events.publish("extension.gui.updated", extensionGUIUpdatedEvent{ID: id, Name: data.Name, Key: key, Value: value})
		},
	})(runtime)
}
