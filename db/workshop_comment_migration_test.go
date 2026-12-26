package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// workshopCommentMigrationVersion is the migration that replaces the comment
// the Workshop was seeded with.
const workshopCommentMigrationVersion = 45

func TestWorkshopCommentMigration(t *testing.T) {
	t.Parallel()
	// migrate opens a project at the migration before the new comment, runs
	// edit on it, then opens it, which runs the rest. It returns the
	// Workshop's Lua before and after.
	migrate := func(t *testing.T, edit string) (before, after string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "project.db")
		conn := openProjectAtVersion(t, path, workshopCommentMigrationVersion-1)
		if edit != "" {
			if _, err := conn.Exec(edit); err != nil {
				t.Fatal(err)
			}
		}
		if err := conn.Get(&before, `SELECT lua_content FROM extensions WHERE name = 'workshop'`); err != nil {
			t.Fatal(err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		repo := openTestProjectFile(t, path)
		defer repo.Close()
		workshop, err := repo.GetExtensionByUUID(workshopID)
		if err != nil {
			t.Fatal(err)
		}
		return before, workshop.LuaContent
	}

	t.Run("should replace the old default", func(t *testing.T) {
		before, after := migrate(t, "")
		if !strings.Contains(before, "marasi:get_map()") {
			t.Fatalf("\nwanted:\nthe old default before the migration\ngot:\n%s", before)
		}
		if !strings.HasPrefix(after, "--[[\nWelcome to the Marasi Workshop\n") || strings.Contains(after, "get_map") {
			t.Fatalf("\nwanted:\nthe new comment\ngot:\n%s", after)
		}
	})

	for name, edit := range map[string]string{
		"should keep a source with code below the old comment": `UPDATE extensions SET lua_content = lua_content || 'function processRequest(request) end' WHERE name = 'workshop'`,
		"should keep a source with one more space":             `UPDATE extensions SET lua_content = lua_content || ' ' WHERE name = 'workshop'`,
		"should keep an empty source":                          `UPDATE extensions SET lua_content = '' WHERE name = 'workshop'`,
	} {
		t.Run(name, func(t *testing.T) {
			if before, after := migrate(t, edit); after != before {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", before, after)
			}
		})
	}
}
