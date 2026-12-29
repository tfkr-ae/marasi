package service

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestMCPReportTemplateTools(t *testing.T) {
	t.Parallel()

	server, _, dir, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	templates := filepath.Join(dir, "templates")
	names := func(list reportTemplateList) []string {
		var names []string
		for _, item := range list.Items {
			names = append(names, item.Name)
		}
		return names
	}

	t.Run("should move the file at path into the templates", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "moved.md")
		if err := os.WriteFile(source, []byte("# {{.Metadata.Title}}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		added := mcpCall[reportTemplateList](t, client, "report_template_add", map[string]any{"path": source})
		if !slices.Contains(names(added), "moved.md") {
			t.Fatalf("\nwanted:\nmoved.md listed\ngot:\n%v", added)
		}
		if _, err := os.Stat(source); !os.IsNotExist(err) {
			t.Fatalf("\nwanted:\nthe source file gone\ngot:\n%v", err)
		}
	})

	t.Run("should add a template from its name and base64 content", func(t *testing.T) {
		const content = "<h1>{{.Metadata.Title}}</h1>\n"
		mcpCall[reportTemplateList](t, client, "report_template_add", map[string]any{"name": "page 1.html", "content": []byte(content)})
		if got, err := os.ReadFile(filepath.Join(templates, "page 1.html")); err != nil || string(got) != content {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q, %v", content, got, err)
		}
	})

	t.Run("should refuse anything but path, or name and content", func(t *testing.T) {
		for _, arguments := range []map[string]any{
			{}, {"name": "x.md"}, {"content": "eA=="}, {"path": "/tmp/x.md", "name": "x.md", "content": "eA=="},
		} {
			client.refuse(t, "report_template_add", arguments, "invalid_arguments")
		}
		client.refuse(t, "report_template_add", map[string]any{"name": "default_template.md", "content": "eA=="}, "report_template_already_exists")
		client.refuse(t, "report_template_add", map[string]any{"path": "relative.md"}, "invalid_report_template_request")
		client.refuse(t, "report_template_add", map[string]any{"path": filepath.Join(t.TempDir(), "missing.md")}, "not_found")
	})

	t.Run("should list and remove templates", func(t *testing.T) {
		client.call(t, "report_template_add", map[string]any{"name": "a b#.md", "content": []byte("x")})
		if list := mcpCall[reportTemplateList](t, client, "report_template_list", nil); !slices.Contains(names(list), "a b#.md") || !slices.Contains(names(list), "default_template.md") {
			t.Fatalf("\nwanted:\na b#.md and default_template.md\ngot:\n%v", list)
		}
		if left := mcpCall[reportTemplateList](t, client, "report_template_remove", map[string]any{"name": "a b#.md"}); slices.Contains(names(left), "a b#.md") {
			t.Fatalf("\nwanted:\nno a b#.md\ngot:\n%v", left)
		}
		client.refuse(t, "report_template_remove", map[string]any{"name": "a b#.md"}, "not_found")
		client.refuse(t, "report_template_remove", map[string]any{"name": "../up.md"}, "invalid_report_template_request")
	})

	t.Run("should restore an edited default template", func(t *testing.T) {
		path := filepath.Join(templates, "default_template.md")
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("edited"), 0600); err != nil {
			t.Fatal(err)
		}
		restored := mcpCall[reportTemplateList](t, client, "report_template_restore", nil)
		if got, err := os.ReadFile(path); err != nil || string(got) != string(original) || !slices.Contains(names(restored), "default_template.md") {
			t.Fatalf("\nwanted:\nthe bundled template\ngot:\n%q, %v, %v", got, err, restored)
		}
	})
}

func TestMCPReportExport(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	pair := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/orders", 200)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	client.call(t, "finding_create", map[string]any{"title": "Orders leak", "requests": []uuid.UUID{pair}, "project_token": token})
	client.call(t, "test_case_create", map[string]any{"title": "IDOR on orders", "project_token": token})
	export := map[string]any{"template": "default_template.md", "title": "Q1 <review>", "start": "2026-01-02", "end": "2026-01-16"}

	t.Run("should return the report of the open project", func(t *testing.T) {
		got := mcpCall[fileContent](t, client, "report_export", changed(export, "project_token", token))
		if got.Filename != "report.md" || got.Encoding != "base64" || got.SizeBytes != int64(len(got.Content)) {
			t.Fatalf("\nwanted:\nreport.md in base64\ngot:\n%s, %s, %d of %d bytes", got.Filename, got.Encoding, got.SizeBytes, len(got.Content))
		}
		for _, want := range []string{"title: Q1 <review>", "draft: true", "Orders leak", "IDOR on orders", "/v1/orders"} {
			if !strings.Contains(string(got.Content), want) {
				t.Errorf("\nwanted:\n%q in the report\ngot:\n%s", want, got.Content)
			}
		}
	})

	t.Run("should pass on every option, and save to a path", func(t *testing.T) {
		client.call(t, "report_template_add", map[string]any{"name": "options.html", "content": []byte(
			"{{with .Metadata}}{{.Client}}|{{.Type}}|{{.Scope}}|{{.Assessor}}|{{.IsDraft}}|{{.TruncateLength}}|{{.CreatedAt}}|{{.CustomProperties.ref}}{{end}}|{{len .TestCases}}")})
		path := filepath.Join(t.TempDir(), "final.html")
		saved := mcpCall[fileContent](t, client, "report_export", map[string]any{
			"template": "options.html", "start": "2026-01-02", "end": "2026-01-16", "client": "Acme", "type": "Web", "scope": "api", "assessor": "Me",
			"is_draft": false, "truncate_length": 9, "include_test_cases": false, "created_at": "2026-02-03T04:05:06Z",
			"custom_properties": map[string]any{"ref": "A-1"}, "save_to": path,
		})
		const want = "Acme|Web|api|Me|false|9|2026-02-03 04:05:06 +0000 UTC|A-1|0"
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s, %v", want, got, err)
		}
		if saved.Path != path || saved.Filename != "report.html" || saved.SizeBytes != int64(len(want)) || saved.Content != nil {
			t.Fatalf("\nwanted:\nreport.html at %s\ngot:\n%+v", path, saved)
		}
		client.refuse(t, "report_export", changed(export, "save_to", path), "path_already_exists")
	})

	t.Run("should pass on refusals", func(t *testing.T) {
		client.refuse(t, "report_export", changed(export, "template", "missing.md"), "not_found")
		client.refuse(t, "report_export", changed(export, "start", nil), "invalid_arguments")
		client.refuse(t, "report_export", changed(export, "end", "16 January"), "invalid_report_request")
		client.refuse(t, "report_export", changed(export, "project_token", "stale.0"), "project_changed")
		client.call(t, "report_template_add", map[string]any{"name": "broken.md", "content": []byte("{{.Nope}}")})
		path := filepath.Join(t.TempDir(), "broken.md")
		if message := client.refuse(t, "report_export", changed(changed(export, "template", "broken.md"), "save_to", path), "invalid_report_request"); !strings.Contains(message, "Nope") {
			t.Fatalf("\nwanted:\nthe template's error\ngot:\n%s", message)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("\nwanted:\nno file from a refused export\ngot:\n%v", err)
		}
	})
}
