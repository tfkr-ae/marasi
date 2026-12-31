// Package service is the HTTP control API for a running Marasi instance.
//
// Server serves the API. Client dials an instance's Unix socket, or its
// network address when made by NewEndpointClient with a remote endpoint.
// addRoutes registers most control handlers. Server also registers
// /listener/, the /project/ routes (open, list, rename, duplicate and
// delete), the /update and /upstream-proxy routes, GET /events and, once
// EnableControlAddress has run, /service/control-listener/.
// Project-bound handlers run only after admittingMux admits the request.
//
// GET /events is live. A fresh subscribe starts with a stream.connected event
// carrying the current event id. A client that lost the stream resumes from a
// shared replay buffer by sending the last id it saw, as Last-Event-ID or
// last_event_id, and gets stream.reset when that id cannot be resumed from
// (docs/adr/2026-11-07-the-event-stream-resumes-from-a-shared-replay-buffer.md).
// Subscribe first, then read the row.
// Traffic events can arrive before the matching row is persisted.
// log.added follows a successful database insert.
// Checkpoint events describe in-flight items, not stored rows.
//
// # API level
//
// GET /service/status reports the control API level as "api", an integer
// that started at 1 (APILevel). A client decides from it alone whether it
// supports an instance. Bump APILevel by one in the same change that removes
// a route, request field, response field or event a client relies on, or
// changes what one means. Adding a route, field or event never bumps it. Say
// so in the release notes when it bumps.
package service
