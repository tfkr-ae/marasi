package db

import (
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestTrafficRepo_CountTraffic(t *testing.T) {
	t.Parallel()
	t.Run("should count the pairs that match the query and survive the exclusion", func(t *testing.T) {
		repo := setupTestDB(t)

		insertTypedPair(t, repo, "application/json")
		insertTypedPair(t, repo, "image/png")
		insertTypedPair(t, repo, "application/json")
		other := insertTraffic(t, repo, "POST", "example.com", "/")
		insertTrafficResponse(t, repo, other, 200)

		got, err := repo.CountTraffic(domain.TrafficCountQuery{Text: `method = "GET"`, Exclusion: []string{"image/*"}})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got.Count != 2 || got.Capped {
			t.Fatalf("\nwanted:\ncount 2, not capped\ngot:\n%+v", got)
		}
	})

	t.Run("should count only pairs after the after bound and at or below as_of", func(t *testing.T) {
		repo := setupTestDB(t)

		var ids []uuid.UUID
		for range 6 {
			ids = append(ids, insertTypedPair(t, repo, "application/json"))
		}

		cases := []struct {
			name  string
			asOf  *uuid.UUID
			after *uuid.UUID
			want  int
		}{
			{"as_of only", &ids[3], nil, 4},
			{"after only", nil, &ids[3], 2},
			{"both", &ids[4], &ids[1], 3},
			{"after the newest pair", nil, &ids[5], 0},
		}
		for _, c := range cases {
			got, err := repo.CountTraffic(domain.TrafficCountQuery{AsOf: c.asOf, After: c.after})
			if err != nil {
				t.Fatalf("%s:\nwanted:\nnil\ngot:\n%v", c.name, err)
			}
			if got.Count != c.want {
				t.Fatalf("%s:\nwanted:\n%d\ngot:\n%d", c.name, c.want, got.Count)
			}
		}
	})

	t.Run("should count exactly up to 100,000 and report capped above it", func(t *testing.T) {
		if raceEnabled {
			t.Skip("one goroutine seeding 100,000 rows; the race detector only slows SQLite")
		}
		repo := setupTestDB(t)

		seedBareRequests(t, repo, 100_000)
		got, err := repo.CountTraffic(domain.TrafficCountQuery{})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got.Count != 100_000 || got.Capped {
			t.Fatalf("\nwanted:\ncount 100000, not capped\ngot:\n%d, capped %v", got.Count, got.Capped)
		}

		insertTraffic(t, repo, "GET", "example.com", "/")
		got, err = repo.CountTraffic(domain.TrafficCountQuery{})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got.Count != 100_000 || !got.Capped {
			t.Fatalf("\nwanted:\ncount 100000, capped\ngot:\n%d, capped %v", got.Count, got.Capped)
		}
	})

	t.Run("should match a full scan for queryless counts with exclusions across captures, edits, deletes, as_of and reopen", func(t *testing.T) {
		_, repo := fileProject(t)
		defer func() {
			if repo != nil {
				repo.Close()
			}
		}()

		defaultHidden := []string{"image/*", "font/*", "text/css"}
		armoryHidden := []string{"armory"}

		fullScanCount := func(r *Repository, types, sources []string, asOf *uuid.UUID) int {
			t.Helper()
			m, err := newTrafficMatch(r.scope(), "", exclusions{types: types, sources: sources})
			if err != nil {
				t.Fatalf("newTrafficMatch: %v", err)
			}
			if asOf != nil {
				m.add(`id <= ?`, *asOf)
			}
			var n int
			if err := r.reader.Get(&n, `SELECT count(*) FROM request`+m.where(), m.args...); err != nil {
				t.Fatalf("full scan count: %v", err)
			}
			return n
		}

		checkAll := func(label string, asOfs ...*uuid.UUID) {
			t.Helper()
			for _, types := range [][]string{nil, defaultHidden} {
				for _, sources := range [][]string{nil, armoryHidden, {"armory", "launchpad"}} {
					for _, asOf := range asOfs {
						want := fullScanCount(repo, types, sources, asOf)
						got, err := repo.CountTraffic(domain.TrafficCountQuery{
							Exclusion:       types,
							SourceExclusion: sources,
							AsOf:            asOf,
						})
						if err != nil {
							t.Fatalf("%s (types=%v sources=%v asOf=%v): %v", label, types, sources, asOf, err)
						}
						if got.Count != want {
							t.Fatalf("%s (types=%v sources=%v asOf=%v):\nwanted:\n%d\ngot:\n%d", label, types, sources, asOf, want, got.Count)
						}
						if _, hasSitemap := got.Complete[domain.JobSitemap]; hasSitemap {
							t.Fatalf("%s: unexpected sitemap completeness key in %v", label, got.Complete)
						}
					}
				}
			}
		}

		// Captures across sources and content types, including in-flight (no content type).
		p1 := captureFrom(t, repo, domain.SourceCaptured, "/api/a", "application/json", 200)
		p2 := captureFrom(t, repo, domain.SourceCaptured, "/img.png", "image/png", 200)
		p3 := captureFrom(t, repo, domain.SourceCaptured, "/style.css", "text/css", 200)
		p4 := captureFrom(t, repo, domain.SourceCaptured, "/font.woff2", "font/woff2", 200)
		p5 := captureFrom(t, repo, domain.SourceCaptured, "/pending", "", 0)
		p6 := captureFrom(t, repo, domain.SourceArmory, "/api/armory", "application/json", 200)
		p7 := captureFrom(t, repo, domain.SourceArmory, "/armory.png", "image/png", 200)
		p8 := captureFrom(t, repo, domain.SourceLaunchpad, "/api/lp", "text/html", 200)
		future := uuid.Must(uuid.NewV7())
		older := uuid.Nil
		checkAll("after captures", nil, &older, &p3, &p6, &p8, &future)

		// Response edits: move a pair into and out of hidden content types.
		respond(t, repo, p5, "image/jpeg", 200)
		respond(t, repo, p2, "application/json", 200)
		checkAll("after response edits", nil, &p3, &p5, &p8)

		// Bulk delete by IDs and by query.
		if _, err := repo.DeleteTraffic(idSelection(p1, p6)); err != nil {
			t.Fatalf("DeleteTraffic by id: %v", err)
		}
		if _, err := repo.DeleteTraffic(domain.Selection{Query: &domain.SelectionQuery{Text: `path = "/style.css"`, AsOf: p8}}); err != nil {
			t.Fatalf("DeleteTraffic by query: %v", err)
		}
		checkAll("after deletes", nil, &p4, &p7, &p8)

		// Reopen.
		repo = reopenProject(t, repo)
		checkAll("after reopen", nil, &p4, &p8, &future)

		// Fallback path when sitemap job is incomplete (uses idx_request_content_type_id).
		if _, err := repo.writer.Exec(`UPDATE background_job SET complete = 0 WHERE name = ?`, domain.JobSitemap); err != nil {
			t.Fatalf("marking sitemap incomplete: %v", err)
		}
		checkAll("with sitemap incomplete (covering index fallback)", nil, &p4, &p8)
	})
}

// seedBareRequests inserts n in-flight requests in one statement, with ids
// older than any uuid.NewV7, for tests that need many rows quickly.
func seedBareRequests(t *testing.T, repo *Repository, n int) {
	t.Helper()
	_, err := repo.writer.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM seq WHERE i < ?)
		INSERT INTO request (id, scheme, method, host, path, request_raw, requested_at)
		SELECT printf('00000000-0000-7000-8000-%012x', i), 'https', 'GET', 'example.com', '/', '', '2026-01-01T00:00:00Z' FROM seq`, n)
	if err != nil {
		t.Fatalf("seeding requests: %v", err)
	}
}
