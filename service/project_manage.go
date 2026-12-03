package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/tfkr-ae/marasi/db"
)

var (
	// ErrProjectNotFound means no project file is at the address given.
	ErrProjectNotFound = errors.New("project not found")
	// ErrProjectIsOpen means the project is this instance's open project.
	ErrProjectIsOpen = errors.New("project is open")
	// ErrNotAProject means a file addressed by path is not a Marasi project.
	ErrNotAProject = errors.New("not a Marasi project")
	// ErrProjectNameTaken means a project, or a file one would need, already
	// has the name, ignoring case.
	ErrProjectNameTaken = errors.New("project name taken")
)

// projectSidecarSuffixes are the files SQLite keeps beside a project file:
// its write-ahead log and shared-memory index.
var projectSidecarSuffixes = []string{"-wal", "-shm"}

// projectEntry is a project file as a directory lists it.
type projectEntry struct {
	// path is the entry in its directory: the directory resolved, the file
	// name as given. For a symlink it is the link.
	path string
	// project is the canonical path, the file SQLite opens and ownership
	// locks.
	project string
	// symlink is set when path is a symlink to project.
	symlink bool
}

// name is the project's name: its file name without the .marasi suffix.
func (entry projectEntry) name() string {
	return strings.TrimSuffix(filepath.Base(entry.path), projectSuffix)
}

// resolveProjectEntry finds the project at path, an absolute path ending in
// .marasi. A missing file, or one that is not a regular file once symlinks
// are followed, is ErrProjectNotFound.
func resolveProjectEntry(path string) (projectEntry, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return projectEntry{}, fmt.Errorf("%w: %s", ErrProjectNotFound, path)
	}
	if err != nil {
		return projectEntry{}, fmt.Errorf("resolving project directory: %w", err)
	}
	entry := projectEntry{path: filepath.Join(dir, filepath.Base(path))}
	link, err := os.Lstat(entry.path)
	if errors.Is(err, os.ErrNotExist) {
		return projectEntry{}, fmt.Errorf("%w: %s", ErrProjectNotFound, path)
	}
	if err != nil {
		return projectEntry{}, fmt.Errorf("checking project: %w", err)
	}
	entry.symlink = link.Mode()&os.ModeSymlink != 0
	info, err := os.Stat(entry.path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return projectEntry{}, fmt.Errorf("%w: %s", ErrProjectNotFound, path)
	}
	if err != nil {
		return projectEntry{}, fmt.Errorf("checking project: %w", err)
	}
	if entry.project, err = ResolveProjectPath(entry.path); err != nil {
		return projectEntry{}, err
	}
	return entry, nil
}

// checkProjectNameFree returns ErrProjectNameTaken when dir holds a project
// named name, or a -wal, -shm or -journal file a project of that name would
// take, comparing names without regard to case.
func checkProjectNameFree(dir, name string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading project directory: %w", err)
	}
	taken := []string{name + projectSuffix}
	for _, suffix := range append(projectSidecarSuffixes, "-journal") {
		taken = append(taken, name+projectSuffix+suffix)
	}
	for _, entry := range entries {
		for _, file := range taken {
			if strings.EqualFold(entry.Name(), file) {
				return fmt.Errorf("%w: %s", ErrProjectNameTaken, name)
			}
		}
	}
	return nil
}

// claim takes ownership of project for a rename, duplicate or delete. The
// open project is ErrProjectIsOpen and a project another Marasi holds is
// ErrProjectAlreadyOpen. Releasing it removes the lock file if the claim
// created it.
func (lifecycle *ProjectLifecycle) claim(project string) (func() error, error) {
	if lifecycle.Path() == project {
		return nil, fmt.Errorf("%w: %s", ErrProjectIsOpen, project)
	}
	_, statErr := os.Lstat(project + ".lock")
	unlock, err := lifecycle.lock(project)
	if errors.Is(err, ErrProjectAlreadyOpen) && lifecycle.Path() == project {
		// This instance opened it after the check above.
		return nil, fmt.Errorf("%w: %s", ErrProjectIsOpen, project)
	}
	if err != nil {
		return nil, err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return func() error { return removeOwnedLock(project, unlock) }, nil
	}
	return unlock, nil
}

