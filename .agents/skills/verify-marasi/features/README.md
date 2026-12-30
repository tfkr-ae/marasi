# Marasi verification feature map

The primary surface is the `marasi` CLI. It controls a detached proxy service through a per-instance Unix-domain socket, including on Windows, or through an optional control listener network address, guarded by an optional control password, with `--remote`. Launch, doctor, isolate, and cleanup are in [SKILL.md](../SKILL.md). The control API and Go library are secondary surfaces and do not replace CLI proof for these features.

| Feature | User entry points | Proof file |
| --- | --- | --- |
| Service lifecycle | `service start`, `service status`, `service stop`, `service list`, `service restart`, `service settings get`, `service settings set` | [service lifecycle](service-lifecycle.md) |
| Update | `update`, `update check`, `update channel`, `update install`, `update reinstall` | [update](update.md) |
| Control listener network address and remote | `service start --control-address`, `service control start`, `service control status`, `service control update`, `service control stop`, `service control pair`, `--password`/`MARASI_PASSWORD` on `service start`, `--password`/`--no-password` on `service control start` and `update`, `--no-password` and `--allow-origin`/`MARASI_ALLOW_ORIGIN` on `service start`, `service control start` and `update`, `--remote`/`MARASI_REMOTE` with `--password`/`MARASI_PASSWORD` for any instance command, including remote `service status`, `service restart`, `service stop`, `events`, `project list`, `project open`, `wordlist add` and `report template add` | [control listener](control-listener.md) |
| Proxy listener control | `listener status`, `listener address`, `listener stop`, `listener start`, `listener update`, `listener interfaces` | [proxy listener control](proxy-listener-control.md) |
| HTTP traffic capture | Configure a client with `proxy_listener`, then make HTTP or HTTPS requests over HTTP/1.1 or HTTP/2 (TLS or h2c prior knowledge) | [HTTP traffic capture](http-traffic-capture.md) |
| Captured traffic inspection | `traffic list`, list queries (`-q`, including the `in_scope` field) and pagination, `traffic get`, `traffic metadata get`, `traffic metadata update`, `traffic count`, `traffic types`, `traffic sitemap` (one level, or several with `--node`/`--scope`; the several-level table has a `SCOPE` column), `traffic validate`, `traffic bulk metadata set`, `traffic bulk metadata clear`, `traffic bulk delete` | [captured traffic inspection](captured-traffic-inspection.md) |
| Notes | `notes set`, `notes get`, `notes list`, list pagination, `notes clear`, `traffic bulk note append`, `traffic bulk note clear` | [notes](notes.md) |
| Project open | `project open --name`, `project open --path`, `project switch`, `project export`, `--project-token`/`MARASI_PROJECT_TOKEN`, `project list` (with size and pair count), `project rename`, `project duplicate`, `project delete` | [project open](project-open.md) |
| Events | `events`, `traffic bulk highlight` | [events](events.md) |
| Launchpad | `launchpad create`, `launchpad list`, `launchpad get`, `launchpad update`, `launchpad delete`, `launchpad link`, `launchpad unlink`, `launchpad rename`, `launchpad move`, `launchpad launch` (`--host`, `--port`, `--tls`, `--sni`, `--alpn`, `--raw`, `--read-timeout`, `--connection`), `launchpad connection open`, `launchpad connection list`, `launchpad connection get`, `launchpad connection close`, `launchpad pending`, `launchpad status`, `launchpad cancel`, `launchpad search`, `traffic bulk link`, `traffic bulk unlink` | [launchpad](launchpad.md) |
| Background jobs | `jobs list`, `jobs rebuild` | [jobs](jobs.md) |
| Dashboard counts | `dashboard` | [dashboard](dashboard.md) |
| Client settings | `settings list`, `settings get`, `settings set`, `settings delete` | [settings](settings.md) |
| Project documents | `document list`, `document get`, `document create`, `document update`, `document rename`, `document delete`, `document batch-get`, `document attachment list`, `document attachment add`, `document attachment get`, `document attachment download`, `document attachment delete` | [project documents](documents.md) |
| Test case | `test-case create`, `test-case list`, `test-case list --full`, `test-case get`, `test-case list-requests`, `test-case update`, `test-case delete`, `test-case link`, `test-case unlink`, `test-case checklist` | [test case](test-case.md) |
| Finding | `finding create`, `finding list`, `finding list --full`, `finding get`, `finding list-requests`, `finding update`, `finding delete`, `finding link`, `finding unlink` | [finding](finding.md) |
| Artifact | `artifact upload`, `artifact list`, `artifact get`, `artifact download`, `artifact delete` | [artifact](artifact.md) |
| Checkpoint | `checkpoint list`, `checkpoint get`, `checkpoint forward`, `checkpoint drop`, `checkpoint intercept`, `checkpoint websocket-intercept` | [checkpoint](checkpoint.md) |
| Chrome | `chrome path add`, `chrome path list`, `chrome path remove`, `chrome profile add`, `chrome profile list`, `chrome profile remove`, `chrome start` | [chrome](chrome.md) |
| Waypoint | `waypoint list`, `waypoint add`, `waypoint update`, `waypoint remove` | [waypoint](waypoint.md) |
| Upstream proxy | `upstream list`, `upstream add`, `upstream update`, `upstream remove`, `upstream use`, `upstream use --none`, `upstream check`, the pair's `upstream_proxy` in `traffic get`, `traffic list -q 'upstream_proxy = …'` and `traffic.response`, a stopped upstream proxy failing closed with a proxy log | [upstream proxy](upstream-proxy.md) |
| Wordlist | `wordlist list`, `wordlist preview`, `wordlist add`, `wordlist remove` | [wordlist](wordlist.md) |
| Armory | `armory template create` (`--from-pair`, `--form`, `--framing`), `armory template list`, `armory template get`, `armory template update`, `armory template delete`, `armory run validate`, `armory run create`, `armory run list`, `armory run scope`, `armory run get`, `armory run start`, `armory run pause`, `armory run resume`, `armory run cancel`, `armory run traffic`, `armory run failed-attempts`, `armory run delete` | [armory](armory.md) |
| Rig | `rig list`, `rig get`, `rig install`, `rig approve`, `rig remove`, `rig logs`, `rig call`, `rig run`, `rig enable`, `rig disable`, `rig api` | [rig](rig.md) |
| Report | `report template list`, `report template add`, `report template remove`, `report template restore`, `report export` | [report](report.md) |
| Streamed pair | A gRPC call through `proxy_listener`, `stream messages`, `stream get` (`--form`), `traffic request --form`, `launchpad launch --framing`, `checkpoint forward --form`, `checkpoint stream-intercept`, `checkpoint list --kind stream` and `--kind trailer`, `checkpoint forward --text`, `stream inject`, `stream cancel`, `traffic request`, `GET /traffic/{id}/response/joined` | [streamed pair](streamed-pair.md) |
| WebSocket | `websocket list`, `websocket get`, `websocket messages`, `traffic websocket`, `websocket inject`, `websocket close` | [websocket](websocket.md) |
| Protobuf schema | `proto add` (`.proto` files or `--descriptor-set`), `proto fetch`, `proto list`, `proto get`, `proto remove` | [protobuf schema](proto.md) |
| Scope | `scope list`, `scope check`, `scope rule add`, `scope rule update`, `scope rule remove`, `scope default`, `scope enable`, `scope disable`, `scope include`, `scope exclude`, `scope global list`, `scope global add`, `scope global update`, `scope global remove`, `scope global reset` | [scope](scope.md) |
| Proxy logs | `logs`, list pagination with `--limit` and `--cursor` | [proxy logs](logs.md) |
| CA certificate | `certificate get`, `--format pem` or `der` | [CA certificate](certificate.md) |
| Browser view and Marasi's own pages | `http://marasi/cert`, `http://marasi/view/{uuid}` through the proxy listener | [browser view](browser-view.md) |
| MCP server | `/mcp` on the socket and on the network address, `mcp`, `mcp --remote`, `claude mcp add` and `codex mcp add` as the README shows them | [MCP server](mcp.md) |
| Agent skill | `skill` | [agent skill](agent-skill.md) |

Every `traffic bulk` command takes exactly one selection: `--id` (repeatable) or `--ids-file PATH` (`-` reads stdin), or `-q TEXT` with a required `--as-of UUID` and optional repeatable `--exclude`. No selection, both forms, `-q` without `--as-of`, or `--as-of`/`--exclude` with ids fails before any request; prove that by running it against an instance name that is not running and requiring the usage message, not `instance … is not running`. Human mode prints `N pairs <verb>` (`1 pair …`) on stderr; `--json` prints the route's `{"count":n}`. None asks for confirmation.

Human list tables print their column names on a line above the rows and again below them. An empty list prints nothing ([List tables name their columns above and below the rows](../../../../docs/adr/2026-10-17-list-tables-name-their-columns-above-and-below.md)). Skip those two lines when you assert on rows.

When a change touches one row, read that feature file and cover every entry point it names. There is no bundled script. A command that inspects or acts on captured traffic is proven only after real client traffic has gone through the proxy.
