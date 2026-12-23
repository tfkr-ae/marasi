# Marasi does not prettify captured bodies

Prettifying captured HTTP bodies is now a client concern (implemented in `marasi-app`), so Marasi no longer parses or formats JSON, XML, or HTML at capture time and stores no prettified copies. This supersedes [Prettified bodies leave metadata](2026-10-14-prettified-bodies-leave-metadata.md), which kept `pair_prettified` as an interim home until clients took over formatting.

Capture stores each message's raw bytes once, without running `rawhttp.Prettify` or depending on XML/HTML formatting libraries (`etree`, `mimetype`, `gohtml`). `GET /traffic/{id}` drops its `prettified` object and `?prettified=` parameter (keeping `?raw=false` for slim reads), and Lua's `marasi.repo:get_details(id)` drops its `prettified` key.

Migration `00042_drop_pair_prettified.sql` drops `pair_prettified`, removes the `prettified_move` row from `background_job`, and runs a one-time `json_remove` of legacy `prettified-request` and `prettified-response` keys from `request.metadata` only when `prettified_move` was not already recorded as complete. Already-migrated and new projects skip the table scan, and runtime code carries no special handling for those keys.

**Considered options:** keeping passive read/index stripping of legacy `prettified-request`/`prettified-response` keys; converting `prettified_move` into a background strip-only job; leaving `prettified: {request: null, response: null}` stubs in the HTTP and Lua APIs. Rejected because the gated one-time migration handles unmoved pre-00014 projects without slowing current projects, and `marasi-app` already formats bodies client-side.

**Consequences:** smaller `.marasi` databases, less CPU and memory during capture, three fewer third-party dependencies in `go.mod`, and no `prettified_move` background job. Response decompression in storage ([Compressed responses are transparent on the wire and decoded in storage](2026-11-17-compressed-responses-are-transparent-on-the-wire-and-decoded-in-storage.md)) and on-demand protobuf text forms are unaffected.
