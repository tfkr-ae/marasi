# Protobuf schema

Users give a project protobuf schemas so gRPC, gRPC-Web and Connect pairs read, edit and fuzz by field name instead of protoscope numbers. A schema applies to any pair whose path names one of its methods, including pairs captured before the schema was added. No two schemas define the same method.

## Sub-features

- Add a schema from `.proto` files or directories with `proto add NAME FILE|DIR...`. The well-known types are available without being supplied, a directory names files by their path inside it, and a compile error is refused with file, line and column.
- Add a schema from a descriptor set with `proto add NAME --descriptor-set FILE` (`protoc -o` with `--include_imports`).
- Fetch a schema from an origin's gRPC server reflection service with `proto fetch ORIGIN_URL [--name NAME] [-H "Name: value"]`. It goes through Marasi's own listener (so scope and the upstream proxy apply) and is stored as a streamed pair.
- List schemas with `proto list`, read one's services, methods and message types with `proto get NAME`, and remove one with `proto remove NAME`.
- Choose human-readable or `--json` output.

## How to get to it (user POV)

Start a service. Run `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" proto add demo t.proto`, `proto list`, then read a captured pair with `stream get`, `traffic request --form named` or `checkpoint forward --form named` (see [streamed pair](streamed-pair.md)).

## Driving it with shell and curl

**Files.** Write `t.proto` with `package demo;`, `import "google/protobuf/timestamp.proto";`, `message Req { int32 size = 2; string who = 1; google.protobuf.Timestamp at = 3; }`, `message Rep { bytes payload = 1; }` and `service Demo { rpc Say(Req) returns (Rep); }`. `proto add demo t.proto` prints `protobuf schema demo added (1 method)` on stderr; `--json` prints `name`, `source` `proto`, `method_count` 1, `added_at`, `services` (with `Say` at `/demo.Demo/Say`, `input` `demo.Req`, `output` `demo.Rep`, `client_streaming` and `server_streaming` false) and `messages`. Adding the same name again replaces it. `proto list` prints a `NAME  SOURCE  METHODS  ADDED AT` table; `proto get demo` prints the services and methods. A file with `message X { int32 a = ; }` is refused `invalid_proto_schema: invalid .proto files: bad.proto:1:42: syntax error: ...`, an import of a file that is not supplied names it (`could not resolve path "nothere.proto"`), and a second schema defining `/demo.Demo/Say` is `proto_schema_clash: schema "demo" already defines /demo.Demo/Say`. `proto get nope` and `proto remove` of a missing name are `not_found: no protobuf schema is named nope`; `proto remove demo` prints `protobuf schema demo removed`. A missing file fails in the CLI (`stat t: no such file or directory`), and `proto add NAME` with no files, or with both files and `--descriptor-set`, fails with `give either .proto files or directories, or --descriptor-set`.

**Descriptor set.** Compile `t.proto` into a `FileDescriptorSet` that includes its imports (for example with `protocompile` and `protodesc.ToFileDescriptorProto` in a throwaway Go program, or `protoc -o t.pb --include_imports`). `proto add dset --descriptor-set t.pb` after removing `demo` gives `source` `descriptor-set` and the same method; while `demo` still exists it is a `proto_schema_clash`.

**Reflection.** Serve the interop test service with `google.golang.org/grpc/reflection` registered (a ten-line Go program in a scratch module with `testgrpc.RegisterTestServiceServer(s, interop.NewTestServer())` and `reflection.Register(s)` on `127.0.0.1:0`; the stock `interop/server` does not register reflection). Send one `UnaryCall` through `proxy_listener` as in [streamed pair](streamed-pair.md), then `proto fetch "http://127.0.0.1:$ORIGIN_PORT" --json`: `name` `127.0.0.1` (the origin's host), `source` `reflection`, `origin` the URL, `method_count` 20, with `grpc.testing.TestService` among `services`. Human output is `protobuf schema 127.0.0.1 added from http://127.0.0.1:PORT (20 methods)` on stderr. The reflection call is stored as a streamed pair: `traffic list -q 'path = "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"'` lists it with `request` and `response` framing `grpc`. The earlier `UnaryCall` pair now reads `response_size: 4` from `stream get`. A second `proto fetch` of the same origin says `replaced`, and `--name other` of the same origin is a `proto_schema_clash` naming every method. A gRPC server without reflection is `no_reflection_service`. A plain HTTP/1.1 server is `proto_fetch_failed: the reflection call: the origin answered 502 Bad Gateway`.

## Gotchas

- A schema lives in the open project; `project open` of another project does not carry it.
- `proto add` reads the files in the CLI and sends their contents, so it works with `--remote`; paths are relative to the CLI's working directory.
- `proto fetch` sends a request only when run, never on its own.
- Stop the reflection origin by its recorded PID in cleanup.
