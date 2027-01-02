package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

// sourceMetadata is the metadata the proxy writes on a pair sent from source.
func sourceMetadata(source domain.TrafficSource) map[string]any {
	switch source {
	case domain.SourceArmory:
		return map[string]any{"armory_run_id": uuid.NewString()}
	case domain.SourceLaunchpad:
		return map[string]any{"launchpad": true, "launchpad_id": uuid.NewString()}
	case domain.SourceRig:
		return map[string]any{"request_builder": true, "marasi_rig_id": uuid.NewString()}
	default:
		return map[string]any{}
	}
}

// captureFrom writes a pair sent from source the way capture does. A status
// of 0 leaves it without a response.
func captureFrom(t *testing.T, repo *Repository, source domain.TrafficSource, path, contentType string, status int) uuid.UUID {
	t.Helper()
	request := newPair(t)
	request.Path, request.Source, request.Metadata = path, source, sourceMetadata(source)
	if err := repo.InsertRequest(request); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	if status != 0 {
		respond(t, repo, request.ID, contentType, status)
	}
	return request.ID
}

// captureEverySource captures pairs of each source over the same nodes and
// returns them by source.
func captureEverySource(t *testing.T, repo *Repository) map[domain.TrafficSource][]uuid.UUID {
	t.Helper()
	ids := map[domain.TrafficSource][]uuid.UUID{}
	for _, source := range []domain.TrafficSource{domain.SourceCaptured, domain.SourceArmory, domain.SourceLaunchpad, domain.SourceRig, domain.SourceArmory} {
		ids[source] = append(ids[source],
			captureFrom(t, repo, source, "/api/users/1", "application/json", 200),
			captureFrom(t, repo, source, "/api/users/2", "application/json", 500),
			captureFrom(t, repo, source, "/logo.png", "image/png", 200),
			captureFrom(t, repo, source, "/api/"+cmpSource(source), "", 0))
	}
	return ids
}

// cmpSource names source in a path, so each source also has a node of its own.
func cmpSource(source domain.TrafficSource) string {
	if source == domain.SourceCaptured {
		return "captured"
	}
	return string(source)
}

// sourceExclusions are the exclusions a client can ask for.
var sourceExclusions = [][]string{nil, {"armory"}, {"launchpad"}, {"rig"}, {"launchpad", "armory", "armory"}, {"armory", "launchpad", "rig"}}

// keptSource reports whether exclusion leaves source in.
func keptSource(exclusion []string, source domain.TrafficSource) bool {
	return !slices.Contains(exclusion, string(source))
}

