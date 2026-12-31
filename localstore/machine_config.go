package localstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/update"
)

var (
	// ErrAlreadyExists means a machine-config record with the same identity already exists.
	ErrAlreadyExists = errors.New("already exists")
	// ErrInvalidMachineSettings means one or more machine settings values cannot be used.
	ErrInvalidMachineSettings = errors.New("invalid machine settings")
)

// MachineSettingsRecord holds the persisted machine-level size limits and
// document quotas stored in marasi.db. Zero means default (or unlimited for
// DocumentsClientQuotaBytes).
type MachineSettingsRecord struct {
	BodyThreshold               int64
	WebSocketMaxMessageSize     int64
	StreamMaxMessageSize        int64
	DocumentsMaxBodyBytes       int64
	DocumentsMaxAttachmentBytes int64
	DocumentsRigQuotaBytes      int64
	DocumentsRigMaxCount        int64
	DocumentsClientQuotaBytes   int64
}

// Validate rejects negative machine settings values in deterministic field order.
func (r MachineSettingsRecord) Validate() error {
	if r.WebSocketMaxMessageSize < 0 {
		return fmt.Errorf("%w: websocket_max_message_size is %d: use 0 for the 64 MiB default or a positive number of bytes", ErrInvalidMachineSettings, r.WebSocketMaxMessageSize)
	}
	if r.StreamMaxMessageSize < 0 {
		return fmt.Errorf("%w: stream_max_message_size is %d: use 0 for the 64 MiB default or a positive number of bytes", ErrInvalidMachineSettings, r.StreamMaxMessageSize)
	}
	if r.BodyThreshold < 0 {
		return fmt.Errorf("%w: body_threshold is %d: use 0 for the 64 MiB default or a positive number of bytes", ErrInvalidMachineSettings, r.BodyThreshold)
	}
	if r.DocumentsMaxBodyBytes < 0 {
		return fmt.Errorf("%w: documents.max_body_bytes is %d: use 0 for the 5 MiB default or a positive number of bytes", ErrInvalidMachineSettings, r.DocumentsMaxBodyBytes)
	}
	if r.DocumentsMaxAttachmentBytes < 0 {
		return fmt.Errorf("%w: documents.max_attachment_bytes is %d: use 0 for the 20 MiB default or a positive number of bytes", ErrInvalidMachineSettings, r.DocumentsMaxAttachmentBytes)
	}
	if r.DocumentsRigQuotaBytes < 0 {
		return fmt.Errorf("%w: documents.rig_quota_bytes is %d: use 0 for the 50 MiB default or a positive number of bytes", ErrInvalidMachineSettings, r.DocumentsRigQuotaBytes)
	}
	if r.DocumentsRigMaxCount < 0 {
		return fmt.Errorf("%w: documents.rig_max_count is %d: use 0 for the 1000 default or a positive count", ErrInvalidMachineSettings, r.DocumentsRigMaxCount)
	}
	if r.DocumentsClientQuotaBytes < 0 {
		return fmt.Errorf("%w: documents.client_quota_bytes is %d: use 0 for unlimited or a positive number of bytes", ErrInvalidMachineSettings, r.DocumentsClientQuotaBytes)
	}
	return nil
}

// MachineSettingsUpdateRecord updates one or more machine settings fields.
// Nil fields are left unchanged.
type MachineSettingsUpdateRecord struct {
	BodyThreshold               *int64
	WebSocketMaxMessageSize     *int64
	StreamMaxMessageSize        *int64
	DocumentsMaxBodyBytes       *int64
	DocumentsMaxAttachmentBytes *int64
	DocumentsRigQuotaBytes      *int64
	DocumentsRigMaxCount        *int64
	DocumentsClientQuotaBytes   *int64
}

// UpdateSettingsRecord holds the persisted update channel and auto-check switch.
type UpdateSettingsRecord struct {
	Channel   update.Channel
	AutoCheck bool
}

