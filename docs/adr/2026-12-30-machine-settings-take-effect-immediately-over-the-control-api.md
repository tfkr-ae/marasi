# Machine settings take effect immediately over the control API

Machine-level size limits and document quotas in `marasi_config.yaml` (`body_threshold`, `websocket_max_message_size`, `stream_max_message_size`, and `documents.*`) previously required hand-editing YAML on the instance machine and restarting the service.

`GET /service/settings` and `PUT /service/settings` (along with `marasi service settings get|set`, `service_settings_get|set` MCP tools, and `service.Client.GetMachineSettings`/`UpdateMachineSettings`) expose these settings over the control API:

- **Config lock + reread before write.** Both reads and writes acquire `marasi_config.lock` and reread `marasi_config.yaml`, matching Chrome, upstream proxies, global scope rules, and updates (`docs/adr/2026-10-06-chrome-config-lock-reread.md`). `PUT` accepts partial updates, validates all fields before touching disk, persists only the changed keys with `0600` permissions, and leaves omitted fields and unrelated YAML sections untouched. Passing `0` restores a setting to its built-in default (or unlimited for `documents.client_quota_bytes`).
- **Configured, effective, and defaults together.** Both `GET` and `PUT` return `configured`, `effective`, and `defaults` so clients can display overrides, resolved values, and built-in defaults without duplicating default constants.
- **Immediate effect on the running instance.** After writing `marasi_config.yaml`, the service atomically updates an `atomic.Pointer[MachineSettings]` on the running `Proxy` (`ApplyMachineSettings`). New HTTP pairs, new WebSocket upgrades, new streamed pairs, and subsequent project document operations pick up the new limits immediately without a restart; already-open WebSocket connections and in-flight streamed pairs keep the limits they started with.
- **Live event.** Successful updates publish `service.settings.updated` with the updated snapshot while holding the config lock so subscribers receive events in write order. `GET` changes no state and publishes nothing.

**Considered options:**

- **Require a service restart for changes to take effect.** Rejected because changing a document quota or body threshold during an assessment should not drop held Checkpoint items, running Armory jobs, or active WebSocket connections when the readers already consult the proxy per operation.
- **Require full replacement on `PUT /service/settings`.** Rejected because concurrent clients editing different limits (such as a CLI setting `body_threshold` while `marasi-app` edits `documents.max_body_bytes`) would silently overwrite each other.
- **Mutate `proxy.Config` fields directly in place.** Rejected because traffic and document goroutines read `proxy.Config` without locking and `ReloadChrome` replaces `*proxy.Config`; an atomic snapshot pointer on `Proxy` keeps live reads lock-free and race-free while preserving direct `proxy.Config` mutation in unit tests.
