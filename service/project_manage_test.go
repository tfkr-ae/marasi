package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// openProjectWithPairs opens a project at path with db.New, as another
// program would without taking Marasi's project ownership, and captures
// pairs into it. While it stays open its pairs sit in its -wal.
func openProjectWithPairs(t *testing.T, path string, pairs int) *db.Repository {
	t.Helper()
	repository := openTestRepository(t, path)
	for range pairs {
		id := uuid.Must(uuid.NewV7())
		request := &domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: "marasi.app", Path: "/",
			Raw: []byte("GET / HTTP/1.1\r\nHost: marasi.app\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
		}
		if err := repository.InsertRequest(request); err != nil {
			t.Fatalf("inserting request: %v", err)
		}
		response := &domain.ProxyResponse{
			ID: id, Status: "OK", StatusCode: 200, ContentType: "text/plain", Length: "0",
			Raw: []byte{}, Metadata: map[string]any{}, RespondedAt: time.Now(),
		}
		if err := repository.InsertResponse(response); err != nil {
			t.Fatalf("inserting response: %v", err)
		}
	}
	return repository
}

// writeProjectWithPairs writes a closed project with pairs at path.
func writeProjectWithPairs(t *testing.T, path string, pairs int) {
	t.Helper()
	if err := openProjectWithPairs(t, path, pairs).Close(); err != nil {
		t.Fatal(err)
	}
}

// writeCrashedProject writes a project at path as a crash leaves one: its
// latest pairs only in its -wal, beside a -shm. It copies the files of a
// project that is still open, so the -wal holds committed pairs that no
// checkpoint has moved into the file.
func writeCrashedProject(t *testing.T, path string, pairs int) {
	t.Helper()
	live := filepath.Join(t.TempDir(), "live.marasi")
	repository := openProjectWithPairs(t, live, pairs)
	defer repository.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		body, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("\nwanted:\na -wal with frames\ngot:\n%v, %v", info, err)
	}
}

// pairsInProject opens the project at path and returns its dashboard pair
// count, which shows the project is a valid database Marasi can open.
func pairsInProject(t *testing.T, path string) int {
	t.Helper()
	repository := openTestRepository(t, path)
	defer repository.Close()
	counts, err := repository.DashboardCounts()
	if err != nil {
		t.Fatal(err)
	}
	return counts.Pairs
}

