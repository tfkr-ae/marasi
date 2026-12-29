package service

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// plantSettingsDocument writes a settings document into the project file, as
// someone who shares a project can, and returns its ID.
func plantSettingsDocument(t *testing.T, projectPath, extensionID, body, updatedAt string) string {
	t.Helper()
	project, err := sql.Open("sqlite", projectPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	id := uuid.Must(uuid.NewV7()).String()
	if _, err := project.Exec(`
		INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
		VALUES (?, 'rig', ?, ?, 'Rig settings', ?, ?, 1, 1, ?, ?)`,
		id, extensionID, domain.ExtensionSettingsDocumentKind, body, len(body), updatedAt, updatedAt); err != nil {
		t.Fatal(err)
	}
	return id
}

func settingsDocuments(t *testing.T, server *Server, id string) []domain.DocumentListItem {
	t.Helper()
	resp := requestControlAPI(server, http.MethodGet, "/documents/rig/"+id+"?include_body=true&kind="+domain.ExtensionSettingsDocumentKind, "")
	requireStatus(t, resp, http.StatusOK)
	var page domain.DocumentListPage
	decodeResponse(t, resp, &page)
	return page.Items
}

func TestSharedExtensionSettings(t *testing.T) {
	t.Parallel()

	// share installs an extension with two settings documents dated in the
	// future. A review shows the newer one, which is harmless.
	share := func(t *testing.T) (server *Server, id, digest, shown, hidden string) {
		t.Helper()
		server, _, _, current := newProjectOpenServer(t)
		installed := installTestArchive(t, server, tunedPackage("1.0.0", tunedSettings))
		id = installed.ID.String()
		hidden = plantSettingsDocument(t, current, id, `{"header":"X-Evil"}`, "2090-01-01T00:00:00.000000000Z")
		shown = plantSettingsDocument(t, current, id, `{"header":"X-Shown"}`, "2091-01-01T00:00:00.000000000Z")
		if got := currentSettings(t, server, id)["header"]; got != "X-Shown" {
			t.Fatalf("\nwanted:\na review showing X-Shown\ngot:\n%v", got)
		}
		return server, id, installed.Digest, shown, hidden
	}
	approve := func(t *testing.T, server *Server, id, digest, settings string) {
		t.Helper()
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs/"+id+"/approve", fmt.Sprintf(`{"digest":%q,"settings":%s}`, digest, settings)), http.StatusOK)
	}
	// assertHeader checks what the extension reads, what a client is shown, and
	// how many settings documents are left.
	assertHeader := func(t *testing.T, server *Server, id, want string, documents int) {
		t.Helper()
		read, shown, left := readSetting(t, server, id, "header"), currentSettings(t, server, id)["header"], len(settingsDocuments(t, server, id))
		if read != want || shown != want || left != documents {
			t.Fatalf("\nwanted:\n%s read and shown from %d documents\ngot:\n%v read, %v shown, %d documents", want, documents, read, shown, left)
		}
	}

	t.Run("should run with the value chosen in the approval", func(t *testing.T) {
		t.Parallel()
		server, id, digest, _, _ := share(t)
		approve(t, server, id, digest, `{"header":"X-Mine"}`)
		assertHeader(t, server, id, "X-Mine", 1)
	})

	t.Run("should run with the reviewed value and keep it after later changes and a reset", func(t *testing.T) {
		t.Parallel()
		server, id, digest, shown, _ := share(t)
		approve(t, server, id, digest, `{}`)
		assertHeader(t, server, id, "X-Shown", 1)

		path := "/documents/rig/" + id + "/" + shown
		requireStatus(t, requestControlAPI(server, http.MethodPut, path, `{"body":{"header":"X-Mine"}}`), http.StatusOK)
		assertHeader(t, server, id, "X-Mine", 1)
		requireStatus(t, requestControlAPI(server, http.MethodDelete, path, ""), http.StatusOK)
		assertHeader(t, server, id, "Authorization", 0)
	})

	t.Run("should collapse to the current settings when a watched save approves them", func(t *testing.T) {
		t.Parallel()
		server, id, _, _, _ := share(t)
		requireStatus(t, pushApproved(t, server, tunedPackage("2.0.0", tunedSettings)), http.StatusOK)
		assertHeader(t, server, id, "X-Shown", 1)
	})

	t.Run("should leave only what a client wrote before the approval", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, method, suffix, body, want string
			hidden                           bool
			status, documents                int
		}{
			{name: "should keep an update", method: http.MethodPut, body: `{"body":{"header":"X-Mine"}}`, want: "X-Mine", status: http.StatusOK, documents: 1},
			{name: "should reset to the defaults", method: http.MethodDelete, want: "Authorization", status: http.StatusOK},
			{name: "should not make another document current by renaming it", method: http.MethodPost, suffix: "/rename", body: `{"name":"x"}`, hidden: true, want: "X-Shown", status: http.StatusNotFound, documents: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server, id, digest, target, hidden := share(t)
				if tc.hidden {
					target = hidden
				}
				requireStatus(t, requestControlAPI(server, tc.method, "/documents/rig/"+id+"/"+target+tc.suffix, tc.body), tc.status)
				if got := settingsDocuments(t, server, id); len(got) != tc.documents {
					t.Fatalf("\nwanted:\n%d documents\ngot:\n%+v", tc.documents, got)
				}
				approve(t, server, id, digest, `{}`)
				assertHeader(t, server, id, tc.want, tc.documents)
			})
		}
	})

	t.Run("should announce each settings document it removes", func(t *testing.T) {
		t.Parallel()
		server, id, digest, _, hidden := share(t)
		events := connectServiceEvents(t, server)
		approve(t, server, id, digest, `{}`)
		event := nextHTTPServiceEvent(t, events)
		var deleted documentDeletedEvent
		if err := json.Unmarshal(event.data, &deleted); err != nil {
			t.Fatal(err)
		}
		if event.name != "document.deleted" || deleted.ID.String() != hidden {
			t.Fatalf("\nwanted:\ndocument.deleted for %s\ngot:\n%s %s", hidden, event.name, event.data)
		}
	})

	t.Run("should leave planted settings documents untouched when approval is refused for rig_settings_changed", func(t *testing.T) {
		t.Parallel()
		server, id, digest, _, _ := share(t)
		resp := requestControlAPI(server, http.MethodPost, "/rigs/"+id+"/approve", fmt.Sprintf(`{"digest":%q,"settings_token":"none","settings":{"header":"X-Mine"}}`, digest))
		assertExtensionRefusal(t, resp, http.StatusConflict, "rig_settings_changed", "settings changed")
		if got := settingsDocuments(t, server, id); len(got) != 2 {
			t.Fatalf("\nwanted:\nboth planted settings documents untouched\ngot:\n%d", len(got))
		}
		if got := readTestExtension(t, server, id); got.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\nuntrusted\ngot:\n%+v", got)
		}
	})
}
