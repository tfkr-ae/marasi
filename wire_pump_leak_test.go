package marasi

import (
	"bufio"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/internal/h1"
)

// wirePumps counts the goroutines that read a body's wire bytes. The tests
// that use it are not parallel, so no other test starts one meanwhile.
func wirePumps() int {
	buf := make([]byte, 1<<20)
	for {
		if n := runtime.Stack(buf, true); n < len(buf) {
			return strings.Count(string(buf[:n]), "created by github.com/tfkr-ae/marasi.startWirePump")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// expectWirePumps waits until want pumps are left.
func expectWirePumps(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	got := wirePumps()
	for ; got > want && time.Now().Before(deadline); got = wirePumps() {
		time.Sleep(10 * time.Millisecond)
	}
	if got > want {
		t.Fatalf("\nwanted:\n%d wire pumps\ngot:\n%d", want, got)
	}
}

// dropRequest drops a request once the pump had time to read what is left of
// its body.
func dropRequest(_ *Proxy, pair *Pair) error {
	time.Sleep(100 * time.Millisecond)
	pair.Drop()
	return nil
}

func TestWirePumpEndsWithItsPair(t *testing.T) {
	t.Run("should end the pump of a dropped request whose whole body arrived, and carry the next request", func(t *testing.T) {
		before := wirePumps()
		_, addr, _ := serveFramingProxy(t, func(proxy *Proxy) {
			withBodyThreshold(4)(proxy)
			proxy.AddRequestPairModifier(dropRequest)
		})
		conn, br := dialProxy(t, addr)
		const request = "POST http://dropped.test/ HTTP/1.1\r\nHost: dropped.test\r\nContent-Length: 10\r\n\r\n0123456789"
		// Both requests arrive at once, so the whole body is there to read.
		io.WriteString(conn, request+request)
		for range 2 {
			head, err := h1.ReadResponseHead(br)
			if err != nil || head.StatusCode != 200 {
				t.Fatalf("\nwanted:\n200\ngot:\n%v %v", head, err)
			}
			framing, _ := h1.ResponseFraming(head, "POST")
			if _, err := h1.ReadBody(br, framing); err != nil {
				t.Fatalf("reading the answer's body: %v", err)
			}
		}
		conn.Close()
		expectWirePumps(t, before)
	})

	t.Run("should end the pump and the connection of a dropped request with malformed trailers", func(t *testing.T) {
		before := wirePumps()
		_, addr, _ := serveFramingProxy(t, func(proxy *Proxy) {
			withBodyThreshold(4)(proxy)
			proxy.AddRequestPairModifier(dropRequest)
		})
		conn, br := dialProxy(t, addr)
		io.WriteString(conn, "POST http://dropped.test/ HTTP/1.1\r\nHost: dropped.test\r\nTransfer-Encoding: chunked\r\n\r\n"+
			"a\r\n0123456789\r\n0\r\nBadTrailer\r\nGET http://smuggled.test/ HTTP/1.1\r\nHost: smuggled.test\r\n\r\n")
		// A reset can follow the answer, since the smuggled bytes were not read.
		got, _ := io.ReadAll(br)
		if n := strings.Count(string(got), "HTTP/1.1 "); n != 1 {
			t.Fatalf("\nwanted:\none answer, then the end\ngot:\n%q", got)
		}
		expectWirePumps(t, before)
	})

	t.Run("should end the pump of a translated response the client does not get", func(t *testing.T) {
		before := wirePumps()
		// More than the passing window and every buffer on the way.
		const size = 4 * h2OriginStreamWindow
		h1Origin := newScriptedTLSOrigin(t, func(conn net.Conn) {
			bw := bufio.NewWriter(conn)
			io.WriteString(bw, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\n\r\n"+chunk(strings.Repeat("a", size)))
			bw.Flush()
		})
		origin := newH2TestOrigin(t)
		addr, _, ca := serveH1EngineMITMProxy(t, withBodyThreshold(8))
		proxy := proxyOf(t, addr)
		proxy.AddRequestPairModifier(redirectPaths("/elsewhere", h1Origin.addr))
		proxy.AddResponsePairModifier(func(_ *Proxy, pair *Pair) error {
			// Let the window fill, so the pump waits to hand its bytes on.
			time.Sleep(300 * time.Millisecond)
			pair.Drop()
			return nil
		})
		client, _ := dialH2(t, addr, origin.addr, "127.0.0.1", ca, "h2", "http/1.1")
		origin.accept(t)
		client.headers(1, true, ":method", "GET", ":scheme", "https", ":authority", "example.test", ":path", "/elsewhere")
		client.stream(t, 1)
		expectWirePumps(t, before)
	})
}

func TestH2Conn_WaitForAHeldStream(t *testing.T) {
	newStreams := func() (h *h2Conn, held, behind *h2Stream) {
		stream := func() *h2Stream {
			return &h2Stream{ctx: t.Context(), turn: make(chan struct{}), holding: make(chan struct{})}
		}
		return &h2Conn{}, stream(), stream()
	}

	t.Run("should sleep until the hold is old enough", func(t *testing.T) {
		h, held, behind := newStreams()
		h.held(held, true)
		started := time.Now()
		var sent bool
		// A wait that spins allocates a timer each time round.
		const mostAllocations = 1000
		allocations := testing.AllocsPerRun(1, func() {
			held.heldSince = time.Now()
			sent = h.waitFor(behind, held, time.Now())
		})
		if sent || time.Since(started) < h2OrderWait {
			t.Fatalf("\nwanted:\nthe wait to run out after %s\ngot:\nsent %t after %s", h2OrderWait, sent, time.Since(started))
		}
		if allocations > mostAllocations {
			t.Fatalf("\nwanted:\nat most %d allocations\ngot:\n%.0f", mostAllocations, allocations)
		}
	})

	t.Run("should return to the deadline when the hold ends", func(t *testing.T) {
		h, held, behind := newStreams()
		h.held(held, true)
		waited := make(chan time.Duration, 1)
		started := time.Now()
		go func() {
			h.waitFor(behind, held, started)
			waited <- time.Since(started)
		}()
		time.Sleep(h2OrderWait / 10)
		h.held(held, false)
		if got := <-waited; got >= h2OrderWait {
			t.Fatalf("\nwanted:\nthe wait to end with the hold\ngot:\n%s", got)
		}
	})
}
