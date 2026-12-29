package marasi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tfkr-ae/marasi/scope"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// A protobuf schema fetched by server reflection
// (docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md) is
// read by one bidirectional ServerReflectionInfo call that Marasi sends
// through its own listener, like a launch: it is captured as a streamed
// pair and leaves on the selected route. The reflection messages are
// written and read with protowire; v1 and v1alpha share their wire form.

var (
	// ErrNoReflectionService means the origin answered neither reflection
	// version, or answered as no gRPC server.
	ErrNoReflectionService = errors.New("the origin serves no gRPC reflection service")
	// ErrOriginOutOfScope means the origin is out of scope, so a fetch
	// from it would not be stored.
	ErrOriginOutOfScope = errors.New("the origin is out of scope")
)

// reflectionVersions are the reflection services tried, in order.
var reflectionVersions = []string{"grpc.reflection.v1", "grpc.reflection.v1alpha"}

// protoFetchTimeout bounds a whole reflection fetch.
const protoFetchTimeout = time.Minute

// errUnimplemented is a reflection call the origin answered Unimplemented.
var errUnimplemented = errors.New("unimplemented")

// grpcUnimplemented is the gRPC status Unimplemented.
const grpcUnimplemented = "12"

// FetchProtoSchema reads the definitions of every service the origin's
// reflection service lists, with the files they depend on, as a serialized
// FileDescriptorSet. header is sent with the call. It tries
// grpc.reflection.v1, then v1alpha when the origin answers Unimplemented.
// An origin out of scope is refused before anything is sent.
func (proxy *Proxy) FetchProtoSchema(ctx context.Context, origin *url.URL, header http.Header) ([]byte, error) {
	if proxy.outOfScope(origin) {
		return nil, ErrOriginOutOfScope
	}
	ctx, cancel := context.WithTimeout(ctx, protoFetchTimeout)
	defer cancel()
	for _, version := range reflectionVersions {
		set, err := proxy.reflect(ctx, origin, header, "/"+version+".ServerReflection/ServerReflectionInfo")
		if errors.Is(err, errUnimplemented) {
			continue
		}
		return set, err
	}
	return nil, ErrNoReflectionService
}

// outOfScope reports whether the scope puts a request to origin out of scope.
func (proxy *Proxy) outOfScope(origin *url.URL) bool {
	return proxy.Scope != nil && !proxy.Scope.Decide(scope.PartsOfURL(origin)).InScope
}

// reflect makes one ServerReflectionInfo call at path through the proxy
// listener and reads the origin's definitions from it.
func (proxy *Proxy) reflect(ctx context.Context, origin *url.URL, header http.Header, path string) ([]byte, error) {
	if proxy.Port == "" {
		return nil, ErrProxyListenerNotRunning
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(proxy.Addr, proxy.Port))
	if err != nil {
		return nil, fmt.Errorf("dialing the proxy listener: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		stop()
		var client *clientConnection
		if ctx.Err() == nil {
			client = proxy.clientConnection(conn.LocalAddr().String())
		}
		conn.Close()
		if client != nil {
			// The streamed pair is stored once the proxy's handler of the
			// connection returns.
			select {
			case <-client.served:
			case <-ctx.Done():
			}
		}
	}()

	credentials := "Basic " + base64.StdEncoding.EncodeToString([]byte("marasi:"+proxy.clientWorkToken))
	stream, err := proxy.connectRaw(ctx, conn, origin.Host, credentials, origin.Scheme, "", false)
	if err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{
		DisableCompression: true,
		Protocols:          protocols,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return stream, nil
		},
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return stream, nil
		},
	}
	cc, err := transport.NewClientConn(ctx, origin.Scheme, origin.Host)
	if err != nil {
		return nil, fmt.Errorf("starting HTTP/2: %w", err)
	}
	defer cc.Close()

	body, sender := io.Pipe()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin.Scheme+"://"+origin.Host+path, body)
	if err != nil {
		return nil, err
	}
	request.Header = header.Clone()
	if request.Header == nil {
		request.Header = http.Header{}
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("Te", "trailers")

	call := &reflectionCall{sender: sender, limit: proxy.streamMaxMessageSize()}
	// The origin may hold its response head until the first message, so
	// the first request goes out while the round trip waits.
	go func() { _ = call.send(listServicesRequest()) }()
	response, err := cc.RoundTrip(request)
	if err != nil {
		sender.CloseWithError(err)
		return nil, fmt.Errorf("making the reflection call: %w", err)
	}
	defer response.Body.Close()
	call.response = response
	if err := call.check(); err != nil {
		sender.CloseWithError(err)
		return nil, err
	}
	set, err := call.files()
	sender.Close()
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return proto.MarshalOptions{Deterministic: true}.Marshal(set)
}

