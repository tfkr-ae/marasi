package websocket

import (
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestRegistry_GetByRequestID(t *testing.T) {
	registry := NewRegistry()
	connection := &Connection{
		ID:        uuid.Must(uuid.NewV7()),
		RequestID: uuid.Must(uuid.NewV7()),
	}

	if err := registry.Add(connection); err != nil {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}

	got, exists := registry.GetByRequestID(connection.RequestID)
	if !exists {
		t.Fatalf("\nwanted connection exists:\n%v\ngot:\n%v", true, exists)
	}
	if got != connection {
		t.Fatalf("\nwanted connection:\n%p\ngot:\n%p", connection, got)
	}

	registry.Remove(connection.ID)
	got, exists = registry.GetByRequestID(connection.RequestID)
	if exists {
		t.Fatalf("\nwanted connection exists after removal:\n%v\ngot:\n%v", false, exists)
	}
	if got != nil {
		t.Fatalf("\nwanted connection:\n%v\ngot:\n%p", nil, got)
	}
}

func TestRegistry_AddNilConnection(t *testing.T) {
	registry := NewRegistry()

	err := registry.Add(nil)
	if err == nil {
		t.Fatalf("\nwanted error containing:\n%q\ngot:\n%v", "websocket connection is nil", err)
	}
	if !strings.Contains(err.Error(), "websocket connection is nil") {
		t.Fatalf("\nwanted error containing:\n%q\ngot:\n%q", "websocket connection is nil", err)
	}
	if got := len(registry.connections); got != 0 {
		t.Fatalf("\nwanted connection count:\n%d\ngot:\n%d", 0, got)
	}
}

func TestRegistry_AddDuplicateConnection(t *testing.T) {
	registry := NewRegistry()
	id := uuid.Must(uuid.NewV7())
	first := &Connection{ID: id}
	second := &Connection{ID: id}

	if err := registry.Add(first); err != nil {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}
	err := registry.Add(second)
	if err == nil {
		t.Fatalf("\nwanted error containing:\n%q\ngot:\n%v", "websocket connection already registered", err)
	}
	if !strings.Contains(err.Error(), "websocket connection already registered") {
		t.Fatalf("\nwanted error containing:\n%q\ngot:\n%q", "websocket connection already registered", err)
	}

	got, exists := registry.Get(id)
	if !exists {
		t.Fatalf("\nwanted connection exists:\n%v\ngot:\n%v", true, exists)
	}
	if got != first {
		t.Fatalf("\nwanted connection:\n%p\ngot:\n%p", first, got)
	}
}

func TestRegistry_AddDuplicateRequest(t *testing.T) {
	registry := NewRegistry()
	requestID := uuid.Must(uuid.NewV7())
	first := &Connection{ID: uuid.Must(uuid.NewV7()), RequestID: requestID}
	second := &Connection{ID: uuid.Must(uuid.NewV7()), RequestID: requestID}

	if err := registry.Add(first); err != nil {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}
	err := registry.Add(second)
	if err == nil {
		t.Fatalf("\nwanted error containing:\n%q\ngot:\n%v", "websocket request already registered", err)
	}
	if !strings.Contains(err.Error(), "websocket request already registered") {
		t.Fatalf("\nwanted error containing:\n%q\ngot:\n%q", "websocket request already registered", err)
	}

	got, exists := registry.GetByRequestID(requestID)
	if !exists {
		t.Fatalf("\nwanted connection exists:\n%v\ngot:\n%v", true, exists)
	}
	if got != first {
		t.Fatalf("\nwanted connection:\n%p\ngot:\n%p", first, got)
	}
}

func TestRegistry_Remove(t *testing.T) {
	registry := NewRegistry()
	connection := &Connection{ID: uuid.Must(uuid.NewV7())}
	if err := registry.Add(connection); err != nil {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}

	registry.Remove(uuid.Must(uuid.NewV7()))
	got, exists := registry.Get(connection.ID)
	if !exists {
		t.Fatalf("\nwanted connection exists after removing missing ID:\n%v\ngot:\n%v", true, exists)
	}
	if got != connection {
		t.Fatalf("\nwanted connection:\n%p\ngot:\n%p", connection, got)
	}

	registry.Remove(connection.ID)
	got, exists = registry.Get(connection.ID)
	if exists {
		t.Fatalf("\nwanted connection exists after removal:\n%v\ngot:\n%v", false, exists)
	}
	if got != nil {
		t.Fatalf("\nwanted connection:\n%v\ngot:\n%p", nil, got)
	}
}

func TestRegistry_ConcurrentAccess(t *testing.T) {
	const connectionCount = 100

	registry := NewRegistry()
	connections := make([]*Connection, connectionCount)
	for i := range connections {
		connections[i] = &Connection{ID: uuid.Must(uuid.NewV7())}
	}

	errorsChannel := make(chan error, connectionCount)
	var waitGroup sync.WaitGroup
	for _, connection := range connections {
		waitGroup.Go(func() {
			if err := registry.Add(connection); err != nil {
				errorsChannel <- err
			}
		})
	}
	waitGroup.Wait()
	close(errorsChannel)
	for err := range errorsChannel {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}

	for _, connection := range connections {
		waitGroup.Go(func() {
			got, exists := registry.Get(connection.ID)
			if !exists {
				t.Errorf("\nwanted connection exists:\n%v\ngot:\n%v", true, exists)
				return
			}
			if got != connection {
				t.Errorf("\nwanted connection:\n%p\ngot:\n%p", connection, got)
			}
		})
	}
	waitGroup.Wait()

	for _, connection := range connections {
		waitGroup.Go(func() {
			registry.Remove(connection.ID)
		})
	}
	waitGroup.Wait()

	if got := len(registry.connections); got != 0 {
		t.Fatalf("\nwanted connection count:\n%d\ngot:\n%d", 0, got)
	}
}

func TestRegistry_CloseAll(t *testing.T) {
	registry := NewRegistry()
	client := &testReadWriteCloser{}
	upstream := &testReadWriteCloser{}
	connection := NewConnection(
		uuid.Must(uuid.NewV7()),
		uuid.Must(uuid.NewV7()),
		client,
		client,
		upstream,
		nil,
	)

	if err := registry.Add(connection); err != nil {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}

	if err := registry.CloseAll(CloseGoingAway, "shutting down"); err != nil {
		t.Fatalf("CloseAll() returned unexpected error: %v", err)
	}

	if client.closeCount != 1 {
		t.Fatalf("wanted client close count:\n%d\ngot:\n%d", 1, client.closeCount)
	}
	if upstream.closeCount != 1 {
		t.Fatalf("wanted upstream close count:\n%d\ngot:\n%d", 1, upstream.closeCount)
	}
	if got := len(registry.connections); got != 0 {
		t.Fatalf("wanted connection count:\n%d\ngot:\n%d", 0, got)
	}
	if got := len(registry.requestConnections); got != 0 {
		t.Fatalf("wanted request connection count:\n%d\ngot:\n%d", 0, got)
	}

	frame, err := ReadFrame(bytes.NewReader(client.Bytes()))
	if err != nil {
		t.Fatalf("reading close frame: %v", err)
	}
	if frame.Opcode != OpClose {
		t.Fatalf("wanted opcode:\n%d\ngot:\n%d", OpClose, frame.Opcode)
	}
	code, reason, err := ParseClosePayload(frame.Payload)
	if err != nil {
		t.Fatalf("parsing close payload: %v", err)
	}
	if code != CloseGoingAway {
		t.Fatalf("wanted close code:\n%d\ngot:\n%d", CloseGoingAway, code)
	}
	if reason != "shutting down" {
		t.Fatalf("wanted close reason:\n%q\ngot:\n%q", "shutting down", reason)
	}
}

func TestRegistry_CloseAllAfterTeardown(t *testing.T) {
	t.Run("should not report a connection whose sockets were already closed as a close error", func(t *testing.T) {
		// The relay closes a connection's sockets when a peer leaves; a
		// CloseAll that sends its close frame a moment later writes on a
		// closed socket.
		closedSocket := func() net.Conn {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			peer, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { peer.Close() })
			conn.Close()
			return conn
		}
		registry := NewRegistry()
		client, upstream := closedSocket(), closedSocket()
		connection := NewConnection(uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), client, client, upstream, nil)
		if err := registry.Add(connection); err != nil {
			t.Fatalf("Add() returned unexpected error: %v", err)
		}

		if err := registry.CloseAll(CloseGoingAway, "shutting down"); err != nil {
			t.Fatalf("\nwanted:\nno error\ngot:\n%v", err)
		}
	})
}

