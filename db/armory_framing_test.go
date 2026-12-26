package db

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// armoryFramingMigrationVersion adds the request framing to Armory templates
// and their runs.
const armoryFramingMigrationVersion = 33

func TestArmoryRepo_Framing(t *testing.T) {
	t.Parallel()
	t.Run("should store a template's framing and its run's snapshot of it", func(t *testing.T) {
		repo := setupTestDB(t)

		template := &domain.ArmoryTemplate{
			ID:          uuid.Must(uuid.NewV7()),
			Name:        "gRPC",
			RawTemplate: "POST /test.Echo/Say HTTP/2\r\n:authority: marasi.app\r\ncontent-type: application/grpc\r\n\r\n--- message ---\n1:LEN {\"a\"}\n",
			Framing:     "grpc",
		}
		if err := repo.CreateArmoryTemplate(template); err != nil {
			t.Fatalf("creating armory template: %v", err)
		}
		got, err := repo.GetArmoryTemplate(template.ID)
		if err != nil || !reflect.DeepEqual(template, got) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v (%v)", template, got, err)
		}
		listed, err := repo.GetArmoryTemplates()
		if err != nil || len(listed) != 1 || listed[0].Framing != "grpc" {
			t.Fatalf("the listed template\nwanted:\nframing grpc\ngot:\n%+v (%v)", listed, err)
		}

		template.Framing = ""
		if err := repo.UpdateArmoryTemplate(template); err != nil {
			t.Fatalf("updating armory template: %v", err)
		}
		if got, err := repo.GetArmoryTemplate(template.ID); err != nil || got.Framing != "" {
			t.Fatalf("the updated template\nwanted:\nno framing\ngot:\n%+v (%v)", got, err)
		}

		run := armoryTestRun(t, repo, template)
		run.TemplateFraming = "grpc"
		run.ID = uuid.Must(uuid.NewV7())
		if err := repo.CreateArmoryRun(run); err != nil {
			t.Fatalf("creating armory run: %v", err)
		}
		if got, err := repo.GetArmoryRun(run.ID); err != nil || got.TemplateFraming != "grpc" {
			t.Fatalf("the run\nwanted:\ntemplate framing grpc\ngot:\n%+v (%v)", got, err)
		}
	})

	t.Run("should read a template stored before the migration back with no framing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "project.db")
		conn := openProjectAtVersion(t, path, armoryFramingMigrationVersion-1)
		id := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO armory_template (id, name, description, raw_template) VALUES (?, 'Old', '', 'GET / HTTP/1.1')`, id); err != nil {
			t.Fatalf("inserting an old template: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}
		repo := openTestProjectFile(t, path)
		t.Cleanup(func() { repo.Close() })

		got, err := repo.GetArmoryTemplate(id)
		if err != nil || got.Framing != "" || got.RawTemplate != "GET / HTTP/1.1" {
			t.Fatalf("the old template\nwanted:\nno framing\ngot:\n%+v (%v)", got, err)
		}
	})
}
