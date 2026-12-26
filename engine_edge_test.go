package marasi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	"golang.org/x/net/http2"
)

func TestHostKeys_IPv6(t *testing.T) {
	t.Run("should bracket an IPv6 host once, with or without its default port", func(t *testing.T) {
		for _, host := range []string{"[::1]", "[::1]:80"} {
			req := &http.Request{Host: host, URL: &url.URL{Scheme: "http", Host: host, Path: "/page"}}
			if got, want := requestURLKey(req), "http://[::1]:80/page"; got != want {
				t.Errorf("requestURLKey %s\nwanted:\n%s\ngot:\n%s", host, want, got)
			}
			if got, want := getHostPort(req), "[::1]:80"; got != want {
				t.Errorf("getHostPort %s\nwanted:\n%s\ngot:\n%s", host, want, got)
			}
		}
	})
}

func TestPairReads_StorageFailure(t *testing.T) {
	t.Run("should tell a missing pair from a storage failure", func(t *testing.T) {
		repository := emptyProject(t)
		proxy := &Proxy{TrafficRepo: repository, StreamRepo: repository}
		if _, err := proxy.JoinedRequest(uuid.New()); !errors.Is(err, domain.ErrPairNotFound) {
			t.Errorf("a missing pair\nwanted:\n%v\ngot:\n%v", domain.ErrPairNotFound, err)
		}
		repository.Close()
		if _, err := proxy.JoinedRequest(uuid.New()); err == nil || errors.Is(err, domain.ErrPairNotFound) {
			t.Errorf("a closed project\nwanted:\nanother error\ngot:\n%v", err)
		}
	})
}

func TestProxyClose_SilentTunnel(t *testing.T) {
	t.Run("should not wait on a client that opened a tunnel and sent nothing", func(t *testing.T) {
		addr, _, _ := serveH1EngineMITMProxy(t)
		conn, br := dialProxy(t, addr)
		openTunnel(t, conn, br, "example.test:443")
		started := time.Now()
		if err := proxyOf(t, addr).Close(); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took > 5*time.Second {
			t.Fatalf("\nwanted:\na prompt close\ngot:\n%s", took)
		}
	})
}

func TestProxyClose_StopsTheDatabaseWriter(t *testing.T) {
	t.Run("should end the writer, and drop later writes without blocking", func(t *testing.T) {
		addr, _, _ := serveH1EngineMITMProxy(t)
		proxy := proxyOf(t, addr)
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-proxy.dbWriterDone:
		default:
			t.Error("\nwanted:\nthe writer ended\ngot:\nit runs")
		}
		written := make(chan struct{})
		go func() {
			defer close(written)
			for range 2 * cap(proxy.DBWriteChannel) {
				_ = proxy.WriteLog("INFO", "late")
			}
			proxy.flushDBWrites()
		}()
		select {
		case <-written:
		case <-time.After(5 * time.Second):
			t.Fatal("a write after Close blocked")
		}
	})
}

func TestH1Engine_PassesALargeBodyWithoutAPipeline(t *testing.T) {
	t.Run("should forward the whole response", func(t *testing.T) {
		body := strings.Repeat("x", 4096)
		origin := newRawOrigin(t, fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
		repository := emptyProject(t)
		proxy, err := New(WithConfigDir(t.TempDir()), WithDefaultRepositories(repository))
		if err != nil {
			t.Fatal(err)
		}
		withBodyThreshold(512)(proxy)
		l, err := proxy.GetListener("127.0.0.1", "0")
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- proxy.Serve(l) }()
		t.Cleanup(func() { proxy.Close(); <-served })

		conn, br := dialProxy(t, net.JoinHostPort(proxy.Addr, proxy.Port))
		io.WriteString(conn, "GET http://"+origin.addr+"/ HTTP/1.1\r\nHost: "+origin.addr+"\r\n\r\n")
		readExactly(t, br, origin.response)
	})
}

