# Marasi: Armory

Armory sends many requests built from a template and wordlists. A template is a raw request with payload positions; a run combines a template, a mode and wordlists. **Starting a run sends traffic**, so start one only when the user asked for it and the target is in scope.

## Build a template

The easiest start is a captured pair:

```sh
marasi armory template create --from-pair "$PAIR_ID" --json
```

It is named `METHOD host path` and renders back to the captured request byte for byte. It has no payload positions yet: write the file with `armory template get`, wrap each value to fuzz in `@@…@@`, and save it with `template update --raw-file`.

The template is a Go template, so these characters are escaped: `\` as `\\`, `@` as `\@`, and `{{` as ``{{`{{`}}``. A template from a pair is escaped for you; escape anything you add.

A payload position is `@@fallback@@`, optionally followed by functions applied in order: `@@x@@.urlencode()`. The functions are `upper`, `lower`, `reverse`, `trim`, `base64`, `hex`, `sha256`, `urlencode`, `pathescape` and `raw`.

A template whose request line ends `HTTP/2` is sent over HTTP/2.

<!-- shared: armory-length -->
On HTTP/1.1 every request's `Content-Length` is set to its body's length. On HTTP/2 a template whose fallback has a single `content-length` equal to its body's byte length (with no `transfer-encoding` and no payload position on that line) updates that value in place for each request; any other HTTP/2 head is sent as typed.
<!-- /shared -->

## Fuzz a gRPC, gRPC-Web or Connect call

`template create --from-pair` on a captured call builds a **message-form body** with the call's framing. To write one by hand, pass `--framing grpc`, `grpc-web` or `connect`. For byte-level fuzzing, add `--form protoscope` to `--from-pair`. `marasi skill streams` says how to add the schema the named form needs. The body is each request message under a separator line:

<!-- shared: message-form -->
- `--- message named ---` then the message in protobuf named form, such as `name: "@@x@@"`. It is encoded against the schema for the method in each request's rendered path, so a request whose method no schema defines fails.
- `--- message ---` then the message in protoscope text, such as `1:LEN {"@@x@@"}`.
- `compressed` in the separator (`--- message compressed ---`) compresses that message with the head's `grpc-encoding`, gzip or deflate.

Every request re-encodes each message and builds a fresh envelope, so a payload of any length stays well formed. The head must name the framing: `content-type: application/grpc` on an `HTTP/2` head for gRPC; `application/grpc-web` (or `application/grpc-web-text`, base64 encoded) on HTTP/1.1 for gRPC-Web; `application/connect+proto` for Connect streaming; `application/proto` or `application/json` with exactly one separator for Connect unary.

A position inside a quoted string is escaped as that string's syntax, so quotes, backslashes and any bytes arrive as exactly the payload. End its functions with `raw` (`@@x@@.raw()`) to insert the payload as written, for example to add a field. A position elsewhere, such as a bare number, goes in as written.

Saving refuses a template whose content type does not name its framing, a position that opens inside a string and closes outside it, or a message that does not encode with its fallback payloads; the error names the line and column.
<!-- /shared -->

## Run it

Validate before creating (pass `--framing` for a message-form body), and create before starting: creating does not send anything.

<!-- shared: armory-harpoon -->
`harpoon` accepts either one shared wordlist for every payload position or one non-empty wordlist per position in order, testing each position in turn with its assigned wordlist while the others keep their fallback.
<!-- /shared -->

Before you start, run `run scope <run-id>` and read `out_of_scope` and `complete`. Scope never holds a run back, and `run start` warns but sends anyway. When `scope_enabled` is true and either URLs are out of scope or `complete` is false, tell the user and start only if they agree.

- A payload that leaves a message unable to encode is not sent: it is a failed attempt, listed by `run failed-attempts <run-id>`, and the run goes on. Failed attempts are not pairs, so `run traffic` never shows them.
- `run pause` stops new requests; requests in flight still finish. `run resume` sends the rest, with nothing lost or sent twice. `run cancel` drops the queue. A pause lasts only while the instance runs.
- `run list --status in_progress,paused` lists the active runs.
- Inspect a finished run's traffic with `run traffic`, or `traffic count --by status_code -q 'metadata.armory_run_id = "<run id>"'`, and `--by grpc_status` for gRPC.