func TestRegistry_Count(t *testing.T) {
	var nilRegistry *Registry
	if got := nilRegistry.Count(); got != 0 {
		t.Fatalf("\nwanted:\n0\ngot:\n%d", got)
	}

	registry := NewRegistry()
	if got := registry.Count(); got != 0 {
		t.Fatalf("\nwanted:\n0\ngot:\n%d", got)
	}

	first := &Connection{ID: uuid.Must(uuid.NewV7()), RequestID: uuid.Must(uuid.NewV7())}
	second := &Connection{ID: uuid.Must(uuid.NewV7()), RequestID: uuid.Must(uuid.NewV7())}
	if err := registry.Add(first); err != nil {
		t.Fatalf("Add(first): %v", err)
	}
	if err := registry.Add(second); err != nil {
		t.Fatalf("Add(second): %v", err)
	}
	if got := registry.Count(); got != 2 {
		t.Fatalf("\nwanted:\n2\ngot:\n%d", got)
	}

	registry.Remove(first.ID)
	if got := registry.Count(); got != 1 {
		t.Fatalf("\nwanted:\n1\ngot:\n%d", got)
	}

	registry.Remove(second.ID)
	if got := registry.Count(); got != 0 {
		t.Fatalf("\nwanted:\n0\ngot:\n%d", got)
	}
}
