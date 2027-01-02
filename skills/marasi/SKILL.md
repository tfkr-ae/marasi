---
name: marasi
description: Use the Marasi CLI to capture and inspect proxy traffic, launch edited requests, build and run rigs (extensions) or Workshop Lua scripts and Bench hooks, record test cases and findings with their evidence, and export reports.
metadata:
  version: SKILL_VERSION
---

# Marasi

Marasi is a local HTTP/HTTPS intercepting proxy. A service instance owns a proxy listener and an open project. The project is a `.marasi` SQLite database holding captured traffic and assessment records.

This is skill version `SKILL_VERSION`. Before anything else, run `marasi skill --version`. When it prints another version, the installed marasi ships a newer skill: read `marasi skill` and follow it instead of this copy for the session, and tell the user to refresh the saved copy with `marasi skill > PATH_OF_THIS_FILE`.

Every command group and subcommand has `--help` listing its flags, fields and errors. Read it before using a command for the first time; this skill holds what `--help` cannot: workflow, safety and traps. A few areas have a reference, printed by `marasi skill TOPIC`:

| Topic | Read it before you |
| --- | --- |
| `remote` | give the control API a network address, set a control password, pair a device, or drive an instance with `--remote` |
| `streams` | read, hold, edit, inject into or replay a gRPC, gRPC-Web or Connect call, a server-sent event stream or NDJSON, or add a protobuf schema |
| `armory` | create an Armory template or run, or fuzz a gRPC call |

## Select the instance and project

Carry the same `--config-dir` and `--instance` on every command in a session. Prefer `--json` and check the exit code before consuming output. Commands that write certificate or artifact bytes need their normal output mode.

Inspect existing instances before starting or changing one:

```sh
marasi --config-dir "$CONFIG_DIR" service list --json
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" service status --json
```

Use an existing instance only when the user has selected it. Before making changes, confirm that status names the intended `instance` and absolute `project` path.

For a new session, choose an unused instance name. A project is locked by the instance that opens it, so concurrent instances need different projects. Keep a custom config directory short and absolute: the control socket `<config-dir>/instances/<instance>.sock` must fit in 103 bytes.

```sh
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" service start \
  --project-name "$PROJECT" --address 127.0.0.1 --port 0 --json
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" service status --json
```

`--project-name` selects `<config-dir>/projects/<name>.marasi`; `--project /absolute/path.marasi` selects a file elsewhere. `--port 0` picks a free port. Proceed only when status reports `running`, the intended instance and project, and a non-empty `proxy_listener`. To switch projects, run `project open --name NAME` or `project open --path PATH`, then read `service status` again.

Status reports `run_id`, which changes every time the instance process starts. When it differs from the value you last read, the instance restarted: read again any state you cached. Status also reports `api`, the API level. To decide whether a client supports an instance, compare `api`, never `version`.

Every global flag can come from an environment variable, named in its `--help` as `(env MARASI_X)`. A passed flag wins over its variable.

## Capture traffic

Set `PROXY_LISTENER` from status, not from the port you asked for. `--noproxy ''` stops curl's `NO_PROXY` from bypassing the proxy, localhost included. For HTTPS, give the client the running instance's CA rather than changing the system trust store:

```sh
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" certificate get > "$CA_FILE"
curl --noproxy '' --proxy "http://$PROXY_LISTENER" --cacert "$CA_FILE" "$TARGET_URL"
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" traffic list \
  -q "host = \"$TARGET_HOST\" AND path = \"$PATH_PREFIX*\"" --limit 20 --json
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" traffic get "$REQUEST_ID" --json
```

A capture is complete when `traffic get` returns the matching request and response. A client response alone does not prove that Marasi captured the exchange.

To drive a browser, start it through Marasi, which is the only way its proxy switches and certificate trust reach Chrome. It needs a Chrome executable registered with `chrome path add` (see `chrome --help`):

```sh
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" chrome start --cdp --json
```

Pass `cdp.http` to Playwright's `chromium.connectOverCDP` or Puppeteer's `connect({ browserURL })`, or `cdp.ws` to a raw CDP client. Run the same command again whenever you need the endpoint. `reused: true` means the Chrome profile was already running and can carry another session's tabs and cookies. `chrome_running_without_cdp` means the profile is open without CDP: ask the user to close it, or start another profile with `--profile`.

