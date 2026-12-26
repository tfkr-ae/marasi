package listener

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestProtocolMuxListener_CloseEndsInspections(t *testing.T) {
	t.Run("should close a connection whose client has sent nothing", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan struct{})
		mux := NewProtocolMuxListener(l, nil)
		mux.WrapConn = func(conn net.Conn) net.Conn { close(accepted); return conn }
		go func() { _, _ = mux.Accept() }()
		client, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		<-accepted
		if err := mux.Close(); err != nil {
			t.Fatal(err)
		}
		client.SetReadDeadline(time.Now().Add(2 * time.Second))
		var timeout net.Error
		if _, err := client.Read(make([]byte, 1)); err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
			t.Fatalf("\nwanted:\na closed connection\ngot:\n%v", err)
		}
	})
}

func TestWatchedConn_WatchAgain(t *testing.T) {
	t.Run("should watch again after a deadline ended the watch before", func(t *testing.T) {
		server, client := tcpPair(t)
		conn := NewWatchedConnection(server)
		conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
		conn.Watch(func() { t.Error("the watch reported a deadline as a close") })
		deadline := time.Now().Add(2 * time.Second)
		for running := true; running; {
			if time.Now().After(deadline) {
				t.Fatal("the first watch did not end")
			}
			time.Sleep(time.Millisecond)
			conn.mu.Lock()
			running = conn.done != nil
			conn.mu.Unlock()
		}
		conn.SetReadDeadline(time.Time{})
		closed := make(chan struct{})
		conn.Watch(func() { close(closed) })
		client.Close()
		waitClosed(t, closed)
	})
}

func TestWatchedConn_WatchDuringRead(t *testing.T) {
	t.Run("should leave the bytes to the Read in progress", func(t *testing.T) {
		server, client := tcpPair(t)
		conn := NewWatchedConnection(server)
		read := make(chan string, 1)
		go func() {
			buf := make([]byte, 16)
			n, _ := conn.Read(buf)
			read <- string(buf[:n])
		}()
		for reading := 0; reading == 0; time.Sleep(time.Millisecond) {
			conn.mu.Lock()
			reading = conn.reading
			conn.mu.Unlock()
		}
		conn.Watch(func() {})
		conn.mu.Lock()
		watching := conn.done != nil
		conn.mu.Unlock()
		if watching {
			t.Error("\nwanted:\nno watch during a Read\ngot:\na watch")
		}
		io.WriteString(client, "FIRST")
		select {
		case got := <-read:
			if got != "FIRST" {
				t.Fatalf("\nwanted:\nFIRST\ngot:\n%q", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the Read never returned")
		}
	})

	t.Run("should end the watch though deadlines are set meanwhile", func(t *testing.T) {
		server, client := tcpPair(t)
		conn := NewWatchedConnection(server)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					conn.SetReadDeadline(time.Time{})
				}
			}
		}()
		for range 200 {
			conn.Watch(func() {})
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn.Read(make([]byte, 1))
			}()
			io.WriteString(client, "x")
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("a Read never returned")
			}
		}
	})
}