// UpstreamProxyRecord holds one configured upstream proxy entry in marasi.db.
type UpstreamProxyRecord struct {
	Name string
	URL  string
	CA   string
}

// GlobalScopeRuleRecord holds one global scope rule in marasi.db.
type GlobalScopeRuleRecord struct {
	ID      string
	Action  domain.ScopeAction
	Scheme  string
	Host    string
	Port    string
	Path    string
	Enabled bool
	Note    string
}

// UpdateCheckRecord holds the cached result of the last check of one channel.
type UpdateCheckRecord struct {
	At     time.Time         `json:"at"`
	Latest *update.Candidate `json:"latest,omitempty"`
	Error  string            `json:"error,omitempty"`
}

// RecordedNightly records the publish time of one nightly build seen by a check.
type RecordedNightly struct {
	Commit    string    `json:"commit"`
	Published time.Time `json:"published"`
}

// UpdateCacheRecord holds the shared update check cache persisted in marasi.db.
type UpdateCacheRecord struct {
	Checks    map[update.Channel]UpdateCheckRecord
	Nightlies []RecordedNightly
}

// MachineConfigSnapshot holds a full read of machine configuration from marasi.db.
type MachineConfigSnapshot struct {
	ChromePaths            []chrome.PathConfig
	ChromeProfiles         []string
	Settings               MachineSettingsRecord
	Updates                UpdateSettingsRecord
	UpstreamProxies        []UpstreamProxyRecord
	GlobalScopeRules       []GlobalScopeRuleRecord
	GivenBuiltinScopeRules []string
}

type machineSettingsRow struct {
	BodyThreshold               int64  `db:"body_threshold"`
	WebSocketMaxMessageSize     int64  `db:"websocket_max_message_size"`
	StreamMaxMessageSize        int64  `db:"stream_max_message_size"`
	DocumentsMaxBodyBytes       int64  `db:"documents_max_body_bytes"`
	DocumentsMaxAttachmentBytes int64  `db:"documents_max_attachment_bytes"`
	DocumentsRigQuotaBytes      int64  `db:"documents_rig_quota_bytes"`
	DocumentsRigMaxCount        int64  `db:"documents_rig_max_count"`
	DocumentsClientQuotaBytes   int64  `db:"documents_client_quota_bytes"`
	UpdatesChannel              string `db:"updates_channel"`
	UpdatesAutoCheck            int    `db:"updates_auto_check"`
}

type chromePathRow struct {
	OS   string `db:"os"`
	Path string `db:"path"`
}

type upstreamProxyRow struct {
	Name string `db:"name"`
	URL  string `db:"url"`
	CA   string `db:"ca"`
}

type globalScopeRuleRow struct {
	ID      string `db:"id"`
	Action  string `db:"action"`
	Scheme  string `db:"scheme"`
	Host    string `db:"host"`
	Port    string `db:"port"`
	Path    string `db:"path"`
	Enabled int    `db:"enabled"`
	Note    string `db:"note"`
}

type updateCheckRow struct {
	Channel    string `db:"channel"`
	CheckedAt  string `db:"checked_at"`
	LatestJSON string `db:"latest_json"`
	ErrorText  string `db:"error_text"`
}

type updateNightlyRow struct {
	CommitHash  string `db:"commit_hash"`
	PublishedAt string `db:"published_at"`
}

