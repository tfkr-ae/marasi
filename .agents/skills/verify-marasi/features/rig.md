# Rig

Users inspect, install, approve, call, enable, disable, and remove packaged Lua rigs in the open project.

## Sub-features

- List installed rigs with `rig list` (`GET /rigs`).
- Install a packaged rig (`.marasi-rig` zip archive via `--file` or piped stdin, or from the local library via `--package-id`) with `rig install` (`POST /rigs`), optionally reattaching dormant data with `--reattach-from`.
- Pack a folder and put it over the installed copy with `rig push [DIR]` (`POST /rigs?replace=true`), or replace the project's copy with the library's with `rig update RIG`. Both keep the UUID, documents and enabled state, and leave bytes this machine has not approved `untrusted`.
- Hot reload a folder with `rig push [DIR] --watch` (`POST /rigs?replace=true&approve=true` on every save): each save is `enabled` in one `rig.updated` event, a save that does not load leaves the running version alone, and the watch exits 1 when the open project changes. The installation has `development: true` until any other install, push or update, also after a service restart.
- Review and approve an installed rig with `rig approve UUID`: it prints the version, digest, permissions, any data warning and settings on stderr, then sends that digest, `settings_token` when the rig declares settings, and any `--set KEY=VALUE` (`POST /rigs/{id}/approve`). A stale `settings_token` is refused with 409 `rig_settings_changed`, and a digest that is not the installed one with 409 `rig_changed`, approving and saving nothing.
- Read one rig's metadata, trust status, permissions, manifest, and index with `rig get UUID` (`GET /rigs/{id}`).
- Read and change the settings a rig declares with `rig settings get RIG [KEY]` and `rig settings set RIG [KEY=VALUE...] [--reset KEY]`. They live in one `marasi.settings` document, and a running rig reads a change without a reload.
- Read the bounded in-memory log ring buffer (print output and hook/route Lua runtime errors) with `rig logs UUID` (`GET /rigs/{id}/logs`).
- Follow live-only `rig.log` and `rig.event` notifications with `events`.
- Invoke an exported `routes.lua` handler with `rig call UUID ROUTE` (`POST /rigs/{id}/fn/{route}`), passing JSON via `--input`, `--file`, or piped stdin (default `{}`).
- Run an action from the manifest with `rig run UUID ACTION [ID...]` (`GET /rigs/{id}`, then `POST /rigs/{id}/fn/{route}`): it prints the message and an `open:` line on stdout.
- Receive a `notify` event, whose payload is exactly `{"message","open"?}`, with `events`.
- Change each message of a streamed pair, such as a gRPC call, from a `hooks.lua` `stream_message` hook (requiring `hooks:write`); its recipe is in [streamed pair](streamed-pair.md).
- Enable or disable a trusted rig with `rig enable UUID` and `rig disable UUID` (`POST /rigs/{id}/enable`).
- Uninstall a rig and its owned scope rules with `rig remove UUID` (`DELETE /rigs/{id}`), preserving owned documents in a dormant record unless `--delete-data` is passed.
- Pack a folder into a `.marasi-rig` file, writing its `index.json`, with `rig pack [DIR] [--output FILE]`.
- Keep packages in the machine's rig library with `rig library list|add|remove|auto-include`, and set the values new projects and fresh installs start with through `rig library settings get|set|reset`.
- Set the secrets a manifest declares with `rig secret list|set|remove`.
- List and revoke the digests this machine trusts with `rig trust list|revoke`.
- Read the Lua API reference with `rig api [NAME]`. It needs no service.

## How to get to it (user POV)

Start a service first. Build or obtain a `.marasi-rig` zip package containing `manifest.json`, optional `hooks.lua`/`routes.lua`/`lib/`, and a matching `index.json`. Install it with `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" rig install --file "$PKG" --json`, copy its installation `id`, and approve it with `rig approve "$RIG_ID"`.

## Driving it with shell and curl

Build a `.marasi-rig` archive with `manifest.json` (`id`, `name`, `version`, `permissions: ["hooks:read", "scope:write"]`), `hooks.lua` (`return { request = function(req) end }`), `routes.lua` (`return { echo = function(input) print("called:" .. input.msg); marasi:emit("ping", { ok = true }); return { echo = input.msg } end }`), and matching `index.json`.

Run `rig install --file "$PKG" --json` and require `status` `"untrusted"` and an installation `id`. Run `rig list --json` and require that `id` with `status` `"untrusted"`. Run `rig call "$RIG_ID" echo --input '{"msg":"nope"}' --json` and require refusal `rig_untrusted`.

