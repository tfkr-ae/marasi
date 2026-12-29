# Capture and search traffic

## Capture

1. Set the scope with `scope_default` and `scope_include` before any traffic flows: what is out of scope is never stored.
2. Take the proxy address from `proxy_listener` in `service_status`. If it is null, call `listener_start`.
3. For a browser, call `chrome_start`. For another client, point it at the proxy and give it the CA from `certificate_get`. Make sure it does not bypass the proxy for localhost or through `NO_PROXY`.
4. Find the pair with `traffic_list` and read it with `traffic_get`. The capture is complete when that shows both request and response: an answer in the client alone does not prove that Marasi captured it.

<!-- shared: browser-view -->

## Narrow before you read

Raw messages are large. Start from `traffic_sitemap` or a count to see what is there, narrow `traffic_list` with `q`, and call `traffic_get` only for the pairs that matter.

<!-- shared: http2-text -->

## Query fields

`q` means the same in every tool that queries traffic.

| Fields | Operators |
| --- | --- |
| `host`, `scheme`, `path`, `content_type`, `method`, `upstream_proxy`, `client_protocol`, `origin_protocol`, `request_framing`, `response_framing`, `finding.severity`, `test_case.category` | `=`, `!=`. `method` and `finding.severity` ignore case. |
| `status_code`, `length`, `number`, `grpc_status`, `finding.cvss_score`, `requested_at`, `responded_at` | `=`, `!=`, `<`, `<=`, `>`, `>=` |
| `request_head`, `request_body`, `response_head`, `response_body`, `note`, `metadata`, `websocket_message`, `stream_message`, `test_case.tags` | `:` |
| `metadata.<key>`, `highlight` (1 to 8) | `=`, `!=`, and `:*` for any value |
| `launchpad`, `finding`, `test_case`, `websocket` | `=`, `!=` with an id, and `:*` for any. `finding:"text"` and `test_case:"text"` search the record. |
| `id`, `sitemap` (a node from `traffic_sitemap` and all below it) | `=`, `!=` |
| `in_scope`, `streamed:*` | alone, or after `NOT` |

`status_code:*` matches pairs that have a response. `order_by` takes `requested_at`, `number`, `method`, `host`, `path`, `status_code`, `content_type`, `length`, `client_protocol` or `origin_protocol`.

<!-- shared: query-traps -->

<!-- shared: query-examples -->

These are the values of `q` itself. In JSON or a string literal, escape each backslash and quote once more.