<!-- shared: browser-view -->
To show the user how a captured response renders, give them `http://marasi/view/REQUEST_UUID` to open in a browser that uses the proxy listener. It takes the pair's UUID, not its number, and serves the stored response once, without reaching the origin; everything the page then loads goes to the live site. It can replace the browser's cookies with the stored `Set-Cookie`.
<!-- /shared -->

## Read traffic

`traffic list` returns the newest page, oldest first within it, so the newest pair is the last row. For older pages, pass `next_cursor` with `--cursor` and the first page's `as_of` with `--as-of`, keeping the same `-q` and `--order-by`. Each pair has a UUID `id` and a `number`, its `#` in capture order.

In JSON, `request.raw` and `response.raw` are base64: decode them before reading or editing. A streamed pair, such as a gRPC call, has empty bodies and keeps its messages separately (see `marasi skill streams`).

<!-- shared: http2-text -->
A pair carried over HTTP/2 is stored as text: a request line `GET /path HTTP/2`, then pseudo-header lines such as `:authority: example.com`, then the fields; read it as HTTP/1 by skipping lines that start with `:`.
<!-- /shared -->

## Search traffic

`traffic list -q` takes an AIP-160 query; `traffic list --help` lists every field and the operators it takes. The traps:

<!-- shared: query-traps -->
- **Contains:** header and body text, notes, metadata and messages use `:`, ignoring case, with at least 3 characters. Bare text searches heads, bodies, notes, metadata, messages, and linked findings and test cases.
- **Exact:** `host`, `scheme`, `path` and `content_type` use `=` or `!=` with exact case; a `*` at either end is a wildcard.
- **Quoting:** quote strings and UUIDs, and timestamps as RFC 3339. Leave numbers and booleans bare: `metadata.<key>` is type-strict.
- **Precedence:** OR binds tighter than AND, so `a AND b OR c` means `a AND (b OR c)`. Add parentheses whenever you mix them.
- **Links:** `launchpad = "<id>"`, `finding = "<id>"` and `test_case = "<id>"` match linked pairs, and `:*` matches pairs linked to any. Prefer `launchpad` over `metadata.launchpad_id`, which misses linked captured traffic. To leave out what an Armory run, a launch or a rig sent, use the source exclusion (`armory`, `launchpad`, `rig`) rather than a query: `NOT launchpad:*` also hides linked captured traffic.
- **Regex:** `regex(field, "pattern")` uses Go RE2, unanchored and case-sensitive unless it starts with `(?i)`. Write each backslash twice (`"\\d"`). On text fields (`request_body`, `response_head`, `note` and the like) the pattern needs a literal of 3 characters in a row. Anchor `regex(status_code, "^5\\d\\d$")`, or `"4"` also matches 204.
- **Absence:** while `index.complete` is `false`, text searches can miss older traffic. Only the first 256 KB of each body is searched; `index_cut` marks a pair whose body was cut. In either case an empty result proves nothing: read the pair yourself.
<!-- /shared -->

Put `-q` values such as these in single quotes:

<!-- shared: query-examples -->
```
status_code >= 500 AND host = "*.example.com"
method = "POST" AND (path = "/api/*" OR path = "/graphql")
response_body:"password" OR response_head:"set-cookie"
launchpad:* AND NOT finding:*
finding.severity = "high" AND finding.cvss_score >= 7.0
regex(path, "^/v\\d+/users/\\d+$")
regex(response_body, "card=\\d{16}")
```
<!-- /shared -->

`traffic validate` checks a query without running it. For a query with a content condition, each JSON item carries `matched_in`, naming the sources that matched.

## Record the assessment

The GUI's **Logbook** is the project's test cases and findings shown together. It has no command of its own: "add it to the Logbook" means `test-case` or `finding`.

<!-- shared: records -->
- A **test case** records one thing you tested, with what you did and saw.
- A **finding** records a vulnerability you confirmed. File it under the test case that found it.
- A **retest** records one remediation check on a finding (`Fixed`, `Partial`, or `Vulnerable`) with its own timestamp, Markdown note, and linked traffic—never mix retest notes or traffic into the finding's original write-up or evidence.
- **Evidence** is the pairs that show it: the request that triggers the behaviour and the response that shows it. Link them to the record (or to the retest).
- **Artifacts** belong strictly to a finding or a test case (never to a retest). Cite a record's own artifacts inline in Markdown fields (`writeup`, `treatment_plan`, retest `note`, or test case `note`) as `![caption](artifact:<id>)` for images and `[label](artifact:<id>)` for other files; exported reports resolve them automatically.
- A **launchpad** is a workbench for editing and resending requests. Group the pairs you are replaying in one. Record what you tested and found in test cases and findings, and link the launched pairs that prove it.
<!-- /shared -->

