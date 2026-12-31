package localstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/spf13/viper"
	"github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/update"
)

const (
	legacyYAMLFilename        = "marasi_config.yaml"
	legacyUpdateCacheFilename = "update_check.json"
	legacyRecordedNightlies   = 16
)

type legacyYAMLConfig struct {
	ChromeDirs              []chrome.PathConfig `mapstructure:"chrome_dirs"`
	ChromeProfiles          []string            `mapstructure:"chrome_profiles"`
	WebSocketMaxMessageSize int64               `mapstructure:"websocket_max_message_size"`
	StreamMaxMessageSize    int64               `mapstructure:"stream_max_message_size"`
	BodyThreshold           int64               `mapstructure:"body_threshold"`
	Documents               struct {
		MaxBodyBytes        int64 `mapstructure:"max_body_bytes"`
		MaxAttachmentBytes  int64 `mapstructure:"max_attachment_bytes"`
		ExtensionQuotaBytes int64 `mapstructure:"rig_quota_bytes"`
		ExtensionMaxCount   int64 `mapstructure:"rig_max_count"`
		ClientQuotaBytes    int64 `mapstructure:"client_quota_bytes"`
	} `mapstructure:"documents"`
	Updates struct {
		Channel   update.Channel `mapstructure:"channel"`
		AutoCheck *bool          `mapstructure:"auto_check"`
	} `mapstructure:"updates"`
	UpstreamProxies []struct {
		Name string `mapstructure:"name"`
		URL  string `mapstructure:"url"`
		CA   string `mapstructure:"ca"`
	} `mapstructure:"upstream_proxies"`
	GlobalScopeRules []struct {
		ID      string             `mapstructure:"id"`
		Action  domain.ScopeAction `mapstructure:"action"`
		Scheme  string             `mapstructure:"scheme"`
		Host    string             `mapstructure:"host"`
		Port    string             `mapstructure:"port"`
		Path    string             `mapstructure:"path"`
		Enabled bool               `mapstructure:"enabled"`
		Note    string             `mapstructure:"note"`
	} `mapstructure:"global_scope_rules"`
	GivenBuiltinScopeRules []string `mapstructure:"given_builtin_scope_rules"`
}

type legacyUpdateCache struct {
	Checks    map[update.Channel]UpdateCheckRecord `json:"checks"`
	Nightlies []RecordedNightly                    `json:"nightlies,omitempty"`
}

// importLegacyMachineConfig runs once per config directory (serialized by
// marasi.db.lock during Open) to import marasi_config.yaml and
// update_check.json into marasi.db. Imported marasi_config.yaml is preserved as
// a 0600 backup (marasi_config.yaml.bak); imported update_check.json is removed.
func importLegacyMachineConfig(ctx context.Context, configDir string, writer *sqlx.DB) error {
	if err := importLegacyYAML(ctx, configDir, writer); err != nil {
		return err
	}
	return importLegacyUpdateCache(ctx, configDir, writer)
}

func legacyImportRecorded(ctx context.Context, q sqlx.QueryerContext, source string) (bool, error) {
	var count int
	if err := sqlx.GetContext(ctx, q, &count, `SELECT COUNT(*) FROM machine_config_imports WHERE source = ?`, source); err != nil {
		return false, fmt.Errorf("checking legacy import %s: %w", source, err)
	}
	return count > 0, nil
}

func importLegacyYAML(ctx context.Context, configDir string, writer *sqlx.DB) error {
	done, err := legacyImportRecorded(ctx, writer, legacyYAMLFilename)
	if err != nil || done {
		return err
	}

	yamlPath := filepath.Join(configDir, legacyYAMLFilename)
	data, err := os.ReadFile(yamlPath)
	if errors.Is(err, os.ErrNotExist) {
		return recordLegacyImportStatus(ctx, writer, legacyYAMLFilename, "absent")
	}
	if err != nil {
		return fmt.Errorf("reading legacy %s: %w", legacyYAMLFilename, err)
	}

	parsed, err := parseLegacyYAML(data)
	if err != nil {
		return err
	}

	now := formatTimestamp(time.Now().UTC())
	tx, err := writer.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning legacy config import transaction: %w", err)
	}
	if err := applyLegacyYAMLImportTx(ctx, tx, parsed, now); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing legacy config import: %w", err)
	}

	// Tighten permissions before keeping the backup so credentials in a
	// hand-edited file cannot remain readable by other local users.
	if err := os.Chmod(yamlPath, localDBFileMode); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restricting legacy %s permissions: %w", legacyYAMLFilename, err)
	}
	backupPath := legacyBackupPath(configDir, legacyYAMLFilename)
	if err := os.Rename(yamlPath, backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("backing up legacy %s: %w", legacyYAMLFilename, err)
	}
	return nil
}