// assertSourceExclusions checks that every read of repo leaves out the same
// pairs for each exclusion: all but the wanted ones, given by source.
func assertSourceExclusions(t *testing.T, repo *Repository, pairs map[domain.TrafficSource][]uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	for _, sources := range sourceExclusions {
		for _, types := range [][]string{nil, {"image/*"}} {
			name := fmt.Sprintf("excluding %v and %v", sources, types)
			var want []string
			for source, ids := range pairs {
				if !keptSource(sources, source) {
					continue
				}
				for _, id := range ids {
					row, err := repo.GetRequestResponseRow(id)
					if err != nil {
						t.Fatal(err)
					}
					if len(types) == 0 || !strings.HasPrefix(row.Response.ContentType, "image/") {
						want = append(want, id.String())
					}
				}
			}
			slices.Sort(want)

			page, err := repo.ListTraffic(domain.TrafficQuery{Exclusion: types, SourceExclusion: sources, Limit: 500})
			if err != nil {
				t.Fatalf("%s: ListTraffic: %v", name, err)
			}
			var got []string
			for _, item := range page.Items {
				got = append(got, item.ID.String())
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: ListTraffic\nwanted:\n%v\ngot:\n%v", name, want, got)
			}

			count, err := repo.CountTraffic(domain.TrafficCountQuery{Exclusion: types, SourceExclusion: sources})
			if err != nil || count.Count != len(want) {
				t.Fatalf("%s: CountTraffic\nwanted:\n%d\ngot:\n%d, %v", name, len(want), count.Count, err)
			}
			byField, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Exclusion: types, SourceExclusion: sources, Field: "status_code"})
			total := 0
			for _, row := range byField.Counts {
				total += row.Count
			}
			if err != nil || total != len(want) {
				t.Fatalf("%s: CountTrafficByField total\nwanted:\n%d\ngot:\n%d, %v", name, len(want), total, err)
			}
			byPath, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{Exclusion: types, SourceExclusion: sources})
			total = 0
			for _, row := range byPath.Counts {
				total += row.Count
			}
			if err != nil || total != len(want) {
				t.Fatalf("%s: CountTrafficByPath total\nwanted:\n%d\ngot:\n%d, %v", name, len(want), total, err)
			}
			if len(types) == 0 {
				typeCounts, err := repo.CountContentTypes(sources)
				total = 0
				for _, row := range typeCounts.Counts {
					total += row.Count
				}
				if err != nil || total != len(want) {
					t.Fatalf("%s: CountContentTypes total\nwanted:\n%d\ngot:\n%d, %v", name, len(want), total, err)
				}
			}

			// The stored all-traffic tree must be the tree computed from the
			// pairs themselves, at every node.
			if len(want) == 0 {
				continue
			}
			selection := &domain.SelectionQuery{Exclusion: types, SourceExclusion: sources, AsOf: *page.AsOf}
			nodes := []string{""}
			for len(nodes) > 0 {
				node := nodes[0]
				nodes = nodes[1:]
				stored, err := repo.ListSitemapChildren(ctx, domain.SitemapQuery{Node: node, Exclusion: types, SourceExclusion: sources, Limit: 500})
				if err != nil {
					t.Fatalf("%s: ListSitemapChildren: %v", name, err)
				}
				computed, err := repo.ListSitemapChildren(ctx, domain.SitemapQuery{Node: node, Query: selection, Limit: 500})
				if err != nil {
					t.Fatalf("%s: ListSitemapChildren of the query: %v", name, err)
				}
				if got, want := formatChildren(stored.Children), formatChildren(computed.Children); got != want {
					t.Fatalf("%s: children of %q\nwanted:\n%s\ngot:\n%s", name, node, want, got)
				}
				levels, err := repo.ListSitemapLevels(ctx, domain.SitemapLevelsQuery{
					Nodes: []string{node}, Scope: domain.SitemapScopeMatching, Exclusion: types, SourceExclusion: sources, Selection: selection, Limit: 500,
				})
				if err != nil {
					t.Fatalf("%s: ListSitemapLevels: %v", name, err)
				}
				for _, child := range levels.Levels[0].Children {
					if child.Pairs != *child.Matching || child.Errors != *child.MatchingErrors {
						t.Fatalf("%s: level child %s\nwanted:\nall-traffic counts equal to matching counts\ngot:\n%d/%d and %d/%d",
							name, child.Name, child.Pairs, child.Errors, *child.Matching, *child.MatchingErrors)
					}
				}
				for _, child := range stored.Children {
					if child.HasChildren {
						nodes = append(nodes, child.Name)
					}
				}
			}
		}
	}
}

// runSourceJob runs the traffic_source job to the end and returns how many
// pairs it checked.
func runSourceJob(t *testing.T, repo *Repository) int {
	t.Helper()
	total := 0
	for remaining := true; remaining; {
		checked, more, err := repo.RecordMissingSources(3)
		if err != nil {
			t.Fatalf("RecordMissingSources: %v", err)
		}
		total, remaining = total+checked, more
	}
	return total
}