// ReadMachineConfig reads every machine configuration section from marasi.db
// in one consistent read transaction.
func (s *Store) ReadMachineConfig(ctx context.Context) (MachineConfigSnapshot, error) {
	tx, err := s.reader.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MachineConfigSnapshot{}, fmt.Errorf("beginning machine configuration read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row, err := readMachineSettingsRow(ctx, tx)
	if err != nil {
		return MachineConfigSnapshot{}, err
	}
	paths, err := listChromePathsQuery(ctx, tx)
	if err != nil {
		return MachineConfigSnapshot{}, err
	}
	profiles, err := listChromeProfilesQuery(ctx, tx)
	if err != nil {
		return MachineConfigSnapshot{}, err
	}
	proxies, err := listUpstreamProxiesQuery(ctx, tx)
	if err != nil {
		return MachineConfigSnapshot{}, err
	}
	rules, err := listGlobalScopeRulesQuery(ctx, tx)
	if err != nil {
		return MachineConfigSnapshot{}, err
	}
	given, err := listGivenBuiltinScopeRulesQuery(ctx, tx)
	if err != nil {
		return MachineConfigSnapshot{}, err
	}
	return MachineConfigSnapshot{
		ChromePaths:    paths,
		ChromeProfiles: profiles,
		Settings: MachineSettingsRecord{
			BodyThreshold:               row.BodyThreshold,
			WebSocketMaxMessageSize:     row.WebSocketMaxMessageSize,
			StreamMaxMessageSize:        row.StreamMaxMessageSize,
			DocumentsMaxBodyBytes:       row.DocumentsMaxBodyBytes,
			DocumentsMaxAttachmentBytes: row.DocumentsMaxAttachmentBytes,
			DocumentsRigQuotaBytes:      row.DocumentsRigQuotaBytes,
			DocumentsRigMaxCount:        row.DocumentsRigMaxCount,
			DocumentsClientQuotaBytes:   row.DocumentsClientQuotaBytes,
		},
		Updates: UpdateSettingsRecord{
			Channel:   update.Channel(row.UpdatesChannel),
			AutoCheck: row.UpdatesAutoCheck != 0,
		},
		UpstreamProxies:        proxies,
		GlobalScopeRules:       rules,
		GivenBuiltinScopeRules: given,
	}, nil
}

// GetMachineSettings returns the configured machine-level size limits and
// document quotas from marasi.db.
func (s *Store) GetMachineSettings(ctx context.Context) (MachineSettingsRecord, error) {
	row, err := readMachineSettingsRow(ctx, s.reader)
	if err != nil {
		return MachineSettingsRecord{}, err
	}
	return MachineSettingsRecord{
		BodyThreshold:               row.BodyThreshold,
		WebSocketMaxMessageSize:     row.WebSocketMaxMessageSize,
		StreamMaxMessageSize:        row.StreamMaxMessageSize,
		DocumentsMaxBodyBytes:       row.DocumentsMaxBodyBytes,
		DocumentsMaxAttachmentBytes: row.DocumentsMaxAttachmentBytes,
		DocumentsRigQuotaBytes:      row.DocumentsRigQuotaBytes,
		DocumentsRigMaxCount:        row.DocumentsRigMaxCount,
		DocumentsClientQuotaBytes:   row.DocumentsClientQuotaBytes,
	}, nil
}

// UpdateMachineSettings validates and atomically updates the fields set in
// update, returning the resulting configured settings.
func (s *Store) UpdateMachineSettings(ctx context.Context, update MachineSettingsUpdateRecord) (MachineSettingsRecord, error) {
	var updated MachineSettingsRecord
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		row, err := readMachineSettingsRow(ctx, tx)
		if err != nil {
			return err
		}
		next := MachineSettingsRecord{
			BodyThreshold:               row.BodyThreshold,
			WebSocketMaxMessageSize:     row.WebSocketMaxMessageSize,
			StreamMaxMessageSize:        row.StreamMaxMessageSize,
			DocumentsMaxBodyBytes:       row.DocumentsMaxBodyBytes,
			DocumentsMaxAttachmentBytes: row.DocumentsMaxAttachmentBytes,
			DocumentsRigQuotaBytes:      row.DocumentsRigQuotaBytes,
			DocumentsRigMaxCount:        row.DocumentsRigMaxCount,
			DocumentsClientQuotaBytes:   row.DocumentsClientQuotaBytes,
		}
		changed := false
		if update.BodyThreshold != nil {
			next.BodyThreshold = *update.BodyThreshold
			changed = true
		}
		if update.WebSocketMaxMessageSize != nil {
			next.WebSocketMaxMessageSize = *update.WebSocketMaxMessageSize
			changed = true
		}
		if update.StreamMaxMessageSize != nil {
			next.StreamMaxMessageSize = *update.StreamMaxMessageSize
			changed = true
		}
		if update.DocumentsMaxBodyBytes != nil {
			next.DocumentsMaxBodyBytes = *update.DocumentsMaxBodyBytes
			changed = true
		}
		if update.DocumentsMaxAttachmentBytes != nil {
			next.DocumentsMaxAttachmentBytes = *update.DocumentsMaxAttachmentBytes
			changed = true
		}
		if update.DocumentsRigQuotaBytes != nil {
			next.DocumentsRigQuotaBytes = *update.DocumentsRigQuotaBytes
			changed = true
		}
		if update.DocumentsRigMaxCount != nil {
			next.DocumentsRigMaxCount = *update.DocumentsRigMaxCount
			changed = true
		}
		if update.DocumentsClientQuotaBytes != nil {
			next.DocumentsClientQuotaBytes = *update.DocumentsClientQuotaBytes
			changed = true
		}
		if err := next.Validate(); err != nil {
			return err
		}
		if !changed {
			updated = next
			return nil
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
			    updated_at = ?
			WHERE id = 1
		`,
			next.BodyThreshold,
			next.WebSocketMaxMessageSize,
			next.StreamMaxMessageSize,
			next.DocumentsMaxBodyBytes,
			next.DocumentsMaxAttachmentBytes,
			next.DocumentsRigQuotaBytes,
			next.DocumentsRigMaxCount,
			next.DocumentsClientQuotaBytes,
			formatTimestamp(time.Now().UTC()),
		); err != nil {
			return fmt.Errorf("updating machine settings: %w", err)
		}
		updated = next
		return nil
	})
	return updated, err
}

// ListChromePaths returns configured Chrome executable paths in insertion order.
func (s *Store) ListChromePaths(ctx context.Context) ([]chrome.PathConfig, error) {
	return listChromePathsQuery(ctx, s.reader)
}

// AddChromePath appends path if not already present and returns the full list.
func (s *Store) AddChromePath(ctx context.Context, path chrome.PathConfig) ([]chrome.PathConfig, error) {
	var paths []chrome.PathConfig
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var exists int
		if err := tx.GetContext(ctx, &exists, `SELECT COUNT(*) FROM chrome_paths WHERE os = ? AND path = ?`, path.OS, path.Path); err != nil {
			return fmt.Errorf("checking chrome path: %w", err)
		}
		if exists > 0 {
			return ErrAlreadyExists
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chrome_paths (os, path) VALUES (?, ?)`, path.OS, path.Path); err != nil {
			return fmt.Errorf("inserting chrome path: %w", err)
		}
		var err error
		paths, err = listChromePathsQuery(ctx, tx)
		return err
	})
	return paths, err
}