func parseLegacyYAML(data []byte) (legacyYAMLConfig, error) {
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(data)); err != nil {
		return legacyYAMLConfig{}, fmt.Errorf("reading configuration: %w", err)
	}
	var cfg legacyYAMLConfig
	if err := v.Unmarshal(&cfg); err != nil {
		return legacyYAMLConfig{}, fmt.Errorf("unmarshalling config to struct: %w", err)
	}
	settings := MachineSettingsRecord{
		BodyThreshold:               cfg.BodyThreshold,
		WebSocketMaxMessageSize:     cfg.WebSocketMaxMessageSize,
		StreamMaxMessageSize:        cfg.StreamMaxMessageSize,
		DocumentsMaxBodyBytes:       cfg.Documents.MaxBodyBytes,
		DocumentsMaxAttachmentBytes: cfg.Documents.MaxAttachmentBytes,
		DocumentsRigQuotaBytes:      cfg.Documents.ExtensionQuotaBytes,
		DocumentsRigMaxCount:        cfg.Documents.ExtensionMaxCount,
		DocumentsClientQuotaBytes:   cfg.Documents.ClientQuotaBytes,
	}
	if err := settings.Validate(); err != nil {
		return legacyYAMLConfig{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if cfg.Updates.Channel != "" {
		if _, err := update.ParseChannel(string(cfg.Updates.Channel)); err != nil {
			return legacyYAMLConfig{}, fmt.Errorf("invalid configuration: updates.channel is %q: use release or nightly", cfg.Updates.Channel)
		}
	}
	return cfg, nil
}

func applyLegacyYAMLImportTx(ctx context.Context, tx *sqlx.Tx, cfg legacyYAMLConfig, now string) error {
	done, err := legacyImportRecorded(ctx, tx, legacyYAMLFilename)
	if err != nil || done {
		return err
	}
	autoCheck := 1
	if cfg.Updates.AutoCheck != nil && !*cfg.Updates.AutoCheck {
		autoCheck = 0
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE machine_settings
		SET body_threshold = ?,
		    websocket_max_message_size = ?,
		    stream_max_message_size = ?,
		    documents_max_body_bytes = ?,
		    documents_max_attachment_bytes = ?,
		    documents_rig_quota_bytes = ?,
		    documents_rig_max_count = ?,
		    documents_client_quota_bytes = ?,
		    updates_channel = ?,
		    updates_auto_check = ?,
		    updated_at = ?
		WHERE id = 1
	`,
		cfg.BodyThreshold,
		cfg.WebSocketMaxMessageSize,
		cfg.StreamMaxMessageSize,
		cfg.Documents.MaxBodyBytes,
		cfg.Documents.MaxAttachmentBytes,
		cfg.Documents.ExtensionQuotaBytes,
		cfg.Documents.ExtensionMaxCount,
		cfg.Documents.ClientQuotaBytes,
		string(cfg.Updates.Channel),
		autoCheck,
		now,
	); err != nil {
		return fmt.Errorf("importing machine settings: %w", err)
	}

	for _, entry := range cfg.ChromeDirs {
		if entry.OS == "" && entry.Path == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chrome_paths (os, path) VALUES (?, ?)`, entry.OS, entry.Path); err != nil {
			return fmt.Errorf("importing chrome path: %w", err)
		}
	}

	for _, profile := range cfg.ChromeProfiles {
		if profile == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chrome_profiles (name) VALUES (?)`, profile); err != nil {
			return fmt.Errorf("importing chrome profile: %w", err)
		}
	}

	for _, entry := range cfg.UpstreamProxies {
		if entry.Name == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO upstream_proxies (name, url, ca) VALUES (?, ?, ?)`, entry.Name, entry.URL, entry.CA); err != nil {
			return fmt.Errorf("importing upstream proxy %s: %w", entry.Name, err)
		}
	}

	for _, rule := range cfg.GlobalScopeRules {
		if rule.ID == "" {
			continue
		}
		enabled := 0
		if rule.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO global_scope_rules (id, action, scheme, host, port, path, enabled, note)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, rule.ID, string(rule.Action), rule.Scheme, rule.Host, rule.Port, rule.Path, enabled, rule.Note); err != nil {
			return fmt.Errorf("importing global scope rule %s: %w", rule.ID, err)
		}
	}

	for _, id := range cfg.GivenBuiltinScopeRules {
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO given_builtin_scope_rules (id) VALUES (?)`, id); err != nil {
			return fmt.Errorf("importing given built-in scope rule %s: %w", id, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO machine_config_imports (source, status, imported_at)
		VALUES (?, 'imported', ?)
	`, legacyYAMLFilename, now); err != nil {
		return fmt.Errorf("recording legacy yaml import: %w", err)
	}
	return nil
}

