package upstreamtest_test

import (
	"bytes"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi/internal/upstreamtest"
)

// recordCheckingConn is a tunnel's target that notes, on every write it is
// given, whether the tunnel had already recorded those bytes.
type recordCheckingConn struct {
	net.Conn
	tunnel *upstreamtest.Tunnel

	mu         sync.Mutex
	unrecorded [][]byte
}

func (conn *recordCheckingConn) Write(p []byte) (int, error) {
	if !bytes.HasSuffix(conn.tunnel.Sent(), p) {
		conn.mu.Lock()
		conn.unrecorded = append(conn.unrecorded, append([]byte(nil), p...))
		conn.mu.Unlock()
	}
	return conn.Conn.Write(p)
}

func TestSplice(t *testing.T) {
	t.Parallel()

	// A test reads Sent once the origin has answered. The origin can answer
	// only bytes it was given, so they must be recorded before they are
	// forwarded, or the test can read the record before it holds them.
	t.Run("should record the bytes a tunnel sends before the target is given them", func(t *testing.T) {
		tunnel := &upstreamtest.Tunnel{}
		client, clientPeer := net.Pipe()
		targetSide, origin := net.Pipe()
		target := &recordCheckingConn{Conn: targetSide, tunnel: tunnel}
		spliced := make(chan struct{})
		go func() {
			upstreamtest.Splice(client, client, target, tunnel)
			close(spliced)
		}()

		const request = "GET /next HTTP/1.1\r\nHost: origin\r\n\r\n"
		received := make(chan []byte, 1)
		go func() {
			body, _ := io.ReadAll(origin)
			received <- body
		}()
		if _, err := io.WriteString(clientPeer, request); err != nil {
			t.Fatalf("writing the request: %v", err)
		}
		clientPeer.Close()
		<-spliced
		origin.Close()

		if got := string(<-received); got != request {
			t.Fatalf("\nwanted:\nthe origin given %q\ngot:\n%q", request, got)
		}
		if got := string(tunnel.Sent()); got != request {
			t.Fatalf("\nwanted:\n%q recorded\ngot:\n%q", request, got)
		}
		if len(target.unrecorded) != 0 {
			t.Fatalf("\nwanted:\nevery write recorded before the target was given it\ngot:\nunrecorded at the time: %q", target.unrecorded)
		}
	})
}
