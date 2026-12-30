package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/filelock"
)

var (
	// ErrProjectNotFound means no project file is at the address given.
	ErrProjectNotFound = errors.New("project not found")
	// ErrProjectIsOpen means the project is this instance's open project.
	ErrProjectIsOpen = errors.New("project is open")
	// ErrNotAProject means a file addressed by path is not a Marasi project.
	ErrNotAProject = errors.New("not a Marasi project")
	// ErrProjectChanged means the project file was replaced while an action
	// was checking it.
	ErrProjectChanged = errors.New("project file changed")
	// ErrProjectNameTaken means a project, or a file one would need, already
	// has the name, ignoring case.
	ErrProjectNameTaken = errors.New("project name taken")
)

// projectSidecarSuffixes are the files SQLite keeps beside a project file:
// its write-ahead log and shared-memory index.
var projectSidecarSuffixes = []string{"-wal", "-shm"}

// projectEntry is a project file as a directory lists it. Every change an
// action makes to the directory goes through root, which was opened once, so
// swapping a directory on the path for a symlink after the project was
// checked cannot send the change to another directory.
type projectEntry struct {
	// dir is the entry's directory, resolved when root was opened.
	dir string
	// base is the entry's file name in dir. For a symlink it is the link.
	base string
	// root is dir, open for the action. close closes it.
	root *os.Root
	// project is the canonical path, the file SQLite opens: dir/base, or a
	// symlink's target.
	project string
	// symlink is set when base is a symlink to project.
	symlink bool
}

// path is the entry's path, dir/base.
func (entry projectEntry) path() string { return filepath.Join(entry.dir, entry.base) }

// name is the project's name: its file name without the .marasi suffix.
func (entry projectEntry) name() string {
	return strings.TrimSuffix(entry.base, projectSuffix)
}

func (entry projectEntry) close() {
	if entry.root != nil {
		entry.root.Close()
	}
}

// resolveProjectEntry finds the project at path, an absolute path ending in
// .marasi, and opens its directory. A missing file, or one that is not a
// regular file once symlinks are followed, is ErrProjectNotFound. The caller
// closes the entry.
func resolveProjectEntry(path string) (projectEntry, error) {
	notFound := fmt.Errorf("%w: %s", ErrProjectNotFound, path)
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return projectEntry{}, notFound
	}
	if err != nil {
		return projectEntry{}, fmt.Errorf("resolving project directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return projectEntry{}, notFound
	}
	if err != nil {
		return projectEntry{}, fmt.Errorf("opening project directory: %w", err)
	}
	entry := projectEntry{dir: dir, base: filepath.Base(path), root: root}
	fail := func(err error) (projectEntry, error) {
		root.Close()
		return projectEntry{}, err
	}
	link, err := root.Lstat(entry.base)
	if errors.Is(err, os.ErrNotExist) {
		return fail(notFound)
	}
	if err != nil {
		return fail(fmt.Errorf("checking project: %w", err))
	}
	entry.symlink = link.Mode()&os.ModeSymlink != 0
	if !entry.symlink {
		if !link.Mode().IsRegular() {
			return fail(notFound)
		}
		entry.project = entry.path()
		return entry, nil
	}
	// The link's target may be outside dir, so it is resolved by path. An
	// action changes only the link, which is in dir.
	info, err := os.Stat(entry.path())
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return fail(notFound)
	}
	if err != nil {
		return fail(fmt.Errorf("checking project: %w", err))
	}
	if entry.project, err = ResolveProjectPath(entry.path()); err != nil {
		return fail(err)
	}
	return entry, nil
}

