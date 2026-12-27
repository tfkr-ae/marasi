package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

const checkpointConfigMigrationVersion = 48

func TestCheckpointConfigMigrationAndRepo(t *testing.T) {
	t.Parallel()

	t.Run("should seed checkpoint_config with default script and no checkpoint row in extensions on new project", func(t *testing.T) {
		repo := setupTestDB(t)

		cfg, err := repo.GetCheckpointConfig()
		if err != nil {
			t.Fatalf("getting checkpoint config: %v", err)
		}
		if !cfg.Enabled {
			t.Fatal("wanted new project checkpoint enabled=true, got false")
		}
		if cfg.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("wanted default checkpoint script:\n%q\ngot:\n%q", domain.DefaultCheckpointScript, cfg.LuaContent)
		}
		if cfg.UpdatedAt.IsZero() {
			t.Fatal("wanted non-zero updated_at")
		}

		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("getting extensions: %v", err)
		}
		for _, ext := range exts {
			if ext.Name == "checkpoint" || ext.ID == domain.LegacyCheckpointExtensionID {
				t.Fatalf("checkpoint row must not exist in extensions after migration 00048: %+v", ext)
			}
		}
	})

	t.Run("should migrate existing checkpoint row from extensions into checkpoint_config and delete it from extensions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy.marasi")
		conn := openProjectAtVersion(t, path, checkpointConfigMigrationVersion-1)
		customLua := "function interceptRequest(req) return req:path() == '/secret' end\n"
		if _, err := conn.Exec(`UPDATE extensions SET enabled = 0, lua_content = ? WHERE name = 'checkpoint'`, customLua); err != nil {
			t.Fatalf("updating legacy checkpoint row: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing pre-migration db: %v", err)
		}

		repo := openTestProjectFile(t, path)
		cfg, err := repo.GetCheckpointConfig()
		if err != nil {
			t.Fatalf("getting migrated checkpoint config: %v", err)
		}
		if cfg.Enabled {
			t.Fatal("wanted migrated checkpoint enabled=false, got true")
		}
		if cfg.LuaContent != customLua {
			t.Fatalf("wanted migrated lua %q, got %q", customLua, cfg.LuaContent)
		}

		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("getting extensions: %v", err)
		}
		for _, ext := range exts {
			if ext.Name == "checkpoint" || ext.ID == domain.LegacyCheckpointExtensionID {
				t.Fatalf("checkpoint row still present in extensions after migration: %+v", ext)
			}
		}
	})

	t.Run("should fall back to default script when pre-00048 project has no checkpoint row in extensions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing-cp.marasi")
		conn := openProjectAtVersion(t, path, checkpointConfigMigrationVersion-1)
		if _, err := conn.Exec(`DELETE FROM extensions WHERE name = 'checkpoint'`); err != nil {
			t.Fatalf("deleting legacy checkpoint row: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing pre-migration db: %v", err)
		}

		repo := openTestProjectFile(t, path)
		cfg, err := repo.GetCheckpointConfig()
		if err != nil {
			t.Fatalf("getting fallback checkpoint config: %v", err)
		}
		if !cfg.Enabled || cfg.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("wanted default fallback config, got %+v", cfg)
		}
	})

	t.Run("should update lua_content and enabled state in checkpoint_config", func(t *testing.T) {
		repo := setupTestDB(t)
		before := time.Now().UTC().Add(-time.Second)

		updatedLua := "function interceptRequest(req) return true end\n"
		cfg, err := repo.UpdateCheckpointLuaContent(updatedLua)
		if err != nil {
			t.Fatalf("updating checkpoint lua: %v", err)
		}
		if cfg.LuaContent != updatedLua || !cfg.Enabled || cfg.UpdatedAt.Before(before) {
			t.Fatalf("unexpected updated config: %+v", cfg)
		}

		cfg, err = repo.SetCheckpointEnabled(false)
		if err != nil {
			t.Fatalf("disabling checkpoint: %v", err)
		}
		if cfg.Enabled || cfg.LuaContent != updatedLua {
			t.Fatalf("unexpected disabled config: %+v", cfg)
		}

		reloaded, err := repo.GetCheckpointConfig()
		if err != nil {
			t.Fatalf("reloading checkpoint config: %v", err)
		}
		if reloaded.Enabled || reloaded.LuaContent != updatedLua {
			t.Fatalf("unexpected reloaded config: %+v", reloaded)
		}
	})
}
