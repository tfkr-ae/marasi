# Client settings, rig library, and rig secrets publish metadata-only events

Changes to client settings, the rig library, and rig secrets previously published no SSE events, so another connected client—such as a second `marasi-app` window or a terminal next to the app—saw stale mute flags, missing-key warnings, or library entries until it next read them or resynced.

Every write to those three stores now publishes a core SSE event on `GET /events` carrying only identifying metadata, matching how project documents publish metadata-only events ([Document updates use revision preconditions and metadata-only events](2026-12-27-document-updates-use-revision-preconditions-and-metadata-events.md)) while keeping client settings opaque to Marasi ([Client settings are opaque to Marasi](2026-10-14-client-settings-are-opaque.md)):

- **Client settings** (scoped to the open project, admitted on the project gate): `PUT /client-settings/{client}/{key...}` publishes `client_setting.updated` (`{client, key, updated_at}`); `DELETE /client-settings/{client}/{key...}` publishes `client_setting.deleted` (`{client, key}`) only when a row was actually removed. Deleting an absent key still returns `200 OK` so the route stays idempotent, without emitting a spurious event. Setting values (up to 1 MiB) are never included.
- **Rig secrets** (scoped to the instance machine, unadmitted so clients receive them whichever project is open): `PUT /rigs/library/{author}/{slug}/secrets/{key}` publishes `rig.secret.updated` (`{package_id, key, updated_at}`); `DELETE /rigs/library/{author}/{slug}/secrets/{key}` publishes `rig.secret.removed` (`{package_id, key}`) on success and nothing on `404`. Secret values are never included.
- **Rig library** (scoped to the instance machine, unadmitted so clients receive them whichever project is open): `POST /rigs/library` publishes `rig.library.added` when a package ID enters the library and `rig.library.updated` when it replaces an existing entry, and `POST /rigs/library/{author}/{slug}/auto-include` publishes `rig.library.updated`, each with `{package_id, version, digest, auto_include, updated_at}`; `DELETE /rigs/library/{author}/{slug}` publishes `rig.library.removed` (`{package_id}`) on success and nothing on `404`. Archive bytes, manifests, indexes, and secrets are never included.

**Considered options:**

- **Include client setting values or full library package manifests in the SSE payload.** Rejected because client settings can be up to 1 MiB and library entries include manifests and indexes; pushing them onto the shared 16 MiB SSE replay buffer ([The event stream resumes from a shared replay buffer](2026-11-07-the-event-stream-resumes-from-a-shared-replay-buffer.md)) would evict unrelated events, and secrets must never appear on the event stream at all.
- **Change `DELETE /client-settings/{client}/{key...}` to return `404` when absent.** Rejected because existing clients rely on idempotent `200 OK` deletes; checking `RowsAffected()` suppresses no-op events without breaking the HTTP contract.
- **Leave these stores without events and have clients poll.** Rejected because multi-device clients would either miss timely updates (like muting a noisy rig or clearing a missing API key banner) or pay constant polling overhead.

**Consequences:**

- Connected clients re-read only the named setting, secret list, library package, or installed rig matching `package_id` (so `differs_from_library` stays current).
- All seven event names enter `events_wait`'s schema; `APILevel` stays unchanged.
