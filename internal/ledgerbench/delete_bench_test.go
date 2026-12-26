//go:build bench1m

package ledgerbench_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/ledgerbench"
	"github.com/tfkr-ae/marasi/service"
)

// contiguous returns the count oldest pair ids in the project at path, a
// run of adjacent rows.
func contiguous(b *testing.B, path string, count int) []uuid.UUID {
	b.Helper()
	conn, err := db.New(path, quiet())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	var ids []uuid.UUID
	if err := conn.Reader().Select(&ids, `SELECT id FROM request ORDER BY id LIMIT ?`, count); err != nil {
		b.Fatal(err)
	}
	return ids
}

// readAll reads the file at path to the end, discarding it.
func readAll(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(io.Discard, f)
	return err
}

// BenchmarkDelete is case 25: deleting 200 pairs spread over the project,
// 10k contiguous pairs and 10k pairs spread over the project, through the Repository and POST /traffic/bulk/delete. The
// fixture's child tables (notes, launchpad, finding, test case and Armory
// links, WebSocket connections and messages, proxy logs, highlights), both
// search indexes and the sitemap are populated.
// Every run deletes from a fresh copy of the fixture, cloned and opened
// untimed.
func BenchmarkDelete(b *testing.B) {
	p := benchProject(b)
	cases := []struct {
		name   string
		ids    []uuid.UUID
		target ledgerbench.Target
	}{
		{"25-ids-200", spreadIDs(b, p.path, 200, ""), ledgerbench.Target{Max: ms(1000)}},
		{"25-ids-10k-contiguous", contiguous(b, p.path, min(10_000, p.manifest.Pairs/2)), ledgerbench.Target{Max: 3 * time.Second}},
		{"25-ids-10k-spread", spreadIDs(b, p.path, min(10_000, p.manifest.Pairs/2), ""), ledgerbench.Target{Max: 6 * time.Second}},
	}
	for _, c := range cases {
		sel := domain.Selection{IDs: c.ids}
		data, err := json.Marshal(map[string]any{"selection": map[string]any{"ids": c.ids}})
		if err != nil {
			b.Fatal(err)
		}
		body := string(data)
		run := map[string]func(repo *db.Repository, server http.Handler) error{
			"repo": func(repo *db.Repository, _ http.Handler) error {
				count, err := repo.DeleteTraffic(sel)
				if err == nil && count != len(c.ids) {
					err = fmt.Errorf("deleted %d pairs, want %d", count, len(c.ids))
				}
				return err
			},
			"service": func(_ *db.Repository, server http.Handler) error {
				return serve(server, http.MethodPost, "/traffic/bulk/delete", body)
			},
		}
		for _, via := range []string{"repo", "service"} {
			b.Run(c.name+"/"+via, func(b *testing.B) {
				dir := b.TempDir()
				var repo *db.Repository
				var server http.Handler
				var clone string
				prepare := func() error {
					var err error
					if clone, err = ledgerbench.CloneProject(p.path, dir); err != nil {
						return err
					}
					// A clone shares the fixture's blocks but not its
					// cached pages; read it once so the run is OS-warm,
					// as every other case is.
					if err := readAll(clone); err != nil {
						return err
					}
					conn, err := db.New(clone, quiet())
					if err != nil {
						return err
					}
					repo = db.NewProxyRepo(conn)
					server = service.NewServer(&marasi.Proxy{TrafficRepo: repo}, nil, nil, func() {}, "bench", "bench", clone)
					return nil
				}
				ledgerbench.MeasurePrepared(b, c.target, prepare, func() (func(), error) {
					err := run[via](repo, server)
					return func() {
						repo.Close()
						for _, suffix := range []string{"", "-wal", "-shm"} {
							os.Remove(clone + suffix)
						}
					}, err
				})
			})
		}
	}
}