// DeleteChromePath removes path and returns the remaining paths.
func (s *Store) DeleteChromePath(ctx context.Context, path chrome.PathConfig) ([]chrome.PathConfig, error) {
	var paths []chrome.PathConfig
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM chrome_paths WHERE os = ? AND path = ?`, path.OS, path.Path)
		if err != nil {
			return fmt.Errorf("deleting chrome path: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading deleted chrome path count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		paths, err = listChromePathsQuery(ctx, tx)
		return err
	})
	return paths, err
}

// ListChromeProfiles returns configured Chrome profile names in insertion order.
func (s *Store) ListChromeProfiles(ctx context.Context) ([]string, error) {
	return listChromeProfilesQuery(ctx, s.reader)
}

// AddChromeProfile appends name if not already present and returns the full list.
func (s *Store) AddChromeProfile(ctx context.Context, name string) ([]string, error) {
	var profiles []string
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var exists int
		if err := tx.GetContext(ctx, &exists, `SELECT COUNT(*) FROM chrome_profiles WHERE name = ?`, name); err != nil {
			return fmt.Errorf("checking chrome profile: %w", err)
		}
		if exists > 0 {
			return ErrAlreadyExists
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chrome_profiles (name) VALUES (?)`, name); err != nil {
			return fmt.Errorf("inserting chrome profile: %w", err)
		}
		var err error
		profiles, err = listChromeProfilesQuery(ctx, tx)
		return err
	})
	return profiles, err
}

