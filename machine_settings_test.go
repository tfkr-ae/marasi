package marasi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func int64Ptr(v int64) *int64 { return &v }

func TestMachineSettings_DefaultsAndEffective(t *testing.T) {
	t.Parallel()

	t.Run("should resolve zero settings to built-in defaults", func(t *testing.T) {
		got := (MachineSettings{}).Effective()
		want := DefaultMachineSettings()
		if got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		if want.BodyThreshold != DefaultBodyThreshold ||
			want.WebSocketMaxMessageSize != marasiws.DefaultMaxMessageSize ||
			want.StreamMaxMessageSize != stream.DefaultMaxMessageSize ||
			want.Documents.MaxBodyBytes != domain.DefaultDocumentMaxBodyBytes ||
			want.Documents.MaxAttachmentBytes != domain.DefaultDocumentMaxAttachmentBytes ||
			want.Documents.ExtensionQuotaBytes != domain.DefaultDocumentExtensionQuotaBytes ||
			want.Documents.ExtensionMaxCount != domain.DefaultDocumentExtensionMaxCount ||
			want.Documents.ClientQuotaBytes != 0 {
			t.Fatalf("\nwanted:\nexpected built-in defaults\ngot:\n%+v", want)
		}
	})

	t.Run("should preserve positive overrides while defaulting zero fields", func(t *testing.T) {
		configured := MachineSettings{
			BodyThreshold: 1024,
			Documents: DocumentsConfig{
				MaxBodyBytes:     4096,
				ClientQuotaBytes: 8192,
			},
		}
		got := configured.Effective()
		want := DefaultMachineSettings()
		want.BodyThreshold = 1024
		want.Documents.MaxBodyBytes = 4096
		want.Documents.ClientQuotaBytes = 8192
		if got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
	})
}

func TestMachineSettings_Validate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		settings MachineSettings
		wantText string
	}{
		{name: "body_threshold", settings: MachineSettings{BodyThreshold: -1}, wantText: "body_threshold"},
		{name: "websocket_max_message_size", settings: MachineSettings{WebSocketMaxMessageSize: -1}, wantText: "websocket_max_message_size"},
		{name: "stream_max_message_size", settings: MachineSettings{StreamMaxMessageSize: -1}, wantText: "stream_max_message_size"},
		{name: "documents.max_body_bytes", settings: MachineSettings{Documents: DocumentsConfig{MaxBodyBytes: -1}}, wantText: "documents.max_body_bytes"},
		{name: "documents.max_attachment_bytes", settings: MachineSettings{Documents: DocumentsConfig{MaxAttachmentBytes: -1}}, wantText: "documents.max_attachment_bytes"},
		{name: "documents.rig_quota_bytes", settings: MachineSettings{Documents: DocumentsConfig{ExtensionQuotaBytes: -1}}, wantText: "documents.rig_quota_bytes"},
		{name: "documents.rig_max_count", settings: MachineSettings{Documents: DocumentsConfig{ExtensionMaxCount: -1}}, wantText: "documents.rig_max_count"},
		{name: "documents.client_quota_bytes", settings: MachineSettings{Documents: DocumentsConfig{ClientQuotaBytes: -1}}, wantText: "documents.client_quota_bytes"},
	}

	for _, tc := range cases {
		t.Run("should reject negative "+tc.name, func(t *testing.T) {
			err := tc.settings.Validate()
			if !errors.Is(err, ErrInvalidMachineSettings) {
				t.Fatalf("\nwanted:\nErrInvalidMachineSettings\ngot:\n%v", err)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("\nwanted:\nerror naming %q\ngot:\n%v", tc.wantText, err)
			}
		})
	}
}

