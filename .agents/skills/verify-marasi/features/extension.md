# Extension

Users inspect, install, approve, call, enable, disable, and remove packaged Lua extensions in the open project.

## Sub-features

- List installed extensions with `extension list` (`GET /extensions`).
- Install a packaged extension (`.marasi-ext` zip archive via `--file` or piped stdin, or from the local library via `--package-id`) with `extension install` (`POST /extensions`), optionally reattaching dormant data with `--reattach-from`.
- Pack a folder and put it over the installed copy with `extension push [DIR]` (`POST /extensions?replace=true`), or replace the project's copy with the library's with `extension update EXTENSION`. Both keep the UUID, documents and enabled state, and leave changed bytes `untrusted`.
- Hot reload a folder with `extension push [DIR] --watch` (`POST /extensions?replace=true&approve=true` on every save): each save is `enabled` in one `extension.updated` event, a save that does not load leaves the running version alone, and the watch exits 1 when the open project changes. The installation has `development: true` until any other install, push or update, also after a service restart.
- Review and approve an installed extension with `extension approve UUID`: it prints the version, digest, permissions, any data warning and settings on stderr, then sends that digest and any `--set KEY=VALUE` (`POST /extensions/{id}/approve`).
- Read one extension's metadata, trust status, permissions, manifest, and index with `extension get UUID` (`GET /extensions/{id}`).
- Read and change the settings an extension declares with `extension settings get EXTENSION [KEY]` and `extension settings set EXTENSION [KEY=VALUE...] [--reset KEY]`. They live in one `marasi.settings` document, and a running extension reads a change without a reload.
- Read the bounded in-memory log ring buffer (print output and hook/route Lua runtime errors) with `extension logs UUID` (`GET /extensions/{id}/logs`).
- Follow live-only `extension.log` and `extension.event` notifications with `events`.
- Invoke an exported `routes.lua` handler with `extension call UUID ROUTE` (`POST /extensions/{id}/fn/{route}`), passing JSON via `--input`, `--file`, or piped stdin (default `{}`).
- Run an action from the manifest with `extension run UUID ACTION [ID...]` (`GET /extensions/{id}`, then `POST /extensions/{id}/fn/{route}`): it prints the message and an `open:` line on stdout.
- Receive a `notify` event, whose payload is exactly `{"message","open"?}`, with `events`.
- Change each message of a streamed pair, such as a gRPC call, from a `hooks.lua` `stream_message` hook (requiring `hooks:write`); its recipe is in [streamed pair](streamed-pair.md).
- Enable or disable a trusted extension with `extension enable UUID` and `extension disable UUID` (`POST /extensions/{id}/enable`).
- Uninstall an extension and its owned scope rules with `extension remove UUID` (`DELETE /extensions/{id}`), preserving owned documents in a dormant record unless `--delete-data` is passed.
- Read the Lua API reference with `extension api [NAME]`. It needs no service.

## How to get to it (user POV)

Start a service first. Build or obtain a `.marasi-ext` zip package containing `manifest.json`, optional `hooks.lua`/`routes.lua`/`lib/`, and a matching `index.json`. Install it with `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" extension install --file "$PKG" --json`, copy its installation `id`, and approve it with `extension approve "$EXT_ID"`.

## Driving it with shell and curl

Build a `.marasi-ext` archive with `manifest.json` (`id`, `name`, `version`, `permissions: ["hooks:read", "scope:write"]`), `hooks.lua` (`return { request = function(req) end }`), `routes.lua` (`return { echo = function(input) print("called:" .. input.msg); marasi:emit("ping", { ok = true }); return { echo = input.msg } end }`), and matching `index.json`.

Run `extension install --file "$PKG" --json` and require `status` `"untrusted"` and an installation `id`. Run `extension list --json` and require that `id` with `status` `"untrusted"`. Run `extension call "$EXT_ID" echo --input '{"msg":"nope"}' --json` and require refusal `extension_untrusted`.

POST `{"digest":"<64 zeros>"}` to `/extensions/$EXT_ID/approve` on the control socket and require 409 `extension_changed` with the extension still `untrusted`. Run `extension approve "$EXT_ID"` and require `hooks:read` and `scope:write` with descriptions on stderr, no data warning (it appears only for `hooks:write` or `network`), then `extension <id> approved`; require `status` `"enabled"` from `extension get "$EXT_ID" --json`. Run `extension get "$EXT_ID"` and require `status: enabled` and `routes: echo`. Start `events --json` in the background, then run `extension call "$EXT_ID" echo --input '{"msg":"verify"}'` and require `{"echo":"verify"}` on stdout and live `extension.log` + `extension.event` frames (with no SSE `id:`) on the event stream. Run `extension logs "$EXT_ID"` and require `info [print] called:verify`.

Run `extension disable "$EXT_ID"` and require `extension call "$EXT_ID" echo --json` to fail with `extension_disabled`. Run `extension enable "$EXT_ID"` and require `extension call "$EXT_ID" echo --input '{"msg":"back"}'` to succeed. Run `extension remove "$EXT_ID" --delete-data` and require `extension get "$EXT_ID" --json` to fail with `not_found`.

For actions, `extension pack examples/extensions/auto-highlighter --output "$PKG"`, install and approve it, then run `extension run tfkr/auto-highlighter highlight "$PAIR_ID"` and require `Highlighted 1 request`, and `extension run tfkr/auto-highlighter show-highlighted` and require `open: query highlight = 3`. Require the first without an id, and the second with one, to fail without a route call.

For the reference, run `extension api` with no service and require the `HOOKS`, `LIBRARIES`, and `TYPES` headings plus `marasi.regex`, `documents`, `state`, `traffic`, `logbook`, and `launchpad`. Run `extension api marasi.strings.upper --json` and require `kind` `"function"`, `name` `"marasi.strings:upper"`, `vm` `"both"`, and `effect` `"pure"`.

## Gotchas

- `extension install` accepts `--file`, `--package-id`, or piped stdin; `--file` and `--package-id` cannot be combined, and a TTY stdin without flags fails.
- Newly installed packages start `untrusted` with zero Lua VMs allocated until `extension approve UUID` trusts their canonical digest and declared permissions on the instance machine.
- A package whose `index.json` does not match its evaluated `hooks.lua`/`routes.lua` exports is quarantined on approve into `status: "error"` (`error_code: "index_mismatch"`) with zero Lua VMs.
- `extension call` sends a single JSON value (default `{}`) to `POST /extensions/{id}/fn/{route}` and writes the route's JSON return value directly to stdout in both human and `--json` modes. A missing route returns `function_not_found`.
- `extension run` needs `--yes` for an action with `confirm`, and at most 1,000 ids. An `open` in an undocumented form is ignored.
- `extension logs` reads the bounded 500-entry ring buffer (`{time, level, source, text}`) capturing `print`, hook errors, and route errors.
- `extension.log` and `extension.event` are live-only (no SSE `id:`, never stored in the core replay buffer).
- `extension remove` preserves owned project documents under a dormant `removed` record by default; pass `--delete-data` to delete owned documents and attachments permanently.
- `extension api` ignores `--instance` and the service. An unknown NAME exits 1 with `no Lua API entry named`.
- Extensions belong to the currently open project. After `project open`, list again rather than reusing installation UUIDs from the previous project.
