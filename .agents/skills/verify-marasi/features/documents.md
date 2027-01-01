# Project documents

Clients and rigs store named, revisioned JSON records (**Documents**) and immutable binary **Document attachments** in the open project under an explicit `(owner_type, owner_id)` scope. Every route enforces owner isolation in SQL and returns `not_found` for IDs owned by another owner ([Documents are owner-scoped in the path and in SQL](../../../../docs/adr/2026-12-27-documents-are-owner-scoped-in-path-and-sql.md)). Updates and renames support optimistic concurrency via `If-Match` and emit metadata-only SSE events ([Document updates use revision preconditions and metadata-only events](../../../../docs/adr/2026-12-27-document-updates-use-revision-preconditions-and-metadata-events.md)).

## Sub-features

- Create a document with `document create OWNER_TYPE OWNER_ID [JSON] --kind K --name N [--data-version V] [--file PATH]` (`POST /documents/{owner_type}/{owner_id}`).
- Read one document with `document get OWNER_TYPE OWNER_ID UUID` (`GET /documents/{owner_type}/{owner_id}/{id}`).
- List documents newest-updated first with `document list OWNER_TYPE OWNER_ID [--kind K] [--limit N] [--cursor C] [--include-body]` (`GET /documents/{owner_type}/{owner_id}`).
- Fetch up to 50 documents in request order with `document batch-get OWNER_TYPE OWNER_ID UUID...` (`POST /documents/{owner_type}/{owner_id}/batch-get`).
- Replace a document body (preserving omitted `name` and `data_version`) with `document update OWNER_TYPE OWNER_ID UUID [JSON] [--name N] [--data-version V] [--if-match REV] [--file PATH]` (`PUT /documents/{owner_type}/{owner_id}/{id}`).
- Rename without re-sending the body with `document rename OWNER_TYPE OWNER_ID UUID --name N [--if-match REV]` (`POST /documents/{owner_type}/{owner_id}/{id}/rename`).
- Delete a document and cascade its attachments with `document delete OWNER_TYPE OWNER_ID UUID` (`DELETE /documents/{owner_type}/{owner_id}/{id}`).
- Manage binary attachments with `document attachment list`, `document attachment add --file PATH [--filename NAME] [--content-type MIME]`, `document attachment get`, `document attachment download [--output PATH]`, and `document attachment delete`.
- Live metadata-only SSE events (`document.created`, `document.updated`, `document.deleted`, `document.attachment.created`, `document.attachment.deleted`) over `events`.
- Choose human-readable or `--json` output (except `document attachment download`, which refuses `--json`).

## How to get to it (user POV)

Start a service, then create and inspect a document:

```bash
./dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" \
  document create client marasi-app --kind drawing --name "Auth Flow" '{"elements":[]}' --json </dev/null
```

## Driving it with shell and curl

1. Start an `events` subscriber without `--json` and wait for `: connected` on stderr before writing.
2. Create three documents for `client marasi-app` (two of `--kind drawing`, one of `--kind recipe`) using inline JSON (`</dev/null`), `--file` (`</dev/null`), and piped stdin (`printf '...' | ...`), setting `--data-version 2` on one. Save their IDs. Verify `document create client marasi ...` is rejected with `reserved_client`.
3. Verify `document list client marasi-app --kind drawing --limit 1 --json` returns the newest-updated drawing plus a non-null `next_cursor`, and passing `--cursor "$NEXT_CURSOR"` returns the second drawing with `next_cursor: null`. Verify `document list client marasi-app --include-body --json` includes `body` on every returned item.
4. Verify `document batch-get client marasi-app "$DOC2_ID" "$DOC1_ID" "$MISSING_ID" --json` returns `[DOC2, DOC1]` in request order and silently omits `$MISSING_ID`.
5. Update `$DOC1_ID` with `document update client marasi-app "$DOC1_ID" --if-match 1 '{"elements":[1]}' --json </dev/null` and require `revision: 2` while `name` and `data_version` stay preserved. Retry with stale `--if-match 1` and require non-zero exit mentioning `revision_conflict` and current revision `2`.
6. Rename `$DOC1_ID` with `document rename client marasi-app "$DOC1_ID" --name "Auth Flow Renamed" --if-match 2 --json` and require `revision: 3` and the updated name.
7. Upload two binary attachments on `$DOC1_ID` with `document attachment add client marasi-app "$DOC1_ID" --file "$IMG_FILE" --json` (and a second with `--filename` and `--content-type`). Require `$DOC1_ID`'s `revision` to remain `3` in `document get`. List attachments with `document attachment list`, inspect one with `document attachment get`, and download raw bytes with `document attachment download --output "$OUT_FILE"` matching the source bytes byte-for-byte. Verify `document attachment download ... --json` is refused before dialing.
8. Check raw attachment security headers directly against the control socket with `curl --unix-socket "$VERIFY_CONFIG_DIR/instances/$VERIFY_INSTANCE.sock" -sS -D - -o /dev/null "http://marasi/documents/client/marasi-app/$DOC1_ID/attachments/$ATT1_ID/content"` and require `Content-Security-Policy: sandbox`, `X-Content-Type-Options: nosniff`, and `Content-Disposition: attachment`.
9. Delete one attachment with `document attachment delete client marasi-app "$DOC1_ID" "$ATT2_ID" --json` and require `$DOC1_ID`'s `revision` to remain `3`.
10. Verify cross-owner isolation: `document get client other-client "$DOC1_ID" --json` and `document attachment get client other-client "$DOC1_ID" "$ATT1_ID" --json` both fail with `not_found`.
11. Open another project (`project open --name "other-${VERIFY_RUN_ID}" --json`), verify `$DOC1_ID` returns `not_found`, then reopen the original project (`project open --name "$VERIFY_PROJECT" --json`) and verify `$DOC1_ID`, its revision (`3`), body, and remaining attachment `$ATT1_ID` survive intact.
12. Delete `$DOC1_ID` with `document delete client marasi-app "$DOC1_ID" --json` and verify both `document get` and `document attachment get` for `$ATT1_ID` return `not_found` (cascade delete).
13. Stop the `events` subscriber and assert its output contains `document.created`, `document.updated`, `document.attachment.created`, `document.attachment.deleted`, and `document.deleted`, that none of those events carry a `body` or `data` field, and that deleting `$DOC1_ID` emitted only `document.deleted` (no extra `document.attachment.deleted` for cascaded `$ATT1_ID`).

## Gotchas

- `document create` and `document update` read the JSON body from exactly one of the trailing argument, `--file`, or piped stdin. In an agent shell, pass `</dev/null` when using the trailing argument or `--file`.
- The client name `marasi` is reserved on writes (`reserved_client`), and a `rig` owner ID is an installation UUID. The CLI also takes an installed rig's package ID.
- Uploading or deleting a document attachment leaves the parent document's `revision` unchanged so editors can upload binaries before saving the document body.
- `document attachment download` rejects `--json` before contacting the instance.
