package service

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tfkr-ae/marasi/db"
)

func TestMCPProjectTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, current := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	token := func() string {
		t.Helper()
		return mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	}
	named := func(name string) string {
		return filepath.Join(filepath.Dir(current), "projects", name+".marasi")
	}
	names := func() string {
		t.Helper()
		var names string
		for _, item := range mcpCall[ProjectList](t, client, "project_list", nil).Items {
			names += item.Name + " "
		}
		return names
	}

	t.Run("should list, open, duplicate, rename and delete projects without a project token", func(t *testing.T) {
		if got := names(); got != "" {
			t.Fatalf("\nwanted:\nno named projects\ngot:\n%s", got)
		}
		before := token()
		for _, name := range []string{"first", "second"} {
			opened := mcpCall[projectOpenResult](t, client, "project_open", map[string]any{"name": name})
			if opened.Project != named(name) || lifecycle.Path() != named(name) {
				t.Fatalf("\nwanted:\n%s open\ngot:\n%+v, %s", named(name), opened, lifecycle.Path())
			}
		}
		client.refuse(t, "project_export", map[string]any{"project_token": before}, "project_changed")

		copied := mcpCall[projectActionResult](t, client, "project_duplicate", map[string]any{"name": "first", "new_name": "copy"})
		if copied != (projectActionResult{Name: "copy", Project: named("copy")}) {
			t.Fatalf("\nwanted:\ncopy at %s\ngot:\n%+v", named("copy"), copied)
		}
		renamed := mcpCall[projectActionResult](t, client, "project_rename", map[string]any{"path": copied.Project, "new_name": "moved"})
		if renamed != (projectActionResult{Name: "moved", Project: named("moved")}) {
			t.Fatalf("\nwanted:\nmoved at %s\ngot:\n%+v", named("moved"), renamed)
		}
		if got := names(); got != "first moved second " {
			t.Fatalf("\nwanted:\nfirst moved second\ngot:\n%s", got)
		}
		deleted := mcpCall[projectActionResult](t, client, "project_delete", map[string]any{"name": "moved"})
		if deleted != renamed {
			t.Fatalf("\nwanted:\n%+v deleted\ngot:\n%+v", renamed, deleted)
		}
		if got := names(); got != "first second " {
			t.Fatalf("\nwanted:\nfirst second\ngot:\n%s", got)
		}
	})

	t.Run("should pass on refusals", func(t *testing.T) {
		client.call(t, "project_open", map[string]any{"name": "first"})
		client.call(t, "project_open", map[string]any{"name": "second"})
		for _, tool := range []string{"project_rename", "project_duplicate", "project_delete"} {
			arguments := func(project map[string]any) map[string]any {
				if tool != "project_delete" {
					project["new_name"] = "new"
				}
				return project
			}
			client.refuse(t, tool, arguments(map[string]any{"name": "second"}), "project_is_open")
			client.refuse(t, tool, arguments(map[string]any{"name": "missing"}), "project_not_found")
			client.refuse(t, tool, arguments(map[string]any{}), "invalid_project_request")
			client.refuse(t, tool, arguments(map[string]any{"name": "first", "path": named("first")}), "invalid_project_request")
		}
		client.refuse(t, "project_rename", map[string]any{"name": "first", "new_name": "second"}, "project_name_taken")
		client.refuse(t, "project_rename", map[string]any{"name": "first"}, "invalid_arguments")
		client.refuse(t, "project_open", map[string]any{"path": "relative.marasi"}, "invalid_project_request")
		client.refuse(t, "project_open", map[string]any{"name": "first", "path": named("first")}, "invalid_project_request")
		if got := names(); got != "first second " {
			t.Fatalf("\nwanted:\nfirst and second untouched\ngot:\n%s", got)
		}
	})

	t.Run("should save an export to a path without its content, and return it without one", func(t *testing.T) {
		client.call(t, "project_open", map[string]any{"name": "second"})
		folder := t.TempDir()
		path := filepath.Join(folder, "snapshot.marasi")
		saved := mcpCall[fileContent](t, client, "project_export", map[string]any{"save_to": path, "project_token": token()})
		if saved.Path != path || saved.Filename != "second.marasi" || saved.Content != nil || saved.Encoding != "" {
			t.Fatalf("\nwanted:\nsecond.marasi saved to %s, with no content\ngot:\n%+v", path, saved)
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if isProject, err := db.IsMarasiProjectFile(file); err != nil || !isProject {
			t.Fatalf("\nwanted:\na Marasi project\ngot:\n%v, %v", isProject, err)
		}
		if info, err := file.Stat(); err != nil || info.Size() != saved.SizeBytes {
			t.Fatalf("\nwanted:\n%d bytes\ngot:\n%v, %v", saved.SizeBytes, info, err)
		}
		client.refuse(t, "project_export", map[string]any{"save_to": path}, "path_already_exists")
		checkFolder(t, folder, "snapshot.marasi")

		returned := mcpCall[fileContent](t, client, "project_export", nil)
		if returned.Path != "" || int64(len(returned.Content)) != returned.SizeBytes || !bytes.HasPrefix(returned.Content, []byte("SQLite format 3\x00")) {
			t.Fatalf("\nwanted:\nthe project's bytes\ngot:\n%d bytes, path %q", len(returned.Content), returned.Path)
		}
	})
}
