# Capture does not wait for the database

**Decision:** `(*Proxy).WriteToDB` takes each item off `DBWriteChannel` as soon as it arrives and queues it in memory (`dbWriteQueue`, `db_write_queue.go`), and a second loop writes the queue to the repositories in the order the items were sent. The queue holds up to `dbWriteQueueBudget` (256 MiB) of items. An item counts its payload and stored text (a WebSocket or stream message's payload, a pair's raw dump and prettified copy) plus a fixed 512 bytes. Past the budget, the writer stops taking items off the channel, and senders wait as before. An empty queue always takes the next item, so one item larger than the budget still goes through.

**Why:** every capture is a send on `DBWriteChannel`: the request and response of each pair, each WebSocket message (sent by the relay before it forwards the message), each stream message, and each log. The channel holds 10 items and has one writer, so live traffic waited on SQLite whenever a write was slow. Writes can stall for many reasons: a WAL checkpoint's fsync on a busy disk, the per-message FTS5 index ([Message index is a per-message FTS5 index](2026-12-03-message-index-is-a-per-message-fts5-index.md)), a `PRAGMA optimize` refresh holding the writer, or a large body. During a stall, a WebSocket relay stopped forwarding and a new connection's handshake waited. The Autobahn conformance runs showed this on GitHub runners with I/O pressure: a 10-byte echo arrived after Autobahn's 0.5 s window (6.6.10), opening handshakes never completed (12.2.4 to 12.2.7), and closing handshakes timed out (12.1.18, 13.3.16). The proxy is meant to be transparent, so a client's timing must not depend on how fast the project file is written.

**Considered options:**

- **A larger `DBWriteChannel` buffer.** Rejected: a channel's bound is a count of items, not bytes. A count that absorbs a burst of small messages could hold gigabytes of 64 MiB messages.
- **Dropping captures when the writer falls behind.** Rejected: capture is the record of what passed through the proxy. Losing pairs or messages silently is worse than slowing traffic once memory is spent.
- **Batching writes in one transaction.** Faster in aggregate, but it does not stop a single slow write (a checkpoint, a refresh) from holding senders. It can be added behind the queue later.

**Consequences:**

- Order is unchanged: a single FIFO carries every item, so a barrier (`flushDBWrites`), a project switch, and a WebSocket state change still land after everything sent before them.
- A capture can now sit in memory, not yet written, for as long as the disk is behind. Reads that need it go through `flushDBWrites`, as they did before.
- When the disk stays slower than the traffic, memory grows to the budget, and then traffic slows to the disk's pace, as it always did.
