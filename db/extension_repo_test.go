package db

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func insertTestPackagedExtension(t *testing.T, repo *Repository, id uuid.UUID, pkgID, name string, enabled bool) *domain.Extension {
	t.Helper()
	pkg, err := domain.ParseExtensionArchive(buildTestPackageZip(t, map[string][]byte{
		"manifest.json": []byte(`{"id":"` + pkgID + `","name":"` + name + `","version":"1.0.0","author":"TFKR","description":"Test extension"}`),
	}))
	if err != nil {
		t.Fatalf("parsing test package %s: %v", pkgID, err)
	}
	ext, files := domain.NewStoredPackageExtension(id, pkg, enabled, time.Now().UTC().Truncate(time.Second))
	if err := repo.InsertPackageExtension(ext, files); err != nil {
		t.Fatalf("inserting test package %s: %v", pkgID, err)
	}
	return ext
}

func TestExtensionRepo_GetExtensionByUUID(t *testing.T) {
	t.Parallel()

	t.Run("should return an installed packaged extension by uuid", func(t *testing.T) {
		repo := setupTestDB(t)
		id := uuid.Must(uuid.NewV7())
		insertTestPackagedExtension(t, repo, id, "tfkr/demo", "Demo", true)

		ext, err := repo.GetExtensionByUUID(id)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if ext.ID != id || ext.Name != "Demo" || ext.PackageID == nil || *ext.PackageID != "tfkr/demo" {
			t.Fatalf("\nwanted:\nDemo (%s, tfkr/demo)\ngot:\n%+v", id, ext)
		}
	})

	t.Run("should return an error for a missing uuid", func(t *testing.T) {
		repo := setupTestDB(t)

		_, err := repo.GetExtensionByUUID(uuid.MustParse("00000000-0000-0000-0000-000000000001"))
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nerror containing 'no rows'\ngot:\n%v", err)
		}
	})
}

func TestExtensionRepo_SetExtensionEnabledByUUID(t *testing.T) {
	t.Parallel()

	t.Run("should persist enabled false and true", func(t *testing.T) {
		repo := setupTestDB(t)
		id := uuid.Must(uuid.NewV7())
		insertTestPackagedExtension(t, repo, id, "tfkr/toggle", "Toggle", true)

		before, err := repo.GetExtensionByUUID(id)
		if err != nil {
			t.Fatalf("getting extension: %v", err)
		}
		if !before.Enabled {
			t.Fatalf("wanted extension enabled")
		}

		if err := repo.SetExtensionEnabledByUUID(id, false); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		after, err := repo.GetExtensionByUUID(id)
		if err != nil {
			t.Fatalf("getting disabled extension: %v", err)
		}
		if after.Enabled {
			t.Fatalf("\nwanted:\nenabled false\ngot:\ntrue")
		}

		if err := repo.SetExtensionEnabledByUUID(id, true); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		restored, err := repo.GetExtensionByUUID(id)
		if err != nil {
			t.Fatalf("getting restored extension: %v", err)
		}
		if !restored.Enabled {
			t.Fatalf("\nwanted:\nenabled true\ngot:\nfalse")
		}
	})

	t.Run("should succeed when the flag is already the stored value", func(t *testing.T) {
		repo := setupTestDB(t)
		id := uuid.Must(uuid.NewV7())
		insertTestPackagedExtension(t, repo, id, "tfkr/idempotent", "Idempotent", true)

		if err := repo.SetExtensionEnabledByUUID(id, true); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		after, err := repo.GetExtensionByUUID(id)
		if err != nil || !after.Enabled {
			t.Fatalf("\nwanted:\nenabled true\ngot:\n%v %v", after.Enabled, err)
		}
	})

	t.Run("should return an error when no row matches", func(t *testing.T) {
		repo := setupTestDB(t)

		err := repo.SetExtensionEnabledByUUID(uuid.MustParse("00000000-0000-0000-0000-000000000001"), false)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nerror containing 'no rows'\ngot:\n%v", err)
		}
	})
}

func TestExtensionRepo_GetExtensionsOrdering(t *testing.T) {
	t.Parallel()

	t.Run("should return empty list for fresh project and order installed packages by ID ascending", func(t *testing.T) {
		repo := setupTestDB(t)

		extensions, err := repo.GetExtensions()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(extensions) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(extensions))
		}

		secondID := uuid.MustParse("00000000-0000-0000-0000-000000000002")
		firstID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
		insertTestPackagedExtension(t, repo, secondID, "tfkr/second", "Second", true)
		insertTestPackagedExtension(t, repo, firstID, "tfkr/first", "First", false)

		extensions, err = repo.GetExtensions()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(extensions) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(extensions))
		}
		if extensions[0].ID != firstID || extensions[0].Name != "First" {
			t.Fatalf("\nwanted:\nindex 0 to be First\ngot:\n%+v", extensions[0])
		}
		if extensions[1].ID != secondID || extensions[1].Name != "Second" {
			t.Fatalf("\nwanted:\nindex 1 to be Second\ngot:\n%+v", extensions[1])
		}
	})
}