Put what you did and saw in `--note`. `test-case checklist` lists predefined test cases to start from. File a finding under its test case with `--test-case`. Link evidence as you create the record with `--request`, repeated for each pair, or later with `test-case link` and `finding link`.

Score a finding with the full CVSS 3.1 base vector, prefix included, and let Marasi work out the score. Set `--severity` to the score's rating: 0.1–3.9 Low, 4.0–6.9 Medium, 7.0–8.9 High, 9.0–10.0 Critical, and Informational for no score.

```sh
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" test-case create \
  --title "$TEST_TITLE" --category Authorization --note "$WHAT_YOU_DID" --request "$REQUEST_ID" --json
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" finding create \
  --title "$FINDING_TITLE" --test-case "$TEST_CASE_ID" --severity High \
  --cvss-vector 'CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:N' \
  --writeup "$WRITEUP" --request "$REQUEST_ID" --request "$PROOF_ID" --json
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" finding list-requests "$FINDING_ID" --json
```

A record is done when `list-requests` returns every pair that proves it. Attach files such as screenshots with `artifact`, to either a test case or a finding, and record remediation checks with `finding retest`.

## Launch edited requests

```sh
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" launchpad create --name "$NAME" --json
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" launchpad link "$LAUNCHPAD_ID" --request "$REQUEST_ID"
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" launchpad launch "$LAUNCHPAD_ID" \
  --scheme https --raw-file "$REQUEST_FILE" --json
```

Normal `launch` parses the HTTP text, recalculates HTTP/1.1 `Content-Length`, runs rigs and Checkpoint, and stores a new pair whose id is the launch id. A request line ending `HTTP/2` goes over HTTP/2 and never falls back to HTTP/1.1. To connect to a different origin or SNI while keeping hooks active, pass `--host` (and `--tls`/`--sni`); to send malformed framing, wrong `Content-Length`, or non-HTTP bytes untouched (skipping rigs and Checkpoint), pass `--raw`. For hand-written HTTP/2 frames over TLS, add `--alpn h2` to the raw launch or to `launchpad connection open`, not `--protocol h2`, which frames requests itself and refuses raw launches; check `metadata.negotiated_alpn`, since the bytes are sent whatever the origin chose. To reuse one live TCP/TLS or HTTP/2 socket across launches (even from different launchpads), open a handle with `launchpad connection open` and pass `--connection` without `--host` or `--scheme`: a connection runs one launch at a time (`connection_busy`), never reconnects once closed (`connection_closed`), and closes if a launch is cancelled. To replay a captured pair, decode its `request.raw` into the file and edit it; for a streamed pair, write the file with `traffic request <pair-id>` instead (see `marasi skill streams`). A launch waits for its result; `--detach` returns at once, and `launchpad cancel` ends it. A failed launch exits non-zero with its id.

After a launch, run `traffic get <launch-id>` and check `metadata.launch.status`: `completed`, `cancelled`, or `failed` with `metadata.launch.reason`.

## Task map

Read the group's `--help`, then the subcommand's.

