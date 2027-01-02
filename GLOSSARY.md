# Marasi

Marasi is an application security testing proxy controlled through named service instances.

## Language

**Service instance**:
A named running copy of the Marasi service that controls one open project.
_Avoid_: Service, daemon, or process when referring to the named running copy. The start command is not the service instance.

**Run ID**:
An opaque value that identifies the process serving a service instance. The process draws it when it starts, keeps it for its whole life, and reports it as `run_id` in the service status. Every start, including a restart's successor and a start after a crash, draws a new one.
_Avoid_: session ID, boot ID, instance ID

**Project**:
A Marasi workspace stored in a `.marasi` file, addressed by its canonical absolute path and carrying a persistent project UUID generated on creation or migration (and minted fresh when duplicated).

**Project token**:
An opaque precondition token (`run_id` and open-project generation) a service instance reports for its open project. A client passes it on project-scoped requests so work aimed at a project that has since closed or switched is refused instead of running against the wrong project.
_Avoid_: project generation, generation header, project ID (which is persisted in the file, not per-open)

**Client setting**:
A JSON value that a client stores in a project under its own client name and a key, such as `marasi-app` and `ledger.exclusion`. Marasi keeps it but never reads its meaning.
_Avoid_: preference, config, app settings

**Document**:
A named, revisioned JSON record stored in the open project under an owner (a client or a rig) and an immutable kind, with optional document attachments. Marasi keeps it without reading its body, except for the one that holds a rig's Rig settings.
_Avoid_: tool document, client setting (which is an unversioned key-value setting)

**Document attachment**:
An immutable binary file owned by one document and removed with it, identified by UUID. It is never tied to a finding or test case and never included in a report.
_Avoid_: artifact, attachment on its own when an Artifact could be meant

**Open project**:
The project whose persisted data and configuration a service instance currently controls. A service instance always has exactly one.
_Avoid_: Active project, current project, closed project, projectless instance.

**Project ownership**:
The exclusive claim held by one service instance while it controls an open project.
_Avoid_: Project lock when referring to the domain rule rather than its filesystem implementation.

**Control listener**:
The listener through which clients send control API requests to one service instance. It is always reachable at the instance's socket and can also be reachable at one network address. Both serve the same control API, except that only the socket hands out what pairing needs.
_Avoid_: control socket or control port as names for the listener itself.

**Pairing**:
Handing a client the control listener's network address, and its control password when one is set, as a QR code, so the client can connect without typing them.
_Avoid_: pair, which always means a request/response pair. The CLI command is `service control pair`, a name the spec fixed; prose and code still say pairing.

**API level**:
The integer, reported as `api` by `GET /service/status`, that names which shape of the control API a service instance speaks. It goes up by one when a route, request field, response field or event that a client relies on is removed or changes meaning; additions never raise it. A client decides whether it supports a service instance from the API level, not from its version.
_Avoid_: API version, protocol version, Marasi version when meaning compatibility.

**Instance machine**:
The machine a service instance runs on. Paths a client sends to the instance, and the machine config, wordlists, report templates, and Chrome paths the instance uses, are on its instance machine, not on the client's machine.
_Avoid_: server, remote host, this machine when a client may be on another machine.

**Control password**:
The optional secret, chosen by the user, that a client presents with every request it sends to a control listener's network address. A restart keeps it, but stopping the instance forgets it. The socket does not ask for it.
_Avoid_: control token, API key, session

**Proxy listener**:
The listener through which browsers and other clients send traffic to a service instance for proxying.

**Upstream proxy**:
A named HTTP, HTTPS, or SOCKS5 proxy, configured for the machine, that the proxy sends traffic through on its way to the origin. A project selects at most one, and with none selected the proxy connects to the origin directly. "Upstream" on its own still means the origin.
_Avoid_: upstream (except as the `marasi upstream` command group), downstream proxy, proxy chain, outbound proxy

