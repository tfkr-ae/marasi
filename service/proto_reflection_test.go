package service

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/internal/upstreamtest"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// reflectedEchoFile is the echo service, whose messages are in
// reflectedTypesFile.
const reflectedEchoFile = `
name: "echo.proto" package: "test" syntax: "proto3" dependency: "types.proto"
service { name: "Echo" method { name: "PingPong" input_type: ".test.Ping" output_type: ".test.Pong" client_streaming: true server_streaming: true } }
`

// reflectedTypesFile imports a well-known type, which the reflection origin
// does not serve.
const reflectedTypesFile = `
name: "types.proto" package: "test" syntax: "proto3" dependency: "google/protobuf/timestamp.proto"
message_type { name: "Ping" field { name: "name" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "name" } }
message_type { name: "Pong" field { name: "at" number: 1 label: LABEL_OPTIONAL type: TYPE_MESSAGE type_name: ".google.protobuf.Timestamp" json_name: "at" } }
`

// reflectionOrigin is a gRPC origin over h2c that serves server reflection
// under the given versions (v1, v1alpha) for the echo service, and answers
// any other path Unimplemented. It records the headers of each call.
type reflectionOrigin struct {
	URL     string
	mu      sync.Mutex
	headers []http.Header
}

func newReflectionOrigin(t *testing.T, versions ...string) *reflectionOrigin {
	t.Helper()
	files := map[string][]byte{}
	for _, text := range []string{reflectedEchoFile, reflectedTypesFile} {
		file := &descriptorpb.FileDescriptorProto{}
		if err := prototext.Unmarshal([]byte(text), file); err != nil {
			t.Fatal(err)
		}
		data, err := proto.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		files[file.GetName()] = data
	}
	served := map[string]bool{}
	for _, version := range versions {
		served["/grpc.reflection."+version+".ServerReflection/ServerReflectionInfo"] = true
	}
	o := &reflectionOrigin{}
	server := httptest.NewServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.headers = append(o.headers, r.Header.Clone())
		o.mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc")
		if !served[r.URL.Path] {
			w.Header().Set("Grpc-Status", "12")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			var prefix [5]byte
			if _, err := io.ReadFull(r.Body, prefix[:]); err != nil {
				break
			}
			payload := make([]byte, binary.BigEndian.Uint32(prefix[1:]))
			if _, err := io.ReadFull(r.Body, payload); err != nil {
				break
			}
			_, _ = w.Write(grpcFrame(reflectionAnswer(payload, files)))
			w.(http.Flusher).Flush()
		}
		w.Header().Set("Grpc-Status", "0")
	}), &http2.Server{}))
	t.Cleanup(server.Close)
	o.URL = server.URL
	return o
}

// reflectionAnswer is the ServerReflectionResponse to request.
func reflectionAnswer(request []byte, files map[string][]byte) []byte {
	var answer []byte
	for len(request) > 0 {
		number, kind, n := protowire.ConsumeTag(request)
		request = request[n:]
		if kind != protowire.BytesType {
			n = protowire.ConsumeFieldValue(number, kind, request)
			request = request[n:]
			continue
		}
		value, n := protowire.ConsumeBytes(request)
		request = request[n:]
		switch number {
		case 7: // list_services
			var list []byte
			for _, name := range []string{"test.Echo", "grpc.reflection.v1.ServerReflection"} {
				list = protowire.AppendTag(list, 1, protowire.BytesType)
				list = protowire.AppendBytes(list, protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), name))
			}
			answer = protowire.AppendTag(answer, 6, protowire.BytesType)
			answer = protowire.AppendBytes(answer, list)
		case 4: // file_containing_symbol
			if string(value) != "test.Echo" {
				return reflectionError(5, "symbol not found: "+string(value))
			}
			answer = fileDescriptorResponse(files["echo.proto"])
		case 3: // file_by_filename
			file, ok := files[string(value)]
			if !ok {
				return reflectionError(5, "file not found: "+string(value))
			}
			answer = fileDescriptorResponse(file)
		}
	}
	return answer
}

func fileDescriptorResponse(file []byte) []byte {
	response := protowire.AppendTag(nil, 1, protowire.BytesType)
	response = protowire.AppendBytes(response, file)
	return protowire.AppendBytes(protowire.AppendTag(nil, 4, protowire.BytesType), response)
}

func reflectionError(code uint64, message string) []byte {
	response := protowire.AppendTag(nil, 1, protowire.VarintType)
	response = protowire.AppendVarint(response, code)
	response = protowire.AppendTag(response, 2, protowire.BytesType)
	response = protowire.AppendString(response, message)
	return protowire.AppendBytes(protowire.AppendTag(nil, 7, protowire.BytesType), response)
}

