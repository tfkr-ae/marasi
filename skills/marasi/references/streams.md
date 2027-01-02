# Marasi: streamed pairs and protobuf

## What a streamed pair is

<!-- shared: streamed-pair -->
A pair whose request or response `content-type` names a message framing is a streamed pair: `application/grpc*` (`grpc`), `application/grpc-web*` (`grpc-web`), `application/connect+*` (`connect`), and in responses `text/event-stream` (`sse`) and `application/x-ndjson` or `application/jsonl` (`ndjson`). Unary Connect (`application/proto`, `application/json`) stays an ordinary pair.
<!-- /shared -->

Each stream message goes on as soon as it is whole and is stored as its own record with its own UUID. The pair itself is stored with its heads and **empty bodies**, so `traffic get` never shows the messages.

- `stream messages <pair-id>` pages both directions, oldest first; `-q` searches them (`stream messages --help` lists the fields).
- `stream get <pair-id> <message-id>` prints one message, ending with its text form.
<!-- shared: streamed-reads -->
- Every pair read carries `streamed`: `null`, or each direction's `framing` and `ending` (`null` while live, then `complete`, `cancelled`, `reset` or `cut short`). `metadata.streamed.<direction>.trailers` holds `grpc-status`.
- Query streamed pairs with `streamed:*`, `request_framing`, `response_framing`, `grpc_status` and `stream_message:"text"`.
<!-- /shared -->
- To count calls per gRPC method, use `traffic count --by path` with a `request_framing` query, not a traffic list page.

<!-- shared: stream-payloads -->
Payloads in JSON are base64 of the message without its 5-byte envelope. gzip and deflate messages are stored decompressed (`compressed` true); other encodings are stored as received and have no text form.
<!-- /shared -->

## Text forms

<!-- shared: text-forms -->
A protobuf message's text form is its **named form** (protobuf text format with field names: `name: "hi"`, `inner { … }`) when a protobuf schema defines the call's method, and its **protoscope** text otherwise (`1:VARINT 150`, `2:LEN {"a string"}`). A `+json` message's text is its JSON. Server-sent events and NDJSON have none.
<!-- /shared -->

`--form named` or `--form protoscope` asks for one form; reads carry `form` saying which you got.

Every edit and injection takes the text form too. **Send `--form protoscope` whenever you write protoscope text**: once a schema matches the method, text without `--form` is read as the named form and refused. Text that does not parse is refused with its line and column, and nothing is sent.

## Add a protobuf schema

```sh
marasi proto add "$SCHEMA_NAME" "$PROTO_DIR"
marasi proto fetch "$ORIGIN_URL"
```

`proto add` takes `.proto` files or a directory (pass the directory your `import` lines are relative to), or `--descriptor-set` from `protoc --include_imports -o` or `buf build -o`. `proto fetch` reads the origin's gRPC reflection service through Marasi's own listener, so it obeys scope and the upstream proxy, and is stored as traffic; add `-H` for a reflection service behind authentication. A schema applies to every read from then on, including pairs captured before it was added. Adding under an existing name replaces it; a method another schema already defines is refused with `proto_schema_clash`.

## Hold and edit messages in Checkpoint

With `checkpoint stream-intercept on`, each stream message is held as an item of type `stream`, and each direction's trailer block as an item of type `trailer` (`checkpoint list --kind stream`, `--kind trailer`). The heads are held as ordinary `request` and `response` items with empty bodies.

- Edit a message with `checkpoint forward <id> --text --file "$FILE"`, in the form `checkpoint get` showed (`--form` to say otherwise). Marasi re-encodes it and fixes every length and envelope. Unchanged text forwards the original bytes.
<!-- shared: trailers-order -->
- Edit a trailer block's `name: value` lines to change what the client sees, such as `grpc-status: 7`.
- While one message is held, the sender's later messages wait behind it; the other direction keeps flowing.
- A length-changing edit or a drop is refused on a direction whose head carries `content-length`. A message with an encoding Marasi does not decode cannot be edited.
<!-- /shared -->

Turn `stream-intercept` off again when you are done.

## Inject or cancel

`stream inject <pair-id> --direction request|response` sends a new message into a running call, `request` toward the origin and `response` toward the client, from `--file` or stdin. For `grpc`, `grpc-web` and `connect` give the message without its envelope (or `--text` for its text form); for `sse` and `ndjson`, end it with a blank line or a newline. It never lands inside another message, and runs through hooks and Checkpoint like any message.

`stream cancel <pair-id>` ends a running call on both legs. A project switch, restart or service stop cancels every running call.

## Replay a call

A captured streamed pair has empty bodies, so build the request from its messages:

```sh
marasi traffic request "$PAIR_ID" > "$REQUEST_FILE"
marasi launchpad launch "$LAUNCHPAD_ID" --scheme https --raw-file "$REQUEST_FILE"
```

`traffic request` joins the request messages back into the body, as they went to the origin. It is refused with `stream_request_open` while the request direction is still being sent.

To edit a gRPC, gRPC-Web or Connect call by field name, print a message-form body, edit the messages, and launch it with the framing `traffic request` names on stderr:

```sh
marasi traffic request "$PAIR_ID" --form named > "$REQUEST_FILE"
marasi launchpad launch "$LAUNCHPAD_ID" --scheme https --framing grpc --raw-file "$REQUEST_FILE"
```

<!-- shared: framed-launch -->
Given a framing, Marasi encodes each message and rebuilds every envelope and length before sending. A launch is one shot: it replays client streaming but cannot drive an interactive bidirectional call.
<!-- /shared -->

Its response messages are under `stream messages <launch-id>`.

## Lua

A rig's `hooks.lua` `stream_message` hook sees each message (`rig api streammsg`).

<!-- shared: stream-lua -->
`message:text()` gives its text form and `message:set_text(text [, form])` encodes an edit (requires `hooks:write`); it raises on text that does not parse, so wrap it in `pcall`. From `routes.lua` (with `traffic:read`), `marasi:streams()` reads stored messages (`messages`, `message`). The Checkpoint script's `interceptStreamMessage` decides what Checkpoint holds.
<!-- /shared -->
