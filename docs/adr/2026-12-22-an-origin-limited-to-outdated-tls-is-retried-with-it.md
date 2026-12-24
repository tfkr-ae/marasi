# An origin limited to outdated TLS is retried with it

Marasi's handshake with an origin mimics Chrome, which speaks TLS 1.2 and 1.3 only. An origin limited to TLS 1.0 or 1.1, such as an old appliance or internal application, answered every request with a 502 proxy error response, though such origins are ones testers need to reach.

When the handshake fails because of the TLS version, Marasi now dials the origin once more on the same route and offers TLS 1.0 to 1.2 with every cipher suite utls has. The retry does not mimic Chrome, which has no such handshake to mimic. `metadata.origin_outdated_tls` of every pair the connection carried names the version (`TLS 1.0` or `TLS 1.1`), and is absent for any other pair. Like `metadata.origin_certificate_error` ([An origin certificate that does not verify is accepted and recorded](2026-12-22-an-origin-certificate-that-does-not-verify-is-accepted-and-recorded.md)), it comes with the response.

- **Only a version failure is retried.** A reset, a timeout or any other alert fails as before, so an origin that is down is not dialled twice.
- **TLS 1.2 stays on offer in the retry**, so someone who forges the refusal cannot push an origin that speaks TLS 1.2 to an older version.
- **HTTP/2 is not offered in the retry**, because it needs TLS 1.2. A launch written as `HTTP/2` still gets a 502. The exception is a launch target's own ALPN list, offered as given ([A launch target can name the ALPN list it offers](2026-12-24-a-launch-target-can-name-the-alpn-list-it-offers.md)).
- **The TLS of an HTTPS upstream proxy is not retried.** It carries credentials.

**Considered options:** offer TLS 1.0 and 1.1 in the first handshake (rejected because it would no longer look like Chrome's to any origin); remember per host which origins need the retry (rejected because the cache can be stale, and the cost it saves is one extra connection to a rare origin).

**Consequences:** each new connection to such an origin costs two. SSL 3.0 and origins that accept only DHE cipher suites remain out of reach, since utls speaks neither.