// storedPaths waits until the traffic holds n pairs to host and returns
// their paths, oldest first.
func (f *streamCheckpointFixture) storedPaths(t *testing.T, host string, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, body := f.send(t, http.MethodGet, "/traffic", "")
		var page struct {
			Items []struct {
				Host     string         `json:"host"`
				Path     string         `json:"path"`
				Streamed *streamedState `json:"streamed"`
			} `json:"items"`
		}
		if status != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil {
			t.Fatalf("listing traffic\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		var paths []string
		for _, item := range page.Items {
			if item.Host == host && item.Streamed != nil {
				paths = append(paths, item.Path)
			}
		}
		if len(paths) >= n {
			return paths
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored streamed pairs to %s\nwanted:\n%d\ngot:\n%v", host, n, paths)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProtoSchemaFetch(t *testing.T) {
	t.Parallel()

	const wantServices = `"services":[{"name":"test.Echo","methods":[{"name":"PingPong","path":"/test.Echo/PingPong","input":"test.Ping","output":"test.Pong","client_streaming":true,"server_streaming":true}]}],"messages":["test.Ping","test.Pong"]`

	t.Run("should fetch a schema by reflection v1 under the origin's host, sending the headers, and store the call", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		origin := newReflectionOrigin(t, "v1")
		host, _ := url.Parse(origin.URL)

		events, reader := connectEventStream(t, f.control.URL)
		defer events.Body.Close()
		status, body := f.post(t, "/proto/schema/fetch", fmt.Sprintf(`{"origin":%q,"headers":["Authorization: Bearer token"]}`, origin.URL))
		if status != http.StatusOK || !strings.Contains(body, wantServices) || !strings.Contains(body, `"source":"reflection"`) ||
			!strings.Contains(body, fmt.Sprintf(`"origin":%q`, origin.URL)) || !strings.Contains(body, `"name":"127.0.0.1"`) || !strings.Contains(body, `"change":"added"`) {
			t.Fatalf("fetching the schema\nwanted:\n200, 127.0.0.1 from reflection with %s\ngot:\n%d %s", wantServices, status, body)
		}
		if got := readStreamFrame(t, reader); got.name != "proto.schema.changed" || got.data != `{"name":"127.0.0.1","change":"added"}` {
			t.Fatalf("the event\nwanted:\nproto.schema.changed added\ngot:\n%s %s", got.name, got.data)
		}
		origin.mu.Lock()
		headers := origin.headers
		origin.mu.Unlock()
		if len(headers) != 1 || headers[0].Get("Authorization") != "Bearer token" {
			t.Fatalf("the calls' headers\nwanted:\none call with Authorization: Bearer token\ngot:\n%v", headers)
		}
		paths := f.storedPaths(t, host.Host, 1)
		if len(paths) != 1 || paths[0] != "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo" {
			t.Fatalf("the stored pairs\nwanted:\n[/grpc.reflection.v1.ServerReflection/ServerReflectionInfo]\ngot:\n%v", paths)
		}
	})

	t.Run("should fall back to v1alpha, and replace a schema of the given name", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		origin := newReflectionOrigin(t, "v1alpha")
		host, _ := url.Parse(origin.URL)

		request := fmt.Sprintf(`{"origin":%q,"name":"echo"}`, origin.URL)
		if status, body := f.post(t, "/proto/schema/fetch", request); status != http.StatusOK || !strings.Contains(body, wantServices) || !strings.Contains(body, `"name":"echo"`) {
			t.Fatalf("fetching the schema\nwanted:\n200 echo with %s\ngot:\n%d %s", wantServices, status, body)
		}
		if status, body := f.post(t, "/proto/schema/fetch", request); status != http.StatusOK || !strings.Contains(body, `"change":"replaced"`) {
			t.Fatalf("fetching it again\nwanted:\n200 replaced\ngot:\n%d %s", status, body)
		}
		if status, body := f.post(t, "/proto/schema/fetch", fmt.Sprintf(`{"origin":%q,"name":"other"}`, origin.URL)); status != http.StatusConflict || !strings.Contains(body, `"error":"proto_schema_clash"`) {
			t.Fatalf("fetching it under another name\nwanted:\n409 proto_schema_clash\ngot:\n%d %s", status, body)
		}
		paths := f.storedPaths(t, host.Host, 6)
		want := []string{"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo", "/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo"}
		if paths[0] != want[0] || paths[1] != want[1] {
			t.Fatalf("the first stored pairs\nwanted:\n%v\ngot:\n%v", want, paths)
		}
	})

	t.Run("should refuse an origin with no reflection service", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		origin := newReflectionOrigin(t)
		status, body := f.post(t, "/proto/schema/fetch", fmt.Sprintf(`{"origin":%q}`, origin.URL))
		if status != http.StatusUnprocessableEntity || !strings.Contains(body, `"error":"no_reflection_service"`) {
			t.Fatalf("fetching the schema\nwanted:\n422 no_reflection_service\ngot:\n%d %s", status, body)
		}
		if status, body := f.send(t, http.MethodGet, "/proto/schema", ""); status != http.StatusOK || strings.TrimSpace(body) != `{"items":[]}` {
			t.Fatalf("the schemas\nwanted:\nnone\ngot:\n%d %s", status, body)
		}
	})

	t.Run("should refuse an origin out of scope without sending to it", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		origin := newReflectionOrigin(t, "v1")
		if status, body := f.post(t, "/scope/rules", `{"action":"exclude","host":"127\\.0\\.0\\.1"}`); status != http.StatusOK {
			t.Fatalf("adding the exclude\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		status, body := f.post(t, "/proto/schema/fetch", fmt.Sprintf(`{"origin":%q}`, origin.URL))
		if status != http.StatusForbidden || !strings.Contains(body, `"error":"out_of_scope"`) {
			t.Fatalf("fetching the schema\nwanted:\n403 out_of_scope\ngot:\n%d %s", status, body)
		}
		origin.mu.Lock()
		calls := len(origin.headers)
		origin.mu.Unlock()
		if calls != 0 {
			t.Fatalf("calls to the origin\nwanted:\n0\ngot:\n%d", calls)
		}
	})

	t.Run("should send the fetch through the project's selected upstream proxy", func(t *testing.T) {
		t.Parallel()
		service := newUpstreamProxyService(t)
		fake := socksService(t, service, func(fake *upstreamtest.Proxy) string { return fake.URL("socks5", "", "") })
		origin := newReflectionOrigin(t, "v1")
		_, port, _ := net.SplitHostPort(strings.TrimPrefix(origin.URL, "http://"))
		// Only the SOCKS5 proxy resolves internalOrigin, so a fetch that
		// reaches the origin went through it.
		host := net.JoinHostPort(internalOrigin, port)

		status, body := service.call(t, http.MethodPost, "/proto/schema/fetch", fmt.Sprintf(`{"origin":"http://%s"}`, host))
		if status != http.StatusOK || !strings.Contains(body, wantServices) {
			t.Fatalf("fetching the schema\nwanted:\n200 with %s\ngot:\n%d %s", wantServices, status, body)
		}
		tunnels := fake.Tunnels()
		if len(tunnels) != 1 || tunnels[0].Target != host {
			t.Fatalf("the upstream proxy's connections\nwanted:\none to %s\ngot:\n%v", host, fake.Targets())
		}
	})

	t.Run("should refuse a bad request", func(t *testing.T) {
		t.Parallel()
		f := newStreamCheckpointFixture(t)
		for _, bad := range []string{`{}`, `{"origin":"not a url"}`, `{"origin":"ftp://example.com"}`, `{"origin":"http://example.com","headers":["no colon"]}`} {
			if status, body := f.post(t, "/proto/schema/fetch", bad); status != http.StatusBadRequest || !strings.Contains(body, `"error":"invalid_proto_fetch"`) {
				t.Fatalf("fetching %s\nwanted:\n400 invalid_proto_fetch\ngot:\n%d %s", bad, status, body)
			}
		}
	})
}

func TestProtoSchemaFetch_MessageOverTheLimit(t *testing.T) {
	t.Parallel()
	for _, contentType := range []string{"application/grpc-x", "application/grpc-web-text"} {
		t.Run("should refuse a "+contentType+" message declared over the limit without reading it", func(t *testing.T) {
			t.Parallel()
			f := newStreamCheckpointFixture(t)
			origin := httptest.NewServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", contentType)
				_, _ = w.Write([]byte("\x00\xff\xff\xff\xff"))
			}), &http2.Server{}))
			t.Cleanup(origin.Close)
			status, body := f.post(t, "/proto/schema/fetch", fmt.Sprintf(`{"origin":%q}`, origin.URL))
			if status != http.StatusBadGateway || !strings.Contains(body, "4294967295 bytes, over the limit") {
				t.Fatalf("\nwanted:\n502, over the limit\ngot:\n%d %s", status, body)
			}
		})
	}
}