**CA certificate**:
The public certificate of the authority shared by every service instance that uses one config directory. It is not a private key and not a per-host leaf.
_Avoid_: certificate, cert, marasi.cert

**Traffic**:
The request/response pairs persisted for the open project.
_Avoid_: Flow, exchange, HTTP history when referring to this collection.

**Ledger**:
The GUI name for the traffic view. It is not stored and has no id.
_Avoid_: using ledger as a control API collection or as a synonym for traffic

**Request/response pair**:
One HTTP request and its matching response, identified by a single UUID from the moment the proxy reads the request, while it is in flight and after it is stored. It is the same unit whichever HTTP version carries it on the client leg or the origin leg.
_Avoid_: Flow, exchange, transaction, stream (an HTTP/2 stream carries a pair; it is not one).

**Protocol**:
The HTTP version a request/response pair used on one leg: HTTP/1.1 or HTTP/2. A pair has a client protocol and an origin protocol, which differ only when Marasi translated it between versions.
_Avoid_: version, ALPN (how the protocol is chosen over TLS, not the protocol itself), h2 as a name in prose

**Pair number**:
The position of a request/response pair in its project's capture order, starting at 1. It never changes and is never reused, so deleting pairs leaves gaps.
_Avoid_: row number, index, rowid, sequence, id

**Note**:
An optional annotation on a request/response pair, identified by that pair's UUID. A pair has at most one.
_Avoid_: comment, row note, traffic comment

**Metadata**:
A document of extra data stored with a request/response pair.
_Avoid_: tags, highlight, properties

**Selection**:
The request/response pairs that one bulk operation applies to: either listed pairs, or every pair that matches a query and is not left out by a content-type exclusion or a source exclusion, up to the newest pair the client had seen. A query selection is refused while a background job its query depends on is unfinished.
_Avoid_: checked rows, batch, bulk target

**Sitemap**:
A project's traffic arranged as a tree, first by origin and then by path segment, with a count of pairs and of server errors at each node.
_Avoid_: site tree, target tree

**Highlight**:
A number from 1 to 8 that a client puts on a request/response pair to mark it. A pair has at most one. Marasi gives the number no meaning; the client decides what each number looks like and stands for.
_Avoid_: colour, tag, label, slot

**Query**:
A text expression that narrows one collection's list to the items that match it. It is not stored and has no id.
_Avoid_: filter, search string, FTS

**Content-type exclusion**:
A list of content types, each exact or a whole major type such as `image/*`, that a client passes with a traffic read to hide request/response pairs of those types. Marasi does not store it. A pair with no content type yet is never hidden by it.
_Avoid_: filter, content type filter, app filters

**Source**:
Where a request/response pair was sent from: an Armory run, a launch, a rig (or Workshop RequestBuilder), or none of those for ordinary captured traffic. It never changes, so linking a captured pair to a launchpad does not make launchpad its source, and a pair keeps armory as its source after its run is deleted.
_Avoid_: origin (the server a pair went to), tool, type

**Source exclusion**:
A list of sources (`armory`, `launchpad`, `rig`, or any combination) that a client passes with a traffic read or a selection to leave out the pairs sent from them. Marasi does not store it, and leaves out nothing by default.
_Avoid_: filter, source filter

**Checkpoint**:
The intercept capability of a service instance. It is not a Rig and has no id.
_Avoid_: intercept as the product name, checkpoint extension, checkpoint rig

**Checkpoint script**:
The open project's optional Lua predicate script that decides which in-flight traffic Checkpoint holds. Stored separately from Rigs and run in a read-only, pure-helper predicate VM only when default or locally trusted; untrusted or broken scripts leave manual intercept switches working.
_Avoid_: checkpoint extension, checkpoint rig, checkpoint rules when referring specifically to the stored Lua script