func TestH1Engine_StreamsATransferEncodingWithEmptyElements(t *testing.T) {
	t.Run("should frame the body as the head says", func(t *testing.T) {
		origin := newH1ScriptedOrigin(t)
		_, addr, _ := serveFramingProxy(t, nil)
		client, br := dialProxy(t, addr)
		io.WriteString(client, "GET http://"+origin.addr+"/events HTTP/1.1\r\nHost: "+origin.addr+"\r\n\r\n")
		upstream := origin.accept(t)
		const head = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked, \r\n\r\n"
		io.WriteString(upstream, head+chunk("data: one\n\n")+"0\r\n\r\n")
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if line == "\r\n" {
				break
			}
		}
		readWithin(t, client, br, "the client", chunk("data: one\n\n")+"0\r\n\r\n")
	})
}

func TestH2SentStreams(t *testing.T) {
	t.Run("should stay bounded and still name the last client stream of a GOAWAY", func(t *testing.T) {
		var sent h2SentStreams
		const open = uint32(5) // stays open throughout
		for i := range uint32(10 * h2ClosedKept) {
			id := 2*i + 1
			sent.add(id, id+100)
			sent.prune(func(id uint32) bool { return id == open })
		}
		last := uint32(2*(10*h2ClosedKept-1) + 1)
		if len(sent.ids) > 2*h2ClosedKept+1 {
			t.Errorf("\nwanted:\nat most %d streams\ngot:\n%d", 2*h2ClosedKept+1, len(sent.ids))
		}
		for origin, want := range map[uint32]uint32{last + 100: last, last + 98: last - 2, open + 100: open} {
			if got := sent.lastClient(origin); got != want {
				t.Errorf("the last client stream of origin stream %d\nwanted:\n%d\ngot:\n%d", origin, want, got)
			}
		}
	})
}

func TestH2RequestEdit_Scheme(t *testing.T) {
	t.Run("should send an edit with an absolute target to the scheme it names", func(t *testing.T) {
		wire := &h2Request{fields: h2Fields{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "https"}, {Name: ":authority", Value: "a.test"}, {Name: ":path", Value: "/"}}}
		original := wire.request()
		edit := h2RequestEdit(original, wire)
		for target, want := range map[string]string{"http://b.test/x": "http://b.test/x", "/x": "https://a.test/x"} {
			if err := edit.rebuild([]byte("GET " + target + " HTTP/2\r\n:scheme: https\r\n:authority: a.test\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			pair := &Pair{}
			edit.apply(pair)
			if got := pair.Request.URL.String(); got != want {
				t.Errorf("%s\nwanted:\n%s\ngot:\n%s", target, want, got)
			}
			scheme, _ := pair.requestWire.h2.fields.get(":scheme")
			if !strings.HasPrefix(want, scheme+"://") {
				t.Errorf("%s :scheme\nwanted:\nthat of %s\ngot:\n%s", target, want, scheme)
			}
		}
	})
}

func TestH2Origin_EndRacesStall(t *testing.T) {
	t.Run("should not pass a body whose last DATA frame arrived as the stall wait fired", func(t *testing.T) {
		wait := bodyStallWait
		bodyStallWait = time.Millisecond
		t.Cleanup(func() { bodyStallWait = wait })
		for i := range 300 {
			o := newBareH2Origin()
			s := openBareStream(o)
			s.passMu.Lock()
			s.final = true
			s.response = &h2Response{fields: h2Fields{{Name: ":status", Value: "200"}}}
			s.passMu.Unlock()
			s.receive([]byte("part"), 4, false, 1<<20, func(uint32) {})
			time.Sleep(time.Millisecond)
			passed, _ := s.receive([]byte("ial"), 3, true, 1<<20, func(uint32) {})
			if passed {
				continue // the stall came first
			}
			time.Sleep(time.Millisecond)
			if s.passing() != nil {
				t.Fatalf("round %d\nwanted:\nthe body kept whole\ngot:\nit passed after its end", i)
			}
			if !s.response.endsOnData {
				t.Fatalf("round %d\nwanted:\nendsOnData set with the last frame\ngot:\nunset", i)
			}
		}
	})
}

func TestOpenLaunchConnection_OpenedComesFirst(t *testing.T) {
	t.Run("should report a connection its origin closed at once opened, then closed", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) { conn.Close() })
		events := make(chan string, 2)
		h := startLaunchHarness(t,
			WithLaunchConnectionOpenedHandler(func(domain.LaunchConnection) {
				time.Sleep(50 * time.Millisecond) // the close arrives meanwhile
				events <- "opened"
			}),
			WithLaunchConnectionClosedHandler(func(domain.LaunchConnection) { events <- "closed" }),
		)
		if _, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{Target: domain.LaunchTarget{Host: origin.host, Port: origin.port}}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"opened", "closed"} {
			select {
			case got := <-events:
				if got != want {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no %s event", want)
			}
		}
	})
}

