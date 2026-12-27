# Checkpoint runs in an isolated predicate VM outside extensions

Checkpoint used to be a seeded row in the `extensions` table matched by `name == "checkpoint"` and executed through the full extension Lua runtime. That gave a shared project's Checkpoint script access to `marasi:builder`, `marasi:repo`, `marasi:scope`, `marasi:config`, `marasi:log`, `marasi.settings`, `marasi.gui`, and request/response mutators, and coupled Checkpoint to the extension install, package, and uninstall lifecycle.

Following the Compass precedent ([Scope is stored data, not a Lua extension](2026-12-08-scope-is-stored-data-not-a-lua-extension.md)), Checkpoint's script and enable switch are extracted out of `extensions` into a dedicated `checkpoint_config` table with dedicated `/checkpoint/script`, `/checkpoint/enable`, `/checkpoint/script/approve`, and `/checkpoint/script/reset` control routes. Checkpoint predicates run in a dedicated, time-bounded (~1 s) predicate-only Lua VM exposing read-only inspection userdata (`req`, `res`, `wsmsg`, `streammsg`, `url`, `header`, `cookie`), sandboxed pure Lua (`base`, `table`, `math`, `bit32`), and a **pure-helper-only `marasi` subset** (`marasi.strings`, `marasi.encoding`, `marasi.crypto`, and pure `marasi.utils` excluding `sleep`). All privileged, side-effectful, or mutating APIs (`builder`, `repo`, `scope`, `config`, `log`, `settings`, `gui`, `sleep`, `print`, `extension_id`, `startup()`, and userdata mutators) are absent.

When a project opens with a Checkpoint script whose SHA-256 matches neither the shipped default no-op script nor a locally trusted Checkpoint script digest in `marasi.db`, Checkpoint enters `untrusted_script` (creating no VM and evaluating predicates as `false`). Similarly, a trusted script that fails to compile enters `script_error` without blocking project open. In both states, manual global intercept switches (`intercept`, `websocket_intercept`, `stream_intercept`) continue working normally until the researcher approves, edits, or resets the script.

**Considered options:**

- **Keeping Checkpoint as a reserved row in `extensions` matched by fixed UUID.** Rejected because it keeps Checkpoint tangled with extension packaging, trust prompts, dormant rows, and extension listings despite Checkpoint not being an Extension.
- **Removing the `marasi` global table completely from Checkpoint's VM.** Rejected because `marasi.strings`, `marasi.encoding` (base64, JSON, URL, hex), and `marasi.crypto` (hashes, HMAC) are pure, stateless helpers that researchers legitimately need in `interceptRequest` and `interceptResponse` predicates (and Lua's `string` stdlib is disabled in Marasi).
- **Disabling all Checkpoint interception when a foreign script is untrusted or broken.** Rejected because manual interception toggles do not execute Lua and should remain usable while opening or triaging a shared project.

**Consequences:**

- While the control API remains at `APILevel = 1` in Phase 2, a temporary compatibility shim backs the legacy Checkpoint UUID endpoints (`/extension/01937d13-9632-75b1-9e73-c5129b06fa8c`) using `checkpoint_config` and the isolated predicate VM so existing clients keep working until the single Phase 3 `APILevel` bump removes legacy `/extension/*` routes.
- A contract test guards Checkpoint's restricted VM surface so no side-effectful API or mutator can regress into it.
