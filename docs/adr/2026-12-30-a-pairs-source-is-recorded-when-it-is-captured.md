# A pair's source is recorded when it is captured

A client can leave out the pairs an Armory run or a launch sent, on every traffic read and count, the sitemap, and the query selection of a bulk operation. The source is how the pair was sent, so it is written once, with the pair, into `pair_source`, from what the proxy knows about the request. It is not read from metadata, which a client can replace, or from launchpad links, which captured traffic also has. Ordinary captured traffic has no row and cannot be excluded.

The all-traffic sitemap must agree with the table without reading the pairs ([The sitemap is stored by node and content type](2026-10-14-sitemap-is-stored-by-node-and-content-type.md)). `sitemap_source_count` therefore holds each source's share of a `sitemap_count` bucket, and a read subtracts the shares it leaves out. Ordinary capture writes nothing more, and a read with no source exclusion does not touch the new tables.

The `traffic_source` background job ([Background jobs save their state](2026-10-14-background-jobs-save-their-state.md)) records the source of pairs captured before this, or by an older binary, from their metadata. Until it is complete an exclusion can leave some of those pairs in. Reads that exclude a source say so in `source.complete`, and a bulk operation refuses the selection with `selection_incomplete`, as it does for the search indexes. An older binary that deletes pairs does not subtract from `sitemap_source_count`, so an open compares its total with `pair_source` and rebuilds the sitemap when they differ.

The parameter is `exclude_source` where the content-type exclusion is `exclude`, and `source_exclusion` where it is `exclusion`. The control API level stays 1. An older service ignores the query parameter, so a client detects support in one of two ways: `source` is present in the answer to a read that excluded one, or `GET /traffic/query` with an unknown `exclude_source` is a 400 rather than a 204. An older service refuses `source_exclusion` in a body, because bodies are decoded strictly, so a bulk operation never runs on a selection it misunderstood.

**Considered options:**

- **A query term, such as `NOT metadata.armory_run_id:*`.** Rejected because the all-traffic sitemap takes no query, and because metadata can be edited.
- **The source as part of `sitemap_count`'s key.** Rejected because an older binary's upsert names the old key, so it would fail on every capture.
- **A `source` column on `request` with an index.** Rejected because filling it in rewrites whole rows, with both raw bodies, and the index scans every pair in the migration.

**Consequences:** a list steps over the excluded pairs it meets, at about 1 to 2 µs each. With 40,000 Armory pairs as the newest traffic, the first page took about 60 ms instead of 4 ms (Apple M2, warm). A pair whose metadata was replaced before the upgrade has lost its source and counts as captured.
