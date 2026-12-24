package marasi

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// openUpgradeConnection opens a launch connection to an origin that answers
// its one request with response, then echoes WebSocket frames until the socket
// ends, and reports that end on the returned channel.
func openUpgradeConnection(t *testing.T, h *launchHarness, response string) (uuid.UUID, <-chan struct{}) {
	t.Helper()
	ended := make(chan struct{})
	origin := newScriptedRawOrigin(t, func(conn net.Conn, _ chan<- []byte) {
		defer close(ended)
		br := bufio.NewReader(conn)
		if _, err := h1.ReadRequestHead(br); err != nil {
			return
		}
		_, _ = io.WriteString(conn, response)
		for {
			frame, err := marasiws.ReadFrame(br)
			if err != nil {
				return
			}
			if err := marasiws.WriteFrame(conn, frame, false); err != nil || frame.Opcode == marasiws.OpClose {
				return
			}
		}
	})
	connection, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{
		Target: domain.LaunchTarget{Host: origin.host, Port: origin.port},
	})
	if err != nil {
		t.Fatalf("OpenLaunchConnection: %v", err)
	}
	return connection.ID, ended
}

func launchUpgrade(t *testing.T, h *launchHarness, connectionID uuid.UUID, protocol string) uuid.UUID {
	t.Helper()
	launch, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
		Raw:          []byte("GET /socket HTTP/1.1\r\nHost: ws.internal\r\nUpgrade: " + protocol + "\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"),
		LaunchpadID:  h.launchpadID,
		ConnectionID: &connectionID,
	})
	if err != nil {
		t.Fatalf("LaunchWithOptions: %v", err)
	}
	return launch
}

func waitUpgradeEnd(t *testing.T, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the origin's socket was not closed")
	}
}

func wantConnection(t *testing.T, h *launchHarness, id uuid.UUID, state domain.LaunchConnectionState, reason domain.LaunchConnectionCloseReason) {
	t.Helper()
	got, err := h.proxy.GetLaunchConnection(id)
	if err != nil || got.State != state || got.Reason != reason {
		t.Fatalf("launch connection\nwanted:\n%s %q\ngot:\n%s %q err=%v", state, reason, got.State, got.Reason, err)
	}
}

func TestProxy_LaunchConnection_WebSocket(t *testing.T) {
	t.Parallel()

	t.Run("should complete at the handshake and leave the WebSocket usable", func(t *testing.T) {
		t.Parallel()
		closed := make(chan domain.LaunchConnection, 1)
		opened := make(chan struct{}, 1)
		messages := make(chan domain.WebSocketMessage, 8)
		h := startLaunchHarness(t,
			WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) { closed <- lc }),
			WithWebSocketOpenHandler(func(domain.WebSocketConnection) error { opened <- struct{}{}; return nil }),
			WithWebSocketMessageHandler(func(m domain.WebSocketMessage) error { messages <- m; return nil }),
		)
		connectionID, ended := openUpgradeConnection(t, h, originSwitch)
		launch := launchUpgrade(t, h, connectionID, "websocket")

		if final := h.waitFinished(t); final.ID != launch || final.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\n%s completed\ngot:\n%+v", launch, final)
		}
		select {
		case lc := <-closed:
			if lc.Reason != domain.LaunchConnectionReasonOriginClosed {
				t.Fatalf("close reason\nwanted:\norigin_closed\ngot:\n%s", lc.Reason)
			}
		default:
			t.Fatal("the launch connection must close before its launch finishes")
		}
		wantConnection(t, h, connectionID, domain.LaunchConnectionClosed, domain.LaunchConnectionReasonOriginClosed)
		if _, err := h.proxy.CancelLaunch(launch); !errors.Is(err, domain.ErrLaunchFinished) {
			t.Fatalf("cancelling the completed launch\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchFinished, err)
		}

		select {
		case <-opened:
		case <-time.After(5 * time.Second):
			t.Fatal("the WebSocket did not open")
		}
		if _, err := h.proxy.InjectWebSocketMessage(launch, marasiws.DirectionFromServer, marasiws.OpText, []byte("to-client"), marasiws.InjectOptions{}); err != nil {
			t.Fatalf("injecting toward the client: %v", err)
		}
		if _, err := h.proxy.InjectWebSocketMessage(launch, marasiws.DirectionFromClient, marasiws.OpText, []byte("to-origin"), marasiws.InjectOptions{}); err != nil {
			t.Fatalf("injecting toward the origin: %v", err)
		}
		for echoed := false; !echoed; {
			select {
			case m := <-messages:
				echoed = m.Direction == marasiws.DirectionFromServer && string(m.Payload) == "to-origin"
			case <-time.After(5 * time.Second):
				t.Fatal("the origin's echo did not arrive after the launch completed")
			}
		}
		if err := h.proxy.CloseWebSocket(launch, 0, ""); err != nil {
			t.Fatalf("CloseWebSocket: %v", err)
		}
		waitUpgradeEnd(t, ended)
	})

	t.Run("should keep the launch connection open after a refused upgrade", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		connectionID, _ := openUpgradeConnection(t, h, "HTTP/1.1 403 Forbidden\r\nContent-Length: 2\r\n\r\nno")
		launchUpgrade(t, h, connectionID, "websocket")
		if final := h.waitFinished(t); final.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v", final)
		}
		wantConnection(t, h, connectionID, domain.LaunchConnectionOpen, "")
	})

	t.Run("should close the socket when cancelled before the handshake", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		connectionID, ended := openUpgradeConnection(t, h, "")
		launch := launchUpgrade(t, h, connectionID, "websocket")
		if _, err := h.proxy.CancelLaunch(launch); err != nil {
			t.Fatalf("CancelLaunch: %v", err)
		}
		if final := h.waitFinished(t); final.Status != domain.LaunchCancelled {
			t.Fatalf("launch\nwanted:\ncancelled\ngot:\n%+v", final)
		}
		wantConnection(t, h, connectionID, domain.LaunchConnectionClosed, domain.LaunchConnectionReasonCancelled)
		waitUpgradeEnd(t, ended)
	})

	t.Run("should close the WebSocket when the proxy closes", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		connectionID, ended := openUpgradeConnection(t, h, originSwitch)
		launchUpgrade(t, h, connectionID, "websocket")
		h.waitFinished(t)
		if err := h.proxy.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		waitUpgradeEnd(t, ended)
	})

	t.Run("should complete a launch upgraded to another protocol, whose socket closes with the WebSockets", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		connectionID, ended := openUpgradeConnection(t, h, h2cSwitch)
		launchUpgrade(t, h, connectionID, "h2c")
		if final := h.waitFinished(t); final.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v", final)
		}
		wantConnection(t, h, connectionID, domain.LaunchConnectionClosed, domain.LaunchConnectionReasonOriginClosed)
		select {
		case <-ended:
			t.Fatal("the socket must stay open after the launch completed")
		case <-time.After(100 * time.Millisecond):
		}
		if err := h.proxy.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		waitUpgradeEnd(t, ended)
	})
}
