# Control API enforces optional generation and extension precondition tokens

`ProjectLifecycle.Admit()` previously discarded the open-project generation returned by `gate.admit()`, and launch and Checkpoint routes bypassed project admission altogether. A client, CLI script, or extension iframe bridge issuing requests across a project switch, extension update, or permission change could silently mutate or execute against the wrong project or a changed extension generation.

The control API now exposes two opaque precondition tokens:

- **Project token** (`<run_id>.<generation>`), reported in `GET /service/status` and `project.opened` events, sent optionally via `X-Marasi-Project-Token`.
- **Extension token** (hex SHA-256 of `"marasi-ext-token-v1\n" || digest || "\n" || sorted_granted_permissions`, omitted when not approved/enabled), reported on extension reads and events, sent optionally via `X-Marasi-Extension-Token`.

Both headers are added to CORS `Access-Control-Allow-Headers` and remain optional so simple `curl` calls targeting the open project continue to work unchanged. Whenever provided, they are validated **after admission** on every project-scoped route (including `POST /launchpad/{id}/launch` after its internal `admitWork`, extension routes, and `/documents/extension/{uuid}/...`), failing with `409 project_changed` or `409 extension_changed` before running work or Lua. Unadmitted Checkpoint settlement routes (`POST /checkpoint/{id}/{forward,drop}` and bulk variants), which must stay unadmitted so a waiting project switch can drain held items ([Project switch waits for held Checkpoint items](2026-10-17-project-switch-waits-for-held-checkpoint-items.md)), validate `X-Marasi-Project-Token` non-blockingly against the current open project's `(run_id, generation)`.

**Considered options:**

- **Requiring precondition tokens on every request (`428 Precondition Required`).** Rejected because ad-hoc `curl` calls and single-command CLI usage should continue targeting the open project without extra round-trips, while GUI clients, bridges, and `--project-token` scripts always send them.
- **Returning `412 Precondition Failed` for stale project/extension tokens.** Rejected to keep `412 revision_conflict` unambiguous for Document `If-Match` revision conflicts ([Document updates use revision preconditions and metadata-only events](2026-12-27-document-updates-use-revision-preconditions-and-metadata-events.md)) and align with the existing `409 project_changed` refusal code.
- **Putting Checkpoint settlement routes behind blocking `Admit()`.** Rejected because a waiting project switch blocks new admissions while waiting for held Checkpoint items to be resolved, which would deadlock the switch.

**Consequences:**

- Clients and future extension iframe bridges can attach `X-Marasi-Project-Token` and `X-Marasi-Extension-Token` to every call and rely on atomic post-admission rejection across project switches, extension updates, permission changes, and disables.
- All additions are backwards-compatible and leave `APILevel` unchanged.
