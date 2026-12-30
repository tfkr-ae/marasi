package service

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func assertCloseFrameBytes(t *testing.T, raw []byte, wantMasked bool, wantCode int) {
	t.Helper()
	frame, err := marasiws.ReadFrame(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("reading close frame from %x: %v", raw, err)
	}
	if !frame.Fin || frame.Opcode != marasiws.OpClose {
		t.Fatalf("\nwanted:\nFIN close frame\ngot:\nfin=%v opcode=%d", frame.Fin, frame.Opcode)
	}
	if frame.Masked != wantMasked {
		t.Fatalf("\nwanted:\nmasked=%v\ngot:\nmasked=%v", wantMasked, frame.Masked)
	}
	code, reason, err := marasiws.ParseClosePayload(frame.Payload)
	if err != nil {
		t.Fatalf("parsing close payload %x: %v", frame.Payload, err)
	}
	if code != wantCode || reason != "" {
		t.Fatalf("\nwanted:\nclose %d %q\ngot:\nclose %d %q", wantCode, "", code, reason)
	}
}

func TestProjectOpen_ClosesUpgradedConnections(t *testing.T) {
	for name, test := range map[string]struct {
		protocol       string
		scope          domain.ScopePolicy
		wantCloseFrame bool
	}{
		"in scope WebSocket":     {"websocket", domain.ScopeIn, true},
		"out of scope WebSocket": {"websocket", domain.ScopeOut, true},
		"in scope h2c":           {"h2c", domain.ScopeIn, false},
		"out of scope h2c":       {"h2c", domain.ScopeOut, false},
	} {
		t.Run("should switch project and close the client's "+name, func(t *testing.T) {
			harness := newHungOriginHarness(t, false)
			if err := harness.lifecycle.proxy.Scope.SetDefault(test.scope); err != nil {
				t.Fatalf("setting the scope default: %v", err)
			}
			origin, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer origin.Close()
			originBytes := make(chan []byte, 1)
			go func() {
				conn, err := origin.Accept()
				if err != nil {
					originBytes <- nil
					return
				}
				defer conn.Close()
				br := bufio.NewReader(conn)
				if _, err := http.ReadRequest(br); err != nil {
					originBytes <- nil
					return
				}
				fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n", test.protocol)
				data, _ := io.ReadAll(br)
				originBytes <- data
			}()

			client, err := net.Dial("tcp", harness.address)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			fmt.Fprintf(client, "GET http://%[1]s/ HTTP/1.1\r\nHost: %[1]s\r\nConnection: Upgrade\r\nUpgrade: %[2]s\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.Addr(), test.protocol)
			br := bufio.NewReader(client)
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
			if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade\nwanted:\n101\ngot:\n%v err=%v", resp, err)
			}

			opened := make(chan int, 1)
			go func() {
				opened <- requestControlAPI(harness.server, http.MethodPost, "/project/open", `{"name":"next"}`).Code
			}()
			select {
			case code := <-opened:
				if code != http.StatusOK {
					t.Fatalf("project open\nwanted:\n200\ngot:\n%d", code)
				}
			case <-time.After(2 * time.Minute):
				t.Fatal("the upgraded connection held the project switch")
			}
			_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
			clientBytes, err := io.ReadAll(br)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("the client's connection outlived its project")
			}
			var gotOrigin []byte
			select {
			case gotOrigin = <-originBytes:
			case <-time.After(5 * time.Second):
				t.Fatal("the origin's connection outlived its project")
			}

			if test.wantCloseFrame {
				assertCloseFrameBytes(t, clientBytes, false, marasiws.CloseNormalClosure)
				assertCloseFrameBytes(t, gotOrigin, true, marasiws.CloseNormalClosure)
			} else {
				if len(clientBytes) != 0 {
					t.Fatalf("\nwanted:\nno close frame for %s client\ngot:\n%x", name, clientBytes)
				}
				if len(gotOrigin) != 0 {
					t.Fatalf("\nwanted:\nno close frame for %s origin\ngot:\n%x", name, gotOrigin)
				}
			}

			if test.scope == domain.ScopeOut {
				// Reopen original project and verify nothing was stored.
				reopenBody := fmt.Sprintf(`{"path":%q}`, harness.current)
				if code := requestControlAPI(harness.server, http.MethodPost, "/project/open", reopenBody).Code; code != http.StatusOK {
					t.Fatalf("reopening initial project %q: %d", harness.current, code)
				}
				if body := requestControlAPI(harness.server, http.MethodGet, "/traffic", "").Body.String(); strings.Contains(body, `"id"`) {
					t.Fatalf("\nwanted:\nno stored traffic for %s\ngot:\n%s", name, body)
				}
				if body := requestControlAPI(harness.server, http.MethodGet, "/websocket", "").Body.String(); strings.Contains(body, `"id"`) {
					t.Fatalf("\nwanted:\nno stored WebSocket for %s\ngot:\n%s", name, body)
				}
			}
		})
	}
}