// checkProjectNameFree returns ErrProjectNameTaken when root holds a project
// named name, or a -wal, -shm or -journal file a project of that name would
// take, comparing names without regard to case.
func checkProjectNameFree(root *os.Root, name string) error {
	dir, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("reading project directory: %w", err)
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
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

// lockInRoot takes the ownership lock of the project base in root: the same
// .lock file, and the same lock, that acquireProjectOwnership takes by path.
func lockInRoot(root *os.Root, base string) (func() error, error) {
	lock, err := root.OpenFile(base+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening project lock %s.lock: %w", base, err)
	}
	if err := filelock.TryLock(lock); err != nil {
		lock.Close()
		if filelock.IsUnavailable(err) {
			return nil, fmt.Errorf("%w: %s", ErrProjectAlreadyOpen, base)
		}
		return nil, fmt.Errorf("locking project %s: %w", base, err)
	}
	return func() error {
		return errors.Join(filelock.Unlock(lock), lock.Close())
	}, nil
}

// removeOwnedLock removes the lock file of base in root, whose lock the
// caller holds, then releases it. Removing it while held means no other
// Marasi can lock the file between the release and the removal. Windows
// cannot remove a file that is open, so there the lock file stays, which is
// harmless.
func removeOwnedLock(root *os.Root, base string, unlock func() error) error {
	_ = root.Remove(base + ".lock")
	return unlock()
}

// claim takes ownership of the entry's project for a rename, duplicate or
// delete, then checks that the file in root is still the one resolved and,
// when requireProject is set, that it is a Marasi project. The open project
// is ErrProjectIsOpen and a project another Marasi holds is
// ErrProjectAlreadyOpen. Releasing it removes the lock file if the claim
// created it.
func (lifecycle *ProjectLifecycle) claim(entry projectEntry, requireProject bool) (func() error, error) {
	if lifecycle.Path() == entry.project {
		return nil, fmt.Errorf("%w: %s", ErrProjectIsOpen, entry.project)
	}
	var unlock func() error
	var err error
	release := func() error { return unlock() }
	if entry.symlink {
		// The lock is the target's, which a link's rename or delete never
		// removes.
		unlock, err = lifecycle.lock(entry.project)
	} else {
		_, statErr := entry.root.Lstat(entry.base + ".lock")
		unlock, err = lockInRoot(entry.root, entry.base)
		if errors.Is(statErr, os.ErrNotExist) {
			release = func() error { return removeOwnedLock(entry.root, entry.base, unlock) }
		}
	}
	if errors.Is(err, ErrProjectAlreadyOpen) && lifecycle.Path() == entry.project {
		// This instance opened it after the check above.
		return nil, fmt.Errorf("%w: %s", ErrProjectIsOpen, entry.project)
	}
	if err != nil {
		return nil, err
	}
	if err := checkClaimedProject(entry, requireProject); err != nil {
		return nil, errors.Join(err, release())
	}
	return release, nil
}

// checkClaimedProject checks, with the project's lock held, that the entry's
// file is the one root holds and, when requireProject is set, that it is a
// Marasi project. The project is read through the file it opened, so the
// file checked is the file the action changes, whatever happens to the path.
func checkClaimedProject(entry projectEntry, requireProject bool) error {
	var file *os.File
	var err error
	if entry.symlink {
		if !requireProject {
			return nil
		}
		file, err = os.Open(entry.project)
	} else {
		file, err = entry.root.Open(entry.base)
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrProjectNotFound, entry.path())
	}
	if err != nil {
		return fmt.Errorf("checking project: %w", err)
	}
	defer file.Close()
	if !entry.symlink {
		opened, err := file.Stat()
		if err != nil {
			return fmt.Errorf("checking project: %w", err)
		}
		named, err := entry.root.Lstat(entry.base)
		if err != nil || !os.SameFile(opened, named) {
			return fmt.Errorf("%w: %s", ErrProjectChanged, entry.path())
		}
	}
	if !requireProject {
		return nil
	}
	isProject, err := db.IsMarasiProjectFile(file)
	if err != nil {
		return err
	}
	if !isProject {
		return fmt.Errorf("%w: %s", ErrNotAProject, entry.project)
	}
	return nil
}