// claimNew takes ownership of the project path a rename or duplicate will
// create, then checks that its name is still free, so neither another
// Marasi nor this one can open it half made. A project being opened there
// already is ErrProjectNameTaken.
func (lifecycle *ProjectLifecycle) claimNew(path string) (func() error, error) {
	if err := checkProjectNameFree(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), projectSuffix)); err != nil {
		return nil, err
	}
	unlock, err := lifecycle.lock(path)
	if errors.Is(err, ErrProjectAlreadyOpen) {
		return nil, fmt.Errorf("%w: %s", ErrProjectNameTaken, path)
	}
	if err != nil {
		return nil, err
	}
	if err := checkProjectNameFree(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), projectSuffix)); err != nil {
		return nil, errors.Join(err, removeOwnedLock(path, unlock))
	}
	return unlock, nil
}

// removeOwnedLock removes the lock file of project, whose lock the caller
// holds, then releases it. Removing it while held means no other Marasi can
// lock the file between the release and the removal. Windows cannot remove a
// file that is open, so there the lock file stays, which is harmless.
func removeOwnedLock(project string, unlock func() error) error {
	_ = os.Remove(project + ".lock")
	return unlock()
}

// RenameProject renames the project at entry to newName in the same
// directory, with its -wal and -shm files. A symlinked project renames the
// link and leaves its target alone. It never replaces a file: each file is
// linked to its new name, which fails if the name exists, before the old
// name is removed.
func (lifecycle *ProjectLifecycle) RenameProject(entry projectEntry, newName string) (projectEntry, error) {
	unlock, err := lifecycle.claim(entry.project)
	if err != nil {
		return projectEntry{}, err
	}
	destination := filepath.Join(filepath.Dir(entry.path), newName+projectSuffix)
	if entry.symlink {
		// The link's target, and so the files SQLite uses, do not move. The
		// target's lock keeps it from being opened while the link moves.
		defer unlock()
		if err := checkProjectNameFree(filepath.Dir(entry.path), newName); err != nil {
			return projectEntry{}, err
		}
		target, err := os.Readlink(entry.path)
		if err != nil {
			return projectEntry{}, fmt.Errorf("reading project link: %w", err)
		}
		if err := os.Symlink(target, destination); err != nil {
			return projectEntry{}, renameLinkError(err, newName)
		}
		if err := os.Remove(entry.path); err != nil {
			return projectEntry{}, errors.Join(fmt.Errorf("removing old project link: %w", err), os.Remove(destination))
		}
		forgetPairCount(entry.project)
		return projectEntry{path: destination, project: entry.project, symlink: true}, nil
	}

	unlockNew, err := lifecycle.claimNew(destination)
	if err != nil {
		return projectEntry{}, errors.Join(err, unlock())
	}
	var linked []string
	for _, suffix := range append([]string{""}, projectSidecarSuffixes...) {
		if suffix != "" {
			if _, err := os.Lstat(entry.path + suffix); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err := os.Link(entry.path+suffix, destination+suffix); err != nil {
			for _, path := range linked {
				_ = os.Remove(path)
			}
			return projectEntry{}, errors.Join(renameLinkError(err, newName), removeOwnedLock(destination, unlockNew), unlock())
		}
		linked = append(linked, destination+suffix)
	}
	// The sidecars go first, so an old name is never left with a -wal that
	// a new project of that name would read.
	var removeErr error
	for _, suffix := range append(projectSidecarSuffixes, "") {
		if err := os.Remove(entry.path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			removeErr = errors.Join(removeErr, fmt.Errorf("removing old project file: %w", err))
		}
	}
	forgetPairCount(entry.project)
	if removeErr != nil {
		// Both names may now hold the project, so it is not reported as
		// renamed.
		return projectEntry{}, errors.Join(removeErr, unlock(), unlockNew())
	}
	err = errors.Join(removeOwnedLock(entry.project, unlock), removeOwnedLock(destination, unlockNew))
	return projectEntry{path: destination, project: destination}, err
}

// renameLinkError reports a name that appeared since it was checked as taken.
func renameLinkError(err error, newName string) error {
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w: %s", ErrProjectNameTaken, newName)
	}
	return fmt.Errorf("naming project: %w", err)
}