// projectIDInProject opens the project at path and returns its persistent project_id.
func projectIDInProject(t *testing.T, path string) uuid.UUID {
	t.Helper()
	repository := openTestRepository(t, path)
	defer repository.Close()
	id, err := repository.GetProjectID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// newProjectManageServer is newProjectOpenServer with its projects
// directory created. It returns the server, the projects directory and the
// open project, which is outside the projects directory.
func newProjectManageServer(t *testing.T) (*Server, *ProjectLifecycle, string, string) {
	t.Helper()
	server, lifecycle, configDir, current := newProjectOpenServer(t)
	if err := CreateProjectsDir(configDir); err != nil {
		t.Fatal(err)
	}
	projectsDir, err := filepath.EvalSymlinks(ProjectsDir(configDir))
	if err != nil {
		t.Fatal(err)
	}
	return server, lifecycle, projectsDir, current
}

// dirNames lists the file names in dir, sorted.
func dirNames(t *testing.T, dir string) []string {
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

// nextProjectEvent returns the next event subscriber receives, failing after a
// second.
func nextProjectEvent(t *testing.T, subscriber *eventSubscriber) serviceEvent {
	t.Helper()
	select {
	case event := <-subscriber.events:
		return event
	case <-time.After(time.Second):
		t.Fatal("\nwanted:\nan event\ngot:\nnone")
		return serviceEvent{}
	}
}

func TestProjectRename(t *testing.T) {
	t.Parallel()

	t.Run("should rename a project with its -wal and -shm files and announce it", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		writeCrashedProject(t, filepath.Join(projectsDir, "alpha.marasi"), 5)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/project/rename", `{"name":"alpha","new_name":" beta.marasi "}`)
		beta := filepath.Join(projectsDir, "beta.marasi")
		if want := fmt.Sprintf("{\"name\":\"beta\",\"project\":%q}\n", beta); response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"beta.marasi", "beta.marasi-shm", "beta.marasi-wal"}) {
			t.Fatalf("\nwanted:\nbeta's files only\ngot:\n%v", names)
		}
		event := nextProjectEvent(t, subscriber)
		wantEvent := fmt.Sprintf(`{"name":"alpha","project":%q,"new_name":"beta","new_project":%q}`, filepath.Join(projectsDir, "alpha.marasi"), beta)
		if event.name != "project.renamed" || string(event.data) != wantEvent {
			t.Fatalf("\nwanted:\nproject.renamed %s\ngot:\n%s %s", wantEvent, event.name, event.data)
		}
		// The pairs only in the -wal moved with the file.
		if pairs := pairsInProject(t, beta); pairs != 5 {
			t.Fatalf("\nwanted:\n5 pairs\ngot:\n%d", pairs)
		}
	})

	t.Run("should rename a project addressed by path outside the projects directory", func(t *testing.T) {
		server, _, _, _ := newProjectManageServer(t)
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeProjectWithPairs(t, filepath.Join(dir, "old.marasi"), 2)

		response := requestControlAPI(server, http.MethodPost, "/project/rename", fmt.Sprintf(`{"path":%q,"new_name":"new"}`, filepath.Join(dir, "old.marasi")))
		if want := fmt.Sprintf("{\"name\":\"new\",\"project\":%q}\n", filepath.Join(dir, "new.marasi")); response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		if names := dirNames(t, dir); !slices.Equal(names, []string{"new.marasi"}) {
			t.Fatalf("\nwanted:\n[new.marasi]\ngot:\n%v", names)
		}
	})

	t.Run("should rename a symlinked project's link and leave its target alone", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		targetDir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(targetDir, "target.marasi")
		writeProjectWithPairs(t, target, 1)
		if err := os.Symlink(target, filepath.Join(projectsDir, "alias.marasi")); err != nil {
			t.Skipf("creating symlink: %v", err)
		}

		response := requestControlAPI(server, http.MethodPost, "/project/rename", `{"name":"alias","new_name":"renamed"}`)
		if want := fmt.Sprintf("{\"name\":\"renamed\",\"project\":%q}\n", target); response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		if link, err := os.Readlink(filepath.Join(projectsDir, "renamed.marasi")); err != nil || link != target {
			t.Fatalf("\nwanted:\na link to %s\ngot:\n%q, %v", target, link, err)
		}
		if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"renamed.marasi"}) {
			t.Fatalf("\nwanted:\n[renamed.marasi]\ngot:\n%v", names)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("\nwanted:\nthe target kept\ngot:\n%v", err)
		}
	})

	t.Run("should preserve project_id unchanged across rename", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		alpha := filepath.Join(projectsDir, "alpha.marasi")
		writeProjectWithPairs(t, alpha, 1)
		wantID := projectIDInProject(t, alpha)

		response := requestControlAPI(server, http.MethodPost, "/project/rename", `{"name":"alpha","new_name":"beta"}`)
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		beta := filepath.Join(projectsDir, "beta.marasi")
		if gotID := projectIDInProject(t, beta); gotID != wantID {
			t.Fatalf("\nwanted:\nproject_id %s preserved\ngot:\n%s", wantID, gotID)
		}
	})
}

