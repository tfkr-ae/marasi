package ledgerbench_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/ledgerbench"
	"github.com/tfkr-ae/marasi/internal/ledgerbench/fixture"
)

// testMaxBody caps the bodies of the projects these tests build, so they
// build in seconds under -race. The bench1m tag builds full-size bodies.
var testMaxBody = 1 << 10

const smallFixturePairs = 100

var (
	sharedSmallOnce sync.Once
	sharedSmallDir  string
	sharedSmallPath string
	sharedSmallErr  error
)

// removeAtExit are directories shared by the tests or benchmarks of one run.
var removeAtExit []string

func TestMain(m *testing.M) {
	code := m.Run()
	for _, dir := range removeAtExit {
		_ = os.RemoveAll(dir)
	}
	if sharedSmallDir != "" {
		_ = os.RemoveAll(sharedSmallDir)
	}
	os.Exit(code)
}

func buildSmall(t *testing.T) string {
	t.Helper()
	sharedSmallOnce.Do(func() {
		sharedSmallDir, sharedSmallErr = os.MkdirTemp("", "marasi-ledgerbench-small-*")
		if sharedSmallErr != nil {
			return
		}
		sharedSmallPath = filepath.Join(sharedSmallDir, "small.marasi")
		_, sharedSmallErr = fixture.Build(sharedSmallPath, fixture.Config{Seed: 1, Pairs: smallFixturePairs, MaxBody: testMaxBody})
	})
	if sharedSmallErr != nil {
		t.Fatalf("building: %v", sharedSmallErr)
	}
	return sharedSmallPath
}

func open(t *testing.T, path string) *db.Repository {
	t.Helper()
	conn, err := db.New(path, nil)
	if err != nil {
		t.Fatalf("opening %s: %v", path, err)
	}
	repo := db.NewProxyRepo(conn)
	t.Cleanup(func() { repo.Close() })
	return repo
}

func TestProbeEnvironment(t *testing.T) {
	t.Parallel()
	path := buildSmall(t)

	env, err := ledgerbench.ProbeEnvironment(path)

	t.Run("should record the toolchain and the database settings", func(t *testing.T) {
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if env.GoVersion != runtime.Version() {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", runtime.Version(), env.GoVersion)
		}
		if !strings.HasPrefix(env.ModerncSQLite, "v1.") {
			t.Fatalf("\nwanted:\nthe modernc.org/sqlite version\ngot:\n%q", env.ModerncSQLite)
		}
		if env.PageSize != 4096 || env.CacheSize == 0 {
			t.Fatalf("\nwanted:\npage_size 4096 and a cache_size\ngot:\n%+v", env)
		}
		if env.Hardware == "" || env.CPUs == 0 {
			t.Fatalf("\nwanted:\nthe hardware\ngot:\n%+v", env)
		}
	})

	t.Run("should report the state of each background job", func(t *testing.T) {
		if env.Jobs[domain.JobTrafficIndex] != "complete" {
			t.Fatalf("\nwanted:\ntraffic index complete\ngot:\n%v", env.Jobs)
		}
	})

	t.Run("should print every field", func(t *testing.T) {
		text := env.String()
		for _, want := range []string{"go:", "modernc.org/sqlite:", "page_size:", "cache_size:", "mmap_size:", "wal_bytes:", "job traffic_index: complete"} {
			if !strings.Contains(text, want) {
				t.Fatalf("\nwanted:\n%q in\n%s", want, text)
			}
		}
	})
}

func countRows(t *testing.T, repo *db.Repository) int {
	t.Helper()
	count, err := repo.CountRows()
	if err != nil {
		t.Fatalf("counting pairs: %v", err)
	}
	return count
}

func TestCloneProject(t *testing.T) {
	t.Parallel()
	t.Run("should give a copy whose writes leave the original alone", func(t *testing.T) {
		path := buildSmall(t)

		clone, err := ledgerbench.CloneProject(path, t.TempDir())
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		cloned := open(t, clone)
		before := countRows(t, cloned)
		if err := cloned.InsertRequest(&domain.ProxyRequest{
			ID: uuid.Must(uuid.NewV7()), Scheme: "https", Method: "GET", Host: "clone.test", Path: "/", Raw: []byte("GET / HTTP/1.1\r\n\r\n"),
		}); err != nil {
			t.Fatalf("writing to the clone: %v", err)
		}

		original, after := countRows(t, open(t, path)), countRows(t, cloned)
		if before != smallFixturePairs || after != smallFixturePairs+1 || original != smallFixturePairs {
			t.Fatalf("\nwanted:\n%d then %d in the clone, %d in the original\ngot:\n%d then %d, %d", smallFixturePairs, smallFixturePairs+1, smallFixturePairs, before, after, original)
		}
	})
}
