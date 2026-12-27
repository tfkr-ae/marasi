package db

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/jmoiron/sqlx"
)

// openTestProject opens a new project at path and captures pairs into it.
// The project stays open, so its pairs sit in its -wal until it closes.
func openTestProject(t *testing.T, path string, pairs int) *Repository {
	t.Helper()
	repo := openTestProjectFile(t, path)
	for range pairs {
		captureMetaPair(t, repo, nil, nil)
	}
	return repo
}

// projectDirNames lists the file names in dir, sorted.
func projectDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestReadPairCount(t *testing.T) {
	t.Parallel()

	t.Run("should count the pairs of a closed project without leaving a -wal or -shm file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "closed.marasi")
		if err := openTestProject(t, path, 3).Close(); err != nil {
			t.Fatal(err)
		}
		before := projectDirNames(t, dir)

		count, err := ReadPairCount(path)
		if err != nil || count != 3 {
			t.Fatalf("\nwanted:\n3, <nil>\ngot:\n%d, %v", count, err)
		}
		if after := projectDirNames(t, dir); !slices.Equal(before, after) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", before, after)
		}
	})

	t.Run("should count pairs still in the -wal of a project open elsewhere", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "live.marasi")
		repo := openTestProject(t, path, 4)
		defer repo.Close()
		if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
			t.Fatalf("\nwanted:\na -wal with frames\ngot:\n%v, %v", info, err)
		}

		count, err := ReadPairCount(path)
		if err != nil || count != 4 {
			t.Fatalf("\nwanted:\n4, <nil>\ngot:\n%d, %v", count, err)
		}
		captureMetaPair(t, repo, nil, nil)
		if count, err := ReadPairCount(path); err != nil || count != 5 {
			t.Fatalf("\nwanted:\n5, <nil>\ngot:\n%d, %v", count, err)
		}
	})

	t.Run("should fail for a file that is not a project", func(t *testing.T) {
		dir := t.TempDir()
		notSQLite := filepath.Join(dir, "text.marasi")
		if err := os.WriteFile(notSQLite, []byte("not a database"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPairCount(notSQLite); err == nil {
			t.Fatal("\nwanted:\nan error for a file that is not SQLite\ngot:\n<nil>")
		}
		if _, err := ReadPairCount(filepath.Join(dir, "missing.marasi")); err == nil {
			t.Fatal("\nwanted:\nan error for a missing file\ngot:\n<nil>")
		}
		if names := projectDirNames(t, dir); !slices.Equal(names, []string{"text.marasi"}) {
			t.Fatalf("\nwanted:\n[text.marasi]\ngot:\n%v", names)
		}
	})
}

func TestSnapshotProject(t *testing.T) {
	t.Parallel()

	t.Run("should copy the pairs in a live -wal into a project that opens", func(t *testing.T) {
		dir := t.TempDir()
		source := filepath.Join(dir, "source.marasi")
		repo := openTestProject(t, source, 6)
		defer repo.Close()
		destination := filepath.Join(dir, "copy.marasi")

		if err := SnapshotProject(source, destination); err != nil {
			t.Fatal(err)
		}
		if names := projectDirNames(t, dir); !slices.Equal(names, []string{"copy.marasi", "source.marasi", "source.marasi-shm", "source.marasi-wal"}) {
			t.Fatalf("\nwanted:\nthe copy beside the source\ngot:\n%v", names)
		}
		copied := openTestProjectFile(t, destination)
		defer copied.Close()
		assertDashboardCounts(t, copied, 6, 0)
	})

	t.Run("should not replace an existing destination", func(t *testing.T) {
		dir := t.TempDir()
		source := filepath.Join(dir, "source.marasi")
		if err := openTestProject(t, source, 1).Close(); err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(dir, "taken.marasi")
		if err := os.WriteFile(destination, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}

		if err := SnapshotProject(source, destination); err == nil {
			t.Fatal("\nwanted:\nan error\ngot:\n<nil>")
		}
		if body, err := os.ReadFile(destination); err != nil || string(body) != "keep" {
			t.Fatalf("\nwanted:\nkeep\ngot:\n%q, %v", body, err)
		}
		if names := projectDirNames(t, dir); !slices.Equal(names, []string{"source.marasi", "taken.marasi"}) {
			t.Fatalf("\nwanted:\nno file added\ngot:\n%v", names)
		}
	})
}

func TestRepositorySnapshotTo(t *testing.T) {
	t.Parallel()

	t.Run("should snapshot an open WAL project including uncommitted-to-checkpoint frames", func(t *testing.T) {
		dir := t.TempDir()
		source := filepath.Join(dir, "live.marasi")
		repo := openTestProject(t, source, 5)
		defer repo.Close()

		destDir := t.TempDir()
		destination := filepath.Join(destDir, "export.marasi")
		if err := repo.SnapshotTo(t.Context(), destination); err != nil {
			t.Fatalf("snapshotting open repo: %v", err)
		}
		if names := projectDirNames(t, destDir); !slices.Equal(names, []string{"export.marasi"}) {
			t.Fatalf("\nwanted:\nonly export.marasi\ngot:\n%v", names)
		}
		copied := openTestProjectFile(t, destination)
		defer copied.Close()
		assertDashboardCounts(t, copied, 5, 0)
	})

	t.Run("should refuse to overwrite an existing destination", func(t *testing.T) {
		dir := t.TempDir()
		source := filepath.Join(dir, "live.marasi")
		repo := openTestProject(t, source, 1)
		defer repo.Close()

		destination := filepath.Join(dir, "taken.marasi")
		if err := os.WriteFile(destination, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := repo.SnapshotTo(t.Context(), destination); err == nil {
			t.Fatal("\nwanted:\nan error\ngot:\n<nil>")
		}
		if body, err := os.ReadFile(destination); err != nil || string(body) != "keep" {
			t.Fatalf("\nwanted:\nkeep\ngot:\n%q, %v", body, err)
		}
	})
}

func TestIsMarasiProjectFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, "project.marasi")
	if err := openTestProject(t, project, 1).Close(); err != nil {
		t.Fatal(err)
	}
	otherSQLite := filepath.Join(dir, "other.marasi")
	other, err := sqlx.Connect("sqlite", "file:"+otherSQLite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`CREATE TABLE notes (body TEXT)`); err != nil {
		t.Fatal(err)
	}
	other.Close()
	for path, body := range map[string]string{"text.marasi": "not a database at all", "empty.marasi": "", "short.marasi": "SQLite", "header.marasi": "SQLite format 3\x00 and then garbage"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string) bool {
		t.Helper()
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		isProject, err := IsMarasiProjectFile(file)
		if err != nil {
			t.Fatalf("\nwanted:\nno error for %s\ngot:\n%v", name, err)
		}
		return isProject
	}
	before := projectDirNames(t, dir)

	for name, want := range map[string]bool{"project.marasi": true, "other.marasi": false, "text.marasi": false, "empty.marasi": false, "short.marasi": false, "header.marasi": false} {
		if got := check(name); got != want {
			t.Errorf("\nwanted:\n%s: %v\ngot:\n%v", name, want, got)
		}
	}
	if after := projectDirNames(t, dir); !slices.Equal(before, after) {
		t.Fatalf("\nwanted:\nno files created\ngot:\n%v", after)
	}

	t.Run("should check the file it holds after its name is given to another file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows opens the file by its name")
		}
		held, err := os.Open(otherSQLite)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		if err := os.Rename(otherSQLite, filepath.Join(dir, "moved.marasi")); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(project, otherSQLite); err != nil {
			t.Fatal(err)
		}
		if isProject, err := IsMarasiProjectFile(held); err != nil || isProject {
			t.Fatalf("\nwanted:\nfalse, <nil> for the held database\ngot:\n%v, %v", isProject, err)
		}
	})
}
