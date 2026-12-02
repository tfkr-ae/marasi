# Split database reads from writes

**Decision:** every file-backed project opens with two SQLite connection pools on the same `.marasi` file, held by `db.DB` and owned by `db.Repository`:

- **Writer pool:** `SetMaxOpenConns(1)`, with `_txlock=immediate` so every write transaction takes SQLite's write lock at `BEGIN`.
- **Reader pool:** `SetMaxOpenConns(4)` and `SetMaxIdleConns(4)`, with `_pragma=query_only(1)` so any write attempted on a read path fails loudly.

Both pools keep the project's pragma set (`journal_mode(WAL)`, `synchronous(NORMAL)`, `busy_timeout(5000)`, `foreign_keys(1)`), matching [Project commits fsync only at checkpoints](2026-10-13-project-commits-fsync-only-at-checkpoints.md). In-memory databases (`:memory:` and `""`, used in tests) share the single writer pool because SQLite isolates each `:memory:` connection into its own private database and does not support WAL on memory databases.

**Why:** a project previously used a single connection (`SetMaxOpenConns(1)`), so every slow write — indexing a large body ([Indexed body text is capped at 256 KB](2026-12-01-indexed-body-text-is-capped.md)), background index builds, bulk highlights or deletes, migrations, and `PRAGMA optimize` — stalled every read the application made: Ledger pages, counts, sitemap reads, and drawer loads all waited behind it. WAL mode already lets concurrent readers run on their own snapshots alongside the one writer.

**Considered options:** raising `SetMaxOpenConns` on the single pool. Rejected because SQLite still allows only one writer per file: concurrent writers hit `SQLITE_BUSY` and fail with "database is locked" once `busy_timeout` expires. Worse, a deferred transaction that reads and then writes fails immediately with `SQLITE_BUSY` if another connection committed in between, without waiting for `busy_timeout`. Serialising writes through a single-connection writer pool with `_txlock=immediate` eliminates write-lock contention and read-to-write upgrade deadlocks altogether.

**Routing rule:**

- **Reader pool:** lists, counts, gets, searches, and the text query planner (`textPlanner`). A read that runs several statements and needs one consistent snapshot (such as `ListTraffic`, `CountTraffic`, `CountTrafficByField`, `CountContentTypes`, `ListSitemapLevels`, `ListArmoryRunTraffic`, `GetLaunchpadRequests`, and multi-table reporting reads) runs inside a read-only transaction (`inReadTx` / `inReadTxContext`) on the reader pool.
- **Writer pool:** capture, single and bulk mutations, background job batches, the index queue and build, migrations, `reconcileJobs`, `optimize`, and `pinSearchIndexStatistics`.
- **Read-after-flush paths:** text queries call `flushIndexQueue` before reading. `flushIndexQueue` checks `traffic_index_pending` on the reader first so an empty queue never waits on the writer; when pairs are queued, it flushes them on the writer before the query runs on the reader.

**Consequences:**

- **Planner statistics:** because reads no longer execute on the writer connection, periodic and close-time refreshes run `PRAGMA optimize = 0x10002` (the `0x10000` mask inspects every table, not only tables queried on the writer). `ANALYZE` bumps SQLite's schema cookie so open reader connections reload `sqlite_stat1` automatically on their next statement; because direct writes to `sqlite_stat1` (such as `pinSearchIndexStatistics`) do not bump the schema cookie, refreshes also recycle idle reader connections (`SetMaxIdleConns(0)` then `SetMaxIdleConns(4)`).
- **Close order:** `database/sql`'s `Close` closes idle connections and returns without waiting for checked-out connections. Closing a project therefore closes the reader pool first and waits until `OpenConnections` reaches zero, then folds pair counts, optimizes, and closes the writer pool last. This ensures no reader still holds a WAL read mark or file handle when the writer checkpoints the WAL on project switch or shutdown.
- **Memory footprint:** up to four reader connections can stay open per open project, each with SQLite's default per-connection page cache (~2 MiB), capping steady-state cache overhead at ~8 MiB for readers while serving concurrent UI and API reads without contention.
