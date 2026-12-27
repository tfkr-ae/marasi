# Extension events and logs are live-only and bypass the replay buffer

Core control API events share a 4,096-event / 16 MiB replay buffer with contiguous sequence IDs so reconnecting clients can resume cleanly ([The event stream resumes from a shared replay buffer](2026-11-07-the-event-stream-resumes-from-a-shared-replay-buffer.md)). Previously, `extension.log` published through `eventBroadcaster.publish` into that shared replay buffer and appended to an unbounded `Runtime.Logs` slice. Allowing noisy extensions (`marasi:emit`, `print`, or hook errors on busy traffic) to consume replay sequence IDs or fill subscriber queues would evict core traffic/document events and disconnect healthy clients with `stream.dropped`.

Both `extension.event` and `extension.log` are now **live-only**:

1. **No sequence ID, no replay buffer.** Live extension events and logs publish with `seq = 0` (omitting SSE `id:`), leaving `eventBroadcaster.seq` and the shared replay ring untouched so `b.seq - seq` resume arithmetic stays exact for core events.
2. **Non-disconnecting backpressure with coalesced resync.** When a subscriber's queue reaches 50% capacity (`len >= eventQueueSize/2`, i.e. 512), `extension.event` and `extension.log` are dropped for that subscriber instead of disconnecting it, and a single live `extension.resync` event (`{ "reason": "backpressure" }`) is coalesced for that subscriber until the queue drains.
3. **Payload caps, rate limits, and unified bounded logs.** `extension.event` payloads are capped at 64 KiB encoded; `extension.log` lines are capped at 8 KiB. Publishing is rate-limited at 50/sec (burst 100) per extension and 200/sec aggregate across all extensions. `Runtime.Logs` becomes a 500-entry in-memory ring buffer storing `{ time, level, source, text }` (`source` = `print` | `hook` | `route`), and Lua hook and route runtime errors route into `extension.log` and the ring buffer in addition to proxy logs.
4. **Hardened opaque asset serving.** `GET /extensions/{id}/assets/{path...}` serves static package files only when the installation's effective status is `enabled` (refusing otherwise with `409 extension_untrusted` / `extension_disabled` / `extension_error`) and always responds with `Content-Security-Policy: sandbox`, `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment`, and `Cache-Control: no-store`.

**Considered options:**

- **Publishing `extension.event` and `extension.log` into the shared core replay buffer.** Rejected because a single chatty extension would evict core events for every connected client and break replay guarantees.
- **Disconnecting slow subscribers with `stream.dropped` on extension traffic spikes.** Rejected because core UI views (Ledger, Checkpoint, Documents) must stay connected even when an extension emits faster than a client reads.
- **Keeping `extension.log` in the replay buffer while making only `extension.event` live-only.** Rejected because a hook error or `print()` inside a hot proxy hook can flood logs just as fast as `marasi:emit`, and clients can already fetch recent log history on demand via `GET /extensions/{id}/logs`.

**Consequences:**

- Clients treat `extension.event` and `extension.log` as best-effort live feeds, re-reading `GET /extensions/{id}/logs` or invoking an extension's read route when `extension.resync` or `stream.reset` arrives.
- Extension authors see print output, hook errors, and route errors together in one bounded console stream without hunting through instance logs.
