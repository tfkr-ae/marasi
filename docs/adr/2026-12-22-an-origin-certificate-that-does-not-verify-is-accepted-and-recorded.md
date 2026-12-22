# An origin certificate that does not verify is accepted and recorded

Marasi verified every origin's certificate and answered a request to an origin that failed with a 502 proxy error response. A site with a self-signed or expired certificate could not be tested at all. The browser could not offer its own warning page either, because it only ever sees Marasi's leaf, which it trusts.

Marasi now completes the TLS handshake with any origin and carries the traffic. It still checks the certificate, against the system roots plus the CA of the route's upstream proxy, and records why it did not verify in `metadata.origin_certificate_error` of every pair the connection carried. The field is absent when the certificate verified. Clients read it in pair reads and in the `traffic.response` event, and find the pairs with `metadata.origin_certificate_error:*`. The validity period, the host and the trust are checked apart, so an expired, self-signed certificate reports both problems on every platform.

- **The TLS of an HTTPS upstream proxy is still verified** and fails closed. That connection carries the upstream proxy's credentials and all of the project's traffic, and its entry can name a CA.
- **An upstream proxy check still reports `tls_verification`** for a target whose certificate does not verify. The check exists to find configuration problems, and the usual cause is an intercepting upstream proxy whose entry has no CA.

**Considered options:** a warning page with an accept button, kept per host (rejected because scripts, API clients and launches cannot click it, and a tester meets such origins all the time); a setting to turn verification off (rejected because the tester would have to find it after the first failure, and the record already tells an unverified origin from a verified one).

**Consequences:** a request, with any credentials in it, is sent to an origin whose identity was not proved, and the warning comes with the response, not before it. A client that must refuse such an origin cannot rely on Marasi to do so. The request is stored before it goes out, so its `traffic.request` event does not have the field, and a streamed pair has it only once the pair ends.