| Task | Command group | Guidance |
| --- | --- | --- |
| Annotate traffic | `notes`, `traffic metadata` | Metadata updates replace the whole JSON. |
| Change or delete many pairs | `traffic bulk` | Select with `--id`, `--ids-file`, or `-q` with the list page's `--as-of`. Nothing asks for confirmation, and `delete` also removes notes, links and logs. |
| Count, map or check traffic | `traffic count`, `traffic sitemap`, `traffic types`, `traffic validate` | `count --by status_code` counts per value. `sitemap --node` reads a node's children; repeat it for several levels. |
| Hold, edit, forward or drop traffic | `checkpoint` | An HTTP edit replaces the whole raw request or response, written in the form `checkpoint get` shows. A held item blocks its client until you forward or drop it, so resolve every item you hold. `forward` and `drop` take several ids. For held stream messages and trailers, see `marasi skill streams`. |
| Inspect or inject WebSocket messages | `websocket`, `traffic websocket` | `websocket messages <connection-id> -q` searches one connection's messages (pass `--payload-prefix` to avoid large payloads, then `websocket message <connection-id> <message-id>` for one in full). Injection and close need a live connection; choose the direction and opcode explicitly. |
| Read, change or test the scope | `scope` | A pattern matches the whole of one URL part, never the full URL: write `--host '(.*\.)?target\.com'`, not `https://target\.com/.*`. Out-of-scope traffic is never stored, so set scope before you browse. A rule with owner `global` is a machine-wide rule's copy: change it with `scope global`, not `scope rule`. Lua `add_rule` returns the id of an identical existing rule, whoever owns it, and never re-enables it. |
| Send traffic through an upstream proxy | `upstream` | The list is shared by every instance on the config directory; `upstream use` selects one for the open project. Test an entry with `upstream check <name> <url>` first: a broken one makes every request fail with a 502, and traffic never falls back to a direct connection. |
| Redirect a host without DNS | `waypoint` | Hosts-style text (`<override> <hostname>...`, optional `:port`, `#` comments, chaining); overrides dial address only, keeping `Host`/`:authority` and TLS SNI. Use `show`/`set` for whole text, or `add`/`update`/`remove` for surgical edits. |
| Change the proxy listener | `listener` | `start` and `update` need both `--address` and `--port`. Stopping it leaves the service running. |
| Manage projects | `project` | `project list` needs no instance. `project export` snapshots the open project without closing it; `rename`, `duplicate` and `delete` refuse the open project, and `delete` does not ask for confirmation. |
| Manage attack inputs | `wordlist` | `add` moves the source file: copy it first if the original must stay. |
| Export a report | `report` | Pass `--output` explicitly. Exports are drafts unless you pass `--draft=false`. `template add` moves the source file. |
| Watch live activity | `events` | A blocking stream. A fresh subscribe starts with `stream.connected` carrying the current event id; after a disconnect or a `stream.dropped` event, resume with `--last-event-id`, and a `stream.reset` event means re-read the state you need. |
| See totals | `dashboard` | Cheap to repeat. |
| Check background jobs | `jobs` | Reads report incomplete results until their job completes. |
| Diagnose the proxy | `logs` | Proxy logs, not traffic. |
| Store client settings | `settings` | Project-level client JSON; the client name `marasi` is reserved. For machine-level size limits and document quotas, use `service settings`. |
| Store project documents | `document` | Owner is `client` (`marasi` reserved) or `rig` UUID; pass `--if-match` on `update` or `rename` for concurrent writes, and use `document attachment` for binaries. |
| Run Workshop scripts and Bench hooks | `workshop` | `workshop run`, `workshop hook status\|attach\|detach`, `workshop snippet list\|get\|save\|delete [--library]`, and `workshop history [runs\|hooks]`. |
| Update Marasi | `update`, `service restart` | Install only when the user asks. `service restart` ends Armory runs and launches and refuses while Checkpoint items are held. |

## Rigs

A rig (also called an extension) is a Lua package (`.marasi-rig`) installed into the open project. None of its code runs until its digest is approved on this machine and any saved project data is reviewed.

Clients and Workshop can also read an installed rig's source files regardless of status (`GET /rigs/{id}/files`), install or replace a rig from a JSON `files` payload (`POST /rigs`), and export an installed rig as a `.marasi-rig` archive (`GET /rigs/{id}/archive`).

<!-- shared: rig-interfaces -->
For building Rig interfaces (HTML/Svelte UIs) in Marasi App, read the `marasi-rig-ui` skill in `tfkr-ae/marasi-app` at `skills/marasi-rig-ui/`.
<!-- /shared -->

<!-- shared: rig-approval -->
**Not written by you** (installed or updated for the user, or in a project someone shared): leave the approval to the user, unless they said otherwise. Approving grants every permission at once and asks for no confirmation, so first show them the rig's permissions and settings.
<!-- /shared -->

`rig get RIG --json` holds both. Then give them the `rig approve` command to run. A one-off `rig push` also waits for it.

**Written by you**, develop it in a folder:

<!-- shared: rig-files -->
1. Write `manifest.json` and any of `hooks.lua`, `routes.lua` and `lib/`. Packing generates `index.json`. Load modules under `lib/` without the `lib/` prefix: `require("foo")` loads `lib/foo.lua` and `require("a.b")` loads `lib/a/b.lua` (never `require("lib.foo")`). A complete example to copy is `examples/rigs/auto-highlighter` in the `tfkr-ae/marasi` repository.
<!-- /shared -->
2. Run `rig push DIR --watch` in the background. Starting it approves every save, with any permission it adds, so keep only code you have read in the folder.
3. After each save, read the watch's output until it reports that save. `pushed as` means the new version is in the project; an error means the previous one is still there. Then exercise the change with `rig call`, `rig run` or proxied traffic, and read `rig logs`.
4. Interrupt the watch when the rig works. It also ends by itself when the open project changes: open the right project before you start it again.

