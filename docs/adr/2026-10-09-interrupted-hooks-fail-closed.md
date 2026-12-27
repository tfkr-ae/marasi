# Interrupted hooks fail closed

An extension hook is interrupted when its runtime's `ExecutionContext` is cancelled, by a project switch, service stop, or listener shutdown, or when the request context is cancelled, by a client disconnect. The interruption reaches the modifier as an ordinary Lua error, so the modifier tells it apart by context state after the hook returns. An interrupted hook fails closed. A request is dropped with `SkipRoundTrip` and `ErrDropped`, the same path a Lua drop takes. A response returns `ErrDropped`, and a WebSocket message is marked dropped. This applies to `processRequest`, `processResponse`, `processWebSocketMessage`, and the checkpoint extension's `interceptRequest`, `interceptResponse`, and `interceptWebSocketMessage`, because an unfinished hook may have been about to drop, change, or hold the item. Any other Lua error still fails open: it is logged and the item continues, so a faulty extension does not take traffic down. For the checkpoint extension's intercept hooks, a Lua error counts as no match. The global HTTP Checkpoint flag and a forward's intercept-response flag still hold the item.

**Considered options:** the transport refusing new round trips once proxy close begins. Rejected because it covers only proxy close. A client disconnect, and a project switch that cancels runtimes while the proxy listener stays up ([Project switch publishes then releases](2026-10-06-project-open-then-release.md)), would still forward. It also does not cover responses or WebSocket frames, which do not make a new round trip.

## Amendment (2026-12-27): Packaged extensions under `hooks:read` vs `hooks:write`

Under the Dual-VM runtime and 12-permission taxonomy ([Extensions run in a lazy dual-VM runtime with effect-checked routes](2026-12-27-extensions-run-in-a-dual-vm-runtime-with-effect-checked-routes.md)), a packaged extension's `hooks.lua` invocation also runs under a 2-second Lua-run budget. When a packaged hook is interrupted (by budget timeout, caller disconnect, or extension/project teardown):

- An extension holding only `hooks:read` fails **open** and logs an `ERROR` alert, because it cannot drop or mutate wire traffic.
- An extension holding `hooks:write` fails **closed** (dropping the request/response pair or message) and logs an `ERROR` alert, because an unfinished mutating hook may have been about to drop or rewrite the item.
- Ordinary Lua runtime errors continue to fail open and log, and Checkpoint predicates continue to fail closed when interrupted.
