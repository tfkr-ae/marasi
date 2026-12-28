# Extension trust binds canonical package digest, project identity, and data fingerprint

Opening a shared `.marasi` project used to load and run every row in `extensions` immediately—even disabled ones ([HTTP modifiers honor Extension.Enabled](2026-10-06-extension-enabled-honored.md)). That made opening a colleague's or client's project file arbitrary code execution, and a hostile project could also reuse a trusted extension's code while supplying malicious persisted configuration or documents.

Trust is now split from project storage and enforced across three bindings stored on the instance machine in a `0600` WAL SQLite database (`marasi.db` in the config directory, alongside content-addressed `.marasi-ext` archives in `extensions/`):

1. **Canonical package digest.** The service always recomputes a domain-separated SHA-256 (`"marasi-ext-v1\n"` followed by sorted UTF-8 POSIX relative paths with length-prefixed path and content bytes) over the allowed package files (`manifest.json`, `index.json`, `hooks.lua`, `routes.lua`, `lib/**/*.lua`, `assets/**/*`), whether reading a `.marasi-ext` archive or project database rows. Zip metadata is ignored and any digest stored in a project is never trusted.
2. **Project-bound activation and data fingerprint.** Approving a package digest grants its declared permissions on the instance machine, while activating an extension in a project is keyed by `(canonical_path, project_id, installation_uuid, digest)` together with a service-local `data_fingerprint` (SHA-256 over that installation's stored documents and legacy settings, refreshed whenever the local instance writes to them). Every project carries a persistent `project_id` (UUIDv7) preserved on rename (migrating the local path key) and minted fresh on duplicate. Path swaps, cloned files, and in-place overwrites with externally modified project data all break the binding and surface an imported-data review prompt (`unactivated_project` or `imported_data_changed`) before any code runs.
3. **Zero VMs unless enabled.** Only an `enabled` extension (digest trusted, project activated with matching data fingerprint, desired enabled, and load-healthy) allocates a Lua VM or serves routes and assets. `untrusted`, `disabled`, and `error` extensions create no Lua VM, execute no Lua, and serve no assets; broken extensions quarantine into `error` without blocking project open.

**Considered options:**

- **Hashing raw `.marasi-ext` zip bytes.** Rejected because zip timestamps, compression levels, and entry order vary across builds, and the service must recompute the exact same digest from unpacked project database rows.
- **Digest-only trust without per-project activation or data fingerprinting.** Rejected because a shared project embedding an already-trusted extension can still ship poisoned documents or configuration (such as an attacker-controlled webhook URL).
- **Storing trust approvals, fingerprints, and extension secrets in `marasi_config.yaml`.** Rejected because refreshing `data_fingerprint` on every extension document write would serialize full-file YAML rewrites under `marasi_config.lock` on a hot path, and mixing security state and API secrets into user-edited config increases blast radius and leak risk.
- **Keeping Lua VMs loaded for disabled extensions.** Rejected because opening a project with disabled or untrusted extensions must execute zero code and allocate zero VMs.

**Consequences:**

- This supersedes [HTTP modifiers honor Extension.Enabled](2026-10-06-extension-enabled-honored.md): disabling an extension tears down its Lua VM immediately and refuses route/asset calls while keeping metadata, `index.json`, and owned documents inspectable.
- Local extension secrets (scoped by `(package_id, key)`) live in the same `0600` machine-local SQLite store and never enter `.marasi` files, so `GET /project/export` (`VACUUM INTO`) produces a consistent, self-contained project snapshot without leaking local credentials or trust grants.
- Multi-instance trust revocation tears down matching VMs immediately on the handling service instance and takes effect on sibling instances on their next project open, reload, or explicit trust operation.
- Approving and activating started as two routes. `POST /extensions/{id}/activate`, with its option to clear saved data, has since been removed: `POST /extensions/{id}/approve` does both, names the reviewed package digest, and keeps saved data. See [A development push is approved by the person running it, and everything else prompts](2026-12-28-development-pushes-skip-approval.md).
