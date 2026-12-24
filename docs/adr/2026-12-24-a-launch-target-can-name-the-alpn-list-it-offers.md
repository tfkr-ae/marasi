# A launch target can name the ALPN list it offers

Raw launches and default launch connections offered every TLS origin `http/1.1` alone. An origin that speaks HTTP/2 only on a connection that negotiated `h2` could not be sent hand-written frames, and `protocol: "h2"` does not help, because Marasi then writes its own framing on the connection.

A **launch target** now takes an optional `alpn` list, next to its SNI, since both shape the same origin TLS handshake. Marasi offers exactly that list and leaves the bytes to the tester: `alpn` never starts Marasi's own HTTP/2 framing. An omitted list keeps the old offer, and an explicit empty one sends no ALPN extension.

- **Where it applies.** A raw launch with a TLS target, and a launch connection opened with TLS and no `protocol`. A list without TLS, on a normal launch, with `connection_id`, or with `protocol: "h2"` is refused with a 400, as is a name that is empty, longer than 255 bytes, or not printable ASCII without spaces (JSON cannot carry arbitrary bytes, so such a name would not reach the origin as meant).
- **What the origin chose is a result, not an error.** `negotiated_alpn` holds it, empty when the origin chose none: on the launch connection's record and events, and in each pair's metadata next to `metadata.target.alpn`. It is absent when no list was given.
- **A normal launch fails closed.** On a connection whose origin chose anything but `http/1.1`, `http/1.0` or none, a normal HTTP/1.1 launch is refused as a protocol mismatch, not written into another protocol. Raw launches go ahead.
- **The outdated TLS retry offers the same list**, `h2` included, unlike every other dial.

**Considered options:** `alpn` beside `target` (rejected because the list belongs to the handshake the target describes, and `metadata.target` then records the whole of it); a `protocol: "raw-h2"` value (rejected because it covers one protocol, and the offer itself is what a tester varies); failing a launch whose origin did not choose from the list as hoped (rejected because how an origin negotiates is often what is being tested).

**Consequences:** a pair launched raw keeps `client_protocol` and `origin_protocol` `http/1.1` whatever was negotiated, because Marasi does not parse what it sent. `metadata.negotiated_alpn` is where the protocol of the connection is read.

This amends [Launch connections are explicit global handles that fail closed](2026-12-24-launch-connections-are-explicit-global-handles-that-fail-closed.md), [Raw launches dial the origin directly and skip HTTP hooks](2026-12-24-raw-launches-dial-the-origin-directly-and-skip-http-hooks.md) and [An origin limited to outdated TLS is retried with it](2026-12-22-an-origin-limited-to-outdated-tls-is-retried-with-it.md).
