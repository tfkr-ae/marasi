package service

import (
	"bufio"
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
)

func TestProjectOpen_ClosesUpgradedConnections(t *testing.T) {
	for name, test := range map[string]struct {
		protocol string
		scope    domain.ScopePolicy
	}{
		"in scope WebSocket":     {"websocket", domain.ScopeIn},
		"out of scope WebSocket": {"websocket", domain.ScopeOut},
		"in scope h2c":           {"h2c", domain.ScopeIn},
		"out of scope h2c":       {"h2c", domain.ScopeOut},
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
			originEnded := make(chan struct{})
			go func() {
				defer close(originEnded)
				conn, err := origin.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				br := bufio.NewReader(conn)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n", test.protocol)
				io.Copy(io.Discard, br)
			}()

			client, err := net.Dial("tcp", harness.address)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			fmt.Fprintf(client, "GET http://%[1]s/ HTTP/1.1\r\nHost: %[1]s\r\nConnection: Upgrade\r\nUpgrade: %[2]s\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.Addr(), test.protocol)
			br := bufio.NewReader(client)
			if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, " 101 ") {
				t.Fatalf("upgrade\nwanted:\n101\ngot:\n%q err=%v", line, err)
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
			if _, err := io.Copy(io.Discard, br); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("the client's connection outlived its project")
			}
			select {
			case <-originEnded:
			case <-time.After(5 * time.Second):
				t.Fatal("the origin's connection outlived its project")
			}
		})
	}
}