**Checkpoint item**:
An in-flight request, response, WebSocket message, stream message, or trailer block of a streamed pair held by Checkpoint. Identified by the request/response pair UUID, or by the WebSocket message's, stream message's or trailer block's own UUID. Not stored in the open project.
_Avoid_: intercepted item, intercept, paused traffic, held flow

**Scope**:
The open project's scope rules, plus the default policy for traffic that matches no rule. Stored in the project and changed through the control API, or by rigs granted `scope:write` managing only their own rig-owned rules.
_Avoid_: report scope, compass scope, filter

**Compass**:
The GUI name for the scope view. It is not a Rig and has no Lua of its own.
_Avoid_: compass extension, compass rig, using Compass as a synonym for scope

**Scope status**:
Whether a stored request/response pair is in scope under the scope as it is now. It is worked out whenever it is asked for, never stamped on the pair, so changing a rule changes the status of pairs already stored.
_Avoid_: capture-time scope, in-scope flag

**Scope rule**:
A rule on a scope that either includes or excludes the requests it matches, by patterns on the scheme, host, port and path. Each pattern must match the whole of its part, and the query string is never matched. An exclude match always wins over an include match, and rules have no order. Each rule has one owner (the project, a global scope rule, or a rig) that decides whether it exists, while the project decides whether it is enabled.
_Avoid_: filter, regex

**Global scope rule**:
A scope rule kept on an instance machine and carried into every project opened there. The project keeps its copy when it is shared. Deleting the rule also removes it from the open project, but never from other projects. Marasi ships some with fixed ids, the Chrome noise excludes, which a machine is given once and can reset to their shipped state. The shipped ones are called built-in global scope rules (`builtin` in code), but "built-in rule" alone is still avoided as a synonym for global scope rules.
_Avoid_: built-in rule, default rule, machine rule

**Orphaned copy**:
A project's copy of a global scope rule that the instance machine does not have, because it was deleted there or came from another tester's machine. Unlike other copies, it can be deleted from the project.
_Avoid_: stale rule, dangling rule

**Default policy**:
Whether a request that matches no scope rule is in scope or out of scope.
_Avoid_: default allow, default deny

**Out of scope**:
What happens to a request the scope rejects: it reaches the origin as if Marasi's hooks were absent, with no rig, no Checkpoint and nothing stored. Launches and Armory runs are never out of scope, because the tester sent them on purpose.
_Avoid_: skipped, filtered, blocked

**Scope check**:
A question to the live scope about whether a URL is in scope, together with whether scope is enabled for the project. It is not stored and has no id, and it does not send traffic.
_Avoid_: dry run, scope test, scope tester

**WebSocket connection**:
The proxied socket opened by one request/response pair, identified by its own UUID. The pair's UUID finds that connection. It is not the connection's id.
_Avoid_: stream, socket, session

**WebSocket message**:
A complete text or binary message, or a single ping, pong, or close, on a WebSocket connection. Stored in the open project and identified by its own UUID. A text or binary message may arrive in several WebSocket frames.
_Avoid_: frame, stream, checkpoint item

**WebSocket frame**:
One protocol unit on the wire that carries all or part of a WebSocket message. It is not stored on its own and has no id.
_Avoid_: message, packet, chunk

**WebSocket extension**:
A protocol extension that the client offers and the upstream accepts in the `Sec-WebSocket-Extensions` handshake header. The proxy forwards only permessage-deflate (RFC 7692). It removes any other offer and records the name on the WebSocket connection. Not a Rig.
_Avoid_: extension on its own, plugin

**Streamed pair**:
A request/response pair whose head names a message framing, so the body in that direction is carried as stream messages as they arrive instead of being read whole. It is still a request/response pair, with the same UUID; its stored body is empty, and its stream messages hold the content.
_Avoid_: stream, gRPC call, streaming request, flow