func TestTrafficSource_Exclusion(t *testing.T) {
	t.Parallel()

	t.Run("should leave the same pairs out of every read", func(t *testing.T) {
		repo := setupTestDB(t)
		assertSourceExclusions(t, repo, captureEverySource(t, repo))
	})

	t.Run("should not take a source from a launchpad link or from metadata written later", func(t *testing.T) {
		repo := setupTestDB(t)
		pairs := captureEverySource(t, repo)
		launchpadID, err := repo.CreateLaunchpad("linked", "")
		if err != nil {
			t.Fatal(err)
		}
		linked := pairs[domain.SourceCaptured][0]
		if err := repo.LinkRequestToLaunchpad(linked, launchpadID); err != nil {
			t.Fatal(err)
		}
		if err := repo.UpdateMetadata(sourceMetadata(domain.SourceLaunchpad), linked); err != nil {
			t.Fatal(err)
		}
		if err := repo.UpdateMetadata(map[string]any{}, pairs[domain.SourceArmory][0]); err != nil {
			t.Fatal(err)
		}
		assertSourceExclusions(t, repo, pairs)
	})

	t.Run("should keep a pair as armory after its run is deleted", func(t *testing.T) {
		repo := setupTestDB(t)
		owners := newPairOwners(t, repo)
		id := captureFrom(t, repo, domain.SourceArmory, "/run", "text/plain", 200)
		if err := repo.CreateArmoryEntry(&domain.ArmoryEntry{RunID: owners.run, RequestID: id}); err != nil {
			t.Fatal(err)
		}
		if err := repo.DeleteArmoryRun(owners.run); err != nil {
			t.Fatal(err)
		}
		assertSourceExclusions(t, repo, map[domain.TrafficSource][]uuid.UUID{domain.SourceArmory: {id}})
	})

	t.Run("should refuse an unknown source on every read", func(t *testing.T) {
		repo := setupTestDB(t)
		unknown := []string{"armory", "chrome"}
		_, listErr := repo.ListTraffic(domain.TrafficQuery{SourceExclusion: unknown, Limit: 1})
		_, countErr := repo.CountTraffic(domain.TrafficCountQuery{SourceExclusion: unknown})
		_, typesErr := repo.CountContentTypes(unknown)
		_, sitemapErr := repo.ListSitemapChildren(context.Background(), domain.SitemapQuery{SourceExclusion: unknown, Limit: 1})
		for name, err := range map[string]error{
			"ListTraffic": listErr, "CountTraffic": countErr, "CountContentTypes": typesErr, "ListSitemapChildren": sitemapErr,
			"ValidateTrafficQuery": ValidateTrafficQuery("", nil, unknown, ""),
		} {
			var queryErr *domain.QueryError
			want := `invalid source exclusion "chrome": want armory, launchpad or rig`
			if !errors.As(err, &queryErr) || queryErr.Message != want {
				t.Errorf("%s\nwanted:\n%s\ngot:\n%v", name, want, err)
			}
		}
	})
}

func TestTrafficSource_Delete(t *testing.T) {
	t.Parallel()
	repo := setupTestDB(t)
	pairs := captureEverySource(t, repo)
	last := pairs[domain.SourceArmory][len(pairs[domain.SourceArmory])-1]

	// Armory pairs match the query too, and must stay.
	deleted, err := repo.DeleteTraffic(domain.Selection{Query: &domain.SelectionQuery{
		Text: `path = "/api/users/*"`, SourceExclusion: []string{"armory"}, AsOf: last,
	}})
	if err != nil || deleted != 6 {
		t.Fatalf("DeleteTraffic\nwanted:\n6 captured, launched and rig pairs\ngot:\n%d, %v", deleted, err)
	}
	for _, source := range []domain.TrafficSource{domain.SourceCaptured, domain.SourceLaunchpad, domain.SourceRig} {
		pairs[source] = pairs[source][2:]
	}
	assertSourceExclusions(t, repo, pairs)

	if _, err := repo.DeleteTraffic(idSelection(pairs[domain.SourceArmory][:5]...)); err != nil {
		t.Fatal(err)
	}
	pairs[domain.SourceArmory] = pairs[domain.SourceArmory][5:]
	assertSourceExclusions(t, repo, pairs)
}

