//go:build bench1m

package db

// Query reads with marasi-app's default content-type exclusion.
// It opens the project named by MARASI_BENCH_PROJECT in place, so point it
// at a clone (cp -c), never at a shared fixture. Run it by hand:
//
//	MARASI_BENCH_PROJECT=/path/clone.marasi \
//	  go test -tags bench1m -run '^$' -bench SitemapExclusion -benchtime 1x ./db/

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func BenchmarkSitemapExclusion(b *testing.B) {
	repo, asOf := openSitemapBenchProject(b)
	exclusion, err := domain.NormalizeExclusion(seedExclusion(b))
	if err != nil {
		b.Fatal(err)
	}
	queries := []string{`status_code >= 500`, `host = "app.example.com"`, `method = "POST"`, `son`}
	if only := os.Getenv("MARASI_BENCH_QUERY"); only != "" {
		queries = strings.Split(only, "|")
	}
	ctx := context.Background()
	report := sitemapBenchReporter(b)
	var middle uuid.UUID
	if err := repo.reader.Get(&middle, `SELECT id FROM request ORDER BY id LIMIT 1 OFFSET (SELECT count(*) / 2 FROM request)`); err != nil {
		b.Fatal(err)
	}
	wildcards := append(slices.Clone(exclusion), "image/*", "font/*")
	for _, text := range queries {
		for _, excl := range [][]string{exclusion, wildcards} {
			for _, bound := range []uuid.UUID{middle, asOf} {
				sameAsPlainCondition(b, repo, text, excl, bound)
			}
		}
	}
	report("levels all, exclusion only, batch of 4", func() error {
		_, err := repo.ListSitemapLevels(ctx, domain.SitemapLevelsQuery{Nodes: sitemapBenchLevels, Scope: domain.SitemapScopeAll, Exclusion: exclusion, Limit: domain.MaxSitemapPage})
		return err
	})
	for _, text := range queries {
		for _, excl := range [][]string{nil, exclusion} {
			label := "no exclusion"
			if excl != nil {
				label = fmt.Sprintf("%d-type exclusion", len(excl))
			}
			selection := &domain.SelectionQuery{Text: text, Exclusion: excl, AsOf: asOf}
			for _, scope := range []domain.SitemapScope{domain.SitemapScopeMatching, domain.SitemapScopeAll} {
				report(fmt.Sprintf("levels %s %q %s batch of 4", scope, text, label), func() error {
					_, err := repo.ListSitemapLevels(ctx, domain.SitemapLevelsQuery{Nodes: sitemapBenchLevels, Scope: scope, Exclusion: excl, Selection: selection, Limit: domain.MaxSitemapPage})
					return err
				})
			}
			report(fmt.Sprintf("children query %q %s %q", text, label, "api"), func() error {
				_, err := repo.ListSitemapChildren(ctx, domain.SitemapQuery{Node: sitemapBenchLevels[2], Query: selection, Limit: domain.MaxSitemapPage})
				return err
			})
			report(fmt.Sprintf("CountTraffic %q %s", text, label), func() error {
				_, err := repo.CountTraffic(domain.TrafficCountQuery{Text: text, Exclusion: excl, AsOf: &asOf})
				return err
			})
			report(fmt.Sprintf("ListTraffic first page %q %s", text, label), func() error {
				_, err := repo.ListTraffic(domain.TrafficQuery{Text: text, Exclusion: excl, AsOf: &asOf, Limit: 100})
				return err
			})
		}
	}
}

// sameAsPlainCondition checks that the sitemap leaves and the count of text
// with exclusion, up to asOf, are those of the exclusion as a plain
// condition on content_type.
func sameAsPlainCondition(b *testing.B, repo *Repository, text string, exclusion []string, asOf uuid.UUID) {
	b.Helper()
	match, err := newTrafficMatch(noScope, text, exclusions{types: exclusion})
	if err != nil {
		b.Fatal(err)
	}
	match.add(`id <= ?`, asOf)
	translated, err := translateTrafficQuery(noScope, text, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	plain := trafficMatch{}
	if translated.where != "" {
		plain.add(translated.where, translated.args...)
	}
	where, args := exclusionCondition(exclusion)
	plain.add(where, args...)
	plain.add(`id <= ?`, asOf)

	tx, err := repo.reader.Beginx()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	var leaves [2][]matchedLeaf
	var counts [2]int
	for i, m := range []trafficMatch{match, plain} {
		if leaves[i], err = matchedLeaves(context.Background(), tx, m); err != nil {
			b.Fatal(err)
		}
		slices.SortFunc(leaves[i], func(x, y matchedLeaf) int { return strings.Compare(x.Name, y.Name) })
		if err := tx.Get(&counts[i], trafficCountSQL(m), append(slices.Clone(m.args), 1_000_000)...); err != nil {
			b.Fatal(err)
		}
	}
	if !slices.Equal(leaves[0], leaves[1]) || counts[0] != counts[1] {
		b.Fatalf("%q excluding %d types up to %s: %d pairs in %d leaves, want %d in %d", text, len(exclusion), asOf, counts[0], len(leaves[0]), counts[1], len(leaves[1]))
	}
	fmt.Fprintf(os.Stderr, "same as the plain condition: %q, %d types, as_of %s: %d pairs in %d leaves\n", text, len(exclusion), asOf, counts[0], len(leaves[0]))
}
