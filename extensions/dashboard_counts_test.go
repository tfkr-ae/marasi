package extensions

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// TestTrafficSetMetadataKeepsInterceptedCount checks that marasi:traffic()'s
// set_metadata keeps the dashboard's maintained intercepted count exact on a
// real project (ticket 23).
func TestTrafficSetMetadataKeepsInterceptedCount(t *testing.T) {
	t.Run("should count and uncount a pair as set_metadata sets intercepted", func(t *testing.T) {
		conn, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("opening the project: %v", err)
		}
		repo := db.NewProxyRepo(conn)
		t.Cleanup(func() { repo.Close() })
		id := uuid.Must(uuid.NewV7())
		err = repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: "example.com", Path: "/",
			Raw: []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
		})
		if err != nil {
			t.Fatalf("InsertRequest() error = %v", err)
		}

		extension, mockProxy := setupTestExtension(t, "")
		mockProxy.GetTrafficRepoFunc = func() (domain.TrafficRepository, error) { return repo, nil }
		for _, step := range []struct {
			lua  string
			want int
		}{
			{`marasi:traffic():set_metadata("` + id.String() + `", {intercepted = true})`, 1},
			{`marasi:traffic():set_metadata("` + id.String() + `", {intercepted = true, note = "again"})`, 1},
			{`marasi:traffic():set_metadata("` + id.String() + `", {intercepted = false})`, 0},
		} {
			if _, err := evalInVM(extension, VMRoutes, step.lua); err != nil {
				t.Fatalf("executing %s: %v", step.lua, err)
			}
			counts, err := repo.DashboardCounts()
			if err != nil {
				t.Fatalf("DashboardCounts() error = %v", err)
			}
			if counts.Intercepted != step.want || !counts.Complete[domain.JobInterceptedCount] {
				t.Fatalf("after %s: DashboardCounts() = %d intercepted, complete %v; want %d, true",
					step.lua, counts.Intercepted, counts.Complete[domain.JobInterceptedCount], step.want)
			}
		}
	})
}

// TestTrafficExcludeSource checks marasi:traffic()'s exclude_source option on
// a real project.
func TestTrafficExcludeSource(t *testing.T) {
	conn, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening the project: %v", err)
	}
	repo := db.NewProxyRepo(conn)
	t.Cleanup(func() { repo.Close() })
	for _, source := range []domain.TrafficSource{domain.SourceCaptured, domain.SourceArmory, domain.SourceLaunchpad, domain.SourceRig} {
		err := repo.InsertRequest(&domain.ProxyRequest{
			ID: uuid.Must(uuid.NewV7()), Scheme: "https", Method: "GET", Host: "example.com", Path: "/" + string(source), Source: source,
			Raw: []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
		})
		if err != nil {
			t.Fatalf("InsertRequest() error = %v", err)
		}
	}
	extension, mockProxy := setupTestExtension(t, "")
	mockProxy.GetTrafficRepoFunc = func() (domain.TrafficRepository, error) { return repo, nil }

	t.Run("should leave out the sources named in list and count", func(t *testing.T) {
		for call, want := range map[string]float64{
			`return marasi:traffic():count().count`:                                                  4,
			`return marasi:traffic():count({exclude_source = {"armory"}}).count`:                     3,
			`return marasi:traffic():count({exclude_source = {"rig"}}).count`:                        3,
			`return #marasi:traffic():list({exclude_source = {"armory", "launchpad"}}).items`:        2,
			`return #marasi:traffic():list({exclude_source = {"armory", "launchpad", "rig"}}).items`: 1,
		} {
			if got, err := evalInVM(extension, VMRoutes, call); err != nil || got != want {
				t.Errorf("%s\nwanted:\n%v\ngot:\n%v, %v", call, want, got, err)
			}
		}
	})

	t.Run("should refuse an unknown source", func(t *testing.T) {
		if got := luaErrorInVM(t, extension, VMRoutes, `marasi:traffic():count({exclude_source = {"chrome"}})`); !strings.Contains(got, "want armory, launchpad or rig") {
			t.Fatalf("\nwanted:\nan error naming the sources\ngot:\n%q", got)
		}
	})
}
