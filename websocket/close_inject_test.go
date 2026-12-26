package websocket

import (
	"io"
	"testing"
	"time"
)

func TestInject_Close(t *testing.T) {
	t.Run("should record an injected close and end the relay when the peer stays silent", func(t *testing.T) {
		relay := startRelay(t)
		for deadline := time.Now().Add(5 * time.Second); !relay.connection.running.Load(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the relay did not start")
			}
		}
		payload, err := EncodeClosePayload(1000, "injected bye")
		if err != nil {
			t.Fatal(err)
		}
		go io.Copy(io.Discard, relay.upstream)
		go io.Copy(io.Discard, relay.client)
		if _, err := relay.connection.Inject(DirectionFromClient, OpClose, payload, InjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if code, reason := relay.connection.CloseDetails(); code != 1000 || reason != "injected bye" {
			t.Errorf("the close details\nwanted:\n1000 injected bye\ngot:\n%d %s", code, reason)
		}
		relay.assertReturnsCleanly(t)
	})
}

func TestRelay_StrayCompressedBit(t *testing.T) {
	for _, opcode := range []int{OpContinuation, 0x3} {
		t.Run("should forward RSV1 on a frame that starts no message unchanged", func(t *testing.T) {
			relay := startRelayWith(t, nil, withDeflate(contextTakeover))
			frame := Frame{Fin: true, Rsv1: true, Opcode: opcode, Payload: []byte{0xff, 0xff}}
			assertSameFrame(t, frame, relay.relayFromClient(t, frame))
		})
	}
}

func TestWatchedStream_WatchWhileReadWaits(t *testing.T) {
	t.Run("should not take the stream back from a Read that waits for the watch", func(t *testing.T) {
		stream, peer := watchedPipe(t)
		stream.Watch(func() {})
		read := make(chan struct{})
		go func() {
			defer close(read)
			stream.Read(make([]byte, 16))
		}()
		for stopping := false; !stopping; time.Sleep(time.Millisecond) {
			stream.mu.Lock()
			stopping = stream.stop
			stream.mu.Unlock()
		}
		stream.Watch(func() { t.Error("a watch during a Read reported a close") })
		peer.Write([]byte("bytes"))
		<-read
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			stream.mu.Lock()
			watching := stream.watching
			stream.mu.Unlock()
			if !watching {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("\nwanted:\nthe watch ended with the Read\ngot:\nit still runs")
			}
		}
	})
}