func TestTrafficSource_Job(t *testing.T) {
	t.Parallel()

	t.Run("should record the sources of a project made before them, and refuse a bulk selection until then", func(t *testing.T) {
		path, repo := fileProject(t)
		pairs := captureEverySource(t, repo)
		migrationsFS, err := fs.Sub(embedMigrations, "migrations")
		if err != nil {
			t.Fatalf("migrations fs: %v", err)
		}
		provider, err := newMigrationProvider(repo.writer.DB, migrationsFS)
		if err == nil {
			_, err = provider.DownTo(context.Background(), 52)
		}
		if err != nil {
			t.Fatalf("rolling back to version 52: %v", err)
		}
		if _, err := repo.writer.Exec(`DELETE FROM background_job WHERE name = 'traffic_source'`); err != nil {
			t.Fatalf("clearing traffic_source job row: %v", err)
		}
		repo.Close()

		repo = openTestProjectFile(t, path)
		defer repo.Close()
		count, err := repo.CountTraffic(domain.TrafficCountQuery{SourceExclusion: []string{"armory"}})
		if err != nil || count.Complete[domain.JobTrafficSource] {
			t.Fatalf("\nwanted:\na count that reports the traffic_source job as incomplete\ngot:\n%+v, %v", count, err)
		}
		selection := domain.Selection{Query: &domain.SelectionQuery{SourceExclusion: []string{"armory"}, AsOf: pairs[domain.SourceArmory][7]}}
		if _, err := repo.DeleteTraffic(selection); !errors.Is(err, domain.ErrSelectionIncomplete) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrSelectionIncomplete, err)
		}
		if checked := runSourceJob(t, repo); checked != 20 {
			t.Fatalf("\nwanted:\n20 pairs checked\ngot:\n%d", checked)
		}
		assertSourceExclusions(t, repo, pairs)
	})

	t.Run("should backfill rig sources when upgrading a v1 traffic_source project", func(t *testing.T) {
		path, repo := fileProject(t)
		pairs := captureEverySource(t, repo)
		// Simulate a project that completed traffic_source v1 before SourceRig existed.
		if _, err := repo.writer.Exec(`DELETE FROM pair_source WHERE source = 'rig'`); err != nil {
			t.Fatalf("clearing rig pair_source: %v", err)
		}
		if _, err := repo.writer.Exec(`DELETE FROM sitemap_source_count WHERE source = 'rig'`); err != nil {
			t.Fatalf("clearing rig sitemap_source_count: %v", err)
		}
		if _, err := repo.writer.Exec(`UPDATE background_job SET version = 1, complete = 1 WHERE name = 'traffic_source'`); err != nil {
			t.Fatalf("downgrading traffic_source job version: %v", err)
		}
		repo.Close()

		repo = openTestProjectFile(t, path)
		defer repo.Close()
		count, err := repo.CountTraffic(domain.TrafficCountQuery{SourceExclusion: []string{"rig"}})
		if err != nil || count.Complete[domain.JobTrafficSource] {
			t.Fatalf("\nwanted:\nincomplete traffic_source job after v1->v2 upgrade\ngot:\n%+v, %v", count, err)
		}
		if checked := runSourceJob(t, repo); checked != 20 {
			t.Fatalf("\nwanted:\n20 pairs re-checked on v2 upgrade\ngot:\n%d", checked)
		}
		assertSourceExclusions(t, repo, pairs)
	})

	t.Run("should count the same whichever of the sitemap and source jobs runs first", func(t *testing.T) {
		for _, sitemapFirst := range []bool{true, false} {
			repo := setupTestDB(t)
			pairs := captureEverySource(t, repo)
			if _, err := repo.writer.Exec(`DELETE FROM pair_source`); err != nil {
				t.Fatal(err)
			}
			for _, job := range []domain.JobName{domain.JobSitemap, domain.JobTrafficSource} {
				if err := repo.RebuildJob(job); err != nil {
					t.Fatal(err)
				}
			}
			if sitemapFirst {
				runSitemapJob(t, repo, 3)
				runSourceJob(t, repo)
			} else {
				runSourceJob(t, repo)
				runSitemapJob(t, repo, 3)
			}
			assertSourceExclusions(t, repo, pairs)
		}
	})

	t.Run("should repair the counts after an older binary captures and deletes pairs", func(t *testing.T) {
		path, repo := fileProject(t)
		pairs := captureEverySource(t, repo)
		repo.Close()

		conn, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatal(err)
		}
		// It subtracts from sitemap_count itself, but knows no sources.
		if _, err := conn.Exec(`DELETE FROM request WHERE id = ?`, pairs[domain.SourceArmory][0]); err != nil {
			t.Fatal(err)
		}
		added := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(`INSERT INTO request(id, scheme, method, host, path, request_raw, requested_at, metadata)
			VALUES (?, 'https', 'GET', 'example.com', '/old', '', ?, '{"armory_run_id":"r"}')`, added, time.Now()); err != nil {
			t.Fatal(err)
		}
		conn.Close()
		pairs[domain.SourceArmory] = append(pairs[domain.SourceArmory][1:], added)

		repo = openTestProjectFile(t, path)
		defer repo.Close()
		runSitemapJob(t, repo, 3)
		if checked := runSourceJob(t, repo); checked != 1 {
			t.Fatalf("\nwanted:\nonly the older binary's pair checked\ngot:\n%d", checked)
		}
		assertSourceExclusions(t, repo, pairs)
	})
}
