package marasi

import (
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestWebSocketUpgradeHandler_AbandonsAMessageHeldAfterShutdown(t *testing.T) {
	t.Parallel()

	t.Run("should end the session when a message reaches Checkpoint after the connection shut down", func(t *testing.T) {
		proxy := newTestProxy(t, &domain.Extension{ID: uuid.New(), Name: "gate"})
		proxy.WebSocketRegistry = marasiws.NewRegistry()
		proxy.DBWriteChannel = make(chan any, 16)
		proxy.SetWebSocketIntercept(true)
		clientPeer, upstreamPeer := deflateHandoff(t, proxy)
		receiveSessionDBWrite(t, proxy.DBWriteChannel)

		// The message waits at the extension hook, just before Checkpoint,
		// until the connection has cancelled its held messages.
		gate := proxy.LoadedExtensions()[0]
		gate.Mu.Lock()
		if err := marasiws.WriteFrame(clientPeer, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte("late")}, true); err != nil {
			gate.Mu.Unlock()
			t.Fatalf("writing frame: %v", err)
		}
		_ = upstreamPeer.Close()
		_, _ = io.Copy(io.Discard, clientPeer)
		gate.Mu.Unlock()

		ended := make(chan struct{})
		go func() {
			proxy.webSocketSessions.Wait()
			close(ended)
		}()
		awaitValue(t, ended, "\nwanted:\nthe session to end\ngot:\na message held for a closed connection")
		if pending := proxy.GetPendingWebSocketInterceptions(); len(pending) != 0 {
			t.Fatalf("\nwanted:\nno held messages\ngot:\n%v", pending)
		}
	})
}