// reflectionCall is the client end of a ServerReflectionInfo call.
type reflectionCall struct {
	sender   *io.PipeWriter
	response *http.Response
	// limit is the longest response message read, in bytes.
	limit int64
}

// send writes one request message.
func (c *reflectionCall) send(message []byte) error {
	frame := make([]byte, 5, 5+len(message))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(message)))
	_, err := c.sender.Write(append(frame, message...))
	return err
}

// check refuses a response head that is not a gRPC call going on.
func (c *reflectionCall) check() error {
	if c.response.StatusCode == http.StatusNotFound {
		return errUnimplemented
	}
	if c.response.StatusCode != http.StatusOK {
		return fmt.Errorf("the reflection call: the origin answered %s", c.response.Status)
	}
	if status := c.response.Header.Get("Grpc-Status"); status != "" {
		return grpcFailure(status, c.response.Header.Get("Grpc-Message"))
	}
	if !strings.HasPrefix(c.response.Header.Get("Content-Type"), "application/grpc") {
		return ErrNoReflectionService
	}
	return nil
}

// grpcFailure is the error of a call that ended with status.
func grpcFailure(status, message string) error {
	if status == grpcUnimplemented {
		return errUnimplemented
	}
	return fmt.Errorf("the reflection call ended with gRPC status %s: %s", status, message)
}

// receive reads one response message.
func (c *reflectionCall) receive() (reflectionResponse, error) {
	var prefix [5]byte
	if _, err := io.ReadFull(c.response.Body, prefix[:]); err != nil {
		if errors.Is(err, io.EOF) {
			if status := c.response.Trailer.Get("Grpc-Status"); status != "" && status != "0" {
				return reflectionResponse{}, grpcFailure(status, c.response.Trailer.Get("Grpc-Message"))
			}
			return reflectionResponse{}, errors.New("the reflection call ended before its answer")
		}
		return reflectionResponse{}, fmt.Errorf("reading the reflection call: %w", err)
	}
	if prefix[0] != 0 {
		return reflectionResponse{}, errors.New("the origin sent a compressed reflection message")
	}
	// The carry's own limit does not cover every type check accepts, and the
	// origin chooses the length: memory grows only with what arrives.
	length := int64(binary.BigEndian.Uint32(prefix[1:]))
	if length > c.limit {
		return reflectionResponse{}, fmt.Errorf("the origin declared a reflection message of %d bytes, over the limit of %d", length, c.limit)
	}
	var message bytes.Buffer
	if _, err := io.CopyN(&message, c.response.Body, length); err != nil {
		return reflectionResponse{}, fmt.Errorf("reading the reflection call: %w", err)
	}
	return parseReflectionResponse(message.Bytes())
}

// ask sends request and reads its answer.
func (c *reflectionCall) ask(request []byte) (reflectionResponse, error) {
	if err := c.send(request); err != nil {
		return reflectionResponse{}, fmt.Errorf("writing the reflection call: %w", err)
	}
	return c.receive()
}

// files lists the services, then reads the file of each, and the files it
// depends on until none is missing. The list request was already sent.
// Reflection's own services are left out: they are how the schema is read,
// not the origin's API, and every origin that serves reflection defines
// them. A well-known type's file the origin cannot give is left to the
// schema compiler.
func (c *reflectionCall) files() (*descriptorpb.FileDescriptorSet, error) {
	listed, err := c.receive()
	if err != nil {
		return nil, err
	}
	if listed.err != nil {
		return nil, listed.err
	}
	set := &descriptorpb.FileDescriptorSet{}
	known := map[string]bool{}
	var missing []string
	add := func(files [][]byte) error {
		for _, data := range files {
			file := &descriptorpb.FileDescriptorProto{}
			if err := proto.Unmarshal(data, file); err != nil {
				return fmt.Errorf("reading a file the origin sent as a descriptor: %w", err)
			}
			if known[file.GetName()] {
				continue
			}
			known[file.GetName()] = true
			set.File = append(set.File, file)
			missing = append(missing, file.GetDependency()...)
		}
		return nil
	}
	services := 0
	for _, service := range listed.services {
		if strings.HasPrefix(service, "grpc.reflection.") {
			continue
		}
		services++
		answer, err := c.ask(symbolRequest(service))
		if err != nil {
			return nil, err
		}
		if answer.err != nil {
			return nil, fmt.Errorf("reading service %s: %w", service, answer.err)
		}
		if err := add(answer.files); err != nil {
			return nil, err
		}
	}
	if services == 0 {
		return nil, errors.New("the origin's reflection service lists no services")
	}
	for len(missing) > 0 {
		name := missing[0]
		missing = missing[1:]
		if known[name] {
			continue
		}
		answer, err := c.ask(fileRequest(name))
		if err != nil {
			return nil, err
		}
		if answer.err != nil {
			if strings.HasPrefix(name, wellKnownPrefix) {
				known[name] = true
				continue
			}
			return nil, fmt.Errorf("reading file %s: %w", name, answer.err)
		}
		if err := add(answer.files); err != nil {
			return nil, err
		}
		known[name] = true
	}
	return set, nil
}

