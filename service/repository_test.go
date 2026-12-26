package service

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/tfkr-ae/marasi/db"
)

// openTestRepository opens the project at path. The caller closes it.
func openTestRepository(t *testing.T, path string) *db.Repository {
	t.Helper()
	database, err := db.New(path, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("opening %s: %v", path, err)
	}
	return db.NewProxyRepo(database)
}

// newTestRepository opens a new project and closes it when the test ends.
func newTestRepository(t *testing.T) *db.Repository {
	t.Helper()
	repo := openTestRepository(t, filepath.Join(t.TempDir(), "project.marasi"))
	t.Cleanup(func() { repo.Close() })
	return repo
}
