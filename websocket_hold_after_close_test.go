package marasi

import (
	"io"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/extensions"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func TestWebSocketUpgradeHandler_AbandonsAMessageHeldAfterShutdown(t *testing.T) {
	t.Parallel()

	t.Run("should end the session when a message reaches Checkpoint after the connection shut down", func(t *testing.T) {
		proxy := newTestProxy(t, newTestPackagedExtension(t, uuid.New(), "gate", `return {
			ws_message = function(message) print("gate") end,
		}`))
		proxy.WebSocketRegistry = marasiws.NewRegistry()
		proxy.DBWriteChannel = make(chan any, 16)
		proxy.SetWebSocketIntercept(true)
		clientPeer, upstreamPeer := deflateHandoff(t, proxy)
		receiveSessionDBWrite(t, proxy.DBWriteChannel)

		// The message waits at the extension hook, just before Checkpoint,
		// until the connection has cancelled its held messages.
		gate := proxy.LoadedExtensions()[0]
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		gate.OnLog = func(extensions.ExtensionLog) error {
			once.Do(func() { close(entered) })
			<-release
			return nil
		}
		if err := marasiws.WriteFrame(clientPeer, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte("late")}, true); err != nil {
			close(release)
			t.Fatalf("writing frame: %v", err)
		}
		awaitValue(t, entered, "wanted the extension ws_message hook to pause before Checkpoint")
		_ = upstreamPeer.Close()
		_, _ = io.Copy(io.Discard, clientPeer)
		close(release)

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