func TestConfig_UpdateMachineSettings(t *testing.T) {
	t.Parallel()

	t.Run("should save partial updates, reset to 0, and preserve unrelated config sections", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := New(WithConfigDir(dir)); err != nil {
			t.Fatalf("\nwanted:\nproxy initialized\ngot:\n%v", err)
		}
		cfg, err := ReadConfig(dir)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig read\ngot:\n%v", err)
		}
		if err := cfg.AddChromeProfile("work"); err != nil {
			t.Fatalf("\nwanted:\nchrome profile added\ngot:\n%v", err)
		}

		err = cfg.UpdateMachineSettings(MachineSettingsUpdate{
			BodyThreshold:           int64Ptr(16 << 20),
			WebSocketMaxMessageSize: int64Ptr(8 << 20),
			Documents: &DocumentsConfigUpdate{
				MaxBodyBytes:        int64Ptr(2 << 20),
				ExtensionQuotaBytes: int64Ptr(32 << 20),
				ClientQuotaBytes:    int64Ptr(64 << 20),
			},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nno error\ngot:\n%v", err)
		}

		reloaded, err := ReadConfig(dir)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig reread\ngot:\n%v", err)
		}
		want := MachineSettings{
			BodyThreshold:           16 << 20,
			WebSocketMaxMessageSize: 8 << 20,
			Documents: DocumentsConfig{
				MaxBodyBytes:        2 << 20,
				ExtensionQuotaBytes: 32 << 20,
				ClientQuotaBytes:    64 << 20,
			},
		}
		if reloaded.MachineSettings() != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, reloaded.MachineSettings())
		}
		if len(reloaded.ChromeProfiles) != 1 || reloaded.ChromeProfiles[0] != "work" {
			t.Fatalf("\nwanted:\nchrome profile preserved\ngot:\n%v", reloaded.ChromeProfiles)
		}

		// Reset body_threshold to default (0) and update stream limit without touching others.
		err = reloaded.UpdateMachineSettings(MachineSettingsUpdate{
			BodyThreshold:        int64Ptr(0),
			StreamMaxMessageSize: int64Ptr(4 << 20),
			Documents: &DocumentsConfigUpdate{
				MaxAttachmentBytes: int64Ptr(10 << 20),
				ExtensionMaxCount:  int64Ptr(250),
			},
		})
		if err != nil {
			t.Fatalf("\nwanted:\nno error\ngot:\n%v", err)
		}

		reread, err := ReadConfig(dir)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig reread\ngot:\n%v", err)
		}
		want.BodyThreshold = 0
		want.StreamMaxMessageSize = 4 << 20
		want.Documents.MaxAttachmentBytes = 10 << 20
		want.Documents.ExtensionMaxCount = 250
		if reread.MachineSettings() != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, reread.MachineSettings())
		}
	})

	t.Run("should refuse negative values without modifying marasi_config.yaml", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := New(WithConfigDir(dir)); err != nil {
			t.Fatalf("\nwanted:\nproxy initialized\ngot:\n%v", err)
		}
		configPath := filepath.Join(dir, "marasi_config.yaml")
		before, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig file read\ngot:\n%v", err)
		}

		cfg, err := ReadConfig(dir)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig read\ngot:\n%v", err)
		}
		err = cfg.UpdateMachineSettings(MachineSettingsUpdate{
			BodyThreshold: int64Ptr(1024),
			Documents: &DocumentsConfigUpdate{
				MaxBodyBytes: int64Ptr(-5),
			},
		})
		if !errors.Is(err, ErrInvalidMachineSettings) {
			t.Fatalf("\nwanted:\nErrInvalidMachineSettings\ngot:\n%v", err)
		}
		after, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("\nwanted:\nconfig file read\ngot:\n%v", err)
		}
		if string(after) != string(before) {
			t.Fatalf("\nwanted:\nmarasi_config.yaml unchanged\ngot:\n%s", string(after))
		}
	})
}

func TestProxy_ApplyMachineSettings(t *testing.T) {
	t.Parallel()

	t.Run("should apply live settings atomically to all readers without races", func(t *testing.T) {
		proxy := &Proxy{Config: &Config{}}
		if got := proxy.bodyThreshold(); got != DefaultBodyThreshold {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", DefaultBodyThreshold, got)
		}

		applied := MachineSettings{
			BodyThreshold:           1234,
			WebSocketMaxMessageSize: 2345,
			StreamMaxMessageSize:    3456,
			Documents: DocumentsConfig{
				MaxBodyBytes:        4567,
				MaxAttachmentBytes:  5678,
				ExtensionQuotaBytes: 6789,
				ExtensionMaxCount:   78,
				ClientQuotaBytes:    9012,
			},
		}
		proxy.ApplyMachineSettings(applied)

		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 100 {
					if i%2 == 0 {
						proxy.ApplyMachineSettings(applied)
					}
					_ = proxy.bodyThreshold()
					_ = proxy.webSocketMaxMessageSize()
					_ = proxy.streamMaxMessageSize()
					_ = proxy.DocumentLimits()
				}
			}()
		}
		wg.Wait()

		if got := proxy.bodyThreshold(); got != 1234 {
			t.Fatalf("\nwanted:\n1234\ngot:\n%d", got)
		}
		if got := proxy.webSocketMaxMessageSize(); got != 2345 {
			t.Fatalf("\nwanted:\n2345\ngot:\n%d", got)
		}
		if got := proxy.streamMaxMessageSize(); got != 3456 {
			t.Fatalf("\nwanted:\n3456\ngot:\n%d", got)
		}
		wantDocs := applied.Documents.Effective()
		if got := proxy.DocumentLimits(); got != wantDocs {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", wantDocs, got)
		}
	})
}
