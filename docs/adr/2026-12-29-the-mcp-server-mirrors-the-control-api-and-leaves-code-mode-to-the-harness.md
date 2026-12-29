# The MCP server mirrors the control API and leaves code mode to the harness

Agents drive Marasi through the CLI and its skill, so every intermediate result, such as a base64 body from `traffic get`, passes through the model. Each service instance now serves MCP at `/mcp` on its control listener, with one typed tool per control API operation. A harness with code mode turns those tools into functions, runs the model's script itself, and shows the model only what the script returns. The MCP server has no code mode of its own.

- **Tools keep the control API's shapes.** A tool takes and returns the JSON its route does, so there is one contract. Each tool declares an output type, which a harness needs to give scripts typed results. A tool calls the same handler as every other client, so validation, events and tokens behave the same.
- **Every operation has a tool, and nothing is withheld.** An agent with a shell can already do all of it through the CLI. Tools are marked read-only or destructive, and the client decides what to ask the user about.
- **Tools that change the open project require the project token.** The control API keeps it optional for `curl`, but a script can pass it at no cost, and a user can switch projects while a script runs.
- **Three kinds of route do not map directly.** `/events` never ends, so `events_cursor` and `events_wait` replace it. `events_wait` requires a starting event id, because an agent that waits only after triggering something can miss it. Routes that carry raw bytes use base64 in JSON or save to a path on the instance machine. The pairing route answers only the socket, so over the network the pairing tool builds the payload from the address and password the client already used.

**Considered options:**

- **A tool that runs Lua or JavaScript against the control API.** Rejected because code mode belongs to the harness, which can also combine Marasi with files, a shell and other servers. It would also need its own sandbox, limits and API documentation. `workshop_run` does run Lua in the service, but only as the tool for an existing Workshop route.
- **Fewer tools, each with an `action` field.** Rejected because types become looser, and reads share a permission with deletes.
- **A small set of task-level tools.** Anthropic's tool-writing guidance prefers this to wrapping every endpoint. Rejected as the starting point because it covers only part of the API and adds a second contract. Its warning that agents pick wrongly among many tools still holds, so agents are tested on real tasks before release, and a task-level tool is added where they struggle.
- **A generic `api_request` tool.** Rejected because it is untyped and cannot be marked read-only.
- **A `list_tools` tool.** Rejected because `tools/list` is part of MCP, and searching it is the client's job.
- **MCP served only by the CLI.** Rejected because a remote client could not connect directly. `marasi mcp` is a stdio bridge for clients that cannot reach the socket.
- **Implementing the protocol with the standard library.** Rejected because MCP has two live generations, with and without a handshake, and the official Go SDK follows both.

**Consequences:**

- A client that loads every tool definition upfront pays for about 240 of them.
- A harness without code mode makes each call through the model.
- A new route needs a tool, and a test fails without one.