func TestExchangeRawLaunch_SettlesOnAPartialHead(t *testing.T) {
	for _, reply := range []string{"HTTP/1.1 200", "HTTP/1.1 200 OK\r\nPartial: he"} {
		t.Run("should settle when a buffered line has no end", func(t *testing.T) {
			t.Parallel()
			near, far := net.Pipe()
			defer near.Close()
			defer far.Close()
			go io.WriteString(far, reply)
			done := make(chan rawExchangeResult, 1)
			go func() {
				result, _ := exchangeRawLaunch(context.Background(), near, bufio.NewReader(near), bufio.NewWriter(near), nil, "GET", nil, 50*time.Millisecond)
				done <- result
			}()
			select {
			case result := <-done:
				if !result.hasResponse {
					t.Fatalf("\nwanted:\nthe partial reply\ngot:\n%+v", result)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the launch never settled")
			}
		})
	}
}

func TestUpstreamProxy_FailsClosed(t *testing.T) {
	t.Run("should not check an empty name by dialling the target directly", func(t *testing.T) {
		proxy, err := New(WithConfigDir(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		if result, err := proxy.CheckUpstreamProxy(context.Background(), "", "http://127.0.0.1:1"); !errors.Is(err, ErrUpstreamProxyNotFound) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%+v, error %v", ErrUpstreamProxyNotFound, result, err)
		}
	})

	t.Run("should refuse a stored selection of JSON null", func(t *testing.T) {
		repository := emptyProject(t)
		if _, err := repository.SetMarasiSetting(UpstreamProxySelectionKey, []byte("null")); err != nil {
			t.Fatal(err)
		}
		if name, err := LoadUpstreamProxySelection(repository); name != "null" || !errors.Is(err, ErrInvalidUpstreamProxy) {
			t.Fatalf("\nwanted:\nnull, %v\ngot:\n%q, %v", ErrInvalidUpstreamProxy, name, err)
		}
	})
}

// endedSource is a streamed direction that ended with no bytes.
type endedSource struct{}

func (endedSource) peek() ([]byte, error)   { return nil, io.EOF }
func (endedSource) discard(int)             {}
func (endedSource) trailers() h2Fields      { return nil }
func (endedSource) reset(http2.ErrCode)     {}
func (endedSource) cutOff() <-chan struct{} { return nil }

// endSink is a receiver whose end returns err.
type endSink struct{ err error }

func (endSink) forward([]byte) error     { return nil }
func (s endSink) end(h2Fields) error     { return s.err }
func (endSink) reset(code http2.ErrCode) {}

func TestStreamedPair_UndeliveredEnd(t *testing.T) {
	for _, test := range []struct {
		err          error
		ending, code string
	}{
		{nil, streamComplete, ""},
		{&streamResetError{code: http2.ErrCodeRefusedStream}, streamReset, "REFUSED_STREAM"},
		{net.ErrClosed, streamCancelled, ""},
	} {
		t.Run(fmt.Sprintf("should record %s when the end returns %v", test.ending, test.err), func(t *testing.T) {
			proxy := &Proxy{}
			sp := proxy.streamed(&Pair{ID: uuid.New()})
			d := sp.direction(domain.StreamDirectionResponse, stream.FramingSSE)
			sp.start(domain.StreamDirectionResponse, d, streamedHead{}, endedSource{}, endSink{test.err}, nil)
			if d.ending != test.ending || d.resetCode != test.code {
				t.Fatalf("\nwanted:\n%q %q\ngot:\n%q %q", test.ending, test.code, d.ending, d.resetCode)
			}
		})
	}
}