func TestProjectDuplicate(t *testing.T) {
	t.Parallel()

	t.Run("should copy a project whose pairs are in a live -wal into a project that opens", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		source := filepath.Join(projectsDir, "source.marasi")
		// Another program has the source open, so its pairs are in its -wal.
		live := openProjectWithPairs(t, source, 7)
		defer live.Close()
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/project/duplicate", `{"name":"source","new_name":"copy"}`)
		duplicate := filepath.Join(projectsDir, "copy.marasi")
		if want := fmt.Sprintf("{\"name\":\"copy\",\"project\":%q}\n", duplicate); response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"copy.marasi", "source.marasi", "source.marasi-shm", "source.marasi-wal"}) {
			t.Fatalf("\nwanted:\nthe copy beside the untouched source\ngot:\n%v", names)
		}
		event := nextProjectEvent(t, subscriber)
		wantEvent := fmt.Sprintf(`{"name":"source","project":%q,"new_name":"copy","new_project":%q}`, source, duplicate)
		if event.name != "project.duplicated" || string(event.data) != wantEvent {
			t.Fatalf("\nwanted:\nproject.duplicated %s\ngot:\n%s %s", wantEvent, event.name, event.data)
		}
		if pairs := pairsInProject(t, duplicate); pairs != 7 {
			t.Fatalf("\nwanted:\n7 pairs\ngot:\n%d", pairs)
		}
	})

	t.Run("should copy a symlinked project's target into a regular file", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		target := filepath.Join(t.TempDir(), "target.marasi")
		writeProjectWithPairs(t, target, 3)
		if err := os.Symlink(target, filepath.Join(projectsDir, "alias.marasi")); err != nil {
			t.Skipf("creating symlink: %v", err)
		}

		response := requestControlAPI(server, http.MethodPost, "/project/duplicate", `{"name":"alias","new_name":"copy"}`)
		duplicate := filepath.Join(projectsDir, "copy.marasi")
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		if info, err := os.Lstat(duplicate); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("\nwanted:\na regular file\ngot:\n%v, %v", info, err)
		}
		if pairs := pairsInProject(t, duplicate); pairs != 3 {
			t.Fatalf("\nwanted:\n3 pairs\ngot:\n%d", pairs)
		}
	})

	t.Run("should mint a fresh project_id in the duplicated project", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		source := filepath.Join(projectsDir, "source.marasi")
		writeProjectWithPairs(t, source, 2)
		sourceID := projectIDInProject(t, source)

		response := requestControlAPI(server, http.MethodPost, "/project/duplicate", `{"name":"source","new_name":"copy"}`)
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		duplicate := filepath.Join(projectsDir, "copy.marasi")
		if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"copy.marasi", "source.marasi"}) {
			t.Fatalf("\nwanted:\nno sidecar files beside duplicate\ngot:\n%v", names)
		}
		duplicateID := projectIDInProject(t, duplicate)
		if duplicateID == uuid.Nil || duplicateID.Version() != 7 || duplicateID == sourceID {
			t.Fatalf("\nwanted:\nfresh UUIDv7 distinct from source %s\ngot:\n%s (version %d)", sourceID, duplicateID, duplicateID.Version())
		}
		if afterSourceID := projectIDInProject(t, source); afterSourceID != sourceID {
			t.Fatalf("\nwanted:\nsource project_id %s unchanged\ngot:\n%s", sourceID, afterSourceID)
		}
	})
}

func TestProjectDelete(t *testing.T) {
	t.Parallel()

	t.Run("should delete a project with its -wal, -shm and lock files and announce it", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		doomed := filepath.Join(projectsDir, "doomed.marasi")
		writeCrashedProject(t, doomed, 2)
		if err := os.WriteFile(doomed+".lock", nil, 0600); err != nil {
			t.Fatal(err)
		}
		writeProjectWithPairs(t, filepath.Join(projectsDir, "kept.marasi"), 1)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/project/delete", `{"name":"doomed"}`)
		want := fmt.Sprintf("{\"name\":\"doomed\",\"project\":%q}\n", doomed)
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"kept.marasi"}) {
			t.Fatalf("\nwanted:\n[kept.marasi]\ngot:\n%v", names)
		}
		event := nextProjectEvent(t, subscriber)
		if event.name != "project.deleted" || string(event.data)+"\n" != want {
			t.Fatalf("\nwanted:\nproject.deleted %s\ngot:\n%s %s", want, event.name, event.data)
		}
	})

	t.Run("should delete a damaged project addressed by name in the projects directory", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		if err := os.WriteFile(filepath.Join(projectsDir, "damaged.marasi"), []byte("not a database"), 0600); err != nil {
			t.Fatal(err)
		}

		response := requestControlAPI(server, http.MethodPost, "/project/delete", `{"name":"damaged"}`)
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		if names := dirNames(t, projectsDir); len(names) != 0 {
			t.Fatalf("\nwanted:\nno files\ngot:\n%v", names)
		}
	})

	t.Run("should delete a symlinked project's link and leave its target alone", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		target := filepath.Join(t.TempDir(), "target.marasi")
		writeProjectWithPairs(t, target, 1)
		if err := os.Symlink(target, filepath.Join(projectsDir, "alias.marasi")); err != nil {
			t.Skipf("creating symlink: %v", err)
		}

		response := requestControlAPI(server, http.MethodPost, "/project/delete", `{"name":"alias"}`)
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		if names := dirNames(t, projectsDir); len(names) != 0 {
			t.Fatalf("\nwanted:\nno files\ngot:\n%v", names)
		}
		if pairs := pairsInProject(t, target); pairs != 1 {
			t.Fatalf("\nwanted:\nthe target kept with 1 pair\ngot:\n%d", pairs)
		}
	})
}

