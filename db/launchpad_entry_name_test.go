package db

import (
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// entryNames reads the launchpad's entry names by pair id.
func entryNames(t *testing.T, repo *Repository, launchpadID uuid.UUID) map[uuid.UUID]string {
	t.Helper()
	entries, _, err := repo.GetLaunchpadRequests(launchpadID, "", nil, "")
	if err != nil {
		t.Fatalf("GetLaunchpadRequests() error = %v", err)
	}
	names := make(map[uuid.UUID]string, len(entries))
	for _, entry := range entries {
		names[entry.ID] = entry.EntryName
	}
	return names
}

func assertEntryNames(t *testing.T, got, want map[uuid.UUID]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
	}
}

func setEntryName(t *testing.T, repo *Repository, launchpadID, requestID uuid.UUID, name string) {
	t.Helper()
	if err := repo.RenameLaunchpadEntry(launchpadID, requestID, name); err != nil {
		t.Fatalf("naming entry %s: %v", requestID, err)
	}
}

func TestLaunchpadEntryName(t *testing.T) {
	t.Parallel()
	request := func(t *testing.T, repo *Repository, path string) uuid.UUID {
		t.Helper()
		id := uuid.Must(uuid.NewV7())
		if err := repo.InsertRequest(&domain.ProxyRequest{ID: id, Scheme: "https", Method: "GET", Host: "example.com", Path: path, Raw: []byte("GET / HTTP/1.1\r\n\r\n"), RequestedAt: time.Now()}); err != nil {
			t.Fatalf("inserting request: %v", err)
		}
		return id
	}

	t.Run("should start as the path with its query however the pair is linked", func(t *testing.T) {
		repo := setupTestDB(t)
		pad, _ := movePad(t, repo, 0)
		linked := request(t, repo, "/login?next=/home")
		bulk := request(t, repo, "/api/users?page=2")
		if err := repo.LinkRequestToLaunchpad(linked, pad); err != nil {
			t.Fatalf("LinkRequestToLaunchpad() error = %v", err)
		}
		if _, err := repo.LinkTraffic(domain.Selection{IDs: []uuid.UUID{bulk}}, domain.LinkTarget{Kind: domain.LinkLaunchpad, ID: pad}); err != nil {
			t.Fatalf("LinkTraffic() error = %v", err)
		}

		assertEntryNames(t, entryNames(t, repo, pad), map[uuid.UUID]string{linked: "/login?next=/home", bulk: "/api/users?page=2"})
	})

	t.Run("should belong to the entry in one launchpad", func(t *testing.T) {
		repo := setupTestDB(t)
		first, _ := movePad(t, repo, 0)
		second, _ := movePad(t, repo, 0)
		pair := request(t, repo, "/shared")
		for _, pad := range []uuid.UUID{first, second} {
			if err := repo.LinkRequestToLaunchpad(pair, pad); err != nil {
				t.Fatalf("LinkRequestToLaunchpad() error = %v", err)
			}
		}
		setEntryName(t, repo, first, pair, "Named")

		assertEntryNames(t, entryNames(t, repo, first), map[uuid.UUID]string{pair: "Named"})
		assertEntryNames(t, entryNames(t, repo, second), map[uuid.UUID]string{pair: "/shared"})
	})

	t.Run("should stay with an entry that moves, empty or not", func(t *testing.T) {
		repo := setupTestDB(t)
		source, e := movePad(t, repo, 2)
		target, _ := movePad(t, repo, 0)
		setEntryName(t, repo, source, e[0], "Named")
		setEntryName(t, repo, source, e[1], "")
		want := map[uuid.UUID]string{e[0]: "Named", e[1]: ""}

		for _, to := range []uuid.UUID{source, target} {
			if _, err := repo.MoveLaunchpadEntries(domain.LaunchpadMove{SourceID: source, TargetID: to, RequestIDs: e}); err != nil {
				t.Fatalf("MoveLaunchpadEntries() error = %v", err)
			}
			assertEntryNames(t, entryNames(t, repo, to), want)
		}
	})
}

func TestRenameLaunchpadEntryRefusals(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	pad, e := movePad(t, repo, 1)
	other, outside := movePad(t, repo, 1)
	want := entryNames(t, repo, pad)
	wantOther := entryNames(t, repo, other)

	for _, test := range []struct {
		name         string
		pad, request uuid.UUID
	}{
		{"a missing launchpad", uuid.New(), e[0]},
		{"a missing pair", pad, uuid.New()},
		{"an entry of another launchpad", pad, outside[0]},
	} {
		if err := repo.RenameLaunchpadEntry(test.pad, test.request, "Named"); !errors.Is(err, domain.ErrLaunchpadNotLinked) {
			t.Errorf("%s: RenameLaunchpadEntry() error = %v, want ErrLaunchpadNotLinked", test.name, err)
		}
	}
	assertEntryNames(t, entryNames(t, repo, pad), want)
	assertEntryNames(t, entryNames(t, repo, other), wantOther)
}

// entryNameMigrationVersion is the migration that names launchpad entries.
const entryNameMigrationVersion = 43

func TestLaunchpadEntryNameMigration(t *testing.T) {
	t.Parallel()
	t.Run("should name existing entries after their path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "project.db")
		conn := openProjectAtVersion(t, path, entryNameMigrationVersion-1)
		pad, pair := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		for _, insert := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO request(id, scheme, method, host, path, request_raw, requested_at) VALUES(?, 'https', 'GET', 'example.com', '/old?a=1', '', ?)`, []any{pair, time.Now()}},
			{`INSERT INTO launchpad(id, name, description) VALUES(?, 'lp', '')`, []any{pad}},
			{`INSERT INTO launchpad_request(request_id, launchpad_id, position) VALUES(?, ?, 'a0')`, []any{pair, pad}},
		} {
			if _, err := conn.Exec(insert.query, insert.args...); err != nil {
				t.Fatalf("%s: %v", insert.query, err)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}

		repo := openTestProjectFile(t, path)
		t.Cleanup(func() { repo.Close() })

		assertEntryNames(t, entryNames(t, repo, pad), map[uuid.UUID]string{pair: "/old?a=1"})
	})
}