POST `{"digest":"<64 zeros>"}` to `/rigs/$RIG_ID/approve` on the control socket and require 409 `rig_changed` with the rig still `untrusted`. Run `rig approve "$RIG_ID"` and require `hooks:read` and `scope:write` with descriptions on stderr, no data warning (it appears only for `hooks:write` or `network`), then `rig <id> approved`; require `status` `"enabled"` from `rig get "$RIG_ID" --json`. Run `rig get "$RIG_ID"` and require `status: enabled` and `routes: echo`. Start `events --json` in the background, then run `rig call "$RIG_ID" echo --input '{"msg":"verify"}'` and require `{"echo":"verify"}` on stdout and live `rig.log` + `rig.event` frames (with no SSE `id:`) on the event stream. Run `rig logs "$RIG_ID"` and require `info [print] called:verify`.

Run `rig disable "$RIG_ID"` and require `rig call "$RIG_ID" echo --json` to fail with `rig_disabled`. Run `rig enable "$RIG_ID"` and require `rig call "$RIG_ID" echo --input '{"msg":"back"}'` to succeed. Run `rig remove "$RIG_ID" --delete-data` and require `rig get "$RIG_ID" --json` to fail with `not_found`.

For the library, trust and secrets, give the manifest a `settings` entry `greeting` (default `hi`), a `secrets` entry `API_KEY`, and an action with `confirm`. `rig pack`, then `rig library add --file "$PKG"`, `rig library list`, `rig library settings set <package-id> greeting=lib`, `settings get` (`SOURCE` `global`), `settings reset <package-id> greeting`, and `rig library auto-include <package-id> on` then `off`. `rig secret set <package-id> API_KEY --file F`, `secret list` (never the value), and require `marasi:secrets():get("API_KEY")` to be set in a route. Approve with `--set greeting=yo` and require it in `rig settings get`. The action run without `--yes` is refused. Edit the folder and `rig push` (`untrusted`), approve, `rig library add <package-id>`, push another change, then `rig update` to return to the library's copy. Under `rig push --watch`, a saved change is `enabled` with `development` true. `rig trust revoke DIGEST` turns the installed rig `untrusted` until approved again. `rig remove` then `rig install --reattach-from UUID` keeps the installation id. Finish with `rig secret remove` and `rig library remove`.

For actions, `rig pack examples/rigs/auto-highlighter --output "$PKG"`, install and approve it, then run `rig run tfkr/auto-highlighter highlight "$PAIR_ID"` and require `Highlighted 1 request`, and `rig run tfkr/auto-highlighter show-highlighted` and require `open: query highlight = 3`. Require the first without an id, and the second with one, to fail without a route call.

For the reference, run `rig api` with no service and require the `HOOKS`, `LIBRARIES`, and `TYPES` headings plus `marasi.regex`, `documents`, `state`, `traffic`, `logbook`, and `launchpad`. Run `rig api marasi.strings.upper --json` and require `kind` `"function"`, `name` `"marasi.strings:upper"`, `vm` `"both"`, and `effect` `"pure"`.

## Gotchas

- `rig install` accepts `--file`, `--package-id`, or piped stdin; `--file` and `--package-id` cannot be combined, and a TTY stdin without flags fails.
- A package whose digest this machine has not approved installs `untrusted`, with zero Lua VMs, until `rig approve`. A digest already approved here installs `enabled` when the rig has no saved data, whatever `rig install --help` says. Reattaching saved data leaves it `untrusted`.
- A package whose `index.json` does not match its evaluated `hooks.lua`/`routes.lua` exports is quarantined on approve into `status: "error"` (`error_code: "index_mismatch"`) with zero Lua VMs.
- `rig call` sends a single JSON value (default `{}`) to `POST /rigs/{id}/fn/{route}` and writes the route's JSON return value directly to stdout in both human and `--json` modes. A missing route returns `function_not_found`.
- `rig run` needs `--yes` for an action with `confirm`, and at most 1,000 ids. An `open` in an undocumented form is ignored.
- `rig logs` reads the bounded 500-entry ring buffer (`{time, level, source, text}`) capturing `print`, hook errors, and route errors.
- `rig.log` and `rig.event` are live-only (no SSE `id:`, never stored in the core replay buffer).
- `rig remove` preserves owned project documents under a dormant `removed` record by default; pass `--delete-data` to delete owned documents and attachments permanently.
- `rig api` ignores `--instance` and the service. An unknown NAME exits 1 with `no Lua API entry named`.
- Rigs belong to the currently open project. After `project open`, list again rather than reusing installation UUIDs from the previous project.