func TestProjectActionRefusals(t *testing.T) {
	t.Parallel()
	actions := []struct {
		route   string
		newName string
	}{
		{route: "/project/rename", newName: "fresh"},
		{route: "/project/duplicate", newName: "fresh"},
		{route: "/project/delete"},
	}
	body := func(address, newName string) string {
		if newName == "" {
			return "{" + address + "}"
		}
		return fmt.Sprintf(`{%s,"new_name":%q}`, address, newName)
	}
	for _, action := range actions {
		t.Run(action.route, func(t *testing.T) {
			t.Parallel()
			t.Run("should refuse the open project", func(t *testing.T) {
				t.Parallel()
				server, lifecycle, _, current := newProjectManageServer(t)
				response := requestControlAPI(server, http.MethodPost, action.route, body(fmt.Sprintf(`"path":%q`, current), action.newName))
				assertControlRefusal(t, response, http.StatusConflict, "project_is_open")
				if lifecycle.Path() != current {
					t.Fatalf("\nwanted:\n%s still open\ngot:\n%s", current, lifecycle.Path())
				}
				if _, err := os.Stat(current); err != nil {
					t.Fatalf("\nwanted:\nthe open project kept\ngot:\n%v", err)
				}
			})

			t.Run("should refuse a project another Marasi holds", func(t *testing.T) {
				t.Parallel()
				server, _, projectsDir, _ := newProjectManageServer(t)
				held := filepath.Join(projectsDir, "held.marasi")
				writeProjectWithPairs(t, held, 1)
				unlock, err := acquireProjectOwnership(held)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				response := requestControlAPI(server, http.MethodPost, action.route, body(`"name":"held"`, action.newName))
				assertControlRefusal(t, response, http.StatusConflict, "project_already_open")
				if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"held.marasi", "held.marasi.lock"}) {
					t.Fatalf("\nwanted:\nthe held project untouched\ngot:\n%v", names)
				}
			})

			t.Run("should refuse a file addressed by path that is not a Marasi project", func(t *testing.T) {
				t.Parallel()
				server, _, _, _ := newProjectManageServer(t)
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"text.marasi", "empty.marasi"} {
					content := []byte("keep")
					if name == "empty.marasi" {
						content = nil
					}
					path := filepath.Join(dir, name)
					if err := os.WriteFile(path, content, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path+"-wal", []byte("keep"), 0600); err != nil {
						t.Fatal(err)
					}
					response := requestControlAPI(server, http.MethodPost, action.route, body(fmt.Sprintf(`"path":%q`, path), action.newName))
					assertControlRefusal(t, response, http.StatusConflict, "not_a_project")
				}
				if names := dirNames(t, dir); !slices.Equal(names, []string{"empty.marasi", "empty.marasi-wal", "text.marasi", "text.marasi-wal"}) {
					t.Fatalf("\nwanted:\nthe files untouched\ngot:\n%v", names)
				}
			})

			t.Run("should refuse a missing project", func(t *testing.T) {
				t.Parallel()
				server, _, projectsDir, _ := newProjectManageServer(t)
				response := requestControlAPI(server, http.MethodPost, action.route, body(`"name":"missing"`, action.newName))
				assertControlRefusal(t, response, http.StatusNotFound, "project_not_found")
				response = requestControlAPI(server, http.MethodPost, action.route, body(fmt.Sprintf(`"path":%q`, filepath.Join(t.TempDir(), "missing.marasi")), action.newName))
				assertControlRefusal(t, response, http.StatusNotFound, "project_not_found")
				if err := os.Mkdir(filepath.Join(projectsDir, "dir.marasi"), 0700); err != nil {
					t.Fatal(err)
				}
				response = requestControlAPI(server, http.MethodPost, action.route, body(`"name":"dir"`, action.newName))
				assertControlRefusal(t, response, http.StatusNotFound, "project_not_found")
			})

			invalid := []struct{ name, body string }{
				{name: "malformed JSON", body: "{"},
				{name: "empty body", body: ""},
				{name: "trailing JSON", body: body(`"name":"alpha"`, action.newName) + " {}"},
				{name: "unknown field", body: `{"name":"alpha","file":"x"}`},
				{name: "neither name nor path", body: "{}"},
				{name: "both name and path", body: fmt.Sprintf(`{"name":"alpha","path":%q}`, filepath.Join(os.TempDir(), "alpha.marasi"))},
				{name: "invalid name", body: body(`"name":"../alpha"`, action.newName)},
				{name: "relative path", body: body(`"path":"alpha.marasi"`, action.newName)},
				{name: "path without the suffix", body: body(fmt.Sprintf(`"path":%q`, filepath.Join(os.TempDir(), "alpha")), action.newName)},
			}
			if action.newName == "" {
				invalid = append(invalid, struct{ name, body string }{name: "a new name", body: `{"name":"alpha","new_name":"beta"}`})
			} else {
				for _, newName := range []string{"", "  ", "a/b", "..", "x.marasi.marasi", `a\b`} {
					invalid = append(invalid, struct{ name, body string }{name: fmt.Sprintf("new name %q", newName), body: body(`"name":"alpha"`, newName)})
				}
				invalid = append(invalid, struct{ name, body string }{name: "no new name", body: `{"name":"alpha"}`})
			}
			for _, test := range invalid {
				t.Run("should refuse "+test.name, func(t *testing.T) {
					t.Parallel()
					server, _, projectsDir, _ := newProjectManageServer(t)
					writeProjectWithPairs(t, filepath.Join(projectsDir, "alpha.marasi"), 0)
					response := requestControlAPI(server, http.MethodPost, action.route, test.body)
					assertControlRefusal(t, response, http.StatusBadRequest, "invalid_project_request")
					if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"alpha.marasi"}) {
						t.Fatalf("\nwanted:\nalpha untouched\ngot:\n%v", names)
					}
				})
			}

			t.Run("should allow only POST", func(t *testing.T) {
				t.Parallel()
				server, _, _, _ := newProjectManageServer(t)
				response := requestControlAPI(server, http.MethodGet, action.route, "")
				if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodPost {
					t.Fatalf("\nwanted:\n405 Allow: POST\ngot:\n%d %q", response.Code, response.Header().Get("Allow"))
				}
			})
		})
	}

	for _, route := range []string{"/project/rename", "/project/duplicate"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			// Each taken name differs from a file only in case, or is a
			// -wal, -shm or -journal file left without its project.
			for _, existing := range []string{"Taken.marasi", "taken.marasi-wal", "TAKEN.marasi-shm", "taken.marasi-journal", "alpha.marasi"} {
				t.Run("should refuse a name taken by "+existing, func(t *testing.T) {
					t.Parallel()
					server, _, projectsDir, _ := newProjectManageServer(t)
					writeProjectWithPairs(t, filepath.Join(projectsDir, "alpha.marasi"), 0)
					takenPath := filepath.Join(projectsDir, existing)
					if existing != "alpha.marasi" {
						if err := os.WriteFile(takenPath, []byte("keep"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					before := dirNames(t, projectsDir)
					newName := "taken"
					if existing == "alpha.marasi" {
						newName = "ALPHA"
					}

					response := requestControlAPI(server, http.MethodPost, route, fmt.Sprintf(`{"name":"alpha","new_name":%q}`, newName))
					assertControlRefusal(t, response, http.StatusConflict, "project_name_taken")
					if after := dirNames(t, projectsDir); !slices.Equal(before, after) {
						t.Fatalf("\nwanted:\n%v\ngot:\n%v", before, after)
					}
					if existing != "alpha.marasi" {
						if body, err := os.ReadFile(takenPath); err != nil || string(body) != "keep" {
							t.Fatalf("\nwanted:\nkeep\ngot:\n%q, %v", body, err)
						}
					}
				})
			}

			t.Run("should refuse a name a project is being opened under", func(t *testing.T) {
				t.Parallel()
				server, _, projectsDir, _ := newProjectManageServer(t)
				writeProjectWithPairs(t, filepath.Join(projectsDir, "alpha.marasi"), 0)
				unlock, err := acquireProjectOwnership(filepath.Join(projectsDir, "opening.marasi"))
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()

				response := requestControlAPI(server, http.MethodPost, route, `{"name":"alpha","new_name":"opening"}`)
				assertControlRefusal(t, response, http.StatusConflict, "project_name_taken")
				if names := dirNames(t, projectsDir); !slices.Equal(names, []string{"alpha.marasi", "opening.marasi.lock"}) {
					t.Fatalf("\nwanted:\nalpha untouched\ngot:\n%v", names)
				}
			})
		})
	}
}