// DuplicateProject copies the project at entry to newName in the same
// directory, as a consistent snapshot of its database rather than a copy of
// its files. A symlinked project's copy is a regular file.
func (lifecycle *ProjectLifecycle) DuplicateProject(entry projectEntry, newName string) (projectEntry, error) {
	unlock, err := lifecycle.claim(entry.project)
	if err != nil {
		return projectEntry{}, err
	}
	defer unlock()
	destination := filepath.Join(filepath.Dir(entry.path), newName+projectSuffix)
	unlockNew, err := lifecycle.claimNew(destination)
	if err != nil {
		return projectEntry{}, err
	}
	if err := db.SnapshotProject(entry.project, destination); err != nil {
		if errors.Is(err, os.ErrExist) {
			err = fmt.Errorf("%w: %s", ErrProjectNameTaken, newName)
		}
		return projectEntry{}, errors.Join(err, removeOwnedLock(destination, unlockNew))
	}
	return projectEntry{path: destination, project: destination}, removeOwnedLock(destination, unlockNew)
}

// DeleteProject deletes the project at entry: its -wal and -shm files, then
// the file itself, then its lock file. A symlinked project deletes the link
// and leaves its target alone.
func (lifecycle *ProjectLifecycle) DeleteProject(entry projectEntry) error {
	unlock, err := lifecycle.claim(entry.project)
	if err != nil {
		return err
	}
	if entry.symlink {
		defer unlock()
		if err := os.Remove(entry.path); err != nil {
			return fmt.Errorf("removing project link: %w", err)
		}
		return nil
	}
	// The sidecars go first, so the name is never left with a -wal that a
	// new project of that name would read.
	for _, suffix := range append(projectSidecarSuffixes, "") {
		if err := os.Remove(entry.path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Join(fmt.Errorf("removing project file: %w", err), unlock())
		}
	}
	forgetPairCount(entry.project)
	return removeOwnedLock(entry.project, unlock)
}

// projectAction is the body of a project rename, duplicate or delete: the
// project, addressed as POST /project/open addresses one, and for a rename
// or duplicate the new name.
type projectAction struct {
	Name    *string `json:"name"`
	Path    *string `json:"path"`
	NewName *string `json:"new_name"`
}

// projectActionResult is the response to a project rename or duplicate: the
// new project's name and canonical path, as GET /project/list lists it.
type projectActionResult struct {
	Name    string `json:"name"`
	Project string `json:"project"`
}

// errInvalidProjectAction is an invalid_project_request whose message says
// what is wrong with the request.
type errInvalidProjectAction struct{ message string }

func (err errInvalidProjectAction) Error() string { return err.message }
func (err errInvalidProjectAction) Is(target error) bool {
	return target == errInvalidProjectRequest
}

// decodeProjectAction decodes a project action body and resolves its
// project, refusing unknown fields. withNewName says whether the action
// takes a new name, which it returns cleaned.
func (s *Server) decodeProjectAction(r *http.Request, withNewName bool) (projectEntry, string, error) {
	invalid := func(message string) (projectEntry, string, error) {
		return projectEntry{}, "", errInvalidProjectAction{message: message}
	}
	var body projectAction
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		return invalid("invalid JSON body: " + err.Error())
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return invalid("the body must be one JSON object")
	}
	if (body.Name == nil) == (body.Path == nil) {
		return invalid("set exactly one of name and path")
	}
	newName := ""
	if withNewName {
		if body.NewName == nil {
			return invalid("new_name is required")
		}
		var err error
		if newName, err = CleanProjectName(*body.NewName); err != nil {
			return invalid("new_name: " + err.Error())
		}
	} else if body.NewName != nil {
		return invalid("new_name is not allowed")
	}
	var path string
	if body.Name != nil {
		name, err := CleanProjectName(*body.Name)
		if err != nil {
			return invalid("name: " + err.Error())
		}
		path = filepath.Join(ProjectsDir(s.projects.configDir), name+projectSuffix)
	} else {
		path = *body.Path
		if !filepath.IsAbs(path) || !strings.HasSuffix(path, projectSuffix) {
			return invalid("path must be an absolute path ending in .marasi")
		}
		path = filepath.Clean(path)
	}
	entry, err := resolveProjectEntry(path)
	if err != nil {
		return projectEntry{}, "", err
	}
	// A path can name any file on the instance machine, so only a Marasi
	// project is acted on. A name is confined to the projects directory,
	// where a damaged project can still be renamed or deleted.
	if body.Path != nil {
		isProject, err := db.IsMarasiProject(entry.project)
		if err != nil {
			return projectEntry{}, "", err
		}
		if !isProject {
			return projectEntry{}, "", fmt.Errorf("%w: %s", ErrNotAProject, entry.project)
		}
	}
	return entry, newName, nil
}

