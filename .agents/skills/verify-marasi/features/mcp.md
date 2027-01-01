# MCP server

Every instance serves MCP at `/mcp` on its control listener, with a typed tool for each control API operation. `mcp` bridges an agent that speaks stdio to one instance. Each request goes through one of three doors: the socket, the network address, or the bridge. Agents speak one of two protocol versions: `2026-07-28`, which has no handshake, and `2025-06-18`, which starts with `initialize`.

## Sub-features

- List and call tools through each door with each protocol version.
- Refuse a network request without the control password, and without a password set, a foreign `Origin` or `Host`.
- Require `project_token` on tools that change the project.
- Wait for events with `events_cursor` and `events_wait`.
- Return files as base64, or write them with `save_to`.
- Install a rig from a folder with `rig_install`.
- Return the pairing payload with `service_control_pair`.
- Keep an agent connected through `mcp` while the instance stops and starts.

## How to get to it (user POV)

Start a second instance with its own name and project, `MARASI_PASSWORD` exported and `--control-address 127.0.0.1:0`, as in [control listener](control-listener.md). An agent is added with the commands under "MCP server" in the README.

## Driving it with shell and curl

Define one request helper for each protocol version. Both print the response headers, then the JSON-RPC message from the event stream's `data:` line. Pass `--unix-socket "$SOCKET" http://marasi/mcp`, or `-H "Authorization: Bearer $MARASI_PASSWORD" "http://$CONTROL_LISTENER/mcp"`.

```bash
mcp_new() { # method, tool name or "", params without _meta, curl arguments
  local method="$1" name="$2" params="$3"; shift 3
  curl -sS -i "$@" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -H 'Mcp-Protocol-Version: 2026-07-28' -H "Mcp-Method: $method" ${name:+-H "Mcp-Name: $name"} \
    -d "$(jq -nc --arg m "$method" --argjson p "$params" '{jsonrpc:"2.0",id:1,method:$m,params:($p+{_meta:{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{name:"verify",version:"1"},"io.modelcontextprotocol/clientCapabilities":{}}})}')"
}
mcp_old() { # method, tool name (unused), params, curl arguments
  local method="$1" params="$3"; shift 3
  curl -sS -i "$@" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -H 'Mcp-Protocol-Version: 2025-06-18' \
    -d "$(jq -nc --arg m "$method" --argjson p "$params" '{jsonrpc:"2.0",id:1,method:$m,params:$p}')"
}
```

A call is `mcp_new tools/call service_status '{"name":"service_status","arguments":{}}' …`. Its answer is in `result.structuredContent`; a refusal has `result.isError` true and the control API's error body in `result.content[0].text`.

1. On the socket and on the network address, with each helper, require `tools/list` to return the same tools, among them `service_status`, `events_wait` and `guide`, and require `service_status` to return this instance's name and a `project_token`. With `mcp_old`, also send `initialize` with `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"verify","version":"1"}}` and require `serverInfo.name` `marasi` and non-empty `instructions`.
2. On the network address, require HTTP 401 `unauthorized` with no password and with a wrong one.
3. Take `after` from `events_cursor`, send a request through the proxy listener, then call `events_wait` with `after`, `"types":["traffic.response"]` and `"timeout_ms":10000`. The event was published before the wait, so it must return at once with `timed_out` false. Require `traffic_get` with the event's pair id to return the origin's bytes in base64.
4. Call `finding_create` without `project_token` and require `invalid_arguments`; with `stale.0`, `project_changed`; with the token from `service_status`, a finding that `finding list` then shows.
5. With each helper on the network address, take `after` from `events_cursor` and start an `events_wait` for `checkpoint.held` with it and `"timeout_ms":300000` under `curl --max-time 2`. While it waits, `lsof -nP -a -p "$INSTANCE_PID" -iTCP` shows its connection as `ESTABLISHED`. After curl gives up, the connection must be gone: `CLOSE_WAIT` means the call still runs.
6. Call `report_export` with a `template`, `start`, `end`, `created_at` and `save_to` set to a new absolute path. Require the file on disk, a result with `path` and no `content`, and `path_already_exists` on a second call. Without `save_to`, `content` must decode to the same bytes.
7. Write a rig folder with a `manifest.json` and a `routes.lua`, and call `rig_install` with `dir`, `"replace":true`, `"approve":true` and the token. Require `rig_call`, with the installation `id` and the route as `name`, to answer. Break `routes.lua`, install again, and require an error naming the file and line, while `rig_call` still answers from the working version.
8. `service_control_pair` on the socket and the network address must return the URL, the password and the instance name.
9. Run `mcp` with a pipe held open on stdin, once with `--instance` and once with `--remote` and `MARASI_PASSWORD`. Write one JSON-RPC message a line: for `2026-07-28` the body `mcp_new` sends, for `2025-06-18` an `initialize` first. Require `service_status` to answer in both versions. Then `service stop`, and require the next call on the same pipe to return `instance_not_running`. Start the instance again with the same address and password, and require the call after that to succeed. Every stdout line must be JSON, and closing stdin must end the process with exit 0.
10. Over the network address, call `service_control_update` with `{"no_password":true}` and require a result and a `Connection: close` header. Now a request with no password gets 200, `Origin: https://evil.example` gets 403 `origin_not_allowed`, and `Host: evil.example` gets 421 `host_mismatch`. Set the password again.
11. If `claude` or `codex` is installed, run the README's `mcp add` commands with `CLAUDE_CONFIG_DIR` and `CODEX_HOME` set to scratch directories, from an empty scratch directory, so the user's own settings stay untouched. Require `claude mcp list` to show each as connected. `codex mcp list` never connects: send `initialize`, `initialized` and `mcpServerStatus/list` to `codex app-server` and require the tools of each server.

## Gotchas

- `claude mcp list` and `mcpServerStatus/list` prove the bridge, not the instance: while the instance is down or refuses the password, the bridge lists the tools of its own build. Only a tool call reaches the instance.
- Answers come as server-sent events. Read the line that starts with `data: `.
- An instance started while the shell holds the bridge's pipe open inherits it, and the bridge never sees stdin close. Close the descriptors for that command, as in `service start … 3>&- 4<&-`.
- For `2026-07-28`, the `Mcp-Method` and `Mcp-Name` headers must match the body.
- Pairing results, the agent's settings and `ps` output hold the password. Replace it before you keep them as evidence.
- `go test ./service ./cmd/marasi -run 'TestMCP'` checks every route and command for a tool. Run it after adding either.
