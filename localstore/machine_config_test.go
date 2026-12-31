package localstore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/update"
	"github.com/tfkr-ae/marasi/localstore"
	_ "modernc.org/sqlite"
)

func TestLegacyMachineConfigMigration(t *testing.T) {
	t.Parallel()

	t.Run("should import every section of marasi_config.yaml and update_check.json once and back up the yaml with 0600 permissions", func(t *testing.T) {
		ctx := context.Background()
		configDir := t.TempDir()

		legacyYAML := strings.Join([]string{
			"chrome_dirs:",
			"  - os: darwin",
			"    path: /Applications/Chromium.app/Contents/MacOS/Chromium",
			"  - os: linux",
			"    path: /usr/bin/chromium",
			"chrome_profiles:",
			"  - pentest",
			"  - \".\"",
			"  - client-a",
			"body_threshold: 1048576",
			"websocket_max_message_size: 2097152",
			"stream_max_message_size: 3145728",
			"documents:",
			"  max_body_bytes: 4096",
			"  max_attachment_bytes: 8192",
			"  rig_quota_bytes: 16384",
			"  rig_max_count: 42",
			"  client_quota_bytes: 32768",
			"updates:",
			"  channel: nightly",
			"  auto_check: false",
			"upstream_proxies:",
			"  - name: corp",
			"    url: http://alice:s3cret@127.0.0.1:8080",
			"    ca: |-",
			"      -----BEGIN CERTIFICATE-----",
			"      MIIB",
			"      -----END CERTIFICATE-----",
			"  - name: socks",
			"    url: socks5://127.0.0.1:1080",
			"global_scope_rules:",
			"  - id: 11111111-1111-1111-1111-111111111111",
			"    action: exclude",
			"    host: '.*\\.noise\\.test'",
			"    enabled: true",
			"    note: drop noise",
			"  - id: 22222222-2222-2222-2222-222222222222",
			"    action: include",
			"    scheme: https",
			"    host: 'app\\.example\\.test'",
			"    port: '8443'",
			"    path: '/api/.*'",
			"    enabled: false",
			"    note: target api",
			"given_builtin_scope_rules:",
			"  - 6e6381c3-95f4-4517-9f54-e1dda5d05b22",
			"  - 0cd9b0a2-6ec0-47ec-a154-24fb937fb090",
			"",
		}, "\n")
		yamlPath := filepath.Join(configDir, "marasi_config.yaml")
		if err := os.WriteFile(yamlPath, []byte(legacyYAML), 0o644); err != nil {
			t.Fatalf("writing legacy yaml: %v", err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(yamlPath, 0o644); err != nil {
				t.Fatalf("setting legacy yaml mode: %v", err)
			}
		}

		checkedAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		publishedAt := time.Date(2026, 12, 29, 8, 30, 0, 0, time.UTC)
		legacyCache := map[string]any{
			"checks": map[string]any{
				"release": map[string]any{
					"at": checkedAt,
					"latest": update.Candidate{
						Channel: update.Release,
						Build:   update.Build{Version: "30.12.2026", Published: publishedAt},
						Notes:   "release notes",
						Page:    "https://github.com/tfkr-ae/marasi/releases/tag/30.12.2026",
					},
				},
				"nightly": map[string]any{
					"at":    checkedAt,
					"error": "rate limited",
				},
			},
			"nightlies": []localstore.RecordedNightly{
				{Commit: "abc1234", Published: publishedAt},
			},
		}
		cacheBytes, err := json.Marshal(legacyCache)
		if err != nil {
			t.Fatalf("encoding legacy cache: %v", err)
		}
		cachePath := filepath.Join(configDir, "update_check.json")
		if err := os.WriteFile(cachePath, cacheBytes, 0o600); err != nil {
			t.Fatalf("writing legacy update_check.json: %v", err)
		}

		store, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("opening local store: %v", err)
		}
		defer store.Close()

		snap, err := store.ReadMachineConfig(ctx)
		if err != nil {
			t.Fatalf("reading machine config: %v", err)
		}
		wantPaths := []chrome.PathConfig{
			{OS: "darwin", Path: "/Applications/Chromium.app/Contents/MacOS/Chromium"},
			{OS: "linux", Path: "/usr/bin/chromium"},
		}
		if !slices.Equal(snap.ChromePaths, wantPaths) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", wantPaths, snap.ChromePaths)
		}
		wantProfiles := []string{"pentest", ".", "client-a"}
		if !slices.Equal(snap.ChromeProfiles, wantProfiles) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantProfiles, snap.ChromeProfiles)
		}
		wantSettings := localstore.MachineSettingsRecord{
			BodyThreshold:               1048576,
			WebSocketMaxMessageSize:     2097152,
			StreamMaxMessageSize:        3145728,
			DocumentsMaxBodyBytes:       4096,
			DocumentsMaxAttachmentBytes: 8192,
			DocumentsRigQuotaBytes:      16384,
			DocumentsRigMaxCount:        42,
			DocumentsClientQuotaBytes:   32768,
		}
		if snap.Settings != wantSettings {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", wantSettings, snap.Settings)
		}
		if snap.Updates.Channel != update.Nightly || snap.Updates.AutoCheck {
			t.Fatalf("\nwanted:\nnightly with auto_check=false\ngot:\n%+v", snap.Updates)
		}
		if len(snap.UpstreamProxies) != 2 || snap.UpstreamProxies[0].Name != "corp" || !strings.Contains(snap.UpstreamProxies[0].CA, "BEGIN CERTIFICATE") || snap.UpstreamProxies[1].Name != "socks" {
			t.Fatalf("\nwanted:\n2 upstream proxies in order\ngot:\n%+v", snap.UpstreamProxies)
		}
		if len(snap.GlobalScopeRules) != 2 || snap.GlobalScopeRules[0].Action != domain.ScopeExclude || !snap.GlobalScopeRules[0].Enabled || snap.GlobalScopeRules[1].Enabled {
			t.Fatalf("\nwanted:\n2 global scope rules with preserved enabled flags\ngot:\n%+v", snap.GlobalScopeRules)
		}
		wantGiven := []string{"6e6381c3-95f4-4517-9f54-e1dda5d05b22", "0cd9b0a2-6ec0-47ec-a154-24fb937fb090"}
		if !slices.Equal(snap.GivenBuiltinScopeRules, wantGiven) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantGiven, snap.GivenBuiltinScopeRules)
		}

		cache, err := store.GetUpdateCache(ctx)
		if err != nil {
			t.Fatalf("reading update cache: %v", err)
		}
		if rel, ok := cache.Checks[update.Release]; !ok || rel.Latest == nil || rel.Latest.Build.Version != "30.12.2026" {
			t.Fatalf("\nwanted:\nimported release check\ngot:\n%+v", cache.Checks)
		}
		if nightly, ok := cache.Checks[update.Nightly]; !ok || nightly.Error != "rate limited" {
			t.Fatalf("\nwanted:\nimported nightly error check\ngot:\n%+v", cache.Checks)
		}
		if len(cache.Nightlies) != 1 || cache.Nightlies[0].Commit != "abc1234" {
			t.Fatalf("\nwanted:\nimported nightly publish time\ngot:\n%+v", cache.Nightlies)
		}

		// Legacy yaml must be moved to 0600 .bak and update_check.json removed.
		if _, err := os.Stat(yamlPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nmarasi_config.yaml moved away\ngot:\n%v", err)
		}
		backupInfo, err := os.Stat(filepath.Join(configDir, "marasi_config.yaml.bak"))
		if err != nil {
			t.Fatalf("\nwanted:\nmarasi_config.yaml.bak\ngot:\n%v", err)
		}
		if runtime.GOOS != "windows" && backupInfo.Mode().Perm() != 0o600 {
			t.Fatalf("\nwanted:\n0600 backup\ngot:\n%v", backupInfo.Mode().Perm())
		}
		if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nupdate_check.json removed\ngot:\n%v", err)
		}

		// Dropping a stray marasi_config.yaml later must not overwrite SQLite state.
		if err := os.WriteFile(yamlPath, []byte("body_threshold: 999\n"), 0o600); err != nil {
			t.Fatalf("writing stray yaml: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("closing store: %v", err)
		}
		reopened, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("reopening store: %v", err)
		}
		defer reopened.Close()
		after, err := reopened.GetMachineSettings(ctx)
		if err != nil {
			t.Fatalf("reading settings after reopen: %v", err)
		}
		if after.BodyThreshold != 1048576 {
			t.Fatalf("\nwanted:\nbody_threshold 1048576 preserved\ngot:\n%d", after.BodyThreshold)
		}
	})

	t.Run("should fail cleanly on invalid legacy yaml without marking imported and succeed after fix", func(t *testing.T) {
		ctx := context.Background()
		configDir := t.TempDir()
		yamlPath := filepath.Join(configDir, "marasi_config.yaml")
		if err := os.WriteFile(yamlPath, []byte("body_threshold: -1\n"), 0o600); err != nil {
			t.Fatalf("writing invalid yaml: %v", err)
		}
		if store, err := localstore.Open(ctx, configDir); err == nil {
			store.Close()
			t.Fatal("\nwanted:\nerror for negative body_threshold\ngot:\nnil")
		}
		if _, err := os.Stat(yamlPath); err != nil {
			t.Fatalf("\nwanted:\nmarasi_config.yaml left untouched on failure\ngot:\n%v", err)
		}

		if err := os.WriteFile(yamlPath, []byte("body_threshold: 4096\n"), 0o600); err != nil {
			t.Fatalf("fixing yaml: %v", err)
		}
		store, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("opening store after fixing yaml: %v", err)
		}
		defer store.Close()
		settings, err := store.GetMachineSettings(ctx)
		if err != nil {
			t.Fatalf("reading settings: %v", err)
		}
		if settings.BodyThreshold != 4096 {
			t.Fatalf("\nwanted:\n4096\ngot:\n%d", settings.BodyThreshold)
		}
	})

	t.Run("should ignore corrupt legacy update_check.json without failing startup", func(t *testing.T) {
		ctx := context.Background()
		configDir := t.TempDir()
		cachePath := filepath.Join(configDir, "update_check.json")
		if err := os.WriteFile(cachePath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatalf("writing corrupt cache: %v", err)
		}
		store, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("opening store with corrupt update_check.json: %v", err)
		}
		defer store.Close()
		cache, err := store.GetUpdateCache(ctx)
		if err != nil {
			t.Fatalf("reading update cache: %v", err)
		}
		if len(cache.Checks) != 0 || len(cache.Nightlies) != 0 {
			t.Fatalf("\nwanted:\nempty update cache\ngot:\n%+v", cache)
		}
		if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\ncorrupt update_check.json removed\ngot:\n%v", err)
		}
	})

	t.Run("should support concurrent multi-handle writes across machine config sections without losing updates", func(t *testing.T) {
		ctx := context.Background()
		configDir := t.TempDir()
		first, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("opening first handle: %v", err)
		}
		defer first.Close()
		second, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("opening second handle: %v", err)
		}
		defer second.Close()

		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := range 6 {
			store := first
			if i%2 == 1 {
				store = second
			}
			wg.Add(2)
			go func(idx int, s *localstore.Store) {
				defer wg.Done()
				_, err := s.AddChromeProfile(ctx, "profile-"+string(rune('a'+idx)))
				errs <- err
			}(i, store)
			go func(idx int, s *localstore.Store) {
				defer wg.Done()
				_, err := s.AddUpstreamProxy(ctx, localstore.UpstreamProxyRecord{
					Name: "proxy-" + string(rune('a'+idx)),
					URL:  "http://127.0.0.1:8080",
				})
				errs <- err
			}(i, store)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent write failed: %v", err)
			}
		}

		profiles, err := first.ListChromeProfiles(ctx)
		if err != nil || len(profiles) != 6 {
			t.Fatalf("\nwanted:\n6 profiles\ngot:\n%v (%v)", profiles, err)
		}
		proxies, err := second.ListUpstreamProxies(ctx)
		if err != nil || len(proxies) != 6 {
			t.Fatalf("\nwanted:\n6 upstream proxies\ngot:\n%v (%v)", proxies, err)
		}
	})

	t.Run("should import legacy yaml when upgrading an existing pre-00006 marasi.db", func(t *testing.T) {
		ctx := context.Background()
		configDir := t.TempDir()
		store, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("opening store: %v", err)
		}
		dbPath := store.DBPath()
		if err := store.Close(); err != nil {
			t.Fatalf("closing store: %v", err)
		}

		// Simulate an existing installation at migration 00005 before 00006_machine_config.sql.
		conn, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("opening raw sqlite: %v", err)
		}
		for _, stmt := range []string{
			`DROP TABLE IF EXISTS rig_library_settings`,
			`DROP TABLE machine_config_imports`,
			`DROP TABLE update_nightlies`,
			`DROP TABLE update_checks`,
			`DROP TABLE given_builtin_scope_rules`,
			`DROP TABLE global_scope_rules`,
			`DROP TABLE upstream_proxies`,
			`DROP TABLE chrome_profiles`,
			`DROP TABLE chrome_paths`,
			`DROP TABLE machine_settings`,
			`DELETE FROM goose_db_version WHERE version_id >= 6`,
		} {
			if _, err := conn.Exec(stmt); err != nil {
				_ = conn.Close()
				t.Fatalf("downgrading test db (%s): %v", stmt, err)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing raw sqlite: %v", err)
		}

		yamlPath := filepath.Join(configDir, "marasi_config.yaml")
		if err := os.WriteFile(yamlPath, []byte("chrome_profiles:\n  - upgraded\nbody_threshold: 8192\n"), 0o600); err != nil {
			t.Fatalf("writing legacy yaml: %v", err)
		}

		upgraded, err := localstore.Open(ctx, configDir)
		if err != nil {
			t.Fatalf("reopening upgraded store: %v", err)
		}
		defer upgraded.Close()

		snap, err := upgraded.ReadMachineConfig(ctx)
		if err != nil {
			t.Fatalf("reading upgraded machine config: %v", err)
		}
		if snap.Settings.BodyThreshold != 8192 || !slices.Equal(snap.ChromeProfiles, []string{"upgraded"}) {
			t.Fatalf("\nwanted:\nbody_threshold=8192 and chrome_profiles=[upgraded]\ngot:\n%+v", snap)
		}
		if _, err := os.Stat(filepath.Join(configDir, "marasi_config.yaml.bak")); err != nil {
			t.Fatalf("\nwanted:\nmarasi_config.yaml.bak created\ngot:\n%v", err)
		}
	})
}