func TestCloseWebSockets_OutOfScopeUsesEventCloseCode(t *testing.T) {
	t.Run("should send CloseGoingAway to client and origin when CloseWebSockets is called with CloseGoingAway", func(t *testing.T) {
		harness := newHungOriginHarness(t, false)
		if err := harness.lifecycle.proxy.Scope.SetDefault(domain.ScopeOut); err != nil {
			t.Fatalf("setting the scope default: %v", err)
		}
		origin, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer origin.Close()
		originBytes := make(chan []byte, 1)
		go func() {
			conn, err := origin.Accept()
			if err != nil {
				originBytes <- nil
				return
			}
			defer conn.Close()
			br := bufio.NewReader(conn)
			if _, err := http.ReadRequest(br); err != nil {
				originBytes <- nil
				return
			}
			fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
			data, _ := io.ReadAll(br)
			originBytes <- data
		}()

		client, err := net.Dial("tcp", harness.address)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		fmt.Fprintf(client, "GET http://%[1]s/ HTTP/1.1\r\nHost: %[1]s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.Addr())
		br := bufio.NewReader(client)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("upgrade\nwanted:\n101\ngot:\n%v err=%v", resp, err)
		}

		// Close with CloseGoingAway as listener stop does.
		if err := harness.lifecycle.proxy.CloseWebSockets(marasiws.CloseGoingAway, ""); err != nil {
			t.Fatalf("CloseWebSockets: %v", err)
		}

		_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
		clientBytes, err := io.ReadAll(br)
		if err != nil {
			t.Fatalf("reading client bytes: %v", err)
		}
		var gotOrigin []byte
		select {
		case gotOrigin = <-originBytes:
		case <-time.After(5 * time.Second):
			t.Fatal("origin did not close")
		}

		assertCloseFrameBytes(t, clientBytes, false, marasiws.CloseGoingAway)
		assertCloseFrameBytes(t, gotOrigin, true, marasiws.CloseGoingAway)
	})
}