// wellKnownPrefix is the path of the well-known types' files.
const wellKnownPrefix = "google/protobuf/"

// Field numbers of grpc.reflection's ServerReflectionRequest and
// ServerReflectionResponse.
const (
	reflectionFileByFilename       protowire.Number = 3
	reflectionFileContainingSymbol protowire.Number = 4
	reflectionListServices         protowire.Number = 7

	reflectionFileDescriptorResponse protowire.Number = 4
	reflectionListServicesResponse   protowire.Number = 6
	reflectionErrorResponse          protowire.Number = 7
)

func reflectionRequest(number protowire.Number, value string) []byte {
	return protowire.AppendString(protowire.AppendTag(nil, number, protowire.BytesType), value)
}

func listServicesRequest() []byte { return reflectionRequest(reflectionListServices, "*") }

func symbolRequest(symbol string) []byte {
	return reflectionRequest(reflectionFileContainingSymbol, symbol)
}

func fileRequest(name string) []byte { return reflectionRequest(reflectionFileByFilename, name) }

// reflectionResponse is what a ServerReflectionResponse carries.
type reflectionResponse struct {
	services []string
	files    [][]byte
	err      error
}

// parseReflectionResponse reads a ServerReflectionResponse.
func parseReflectionResponse(message []byte) (reflectionResponse, error) {
	var response reflectionResponse
	malformed := errors.New("the origin sent a malformed reflection response")
	err := rangeFields(message, func(number protowire.Number, value []byte) error {
		switch number {
		case reflectionFileDescriptorResponse:
			return rangeFields(value, func(number protowire.Number, value []byte) error {
				if number == 1 {
					response.files = append(response.files, value)
				}
				return nil
			})
		case reflectionListServicesResponse:
			return rangeFields(value, func(number protowire.Number, service []byte) error {
				if number != 1 {
					return nil
				}
				return rangeFields(service, func(number protowire.Number, name []byte) error {
					if number == 1 {
						response.services = append(response.services, string(name))
					}
					return nil
				})
			})
		case reflectionErrorResponse:
			var code uint64
			var text string
			b := value
			for len(b) > 0 {
				number, kind, n := protowire.ConsumeTag(b)
				if n < 0 {
					return malformed
				}
				b = b[n:]
				switch {
				case number == 1 && kind == protowire.VarintType:
					code, n = protowire.ConsumeVarint(b)
				case number == 2 && kind == protowire.BytesType:
					var s []byte
					s, n = protowire.ConsumeBytes(b)
					text = string(s)
				default:
					n = protowire.ConsumeFieldValue(number, kind, b)
				}
				if n < 0 {
					return malformed
				}
				b = b[n:]
			}
			response.err = fmt.Errorf("the origin answered error %d: %s", code, text)
		}
		return nil
	})
	if err != nil {
		return reflectionResponse{}, malformed
	}
	return response, nil
}

// rangeFields calls fn with each length-delimited field of message, and
// skips the others.
func rangeFields(message []byte, fn func(protowire.Number, []byte) error) error {
	for len(message) > 0 {
		number, kind, n := protowire.ConsumeTag(message)
		if n < 0 {
			return protowire.ParseError(n)
		}
		message = message[n:]
		if kind != protowire.BytesType {
			n = protowire.ConsumeFieldValue(number, kind, message)
			if n < 0 {
				return protowire.ParseError(n)
			}
			message = message[n:]
			continue
		}
		value, n := protowire.ConsumeBytes(message)
		if n < 0 {
			return protowire.ParseError(n)
		}
		message = message[n:]
		if err := fn(number, value); err != nil {
			return err
		}
	}
	return nil
}