Read the Lua API for the installed version before writing hooks or routes:

```sh
marasi rig api
marasi rig api marasi.strings
marasi rig api traffic
marasi rig api req
```

<!-- shared: lua-calls -->
- Call library functions and object methods with `:`, as in `marasi.strings:upper(s)` and `request:method()`. A call with `.` passes the wrong arguments.
- The sandbox has no `string`, `io` or `os`; use `marasi.strings`, `marasi.regex`, and the other `marasi.*` libraries.
<!-- /shared -->
<!-- shared: rig-hooks -->
- `hooks.lua` returns a table with any of `request`, `response`, `ws_message`, and `stream_message` (requires `hooks:read` to observe/annotate or `hooks:write` to mutate/drop/skip). `routes.lua` returns named JSON-in/JSON-out handlers (the rig's routes) and may also export an optional `on_load` startup function (not externally callable) that runs in the Routes VM before traffic hooks activate to hydrate `marasi:state()` from `marasi:documents()`. Under `traffic:read`, `routes.lua` can read stored HTTP pairs (`marasi:traffic()`), WebSocket connections/messages (`marasi:websocket()`), and streamed pair messages (`marasi:streams()`). From `hooks.lua` (or its `send_async` callbacks), call `marasi:dispatch(route, payload)` to asynchronously hand JSON payloads (up to 256 KiB, bounded queue of 64) to a route for durable persistence without blocking proxied traffic. Declare configuration the researcher chooses as `settings` in the manifest, which Lua can only read (`marasi:settings()`). Store the rig's own data in project `document`s (`marasi:documents()` in `routes.lua`).
- `RequestBuilder` (requires `network`, not `hooks:write`, including editing builder headers and URLs) does not follow redirects by default, strips `Accept-Encoding` when cloning a request, keeps cookies in sync with `Cookie` header edits, and returns the stored pair UUID from `res:id()` on captured responses.
- A Lua error in a hook is written to the rig's log and the item continues. A timed-out or interrupted hook fails open under `hooks:read` and drops the item under `hooks:write`.
- Scope rules a rig adds with `marasi:scope():add_rule{…}` (requires `scope:write`) belong to it: you can enable or disable them, but not change or remove them, and removing the rig deletes them. By contrast, `marasi:waypoints()` (`waypoints:read` in hooks and routes; `waypoints:write` in routes and Workshop Bench scripts) reads and edits the project's single hosts text directly.
<!-- /shared -->

## Workshop

Use `workshop` for ad-hoc Bench scripts and live Bench hooks without packaging a rig:

- `workshop run` executes a Lua file, stdin (`-`), or saved `--snippet` in a fresh Routes-like VM with full project and network access (30 s default deadline) and records it in bounded Run History (`workshop history runs`).
- `workshop hook attach` mounts one live Bench hook (`{ request, response, ws_message, stream_message }`) with full `hooks:write` and `network` capabilities; it stays active on the service instance across client disconnects until `workshop hook detach`, project switch, or restart, and saved hooks auto-reattach on trusted project reopen.
- `workshop snippet` manages saved `script` and `hook` snippets in the open project or (`--library`) the machine-local library, and `workshop history hooks` reads persisted Hook History.
<!-- shared: untrusted-hook -->
- **Shared projects:** when the hook's status is `untrusted_pending`, the project carries a Bench hook from another machine and zero Lua has run — never silently trust and attach it unless the user explicitly asks you to.
<!-- /shared -->

## Verify and finish

After each change, read the affected record or status. After an Armory run, inspect its traffic. After a report export or artifact download, inspect the output file. Report the instance, project, relevant ids and output paths, or the failed command and its error.

<!-- shared: clean-up -->
Then clean up what this session started: cancel pending launches you no longer need, close launch connections you opened, detach any Bench hook you attached, resolve held Checkpoint items, and restore interception settings you changed. Keep projects and exported evidence.
<!-- /shared -->

Stop event subscribers too, and stop only a service this session started:

```sh
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" service stop --json
```

Remove only temporary files this session created.