func TestListProjectsPairs(t *testing.T) {
	t.Parallel()

	t.Run("should carry each project's pair count, null for one that cannot be read", func(t *testing.T) {
		configDir := t.TempDir()
		if err := CreateProjectsDir(configDir); err != nil {
			t.Fatal(err)
		}
		projectsDir := ProjectsDir(configDir)
		writeProjectWithPairs(t, filepath.Join(projectsDir, "closed.marasi"), 3)
		// Another Marasi holds this one and is writing to its -wal.
		held := filepath.Join(projectsDir, "held.marasi")
		live := openProjectWithPairs(t, held, 4)
		defer live.Close()
		unlock, err := acquireProjectOwnership(held)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := os.WriteFile(filepath.Join(projectsDir, "text.marasi"), []byte("not a database"), 0600); err != nil {
			t.Fatal(err)
		}
		writeProjectWithPairs(t, filepath.Join(projectsDir, "empty.marasi"), 0)
		before := dirNames(t, projectsDir)

		items, err := ListProjects(configDir)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, item := range items {
			body, err := json.Marshal(item.Pairs)
			if err != nil {
				t.Fatal(err)
			}
			got[item.Name] = string(body)
		}
		want := map[string]string{"closed": "3", "held": "4", "text": "null", "empty": "0"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		// Counting created no -wal, -shm or lock file and left the held
		// project's ownership alone.
		if after := dirNames(t, projectsDir); !slices.Equal(before, after) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", before, after)
		}
		if _, err := acquireProjectOwnership(filepath.Join(projectsDir, "held.marasi")); err == nil {
			t.Fatal("\nwanted:\nthe held project still held\ngot:\nits ownership free")
		}
	})

	t.Run("should count again once a project's files change", func(t *testing.T) {
		configDir := t.TempDir()
		if err := CreateProjectsDir(configDir); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(ProjectsDir(configDir), "growing.marasi")
		live := openProjectWithPairs(t, path, 1)
		defer live.Close()
		countOf := func() string {
			t.Helper()
			items, err := ListProjects(configDir)
			if err != nil || len(items) != 1 || items[0].Pairs == nil {
				t.Fatalf("\nwanted:\none counted project\ngot:\n%v, %v", items, err)
			}
			return fmt.Sprint(*items[0].Pairs)
		}
		if got := countOf(); got != "1" {
			t.Fatalf("\nwanted:\n1\ngot:\n%s", got)
		}
		captureMore := openProjectWithPairs(t, path, 2)
		if err := captureMore.Close(); err != nil {
			t.Fatal(err)
		}
		if got := countOf(); got != "3" {
			t.Fatalf("\nwanted:\n3\ngot:\n%s", got)
		}
	})

	t.Run("should list the pair count from GET /project/list", func(t *testing.T) {
		server, _, projectsDir, _ := newProjectManageServer(t)
		writeProjectWithPairs(t, filepath.Join(projectsDir, "listed.marasi"), 2)

		response := requestControlAPI(server, http.MethodGet, "/project/list", "")
		var list ProjectList
		if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil || response.Code != http.StatusOK || len(list.Items) != 1 || list.Items[0].Pairs == nil || *list.Items[0].Pairs != 2 {
			t.Fatalf("\nwanted:\n200 with listed at 2 pairs\ngot:\n%d %s", response.Code, response.Body.String())
		}
	})
}