// writeProjectActionError writes a project action's refusal with a message
// naming its cause.
func writeProjectActionError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := http.StatusInternalServerError, "internal_server_error"
	switch {
	case errors.Is(err, errInvalidProjectRequest):
		status, code = http.StatusBadRequest, "invalid_project_request"
	case errors.Is(err, ErrProjectNotFound):
		status, code = http.StatusNotFound, "project_not_found"
	case errors.Is(err, ErrProjectIsOpen):
		status, code = http.StatusConflict, "project_is_open"
	case errors.Is(err, ErrProjectAlreadyOpen):
		status, code = http.StatusConflict, "project_already_open"
	case errors.Is(err, ErrProjectNameTaken):
		status, code = http.StatusConflict, "project_name_taken"
	case errors.Is(err, ErrNotAProject):
		status, code = http.StatusConflict, "not_a_project"
	}
	writeJSON(w, r, status, controlRefusalBody{Error: code, Message: err.Error()})
}

// serveProjectRename serves POST /project/rename.
func (s *Server) serveProjectRename(w http.ResponseWriter, r *http.Request) {
	s.serveProjectCopyOrMove(w, r, "project.renamed", (*ProjectLifecycle).RenameProject)
}

// serveProjectDuplicate serves POST /project/duplicate.
func (s *Server) serveProjectDuplicate(w http.ResponseWriter, r *http.Request) {
	s.serveProjectCopyOrMove(w, r, "project.duplicated", (*ProjectLifecycle).DuplicateProject)
}

// projectChangedEvent is the payload of project.renamed and
// project.duplicated: the project acted on and the project it produced,
// each with its name and canonical path as GET /project/list lists it.
type projectChangedEvent struct {
	Name       string `json:"name"`
	Project    string `json:"project"`
	NewName    string `json:"new_name"`
	NewProject string `json:"new_project"`
}

func (s *Server) serveProjectCopyOrMove(w http.ResponseWriter, r *http.Request, event string, act func(*ProjectLifecycle, projectEntry, string) (projectEntry, error)) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.projects == nil {
		writeProjectActionError(w, r, errors.New("project management not configured"))
		return
	}
	entry, newName, err := s.decodeProjectAction(r, true)
	if err != nil {
		writeProjectActionError(w, r, err)
		return
	}
	result, err := act(s.projects, entry, newName)
	if err != nil {
		if result.path == "" {
			writeProjectActionError(w, r, err)
			return
		}
		// The new project is complete; only cleanup of the old one failed.
		s.projects.logError("Failed to clean up after a project "+strings.TrimPrefix(event, "project."), entry.path, err)
	}
	s.events.publish(event, projectChangedEvent{
		Name: entry.name(), Project: entry.project,
		NewName: result.name(), NewProject: result.project,
	})
	writeJSON(w, r, http.StatusOK, projectActionResult{Name: result.name(), Project: result.project})
}

// serveProjectDelete serves POST /project/delete.
func (s *Server) serveProjectDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.projects == nil {
		writeProjectActionError(w, r, errors.New("project management not configured"))
		return
	}
	entry, _, err := s.decodeProjectAction(r, false)
	if err != nil {
		writeProjectActionError(w, r, err)
		return
	}
	if err := s.projects.DeleteProject(entry); err != nil {
		writeProjectActionError(w, r, err)
		return
	}
	result := projectActionResult{Name: entry.name(), Project: entry.project}
	s.events.publish("project.deleted", result)
	writeJSON(w, r, http.StatusOK, result)
}
