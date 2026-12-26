package websocket

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

// watchedPipe returns a watched stream and the peer end that writes to it.
func watchedPipe(t *testing.T) (*WatchedStream, net.Conn) {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() {
		local.Close()
		peer.Close()
	})
	return NewWatchedStream(local), peer
}

// readSignaller signals reads each time a Read starts.
type readSignaller struct {
	io.ReadWriteCloser
	reads chan<- struct{}
}

func (r readSignaller) Read(p []byte) (int, error) {
	r.reads <- struct{}{}
	return r.ReadWriteCloser.Read(p)
}

func encodeFrame(t *testing.T, frame Frame) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := WriteFrame(&buffer, frame, false); err != nil {
		t.Fatalf("encoding frame: %v", err)
	}
	return buffer.Bytes()
}

// assertNotReported fails if reported is signalled within a short wait.
func assertNotReported(t *testing.T, reported <-chan struct{}) {
	t.Helper()
	select {
	case <-reported:
		t.Fatal("the watch reported a peer that closed after its close frame as gone")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWatchedStream(t *testing.T) {
	t.Run("should report a peer that closes without a close frame", func(t *testing.T) {
		stream, peer := watchedPipe(t)
		reported := make(chan struct{}, 1)
		stream.Watch(func() { reported <- struct{}{} })

		if _, err := peer.Write(encodeFrame(t, Frame{Fin: true, Opcode: OpText, Payload: []byte("next")})); err != nil {
			t.Fatalf("writing: %v", err)
		}
		peer.Close()

		select {
		case <-reported:
		case <-time.After(5 * time.Second):
			t.Fatal("the watch did not report the peer leaving")
		}
	})

	t.Run("should not report a peer that closes after a close frame", func(t *testing.T) {
		stream, peer := watchedPipe(t)
		reported := make(chan struct{}, 1)
		stream.Watch(func() { reported <- struct{}{} })

		closeFrame := encodeFrame(t, Frame{Fin: true, Opcode: OpClose, Payload: []byte{0x03, 0xea}})
		if _, err := peer.Write(closeFrame); err != nil {
			t.Fatalf("writing: %v", err)
		}
		peer.Close()
		assertNotReported(t, reported)

		got, err := io.ReadAll(stream)
		if err != nil && err != io.EOF {
			t.Fatalf("reading: %v", err)
		}
		if !bytes.Equal(got, closeFrame) {
			t.Fatalf("wanted: %x\ngot: %x", closeFrame, got)
		}
	})

	t.Run("should not report a peer that closes after a Read took its close frame", func(t *testing.T) {
		stream, peer := watchedPipe(t)
		reads := make(chan struct{}, 2)
		stream.ReadWriteCloser = readSignaller{stream.ReadWriteCloser, reads}
		reported := make(chan struct{}, 1)
		stream.Watch(func() { reported <- struct{}{} })
		<-reads

		closeFrame := encodeFrame(t, Frame{Fin: true, Opcode: OpClose, Payload: []byte{0x03, 0xea}})
		if _, err := peer.Write(closeFrame); err != nil {
			t.Fatalf("writing: %v", err)
		}
		// The watch starts its next read once it has stored the close frame.
		<-reads
		got := make([]byte, len(closeFrame))
		if _, err := io.ReadFull(stream, got); err != nil {
			t.Fatalf("reading the close frame: %v", err)
		}
		peer.Close()
		assertNotReported(t, reported)
	})

	// abandoned starts a watch on a stream whose watch buffered sent, lets the
	// relay take n bytes, ends the peer, lets it take the rest of the first
	// frame, and reports whether a new watch says the peer left.
	abandoned := func(t *testing.T, sent []byte, n, frame int) bool {
		t.Helper()
		stream, peer := watchedPipe(t)
		stream.Watch(func() { t.Error("the first watch reported the peer") })
		if _, err := peer.Write(sent); err != nil {
			t.Fatalf("writing: %v", err)
		}
		// The write returns once the watch took it; let it start its next read.
		time.Sleep(20 * time.Millisecond)
		if _, err := io.ReadFull(stream, make([]byte, n)); err != nil {
			t.Fatalf("reading the header: %v", err)
		}
		peer.Close()
		stream.mu.Lock()
		for stream.watching {
			stream.changed.Wait()
		}
		stream.mu.Unlock()
		if _, err := io.ReadFull(stream, make([]byte, frame-n)); err != nil {
			t.Fatalf("reading the payload: %v", err)
		}
		left := make(chan struct{}, 1)
		stream.Watch(func() { left <- struct{}{} })
		return len(left) == 1
	}

	t.Run("should not report a peer whose close frame waits behind a frame half read when it closed", func(t *testing.T) {
		data := encodeFrame(t, Frame{Fin: true, Opcode: OpText, Payload: []byte("aaaaa")})
		closeFrame := encodeFrame(t, Frame{Fin: true, Opcode: OpClose, Payload: []byte{0x03, 0xe8}})
		if abandoned(t, append(data[:len(data):len(data)], closeFrame...), 2, len(data)) {
			t.Fatal("\nwanted:\nthe peer closing\ngot:\nthe peer reported as gone")
		}
	})

	t.Run("should report a peer that left while a frame that reads as a close frame was half read", func(t *testing.T) {
		// 0x88 0x00 inside the payload is a close frame's header.
		data := encodeFrame(t, Frame{Fin: true, Opcode: OpBinary, Payload: []byte{0x88, 0x00, 0x88, 0x00}})
		if !abandoned(t, data, 2, len(data)) {
			t.Fatal("\nwanted:\nthe peer reported as gone\ngot:\nnothing")
		}
	})
}