// swapDirForSymlink replaces dir with a symlink to target, as an attacker who
// can write dir's parent could between a check and an action, and returns
// where dir's files went.
func swapDirForSymlink(t *testing.T, dir, target string) string {
	t.Helper()
	moved := dir + "-moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Skipf("creating symlink: %v", err)
	}
	return moved
}

func TestProjectActionsStayInTheCheckedDirectory(t *testing.T) {
	t.Parallel()

	type setup struct {
		lifecycle     *ProjectLifecycle
		entry         projectEntry
		victim, moved string
		victimBefore  []string
	}
	// prepare resolves a real project in an attacker's directory by path,
	// then swaps that directory for a symlink to a victim directory holding
	// a file of the same name that is not a project.
	prepare := func(t *testing.T) setup {
		t.Helper()
		_, lifecycle, _, _ := newProjectManageServer(t)
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		attacker := filepath.Join(base, "attacker")
		victim := filepath.Join(base, "victim")
		for _, dir := range []string{attacker, victim} {
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		writeProjectWithPairs(t, filepath.Join(attacker, "x.marasi"), 2)
		for _, name := range []string{"x.marasi", "x.marasi-wal", "x.marasi.lock"} {
			if err := os.WriteFile(filepath.Join(victim, name), []byte("victim's"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		entry, err := resolveProjectEntry(filepath.Join(attacker, "x.marasi"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		moved := swapDirForSymlink(t, attacker, victim)
		return setup{lifecycle: lifecycle, entry: entry, victim: victim, moved: moved, victimBefore: dirNames(t, victim)}
	}
	assertVictimUntouched := func(t *testing.T, s setup) {
		t.Helper()
		if names := dirNames(t, s.victim); !slices.Equal(names, s.victimBefore) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", s.victimBefore, names)
		}
		for _, name := range s.victimBefore {
			if body, err := os.ReadFile(filepath.Join(s.victim, name)); err != nil || string(body) != "victim's" {
				t.Fatalf("\nwanted:\n%s unchanged\ngot:\n%q, %v", name, body, err)
			}
		}
	}

	t.Run("should delete the checked project, not the file the path now names", func(t *testing.T) {
		s := prepare(t)
		if err := s.lifecycle.DeleteProject(s.entry, true); err != nil {
			t.Fatal(err)
		}
		assertVictimUntouched(t, s)
		if names := dirNames(t, s.moved); len(names) != 0 {
			t.Fatalf("\nwanted:\nthe checked project deleted\ngot:\n%v", names)
		}
	})

	t.Run("should rename the checked project, not the file the path now names", func(t *testing.T) {
		s := prepare(t)
		if _, err := s.lifecycle.RenameProject(s.entry, "y", true); err != nil {
			t.Fatal(err)
		}
		assertVictimUntouched(t, s)
		if names := dirNames(t, s.moved); !slices.Equal(names, []string{"y.marasi"}) {
			t.Fatalf("\nwanted:\n[y.marasi]\ngot:\n%v", names)
		}
	})

	t.Run("should copy nothing into or out of the directory the path now names", func(t *testing.T) {
		s := prepare(t)
		// SQLite reads and writes through a staging directory made in root,
		// which the swapped path does not reach, so the copy fails safe.
		if _, err := s.lifecycle.DuplicateProject(s.entry, "y", true); err == nil {
			t.Fatal("\nwanted:\nan error\ngot:\n<nil>")
		}
		assertVictimUntouched(t, s)
		if names := dirNames(t, s.moved); !slices.Equal(names, []string{"x.marasi"}) {
			t.Fatalf("\nwanted:\n[x.marasi], with no staging left\ngot:\n%v", names)
		}
	})

	t.Run("should refuse a project file replaced by one that is not a project after it was resolved", func(t *testing.T) {
		_, lifecycle, _, _ := newProjectManageServer(t)
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "x.marasi")
		writeProjectWithPairs(t, path, 1)
		entry, err := resolveProjectEntry(path)
		if err != nil {
			t.Fatal(err)
		}
		defer entry.close()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("not a project"), 0600); err != nil {
			t.Fatal(err)
		}

		if err := lifecycle.DeleteProject(entry, true); !errors.Is(err, ErrNotAProject) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrNotAProject, err)
		}
		if body, err := os.ReadFile(path); err != nil || string(body) != "not a project" {
			t.Fatalf("\nwanted:\nthe file kept\ngot:\n%q, %v", body, err)
		}
	})
}
