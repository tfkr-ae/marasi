# Scope

Users manage the open project's scope (its rules, default policy and switch) and test whether a URL falls inside it without sending traffic. Scope is stored in the project and matched in Go; there is no Compass extension (docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md). A change applies to the next request and survives reopening the project.

## Sub-features

- List the switch, the default policy and every rule with `scope list`.
- Add, update and remove project rules with `scope rule add|update|remove`.
- Set the default policy with `scope default in|out`; switch scope with `scope enable|disable`.
- Keep machine-wide global scope rules with `scope global list|add|update|remove`; each open project carries a copy (owner `global`, `owner_id` the global's id, `orphaned`, `builtin`). A global and a copy have `builtin` true when the id is a shipped built-in's.
- Check one URL with `scope check <url>`: the verdict, the deciding rule and `scope_enabled`.
- Follow changes live with `events`: `scope.updated` and `scope.globals.updated`.

## How to get to it (user POV)

Start a service first. Run `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" scope list` to read the scope, and `scope check <url>` to test a URL.

## Driving it with shell and curl

Run `scope list --json` on a fresh project and require `{"enabled":true,"default":"in","rules":[]}`. Until the built-in noise rules land (ticket 05), a fresh project has no rules.

Run `scope rule add include --host '(.*\.)?target\.example' --note target --json` and require a rule with an `id`, `owner` `project`, `enabled` true and empty `scheme`, `port` and `path`. Run `scope rule add exclude --path '/admin.*' --json`. Run `scope default out`. Then `scope check https://www.target.example/x --json` requires `in_scope` true and `rule.id` the include's id; `scope check https://target.example/admin/users --json` requires false and the exclude's id; `scope check https://other.example/ --json` requires false and `rule` null. `scope check target.example.evil.net` is false: each pattern matches its whole part.

Proxy a request to an origin the rules put out of scope and require it to reach the origin and not appear in `traffic list`. Run `scope disable`, send it again, and require it stored. Run `scope rule update <id> --disable` and `scope rule remove <id>` and require `scope list` to show each change.

Run `scope rule add include --host '('` and require failure with `adding scope rule: invalid_scope_rule: invalid scope rule: host pattern: error parsing regexp: missing closing ): `(``.

Run `scope global add exclude --host 'noise\.example' --json` and require an `id` (a UUID). `scope list --json` then requires a rule with `owner` `global`, `owner_id` that id and `orphaned` false. `scope rule remove <copy id>` and `scope rule update <copy id> --host x` fail with `scope_rule_owner_forbids`; `scope rule update <copy id> --disable` succeeds. `scope global update <id> --note changed` changes the copy's note and leaves it disabled. `scope global remove <id>` removes the copy. With a second instance on the same `--config-dir`, a global change reaches its project only when that project next opens. A project opened with another `--config-dir` shows the copy `orphaned` true, and then `scope rule remove <copy id>` succeeds.

## Gotchas

- An exclude that matches wins over any include. Rules have no order. The deciding rule is the lowest id among the matching enabled excludes, otherwise among the matching enabled includes.
- Patterns are RE2 and anchored: `target\.example` does not match `www.target.example`. Host has no port; port is the effective port (443 for https). The query string is never matched.
- `scope check` gives the rules' answer even while scope is switched off; `scope_enabled` says whether it applies to traffic. While scope is off, everything is proxied and stored.
- Launches and Armory runs are always in scope and stored.
- A disabled rule takes no part in matching.
- Every write publishes one `scope.updated` with the same body as `scope list --json`. `scope check` and `scope list` publish nothing.
- Every `scope global add|update|remove|reset`, and an open that gives a new built-in, publishes `scope.globals.updated` with the same body as `scope global list --json`, before any `scope.updated` it causes. Toggling a global's enabled flag publishes it and no `scope.updated`.
- `POST /scope/rules/check` (no CLI command) answers 200 for a URL that does not parse, with `valid` and `patterns` but no `tested_url` or `matches`; only a malformed body is a 400.
- JSON escapes `&` in `tested_url` as `&`. Decode the JSON before comparing. `tested_url` is the normalized URL; a schemeless input gains `https://`.
- An empty `scope list` prints only the `enabled:` and `default:` lines. `--json` keeps `rules` as `[]`.
- An empty or unparseable URL fails with `checking scope: bad_request`. A missing instance fails with `instance $VERIFY_INSTANCE is not running`.