// DeleteChromeProfile removes name and returns the remaining profiles.
func (s *Store) DeleteChromeProfile(ctx context.Context, name string) ([]string, error) {
	var profiles []string
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM chrome_profiles WHERE name = ?`, name)
		if err != nil {
			return fmt.Errorf("deleting chrome profile: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading deleted chrome profile count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		profiles, err = listChromeProfilesQuery(ctx, tx)
		return err
	})
	return profiles, err
}

// ListUpstreamProxies returns configured upstream proxies in insertion order.
func (s *Store) ListUpstreamProxies(ctx context.Context) ([]UpstreamProxyRecord, error) {
	return listUpstreamProxiesQuery(ctx, s.reader)
}

// GetUpstreamProxy returns the named upstream proxy or ErrNotFound.
func (s *Store) GetUpstreamProxy(ctx context.Context, name string) (UpstreamProxyRecord, error) {
	var row upstreamProxyRow
	err := s.reader.GetContext(ctx, &row, `SELECT name, url, ca FROM upstream_proxies WHERE name = ?`, name)
	if errors.Is(err, sql.ErrNoRows) {
		return UpstreamProxyRecord{}, ErrNotFound
	}
	if err != nil {
		return UpstreamProxyRecord{}, fmt.Errorf("reading upstream proxy %s: %w", name, err)
	}
	return UpstreamProxyRecord(row), nil
}

// AddUpstreamProxy inserts entry and returns the full ordered list.
func (s *Store) AddUpstreamProxy(ctx context.Context, entry UpstreamProxyRecord) ([]UpstreamProxyRecord, error) {
	var entries []UpstreamProxyRecord
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var exists int
		if err := tx.GetContext(ctx, &exists, `SELECT COUNT(*) FROM upstream_proxies WHERE name = ?`, entry.Name); err != nil {
			return fmt.Errorf("checking upstream proxy %s: %w", entry.Name, err)
		}
		if exists > 0 {
			return ErrAlreadyExists
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upstream_proxies (name, url, ca) VALUES (?, ?, ?)`, entry.Name, entry.URL, entry.CA); err != nil {
			return fmt.Errorf("inserting upstream proxy %s: %w", entry.Name, err)
		}
		var err error
		entries, err = listUpstreamProxiesQuery(ctx, tx)
		return err
	})
	return entries, err
}

// UpdateUpstreamProxy reads the named entry inside a write transaction, passes
// it to mutate, saves the returned entry, and returns the full ordered list.
func (s *Store) UpdateUpstreamProxy(ctx context.Context, name string, mutate func(UpstreamProxyRecord) (UpstreamProxyRecord, error)) ([]UpstreamProxyRecord, error) {
	var entries []UpstreamProxyRecord
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		var row upstreamProxyRow
		err := tx.GetContext(ctx, &row, `SELECT name, url, ca FROM upstream_proxies WHERE name = ?`, name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("reading upstream proxy %s: %w", name, err)
		}
		next, err := mutate(UpstreamProxyRecord(row))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE upstream_proxies SET url = ?, ca = ? WHERE name = ?`, next.URL, next.CA, name); err != nil {
			return fmt.Errorf("updating upstream proxy %s: %w", name, err)
		}
		entries, err = listUpstreamProxiesQuery(ctx, tx)
		return err
	})
	return entries, err
}

// DeleteUpstreamProxy removes the named entry and returns the remaining list.
func (s *Store) DeleteUpstreamProxy(ctx context.Context, name string) ([]UpstreamProxyRecord, error) {
	var entries []UpstreamProxyRecord
	err := s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM upstream_proxies WHERE name = ?`, name)
		if err != nil {
			return fmt.Errorf("deleting upstream proxy %s: %w", name, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading deleted upstream proxy count: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		entries, err = listUpstreamProxiesQuery(ctx, tx)
		return err
	})
	return entries, err
}