// claimNew takes ownership of the project base a rename or duplicate will
// create in root, then checks that its name is still free, so neither
// another Marasi nor this one can open it half made. A project being opened
// there already is ErrProjectNameTaken.
func claimNew(root *os.Root, base string) (func() error, error) {
	name := strings.TrimSuffix(base, projectSuffix)
	if err := checkProjectNameFree(root, name); err != nil {
		return nil, err
	}
	unlock, err := lockInRoot(root, base)
	if errors.Is(err, ErrProjectAlreadyOpen) {
		return nil, fmt.Errorf("%w: %s", ErrProjectNameTaken, name)
	}
	if err != nil {
		return nil, err
	}
	if err := checkProjectNameFree(root, name); err != nil {
		return nil, errors.Join(err, removeOwnedLock(root, base, unlock))
	}
	return unlock, nil
}

// RenameProject renames the project at entry to newName in the same
// directory, with its -wal and -shm files. A symlinked project renames the
// link and leaves its target alone. It never replaces a file: each file is
// linked to its new name, which fails if the name exists, before the old
// name is removed. requireProject refuses a file that is not a Marasi
// project.
func (lifecycle *ProjectLifecycle) RenameProject(entry projectEntry, newName string, requireProject bool) (projectEntry, error) {
	unlock, err := lifecycle.claim(entry, requireProject)
	if err != nil {
		return projectEntry{}, err
	}
	root, newBase := entry.root, newName+projectSuffix
	renamed := projectEntry{dir: entry.dir, base: newBase, project: filepath.Join(entry.dir, newBase)}
	if entry.symlink {
		// The link's target, and so the files SQLite uses, do not move. The
		// target's lock keeps it from being opened while the link moves.
		defer unlock()
		if err := checkProjectNameFree(root, newName); err != nil {
			return projectEntry{}, err
		}
		target, err := root.Readlink(entry.base)
		if err != nil {
			return projectEntry{}, fmt.Errorf("reading project link: %w", err)
		}
		if err := root.Symlink(target, newBase); err != nil {
			return projectEntry{}, renameLinkError(err, newName)
		}
		if err := root.Remove(entry.base); err != nil {
			return projectEntry{}, errors.Join(fmt.Errorf("removing old project link: %w", err), root.Remove(newBase))
		}
		forgetPairCount(entry.project)
		renamed.project, renamed.symlink = entry.project, true
		return renamed, nil
	}

	unlockNew, err := claimNew(root, newBase)
	if err != nil {
		return projectEntry{}, errors.Join(err, unlock())
	}
	var linked []string
	for _, suffix := range append([]string{""}, projectSidecarSuffixes...) {
		if suffix != "" {
			if _, err := root.Lstat(entry.base + suffix); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err := root.Link(entry.base+suffix, newBase+suffix); err != nil {
			for _, name := range linked {
				_ = root.Remove(name)
			}
			return projectEntry{}, errors.Join(renameLinkError(err, newName), removeOwnedLock(root, newBase, unlockNew), unlock())
		}
		linked = append(linked, newBase+suffix)
	}
	// The sidecars go first, so an old name is never left with a -wal that
	// a new project of that name would read.
	var removeErr error
	for _, suffix := range append(projectSidecarSuffixes, "") {
		if err := root.Remove(entry.base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			removeErr = errors.Join(removeErr, fmt.Errorf("removing old project file: %w", err))
		}
	}
	forgetPairCount(entry.project)
	if removeErr != nil {
		// Both names may now hold the project, so it is not reported as
		// renamed.
		return projectEntry{}, errors.Join(removeErr, unlock(), unlockNew())
	}
	if entry.project != renamed.project {
		if projectID, idErr := db.ReadProjectID(renamed.project); idErr == nil && projectID != uuid.Nil {
			if store, storeErr := lifecycle.localStore.getIfExists(context.Background()); storeErr == nil && store != nil {
				if migErr := store.MigrateProjectActivationPath(context.Background(), entry.project, renamed.project, projectID.String()); migErr != nil && lifecycle.logger != nil {
					lifecycle.logger.Error("Failed to migrate project extension activations on rename", "old_path", entry.project, "new_path", renamed.project, "error", migErr)
				}
			}
		}
	}
	err = errors.Join(removeOwnedLock(root, entry.base, unlock), removeOwnedLock(root, newBase, unlockNew))
	return renamed, err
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
// its files. A symlinked project's copy is a regular file. requireProject
// refuses a file that is not a Marasi project.
//
// SQLite reads and writes by path, so the copy is made in a new directory,
// inside root, that only this process can write. The source is linked into
// it through root, with its -wal and -shm, so SQLite reads the checked file
// and shares its log and locks, and the copy is linked to its name through
// root. A path redirected while the copy is made names a directory without
// that new one, so SQLite finds nothing to read or write there. A symlinked
// project's target, outside root, is read by its path.
func (lifecycle *ProjectLifecycle) DuplicateProject(entry projectEntry, newName string, requireProject bool) (projectEntry, error) {
	unlock, err := lifecycle.claim(entry, requireProject)
	if err != nil {
		return projectEntry{}, err
	}
	defer unlock()
	root, newBase := entry.root, newName+projectSuffix
	unlockNew, err := claimNew(root, newBase)
	if err != nil {
		return projectEntry{}, err
	}
	staging := "." + newBase + ".copy-" + uuid.NewString()
	if err := root.Mkdir(staging, 0700); err != nil {
		return projectEntry{}, errors.Join(fmt.Errorf("creating project copy: %w", err), removeOwnedLock(root, newBase, unlockNew))
	}
	err = copyProjectInto(entry, staging, newBase)
	if err == nil {
		if err = root.Link(filepath.Join(staging, newBase), newBase); err != nil {
			err = renameLinkError(err, newName)
		}
	}
	err = errors.Join(err, root.RemoveAll(staging))
	if err != nil {
		return projectEntry{}, errors.Join(err, removeOwnedLock(root, newBase, unlockNew))
	}
	return projectEntry{dir: entry.dir, base: newBase, project: filepath.Join(entry.dir, newBase)}, removeOwnedLock(root, newBase, unlockNew)
}

// copyProjectInto snapshots the entry's project to newBase in staging, a
// directory in the entry's root.
func copyProjectInto(entry projectEntry, staging, newBase string) error {
	source := entry.project
	if !entry.symlink {
		const sourceBase = "source" + projectSuffix
		for _, suffix := range append([]string{""}, projectSidecarSuffixes...) {
			err := entry.root.Link(entry.base+suffix, filepath.Join(staging, sourceBase+suffix))
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("copying project: %w", err)
			}
		}
		source = filepath.Join(entry.dir, staging, sourceBase)
	}
	destination := filepath.Join(entry.dir, staging, newBase)
	if err := db.SnapshotProject(source, destination); errors.Is(err, domain.ErrNewerMarasi) {
		return fmt.Errorf("%s: %w", entry.project, err)
	} else if err != nil {
		return err
	}
	if _, err := db.ResetProjectID(destination); err != nil {
		return fmt.Errorf("copying project: %w", err)
	}
	return nil
}

// DeleteProject deletes the project at entry: its -wal and -shm files, then
// the file itself, then its lock file. A symlinked project deletes the link
// and leaves its target alone. requireProject refuses a file that is not a
// Marasi project.
func (lifecycle *ProjectLifecycle) DeleteProject(entry projectEntry, requireProject bool) error {
	unlock, err := lifecycle.claim(entry, requireProject)
	if err != nil {
		return err
	}
	root := entry.root
	if entry.symlink {
		defer unlock()
		if err := root.Remove(entry.base); err != nil {
			return fmt.Errorf("removing project link: %w", err)
		}
		return nil
	}
	// The sidecars go first, so the name is never left with a -wal that a
	// new project of that name would read.
	for _, suffix := range append(projectSidecarSuffixes, "") {
		if err := root.Remove(entry.base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Join(fmt.Errorf("removing project file: %w", err), unlock())
		}
	}
	forgetPairCount(entry.project)
	return removeOwnedLock(root, entry.base, unlock)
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
// takes a new name, which it returns cleaned. byPath reports that the
// project was addressed by path, which can name any file the instance's user
// can reach, so the action must check that it is a Marasi project. A name is
// confined to the projects directory, where a damaged project can still be
// renamed or deleted. The caller closes the entry.
func (s *Server) decodeProjectAction(r *http.Request, withNewName bool) (entry projectEntry, newName string, byPath bool, err error) {
	invalid := func(message string) (projectEntry, string, bool, error) {
		return projectEntry{}, "", false, errInvalidProjectAction{message: message}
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
	if withNewName {
		if body.NewName == nil {
			return invalid("new_name is required")
		}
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
	entry, err = resolveProjectEntry(path)
	return entry, newName, body.Path != nil, err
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
	case errors.Is(err, ErrProjectChanged):
		status, code = http.StatusConflict, "project_changed"
	case errors.Is(err, domain.ErrNewerMarasi):
		status, code = http.StatusConflict, "newer_marasi_required"
	}
	writeJSON(w, r, status, controlRefusalBody{Error: code, Message: err.Error()})
}

// projectDeleteInput is the body of POST /project/delete.
type projectDeleteInput struct {
	Name string `json:"name,omitempty" jsonschema:"name of the project, from project_list; pass either name or path"`
	Path string `json:"path,omitempty" jsonschema:"absolute path on the instance machine, ending in .marasi, of a project kept elsewhere"`
}

const refusesOpenProject = "refuses the open project"

// projectCopyInput is the body of POST /project/rename and
// POST /project/duplicate.
type projectCopyInput struct {
	projectDeleteInput
	NewName string `json:"new_name" jsonschema:"new name of the project, without a folder; it stays in the folder it is in"`
}

var _ = declareTool(routeTool[projectCopyInput, projectActionResult](toolSpec{
	name:           "project_rename",
	route:          "POST /project/rename",
	effect:         toolDestroys,
	noProjectToken: refusesOpenProject,
	description: `Rename a project that is not open. Returns its new name and path. ` +
		`The open project is refused with project_is_open: open another with project_open first. An existing project is never replaced, and names that differ only in case count as the same.`,
}))

var _ = declareTool(routeTool[projectCopyInput, projectActionResult](toolSpec{
	name:           "project_duplicate",
	route:          "POST /project/duplicate",
	effect:         toolChanges,
	noProjectToken: refusesOpenProject,
	description: `Copy a project that is not open to a new name in the same folder, for example to keep a backup or a template. Returns the copy's name and path. ` +
		`The open project is refused with project_is_open; copy that one with project_export and save_to, which does not close it.`,
}))

var _ = declareTool(routeTool[projectDeleteInput, projectActionResult](toolSpec{
	name:           "project_delete",
	route:          "POST /project/delete",
	effect:         toolDestroys,
	noProjectToken: refusesOpenProject,
	description: `Delete a project that is not open, for good: its captured traffic, findings and everything else in it. There is no undo and no confirmation, so be sure the user wants it gone. ` +
		`The open project is refused with project_is_open. When the project is a symlink, only the link is deleted.`,
}))

// projectExportInput is the query of GET /project/export.
type projectExportInput struct {
	saveToInput
	optionalProjectToken
}

var _ = declareTool(downloadTool[projectExportInput](toolSpec{
	name:  "project_export",
	route: "GET /project/export",
	description: `Export, back up or share the open project: a consistent .marasi snapshot, taken without closing it. ` +
		`Always pass save_to, an absolute path on the instance machine ending in .marasi. Without it the whole project comes back as base64, which can be gigabytes; leave it out only for a small project you must fetch from another machine. ` +
		`The file holds all captured traffic, credentials included. project_open can open it.`,
}, "project"+projectSuffix))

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

func (s *Server) serveProjectCopyOrMove(w http.ResponseWriter, r *http.Request, event string, act func(*ProjectLifecycle, projectEntry, string, bool) (projectEntry, error)) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	if s.projects == nil {
		writeProjectActionError(w, r, errors.New("project management not configured"))
		return
	}
	entry, newName, byPath, err := s.decodeProjectAction(r, true)
	if err != nil {
		writeProjectActionError(w, r, err)
		return
	}
	defer entry.close()
	result, err := act(s.projects, entry, newName, byPath)
	if err != nil {
		if result.base == "" {
			writeProjectActionError(w, r, err)
			return
		}
		// The new project is complete; only cleanup of the old one failed.
		s.projects.logError("Failed to clean up after a project "+strings.TrimPrefix(event, "project."), entry.path(), err)
	}
	s.events.publish(event, projectChangedEvent{
		Name: entry.name(), Project: entry.project,
		NewName: result.name(), NewProject: result.project,
	})
	writeJSON(w, r, http.StatusOK, projectActionResult{Name: result.name(), Project: result.project})
}

// serveProjectDelete serves POST /project/delete.
func (s *Server) serveProjectDelete(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	if s.projects == nil {
		writeProjectActionError(w, r, errors.New("project management not configured"))
		return
	}
	entry, _, byPath, err := s.decodeProjectAction(r, false)
	if err != nil {
		writeProjectActionError(w, r, err)
		return
	}
	defer entry.close()
	if err := s.projects.DeleteProject(entry, byPath); err != nil {
		writeProjectActionError(w, r, err)
		return
	}
	result := projectActionResult{Name: entry.name(), Project: entry.project}
	s.events.publish("project.deleted", result)
	writeJSON(w, r, http.StatusOK, result)
}

// serveProjectExport serves GET /project/export (admitted, read-only),
// writing a single-transaction consistent snapshot of the open project via
// VACUUM INTO a temporary file, streaming it as application/octet-stream, and
// deleting the temporary file immediately afterwards.
func (s *Server) serveProjectExport(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	if s.proxy == nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}
	repo, err := s.proxy.GetProjectRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}
	tempDir, err := os.MkdirTemp(s.exportTempDir, "marasi-export-*")
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}
	defer os.RemoveAll(tempDir)

	snapshotPath := filepath.Join(tempDir, "export"+projectSuffix)
	if err := repo.SnapshotTo(r.Context(), snapshotPath); err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}

	file, err := os.Open(snapshotPath)
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}
	// Close before os.RemoveAll(tempDir) runs (LIFO defer order).
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}

	projectPath := s.project
	if s.projects != nil {
		if openPath := s.projects.Path(); openPath != "" {
			projectPath = openPath
		}
	}
	filename := exportProjectFilename(projectPath)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", formatExportDisposition(filename))
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

func exportProjectFilename(projectPath string) string {
	base := filepath.Base(projectPath)
	if projectPath == "" || base == "." || base == string(filepath.Separator) || base == "" {
		return "project" + projectSuffix
	}
	if !strings.HasSuffix(base, projectSuffix) {
		return base + projectSuffix
	}
	return base
}

func formatExportDisposition(filename string) string {
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	if disposition == "" {
		return `attachment; filename="project` + projectSuffix + `"`
	}
	const prefix = "attachment; filename="
	if strings.HasPrefix(disposition, prefix) {
		value := strings.TrimPrefix(disposition, prefix)
		if !strings.HasPrefix(value, `"`) {
			return prefix + `"` + value + `"`
		}
	}
	return disposition
}
