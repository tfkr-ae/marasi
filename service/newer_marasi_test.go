package service

import (
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProjectMigratedByNewerMarasi(t *testing.T) {
	t.Parallel()
	server, lifecycle, projectsDir, current := newProjectManageServer(t)
	path := filepath.Join(projectsDir, "newer.marasi")
	if err := openProjectWithPairs(t, path, 1).Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO goose_db_version (version_id, is_applied) SELECT MAX(version_id) + 1, 1 FROM goose_db_version`); err != nil {
		t.Fatalf("recording a newer migration: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	for route, body := range map[string]string{
		"/project/open":      projectOpenBody(path),
		"/project/duplicate": fmt.Sprintf(`{"path":%q,"new_name":"copy"}`, path),
	} {
		response := requestControlAPI(server, http.MethodPost, route, body)
		assertControlRefusal(t, response, http.StatusConflict, "newer_marasi_required")
		if want := fmt.Sprintf("%q", path); !strings.Contains(response.Body.String(), want[1:len(want)-1]+": ") {
			t.Fatalf("\nwanted:\n%s to name %s\ngot:\n%s", route, path, response.Body.String())
		}
	}
	if lifecycle.Path() != current {
		t.Fatalf("\nwanted:\n%s still open\ngot:\n%s", current, lifecycle.Path())
	}
	names := slices.DeleteFunc(dirNames(t, projectsDir), func(name string) bool { return strings.HasSuffix(name, ".lock") })
	if !slices.Equal(names, []string{"newer.marasi"}) {
		t.Fatalf("\nwanted:\nonly newer.marasi\ngot:\n%v", names)
	}
}
