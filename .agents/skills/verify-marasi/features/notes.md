# Notes

Users attach a text note to one captured request/response pair, list pairs that have notes, and clear notes.

## Sub-features

- Set a note with `notes set UUID` from text, `--file`, or piped stdin.
- List noted pairs newest first with `notes list`.
- Get the full note with `notes get UUID`, using the captured traffic UUID.
- Page the list with `--limit` and `--cursor`.
- Clear a note with `notes clear UUID`.
- Append to or clear the notes of many pairs with `traffic bulk note append` and `traffic bulk note clear`.
- Choose human-readable or `--json` output.

## How to get to it (user POV)

Send traffic through a running instance, then run `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" notes set "$TRAFFIC_ID" "look here"`. List with `notes list` and clear with `notes clear "$TRAFFIC_ID"`.

## Driving it with shell and curl

Create one known proxied request and save `TRAFFIC_ID`. Run `notes set "$TRAFFIC_ID" "verify-note" --json` and require the same id plus that note. Run `notes list --json` and require an item with that id and note. The page is every noted pair in the open project, not a query for one id. Run `traffic metadata get "$TRAFFIC_ID" --json` and require `has_note` equal to the number `1`, not boolean `true`. Run `notes clear "$TRAFFIC_ID" --json`, then `notes list --json`, and require no item with that id.

## Gotchas

Run `notes get "$TRAFFIC_ID" --json` after setting and require the same `id` and full `note`. Human output must preserve the full text and line breaks. After clearing, get must return not found.

- Set requires exactly one of trailing text, `--file`, or piped stdin, and the note must be non-empty. A TTY stdin fails.
- `notes set` on a missing request id returns not found. Invalid UUIDs fail before repository lookup.
- Clearing a pair with no note returns not found.
- List pages newest remaining noted rows. Human list writes `next_cursor=$NEXT_CURSOR` to stderr; JSON keeps it in `next_cursor`.
- `has_note` is derived from the `notes` table as the JSON number `1` when a non-empty note exists and omitted otherwise, across `traffic list`, `traffic get`, `POST /traffic/read`, `traffic metadata get`, and `traffic metadata update`. Clearing the note removes the key.
- Notes belong to the currently open project. After opening a different project, previous notes are not visible. Opening the current path does not hide them.
- Set publishes `note.updated`. Clear publishes `note.deleted`. Subscribe with `events` before the mutation; a fresh subscription replays nothing.
- Bulk notes: `traffic bulk note append TEXT` (or `--file PATH` or piped stdin, exactly one; with `--ids-file -` stdin holds the ids and is never read as text, so pass TEXT or `--file`) and `traffic bulk note clear`, each with a selection, call `POST /traffic/bulk/note`. Human output is `N pairs noted` or `N pairs cleared` (`1 pair …`) on stderr. Prove it: `traffic bulk note append "bulk noted" --id "$ONE" --id "$TWO" </dev/null` prints `2 pairs noted` and `notes get "$ONE"` prints `bulk noted`; `traffic bulk note clear -q '' --as-of "$AS_OF" --json` returns `{"count":2}`; `printf '%s\n%s\n' "$ONE" "$TWO" | traffic bulk note append "from ids" --ids-file -` prints `2 pairs noted`; empty text fails with `the note is empty`, and more than one of TEXT, `--file`, and piped stdin, or none, fails before any request with `traffic bulk note append requires exactly one of text, --file, or piped stdin` (`... of text or --file when --ids-file is -` with `--ids-file -`). The route takes `{"selection":…, "append":"<text>"}` or `{"selection":…, "clear":true}` and returns `{"count":n}`. Append gives a pair without a note the text and adds a blank line plus the text to an existing note, so `count` is every selected pair. Clear counts only pairs that had a note. An empty `append` is 400 `{"error":"invalid_bulk_request","message":"note text is empty"}`; `clear:false`, both fields, or neither is 400 `invalid_bulk_request`. Bulk writes publish one `traffic.changed` with `change` `note`, not `note.updated` or `note.deleted`. There is no confirmation; the client asks before a clear.
