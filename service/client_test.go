package service

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// startUnixControlServer serves handler on a Unix socket and returns its path.
func startUnixControlServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	// macOS caps a socket path at 104 bytes, which its default temp dir exceeds.
	baseDir := ""
	if runtime.GOOS != "windows" {
		baseDir = "/tmp"
	}
	dir, err := os.MkdirTemp(baseDir, "marasi-client-")
	if err != nil {
		t.Fatalf("creating socket directory: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "work.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listening on %s: %v", socketPath, err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return socketPath
}

func TestClient(t *testing.T) {
	t.Parallel()

	t.Run("should call the control API without following redirects", func(t *testing.T) {
		socketPath := startUnixControlServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/service/stop" {
				http.Redirect(w, r, "/followed", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		client := NewClient(socketPath)
		defer client.Close()
		request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://marasi/service/stop", nil)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusTemporaryRedirect, response.StatusCode)
		}
	})

	t.Run("should call the control API at a socket endpoint", func(t *testing.T) {
		socketPath := startUnixControlServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/service/status" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		client := NewEndpointClient(SocketEndpoint(socketPath))
		defer client.Close()
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://marasi/service/status", nil)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.StatusCode)
		}
	})
}
