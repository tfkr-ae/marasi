package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tfkr-ae/marasi/db"
)

// projectSuffix ends every project file name.
const projectSuffix = ".marasi"

// projectsDirMode keeps the projects directory owner-only when startup
// creates it, since project files hold captured traffic and credentials.
const projectsDirMode = 0700

// namedOpenProjectsDirMode is the mode a named project open has always
// created a missing projects directory with.
const namedOpenProjectsDirMode = 0755

// ProjectsDir is the directory under configDir that holds named projects.
func ProjectsDir(configDir string) string {
	return filepath.Join(configDir, "projects")
}

// CreateProjectsDir creates configDir's projects directory if it is missing.
func CreateProjectsDir(configDir string) error {
	if err := os.MkdirAll(ProjectsDir(configDir), projectsDirMode); err != nil {
		return fmt.Errorf("creating projects dir: %w", err)
	}
	return nil
}

// ProjectListItem is one named project: its name, canonical path, the
// project file's modification time in UTC, and its size on disk.
type ProjectListItem struct {
	Name       string    `json:"name"`
	Project    string    `json:"project"`
	ModifiedAt time.Time `json:"modified_at"`
	// ProjectBytes is the project's size on disk in bytes, as the dashboard
	// reports it for the open project: the file plus its -wal and -shm
	// files. It is null when one of them cannot be read.
	ProjectBytes *int64 `json:"project_bytes"`
	// Pairs is the project's pair count, as the dashboard reports it for
	// the open project. It is read without opening the project, so it is
	// null when the project cannot be read: another Marasi is writing to it
	// at that moment, its schema predates the kept count, or it is not a
	// Marasi project.
	Pairs *int64 `json:"pairs"`
}

// ProjectList is the body of the project list: the CLI's --json output and
// the project list route's response.
type ProjectList struct {
	Items []ProjectListItem `json:"items"`
}

// ListProjects lists the named projects in configDir's projects directory,
// sorted by name. It follows symlinks, so two symlinks to one file are two
// items (docs/adr/2026-10-06-project-list-follows-symlinks.md), each with
// its target's modification time, size and pair count, and skips
// directories. A link to a missing file is an error that names it. Sizes come
// from a stat of each file. Pair counts are read without opening
// or taking ownership of a project, and kept until the
// project's files change. A missing projects directory is an empty list.
func ListProjects(configDir string) ([]ProjectListItem, error) {
	projectsDir := ProjectsDir(configDir)
	entries, err := os.ReadDir(projectsDir)
	if errors.Is(err, os.ErrNotExist) {
		return []ProjectListItem{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading projects directory %s: %w", projectsDir, err)
	}

	items := make([]ProjectListItem, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), projectSuffix) {
			continue
		}
		path := filepath.Join(projectsDir, entry.Name())
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			// Deleted since ReadDir. A link to a missing file is still
			// there, and fails the list by name.
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return nil, fmt.Errorf("checking project %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		canonicalPath, err := ResolveProjectPath(path)
		if err != nil {
			return nil, fmt.Errorf("resolving project %s: %w", path, err)
		}
		item := ProjectListItem{
			Name:       strings.TrimSuffix(entry.Name(), projectSuffix),
			Project:    canonicalPath,
			ModifiedAt: info.ModTime().UTC(),
		}
		// SQLite keeps the -wal and -shm files beside the path it opened,
		// which is the canonical path. A size that cannot be read is null
		// rather than failing the list.
		if size, err := projectBytes(canonicalPath); err == nil {
			item.ProjectBytes = &size
		}
		item.Pairs = projectPairs(canonicalPath)
		items = append(items, item)
	}
	slices.SortFunc(items, func(left, right ProjectListItem) int {
		return strings.Compare(left.Name, right.Name)
	})
	return items, nil
}

// CleanProjectName returns name without surrounding space and one .marasi
// suffix, or an error when it cannot name a file in the projects directory.
func CleanProjectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, projectSuffix)
	if name == "" {
		return "", errors.New("invalid project name: cannot be empty")
	}
	if strings.HasSuffix(name, projectSuffix) {
		return "", errors.New("invalid project name: only one .marasi suffix is allowed")
	}
	if !filepath.IsLocal(name) {
		return "", errors.New("invalid project name: absolute paths and parent directory references are not allowed")
	}
	if name == "." || strings.ContainsAny(name, `/\`) {
		return "", errors.New("invalid project name: path separators are not allowed")
	}
	return name, nil
}

// ResolveNamedProjectPath returns the canonical path of the named project in
// configDir's projects directory, creating that directory if it is missing.
func ResolveNamedProjectPath(configDir, name string) (string, error) {
	name, err := CleanProjectName(name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(ProjectsDir(configDir), namedOpenProjectsDirMode); err != nil {
		return "", fmt.Errorf("creating projects dir: %w", err)
	}
	return ResolveProjectPath(filepath.Join(ProjectsDir(configDir), name+projectSuffix))
}

// pairCountFiles identifies the state of a project's files when its pair
// count was read: the project file and its -wal, which takes every write
// until a checkpoint moves it into the file.
type pairCountFiles struct {
	size, walSize         int64
	modified, walModified time.Time
}

type cachedPairCount struct {
	files pairCountFiles
	pairs int64
}

// pairCounts keeps each listed project's pair count by canonical path, so a
// project whose files have not changed since it was counted is not opened
// again.
var pairCounts = struct {
	sync.Mutex
	projects map[string]cachedPairCount
}{projects: map[string]cachedPairCount{}}

// projectPairs returns the pair count of the project at path, from the
// cache while its files are unchanged, or nil when it cannot be read.
func projectPairs(path string) *int64 {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	files := pairCountFiles{size: info.Size(), modified: info.ModTime()}
	if wal, err := os.Stat(path + "-wal"); err == nil {
		files.walSize, files.walModified = wal.Size(), wal.ModTime()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	pairCounts.Lock()
	cached, ok := pairCounts.projects[path]
	pairCounts.Unlock()
	if ok && cached.files == files {
		return &cached.pairs
	}
	pairs, err := db.ReadPairCount(path)
	if err != nil {
		return nil
	}
	pairCounts.Lock()
	pairCounts.projects[path] = cachedPairCount{files: files, pairs: pairs}
	pairCounts.Unlock()
	return &pairs
}

// forgetPairCount drops the cached pair count of the project at path, once
// it is renamed or deleted.
func forgetPairCount(path string) {
	pairCounts.Lock()
	delete(pairCounts.projects, path)
	pairCounts.Unlock()
}
