# Extension permissions use symmetric read/write keys and dial-time control blocking

Extensions previously shared an all-or-nothing Lua sandbox that exposed `marasi:config()` (host filesystem paths), mutable `extension_id` globals, unrestricted `marasi.repo` and `marasi:builder()` access, and project-wide `scope:set_default`. Meanwhile, splitting hook capabilities across four granular keys (`hooks:observe`, `hooks:modify`, `hooks:drop`, `hooks:skip`) broke symmetry with the rest of the permission taxonomy and made approval prompts harder to scan.

Extension capabilities are now governed by a symmetric **12-permission taxonomy** bound in Go execution context (removing the mutable `extension_id` global and `marasi:config()`):

- **Symmetric domain pairs (`read` / `write`):** `hooks:read`, `hooks:write`, `traffic:read`, `traffic:write`, `logbook:read`, `logbook:write`, `launchpad:read`, `launchpad:write`, `scope:read`, `scope:write`.
- **Capability flags:** `network`, `ui:navigate`.

Key boundaries:

1. **Hook permissions and own-pair annotations.** `hooks:read` allows `hooks.lua` execution with read-only wire inspection plus wire-transparent own-pair annotations (`set_metadata` keyed by stable `package_id`, and `set_highlight(1..8 | nil)` persisted atomically in `InsertRequest`/`InsertResponse` into `pair_highlight` and announced on `traffic.request`/`traffic.response`). `hooks:write` implies `hooks:read` and adds wire mutations, `drop()`, and `skip()`. Shipping `hooks.lua` without declaring `hooks:read` or `hooks:write` fails validation.
2. **Independent project API permissions and least privilege.** Project API `*:read` and `*:write` permissions stay independent. `scope:write` permits only `add_rule`, `update_rule`, and `remove_rule` on extension-owned rules; `set_default` is removed from Lua so extensions cannot alter the project-wide default policy. `launchpad:write` covers creating and organizing launchpads and entries, while triggering a live `launch(...)` from Lua requires **both** `launchpad:write` and `network` so launchpads cannot bypass the `network` exfiltration boundary.
3. **Exfiltration warnings and dial-time control-listener blocking.** Only `hooks:write` and `network` trigger the exfiltration warning on approval. Outbound requests from `network` (`marasi:request_builder()`, `send_async`, and Lua-triggered launches) keep loopback targets reachable for local app testing, but block Marasi's own control listener at **dial time** via `net.Dialer.Control` on the resolved peer IP and port (including wildcard binds `0.0.0.0`/`::` and IPv4-mapped IPv6) plus a pre-dial host/port check when routing through an upstream proxy, defeating DNS rebinding.
4. **Always-permitted own resources and `marasi.strings` + `marasi.regex`.** Own Documents (including binary attachments, refreshing `data_fingerprint` and emitting `document.*` events on writes), own declared Extension secrets (`marasi:secrets():get(key)` read live from `localstore`), `marasi:state()`, `marasi:emit()`, `marasi:log()`, and pure helpers require no permission key. Lua's `string` stdlib stays omitted rather than exposing a partial lookalike; string operations live under expanded `marasi.strings.*` (`index`, `last_index`, `join`, `trim_prefix`, `trim_suffix`, `repeat`, safe `format`) plus Go RE2 `marasi.regex.compile` / `match` (shared with Checkpoint's predicate VM), with `POST /extensions/validate` emitting targeted warnings when Lua code references `string.*` or string method syntax.

**Considered options:**

- **Keeping four hook permissions (`hooks:observe`, `hooks:modify`, `hooks:drop`, `hooks:skip`).** Rejected because four separate hook verbs complicate approval UX and diverge from the uniform `<domain>:read` / `<domain>:write` model.
- **Requiring `hooks:write` or `traffic:write` for own-pair `set_metadata` / `set_highlight`.** Rejected because passive annotator extensions (such as auth highlighters) do not alter wire bytes and should not trigger exfiltration warnings or demand project-wide traffic write access.
- **Exposing a safe subset of Lua's `string` stdlib.** Rejected to avoid a misleading partial `string` table where some methods work and pattern methods fail; keeping everything under `marasi.strings` and `marasi.regex` with static validation warnings keeps the API explicit and discoverable.
- **Blocking all loopback addresses under `network`.** Rejected because security researchers routinely target `localhost` applications through Marasi.

**Consequences:**

- `domain/extension_package.go` updates the valid permission constants from the four Phase 2 hook keys to `hooks:read` and `hooks:write`, and adds `launchpad:read`.
- `GLOSSARY.md` **Scope** reflects that extensions granted `scope:write` manage only their own extension-owned rules.
- Every permission key is enforced identically in the Lua VM and future client UI bridges, and documented with its exfiltration flag in `GET /extensions/contract`.