func importLegacyUpdateCache(ctx context.Context, configDir string, writer *sqlx.DB) error {
	done, err := legacyImportRecorded(ctx, writer, legacyUpdateCacheFilename)
	if err != nil || done {
		return err
	}

	cachePath := filepath.Join(configDir, legacyUpdateCacheFilename)
	data, err := os.ReadFile(cachePath)
	if errors.Is(err, os.ErrNotExist) {
		return recordLegacyImportStatus(ctx, writer, legacyUpdateCacheFilename, "absent")
	}
	if err != nil {
		return fmt.Errorf("reading legacy %s: %w", legacyUpdateCacheFilename, err)
	}

	var legacy legacyUpdateCache
	// A corrupt legacy cache is treated as empty, matching the previous JSON reader.
	_ = json.Unmarshal(data, &legacy)

	now := formatTimestamp(time.Now().UTC())
	tx, err := writer.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning legacy update cache import transaction: %w", err)
	}
	if err := applyLegacyUpdateCacheTx(ctx, tx, legacy, now); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing legacy update cache import: %w", err)
	}

	if err := os.Remove(cachePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing legacy %s: %w", legacyUpdateCacheFilename, err)
	}
	return nil
}

func applyLegacyUpdateCacheTx(ctx context.Context, tx *sqlx.Tx, legacy legacyUpdateCache, now string) error {
	done, err := legacyImportRecorded(ctx, tx, legacyUpdateCacheFilename)
	if err != nil || done {
		return err
	}
	for _, channel := range []update.Channel{update.Release, update.Nightly} {
		check, ok := legacy.Checks[channel]
		if !ok || check.At.IsZero() {
			continue
		}
		var latestJSON string
		if check.Latest != nil {
			encoded, err := json.Marshal(check.Latest)
			if err != nil {
				return fmt.Errorf("encoding legacy update candidate: %w", err)
			}
			latestJSON = string(encoded)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO update_checks (channel, checked_at, latest_json, error_text)
			VALUES (?, ?, ?, ?)
		`, string(channel), formatTimestamp(check.At), latestJSON, check.Error); err != nil {
			return fmt.Errorf("importing legacy update check for %s: %w", channel, err)
		}
	}

	nightlies := legacy.Nightlies
	if len(nightlies) > legacyRecordedNightlies {
		nightlies = nightlies[len(nightlies)-legacyRecordedNightlies:]
	}
	if err := replaceUpdateNightliesTx(ctx, tx, nightlies); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO machine_config_imports (source, status, imported_at)
		VALUES (?, 'imported', ?)
	`, legacyUpdateCacheFilename, now); err != nil {
		return fmt.Errorf("recording legacy update cache import: %w", err)
	}
	return nil
}

func recordLegacyImportStatus(ctx context.Context, writer *sqlx.DB, source, status string) error {
	now := formatTimestamp(time.Now().UTC())
	tx, err := writer.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning legacy import record transaction: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO machine_config_imports (source, status, imported_at)
		VALUES (?, ?, ?)
	`, source, status, now); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("recording legacy import %s: %w", source, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing legacy import %s: %w", source, err)
	}
	return nil
}

func legacyBackupPath(configDir, filename string) string {
	base := filepath.Join(configDir, filename+".bak")
	if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {
		return base
	}
	return fmt.Sprintf("%s.%s", base, time.Now().UTC().Format("20060102T150405Z"))
}
