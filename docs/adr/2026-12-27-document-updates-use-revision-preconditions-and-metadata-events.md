# Document updates use revision preconditions and metadata-only events

Multiple clients connected to the same service instance can view and edit the same project document at once, such as a drawing open on a desktop and a phone. Silent last-write-wins overwrites would lose edits, while shipping 5 MiB document bodies on the core SSE stream would evict the shared 16 MiB replay buffer ([The event stream resumes from a shared replay buffer](2026-11-07-the-event-stream-resumes-from-a-shared-replay-buffer.md)) in three saves.

Each document carries a monotonic integer `revision` starting at `1`, returned both in JSON and as `ETag: "<revision>"`. Both `PUT /documents/{owner_type}/{owner_id}/{id}` and `POST /documents/{owner_type}/{owner_id}/{id}/rename` bump `revision` by `1` and honor an optional `If-Match` header (accepting `"3"` or `3`), checked atomically in SQL `WHERE id = ? AND owner_type = ? AND owner_id = ? AND revision = ?`. A stale `If-Match` fails with `412 Precondition Failed` (`revision_conflict` carrying the current `revision`). Adding or deleting a document attachment does **not** bump the parent document's `revision`, so uploading pasted images before saving a drawing does not invalidate the editor's revision.

Control API CORS adds `If-Match` to `Access-Control-Allow-Headers` and exposes `ETag` via `Access-Control-Expose-Headers`. Core SSE events (`document.created`, `document.updated`, `document.deleted`, `document.attachment.created`, `document.attachment.deleted`) carry metadata only—including `owner_type`, `owner_id`, and `kind` so future extension bridges can filter by owner without database lookups—never the document `body` or attachment bytes. Clients fetch updated bodies or attachment content on demand, matching how artifacts work.

**Considered options:**

- **Mandatory `If-Match` on every write (`428 Precondition Required`).** Rejected because CLI scripts and simple `curl` writes should still work unconditionally when they intentionally overwrite, while collaborative UI clients always send `If-Match`.
- **Bumping document `revision` on attachment upload/delete.** Rejected because editors upload binary images before writing the JSON body that references them; bumping the parent revision on upload would make every subsequent save conflict with itself.
- **Including `body` in `document.updated` SSE events.** Rejected because a few 5 MiB saves would blow out the shared 16 MiB SSE replay buffer for every subscriber on the service instance.

**Consequences:**

- Document and attachment reads stay bounded: `GET` list defaults to metadata-only (`include_body=false`) ordered by `updated_at DESC, id DESC` with an opaque cursor; `include_body=true` caps accumulated bodies at 16 MiB per page and continues via `next_cursor`; `POST .../batch-get` caps requests at 50 IDs and 16 MiB total body bytes (`413 response_too_large`).
- Deleting a document emits `document.deleted` only, not per-attachment delete events for cascaded attachments.
- All additions leave `APILevel` unchanged.
