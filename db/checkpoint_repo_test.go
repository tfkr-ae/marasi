package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const checkpointConfigMigrationVersion = 48

var legacyCheckpointUUID = uuid.MustParse("01937d13-9632-75b1-9e73-c5129b06fa8c")

func TestCheckpointConfigMigrationAndRepo(t *testing.T) {
	t.Parallel()

	t.Run("should seed checkpoint_config with default script and no checkpoint row in extensions on new project", func(t *testing.T) {
		repo := setupTestDB(t)

		cfg, err := repo.GetCheckpointConfig()
		if err != nil {
			t.Fatalf("getting checkpoint config: %v", err)
		}
		if !cfg.Enabled {
			t.Fatal("\nwanted:\nnew project checkpoint enabled=true\ngot:\nfalse")
		}
		if cfg.LuaContent != domain.DefaultCheckpointScript {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", domain.DefaultCheckpointScript, cfg.LuaContent)
		}
		if cfg.UpdatedAt.IsZero() {
			t.Fatal("\nwanted:\nnon-zero updated_at\ngot:\nzero")
		}

		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("getting extensions: %v", err)
		}
		for _, ext := range exts {
			if ext.Name == "checkpoint" || ext.ID == legacyCheckpointUUID {
				t.Fatalf("\nwanted:\nno checkpoint row in extensions after migration 00048\ngot:\n%+v", ext)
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
			t.Fatal("\nwanted:\nmigrated checkpoint enabled=false\ngot:\ntrue")
		}
		if cfg.LuaContent != customLua {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", customLua, cfg.LuaContent)
		}

		exts, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("getting extensions: %v", err)
		}
		for _, ext := range exts {
			if ext.Name == "checkpoint" || ext.ID == legacyCheckpointUUID {
				t.Fatalf("\nwanted:\nno checkpoint row in extensions after migration\ngot:\n%+v", ext)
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
			t.Fatalf("\nwanted:\ndefault fallback config\ngot:\n%+v", cfg)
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
			t.Fatalf("\nwanted:\nupdated enabled config with %q\ngot:\n%+v", updatedLua, cfg)
		}

		cfg, err = repo.SetCheckpointEnabled(false)
		if err != nil {
			t.Fatalf("disabling checkpoint: %v", err)
		}
		if cfg.Enabled || cfg.LuaContent != updatedLua {
			t.Fatalf("\nwanted:\ndisabled config with %q\ngot:\n%+v", updatedLua, cfg)
		}

		reloaded, err := repo.GetCheckpointConfig()
		if err != nil {
			t.Fatalf("reloading checkpoint config: %v", err)
		}
		if reloaded.Enabled || reloaded.LuaContent != updatedLua {
			t.Fatalf("\nwanted:\nreloaded disabled config with %q\ngot:\n%+v", updatedLua, reloaded)
		}
	})
}
