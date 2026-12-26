package marasi

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
)

// awaitValue returns the next value from ch, and fails the test with missing
// when none comes within 5 seconds.
func awaitValue[T any](t *testing.T, ch <-chan T, missing string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal(missing)
		var none T
		return none
	}
}

// serveTestProxy serves proxy on a loopback listener until the test ends, and
// returns the listener's address.
func serveTestProxy(t *testing.T, proxy *Proxy) string {
	t.Helper()
	listener, err := proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		proxy.Close()
		t.Fatalf("creating proxy listener: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- proxy.Serve(listener) }()
	t.Cleanup(func() {
		proxy.Close()
		select {
		case <-served:
		case <-time.After(5 * time.Second):
			t.Error("proxy serve did not stop")
		}
	})
	return net.JoinHostPort(proxy.Addr, proxy.Port)
}

// newTestRepository returns an in-memory project, which the caller closes.
func newTestRepository(t *testing.T) *db.Repository {
	t.Helper()
	database, err := db.New(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("creating in-memory database: %v", err)
	}
	return db.NewProxyRepo(database)
}

// newSeededRepository is newTestRepository with the project's seeded extensions.
func newSeededRepository(t *testing.T) (*db.Repository, []*domain.Extension) {
	t.Helper()
	repository := newTestRepository(t)
	seeded, err := repository.GetExtensions()
	if err != nil {
		repository.Close()
		t.Fatalf("getting the seeded extensions: %v", err)
	}
	return repository, seeded
}

// listenLoopback listens on a free loopback port until the test ends.
func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the origin: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// serveConns runs serve on a goroutine for each connection l accepts, until l
// closes.
func serveConns(l net.Listener, serve func(conn net.Conn)) {
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
}

// readWireRequest reads one request, body included, and returns its bytes as
// they arrived.
func readWireRequest(br *bufio.Reader) (string, error) {
	head, err := h1.ReadRequestHead(br)
	if err != nil {
		return "", err
	}
	framing, err := h1.RequestFraming(head)
	if err != nil {
		return "", err
	}
	body, err := h1.ReadBody(br, framing)
	if err != nil {
		return "", err
	}
	var raw bytes.Buffer
	head.WriteTo(&raw)
	body.WriteTo(&raw)
	return raw.String(), nil
}
