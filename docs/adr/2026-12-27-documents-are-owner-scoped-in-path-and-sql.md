# Documents are owner-scoped in the path and in SQL

Clients such as marasi-app (for Excalidraw drawings and CyberChef recipes) and future extensions need project-level storage for named, revisioned records with binary attachments. Neither client settings ([Client settings are opaque to Marasi](2026-10-14-client-settings-are-opaque.md), capped at 1 MiB with no revisions or events) nor artifacts (tied exclusively to one finding or test case and immutable) fit that shape.

Every document belongs to an explicit owner, stored as polymorphic `(owner_type, owner_id)` columns (`client` with a client name, reserving `marasi`, or `extension` with an installation UUID) and an immutable owner-scoped `kind`. Every document and document-attachment HTTP route carries `{owner_type}/{owner_id}` in its path (`/documents/{owner_type}/{owner_id}/...`, including item routes and `batch-get`), and every SQL read, write, rename, delete, and attachment query enforces `WHERE owner_type = ? AND owner_id = ?`. A UUID that exists under a different owner answers `404 not_found`, never `403`, so untrusted callers cannot probe other owners' IDs.

Documents store a validated, opaque JSON `body` (`JSON NOT NULL`) rather than raw bytes, while arbitrary binary payloads live as immutable document attachments (`BLOB`, raw HTTP upload and hardened `/content` download, following [Raw artifact bodies, JSON metadata](2026-10-06-raw-artifact-bodies.md)). Putting JSON in `body` lets `GET`, `list?include_body=true`, and `batch-get` return bodies inline without base64 bloat and lets `PUT` update `body`, `name`, and `data_version` atomically in one request. Document attachments cascade-delete when their document is deleted; in-document unused attachments are deleted explicitly by the owner because Marasi never parses `body`.

**Considered options:**

- **Top-level `/documents/{id}` item routes with owner only on list/create.** Rejected because an untrusted extension iframe bridge calling the control API on an iframe's behalf would have to pre-fetch and check `owner_id` before every operation, creating a confused-deputy / IDOR gap if an iframe guessed or observed another owner's UUID.
- **Prefixing `kind` (e.g. `marasi-app.drawing`) without owner columns.** Rejected because textual prefixes cannot enforce database-level ownership boundaries across extension installations.
- **Foreign key from `documents.owner_id` to `extensions(id)`.** Rejected because client owners are not rows in `extensions`, and because uninstall-keep-data requires documents to survive dormant extension installations without coupling Phase 1 to the legacy `extensions` table.
- **Raw bytes for `document.body`.** Rejected because all primary consumers (Drawings, Recipes, Lua tables, extension stores) are structured JSON, inline batch reads would require 33% base64 overhead or a second `/content` round-trip, and document attachments already cover raw binary payloads.

**Consequences:**

- Trusted clients, CLI commands, Lua APIs, and future extension iframe bridges all share one owner-scoped contract enforced in SQL from day one.
- Per-item limits and per-owner quotas (`max_body_bytes`, `max_attachment_bytes`, `extension_quota_bytes`, `extension_max_count`, `client_quota_bytes`) are configured under `documents:` in `marasi_config.yaml` (`0` = default, negative rejected on load), with `extension` owners bounded by default (50 MiB / 1,000 documents) and `client` owners uncapped in aggregate unless overridden.
