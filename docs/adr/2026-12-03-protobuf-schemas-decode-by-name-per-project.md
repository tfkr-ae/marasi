# Protobuf schemas decode messages by name, per project

A project holds **protobuf schemas**, each named, added from `.proto` files (compiled when added), a descriptor set, or a reflection fetch from an origin. Only the compiled definitions are stored. Adding a schema under an existing name replaces it. A gRPC, gRPC-Web or Connect pair matches the schema that defines the method its path names, looked up on read, so adding a schema also decodes pairs captured before it. Adding a schema that defines a method another schema already defines is refused, and the clashing methods are named.

When a schema matches, a protobuf message is shown and edited in its **protobuf named form**: protobuf's text format with field names, extended so a field the schema does not define is written in protoscope syntax and kept on edit. The protobuf text form (protoscope) stays available on request. An unedited message, or a named form submitted unchanged, goes out as the bytes it came in. An edited named form re-encodes only that message from the schema, so its byte layout may change. A message whose bytes do not parse against the schema falls back to the protobuf text form. JSON-coded messages are unchanged.

A reflection fetch (`grpc.reflection.v1`, falling back to `v1alpha`) is sent only when the tester asks. It goes through Marasi's own listener like a Launchpad request, so it obeys scope and the selected upstream proxy, and it is stored as an ordinary streamed pair.

Armory message-form bodies say each message's form in its separator (`--- message named ---`). A named message is encoded against the schema for the method in that request's rendered path when the request is sent. If none matches, the request is recorded as not sent, as for any other encode failure.

Launchpad uses the same message-form body. `traffic request --form` prints a streamed pair's request as one instead of the joined bytes, and a launch that names a framing is encoded with Armory's encoder. A launch without a framing is raw bytes, as before.

Decoding uses `google.golang.org/protobuf` (`protodesc`, `dynamicpb`, `protoreflect`), and `.proto` files are compiled with `github.com/bufbuild/protocompile`. Both are exceptions to the standard-library-first preference: rebuilding a descriptor runtime or a `.proto` compiler (imports, options, editions, well-known types) is a large project in its own right. The schema-less protoscope codec stays Marasi's own, as the 2026-11-20 ADR records.

**Considered options:**
- **Schema storage:** per machine, like upstream proxies, was rejected because a schema describes one target and should travel with its project.
- **Fetching reflection:** fetching it automatically on an unknown method sends traffic the tester did not make. Fetching it as a hidden side request leaves target traffic out of the log and skips the upstream proxy.
- **Method clashes:** "newest schema wins" and a tester-set priority both make it hard to tell which schema decoded a message.
- **Named form:** Google's text format alone silently drops unknown fields on edit. Falling back to the text form for any unknown field loses names exactly where server and schema have drifted.
- **Armory:** a template-wide form field, or detecting the form from the text, was rejected for the same reasons the 2026-11-23 ADR gives.

**Consequences:**
- A schema change alters how stored messages read, so the service instance emits `proto.schema.changed`.
- Reads and edits carry a `form` field (`named` or `protoscope`), and Lua's `text`/`set_text` take an optional form.
- A new `marasi proto` command group and `/proto/schema` control routes are added.
- Two modules join `go.mod`.
- The `grpc-client` and `connect-client` conformance suites gain a `checkpoint-edit-named` run. Each tester's own definitions are loaded as a schema, and every protobuf stream message is forwarded as its named form with the whitespace changed, which forces a re-encode. A case passes when the tester's own checks pass, which shows a re-encode keeps the meaning of messages from other implementations.
