# Scope

Users manage the open project's scope (its rules, default policy and switch) and test whether a URL falls inside it without sending traffic. Scope is stored in the project and matched in Go; there is no Compass extension (docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md). A change applies to the next request and survives reopening the project.

## Sub-features

- List the switch, the default policy and every rule with `scope list`.
- Add, update and remove project rules with `scope rule add|update|remove`.
- Set the default policy with `scope default in|out`; switch scope with `scope enable|disable`.
- Keep machine-wide global scope rules with `scope global list|add|update|remove`; each open project carries a copy (owner `global`, `owner_id` the global's id, `orphaned`, `builtin`). A global and a copy have `builtin` true when the id is a shipped built-in's. Marasi ships 9 built-in globals, the Chrome background-noise excludes, with fixed ids; a machine is given each one once, and `scope global reset` puts them back as shipped.
- Put a URL in or out of scope with `scope include <url>` and `scope exclude <url>`, which add, delete or re-enable project rules in one write.
- Check one URL with `scope check <url>`: the verdict, the deciding rule and `scope_enabled`.
- Follow changes live with `events`: `scope.updated` and `scope.globals.updated`.

## How to get to it (user POV)

Start a service first. Run `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" scope list` to read the scope, and `scope check <url>` to test a URL.

## Driving it with shell and curl

Run `scope list --json` on a fresh project of a fresh config directory and require `enabled` true, `default` `in` and 9 `rules`, all `action` `exclude`, `owner` `global`, `builtin` true and `orphaned` false: the built-in Chrome-noise excludes, whose hosts are `.*\.gstatic\.com`, `.*\.googleapis\.com`, `encrypted-tbn[0-9]+\.gstatic\.com`, `android\.clients\.google\.com`, `accounts\.google\.com` (with path `/ListAccounts`) and `.*\.gvt1\.com`, and whose paths are `.*/complete/search.*`, `.*GetAsyncData.*` and `.*/optimizationguide.*`. `scope global list --json` requires the same 9 globals, each `builtin` true. Then `scope check --json` on `www.gstatic.com`, `https://android.clients.google.com/c2dm/register3`, `https://accounts.google.com/ListAccounts?gpsia=1&source=ChromiumBrowser` and `https://edgedl.me.gvt1.com/edgedl/x` requires `in_scope` false naming the matching built-in; `https://accounts.google.com/signin/v2/identifier` and `https://example.com/path?q=1` require `in_scope` true with `rule` null.

Run `scope rule add include --host '(.*\.)?target\.example' --note target --json` and require a rule with an `id`, `owner` `project`, `enabled` true and empty `scheme`, `port` and `path`. Run `scope rule add exclude --path '/admin.*' --json`. Run `scope default out`. Then `scope check https://www.target.example/x --json` requires `in_scope` true and `rule.id` the include's id; `scope check https://target.example/admin/users --json` requires false and the exclude's id; `scope check https://other.example/ --json` requires false and `rule` null. `scope check target.example.evil.net` is false: each pattern matches its whole part.

Proxy a request to an origin the rules put out of scope (map the host to a local origin with `waypoint add`) and require it to reach the origin and not appear in `traffic list`. Run `scope disable`, send it again, and require it stored. Run `scope rule update <id> --disable` and `scope rule remove <id>` and require `scope list` to show each change.

Run `scope rule add include --host '('` and require failure with `adding scope rule: invalid_scope_rule: invalid scope rule: host pattern: error parsing regexp: missing closing ): `(``.

To prove `scope include` and `scope exclude`, run `scope exclude http://oos.example/admin --json` and require `status` `out`, `in_scope` false and an `added` project exclude with host `oos\.example` and path `/admin(/.*)?`. Run `scope include http://oos.example/admin --json` and require `in_scope` true and `deleted` that same rule. Run `scope include` on a URL a built-in exclude matches, such as `http://www.gstatic.com/x`, and require `in_scope` false, an `added` project include and `blocked_by` the built-in copy; a global or extension-owned rule is never edited or deleted by these commands. A URL with no path, or `/`, gives a host-only rule.

To prove `scope global reset`, run `scope global remove` on a built-in, `scope global update <built-in> --note changed` on another and `scope global add` a global of your own. Then `scope global reset --json` requires the removed built-in back, the changed one with its shipped note, and your own global kept, as `scope global list --json` gives them; the open project's copies follow. It publishes `scope.globals.updated`, then `scope.updated` when a copy changed.

Run `scope global add exclude --host 'noise\.example' --json` and require an `id` (a UUID). `scope list --json` then requires a rule with `owner` `global`, `owner_id` that id and `orphaned` false. `scope rule remove <copy id>` and `scope rule update <copy id> --host x` fail with `scope_rule_owner_forbids`; `scope rule update <copy id> --disable` succeeds. `scope global update <id> --note changed` changes the copy's note and leaves it disabled. `scope global remove <id>` removes the copy. With a second instance on the same `--config-dir`, a global change reaches its project only when that project next opens. `project open` naming the project that instance already has open returns at once and merges nothing; open another project and come back, or restart that instance. A project opened with another `--config-dir` shows a copy of one of the first machine's own globals `orphaned` true, and then `scope rule remove <copy id>` succeeds; copies of built-ins are not orphaned there, because the other machine was given the same built-ins with the same fixed ids, and `scope rule remove` on one fails with `scope_rule_owner_forbids`.

## Gotchas

- An exclude that matches wins over any include. Rules have no order. The deciding rule is the lowest id among the matching enabled excludes, otherwise among the matching enabled includes.
- Patterns are RE2 and anchored: `target\.example` does not match `www.target.example`. Host has no port; port is the effective port (443 for https). The query string is never matched.
- `scope check` gives the rules' answer even while scope is switched off; `scope_enabled` says whether it applies to traffic. While scope is off, everything is proxied and stored.
- Launches and Armory runs are always in scope and stored.
- A disabled rule takes no part in matching.
- Every write publishes one `scope.updated` with the same body as `scope list --json`. `scope check` and `scope list` publish nothing.
- Every `scope global add|update|remove|reset`, and an open that gives a new built-in, publishes `scope.globals.updated` with the same body as `scope global list --json`, before any `scope.updated` it causes. Toggling a global's enabled flag publishes it and no `scope.updated`.
- `POST /scope/rules/check` (no CLI command) answers 200 for a URL that does not parse, with `valid` and `patterns` but no `tested_url` or `matches`; only a malformed body is a 400.
- JSON does not escape `&` in `tested_url`: the control API writes `<`, `>` and `&` as they are (`service/routes.go`, `encode`). `tested_url` is the normalized URL; a schemeless input gains `https://`.
- An empty `scope list` prints only the `enabled:` and `default:` lines. `--json` keeps `rules` as `[]`.
- A URL with no scheme is read as https, with or without a port: `scope check www.gstatic.com:443/x` gives the answer and rule of `https://www.gstatic.com:443/x`, which is its `tested_url`.
- An empty or unparseable URL fails with `checking scope: bad_request`. A missing instance fails with `instance $VERIFY_INSTANCE is not running`.