// ListGlobalScopeRules returns the machine's global scope rules in config order.
func (s *Store) ListGlobalScopeRules(ctx context.Context) ([]GlobalScopeRuleRecord, error) {
	return listGlobalScopeRulesQuery(ctx, s.reader)
}

// MutateGlobalScopeRules runs fn inside an immediate write transaction with the
// current global scope rules and given built-in rule IDs. When fn returns
// write=true and err=nil, both tables are replaced atomically before commit.
// Returning an error rolls back and releases the write lock without writing.
func (s *Store) MutateGlobalScopeRules(
	ctx context.Context,
	fn func(rules []GlobalScopeRuleRecord, given []string) (nextRules []GlobalScopeRuleRecord, nextGiven []string, write bool, err error),
) error {
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		rules, err := listGlobalScopeRulesQuery(ctx, tx)
		if err != nil {
			return err
		}
		given, err := listGivenBuiltinScopeRulesQuery(ctx, tx)
		if err != nil {
			return err
		}
		nextRules, nextGiven, write, err := fn(rules, given)
		if err != nil || !write {
			return err
		}
		if err := replaceGlobalScopeRulesTx(ctx, tx, nextRules); err != nil {
			return err
		}
		if nextGiven != nil {
			if err := replaceGivenBuiltinScopeRulesTx(ctx, tx, nextGiven); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetUpdateSettings returns the configured update channel and auto-check switch.
func (s *Store) GetUpdateSettings(ctx context.Context) (UpdateSettingsRecord, error) {
	row, err := readMachineSettingsRow(ctx, s.reader)
	if err != nil {
		return UpdateSettingsRecord{}, err
	}
	return UpdateSettingsRecord{
		Channel:   update.Channel(row.UpdatesChannel),
		AutoCheck: row.UpdatesAutoCheck != 0,
	}, nil
}

// SetUpdateChannel persists channel as the machine's update channel.
func (s *Store) SetUpdateChannel(ctx context.Context, channel update.Channel) error {
	if _, err := update.ParseChannel(string(channel)); err != nil {
		return err
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE machine_settings SET updates_channel = ?, updated_at = ? WHERE id = 1`,
			string(channel), formatTimestamp(time.Now().UTC())); err != nil {
			return fmt.Errorf("saving update channel: %w", err)
		}
		return nil
	})
}

// SetUpdateAutoCheck persists whether automatic update checks are enabled.
func (s *Store) SetUpdateAutoCheck(ctx context.Context, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE machine_settings SET updates_auto_check = ?, updated_at = ? WHERE id = 1`,
			value, formatTimestamp(time.Now().UTC())); err != nil {
			return fmt.Errorf("saving update auto-check setting: %w", err)
		}
		return nil
	})
}