func TestServiceStatus_OpenWebSockets(t *testing.T) {
	t.Run("should count open recorded WebSockets and exclude out-of-scope and opaque upgrades", func(t *testing.T) {
		harness := newHungOriginHarness(t, false)
		mcpClient := newMCPTestClient(t, harness.server)

		readCount := func() int {
			t.Helper()
			resp := requestControlAPI(harness.server, http.MethodGet, "/service/status", "")
			if resp.Code != http.StatusOK {
				t.Fatalf("GET /service/status: %d %s", resp.Code, resp.Body.String())
			}
			var body serviceStatusBody
			if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
				t.Fatalf("decoding status: %v", err)
			}
			return body.OpenWebSockets
		}
		waitCount := func(want int) {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if readCount() == want {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("\nwanted:\nopen_websockets=%d\ngot:\n%d", want, readCount())
		}

		if got := readCount(); got != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", got)
		}
		if got := mcpCall[serviceStatusBody](t, mcpClient, "service_status", nil).OpenWebSockets; got != 0 {
			t.Fatalf("\nwanted MCP open_websockets:\n0\ngot:\n%d", got)
		}

		// Start an echo-capable upgrade origin that accepts multiple connections.
		origin, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = origin.Close() })
		go func() {
			for {
				conn, err := origin.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					protocol := req.Header.Get("Upgrade")
					fmt.Fprintf(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n", protocol)
					_, _ = io.Copy(c, br)
				}(conn)
			}
		}()

		dialUpgrade := func(protocol string) (net.Conn, *bufio.Reader) {
			t.Helper()
			client, err := net.Dial("tcp", harness.address)
			if err != nil {
				t.Fatalf("dialing proxy: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			fmt.Fprintf(client, "GET http://%[1]s/ HTTP/1.1\r\nHost: %[1]s\r\nConnection: Upgrade\r\nUpgrade: %[2]s\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.Addr(), protocol)
			br := bufio.NewReader(client)
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
			if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade %s\nwanted:\n101\ngot:\n%v err=%v", protocol, resp, err)
			}
			return client, br
		}

		// Open 2 in-scope WebSockets.
		ws1, _ := dialUpgrade("websocket")
		waitCount(1)
		ws2, _ := dialUpgrade("websocket")
		waitCount(2)
		if got := mcpCall[serviceStatusBody](t, mcpClient, "service_status", nil).OpenWebSockets; got != 2 {
			t.Fatalf("\nwanted MCP open_websockets:\n2\ngot:\n%d", got)
		}

		// Open an in-scope non-WebSocket (h2c) upgrade and verify bytes flow through
		// relayOpaque; count must stay 2.
		h2cConn, h2cReader := dialUpgrade("h2c")
		if _, err := io.WriteString(h2cConn, "ping-h2c"); err != nil {
			t.Fatalf("writing h2c bytes: %v", err)
		}
		buf := make([]byte, len("ping-h2c"))
		if _, err := io.ReadFull(h2cReader, buf); err != nil || string(buf) != "ping-h2c" {
			t.Fatalf("reading echoed h2c bytes: %q, %v", buf, err)
		}
		if got := readCount(); got != 2 {
			t.Fatalf("\nwanted:\n2 after h2c upgrade\ngot:\n%d", got)
		}

		// Switch default scope to out-of-scope and open an out-of-scope WebSocket.
		// Verify bytes flow through relayOpaque; count must stay 2.
		if err := harness.lifecycle.proxy.Scope.SetDefault(domain.ScopeOut); err != nil {
			t.Fatalf("setting scope default to out: %v", err)
		}
		oosConn, oosReader := dialUpgrade("websocket")
		if _, err := io.WriteString(oosConn, "ping-oos"); err != nil {
			t.Fatalf("writing out-of-scope bytes: %v", err)
		}
		oosBuf := make([]byte, len("ping-oos"))
		if _, err := io.ReadFull(oosReader, oosBuf); err != nil || string(oosBuf) != "ping-oos" {
			t.Fatalf("reading echoed out-of-scope bytes: %q, %v", oosBuf, err)
		}
		if got := readCount(); got != 2 {
			t.Fatalf("\nwanted:\n2 after out-of-scope WebSocket\ngot:\n%d", got)
		}

		// Closing one recorded WebSocket drops the count to 1.
		_ = ws1.Close()
		waitCount(1)

		// Switching projects closes the remaining recorded WebSocket and drops the count to 0.
		if resp := requestControlAPI(harness.server, http.MethodPost, "/project/open", `{"name":"next"}`); resp.Code != http.StatusOK {
			t.Fatalf("project open: %d %s", resp.Code, resp.Body.String())
		}
		if got := readCount(); got != 0 {
			t.Fatalf("\nwanted:\n0 after project switch\ngot:\n%d", got)
		}
		_ = ws2.Close()
	})
}
