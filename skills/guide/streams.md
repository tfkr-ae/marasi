# Streamed pairs and protobuf

<!-- shared: streamed-pair -->

The pair keeps its heads and **empty bodies**. Its messages are records of their own, read with `stream_messages` and `stream_get`.

<!-- shared: streamed-reads -->

<!-- shared: stream-payloads -->

To see which gRPC methods were called, use `traffic_count_by_path` with `request_framing = "grpc"`.

## Text forms

<!-- shared: text-forms -->

Edits and injections take the same text. **Set `form` to `protoscope` whenever you write protoscope**: once a schema matches the method, text without a form is read as the named form and refused. Refused text sends nothing.

To get field names, try `proto_fetch` first, and use `proto_add` when the origin has no reflection. Schemas also apply to pairs captured earlier.

## Hold and edit

Follow the Checkpoint steps in topic `launching`, with `checkpoint_stream_intercept`. The heads are held only by `checkpoint_intercept`. Edit a message through `text`, and a trailer block through `raw`.

<!-- shared: trailers-order -->

## Replay a call

1. Call `traffic_request` with `form` to edit messages as text, or without it to resend the bytes as they were.
2. Decode `raw`, edit the messages under their separator lines, and encode it again.
3. Launch it as topic `launching` says, with the `framing` that `traffic_request` returned. Leave `framing` out if you did not ask for a form.
4. Read the answer with `stream_messages`, using the `launch_id` as the pair's id.

<!-- shared: framed-launch -->

To send messages into a call that is still running, use `stream_inject`.

## Lua

A rig's or Bench hook's `stream_message` function sees each message.

<!-- shared: stream-lua -->