// GetUpdateCache reads the shared update check cache from marasi.db.
func (s *Store) GetUpdateCache(ctx context.Context) (UpdateCacheRecord, error) {
	cache := UpdateCacheRecord{
		Checks: map[update.Channel]UpdateCheckRecord{},
	}
	tx, err := s.reader.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return cache, fmt.Errorf("beginning update cache read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var checkRows []updateCheckRow
	if err := tx.SelectContext(ctx, &checkRows, `SELECT channel, checked_at, latest_json, error_text FROM update_checks`); err != nil {
		return cache, fmt.Errorf("reading update checks: %w", err)
	}
	for _, row := range checkRows {
		at, err := parseTimestamp(row.CheckedAt)
		if err != nil {
			continue
		}
		rec := UpdateCheckRecord{
			At:    at,
			Error: row.ErrorText,
		}
		if row.LatestJSON != "" {
			var candidate update.Candidate
			if err := json.Unmarshal([]byte(row.LatestJSON), &candidate); err == nil {
				rec.Latest = &candidate
			}
		}
		cache.Checks[update.Channel(row.Channel)] = rec
	}

	var nightlyRows []updateNightlyRow
	if err := tx.SelectContext(ctx, &nightlyRows, `SELECT commit_hash, published_at FROM update_nightlies ORDER BY position ASC`); err != nil {
		return cache, fmt.Errorf("reading recorded nightlies: %w", err)
	}
	if len(nightlyRows) > 0 {
		cache.Nightlies = make([]RecordedNightly, 0, len(nightlyRows))
		for _, row := range nightlyRows {
			published, err := parseTimestamp(row.PublishedAt)
			if err != nil {
				continue
			}
			cache.Nightlies = append(cache.Nightlies, RecordedNightly{
				Commit:    row.CommitHash,
				Published: published,
			})
		}
	}
	return cache, nil
}

// SaveUpdateCheck persists the result of checking channel and the updated
// recorded nightly publish times in one transaction.
func (s *Store) SaveUpdateCheck(ctx context.Context, channel update.Channel, check UpdateCheckRecord, nightlies []RecordedNightly) error {
	var latestJSON string
	if check.Latest != nil {
		encoded, err := json.Marshal(check.Latest)
		if err != nil {
			return fmt.Errorf("encoding update candidate: %w", err)
		}
		latestJSON = string(encoded)
	}
	return s.inTxContext(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO update_checks (channel, checked_at, latest_json, error_text)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(channel) DO UPDATE SET
				checked_at = excluded.checked_at,
				latest_json = excluded.latest_json,
				error_text = excluded.error_text
		`, string(channel), formatTimestamp(check.At), latestJSON, check.Error); err != nil {
			return fmt.Errorf("saving update check for %s: %w", channel, err)
		}
		if err := replaceUpdateNightliesTx(ctx, tx, nightlies); err != nil {
			return err
		}
		return nil
	})
}

func readMachineSettingsRow(ctx context.Context, q sqlx.QueryerContext) (machineSettingsRow, error) {
	var row machineSettingsRow
	err := sqlx.GetContext(ctx, q, &row, `
		SELECT body_threshold,
		       websocket_max_message_size,
		       stream_max_message_size,
		       documents_max_body_bytes,
		       documents_max_attachment_bytes,
		       documents_rig_quota_bytes,
		       documents_rig_max_count,
		       documents_client_quota_bytes,
		       updates_channel,
		       updates_auto_check
		FROM machine_settings
		WHERE id = 1
	`)
	if err != nil {
		return machineSettingsRow{}, fmt.Errorf("reading machine settings: %w", err)
	}
	return row, nil
}

func listChromePathsQuery(ctx context.Context, q sqlx.QueryerContext) ([]chrome.PathConfig, error) {
	var rows []chromePathRow
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT os, path FROM chrome_paths ORDER BY position ASC`); err != nil {
		return nil, fmt.Errorf("listing chrome paths: %w", err)
	}
	paths := make([]chrome.PathConfig, len(rows))
	for i, row := range rows {
		paths[i] = chrome.PathConfig{OS: row.OS, Path: row.Path}
	}
	return paths, nil
}

func listChromeProfilesQuery(ctx context.Context, q sqlx.QueryerContext) ([]string, error) {
	var profiles []string
	if err := sqlx.SelectContext(ctx, q, &profiles, `SELECT name FROM chrome_profiles ORDER BY position ASC`); err != nil {
		return nil, fmt.Errorf("listing chrome profiles: %w", err)
	}
	if profiles == nil {
		return []string{}, nil
	}
	return profiles, nil
}

func listUpstreamProxiesQuery(ctx context.Context, q sqlx.QueryerContext) ([]UpstreamProxyRecord, error) {
	var rows []upstreamProxyRow
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT name, url, ca FROM upstream_proxies ORDER BY position ASC`); err != nil {
		return nil, fmt.Errorf("listing upstream proxies: %w", err)
	}
	entries := make([]UpstreamProxyRecord, len(rows))
	for i, row := range rows {
		entries[i] = UpstreamProxyRecord(row)
	}
	return entries, nil
}

func listGlobalScopeRulesQuery(ctx context.Context, q sqlx.QueryerContext) ([]GlobalScopeRuleRecord, error) {
	var rows []globalScopeRuleRow
	if err := sqlx.SelectContext(ctx, q, &rows, `
		SELECT id, action, scheme, host, port, path, enabled, note
		FROM global_scope_rules
		ORDER BY position ASC
	`); err != nil {
		return nil, fmt.Errorf("listing global scope rules: %w", err)
	}
	rules := make([]GlobalScopeRuleRecord, len(rows))
	for i, row := range rows {
		rules[i] = GlobalScopeRuleRecord{
			ID:      row.ID,
			Action:  domain.ScopeAction(row.Action),
			Scheme:  row.Scheme,
			Host:    row.Host,
			Port:    row.Port,
			Path:    row.Path,
			Enabled: row.Enabled != 0,
			Note:    row.Note,
		}
	}
	return rules, nil
}

func listGivenBuiltinScopeRulesQuery(ctx context.Context, q sqlx.QueryerContext) ([]string, error) {
	var given []string
	if err := sqlx.SelectContext(ctx, q, &given, `SELECT id FROM given_builtin_scope_rules ORDER BY position ASC`); err != nil {
		return nil, fmt.Errorf("listing given built-in scope rules: %w", err)
	}
	if given == nil {
		return []string{}, nil
	}
	return given, nil
}

func replaceGlobalScopeRulesTx(ctx context.Context, tx *sqlx.Tx, rules []GlobalScopeRuleRecord) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM global_scope_rules`); err != nil {
		return fmt.Errorf("clearing global scope rules: %w", err)
	}
	for _, rule := range rules {
		enabled := 0
		if rule.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO global_scope_rules (id, action, scheme, host, port, path, enabled, note)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, rule.ID, string(rule.Action), rule.Scheme, rule.Host, rule.Port, rule.Path, enabled, rule.Note); err != nil {
			return fmt.Errorf("saving global scope rule %s: %w", rule.ID, err)
		}
	}
	return nil
}

func replaceGivenBuiltinScopeRulesTx(ctx context.Context, tx *sqlx.Tx, given []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM given_builtin_scope_rules`); err != nil {
		return fmt.Errorf("clearing given built-in scope rules: %w", err)
	}
	seen := make([]string, 0, len(given))
	for _, id := range given {
		if id == "" || slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
		if _, err := tx.ExecContext(ctx, `INSERT INTO given_builtin_scope_rules (id) VALUES (?)`, id); err != nil {
			return fmt.Errorf("saving given built-in scope rule %s: %w", id, err)
		}
	}
	return nil
}

func replaceUpdateNightliesTx(ctx context.Context, tx *sqlx.Tx, nightlies []RecordedNightly) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM update_nightlies`); err != nil {
		return fmt.Errorf("clearing recorded nightlies: %w", err)
	}
	for _, nightly := range nightlies {
		if nightly.Commit == "" || nightly.Published.IsZero() {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO update_nightlies (commit_hash, published_at)
			VALUES (?, ?)
		`, nightly.Commit, formatTimestamp(nightly.Published)); err != nil {
			return fmt.Errorf("saving recorded nightly %s: %w", nightly.Commit, err)
		}
	}
	return nil
}