**Body threshold**:
The size past which an ordinary request/response pair's body stops being read whole and is forwarded as it arrives, as it is too when its head declares more or it stalls for 2 seconds. From then on that body cannot be held or edited, and it is stored up to the threshold, marked too large. 64 MiB unless `body_threshold` sets it.
_Avoid_: size limit, max body size

**Stream message**:
One unit of a streamed pair's body in one direction, cut out by its message framing: a gRPC, gRPC-Web or Connect envelope, a server-sent event, or an NDJSON line. Stored in the open project and identified by its own UUID. The frames, chunks or DATA frames that carry it are wire detail with no id.
_Avoid_: message on its own, frame, chunk, event (which is a service instance notification), WebSocket message

**Message framing**:
How a streamed pair's body is cut into stream messages: `grpc`, `grpc-web`, `connect`, `sse` or `ndjson`. Each direction of a pair has at most one, read from that direction's head.
_Avoid_: codec, protocol (which is the HTTP version on a leg), content type

**Streamed state**:
A streamed pair's message framing in each streamed direction, and each direction's ending once the pair ended. Recorded on the pair from the moment the direction is live, so a traffic list tells a streamed pair apart before its response is stored, and queried with `streamed`, `request_framing` and `response_framing`. A response direction is part of it once its head is admitted.
_Avoid_: stream status, metadata.streamed (the response's record of how each direction went, which only an ended pair has)

**Joined request**:
A pair's raw request with a streamed request direction's stream messages put back into its body in their envelopes, as they went to the origin, so launching it replays the call. Computed on read, never stored; a pair that is not streamed joins to its raw request as stored.
_Avoid_: rebuilt request, reassembled body, replay request

**Protobuf text form**:
A gRPC, gRPC-Web or Connect stream message's protobuf payload decoded without a schema into protoscope-compatible text that states each field's wire type, so encoding it gives back the exact bytes. Computed on read, never stored. Not the text form of an HTTP/2 pair.
_Avoid_: prototext, textproto, JSON form, pretty payload

**Protobuf schema**:
A named set of protobuf message and service definitions stored in the open project, added from `.proto` files, a descriptor set, or a reflection fetch from an origin. Adding one under an existing name replaces it. No two schemas in a project define the same method. A gRPC, gRPC-Web or Connect pair matches the schema that defines the method its path names.
_Avoid_: proto, descriptor, schema on its own (which also means a database schema)

**Protobuf named form**:
A gRPC, gRPC-Web or Connect stream message's protobuf payload decoded with the schema of its pair's method into text that names each field, the way protobuf's own text format does. Encoding it re-encodes that message from the schema, so an edited message may not keep its original byte layout. Computed on read, never stored. Shown instead of the protobuf text form when a schema matches.
_Avoid_: prototext, textproto, schema form, typed form

**Waypoint**:
A hosts-style dial mapping (`<override> <hostname> [hostname...]`, with optional `:port`, `#` comments, IPv6, and alias chaining) stored verbatim as project-scoped text in the open project. Matching traffic dials the final resolved override destination while keeping the original `Host`/`:authority` header and TLS SNI intact.
_Avoid_: host override, redirect, DNS override, way point

**Launchpad**:
A named group of request/response pairs, each an ordinary traffic pair linked to the group rather than copied. A launchpad may have no members.
_Avoid_: Repeater, folder, tag

**Launchpad entry**:
A request/response pair linked to a launchpad. The same pair can be an entry in several launchpads.
_Avoid_: item, member row, copy

**Entry name**:
What a launchpad entry is called in its launchpad. It starts as the pair's path with its query, belongs to the entry rather than the pair, and stays with the entry when it moves. A researcher can rename an entry or clear its name. An entry with no name is shown by its path.
_Avoid_: title, label, URL

**Entry order**:
The order of a launchpad's entries, which changes only when a researcher moves entries. Every entry a launchpad gains goes last.
_Avoid_: sort order, position, original order

**Move**:
Taking entries out of one launchpad and putting them at a chosen place in another, or at a new place in the same one, keeping their entry order relative to each other. A move never copies, and is refused if the target already holds one of the pairs, or if any of the pairs is a pending launch and the target is another launchpad.
_Avoid_: drag, reorder when the entries change launchpad, copy

**Placement**:
Where a move puts its entries in the target: before a given entry of the target, or after its last entry. A placement before an entry that is not in the target, or that is itself moved, is invalid.
_Avoid_: anchor, position, drop target

**Launch**:
Sending a raw request from a launchpad through the proxy. Its request/response pair joins the launchpad, and the launch id is that pair's UUID. A launch is pending until it is completed, cancelled, or failed. While a launch is pending, its pair cannot be removed from its launchpad or deleted.
_Avoid_: replay, repeat, send

**Launch target**:
An explicit origin destination (host, port, TLS on/off, and optional SNI and ALPN list) given for a launch or launch connection, independent of the request's `Host` header.
_Avoid_: override host, custom host, endpoint

**Raw launch**:
A launch whose payload is sent as unparsed bytes to a launch target without HTTP request parsing, framing validation, or `Content-Length` recalculation.
_Avoid_: advanced mode, advanced launch, raw mode, unparsed launch

**Launch connection**:
A live, reusable origin connection owned by a service instance for the open project, identified by UUID, across which launches from any launchpad can be sent in sequence until closed.
_Avoid_: persistent socket, raw session, connection pool

**Browser view**:
Showing a request/response pair's stored response, unchanged, in a browser at the pair's original URL, without contacting the origin. Only that one navigation gets the stored response. Everything the page then loads is ordinary traffic. A browser view never creates a pair.
_Avoid_: replay, playback, revisit, show response, request in browser

**Armory**:
The request-template and run capability of a service instance. It is not stored and has no id.
_Avoid_: Intruder, fuzzer, using Armory as a control API collection or as a synonym for template or run

**Armory template**:
A reusable raw HTTP request with payload positions, stored in the open project and identified by UUID.
_Avoid_: Intruder template, payload template, request snippet

**Payload position**:
A marked slot in an Armory template.
_Avoid_: insertion point, fuzz point, placeholder

**Message-form body**:
The body of an Armory template or a launch that names a message framing (gRPC, gRPC-Web or Connect), written as each of its messages under a separator that says whether the message is in its protobuf text form or its protobuf named form. For every request it sends, Marasi encodes each message, a named one against the protobuf schema that defines the method in that request's path, and puts it back in its envelope, so every length follows the payloads. A Connect unary body is a single message with no envelope.
_Avoid_: joined request (the bytes that went to the origin, not an editable template), stream template, protobuf template

**Attack type**:
The strategy that maps wordlists onto payload positions for an Armory run: `harpoon`, `broadside`, `tandem`, or `maelstrom`. `harpoon` tests each position in turn using either one shared wordlist or one wordlist per position while other positions keep their fallback; `broadside` applies one shared wordlist to every position at once; `tandem` and `maelstrom` take one wordlist per position.
_Avoid_: sniper, battering ram, pitchfork, cluster bomb

**Armory run**:
An execution of an Armory template snapshot, stored in the open project and identified by UUID. It has an attack type, wordlists, concurrency limit, and lifecycle status.
_Avoid_: job, campaign, attack when referring to the stored record

**Paused run**:
An Armory run that sends no new requests until it is resumed or cancelled. It keeps its place in its payloads, and it lives only in the service instance that runs it: when that instance stops, the run is cancelled.
_Avoid_: held, suspended, or stopped run

**Armory run scope check**:
A scope check of every URL an Armory run requests, worked out from its template snapshot, attack type and wordlists without sending anything. It only informs: scope never holds a run back. It is partial when the run is too large to work out whole, or a wordlist or the template fails.

**Armory entry**:
An ordinary request/response pair linked to an Armory run rather than copied.
_Avoid_: result, hit, copy

**Failed attempt**:
A request an Armory run built from its payloads but did not send, because a payload left one of its messages unable to encode. It is recorded on the run with its payloads and the error, and counted in the run's progress, and the run goes on. It is not an Armory entry, because nothing went on the wire.
_Avoid_: failed request, error entry, skipped pair

**Test case**:
An assessment work item recorded in the open project, identified by UUID. It may link to request/response pairs and artifacts. Distinct from a predefined test case.
_Avoid_: logbook when referring to the record

**Predefined test case**:
A title, description, and category used as a starting point for a test case. It has no id and is not stored in the open project.
_Avoid_: test case when referring to the template

**Finding**:
A security vulnerability or discovery recorded in the open project, identified by UUID. It belongs to at most one test case. It may link to request/response pairs and artifacts, and may carry zero or more chronological retests.
_Avoid_: vuln, issue, logbook

**Retest**:
A chronological remediation verification check recorded against one finding in the open project, identified by UUIDv7. Each retest carries a required canonical status (`Fixed`, `Partial`, or `Vulnerable`), a Markdown note, an editable `tested_at` timestamp (defaulting to now; ties break by creation order), and its own linked request/response pairs separate from the finding's original evidence. A finding's current remediation status is derived from its latest retest; retests do not own artifacts.
_Avoid_: verification note, remediation status column, re-check

**Artifact**:
A file attached to either one test case or one finding, never both and never to a retest, identified by UUID. Any Markdown field on that record (a finding's write-up, treatment plan, or retest note, or a test case's note) may cite the record's own artifacts using `artifact:<id>` URIs.
_Avoid_: artefact, document attachment, attachment when referring to an Artifact

**Rig**:
A rig installation embedded in the open project and identified by its installation UUID. It holds a snapshot of a rig package (or a dormant record after uninstalling while keeping data) and runs only when locally trusted, activated for that project, and enabled.
_Avoid_: extension, plugin, script, special extension, checkpoint

**Rig library**:
The instance machine's local collection of installed rig packages available to import into projects or auto-include in new projects.
_Avoid_: rig store, extension library, marketplace, global rigs

**Trust registry**:
The instance machine's local record of approved package digests, granted permissions, per-project rig activations, and trusted Checkpoint scripts. Never stored in a `.marasi` project file.
_Avoid_: allowlist, approval store, trust table

**Rig package**:
A portable, self-contained bundle (`.marasi-rig`) of a rig's manifest, optional Lua modules (`hooks.lua`, `routes.lua`, `lib/`), generated static index, and optional opaque assets, identified by an author-qualified package ID (such as `tfkr/archive`).
_Avoid_: rig on its own when referring to the distributable bundle rather than a project installation, archive when the logical package is meant, extension package

**Rig digest**:
The canonical SHA-256 digest computed by the service over a rig package's normalized file paths and contents (domain-separated with `marasi-rig-v1\n`). Trust approval and change detection bind to the rig digest, never to a version string or stored hash.
_Avoid_: archive hash, zip hash, version

**Rig token**:
An opaque precondition token derived from a rig installation's rig digest and granted permissions. A client or bridge passes it on rig-scoped requests (`X-Marasi-Rig-Token`) so calls made before an update, permission change, or disable are refused.
_Avoid_: rig generation, extension token, digest header

**Rig setting**:
A named, typed value a rig package declares with a default and the researcher sets per project. The rig can read it but never change it.
_Avoid_: config, preference, client setting, rig secret (which never enters the project)

**Rig secret**:
A non-portable secret (such as an API key or token) stored locally on the instance machine under a package ID and never written to a `.marasi` project file.
_Avoid_: rig setting, credential, config

**Hook**:
An exported function in a rig package's `hooks.lua` (`request`, `response`, `ws_message`, or `stream_message`) that the proxy calls on in-scope traffic.
_Avoid_: callback, handler, global hook

**Rig route**:
An exported JSON-in/JSON-out handler in a rig package's `routes.lua`, invoked through the control API. Distinct from a route to an origin.
_Avoid_: route on its own (which means how Marasi reaches an origin), RPC endpoint, action (which is a manifest binding to a rig route)

**Rig action**:
A user-invocable command a rig package declares on a pair, finding, test case or the project, bound to one of its rig routes. Every client offers it in its own way.
_Avoid_: action on its own (which in a client can mean a menu item or shortcut), domain action, command

**Rig state**:
Ephemeral in-memory key-value data shared between one rig installation's hooks and rig routes, cleared whenever the rig reloads or unloads. Never persisted in a project.
_Avoid_: settings, cache, document

**Rig event**:
A live-only notification emitted by a rig over the event stream. Unlike a core event, it carries no event id, never enters the replay buffer, and is dropped under subscriber backpressure.
_Avoid_: event on its own when replay semantics matter, push message

**Logbook**:
The GUI name for the combined test case and finding list. It is not stored and has no id.
_Avoid_: using logbook as a control API collection or as a synonym for test case or finding

**Proxy log**:
A message recorded by the proxy and stored in the open project, identified by UUID. It has a severity and may name a request/response pair or a rig.
_Avoid_: instance log, rig log, event

**Proxy error response**:
A response Marasi makes for the client when it could not get one from the origin, giving the cause. It is never sent upstream, and the request/response pair that holds it is marked as Marasi's, not the origin's. A browser view and Marasi's own pages are deliberate answers, not proxy error responses.
_Avoid_: blank 200, Martian 502, Warning header, synthetic response

**Background job**:
Work that Marasi does on an open project after opening it, such as building the search index or the sitemap. It stops when the project closes and resumes from where it stopped on the next open. A client can ask for it to be rebuilt.
_Avoid_: task, migration, maintenance

**Event**:
A named live notification emitted by a service instance at the moment something happens. It is not stored with the open project. A client that reconnects can have recent events replayed from the replay buffer.
_Avoid_: Stream, message, log.

**Event id**:
The opaque value a service instance gives each event it publishes, the same for every subscriber, written as the event's SSE `id:`. A fresh stream starts with `stream.connected` carrying the current event id, so a client that drops before any event arrives still has one to pass back and resume the stream. It is the run ID and a sequence number, but clients compare it only for equality.
_Avoid_: event number, sequence, cursor. The MCP tool that returns the current one is `events_cursor`, and the text for MCP agents calls it a cursor; other prose and code still say event id.

**Replay buffer**:
The newest events a service instance keeps in memory, shared by all subscribers, so a client that reconnects with an event id gets the events it missed. It holds at most 4096 events or 16 MiB of payload, drops the oldest first, and is lost when the process ends.
_Avoid_: event log, history, backlog

**Stream reset**:
The `stream.reset` event a service instance sends first when a client asks to resume from an event id it cannot resume from: one older than the replay buffer (`expired`), from another run (`restarted`), or not one it issued (`invalid`). No events are replayed after it, so the client re-reads its state.
_Avoid_: resync event, gap event, and stream reset for an HTTP/2 `RST_STREAM`, which is unrelated

**Chrome path**:
A configured Chrome or Chromium executable location on the instance machine, tagged with an operating system.
_Avoid_: chrome dir, browser path, chrome_dirs

**Chrome profile**:
A named Chrome user-data identity registered in the machine config and shared across projects and service instances that use that config dir. Chrome creates the directory on first start.
_Avoid_: browser profile, user-data-dir when referring to the Marasi-managed name

**CDP endpoint**:
The Chrome DevTools Protocol address of a running chrome profile that Marasi started with CDP, which automation tools attach to. A running chrome profile has at most one, and it exists only while that Chrome runs.
_Avoid_: debugging port, DevTools port, remote debugging URL

**Wordlist**:
A named payload file that lives in the machine wordlists directory and is identified by its filename. Shared across projects and service instances that use that config dir. It is the file itself, not a pointer to a file elsewhere.
_Avoid_: dictionary, payload file, word list

**Report**:
A rendered assessment document from one report template and the open project's test cases and findings. It is not stored and has no id.
_Avoid_: export file, draft report

**Report template**:
A named file in the machine templates directory, identified by its filename. Shared across projects and service instances that use that config dir. It is the file itself, not a pointer to a file elsewhere.
_Avoid_: Armory template, predefined test case, template

### Updates

**Installed build**:
The Marasi executable on one machine that the CLI there runs and that every service instance started from it runs. An update through a service instance replaces the installed build on its instance machine.
_Avoid_: binary, install, app

**Channel**:
The stream of builds an installed build follows: release or nightly. It starts as the channel of the build that was installed, and a user can switch it. A development build has no channel.
_Avoid_: track, ring, stable, beta

**Release**:
A build of Marasi from main, named by the date it was cut.
_Avoid_: stable release, version

**Nightly**:
The latest daily build of Marasi. Only one nightly exists at a time; each one replaces the last.
_Avoid_: beta, preview, snapshot

**Update**:
A build on the installed build's channel that is newer than the installed build and replaces it once installed through a service instance. It is never older; going back to an older release is a reinstall.
_Avoid_: upgrade, patch, self-update

**Reinstall**:
An explicit replacement of the installed build with the latest build on its channel, even when that build is older. Projects opened in a newer build may not open in it.
_Avoid_: downgrade, rollback

**Restart**:
A service instance handing its name, open project, proxy listener address, and control listener network address to a successor started from the installed build, then exiting. If the successor does not become ready, the instance keeps them and keeps running.
_Avoid_: reload, relaunch

**Successor**:
The service instance a restart starts from the installed build to take over the restarting instance's name, open project, proxy listener address, and control listener network address. It becomes that instance once it reports ready.
_Avoid_: child, replacement, new instance

### Conformance

**Transparent**:
What the client receives through Marasi is what it receives going direct, down to header name case and order, unless the user intercepts or modifies the traffic. A correct origin stays correct and a broken origin stays broken; Marasi steps in only where keeping the origin's behaviour would corrupt another request/response pair.
_Avoid_: pass-through, faithful, compliant (compliance is what a leg rule checks)

**Conformance run**:
One way of putting Marasi in a tester's path, such as plain proxying, a Checkpoint hold that is forwarded, or a rig that edits nothing. Every conformance run is expected to be transparent.
_Avoid_: mode, profile; an Armory run is unrelated

**Client approach**:
How a client's traffic reaches the proxy listener: an absolute-form request, plain HTTP inside `CONNECT`, or TLS inside `CONNECT`.
_Avoid_: route, which is how Marasi reaches the origin; entry

**Leg rule**:
An RFC requirement on what Marasi itself sends on one leg, such as removing the fields that `Connection` names, that a direct baseline cannot show because the direct run has no proxy.
_Avoid_: hop-by-hop check, compliance test

**Direct baseline**:
A tester's recording of a case when it talks to the target with no proxy in between. Proxied recordings of the same case are scored against it.
_Avoid_: golden file, expected output, reference run

**Client leg**:
The connection between a client and the proxy listener, on which Marasi acts as the server.
_Avoid_: downstream, inbound side

**Origin leg**:
The connection between Marasi and the origin, or the upstream proxy on the way to it, on which Marasi acts as the client.
_Avoid_: upstream leg, outbound side

**Origin fixture**:
A fake origin that sends exactly the bytes or frames one conformance case calls for, and names the RFC rule that case exercises.
_Avoid_: mock server, stub, test server

**Allow-list**:
The documented exceptions to transparency that Marasi keeps on purpose, because it is a proxy. Each entry names what may differ from the direct baseline and gives the reason.
_Avoid_: ignore list, exemptions, waivers
